package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
)

var (
	ErrAgentChapterConflict = errors.New("agent result conflicts with an existing chapter")
	ErrAgentSessionInvalid  = errors.New("agent session is not valid for chapter persistence")
)

func normalizeAgentChapterText(chapterNum int, raw string) (string, string) {
	content := normalizeGeneratedManuscriptEnvelope(raw)
	title := untitledChapterTitle("")
	firstLine, remainder, found := strings.Cut(content, "\n")
	if !found {
		return title, content
	}
	candidate := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(firstLine), "#"))
	if utf8.RuneCountInString(candidate) > 100 {
		return title, content
	}
	extracted := CanonicalChapterTitle(candidate, chapterNum)
	if extracted == candidate {
		return title, content
	}
	if extracted != "" {
		title = extracted
	}
	return title, strings.TrimSpace(remainder)
}

func agentResultMetadata(
	sessionID string,
	minimumQuality float64,
	result models.AgentResult,
) (json.RawMessage, json.RawMessage, error) {
	genParams, err := json.Marshal(map[string]interface{}{
		"source":           "langgraph_agent",
		"agent_session_id": sessionID,
	})
	if err != nil {
		return nil, nil, err
	}
	agentIssues := make([]models.QualityIssue, 0, len(result.QualityIssues))
	for _, issue := range result.QualityIssues {
		if message := strings.TrimSpace(issue); message != "" {
			agentIssues = append(agentIssues, models.QualityIssue{
				Type: "agent_precheck", Severity: "warning", Message: message,
			})
		}
	}
	qualityReport, err := json.Marshal(map[string]interface{}{
		"source":              "langgraph_agent_precheck",
		"agent_score":         result.QualityScore,
		"agent_precheck_pass": result.QualityScore >= minimumQuality,
		"agent_precheck_min":  minimumQuality,
		"overall_score":       result.QualityScore * 10,
		"pass":                false,
		"issues":              agentIssues,
		"generation_control": map[string]interface{}{
			"state":              "pending_unified_review",
			"paused":             false,
			"recommended_action": "run_four_role_quality_review",
		},
	})
	if err != nil {
		return nil, nil, err
	}
	return genParams, qualityReport, nil
}

// PersistAgentChapterResult commits one sidecar draft for the unified four-role
// quality gate. The sidecar score is diagnostic and must not create a separate
// whole-chapter retry budget. It never overwrites a chapter created by another
// task; repeated polls from the same session return the already committed row.
func (s *ChapterService) PersistAgentChapterResult(
	ctx context.Context,
	projectID, sessionID string,
	chapterNum int,
	minimumQuality float64,
	result models.AgentResult,
) (*models.Chapter, error) {
	if strings.TrimSpace(projectID) == "" || strings.TrimSpace(sessionID) == "" {
		return nil, errors.New("project_id and agent session id are required")
	}
	if chapterNum <= 0 {
		return nil, errors.New("chapter_num must be positive")
	}
	if minimumQuality <= 0 {
		minimumQuality = 0.7
	}
	if math.IsNaN(minimumQuality) || math.IsInf(minimumQuality, 0) || minimumQuality > 1 {
		return nil, errors.New("minimum quality must be between 0 and 1")
	}
	if math.IsNaN(result.QualityScore) || math.IsInf(result.QualityScore, 0) ||
		result.QualityScore < 0 || result.QualityScore > 1 {
		return nil, errors.New("agent quality score must be between 0 and 1")
	}
	title, content := normalizeAgentChapterText(chapterNum, result.FinalText)
	if content == "" {
		return nil, errors.New("agent chapter content is empty")
	}
	if utf8.RuneCountInString(content) > 5_000_000 {
		return nil, errors.New("agent chapter content exceeds 5000000 characters")
	}
	summary := strings.TrimSpace(result.ChapterSummary)
	if summary == "" {
		summary = summarizeManualChapterContent(content)
	}
	genParams, qualityReport, err := agentResultMetadata(sessionID, minimumQuality, result)
	if err != nil {
		return nil, fmt.Errorf("build agent chapter metadata: %w", err)
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if err := lockAgentSessionExecutionLease(ctx, tx, projectID); err != nil {
		return nil, err
	}
	// The sidecar result is an external completion signal. Before accepting it,
	// serialize against project lifecycle changes and verify that this session
	// still owns the project writer slot. The transaction remains limited to
	// validation and the chapter write; model calls happen after commit.
	var sessionProjectID string
	if err := tx.QueryRow(ctx,
		`SELECT project_id FROM agent_sessions WHERE id=$1`, sessionID,
	).Scan(&sessionProjectID); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return nil, fmt.Errorf("%w: agent session %s was not found", ErrAgentSessionInvalid, sessionID)
		}
		return nil, fmt.Errorf("load agent session ownership: %w", err)
	}
	if sessionProjectID != projectID {
		return nil, fmt.Errorf("%w: agent session belongs to another project", ErrAgentSessionInvalid)
	}
	var projectStatus string
	if err := tx.QueryRow(ctx,
		`SELECT status FROM projects WHERE id=$1 FOR UPDATE`, projectID,
	).Scan(&projectStatus); err != nil {
		return nil, fmt.Errorf("lock agent chapter project: %w", err)
	}
	if projectStatus != "active" {
		return nil, fmt.Errorf("%w: project is %q", ErrAgentSessionInvalid, projectStatus)
	}
	var sessionStatus, taskType string
	var sessionSyncToken *string
	if err := tx.QueryRow(ctx,
		`SELECT status, task_type, sync_token FROM agent_sessions
		 WHERE id=$1 AND project_id=$2 FOR UPDATE`, sessionID, projectID,
	).Scan(&sessionStatus, &taskType, &sessionSyncToken); err != nil {
		return nil, fmt.Errorf("reload agent session state: %w", err)
	}
	if err := validateAgentSessionExecutionLease(
		agentSessionExecutionLeaseFromContext(ctx), projectID, sessionProjectID,
		taskType, sessionStatus, sessionSyncToken, projectStatus,
	); err != nil {
		return nil, err
	}
	if taskType != "generate_chapter" && taskType != "batch_generate_chapter" {
		return nil, fmt.Errorf("%w: task type %q cannot persist a chapter", ErrAgentSessionInvalid, taskType)
	}
	switch sessionStatus {
	case "starting", "queued", "running", "syncing":
	default:
		return nil, fmt.Errorf("%w: session is already %q", ErrAgentSessionInvalid, sessionStatus)
	}
	if err := prepareChapterInsertionReviewState(
		ctx, tx, projectID, chapterNum,
	); err != nil {
		return nil, err
	}

	chapterID := uuid.New().String()
	wordCount := utf8.RuneCountInString(content)
	var chapter models.Chapter
	err = tx.QueryRow(ctx,
		`INSERT INTO chapters
		    (id, project_id, volume_id, chapter_num, title, content, word_count, summary,
		     gen_params, quality_report, originality_score, genre_compliance_score,
		     genre_violations, status, version, post_process_status, created_at, updated_at)
		 VALUES
		    ($1, $2,
		     (SELECT id FROM volumes
		      WHERE project_id=$2 AND chapter_start<=$3 AND chapter_end>=$3
		      ORDER BY volume_num LIMIT 1),
		     $3, $4, $5, $6, $7, $8, $9, 0, 1.0, '[]', 'draft', 1, 'pending', NOW(), NOW())
		 ON CONFLICT (project_id, chapter_num) DO NOTHING
		 RETURNING id, project_id, volume_id, chapter_num, title, content, word_count,
		           COALESCE(summary, ''), COALESCE(gen_params, '{}'),
		           COALESCE(quality_report, '{}'), COALESCE(originality_score, 0),
		           COALESCE(genre_compliance_score, 1.0), COALESCE(genre_violations, '[]'),
		           status, version, COALESCE(review_comment, ''),
		           COALESCE(post_process_status, 'not_required'), post_process_started_at, post_processed_at,
		           created_at, updated_at`,
		chapterID, projectID, chapterNum, title, content, wordCount, summary, genParams, qualityReport,
	).Scan(
		&chapter.ID, &chapter.ProjectID, &chapter.VolumeID, &chapter.ChapterNum,
		&chapter.Title, &chapter.Content, &chapter.WordCount, &chapter.Summary,
		rawJSONScanner{dst: &chapter.GenParams}, rawJSONScanner{dst: &chapter.QualityReport},
		&chapter.OriginalityScore, &chapter.GenreComplianceScore,
		rawJSONScanner{dst: &chapter.GenreViolations}, &chapter.Status, &chapter.Version,
		&chapter.ReviewComment, &chapter.PostProcessStatus,
		&chapter.PostProcessStartedAt, &chapter.PostProcessedAt, &chapter.CreatedAt, &chapter.UpdatedAt,
	)
	if errors.Is(err, database.ErrNoRows) {
		_ = tx.Rollback(ctx)
		existing, loadErr := s.GetByProjectAndNum(ctx, projectID, chapterNum)
		if loadErr != nil {
			return nil, loadErr
		}
		if existing == nil {
			return nil, ErrAgentChapterConflict
		}
		var metadata map[string]interface{}
		if err := json.Unmarshal(existing.GenParams, &metadata); err != nil {
			return nil, fmt.Errorf("decode existing chapter generation metadata: %w", err)
		}
		if strings.TrimSpace(fmt.Sprint(metadata["agent_session_id"])) != sessionID {
			return nil, fmt.Errorf("%w: chapter %d already exists", ErrAgentChapterConflict, chapterNum)
		}
		if err := s.trackGeneratedChapterWorkflow(ctx, existing); err != nil {
			return nil, err
		}
		return existing, nil
	}
	if err != nil {
		return nil, fmt.Errorf("insert agent chapter: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO chapter_snapshots
		    (id, chapter_id, version, title, content, word_count, summary,
		     gen_params, quality_report, originality_score, source, note, created_at)
		 VALUES ($1, $2, 1, $3, $4, $5, $6, $7, $8, 0,
		         'agent_generated', 'accepted LangGraph agent result', NOW())
		 ON CONFLICT (chapter_id, version, source) DO NOTHING`,
		uuid.New().String(), chapter.ID, chapter.Title, chapter.Content,
		chapter.WordCount, chapter.Summary, chapter.GenParams, chapter.QualityReport,
	); err != nil {
		return nil, fmt.Errorf("snapshot agent chapter: %w", err)
	}
	if err := advanceProjectRAGSourceRevisionForDirectWrite(ctx, tx, projectID); err != nil {
		return nil, fmt.Errorf("advance RAG source revision after agent chapter: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit agent chapter: %w", err)
	}
	if err := s.trackGeneratedChapterWorkflow(ctx, &chapter); err != nil {
		return nil, err
	}
	return &chapter, nil
}
