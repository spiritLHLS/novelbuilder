package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
	"github.com/novelbuilder/backend/internal/workflow"
	"go.uber.org/zap"
)

const manualChapterChangeSummary = "人工修改章节正文/标题；后续蓝图、伏笔、角色状态、时间线和章节必须重新检查一致性"

func encodeChapterChangeSnapshot(
	chapterNum int,
	title, content, summary string,
	version int,
) (json.RawMessage, error) {
	encoded, err := json.Marshal(map[string]interface{}{
		"chapter_num": chapterNum,
		"title":       title,
		"content":     content,
		"version":     version,
		"summary":     summary,
	})
	if err != nil {
		return nil, err
	}
	return encoded, nil
}

func supersedeManualChapterMemoryTx(
	ctx context.Context,
	tx *database.Tx,
	projectID, chapterID string,
) error {
	_, err := tx.Exec(ctx,
		`UPDATE change_events
		 SET status='obsolete', updated_at=NOW()
		 WHERE project_id=$1 AND entity_type='chapter' AND entity_id=$2
		   AND change_summary=$3 AND status<>'obsolete'`,
		projectID, chapterID, manualChapterChangeSummary,
	)
	return err
}

func (s *ChapterService) CreateSnapshot(ctx context.Context, chapterID, source, note string) error {
	_, err := s.db.Exec(ctx,
		`INSERT INTO chapter_snapshots
		    (id, chapter_id, version, title, content, word_count, summary, gen_params, quality_report, originality_score, source, note, created_at)
		 SELECT $1, id, version, title, content, word_count, summary, gen_params, quality_report, originality_score, $3, $4, NOW()
		 FROM chapters WHERE id = $2
		 ON CONFLICT (chapter_id, version, source) DO NOTHING`,
		uuid.New().String(), chapterID, source, note)
	return err
}

func (s *ChapterService) createSnapshotForVersion(
	ctx context.Context,
	chapterID string,
	version int,
	source, note string,
) error {
	result, err := s.db.Exec(ctx,
		`INSERT INTO chapter_snapshots
		    (id, chapter_id, version, title, content, word_count, summary, gen_params, quality_report, originality_score, source, note, created_at)
		 SELECT $1, id, version, title, content, word_count, summary, gen_params, quality_report, originality_score, $4, $5, NOW()
		 FROM chapters WHERE id = $2 AND version = $3
		 ON CONFLICT (chapter_id, version, source) DO NOTHING`,
		uuid.New().String(), chapterID, version, source, note)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		var exists bool
		if err := s.db.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM chapter_snapshots WHERE chapter_id=$1 AND version=$2 AND source=$3)`,
			chapterID, version, source,
		).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return workflow.ErrOptimisticLock
		}
	}
	return nil
}

func (s *ChapterService) ListSnapshots(ctx context.Context, chapterID string, limit int) ([]models.ChapterSnapshot, error) {
	if limit <= 0 {
		limit = 20
	}
	limit = min(limit, 200)
	rows, err := s.db.Query(ctx,
		`SELECT id, chapter_id, version, title, content, word_count, summary,
		        COALESCE(gen_params, '{}'), COALESCE(quality_report, '{}'), originality_score, source, note, created_at
		 FROM chapter_snapshots
		 WHERE chapter_id = $1
		 ORDER BY created_at DESC, id DESC
		 LIMIT $2`, chapterID, limit)
	if err != nil {
		return nil, fmt.Errorf("list snapshots: %w", err)
	}
	defer rows.Close()
	out := make([]models.ChapterSnapshot, 0, limit)
	for rows.Next() {
		var it models.ChapterSnapshot
		if err := rows.Scan(&it.ID, &it.ChapterID, &it.Version, &it.Title, &it.Content,
			&it.WordCount, &it.Summary, rawJSONScanner{dst: &it.GenParams},
			rawJSONScanner{dst: &it.QualityReport}, &it.OriginalityScore,
			&it.Source, &it.Note, &it.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

func (s *ChapterService) RestoreFromSnapshot(ctx context.Context, chapterID, snapshotID string, expectedVersion int) (*models.Chapter, error) {
	if expectedVersion <= 0 {
		return nil, workflow.ErrOptimisticLock
	}
	if err := s.CheckChapterMutable(ctx, chapterID); err != nil {
		return nil, err
	}
	var snapshot models.ChapterSnapshot
	err := s.db.QueryRow(ctx,
		`SELECT id, chapter_id, version, title, content, word_count, summary,
		        COALESCE(gen_params, '{}'), COALESCE(quality_report, '{}'), originality_score, source, note, created_at
		 FROM chapter_snapshots
		 WHERE id = $1 AND chapter_id = $2`, snapshotID, chapterID).Scan(
		&snapshot.ID, &snapshot.ChapterID, &snapshot.Version, &snapshot.Title,
		&snapshot.Content, &snapshot.WordCount, &snapshot.Summary, rawJSONScanner{dst: &snapshot.GenParams},
		rawJSONScanner{dst: &snapshot.QualityReport},
		&snapshot.OriginalityScore, &snapshot.Source, &snapshot.Note, &snapshot.CreatedAt)
	if err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	var chapterNum, currentVersion int
	var projectID string
	var currentTitle, currentContent, currentSummary string
	var currentGenParams json.RawMessage
	if err := s.db.QueryRow(ctx,
		`SELECT project_id, chapter_num, version, title, content, COALESCE(summary, ''), COALESCE(gen_params, '{}')
		 FROM chapters WHERE id=$1`, chapterID,
	).Scan(&projectID, &chapterNum, &currentVersion, &currentTitle, &currentContent, &currentSummary,
		rawJSONScanner{dst: &currentGenParams}); err != nil {
		return nil, err
	}
	if currentVersion != expectedVersion {
		return nil, workflow.ErrOptimisticLock
	}
	restoredGenParams := restoredChapterSnapshotGenParams(snapshot.GenParams, currentGenParams)
	oldSnapshot, err := encodeChapterChangeSnapshot(
		chapterNum, currentTitle, currentContent, currentSummary, expectedVersion,
	)
	if err != nil {
		return nil, fmt.Errorf("encode pre-restore chapter change event: %w", err)
	}
	newSnapshot, err := encodeChapterChangeSnapshot(
		chapterNum, snapshot.Title, snapshot.Content, snapshot.Summary, expectedVersion+1,
	)
	if err != nil {
		return nil, fmt.Errorf("encode restored chapter change event: %w", err)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	if err := lockChapterContentRevisionTx(ctx, tx, projectID, chapterID, expectedVersion); err != nil {
		return nil, err
	}
	snapshotResult, err := tx.Exec(ctx,
		`INSERT INTO chapter_snapshots
		    (id, chapter_id, version, title, content, word_count, summary, gen_params, quality_report, originality_score, source, note, created_at)
		 SELECT $1, id, version, title, content, word_count, summary, gen_params, quality_report, originality_score,
		        'before_restore', $3, NOW()
		 FROM chapters WHERE id = $2 AND version = $4`,
		uuid.New().String(), chapterID, fmt.Sprintf("restore to snapshot %s", snapshotID), expectedVersion)
	if err != nil {
		return nil, err
	}
	if snapshotResult.RowsAffected() == 0 {
		return nil, workflow.ErrOptimisticLock
	}
	if err := clearChapterDerivedStateTx(ctx, tx, chapterID); err != nil {
		return nil, err
	}
	if _, err := rollbackChapterSettlementTx(ctx, tx, chapterID); err != nil {
		return nil, mapChapterMutationError(err)
	}
	restoredGenParams, reviewRevision, err := stampHumanChapterRevision(ctx, tx, chapterID, restoredGenParams, expectedVersion+1, "snapshot_restore")
	if err != nil {
		return nil, err
	}

	var ch models.Chapter
	err = tx.QueryRow(ctx,
		`UPDATE chapters
		 SET title = $1,
		     content = $2,
			     word_count = $3,
			     summary = $4,
			     gen_params = $5::jsonb,
		     quality_report = '{}',
		     originality_score = 0,
		     genre_compliance_score = 1.0,
		     genre_violations = '[]',
		     status = 'needs_recheck',
			     post_process_status = 'pending',
			     post_process_attempt_id = NULL,
			     post_process_task_id = NULL,
		     post_process_started_at = NULL,
		     post_processed_at = NULL,
		     version = version + 1,
		     updated_at = NOW()
			 WHERE id = $6 AND version = $7
		 RETURNING id, project_id, volume_id, chapter_num, title, content, word_count, COALESCE(summary, ''),
		           COALESCE(gen_params, '{}'), COALESCE(quality_report, '{}'), COALESCE(originality_score, 0),
		           COALESCE(genre_compliance_score, 1.0), COALESCE(genre_violations, '[]'),
		           status, version, COALESCE(review_comment, ''),
		           COALESCE(post_process_status, 'not_required'), post_process_started_at, post_processed_at,
		           created_at, updated_at`,
		snapshot.Title, snapshot.Content, snapshot.WordCount, snapshot.Summary,
		string(restoredGenParams), chapterID, expectedVersion).Scan(
		&ch.ID, &ch.ProjectID, &ch.VolumeID, &ch.ChapterNum, &ch.Title, &ch.Content,
		&ch.WordCount, &ch.Summary,
		rawJSONScanner{dst: &ch.GenParams},
		rawJSONScanner{dst: &ch.QualityReport},
		&ch.OriginalityScore,
		&ch.GenreComplianceScore,
		rawJSONScanner{dst: &ch.GenreViolations},
		&ch.Status, &ch.Version, &ch.ReviewComment, &ch.PostProcessStatus,
		&ch.PostProcessStartedAt, &ch.PostProcessedAt, &ch.CreatedAt, &ch.UpdatedAt)
	if err != nil {
		return nil, err
	}
	ch.QualityReviewRevision = reviewRevision
	markChapterReviewStale(&ch)
	if ch.VolumeID != nil {
		if err := s.updateVolumeArcSummaryByVolumeWithExecutor(ctx, tx, ch.ProjectID, *ch.VolumeID); err != nil {
			return nil, err
		}
	}
	// Treat every direct human chapter edit as a durable narrative-memory event.
	// Future blueprint/chapter prompts consume this ledger, while the existing
	// derived-state invalidation above forces affected reviews to be rebuilt.
	if err := supersedeManualChapterMemoryTx(ctx, tx, ch.ProjectID, ch.ID); err != nil {
		return nil, fmt.Errorf("supersede prior manual chapter memory: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO change_events
		    (id, project_id, entity_type, entity_id, change_summary, old_snapshot, new_snapshot, status, created_at, updated_at)
		 VALUES ($1,$2,'chapter',$3,$4,$5,$6,'analyzed',NOW(),NOW())`,
		uuid.New().String(), ch.ProjectID, ch.ID,
		manualChapterChangeSummary,
		nullJSON(oldSnapshot), nullJSON(newSnapshot)); err != nil {
		return nil, fmt.Errorf("record manual chapter change event: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	s.invalidateChapterCaches(ctx, &ch)
	return &ch, nil
}

func restoredChapterSnapshotGenParams(snapshot, current json.RawMessage) json.RawMessage {
	switch strings.TrimSpace(string(snapshot)) {
	case "", "null", "{}":
		if currentValue := strings.TrimSpace(string(current)); currentValue != "" && currentValue != "null" {
			return current
		}
		return json.RawMessage(`{}`)
	default:
		return snapshot
	}
}

type humanChapterRevision struct {
	ChapterVersion        int    `json:"chapter_version"`
	QualityReviewRevision int64  `json:"quality_review_revision"`
	Source                string `json:"source"`
}

// Lock in the same project-before-chapter order as review and publication
// mutations. PostgreSQL INSERT ... SELECT does not lock its source row, so the
// version must be checked under a row lock before inserting a unique snapshot.
func lockChapterContentRevisionTx(ctx context.Context, tx *database.Tx, projectID, chapterID string, expectedVersion int) error {
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return workflow.ErrOptimisticLock
		}
		return err
	}
	var version int
	var status, postProcess string
	if err := tx.QueryRow(ctx, `SELECT version,status,COALESCE(post_process_status,'not_required')
		FROM chapters WHERE id=$1 AND project_id=$2 FOR UPDATE`, chapterID, projectID).
		Scan(&version, &status, &postProcess); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return workflow.ErrOptimisticLock
		}
		return err
	}
	if version != expectedVersion {
		return workflow.ErrOptimisticLock
	}
	if status == "deleting" || postProcess == "processing" {
		return ErrChapterMutationBusy
	}
	return nil
}

// A human-selected manuscript is a valid rewrite source for this exact content
// version and creative-evidence boundary. Later canon or upstream mutations
// invalidate this marker through the same version/revision fences as reviews.
func stampHumanChapterRevision(ctx context.Context, tx *database.Tx, chapterID string, raw json.RawMessage, version int, source string) (json.RawMessage, int64, error) {
	var revision int64
	if err := tx.QueryRow(ctx, `SELECT `+shortReviewEvidenceMinimumRevisionSQL("chapter")+`
		FROM chapters chapter WHERE chapter.id=$1`, chapterID).Scan(&revision); err != nil {
		return nil, 0, err
	}
	params := make(map[string]interface{})
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return nil, 0, fmt.Errorf("decode human chapter metadata: %w", err)
		}
	}
	if params == nil {
		params = make(map[string]interface{})
	}
	params["human_revision"] = humanChapterRevision{ChapterVersion: version, QualityReviewRevision: revision, Source: source}
	encoded, err := json.Marshal(params)
	return encoded, revision, err
}

func (s *ChapterService) UpdateContent(ctx context.Context, id, content, status string) (*models.Chapter, error) {
	return s.updateContentWithUsage(ctx, id, content, status, 0, 0, nil, 0, nil)
}

func (s *ChapterService) updateContentWithUsage(
	ctx context.Context,
	id, content, status string,
	inputTokens, outputTokens int,
	genParams json.RawMessage,
	expectedVersion int,
	title *string,
	outlineEvents ...string,
) (*models.Chapter, error) {
	if strings.TrimSpace(content) == "" {
		return nil, errors.New("content cannot be empty")
	}
	if err := s.CheckChapterMutable(ctx, id); err != nil {
		return nil, err
	}
	wordCount := utf8.RuneCountInString(content)
	var projectID string
	var currentVersion int
	if err := s.db.QueryRow(ctx, `SELECT project_id, version FROM chapters WHERE id = $1`, id).
		Scan(&projectID, &currentVersion); err != nil {
		return nil, err
	}
	if expectedVersion > 0 && currentVersion != expectedVersion {
		return nil, workflow.ErrOptimisticLock
	}
	if expectedVersion <= 0 {
		expectedVersion = currentVersion
	}
	if err := checkOperationTaskLease(ctx, s.db, projectID); err != nil {
		return nil, err
	}
	summary, err := s.generateSummaryWithOutline(ctx, projectID, content, strings.Join(outlineEvents, "\n"))
	if err != nil {
		return nil, fmt.Errorf("generate updated chapter summary: %w", err)
	}
	if status == "" {
		status = "draft"
	}
	genParamsJSON := ""
	if len(genParams) > 0 {
		if !json.Valid(genParams) {
			return nil, errors.New("generation metadata must be valid JSON")
		}
		genParamsJSON = string(genParams)
	}
	pendingQualityJSON := pendingChapterQualityReport(
		expectedVersion+1, chapterQualityAttemptFromContext(ctx),
		ProjectGenerationSettingsFromContext(ctx).Quality.ChapterFinalAttempts,
	)
	var titleValue interface{}
	if title != nil {
		if normalized := strings.TrimSpace(*title); normalized != "" {
			titleValue = normalized
		}
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if err := lockOperationTaskLease(ctx, tx, projectID); err != nil {
		return nil, err
	}
	// A lease prevents a cancelled worker from committing. A valid worker
	// must also own the draft it read, including between quality attempts.
	if task := operationTaskFromContext(ctx); task.Type == "chapter_regenerate" && task.ID != "" {
		var raw json.RawMessage
		if err := tx.QueryRow(ctx, `SELECT payload FROM task_queue WHERE id=$1`, task.ID).
			Scan(rawJSONScanner{dst: &raw}); err != nil {
			return nil, fmt.Errorf("read regeneration checkpoint: %w", err)
		}
		var payload models.ChapterRegenerateTaskPayload
		if err := json.Unmarshal(raw, &payload); err != nil {
			return nil, fmt.Errorf("decode regeneration checkpoint: %w", err)
		}
		if payload.ChapterID != id || payload.RegenerationVersion() != expectedVersion {
			return nil, NonRetryableTaskError(workflow.ErrOptimisticLock)
		}
	}
	if err := lockChapterContentRevisionTx(ctx, tx, projectID, id, expectedVersion); err != nil {
		return nil, err
	}
	if err := clearChapterDerivedStateTx(ctx, tx, id); err != nil {
		return nil, err
	}
	if _, err := rollbackChapterSettlementTx(ctx, tx, id); err != nil {
		return nil, mapChapterMutationError(err)
	}

	var ch models.Chapter
	err = tx.QueryRow(ctx,
		`UPDATE chapters
		 SET content = $1,
		     title = COALESCE($11, title),
		     word_count = $2,
		     summary = $3,
		     status = $4,
		     quality_report = $10,
		     originality_score = 0,
		     genre_compliance_score = 1.0,
		     genre_violations = '[]',
			     post_process_status = 'pending',
			     post_process_attempt_id = NULL,
			     post_process_task_id = NULL,
		     post_process_started_at = NULL,
		     post_processed_at = NULL,
			     input_tokens = input_tokens + $6,
			     output_tokens = output_tokens + $7,
			     gen_params = CASE WHEN $8::text = '' THEN gen_params ELSE $8::jsonb END,
			     version = version + 1,
		     updated_at = NOW()
		 WHERE id = $5 AND version = $9
		 RETURNING id, project_id, volume_id, chapter_num, title, content, word_count, COALESCE(summary, ''),
		           COALESCE(gen_params, '{}'), COALESCE(quality_report, '{}'), COALESCE(originality_score, 0),
		           COALESCE(genre_compliance_score, 1.0), COALESCE(genre_violations, '[]'),
		           status, version, COALESCE(review_comment, ''),
		           COALESCE(post_process_status, 'not_required'), post_process_started_at, post_processed_at,
		           created_at, updated_at`,
		content, wordCount, summary, status, id, inputTokens, outputTokens, genParamsJSON, expectedVersion,
		pendingQualityJSON, titleValue).Scan(
		&ch.ID, &ch.ProjectID, &ch.VolumeID, &ch.ChapterNum, &ch.Title, &ch.Content,
		&ch.WordCount, &ch.Summary,
		rawJSONScanner{dst: &ch.GenParams},
		rawJSONScanner{dst: &ch.QualityReport},
		&ch.OriginalityScore,
		&ch.GenreComplianceScore,
		rawJSONScanner{dst: &ch.GenreViolations},
		&ch.Status, &ch.Version, &ch.ReviewComment, &ch.PostProcessStatus,
		&ch.PostProcessStartedAt, &ch.PostProcessedAt, &ch.CreatedAt, &ch.UpdatedAt)
	if errors.Is(err, database.ErrNoRows) {
		return nil, workflow.ErrOptimisticLock
	}
	if err != nil {
		return nil, err
	}
	if ch.VolumeID != nil {
		if err := s.updateVolumeArcSummaryByVolumeWithExecutor(ctx, tx, ch.ProjectID, *ch.VolumeID); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	s.invalidateChapterCaches(ctx, &ch)
	return &ch, nil
}

func summarizeManualChapterContent(content string) string {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return ""
	}

	parts := strings.FieldsFunc(trimmed, func(r rune) bool {
		return r == '\n' || r == '\r'
	})
	paragraphs := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		paragraphs = append(paragraphs, part)
	}
	if len(paragraphs) == 0 {
		paragraphs = append(paragraphs, trimmed)
	}

	indices := []int{0, len(paragraphs) / 2, len(paragraphs) - 1}
	selected := make([]string, 0, 3)
	seen := map[int]bool{}
	for _, index := range indices {
		if index < 0 || index >= len(paragraphs) || seen[index] {
			continue
		}
		seen[index] = true
		selected = append(selected, boundedSummaryText(paragraphs[index], 110))
	}
	summary := strings.Join(selected, " / ")
	runes := []rune(summary)
	if len(runes) > 360 {
		return string(runes[:360]) + "..."
	}
	return summary
}

func normalizeGeneratedChapterSummary(content, summary string) string {
	summary = stripGeneratedSummaryHeading(summary)
	if summary == "" {
		return summarizeManualChapterContent(content)
	}
	if strings.Contains(summary, "【中段待模型归纳】") {
		return summarizeManualChapterContent(content)
	}
	if summaryHasUnsupportedTemporalClaim(content, summary) {
		return summarizeManualChapterContent(content)
	}
	if utf8.RuneCountInString(content) >= 2_000 && utf8.RuneCountInString(summary) < 180 {
		return summarizeManualChapterContent(content)
	}
	normalize := func(value string) string {
		return strings.Join(strings.Fields(value), "")
	}
	contentPrefix := []rune(normalize(content))
	if len(contentPrefix) > 80 {
		contentPrefix = contentPrefix[:80]
	}
	if len(contentPrefix) >= 40 && strings.HasPrefix(normalize(summary), string(contentPrefix)) {
		return summarizeManualChapterContent(content)
	}
	if compact := canonicalChapterMemorySummary(summary); compact != "" {
		return boundedSummaryText(compact, 900)
	}
	return summarizeManualChapterContent(content)
}

// boundedSummaryText is for persisted narrative memory. Unlike the context
// transport digest, it never writes an internal batching marker into a summary
// that later chapters or users will read as story state.
func boundedSummaryText(text string, limit int) string {
	text = strings.TrimSpace(text)
	if limit <= 0 || utf8.RuneCountInString(text) <= limit {
		return text
	}
	runes := []rune(text)
	head := limit * 2 / 3
	tail := limit - head
	return strings.TrimSpace(string(runes[:head])) + "……" + strings.TrimSpace(string(runes[len(runes)-tail:]))
}

func stripGeneratedSummaryHeading(summary string) string {
	summary = strings.TrimSpace(summary)
	if summary == "" {
		return ""
	}
	lines := strings.Split(summary, "\n")
	first := strings.Trim(strings.TrimSpace(lines[0]), "#* ")
	if utf8.RuneCountInString(first) > 40 || !strings.HasPrefix(first, "第") || !strings.Contains(first, "章") {
		return summary
	}
	if !strings.Contains(first, "摘要") && !strings.Contains(first, "概述") &&
		!strings.Contains(first, "总结") && !strings.HasSuffix(first, "章") {
		return summary
	}
	return strings.TrimSpace(strings.Join(lines[1:], "\n"))
}

func summaryHasUnsupportedTemporalClaim(content, summary string) bool {
	groups := [][]string{
		{"次日", "翌日", "第二天", "隔日"},
		{"次晨", "翌晨", "第二天早上", "第二天清晨"},
	}
	for _, group := range groups {
		summaryHasMarker := false
		contentHasMarker := false
		for _, marker := range group {
			summaryHasMarker = summaryHasMarker || strings.Contains(summary, marker)
			contentHasMarker = contentHasMarker || strings.Contains(content, marker)
		}
		if summaryHasMarker && !contentHasMarker {
			return true
		}
	}
	return false
}

func (s *ChapterService) UpdateManualContent(ctx context.Context, id, title, content string, version int) (*models.Chapter, error) {
	return s.updateManualContentWithFinalizer(ctx, id, title, content, version, nil)
}

// UpdateManualChapter keeps a corrected summary on the same revision as the
// manuscript. An omitted override continues to use the normal model summary.
func (s *ChapterService) UpdateManualChapter(ctx context.Context, id string, req models.UpdateChapterContentRequest) (*models.Chapter, error) {
	return s.updateManualChapter(ctx, id, req, nil)
}

func isDeterministicConstraintNormalization(
	currentContent, nextContent string,
	genParams json.RawMessage,
) bool {
	req, err := decodeChapterGenerationRequest(genParams)
	if err != nil || req.ManuscriptConstraints == nil {
		return false
	}
	currentContent = strings.TrimSpace(currentContent)
	nextContent = strings.TrimSpace(nextContent)
	normalized := normalizeGeneratedManuscriptForConstraints(
		currentContent, req.ManuscriptConstraints,
	)
	return normalized != currentContent && normalized == nextContent
}

type manualChapterUpdateFinalizer func(context.Context, *database.Tx, *models.Chapter) error

func (s *ChapterService) updateManualContentWithFinalizer(
	ctx context.Context,
	id, title, content string,
	version int,
	finalize manualChapterUpdateFinalizer,
) (*models.Chapter, error) {
	return s.updateManualChapter(ctx, id, models.UpdateChapterContentRequest{
		Title: title, Content: content, Version: version,
	}, finalize)
}

func (s *ChapterService) updateManualChapter(
	ctx context.Context, id string, req models.UpdateChapterContentRequest,
	finalize manualChapterUpdateFinalizer,
) (*models.Chapter, error) {
	content := strings.TrimSpace(req.Content)
	title := strings.TrimSpace(req.Title)
	version := req.Version
	override := ""
	if req.SummaryOverride != nil {
		override = strings.TrimSpace(*req.SummaryOverride)
		if override == "" || utf8.RuneCountInString(override) > 900 || strings.ContainsRune(override, 0) {
			return nil, fmt.Errorf("%w: 章节摘要须为 1 到 900 字的有效文本", ErrInvalidChapterContent)
		}
	}
	if content == "" || utf8.RuneCountInString(content) > 5_000_000 {
		return nil, fmt.Errorf("%w: content must contain between 1 and 5000000 characters", ErrInvalidChapterContent)
	}
	if utf8.RuneCountInString(title) > 200 {
		return nil, fmt.Errorf("%w: title must not exceed 200 characters", ErrInvalidChapterContent)
	}
	if err := s.CheckChapterMutable(ctx, id); err != nil {
		return nil, err
	}
	var projectID, currentTitle, currentContent, currentSummary string
	var currentGenParams json.RawMessage
	var chapterNum, currentVersion int
	if err := s.db.QueryRow(ctx,
		`SELECT project_id, chapter_num, version, title, content, COALESCE(summary, ''),
		        COALESCE(gen_params, '{}')
		 FROM chapters WHERE id=$1`, id,
	).Scan(
		&projectID, &chapterNum, &currentVersion, &currentTitle, &currentContent, &currentSummary,
		rawJSONScanner{dst: &currentGenParams},
	); err != nil {
		return nil, err
	}
	if currentVersion != version {
		return nil, workflow.ErrOptimisticLock
	}
	if title == "" {
		title = currentTitle
	}
	// Saving an unchanged draft must not consume a revision, invalidate a
	// passing review, roll back settled story state or call the model.
	if finalize == nil && title == currentTitle && content == currentContent &&
		(req.SummaryOverride == nil || override == strings.TrimSpace(currentSummary)) {
		return s.Get(ctx, id)
	}
	wordCount := utf8.RuneCountInString(content)
	deterministicNormalization := isDeterministicConstraintNormalization(
		currentContent, content, currentGenParams,
	)
	summary := strings.TrimSpace(currentSummary)
	if req.SummaryOverride != nil {
		summary = override
	} else if summary == "" || (!deterministicNormalization && content != currentContent) {
		summary = summarizeManualChapterContent(content)
	}
	// Summary generation is a remote call, so keep it before the transaction.
	// The snapshot/update predicates below recheck the version after it returns.
	if s.ai != nil && req.SummaryOverride == nil && !deterministicNormalization &&
		(content != currentContent || strings.TrimSpace(currentSummary) == "") {
		generatedSummary, summaryErr := s.generateSummary(ctx, projectID, content)
		if summaryErr != nil {
			s.logger.Warn("manual chapter summary generation skipped", zap.Error(summaryErr))
		} else {
			summary = normalizeGeneratedChapterSummary(content, generatedSummary)
		}
	}
	oldSnapshot, err := encodeChapterChangeSnapshot(
		chapterNum, currentTitle, currentContent, currentSummary, currentVersion,
	)
	if err != nil {
		return nil, fmt.Errorf("encode previous manual chapter state: %w", err)
	}
	newSnapshot, err := encodeChapterChangeSnapshot(
		chapterNum, title, content, summary, version+1,
	)
	if err != nil {
		return nil, fmt.Errorf("encode manual chapter change event: %w", err)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	if err := lockChapterContentRevisionTx(ctx, tx, projectID, id, version); err != nil {
		return nil, err
	}
	snapshotResult, err := tx.Exec(ctx,
		`INSERT INTO chapter_snapshots
		    (id, chapter_id, version, title, content, word_count, summary, gen_params, quality_report, originality_score, source, note, created_at)
		 SELECT $1, id, version, title, content, word_count, summary, gen_params, quality_report, originality_score,
		        'before_manual_edit', 'before manual chapter edit', NOW()
		 FROM chapters WHERE id = $2 AND version = $3`,
		uuid.New().String(), id, version,
	)
	if err != nil {
		return nil, err
	}
	if snapshotResult.RowsAffected() == 0 {
		return nil, workflow.ErrOptimisticLock
	}
	if err := clearChapterDerivedStateTx(ctx, tx, id); err != nil {
		return nil, err
	}
	if _, err := rollbackChapterSettlementTx(ctx, tx, id); err != nil {
		return nil, mapChapterMutationError(err)
	}
	humanParams, reviewRevision, err := stampHumanChapterRevision(ctx, tx, id, currentGenParams, version+1, "manual_edit")
	if err != nil {
		return nil, err
	}

	var ch models.Chapter
	err = tx.QueryRow(ctx,
		`UPDATE chapters
		 SET title = $1,
		     content = $2,
		     word_count = $3,
		     summary = $4,
		     gen_params = $7::jsonb,
		     quality_report = '{}',
		     originality_score = 0,
		     genre_compliance_score = 1.0,
		     genre_violations = '[]',
		     post_process_status = 'pending',
		     post_process_attempt_id = NULL,
		     post_process_task_id = NULL,
		     post_process_started_at = NULL,
		     post_processed_at = NULL,
		     status = CASE
		         WHEN status IN ('approved', 'pending_review', 'needs_recheck') THEN 'needs_recheck'
		         ELSE 'draft'
		     END,
		     version = version + 1,
		     updated_at = NOW()
		 WHERE id = $5 AND version = $6
		 RETURNING id, project_id, volume_id, chapter_num, title, content, word_count, COALESCE(summary, ''),
		           COALESCE(gen_params, '{}'), COALESCE(quality_report, '{}'), COALESCE(originality_score, 0),
		           COALESCE(genre_compliance_score, 1.0), COALESCE(genre_violations, '[]'),
		           status, version, COALESCE(review_comment, ''),
		           COALESCE(post_process_status, 'not_required'), post_process_started_at, post_processed_at,
		           created_at, updated_at`,
		title, content, wordCount, summary, id, version, humanParams,
	).Scan(
		&ch.ID, &ch.ProjectID, &ch.VolumeID, &ch.ChapterNum, &ch.Title, &ch.Content,
		&ch.WordCount, &ch.Summary,
		rawJSONScanner{dst: &ch.GenParams},
		rawJSONScanner{dst: &ch.QualityReport},
		&ch.OriginalityScore,
		&ch.GenreComplianceScore,
		rawJSONScanner{dst: &ch.GenreViolations},
		&ch.Status, &ch.Version, &ch.ReviewComment, &ch.PostProcessStatus,
		&ch.PostProcessStartedAt, &ch.PostProcessedAt, &ch.CreatedAt, &ch.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return nil, workflow.ErrOptimisticLock
		}
		return nil, err
	}
	ch.QualityReviewRevision = reviewRevision
	markChapterReviewStale(&ch)
	if ch.VolumeID != nil {
		if err := s.updateVolumeArcSummaryByVolumeWithExecutor(ctx, tx, ch.ProjectID, *ch.VolumeID); err != nil {
			return nil, err
		}
	}
	if err := supersedeManualChapterMemoryTx(ctx, tx, ch.ProjectID, ch.ID); err != nil {
		return nil, fmt.Errorf("supersede prior manual chapter memory: %w", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO change_events
		(id,project_id,entity_type,entity_id,change_summary,old_snapshot,new_snapshot,status,created_at,updated_at)
		VALUES ($1,$2,'chapter',$3,$4,$5,$6,'analyzed',NOW(),NOW())`,
		uuid.New().String(), ch.ProjectID, ch.ID,
		manualChapterChangeSummary,
		nullJSON(oldSnapshot), nullJSON(newSnapshot)); err != nil {
		return nil, fmt.Errorf("record manual chapter change event: %w", err)
	}
	if finalize != nil {
		if err := finalize(ctx, tx, &ch); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	s.invalidateChapterCaches(ctx, &ch)
	return &ch, nil
}

func (s *ChapterService) invalidateChapterCaches(ctx context.Context, chapter *models.Chapter) {
	s.invalidateChapterCachesWithPolicy(ctx, chapter, false)
}

func (s *ChapterService) invalidateChapterCachesForReprocessing(ctx context.Context, chapter *models.Chapter) {
	s.invalidateChapterCachesWithPolicy(ctx, chapter, true)
}

func (s *ChapterService) invalidateChapterCachesWithPolicy(
	ctx context.Context,
	chapter *models.Chapter,
	deleteCurrentRevision bool,
) {
	if chapter == nil {
		return
	}
	rows, err := s.db.Query(ctx,
		`SELECT id, chapter_num, version FROM chapters
		 WHERE project_id=$1 AND chapter_num>=$2 AND (id=$3 OR status='needs_recheck')
		 ORDER BY chapter_num`, chapter.ProjectID, chapter.ChapterNum, chapter.ID)
	if err != nil {
		s.logger.Warn("failed to load invalidated chapter history", zap.Error(err))
		return
	}
	var sourceIDs []string
	sourceRevisions := make(map[string]string)
	var chapterNums []int
	for rows.Next() {
		var id string
		var chapterNum, version int
		if err := rows.Scan(&id, &chapterNum, &version); err != nil {
			rows.Close()
			s.logger.Warn("failed to scan invalidated chapter history", zap.Error(err))
			return
		}
		sourceIDs = append(sourceIDs, id)
		sourceRevisions[id] = fmt.Sprintf("v:%d", version)
		chapterNums = append(chapterNums, chapterNum)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		s.logger.Warn("failed to iterate invalidated chapter history", zap.Error(err))
		return
	}
	rows.Close()
	s.invalidateChapterSourcesWithPolicy(
		ctx, chapter.ProjectID, sourceIDs, sourceRevisions, chapterNums, deleteCurrentRevision,
	)
}

func (s *ChapterService) InvalidateProjectChapterCaches(ctx context.Context, projectID string, chapterNums []int) {
	s.invalidateProjectChapterCachesWithPolicy(ctx, projectID, chapterNums, false)
}

func (s *ChapterService) InvalidateProjectChapterCachesForReprocessing(ctx context.Context, projectID string, chapterNums []int) {
	s.invalidateProjectChapterCachesWithPolicy(ctx, projectID, chapterNums, true)
}

func (s *ChapterService) invalidateProjectChapterCachesWithPolicy(
	ctx context.Context,
	projectID string,
	chapterNums []int,
	deleteCurrentRevision bool,
) {
	if projectID == "" || len(chapterNums) == 0 {
		return
	}
	rows, err := s.db.Query(ctx,
		`SELECT id, chapter_num, version FROM chapters
		 WHERE project_id=$1 AND chapter_num=ANY($2::int[])`, projectID, chapterNums)
	if err != nil {
		s.logger.Warn("failed to load imported chapter cache keys", zap.Error(err))
		return
	}
	sourceIDs := make([]string, 0, len(chapterNums))
	sourceRevisions := make(map[string]string, len(chapterNums))
	loadedNums := make([]int, 0, len(chapterNums))
	for rows.Next() {
		var id string
		var chapterNum, version int
		if err := rows.Scan(&id, &chapterNum, &version); err != nil {
			rows.Close()
			s.logger.Warn("failed to scan imported chapter cache key", zap.Error(err))
			return
		}
		sourceIDs = append(sourceIDs, id)
		sourceRevisions[id] = fmt.Sprintf("v:%d", version)
		loadedNums = append(loadedNums, chapterNum)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		s.logger.Warn("failed to iterate imported chapter cache keys", zap.Error(err))
		return
	}
	rows.Close()
	s.invalidateChapterSourcesWithPolicy(
		ctx, projectID, sourceIDs, sourceRevisions, loadedNums, deleteCurrentRevision,
	)
}

func (s *ChapterService) invalidateChapterSources(
	ctx context.Context,
	projectID string,
	sourceIDs []string,
	sourceRevisions map[string]string,
	chapterNums []int,
) {
	s.invalidateChapterSourcesWithPolicy(ctx, projectID, sourceIDs, sourceRevisions, chapterNums, false)
}

func (s *ChapterService) invalidateChapterSourcesWithPolicy(
	ctx context.Context,
	projectID string,
	sourceIDs []string,
	sourceRevisions map[string]string,
	chapterNums []int,
	deleteCurrentRevision bool,
) {
	// This is deliberately outside the mutation transaction. An accepted chapter
	// revision must never leave stale optional Redis/Graphiti evidence behind,
	// but the canonical relational update must remain available when the sidecar
	// is disabled or temporarily unavailable.
	s.queueInvalidatedChapterMemory(
		projectID,
		acceptedMemoryInvalidationItems(sourceIDs, sourceRevisions, chapterNums),
	)
	if len(sourceIDs) > 0 {
		payload := externalDataCleanupPayload{
			ProjectID: projectID, SourceIDs: sourceIDs, DeleteVector: true,
		}
		if deleteCurrentRevision {
			payload.DeleteSourceRevision = sourceRevisions
		} else {
			payload.KeepSourceRevision = sourceRevisions
		}
		if err := queueExternalDataCleanupDurably(ctx, s.db, payload); err != nil {
			s.logger.Error("failed to queue invalidated chapter vector cleanup", zap.Error(err))
		}
	}
	if s.rdb == nil || len(chapterNums) == 0 {
		return
	}
	keys := make([]string, 0, len(chapterNums)*2)
	for _, chapterNum := range chapterNums {
		keys = append(keys,
			fmt.Sprintf("chapter_summary:%s:%d", projectID, chapterNum),
			fmt.Sprintf("chapter_content:%s:%d", projectID, chapterNum))
	}
	_ = s.rdb.Del(ctx, keys...).Err()
}
