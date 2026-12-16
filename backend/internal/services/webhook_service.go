package services

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	appcrypto "github.com/novelbuilder/backend/internal/crypto"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
	"go.uber.org/zap"
)

var (
	ErrInvalidWebhook = errors.New("invalid webhook configuration")
	ErrWebhookLimit   = errors.New("webhook limit reached")
)

var allowedWebhookEvents = map[string]struct{}{
	"chapter_generated": {},
	"quality_failed":    {},
	"workflow_step":     {},
}

var blockedWebhookCIDRs = mustParseCIDRs(
	"0.0.0.0/8",
	"100.64.0.0/10",
	"192.0.0.0/24",
	"192.0.2.0/24",
	"198.18.0.0/15",
	"198.51.100.0/24",
	"203.0.113.0/24",
	"224.0.0.0/4",
	"240.0.0.0/4",
	"2001:db8::/32",
)

func mustParseCIDRs(values ...string) []*net.IPNet {
	out := make([]*net.IPNet, 0, len(values))
	for _, value := range values {
		_, network, err := net.ParseCIDR(value)
		if err != nil {
			panic(err)
		}
		out = append(out, network)
	}
	return out
}

func isUnsafeWebhookIP(ip net.IP) bool {
	if ip == nil || !ip.IsGlobalUnicast() || ip.IsUnspecified() || ip.IsLoopback() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsPrivate() || ip.IsMulticast() {
		return true
	}
	for _, network := range blockedWebhookCIDRs {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

func validateWebhookURL(ctx context.Context, rawURL string) error {
	return validateOutboundPublicURL(ctx, rawURL, "webhook URL")
}

func isPrivateURL(rawURL string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return validateWebhookURL(ctx, rawURL) != nil
}

func newWebhookHTTPClient() *http.Client {
	return newPublicHTTPClient(10*time.Second, 0)
}

func normalizeWebhookEvents(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var events []string
	if err := json.Unmarshal(raw, &events); err != nil {
		return nil, fmt.Errorf("%w: events must be an array of strings", ErrInvalidWebhook)
	}
	if len(events) > len(allowedWebhookEvents) {
		return nil, fmt.Errorf("%w: too many webhook events", ErrInvalidWebhook)
	}
	if len(events) == 0 {
		return nil, fmt.Errorf("%w: at least one webhook event is required", ErrInvalidWebhook)
	}
	seen := make(map[string]struct{}, len(events))
	for _, event := range events {
		if _, ok := allowedWebhookEvents[event]; !ok {
			return nil, fmt.Errorf("%w: unsupported webhook event %q", ErrInvalidWebhook, event)
		}
		if _, duplicate := seen[event]; duplicate {
			return nil, fmt.Errorf("%w: duplicate webhook event %q", ErrInvalidWebhook, event)
		}
		seen[event] = struct{}{}
	}
	encoded, err := json.Marshal(events)
	if err != nil {
		return nil, fmt.Errorf("%w: encode webhook events: %v", ErrInvalidWebhook, err)
	}
	return encoded, nil
}

type WebhookService struct {
	db            *database.DB
	httpClient    *http.Client
	encryptionKey string
	logger        *zap.Logger
}

func NewWebhookService(db *database.DB, encryptionKey string, logger *zap.Logger) *WebhookService {
	return &WebhookService{
		db:            db,
		httpClient:    newWebhookHTTPClient(),
		encryptionKey: encryptionKey,
		logger:        logger,
	}
}

func (s *WebhookService) List(ctx context.Context, projectID string) ([]models.NotificationWebhook, error) {
	rows, err := s.db.Query(ctx,
		`SELECT id, project_id, url, events, is_active, created_at, updated_at
		 FROM notification_webhooks WHERE project_id = $1 ORDER BY created_at DESC`, projectID)
	if err != nil {
		return nil, fmt.Errorf("list webhooks: %w", err)
	}
	defer rows.Close()

	var hooks []models.NotificationWebhook
	for rows.Next() {
		var h models.NotificationWebhook
		if err := rows.Scan(&h.ID, &h.ProjectID, &h.URL, &h.Events,
			&h.IsActive, &h.CreatedAt, &h.UpdatedAt); err != nil {
			return nil, err
		}
		hooks = append(hooks, h)
	}
	return hooks, rows.Err()
}

func (s *WebhookService) Create(ctx context.Context, projectID string, req models.CreateWebhookRequest) (*models.NotificationWebhook, error) {
	req.URL = strings.TrimSpace(req.URL)
	if len(req.URL) > 500 {
		return nil, fmt.Errorf("%w: webhook URL exceeds 500 characters", ErrInvalidWebhook)
	}
	if err := validateWebhookURL(ctx, req.URL); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidWebhook, err)
	}
	if len(req.Secret) > 256 {
		return nil, fmt.Errorf("%w: webhook secret exceeds 256 characters", ErrInvalidWebhook)
	}
	var count int
	if err := s.db.QueryRow(ctx,
		`SELECT COUNT(*) FROM notification_webhooks WHERE project_id=$1`, projectID).Scan(&count); err != nil {
		return nil, fmt.Errorf("count webhooks: %w", err)
	}
	if count >= 20 {
		return nil, ErrWebhookLimit
	}
	id := uuid.New().String()
	now := time.Now()

	events, err := normalizeWebhookEvents(req.Events)
	if err != nil {
		return nil, err
	}
	if events == nil {
		events, err = json.Marshal([]string{"chapter_generated", "quality_failed", "workflow_step"})
		if err != nil {
			return nil, fmt.Errorf("encode default webhook events: %w", err)
		}
	}
	encryptedSecret, err := appcrypto.Encrypt(req.Secret, s.encryptionKey)
	if err != nil {
		return nil, fmt.Errorf("encrypt webhook secret: %w", err)
	}

	_, err = s.db.Exec(ctx,
		`INSERT INTO notification_webhooks (id, project_id, url, secret, events, is_active, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, TRUE, $6, $6)`,
		id, projectID, req.URL, encryptedSecret, events, now)
	if err != nil {
		return nil, fmt.Errorf("create webhook: %w", err)
	}

	return &models.NotificationWebhook{
		ID: id, ProjectID: projectID, URL: req.URL,
		Events: events, IsActive: true,
		CreatedAt: now, UpdatedAt: now,
	}, nil
}

func (s *WebhookService) Update(ctx context.Context, id string, req models.CreateWebhookRequest) (*models.NotificationWebhook, error) {
	req.URL = strings.TrimSpace(req.URL)
	if len(req.URL) > 500 {
		return nil, fmt.Errorf("%w: webhook URL exceeds 500 characters", ErrInvalidWebhook)
	}
	if err := validateWebhookURL(ctx, req.URL); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidWebhook, err)
	}
	if len(req.Secret) > 256 {
		return nil, fmt.Errorf("%w: webhook secret exceeds 256 characters", ErrInvalidWebhook)
	}
	events, err := normalizeWebhookEvents(req.Events)
	if err != nil {
		return nil, err
	}
	var encryptedSecret string
	if req.Secret != "" {
		encryptedSecret, err = appcrypto.Encrypt(req.Secret, s.encryptionKey)
		if err != nil {
			return nil, fmt.Errorf("encrypt webhook secret: %w", err)
		}
	}
	var h models.NotificationWebhook
	err = s.db.QueryRow(ctx,
		`UPDATE notification_webhooks SET
		   url = COALESCE(NULLIF($1,''), url),
		   secret = CASE WHEN $2 != '' THEN $2 ELSE secret END,
		   events = COALESCE($3, events),
		   updated_at = NOW()
		 WHERE id = $4
		 RETURNING id, project_id, url, events, is_active, created_at, updated_at`,
		req.URL, encryptedSecret, events, id).Scan(
		&h.ID, &h.ProjectID, &h.URL, &h.Events,
		&h.IsActive, &h.CreatedAt, &h.UpdatedAt)
	if err != nil {
		return nil, fmt.Errorf("update webhook: %w", err)
	}
	return &h, nil
}

func (s *WebhookService) Delete(ctx context.Context, id string) error {
	_, err := s.db.Exec(ctx, `DELETE FROM notification_webhooks WHERE id = $1`, id)
	return err
}

// Fire dispatches an event to all active webhooks for the given project that subscribe to the event.
// Errors are logged but NOT propagated — Fire is always best-effort.
func (s *WebhookService) Fire(ctx context.Context, projectID, event string, payload any) {
	rows, err := s.db.Query(ctx,
		`SELECT id, url, secret, events FROM notification_webhooks
		 WHERE project_id = $1 AND is_active = TRUE`, projectID)
	if err != nil {
		s.logger.Warn("webhook fire: query failed", zap.Error(err))
		return
	}
	defer rows.Close()

	body, err := json.Marshal(map[string]any{
		"event":      event,
		"project_id": projectID,
		"timestamp":  time.Now().UTC().Format(time.RFC3339),
		"data":       payload,
	})
	if err != nil {
		s.logger.Warn("webhook fire: marshal failed", zap.Error(err))
		return
	}

	type hookRow struct {
		id, url, secret string
		events          json.RawMessage
	}
	var hooks []hookRow
	for rows.Next() {
		var h hookRow
		if err := rows.Scan(&h.id, &h.url, &h.secret, rawJSONScanner{dst: &h.events}); err != nil {
			s.logger.Warn("webhook fire: scan failed", zap.Error(err))
			return
		}
		if !webhookSubscribes(h.events, event) {
			continue
		}
		hooks = append(hooks, h)
	}
	if err := rows.Err(); err != nil {
		s.logger.Warn("webhook fire: row iteration failed", zap.Error(err))
		return
	}
	rows.Close()

	for _, h := range hooks {
		h := h
		go func() {
			deliveryCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := validateWebhookURL(deliveryCtx, h.url); err != nil {
				s.logger.Warn("webhook fire: blocked private URL", zap.String("webhook_id", h.id), zap.String("url", h.url))
				return
			}
			secret, err := appcrypto.Decrypt(h.secret, s.encryptionKey)
			if err != nil {
				s.logger.Warn("webhook fire: decrypt secret failed", zap.String("webhook_id", h.id), zap.Error(err))
				return
			}
			sig := computeHMAC(body, secret)
			req, err := http.NewRequestWithContext(deliveryCtx, http.MethodPost, h.url, bytes.NewReader(body))
			if err != nil {
				s.logger.Warn("webhook fire: build request failed", zap.String("webhook_id", h.id), zap.Error(err))
				return
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Webhook-Signature", "sha256="+sig)
			req.Header.Set("X-Webhook-Event", event)

			resp, err := s.httpClient.Do(req)
			if err != nil {
				s.logger.Warn("webhook delivery failed", zap.String("webhook_id", h.id), zap.Error(err))
				return
			}
			if err := drainAndCloseHTTPResponse(resp, 64<<10); err != nil {
				s.logger.Warn("webhook response could not be closed cleanly",
					zap.String("webhook_id", h.id), zap.Error(err))
				return
			}
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				s.logger.Warn("webhook delivery rejected",
					zap.String("webhook_id", h.id), zap.String("event", event), zap.Int("status", resp.StatusCode))
				return
			}
			s.logger.Info("webhook delivered",
				zap.String("webhook_id", h.id),
				zap.String("event", event),
				zap.Int("status", resp.StatusCode))
		}()
	}
}

func webhookSubscribes(raw json.RawMessage, event string) bool {
	var events []string
	if err := json.Unmarshal(raw, &events); err != nil {
		return false
	}
	for _, subscribed := range events {
		if subscribed == event {
			return true
		}
	}
	return false
}

// computeHMAC produces a hex-encoded HMAC-SHA256 signature. Returns empty string when secret is empty.
func computeHMAC(body []byte, secret string) string {
	if secret == "" {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}
