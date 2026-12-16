package services

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/gateway"
	"github.com/novelbuilder/backend/internal/models"
	"github.com/novelbuilder/backend/internal/workflow"
	"go.uber.org/zap"
)

// AuditService runs multi-dimension chapter audits via the Python sidecar
// and persists results to the audit_reports table.
type AuditService struct {
	db         *database.DB
	sidecarURL string
	httpClient *http.Client
	logger     *zap.Logger
}

var requiredChapterAuditDimensions = [...]string{
	"character_memory", "resource_continuity", "foreshadowing_recovery",
	"outline_deviation", "narrative_pace", "emotional_arc",
	"world_rule_compliance", "timeline_consistency", "pov_consistency",
	"dialogue_naturalness", "scene_description_quality", "conflict_escalation",
	"character_motivation", "tension_management", "hook_strength",
	"subplot_advancement", "relationship_dynamics", "power_system_consistency",
	"geographic_consistency", "prop_continuity", "language_variety",
	"sentence_rhythm", "vocabulary_richness", "cliche_density",
	"ai_pattern_detection", "repetitive_sentence_structure",
	"excessive_summarization", "high_freq_ai_words", "show_vs_tell",
	"sensory_detail", "inner_monologue_quality", "chapter_length_adequacy",
	"ending_hook", "genre_compliance",
}

var narrativeRevisionAuditDimensions = map[string]struct{}{
	"character_memory": {}, "resource_continuity": {}, "foreshadowing_recovery": {},
	"outline_deviation": {}, "world_rule_compliance": {}, "timeline_consistency": {},
	"pov_consistency": {}, "character_motivation": {}, "power_system_consistency": {},
	"geographic_consistency": {}, "prop_continuity": {}, "genre_compliance": {},
}

// AuditReportRequiresNarrativeRevision restricts whole-chapter rewrites to
// hard story-contract failures. Reading experience and AI-style dimensions are
// diagnostics for forward guidance and volume-end sentence cleanup.
func AuditReportRequiresNarrativeRevision(report *models.AuditReport) bool {
	if report == nil {
		return false
	}
	for name, dimension := range report.Dimensions {
		if _, hard := narrativeRevisionAuditDimensions[name]; hard &&
			(!dimension.Passed || dimension.Score < 0.65) {
			return true
		}
	}
	return false
}

type sidecarAuditResult struct {
	Dimensions    map[string]models.AuditDimension `json:"dimensions"`
	OverallScore  float64                          `json:"overall_score"`
	Passed        bool                             `json:"passed"`
	AIProbability float64                          `json:"ai_probability"`
	Issues        []string                         `json:"issues"`
}

func validateSidecarAuditResult(result *sidecarAuditResult) error {
	if result == nil || !finiteUnitScore(result.OverallScore) || !finiteUnitScore(result.AIProbability) {
		return fmt.Errorf("sidecar audit returned invalid overall or AI score")
	}
	if len(result.Dimensions) == 0 || len(result.Dimensions) > 100 {
		return fmt.Errorf("sidecar audit returned an invalid dimension count")
	}
	allPassed := result.OverallScore >= 0.70
	for name, dimension := range result.Dimensions {
		if !finiteUnitScore(dimension.Score) {
			return fmt.Errorf("sidecar audit dimension %s has invalid score", name)
		}
		if !dimension.Passed || dimension.Score < 0.65 {
			allPassed = false
		}
		if len(dimension.Issues) > 10 {
			dimension.Issues = dimension.Issues[:10]
		}
		for index := range dimension.Issues {
			dimension.Issues[index] = truncatePromptRunes(dimension.Issues[index], 2_000)
		}
		result.Dimensions[name] = dimension
	}
	for _, name := range requiredChapterAuditDimensions {
		if _, exists := result.Dimensions[name]; !exists {
			return fmt.Errorf("sidecar audit omitted required dimension %s", name)
		}
	}
	result.Passed = result.Passed && allPassed
	if len(result.Issues) > 100 {
		result.Issues = result.Issues[:100]
	}
	for index := range result.Issues {
		result.Issues[index] = truncatePromptRunes(result.Issues[index], 2_000)
	}
	return nil
}

func finiteUnitScore(score float64) bool {
	return !math.IsNaN(score) && !math.IsInf(score, 0) && score >= 0 && score <= 1
}

func NewAuditService(db *database.DB, sidecarURL string, logger *zap.Logger) *AuditService {
	return &AuditService{
		db:         db,
		sidecarURL: sidecarURL,
		httpClient: &http.Client{Timeout: 240 * time.Second},
		logger:     logger,
	}
}

// RunAudit calls the sidecar /audit/chapter endpoint and persists the report.
// The caller supplies llmCfg (api_key, model, base_url) extracted from the
// currently-configured auditor LLM profile (or default profile).
func (s *AuditService) RunAudit(
	ctx context.Context,
	chapter *models.Chapter,
	projectID string,
	llmCfg map[string]interface{},
	context_ map[string]interface{},
) (*models.AuditReport, error) {
	var evidenceRevision, narrativeRevision, derivedRevision int64
	if err := s.db.QueryRow(ctx,
		`SELECT quality_review_revision, narrative_review_revision, derived_review_revision
		 FROM projects WHERE id=$1`, projectID,
	).Scan(&evidenceRevision, &narrativeRevision, &derivedRevision); err != nil {
		return nil, fmt.Errorf("load audit evidence revision: %w", err)
	}
	if expected, exists := auditContextRevision(context_, "_quality_review_revision"); exists && expected != evidenceRevision {
		return nil, ErrQualityReviewEvidenceChanged
	}
	if expected, exists := auditContextRevision(context_, "_narrative_review_revision"); exists && expected != narrativeRevision {
		return nil, ErrNarrativeReviewEvidenceChanged
	}
	if expected, exists := auditContextRevision(context_, "_derived_review_revision"); exists && expected != derivedRevision {
		return nil, ErrNarrativeReviewEvidenceChanged
	}
	auditSessionID := llmOperationSessionID(
		"audit_chapter", chapter.ID, fmt.Sprintf("version:%d", chapter.Version), chapter.Content,
	)
	ctx = contextWithLLMSession(ctx, llmCfg, auditSessionID)
	llmCfg = ensureContextSessionConfig(ctx, llmCfg, auditSessionID)
	if sessionID := gateway.SessionIDFromContext(ctx); sessionID != "" {
		s.logger.Debug("audit session attached",
			zap.String("chapter_id", chapter.ID),
			zap.String("session_id", sessionID))
	}
	body := map[string]interface{}{
		"chapter_id":      chapter.ID,
		"chapter_version": chapter.Version,
		"project_id":      projectID,
		"chapter_text":    chapter.Content,
		"chapter_num":     chapter.ChapterNum,
		"context":         context_,
		"llm_config":      llmCfg,
	}
	data, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("encode audit request: %w", err)
	}

	raw, err := doRetriableJSONRequest(ctx, s.httpClient, s.logger, "POST /audit/chapter", func(ctx context.Context) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost,
			s.sidecarURL+"/audit/chapter", bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		return req, nil
	})
	if err != nil {
		return nil, fmt.Errorf("audit sidecar: %w", err)
	}

	var result sidecarAuditResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("parse audit result: %w", err)
	}
	if err := validateSidecarAuditResult(&result); err != nil {
		return nil, err
	}

	// Persist only if the exact audited chapter version is still current.
	dimsJSON, err := json.Marshal(result.Dimensions)
	if err != nil {
		return nil, fmt.Errorf("encode audit dimensions: %w", err)
	}
	issuesJSON, err := json.Marshal(result.Issues)
	if err != nil {
		return nil, fmt.Errorf("encode audit issues: %w", err)
	}
	var genreComplianceScore float64 = 1.0
	var genreViolations []string
	if gc, ok := result.Dimensions["genre_compliance"]; ok {
		genreComplianceScore = gc.Score
		genreViolations = gc.Issues
	}
	genreViolJSON, err := json.Marshal(genreViolations)
	if err != nil {
		return nil, fmt.Errorf("encode genre violations: %w", err)
	}
	var reportID string
	var revisionCount int
	var createdAt time.Time
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	var currentEvidenceRevision, currentNarrativeRevision, currentDerivedRevision int64
	if err := tx.QueryRow(ctx,
		`SELECT quality_review_revision, narrative_review_revision, derived_review_revision
		 FROM projects WHERE id=$1 FOR UPDATE`, projectID,
	).Scan(&currentEvidenceRevision, &currentNarrativeRevision, &currentDerivedRevision); err != nil {
		return nil, err
	}
	if currentEvidenceRevision != evidenceRevision {
		return nil, ErrQualityReviewEvidenceChanged
	}
	if currentNarrativeRevision != narrativeRevision {
		return nil, ErrNarrativeReviewEvidenceChanged
	}
	if currentDerivedRevision != derivedRevision {
		return nil, ErrNarrativeReviewEvidenceChanged
	}
	var currentProjectID string
	var currentVersion int
	if err := tx.QueryRow(ctx,
		`SELECT project_id, version FROM chapters WHERE id=$1 FOR UPDATE`, chapter.ID).
		Scan(&currentProjectID, &currentVersion); err != nil {
		return nil, err
	}
	if currentProjectID != projectID || currentVersion != chapter.Version {
		return nil, workflow.ErrOptimisticLock
	}
	if err := invalidateNarrativeReviewsFromChapter(
		ctx, tx, projectID, chapter.ChapterNum,
	); err != nil {
		return nil, err
	}
	if err := tx.QueryRow(ctx,
		`SELECT narrative_review_revision FROM projects WHERE id=$1`, projectID,
	).Scan(&narrativeRevision); err != nil {
		return nil, fmt.Errorf("load post-audit narrative revision: %w", err)
	}
	if err := bumpDerivedReviewRevision(ctx, tx, projectID); err != nil {
		return nil, err
	}
	err = tx.QueryRow(ctx,
		`INSERT INTO audit_reports
			(id, chapter_id, chapter_version, project_id, dimensions, overall_score, passed, ai_probability, issues, revision_count, evidence_revision, narrative_revision, created_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9,
		   COALESCE((SELECT revision_count+1 FROM audit_reports
		             WHERE chapter_id=$2 AND chapter_version=$3
		             ORDER BY revision_count DESC LIMIT 1), 0), $10, $11,
		   NOW())
		 RETURNING id, revision_count, created_at`,
		uuid.New().String(), chapter.ID, chapter.Version, projectID, dimsJSON, result.OverallScore,
		result.Passed, result.AIProbability, issuesJSON, evidenceRevision, narrativeRevision,
	).Scan(&reportID, &revisionCount, &createdAt)
	if err != nil {
		return nil, fmt.Errorf("save audit report: %w", err)
	}
	updated, err := tx.Exec(ctx,
		`UPDATE chapters
		 SET genre_compliance_score=$1, genre_violations=$2, updated_at=NOW()
		 WHERE id=$3 AND version=$4`,
		genreComplianceScore, genreViolJSON, chapter.ID, chapter.Version)
	if err != nil {
		return nil, err
	}
	if updated.RowsAffected() == 0 {
		return nil, workflow.ErrOptimisticLock
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}

	return &models.AuditReport{
		ID:                reportID,
		ChapterID:         chapter.ID,
		ChapterVersion:    chapter.Version,
		ProjectID:         projectID,
		Dimensions:        result.Dimensions,
		OverallScore:      result.OverallScore,
		Passed:            result.Passed,
		AIProbability:     result.AIProbability,
		Issues:            result.Issues,
		RevisionCount:     revisionCount,
		EvidenceRevision:  evidenceRevision,
		NarrativeRevision: narrativeRevision,
		CreatedAt:         createdAt,
	}, nil
}

// GetLatestReport returns the most recent audit report for a chapter.
func (s *AuditService) GetLatestReport(ctx context.Context, chapterID string) (*models.AuditReport, error) {
	var r models.AuditReport
	var dimsJSON, issuesJSON []byte
	err := s.db.QueryRow(ctx,
		`SELECT ar.id, ar.chapter_id, ar.chapter_version, ar.project_id, ar.dimensions, ar.overall_score, ar.passed,
		        ar.ai_probability, ar.issues, ar.revision_count, ar.evidence_revision,
		        ar.narrative_revision, ar.created_at
		 FROM audit_reports ar
		 JOIN chapters ch ON ch.id=ar.chapter_id AND ch.version=ar.chapter_version
			 WHERE ar.chapter_id=$1
			   AND `+auditReportEvidenceCurrentSQL("ar", "ch")+`
		 ORDER BY ar.revision_count DESC, ar.created_at DESC LIMIT 1`, chapterID).
		Scan(&r.ID, &r.ChapterID, &r.ChapterVersion, &r.ProjectID, &dimsJSON,
			&r.OverallScore, &r.Passed, &r.AIProbability, &issuesJSON,
			&r.RevisionCount, &r.EvidenceRevision, &r.NarrativeRevision, &r.CreatedAt)
	if err != nil {
		if err == database.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	if err := json.Unmarshal(dimsJSON, &r.Dimensions); err != nil {
		return nil, fmt.Errorf("decode audit dimensions for chapter %s: %w", chapterID, err)
	}
	if err := json.Unmarshal(issuesJSON, &r.Issues); err != nil {
		return nil, fmt.Errorf("decode audit issues for chapter %s: %w", chapterID, err)
	}
	return &r, nil
}

func auditContextRevision(contextPayload map[string]interface{}, key string) (int64, bool) {
	if contextPayload == nil {
		return 0, false
	}
	value, exists := contextPayload[key]
	if !exists {
		return 0, false
	}
	switch typed := value.(type) {
	case int64:
		return typed, true
	case int:
		return int64(typed), true
	case float64:
		if typed == math.Trunc(typed) {
			return int64(typed), true
		}
	}
	return 0, false
}
