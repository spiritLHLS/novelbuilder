package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/novelbuilder/backend/internal/retry"
	"go.uber.org/zap"
)

type sidecarHTTPStatusError struct {
	Operation             string
	Status                int
	Body                  string
	ProviderFailure       bool
	ProviderConfiguration bool
	SemanticOutputFailure bool
	RetryAfter            time.Duration
	PreserveAttempt       bool
}

func (e *sidecarHTTPStatusError) Error() string {
	return fmt.Sprintf("%s returned %d: %s", e.Operation, e.Status, e.Body)
}

// PauseTaskOnFailure identifies an upstream model profile problem surfaced by
// the sidecar. The queue keeps the durable checkpoint and does not consume a
// generation attempt while the user corrects credentials or authorization.
func (e *sidecarHTTPStatusError) PauseTaskOnFailure() bool {
	return e != nil && e.ProviderConfiguration
}

func (e *sidecarHTTPStatusError) RetryDelay() time.Duration {
	if e == nil {
		return 0
	}
	return e.RetryAfter
}

func (e *sidecarHTTPStatusError) PreserveTaskAttempt() bool {
	return e != nil && e.PreserveAttempt
}

// StopAutomaticTaskRetry prevents a model schema failure from replaying an
// entire durable workflow after the sidecar has exhausted its content budget.
// A user-triggered retry remains available because this is not persisted as a
// permanently non-retryable business decision.
func (e *sidecarHTTPStatusError) StopAutomaticTaskRetry() bool {
	return e != nil && e.SemanticOutputFailure
}

func classifySidecarError(status int, raw []byte) (
	providerFailure, providerConfiguration, semanticOutputFailure bool,
) {
	var payload struct {
		ErrorCode      string `json:"error_code"`
		ProviderStatus int    `json:"provider_status"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return false, false, false
	}
	providerFailure = strings.HasPrefix(payload.ErrorCode, "llm_provider_") &&
		(payload.ProviderStatus == 0 || payload.ProviderStatus == status)
	providerConfiguration = providerFailure &&
		(status == http.StatusUnauthorized || status == http.StatusForbidden) &&
		payload.ErrorCode == "llm_provider_configuration"
	semanticOutputFailure = status == http.StatusBadGateway &&
		payload.ErrorCode == "llm_semantic_output"
	return providerFailure, providerConfiguration, semanticOutputFailure
}

func isSidecarProviderConfigurationError(status int, raw []byte) bool {
	_, configuration, _ := classifySidecarError(status, raw)
	return configuration
}

func newSidecarHTTPStatusError(operation string, status int, raw []byte) *sidecarHTTPStatusError {
	providerFailure, providerConfiguration, semanticOutputFailure := classifySidecarError(status, raw)
	retryAfter, preserveAttempt := sidecarProviderRetryMetadata(status, raw, providerFailure)
	return &sidecarHTTPStatusError{
		Operation:             operation,
		Status:                status,
		Body:                  compactSidecarBody(raw),
		ProviderFailure:       providerFailure,
		ProviderConfiguration: providerConfiguration,
		SemanticOutputFailure: semanticOutputFailure,
		RetryAfter:            retryAfter,
		PreserveAttempt:       preserveAttempt,
	}
}

func sidecarProviderRetryMetadata(
	status int, raw []byte, providerFailure bool,
) (time.Duration, bool) {
	if !providerFailure || !isRetryableSidecarStatus(status) {
		return 0, false
	}
	var payload struct {
		RetryAfterSeconds   float64 `json:"retry_after_seconds"`
		PreserveTaskAttempt bool    `json:"preserve_task_attempt"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return 0, false
	}
	seconds := payload.RetryAfterSeconds
	if seconds <= 0 {
		return 0, payload.PreserveTaskAttempt
	}
	if seconds > 86_400 {
		seconds = 86_400
	}
	return time.Duration(seconds * float64(time.Second)), payload.PreserveTaskAttempt
}

func isSidecarFeatureDisabled(err error, feature string) bool {
	var statusErr *sidecarHTTPStatusError
	if !errors.As(err, &statusErr) || statusErr.Status != http.StatusServiceUnavailable {
		return false
	}
	body := strings.ToLower(statusErr.Body)
	return strings.Contains(body, strings.ToLower(feature)) && strings.Contains(body, "disabled")
}

// IsSidecarSessionNotFound identifies a definitive missing in-memory agent
// session. Unlike a transport failure, a 404 is safe to settle durably: the
// sidecar cannot recover the result after it has forgotten the session.
func IsSidecarSessionNotFound(err error) bool {
	var statusErr *sidecarHTTPStatusError
	return errors.As(err, &statusErr) && statusErr.Status == http.StatusNotFound
}

var sidecarHTTPRetryConfig = retry.Config{
	MaxAttempts: 4,
	BaseDelay:   1 * time.Second,
	MaxDelay:    8 * time.Second,
	Jitter:      0.2,
}

const maxSidecarJSONResponseBytes int64 = 128 << 20

const defaultSidecarHTTPTimeout = 600 * time.Second

var (
	sidecarBearerSecretPattern = regexp.MustCompile(`(?i)\bbearer\s+[a-z0-9._~+/=-]{8,}`)
	sidecarKeyIDSecretPattern  = regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{12,}\b`)
	sidecarNamedSecretPattern  = regexp.MustCompile(
		`(?i)(\b(?:api[_-]?key|authorization|access[_-]?token|refresh[_-]?token|client[_-]?secret|chapter[_-]?access[_-]?key|password|secret|token|credential|cookie|input|body|content|prompt|messages)\b\s*[:=]\s*["']?)[^"'\s,}&]+`,
	)
)

func newSidecarHTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = defaultSidecarHTTPTimeout
	}
	return &http.Client{Timeout: timeout}
}

func doRetriableJSONRequest(
	ctx context.Context,
	client *http.Client,
	logger *zap.Logger,
	operation string,
	buildRequest func(context.Context) (*http.Request, error),
) ([]byte, error) {
	var responseBody []byte

	err := retry.Do(ctx, sidecarHTTPRetryConfig, func(attempt int) (bool, error) {
		raw, statusCode, shouldRetry, err := executeSidecarJSONRequest(ctx, client, operation, buildRequest)
		if err != nil {
			if shouldRetry {
				logSidecarRetry(logger, operation, attempt, statusCode, err)
			}
			return shouldRetry, err
		}
		responseBody = raw
		return false, nil
	})
	if err != nil {
		return nil, err
	}
	return responseBody, nil
}

func doJSONRequestOnce(
	ctx context.Context,
	client *http.Client,
	operation string,
	buildRequest func(context.Context) (*http.Request, error),
) ([]byte, error) {
	raw, _, _, err := executeSidecarJSONRequest(ctx, client, operation, buildRequest)
	return raw, err
}

func executeSidecarJSONRequest(
	ctx context.Context,
	client *http.Client,
	operation string,
	buildRequest func(context.Context) (*http.Request, error),
) ([]byte, int, bool, error) {
	req, err := buildRequest(ctx)
	if err != nil {
		return nil, 0, false, err
	}

	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, 0, false, ctx.Err()
		}
		return nil, 0, true, fmt.Errorf("%s: %w", operation, err)
	}
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxSidecarJSONResponseBytes+1))
	closeErr := resp.Body.Close()
	if readErr != nil {
		if ctx.Err() != nil {
			return nil, resp.StatusCode, false, ctx.Err()
		}
		return nil, resp.StatusCode, true, fmt.Errorf("%s: read response: %w", operation, readErr)
	}
	if closeErr != nil {
		return nil, resp.StatusCode, true, fmt.Errorf("%s: close response: %w", operation, closeErr)
	}
	if int64(len(raw)) > maxSidecarJSONResponseBytes {
		return nil, resp.StatusCode, false, fmt.Errorf("%s: response exceeds %d bytes", operation, maxSidecarJSONResponseBytes)
	}

	if resp.StatusCode >= http.StatusBadRequest {
		requestErr := newSidecarHTTPStatusError(operation, resp.StatusCode, raw)
		shouldRetry := isRetryableSidecarStatus(resp.StatusCode) &&
			!requestErr.ProviderFailure && !requestErr.SemanticOutputFailure &&
			!isSidecarFeatureDisabled(requestErr, "")
		return nil, resp.StatusCode, shouldRetry, requestErr
	}

	return raw, resp.StatusCode, false, nil
}

func isRetryableSidecarStatus(code int) bool {
	return code == http.StatusTooManyRequests ||
		code == http.StatusInternalServerError ||
		code == http.StatusBadGateway ||
		code == http.StatusServiceUnavailable ||
		code == http.StatusGatewayTimeout
}

func compactSidecarBody(raw []byte) string {
	body := redactSidecarErrorText(strings.TrimSpace(string(redactSidecarErrorBody(raw))))
	if body == "" {
		return "empty response body"
	}
	if len(body) > 400 {
		return body[:400] + "..."
	}
	return body
}

func redactSidecarErrorBody(raw []byte) []byte {
	var value interface{}
	if err := json.Unmarshal(raw, &value); err != nil {
		return []byte(redactSidecarErrorText(string(raw)))
	}
	redactSidecarErrorValue(value)
	encoded, err := json.Marshal(value)
	if err != nil {
		return []byte("unreadable error response")
	}
	return []byte(redactSidecarErrorText(string(encoded)))
}

func redactSidecarErrorText(value string) string {
	value = sidecarBearerSecretPattern.ReplaceAllString(value, "Bearer [redacted]")
	value = sidecarNamedSecretPattern.ReplaceAllString(value, "${1}[redacted]")
	return sidecarKeyIDSecretPattern.ReplaceAllString(value, "[redacted]")
}

func redactSidecarErrorValue(value interface{}) {
	switch typed := value.(type) {
	case map[string]interface{}:
		for key, child := range typed {
			if sensitiveSidecarErrorKey(key) {
				typed[key] = "[redacted]"
				continue
			}
			redactSidecarErrorValue(child)
		}
	case []interface{}:
		for _, child := range typed {
			redactSidecarErrorValue(child)
		}
	}
}

func sensitiveSidecarErrorKey(key string) bool {
	key = strings.ToLower(strings.TrimSpace(key))
	if key == "input" || key == "body" || key == "content" || key == "prompt" || key == "messages" {
		return true
	}
	for _, marker := range []string{"cookie", "token", "secret", "password", "api_key", "apikey", "authorization", "credential"} {
		if strings.Contains(key, marker) {
			return true
		}
	}
	return false
}

func logSidecarRetry(logger *zap.Logger, operation string, attempt, statusCode int, err error) {
	if logger == nil {
		return
	}
	fields := []zap.Field{
		zap.String("operation", operation),
		zap.Int("attempt", attempt),
		zap.Error(err),
	}
	if statusCode > 0 {
		fields = append(fields, zap.Int("status", statusCode))
	}
	logger.Warn("transient sidecar request failed, retrying", fields...)
}
