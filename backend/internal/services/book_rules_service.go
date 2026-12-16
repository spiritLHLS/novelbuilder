package services

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/gateway"
	"github.com/novelbuilder/backend/internal/models"
	"go.uber.org/zap"
	"net/http"
	"time"
)

// BookRulesService manages the book_rules table (style guide + anti-AI rules).
type BookRulesService struct {
	db         *database.DB
	sidecarURL string
	httpClient *http.Client
	logger     *zap.Logger
}

type AntiDetectRewriteConstraints struct {
	StoryContract               string
	ContinuityContext           string
	CalibrationFeedback         string
	TargetCharsMin              int
	TargetCharsMax              int
	TargetCharsGoal             int
	CalibrationSegments         []models.AntiDetectCalibrationSegment
	CalibrationForbiddenPhrases []string
	ContractVerificationMode    string
	ReturnBestEffort            bool
}

func NewBookRulesService(db *database.DB, sidecarURL string, logger *zap.Logger) *BookRulesService {
	return &BookRulesService{
		db:         db,
		sidecarURL: sidecarURL,
		httpClient: newSidecarHTTPClient(defaultSidecarHTTPTimeout),
		logger:     logger,
	}
}

func (s *BookRulesService) Get(ctx context.Context, projectID string) (*models.BookRules, error) {
	var r models.BookRules
	var antiAIJSON, bannedJSON []byte
	err := s.db.QueryRow(ctx,
		`SELECT id, project_id, rules_content, style_guide, anti_ai_wordlist, banned_patterns, created_at, updated_at
		 FROM book_rules WHERE project_id = $1`, projectID).
		Scan(&r.ID, &r.ProjectID, &r.RulesContent, &r.StyleGuide,
			&antiAIJSON, &bannedJSON, &r.CreatedAt, &r.UpdatedAt)
	if err != nil {
		if err == database.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	r.AntiAIWordlist = antiAIJSON
	r.BannedPatterns = bannedJSON
	return &r, nil
}

func (s *BookRulesService) Upsert(ctx context.Context, projectID string, req models.UpdateBookRulesRequest) (*models.BookRules, error) {
	antiAIJSON := req.AntiAIWordlist
	if antiAIJSON == nil {
		antiAIJSON = json.RawMessage(`[]`)
	}
	bannedJSON := req.BannedPatterns
	if bannedJSON == nil {
		bannedJSON = json.RawMessage(`[]`)
	}

	var r models.BookRules
	var savedAntiAI, savedBanned json.RawMessage
	now := time.Now()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin book rules upsert: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return nil, err
	}
	err = tx.QueryRow(ctx,
		`INSERT INTO book_rules (id, project_id, rules_content, style_guide, anti_ai_wordlist, banned_patterns, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $7)
		 ON CONFLICT (project_id) DO UPDATE
		    SET rules_content    = EXCLUDED.rules_content,
		        style_guide      = EXCLUDED.style_guide,
		        anti_ai_wordlist = EXCLUDED.anti_ai_wordlist,
		        banned_patterns  = EXCLUDED.banned_patterns,
		        updated_at       = EXCLUDED.updated_at
		 RETURNING id, project_id, rules_content, style_guide, anti_ai_wordlist, banned_patterns, created_at, updated_at`,
		uuid.New().String(), projectID, req.RulesContent, req.StyleGuide, antiAIJSON, bannedJSON, now).
		Scan(&r.ID, &r.ProjectID, &r.RulesContent, &r.StyleGuide,
			rawJSONScanner{dst: &savedAntiAI}, rawJSONScanner{dst: &savedBanned}, &r.CreatedAt, &r.UpdatedAt)
	if err != nil {
		return nil, err
	}
	if err := invalidateProjectNarrativeReviews(ctx, tx, projectID); err != nil {
		return nil, fmt.Errorf("invalidate book rules narrative reviews: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit book rules upsert: %w", err)
	}
	r.AntiAIWordlist = savedAntiAI
	r.BannedPatterns = savedBanned
	return &r, nil
}

// GenerateFromBrief calls the sidecar /creative-brief endpoint and stores the result.
func (s *BookRulesService) GenerateFromBrief(
	ctx context.Context,
	projectID string,
	req models.CreativeBriefRequest,
	llmCfg map[string]interface{},
) (*models.CreativeBriefResult, error) {
	briefSessionID := llmOperationSessionID("creative_brief", projectID, req.Genre, req.BriefText)
	ctx = contextWithLLMSession(ctx, llmCfg, briefSessionID)
	llmCfg = ensureContextSessionConfig(ctx, llmCfg, briefSessionID)
	if sessionID := gateway.SessionIDFromContext(ctx); sessionID != "" {
		s.logger.Debug("creative brief session attached",
			zap.String("project_id", projectID),
			zap.String("session_id", sessionID))
	}
	body := map[string]interface{}{
		"brief_text": req.BriefText,
		"genre":      req.Genre,
		"llm_config": llmCfg,
	}
	data, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("encode creative brief request: %w", err)
	}

	raw, err := doRetriableJSONRequest(ctx, s.httpClient, s.logger, "POST /creative-brief", func(ctx context.Context) (*http.Request, error) {
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost,
			s.sidecarURL+"/creative-brief", bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		httpReq.Header.Set("Content-Type", "application/json")
		return httpReq, nil
	})
	if err != nil {
		return nil, fmt.Errorf("creative-brief sidecar: %w", err)
	}

	var result models.CreativeBriefResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("parse brief result: %w", err)
	}
	return &result, nil
}

// AntiDetectRewrite calls the sidecar /anti-detect/rewrite endpoint.
func (s *BookRulesService) AntiDetectRewrite(
	ctx context.Context,
	chapterID string,
	text string,
	intensity string,
	rules *models.BookRules,
	llmCfg map[string]interface{},
	constraints AntiDetectRewriteConstraints,
) (*models.AntiDetectResult, error) {
	rewriteSessionID := llmOperationSessionID("anti_detect_rewrite", chapterID, intensity, text)
	ctx = contextWithLLMSession(ctx, llmCfg, rewriteSessionID)
	llmCfg = ensureContextSessionConfig(ctx, llmCfg, rewriteSessionID)
	antiAI := make([]string, 0)
	banned := make([]string, 0)
	if rules != nil {
		if err := json.Unmarshal(rules.AntiAIWordlist, &antiAI); err != nil {
			s.logger.Warn("AntiDetectRewrite: failed to unmarshal anti_ai_wordlist",
				zap.String("chapter_id", chapterID), zap.Error(err))
		}
		if err := json.Unmarshal(rules.BannedPatterns, &banned); err != nil {
			s.logger.Warn("AntiDetectRewrite: failed to unmarshal banned_patterns",
				zap.String("chapter_id", chapterID), zap.Error(err))
		}
	}

	styleGuide := ""
	if rules != nil {
		styleGuide = rules.StyleGuide
	}
	calibrationSegments := constraints.CalibrationSegments
	if calibrationSegments == nil {
		calibrationSegments = make([]models.AntiDetectCalibrationSegment, 0)
	}
	calibrationForbiddenPhrases := constraints.CalibrationForbiddenPhrases
	if calibrationForbiddenPhrases == nil {
		calibrationForbiddenPhrases = make([]string, 0)
	}
	contractVerificationMode := strings.TrimSpace(constraints.ContractVerificationMode)
	if contractVerificationMode == "" {
		contractVerificationMode = "required"
	}

	body := map[string]interface{}{
		"chapter_id":                    chapterID,
		"text":                          text,
		"intensity":                     normalizeAntiDetectIntensity(intensity),
		"style_guide":                   styleGuide,
		"story_contract":                constraints.StoryContract,
		"continuity_context":            constraints.ContinuityContext,
		"calibration_feedback":          constraints.CalibrationFeedback,
		"target_chars_min":              constraints.TargetCharsMin,
		"target_chars_max":              constraints.TargetCharsMax,
		"target_chars_goal":             constraints.TargetCharsGoal,
		"calibration_segments":          calibrationSegments,
		"calibration_forbidden_phrases": calibrationForbiddenPhrases,
		"contract_verification_mode":    contractVerificationMode,
		"return_best_effort":            constraints.ReturnBestEffort,
		"anti_ai_wordlist":              antiAI,
		"banned_patterns":               banned,
		"llm_config":                    llmCfg,
	}
	data, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("encode anti-detect rewrite request: %w", err)
	}

	raw, err := doJSONRequestOnce(ctx, s.httpClient, "POST /anti-detect/rewrite", func(ctx context.Context) (*http.Request, error) {
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost,
			s.sidecarURL+"/anti-detect/rewrite", bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		httpReq.Header.Set("Content-Type", "application/json")
		return httpReq, nil
	})
	if err != nil {
		return nil, fmt.Errorf("anti-detect sidecar: %w", err)
	}

	var result models.AntiDetectResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("parse anti-detect result: %w", err)
	}
	return &result, nil
}

func normalizeAntiDetectIntensity(intensity string) string {
	switch strings.ToLower(strings.TrimSpace(intensity)) {
	case "light", "low":
		return "low"
	case "heavy", "high":
		return "high"
	default:
		return "medium"
	}
}

// NarrativeRevise calls the sidecar /narrative-revise endpoint.
// It passes the audit report's failing dimensions and top issues so the LLM
// can make targeted narrative fixes (plot holes, character inconsistencies,
// timeline errors) independently of the anti-detect rewrite step.
func (s *BookRulesService) NarrativeRevise(
	ctx context.Context,
	chapterID string,
	content string,
	auditReport *models.AuditReport,
	llmCfg map[string]interface{},
) (*models.AntiDetectResult, error) {
	reviseSessionID := llmOperationSessionID("narrative_revise", chapterID, content)
	ctx = contextWithLLMSession(ctx, llmCfg, reviseSessionID)
	llmCfg = ensureContextSessionConfig(ctx, llmCfg, reviseSessionID)
	// Only hard story-contract findings may trigger a whole-chapter revision.
	// Prose style and AI fingerprints are handled sentence by sentence at the
	// volume boundary so this endpoint cannot recreate an unbounded style loop.
	var failingDims []string
	var topIssues []string
	if auditReport != nil {
		for dimName, dim := range auditReport.Dimensions {
			if _, hard := narrativeRevisionAuditDimensions[dimName]; hard &&
				(!dim.Passed || dim.Score < 0.65) {
				failingDims = append(failingDims, dimName)
				topIssues = append(topIssues, dim.Issues...)
			}
		}
	}
	if len(topIssues) > 10 {
		topIssues = topIssues[:10]
	}

	body := map[string]interface{}{
		"chapter_id":         chapterID,
		"chapter_text":       content,
		"failing_dimensions": failingDims,
		"top_issues":         topIssues,
		"llm_config":         llmCfg,
	}
	data, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("encode narrative revise request: %w", err)
	}

	raw, err := doRetriableJSONRequest(ctx, s.httpClient, s.logger, "POST /narrative-revise", func(ctx context.Context) (*http.Request, error) {
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost,
			s.sidecarURL+"/narrative-revise", bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		httpReq.Header.Set("Content-Type", "application/json")
		return httpReq, nil
	})
	if err != nil {
		return nil, fmt.Errorf("narrative-revise sidecar: %w", err)
	}

	var result models.AntiDetectResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("parse narrative-revise result: %w", err)
	}
	return &result, nil
}
