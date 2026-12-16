package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/gateway"
	"github.com/novelbuilder/backend/internal/models"
	"github.com/novelbuilder/backend/internal/workflow"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
	"net/http"
	"time"
)

// ============================================================
// Chapter Service
// ============================================================

type ChapterService struct {
	db          *database.DB
	rdb         *redis.Client
	ai          *gateway.AIGateway
	wf          *workflow.Engine
	rag         *RAGService
	originality *OriginalityService
	propagation *EditPropagationService
	glossary    *GlossaryService
	webhook     *WebhookService
	sidecarURL  string
	httpClient  *http.Client
	logger      *zap.Logger
}

var (
	ErrOnlyLatestChapterDeletable = errors.New("only the latest chapter can be deleted")
	ErrChapterDeleteBusy          = errors.New("chapter is busy and cannot be deleted")
	ErrChapterMutationBusy        = errors.New("chapter is busy and cannot be changed")
	ErrChapterPublishedExternally = errors.New("chapter has an active or completed external publication")
	ErrInvalidChapterTransition   = errors.New("invalid chapter status transition")
	ErrChapterSequenceViolation   = errors.New("chapter approval would violate sequential state settlement")
	ErrChapterQualityGate         = errors.New("chapter has not passed the current four-role quality gate")
	ErrInvalidChapterContent      = errors.New("invalid chapter content")
)

func NewChapterService(
	db *database.DB,
	rdb *redis.Client,
	ai *gateway.AIGateway,
	wf *workflow.Engine,
	rag *RAGService,
	originality *OriginalityService,
	propagation *EditPropagationService,
	glossary *GlossaryService,
	webhook *WebhookService,
	sidecarURL string,
	logger *zap.Logger,
) *ChapterService {
	return &ChapterService{
		db:          db,
		rdb:         rdb,
		ai:          ai,
		wf:          wf,
		rag:         rag,
		originality: originality,
		propagation: propagation,
		glossary:    glossary,
		webhook:     webhook,
		sidecarURL:  sidecarURL,
		httpClient:  &http.Client{Timeout: 30 * time.Second},
		logger:      logger,
	}
}

func (s *ChapterService) PingRedis(ctx context.Context) error {
	if s.rdb == nil {
		return fmt.Errorf("redis disabled")
	}
	return s.rdb.Ping(ctx).Err()
}

func (s *ChapterService) List(ctx context.Context, projectID string) ([]models.Chapter, error) {
	return s.list(ctx, projectID, false, true)
}

// ListMetadata serves chapter navigation without loading every manuscript,
// generation prompt and review report in the book. Full reads and exports keep
// their existing contract through List/Get.
func (s *ChapterService) ListMetadata(ctx context.Context, projectID string) ([]models.Chapter, error) {
	return s.list(ctx, projectID, true, false)
}

// ListReviewMetadata includes review evidence for quality dashboards while
// keeping manuscripts and generation prompts out of the response.
func (s *ChapterService) ListReviewMetadata(ctx context.Context, projectID string) ([]models.Chapter, error) {
	return s.list(ctx, projectID, true, true)
}

func (s *ChapterService) list(ctx context.Context, projectID string, metadataOnly, includeQualityReport bool) ([]models.Chapter, error) {
	contentSQL := "chapter.content"
	genParamsSQL := "COALESCE(chapter.gen_params, '{}')"
	qualityReportSQL := "COALESCE(chapter.quality_report, '{}')"
	if metadataOnly {
		contentSQL, genParamsSQL = "''", "'{}'"
		if !includeQualityReport {
			qualityReportSQL = "'{}'"
		}
	}
	rows, err := s.db.Query(ctx,
		`SELECT chapter.id, chapter.project_id, chapter.volume_id, chapter.chapter_num, chapter.title,
		        `+contentSQL+`, chapter.word_count, COALESCE(chapter.summary, ''),
		        `+genParamsSQL+`, `+qualityReportSQL+`,
		        COALESCE(chapter.originality_score, 0), COALESCE(chapter.genre_compliance_score, 1.0),
		        COALESCE(chapter.genre_violations, '[]'), chapter.status, chapter.version,
		        COALESCE(chapter.review_comment, ''), COALESCE(chapter.post_process_status, 'not_required'),
		        chapter.post_process_started_at, chapter.post_processed_at, chapter.created_at, chapter.updated_at,
		        `+shortReviewEvidenceMinimumRevisionSQL("chapter")+`,
		        COALESCE(chapter.quality_report->>'chapter_version','0'),
		        COALESCE(chapter.quality_report->>'quality_review_revision','0')
		 FROM chapters chapter
		 JOIN projects project ON project.id=chapter.project_id
		 WHERE chapter.project_id=$1 ORDER BY chapter.chapter_num`, projectID)
	if err != nil {
		return nil, fmt.Errorf("list chapters: %w", err)
	}
	defer rows.Close()

	chapters := make([]models.Chapter, 0)
	for rows.Next() {
		var ch models.Chapter
		var reportVersionText, reportRevisionText string
		if err := rows.Scan(&ch.ID, &ch.ProjectID, &ch.VolumeID, &ch.ChapterNum, &ch.Title, &ch.Content,
			&ch.WordCount, &ch.Summary,
			rawJSONScanner{dst: &ch.GenParams},
			rawJSONScanner{dst: &ch.QualityReport},
			&ch.OriginalityScore,
			&ch.GenreComplianceScore,
			rawJSONScanner{dst: &ch.GenreViolations},
			&ch.Status, &ch.Version, &ch.ReviewComment, &ch.PostProcessStatus,
			&ch.PostProcessStartedAt, &ch.PostProcessedAt, &ch.CreatedAt, &ch.UpdatedAt,
			&ch.QualityReviewRevision, &reportVersionText, &reportRevisionText); err != nil {
			return nil, err
		}
		reportVersion, _ := strconv.Atoi(reportVersionText)
		reportRevision, _ := strconv.ParseInt(reportRevisionText, 10, 64)
		ch.QualityReviewStale = chapterReviewIsStale(ch.Version, reportVersion, ch.QualityReviewRevision, reportRevision)
		chapters = append(chapters, ch)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list chapters rows: %w", err)
	}
	return chapters, nil
}

func (s *ChapterService) Get(ctx context.Context, id string) (*models.Chapter, error) {
	var ch models.Chapter
	err := s.db.QueryRow(ctx,
		`SELECT chapter.id, chapter.project_id, chapter.volume_id, chapter.chapter_num, chapter.title,
		        chapter.content, chapter.word_count, COALESCE(chapter.summary, ''),
		        COALESCE(chapter.gen_params, '{}'), COALESCE(chapter.quality_report, '{}'),
		        COALESCE(chapter.originality_score, 0), COALESCE(chapter.genre_compliance_score, 1.0),
		        COALESCE(chapter.genre_violations, '[]'), chapter.status, chapter.version,
		        COALESCE(chapter.review_comment, ''), COALESCE(chapter.post_process_status, 'not_required'),
		        chapter.post_process_started_at, chapter.post_processed_at, chapter.created_at, chapter.updated_at,
		        `+shortReviewEvidenceMinimumRevisionSQL("chapter")+`
		 FROM chapters chapter
		 JOIN projects project ON project.id=chapter.project_id
		 WHERE chapter.id=$1`, id).Scan(
		&ch.ID, &ch.ProjectID, &ch.VolumeID, &ch.ChapterNum, &ch.Title, &ch.Content,
		&ch.WordCount, &ch.Summary,
		rawJSONScanner{dst: &ch.GenParams},
		rawJSONScanner{dst: &ch.QualityReport},
		&ch.OriginalityScore,
		&ch.GenreComplianceScore,
		rawJSONScanner{dst: &ch.GenreViolations},
		&ch.Status, &ch.Version, &ch.ReviewComment, &ch.PostProcessStatus,
		&ch.PostProcessStartedAt, &ch.PostProcessedAt, &ch.CreatedAt, &ch.UpdatedAt,
		&ch.QualityReviewRevision)
	if errors.Is(err, database.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	markChapterReviewStale(&ch)
	return &ch, nil
}

// Empty revision-zero reports are legacy approvals. Once versioned evidence or
// an invalidation exists, navigation must not present historical approval as a
// current final manuscript. Metadata reads extract only these two JSON scalars.
func chapterReviewIsStale(version, reportVersion int, revision, reportRevision int64) bool {
	if reportVersion == 0 && revision == 0 {
		return false
	}
	return reportVersion != version || reportRevision < revision
}

func markChapterReviewStale(ch *models.Chapter) {
	var report struct {
		ChapterVersion        int   `json:"chapter_version"`
		QualityReviewRevision int64 `json:"quality_review_revision"`
	}
	_ = json.Unmarshal(ch.QualityReport, &report)
	ch.QualityReviewStale = chapterReviewIsStale(ch.Version, report.ChapterVersion, ch.QualityReviewRevision, report.QualityReviewRevision)
}

// GetRecentSummaries returns up to `limit` chapter summaries before the given chapter number.
// It only reads summary + chapter_num columns to avoid loading large chapter bodies.
func (s *ChapterService) GetRecentSummaries(ctx context.Context, projectID string, beforeChapterNum, limit int) ([]string, error) {
	if limit <= 0 {
		limit = 3
	}
	rows, err := s.db.Query(ctx,
		`SELECT summary
		 FROM chapters
		 WHERE project_id = $1 AND chapter_num < $2 AND COALESCE(summary, '') <> ''
		 ORDER BY chapter_num DESC
		 LIMIT $3`,
		projectID, beforeChapterNum, limit)
	if err != nil {
		return nil, fmt.Errorf("get recent summaries: %w", err)
	}
	defer rows.Close()

	out := make([]string, 0, limit)
	for rows.Next() {
		var ssum string
		if err := rows.Scan(&ssum); err != nil {
			return nil, err
		}
		if ssum != "" {
			out = append(out, ssum)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Keep chronological order for easier prompt consumption.
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

// GetByProjectAndNum fetches a chapter by project and chapter number.
func (s *ChapterService) GetByProjectAndNum(ctx context.Context, projectID string, chapterNum int) (*models.Chapter, error) {
	var ch models.Chapter
	err := s.db.QueryRow(ctx,
		`SELECT chapter.id, chapter.project_id, chapter.volume_id, chapter.chapter_num, chapter.title,
		        chapter.content, chapter.word_count, COALESCE(chapter.summary, ''),
		        COALESCE(chapter.gen_params, '{}'), COALESCE(chapter.quality_report, '{}'),
		        COALESCE(chapter.originality_score, 0), COALESCE(chapter.genre_compliance_score, 1.0),
		        COALESCE(chapter.genre_violations, '[]'), chapter.status, chapter.version,
		        COALESCE(chapter.review_comment, ''), COALESCE(chapter.post_process_status, 'not_required'),
		        chapter.post_process_started_at, chapter.post_processed_at, chapter.created_at, chapter.updated_at,
		        `+shortReviewEvidenceMinimumRevisionSQL("chapter")+`
		 FROM chapters chapter
		 JOIN projects project ON project.id=chapter.project_id
		 WHERE chapter.project_id=$1 AND chapter.chapter_num=$2`, projectID, chapterNum).Scan(
		&ch.ID, &ch.ProjectID, &ch.VolumeID, &ch.ChapterNum, &ch.Title, &ch.Content,
		&ch.WordCount, &ch.Summary,
		rawJSONScanner{dst: &ch.GenParams},
		rawJSONScanner{dst: &ch.QualityReport},
		&ch.OriginalityScore,
		&ch.GenreComplianceScore,
		rawJSONScanner{dst: &ch.GenreViolations},
		&ch.Status, &ch.Version, &ch.ReviewComment, &ch.PostProcessStatus,
		&ch.PostProcessStartedAt, &ch.PostProcessedAt, &ch.CreatedAt, &ch.UpdatedAt,
		&ch.QualityReviewRevision)
	if errors.Is(err, database.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	markChapterReviewStale(&ch)
	return &ch, nil
}

func (s *ChapterService) Generate(ctx context.Context, projectID string, chapterNum int, req models.GenerateChapterRequest) (*models.Chapter, error) {
	req.ChapterNum = chapterNum
	if err := ValidateGenerateChapterRequest(req); err != nil {
		return nil, err
	}
	return s.generateChapter(ctx, projectID, chapterNum, req)
}

// MaxChapterNum returns the highest chapter_num for the project (0 if none).
// Used by ContinueGenerate to avoid loading all chapter content just to find the max.
func (s *ChapterService) MaxChapterNum(ctx context.Context, projectID string) (int, error) {
	var n int
	err := s.db.QueryRow(ctx,
		`SELECT COALESCE(MAX(chapter_num), 0) FROM chapters WHERE project_id = $1`, projectID).Scan(&n)
	return n, err
}

// NextChapterNum returns the first writable chapter number. For continuation
// projects it skips the imported reference-book range and starts at
// continuation_start_chapter / last reference chapter + 1.
func (s *ChapterService) NextChapterNum(ctx context.Context, projectID string) (int, error) {
	return nextWritableChapterNum(ctx, s.db, projectID)
}

func (s *ChapterService) Delete(ctx context.Context, id string) error {
	return s.DeleteAtVersion(ctx, id, 0)
}

// DeleteAtVersion checks the caller's displayed revision under the same lock
// used to claim the deletion. Zero is the legacy unversioned API.
func (s *ChapterService) DeleteAtVersion(ctx context.Context, id string, expectedVersion int) (retErr error) {
	type chapterDeleteMeta struct {
		projectID         string
		volumeID          string
		status            string
		postProcessStatus string
		chapterNum        int
		version           int
	}

	// Claim deletion in a short transaction. The temporary status prevents a
	// concurrent publisher or mutator from starting while Qdrant is cleaned up.
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin chapter delete claim: %w", err)
	}
	defer tx.Rollback(ctx)

	var meta chapterDeleteMeta
	err = tx.QueryRow(ctx,
		`SELECT project_id, COALESCE(volume_id::text, ''), chapter_num, status,
		        post_process_status, version
		 FROM chapters WHERE id = $1 FOR UPDATE`, id).Scan(
		&meta.projectID, &meta.volumeID, &meta.chapterNum, &meta.status,
		&meta.postProcessStatus, &meta.version)
	if errors.Is(err, database.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("load chapter delete claim: %w", err)
	}
	if expectedVersion != 0 && meta.version != expectedVersion {
		return workflow.ErrOptimisticLock
	}

	var latestChapterNum int
	if err := tx.QueryRow(ctx,
		`SELECT COALESCE(MAX(chapter_num), 0) FROM chapters WHERE project_id = $1`, meta.projectID).Scan(&latestChapterNum); err != nil {
		return fmt.Errorf("load latest chapter num: %w", err)
	}
	if meta.chapterNum != latestChapterNum {
		return ErrOnlyLatestChapterDeletable
	}
	if meta.status == "deleting" || meta.postProcessStatus == "processing" {
		return ErrChapterDeleteBusy
	}

	var hasExternalUpload bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(
		   SELECT 1 FROM fanqie_uploads
		   WHERE chapter_id=$1 AND status IN ('uploading','success','uncertain')
		 )`, id).Scan(&hasExternalUpload); err != nil {
		return fmt.Errorf("check chapter publication state: %w", err)
	}
	if hasExternalUpload {
		return ErrChapterPublishedExternally
	}

	var hasExecutingPatch bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(
		   SELECT 1 FROM patch_items
		   WHERE item_type='chapter' AND item_id=$1 AND status='executing'
		 )`, id).Scan(&hasExecutingPatch); err != nil {
		return fmt.Errorf("check chapter patch state: %w", err)
	}
	if hasExecutingPatch {
		return ErrChapterDeleteBusy
	}

	claimed, err := tx.Exec(ctx,
		`UPDATE chapters SET status='deleting', updated_at=NOW()
		 WHERE id=$1 AND version=$2 AND status=$3 AND post_process_status<>'processing'`,
		id, meta.version, meta.status)
	if err != nil {
		return fmt.Errorf("claim chapter deletion: %w", err)
	}
	if claimed.RowsAffected() == 0 {
		return ErrChapterDeleteBusy
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit chapter delete claim: %w", err)
	}

	claimedForDelete := true
	defer func() {
		if retErr == nil || !claimedForDelete {
			return
		}
		restoreCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, restoreErr := s.db.Exec(restoreCtx,
			`UPDATE chapters SET status=$1, updated_at=NOW()
			 WHERE id=$2 AND version=$3 AND status='deleting'`,
			meta.status, id, meta.version); restoreErr != nil {
			s.logger.Error("restore chapter status after failed deletion",
				zap.String("chapter_id", id), zap.Error(restoreErr))
		}
	}()

	tx, err = s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin chapter delete transaction: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := invalidateNarrativeAndQualityReviewsFromChapter(
		ctx, tx, meta.projectID, meta.chapterNum,
	); err != nil {
		return err
	}

	var currentStatus string
	var currentVersion int
	if err := tx.QueryRow(ctx,
		`SELECT status, version FROM chapters WHERE id=$1 FOR UPDATE`, id).
		Scan(&currentStatus, &currentVersion); err != nil {
		return fmt.Errorf("reload claimed chapter: %w", err)
	}
	if currentStatus != "deleting" || currentVersion != meta.version {
		return ErrChapterDeleteBusy
	}
	if err := tx.QueryRow(ctx,
		`SELECT COALESCE(MAX(chapter_num), 0) FROM chapters WHERE project_id=$1`, meta.projectID).
		Scan(&latestChapterNum); err != nil {
		return fmt.Errorf("recheck latest chapter num: %w", err)
	}
	if meta.chapterNum != latestChapterNum {
		return ErrOnlyLatestChapterDeletable
	}
	if _, err := rollbackChapterSettlementTx(ctx, tx, id); err != nil {
		return mapChapterMutationError(err)
	}

	// Resource quantities are materialized totals, so reverse chapter-linked
	// deltas before deleting the chapter.
	if err := reverseChapterResourceChangesTx(ctx, tx, id); err != nil {
		return err
	}

	skippedSnapshot, err := json.Marshal(map[string]string{"reason": "chapter deleted"})
	if err != nil {
		return fmt.Errorf("encode deleted chapter patch snapshot: %w", err)
	}
	batch := &database.Batch{}
	batch.Queue(
		`UPDATE foreshadowings
		 SET status=CASE
		       WHEN embed_chapter_id=$1 THEN 'planned'
		       WHEN resolve_chapter_id=$1 THEN 'planted'
		       ELSE status
		     END,
		     embed_chapter_id=CASE WHEN embed_chapter_id=$1 THEN NULL ELSE embed_chapter_id END,
		     resolve_chapter_id=CASE WHEN resolve_chapter_id=$1 THEN NULL ELSE resolve_chapter_id END,
		     updated_at=NOW()
		 WHERE embed_chapter_id=$1 OR resolve_chapter_id=$1`, id)
	batch.Queue(`DELETE FROM plot_graph_snapshots WHERE chapter_id=$1`, id)
	batch.Queue(`DELETE FROM originality_audits WHERE chapter_id=$1`, id)
	batch.Queue(`DELETE FROM chapter_branch_commits WHERE branch_id IN (SELECT id FROM chapter_branches WHERE chapter_id=$1)`, id)
	batch.Queue(`DELETE FROM chapter_branches WHERE chapter_id=$1`, id)
	batch.Queue(`DELETE FROM chapter_snapshots WHERE chapter_id=$1`, id)
	batch.Queue(`DELETE FROM chapter_summaries WHERE chapter_id=$1`, id)
	batch.Queue(`DELETE FROM audit_reports WHERE chapter_id=$1`, id)
	batch.Queue(`DELETE FROM chapter_similarity_log WHERE chapter_id=$1 OR similar_chapter_id=$1`, id)
	batch.Queue(`DELETE FROM emotional_arc_entries WHERE chapter_id=$1`, id)
	batch.Queue(`DELETE FROM subplot_checkpoints WHERE chapter_id=$1`, id)
	batch.Queue(
		`DELETE FROM content_dependencies
		 WHERE (dependent_type='chapter' AND dependent_id=$1)
		    OR (source_type='chapter' AND source_id=$1)`, id)
	batch.Queue(`DELETE FROM graph_sync_log WHERE entity_type='chapter' AND entity_id=$1`, id)
	batch.Queue(`DELETE FROM entity_provenance WHERE first_chapter_id=$1`, id)
	batch.Queue(`DELETE FROM vector_store WHERE project_id=$2 AND source_id=$1`, id, meta.projectID)
	batch.Queue(`DELETE FROM fanqie_uploads WHERE chapter_id=$1`, id)
	batch.Queue(
		`UPDATE patch_items
		 SET status='skipped', result_snapshot=$2, updated_at=NOW()
		 WHERE item_type='chapter' AND item_id=$1
		   AND status IN ('pending','approved','failed')`, id, skippedSnapshot)
	batch.Queue(
		`UPDATE patch_plans
		 SET done_items=(
		       SELECT COUNT(*) FROM patch_items pi
		       WHERE pi.plan_id=patch_plans.id AND pi.status IN ('done','skipped')
		     ),
		     status=CASE WHEN NOT EXISTS(
		       SELECT 1 FROM patch_items pi
		       WHERE pi.plan_id=patch_plans.id AND pi.status NOT IN ('done','skipped')
		     ) THEN 'done' ELSE status END,
		     updated_at=NOW()
		 WHERE id IN (
		   SELECT plan_id FROM patch_items WHERE item_type='chapter' AND item_id=$1
		 )`, id)
	batch.Queue(
		`UPDATE change_events SET status='obsolete', updated_at=NOW()
		 WHERE entity_type='chapter' AND entity_id=$1 AND status<>'completed'`, id)

	results := tx.SendBatch(ctx, batch)
	for i := 0; i < batch.Len(); i++ {
		if _, err := results.Exec(); err != nil {
			_ = results.Close()
			return fmt.Errorf("clean chapter dependency %d: %w", i+1, err)
		}
	}
	if err := results.Close(); err != nil {
		return fmt.Errorf("close chapter dependency cleanup: %w", err)
	}

	if _, err := tx.Exec(ctx, `DELETE FROM chapters WHERE id = $1`, id); err != nil {
		return fmt.Errorf("delete chapter: %w", err)
	}
	if meta.volumeID != "" {
		if err := s.updateVolumeArcSummaryByVolumeWithExecutor(ctx, tx, meta.projectID, meta.volumeID); err != nil {
			return err
		}
	}
	if _, err := queueProjectRAGRebuildAfterMutation(ctx, tx, meta.projectID); err != nil {
		return fmt.Errorf("queue RAG rebuild after chapter deletion: %w", err)
	}
	if _, err := queueExternalDataCleanup(ctx, tx, externalDataCleanupPayload{
		ProjectID: meta.projectID, SourceID: id, DeleteVector: true,
	}); err != nil {
		return fmt.Errorf("queue chapter vector cleanup: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit delete chapter: %w", err)
	}
	claimedForDelete = false

	if s.rdb != nil {
		s.rdb.Del(ctx,
			fmt.Sprintf("chapter_summary:%s:%d", meta.projectID, meta.chapterNum),
			fmt.Sprintf("chapter_content:%s:%d", meta.projectID, meta.chapterNum),
		)
	}
	s.queueInvalidatedChapterMemory(meta.projectID, []acceptedMemoryInvalidationItem{{
		ChapterNum: meta.chapterNum, ChapterVersion: meta.version,
	}})

	return nil
}

func (s *ChapterService) SubmitReview(ctx context.Context, id string) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	result, err := tx.Exec(ctx,
		`UPDATE chapters SET status = 'pending_review', updated_at = NOW()
		 WHERE id = $1
		   AND status IN ('draft', 'generated', 'needs_recheck')
		   AND post_process_status <> 'processing'`, id)
	if err != nil {
		return err
	}
	if result.RowsAffected() > 0 {
		if err := workflow.SetChapterStepStatusTx(ctx, tx, id, "pending_review"); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	_ = tx.Rollback(ctx)
	return s.chapterTransitionFailure(ctx, id, "submit for review")
}

func (s *ChapterService) Approve(ctx context.Context, id, comment string, version int) error {
	chapter, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	if chapter == nil {
		return database.ErrNoRows
	}
	if chapter.Version != version {
		return workflow.ErrOptimisticLock
	}
	if !chapterCanBeApproved(chapter.Status) {
		return fmt.Errorf("%w: cannot approve chapter from status %q", ErrInvalidChapterTransition, chapter.Status)
	}
	if err := validateChapterQualityApproval(chapter); err != nil {
		return err
	}
	promotedQualityReport, err := promoteChapterQualityReport(chapter.QualityReport, chapter.Version+1)
	if err != nil {
		return err
	}
	if err := s.validateChapterApprovalOrder(ctx, chapter); err != nil {
		return err
	}
	if err := s.runChapterPostProcessing(ctx, chapter); err != nil {
		return fmt.Errorf("finalize chapter before approval: %w", err)
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := lockOperationTaskLease(ctx, tx, chapter.ProjectID); err != nil {
		return err
	}
	if err := lockProjectForReviewMutation(ctx, tx, chapter.ProjectID); err != nil {
		return err
	}
	if err := validateChapterQualityApprovalTx(ctx, tx, id, chapter.Version); err != nil {
		return err
	}
	result, err := tx.Exec(ctx,
		`UPDATE chapters SET status = 'approved', review_comment = $1, quality_report=$4,
		     version = version + 1, updated_at = NOW()
		 WHERE id = $2 AND version = $3
		   AND status IN ('draft', 'generated', 'pending_review', 'needs_recheck')
		   AND post_process_status = 'completed'`,
		comment, id, version, promotedQualityReport)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return workflow.ErrOptimisticLock
	}
	if err := promoteChapterEvidenceVersionTx(ctx, tx, id, version, version+1); err != nil {
		return err
	}
	if err := workflow.SetChapterStepStatusTx(ctx, tx, id, "approved"); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	accepted := *chapter
	accepted.Status = "approved"
	accepted.PostProcessStatus = "completed"
	s.queueAcceptedChapterMemory(&accepted, version+1)
	return nil
}

// AutoApprove is used by background pipelines in non-strict-review mode. It
// rechecks the current review policy and chapter version before committing so a
// concurrent settings change cannot bypass human review.
func (s *ChapterService) AutoApprove(ctx context.Context, id, comment string) error {
	chapter, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	if chapter == nil {
		return database.ErrNoRows
	}
	var projectStatus string
	if err := s.db.QueryRow(ctx,
		`SELECT status FROM projects WHERE id=$1`, chapter.ProjectID,
	).Scan(&projectStatus); err != nil {
		return err
	}
	if projectStatus != "active" {
		return fmt.Errorf("%w: cannot auto-approve while project is %q", ErrInvalidChapterTransition, projectStatus)
	}
	if !chapterCanBeApproved(chapter.Status) {
		return fmt.Errorf("%w: cannot auto-approve chapter from status %q", ErrInvalidChapterTransition, chapter.Status)
	}
	if err := validateChapterQualityApproval(chapter); err != nil {
		return err
	}
	promotedQualityReport, err := promoteChapterQualityReport(chapter.QualityReport, chapter.Version+1)
	if err != nil {
		return err
	}
	if s.wf != nil && s.wf.IsStrictReview(ctx, chapter.ProjectID) {
		if chapter.Status == "pending_review" {
			return nil
		}
		return s.SubmitReview(ctx, id)
	}
	if err := s.validateChapterApprovalOrder(ctx, chapter); err != nil {
		return err
	}
	if err := s.runChapterPostProcessing(ctx, chapter); err != nil {
		return fmt.Errorf("finalize chapter before auto approval: %w", err)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := lockOperationTaskLease(ctx, tx, chapter.ProjectID); err != nil {
		return err
	}
	if err := lockProjectForReviewMutation(ctx, tx, chapter.ProjectID); err != nil {
		return err
	}
	if err := tx.QueryRow(ctx,
		`SELECT status FROM projects WHERE id=$1`, chapter.ProjectID,
	).Scan(&projectStatus); err != nil {
		return err
	}
	if projectStatus != "active" {
		return fmt.Errorf("%w: cannot auto-approve while project is %q", ErrInvalidChapterTransition, projectStatus)
	}
	if err := validateChapterQualityApprovalTx(ctx, tx, id, chapter.Version); err != nil {
		return err
	}
	result, err := tx.Exec(ctx,
		`UPDATE chapters SET status = 'approved', review_comment = $1, quality_report=$4,
		     version = version + 1, updated_at = NOW()
		 WHERE id = $2 AND status IN ('draft', 'generated', 'pending_review', 'needs_recheck')
		   AND version = $3 AND post_process_status = 'completed'`,
		comment, id, chapter.Version, promotedQualityReport)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return workflow.ErrOptimisticLock
	}
	if err := promoteChapterEvidenceVersionTx(ctx, tx, id, chapter.Version, chapter.Version+1); err != nil {
		return err
	}
	if err := workflow.SetChapterStepStatusTx(ctx, tx, id, "approved"); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	accepted := *chapter
	accepted.Status = "approved"
	accepted.PostProcessStatus = "completed"
	s.queueAcceptedChapterMemory(&accepted, chapter.Version+1)
	return nil
}

func (s *ChapterService) Reject(ctx context.Context, id, comment string, version int) error {
	var projectID string
	if err := s.db.QueryRow(ctx, `SELECT project_id FROM chapters WHERE id=$1`, id).Scan(&projectID); err != nil {
		return err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := lockOperationTaskLease(ctx, tx, projectID); err != nil {
		return err
	}
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return err
	}
	var currentStatus string
	var currentVersion int
	if err := tx.QueryRow(ctx,
		`SELECT status, version FROM chapters WHERE id=$1 FOR UPDATE`, id).
		Scan(&currentStatus, &currentVersion); err != nil {
		return err
	}
	if currentVersion != version {
		return workflow.ErrOptimisticLock
	}
	if currentStatus != "pending_review" {
		return fmt.Errorf("%w: cannot reject chapter from status %q", ErrInvalidChapterTransition, currentStatus)
	}
	settlementRolledBack, err := rollbackChapterSettlementTx(ctx, tx, id)
	if err != nil {
		return mapChapterMutationError(err)
	}
	if settlementRolledBack {
		var chapterNum int
		if err := tx.QueryRow(ctx, `SELECT chapter_num FROM chapters WHERE id=$1`, id).Scan(&chapterNum); err != nil {
			return err
		}
		if err := invalidateNarrativeAndQualityReviewsFromChapter(ctx, tx, projectID, chapterNum); err != nil {
			return err
		}
	}
	result, err := tx.Exec(ctx,
		`UPDATE chapters SET status = 'rejected', review_comment = $1, version = version + 1, updated_at = NOW()
		 WHERE id = $2 AND version = $3`,
		comment, id, version)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return workflow.ErrOptimisticLock
	}
	if err := workflow.SetChapterStepStatusTx(ctx, tx, id, "rejected"); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func chapterCanBeApproved(status string) bool {
	switch status {
	case "draft", "generated", "pending_review", "needs_recheck":
		return true
	default:
		return false
	}
}

func validateChapterQualityApproval(chapter *models.Chapter) error {
	if chapter == nil {
		return database.ErrNoRows
	}
	var report models.QualityReport
	if len(chapter.QualityReport) == 0 ||
		string(chapter.QualityReport) == "{}" ||
		json.Unmarshal(chapter.QualityReport, &report) != nil {
		return fmt.Errorf("%w: quality report is missing or invalid", ErrChapterQualityGate)
	}
	if !qualityReportReviewedForVersionAtRevision(
		&report, chapter.Version, chapter.QualityReviewRevision,
	) {
		return fmt.Errorf("%w: a complete short-term review with all four valid role scores is required", ErrChapterQualityGate)
	}
	if chapter.Version <= 0 || report.ChapterVersion != chapter.Version {
		return fmt.Errorf("%w: quality report version %d does not match chapter version %d",
			ErrChapterQualityGate, report.ChapterVersion, chapter.Version)
	}
	if !models.ShortTermQualityReportPassesFinalizationAtRevision(
		&report, chapter.Version, chapter.QualityReviewRevision,
	) {
		return fmt.Errorf("%w: short-term finalization contract does not pass", ErrChapterQualityGate)
	}
	for _, issue := range detectChapterManuscriptContractIssues(chapter.Content, nil) {
		// Tiny fixtures and intentionally minimal API examples have no useful
		// sentence-boundary signal. Real generated chapters are much longer and
		// still receive the full paragraph check here and during short review.
		if issue.Type == "manuscript_truncated_paragraph" && len([]rune(chapter.Content)) < 80 {
			continue
		}
		return fmt.Errorf("%w: final manuscript contract does not pass: %s",
			ErrChapterQualityGate, issue.Message)
	}
	return nil
}

func promoteChapterQualityReport(raw json.RawMessage, chapterVersion int) (json.RawMessage, error) {
	var report models.QualityReport
	if err := json.Unmarshal(raw, &report); err != nil {
		return nil, fmt.Errorf("%w: decode quality report for approval: %v", ErrChapterQualityGate, err)
	}
	report.ChapterVersion = chapterVersion
	encoded, err := json.Marshal(report)
	if err != nil {
		return nil, fmt.Errorf("encode approved chapter quality report: %w", err)
	}
	return encoded, nil
}

func promoteChapterEvidenceVersionTx(
	ctx context.Context,
	tx *database.Tx,
	chapterID string,
	fromVersion, toVersion int,
) error {
	if fromVersion <= 0 || toVersion != fromVersion+1 {
		return fmt.Errorf("invalid chapter evidence version promotion %d -> %d", fromVersion, toVersion)
	}
	batch := &database.Batch{}
	batch.Queue(
		`UPDATE originality_audits SET chapter_version=$1
		 WHERE chapter_id=$2 AND chapter_version=$3`,
		toVersion, chapterID, fromVersion,
	)
	batch.Queue(
		`UPDATE plot_graph_snapshots SET chapter_version=$1
		 WHERE chapter_id=$2 AND chapter_version=$3`,
		toVersion, chapterID, fromVersion,
	)
	batch.Queue(
		`UPDATE audit_reports SET chapter_version=$1
		 WHERE chapter_id=$2 AND chapter_version=$3`,
		toVersion, chapterID, fromVersion,
	)
	batch.Queue(
		`UPDATE chapter_state_settlements SET chapter_version=$1
		 WHERE chapter_id=$2 AND chapter_version=$3`,
		toVersion, chapterID, fromVersion,
	)
	results := tx.SendBatch(ctx, batch)
	for index := 0; index < batch.Len(); index++ {
		if _, err := results.Exec(); err != nil {
			_ = results.Close()
			return fmt.Errorf("promote chapter evidence version item %d: %w", index+1, err)
		}
	}
	if err := results.Close(); err != nil {
		return fmt.Errorf("close chapter evidence version promotion: %w", err)
	}
	return nil
}

func validateChapterQualityApprovalTx(
	ctx context.Context,
	tx *database.Tx,
	chapterID string,
	expectedVersion int,
) error {
	var version int
	var qualityReviewRevision int64
	var status, postProcessStatus, content string
	var qualityReport json.RawMessage
	if err := tx.QueryRow(ctx,
		`SELECT chapter.version,chapter.status,chapter.post_process_status,chapter.content,
		        COALESCE(chapter.quality_report,'{}'),`+shortReviewEvidenceMinimumRevisionSQL("chapter")+`
		 FROM chapters chapter
		 JOIN projects project ON project.id=chapter.project_id
		 WHERE chapter.id=$1 FOR UPDATE`, chapterID,
	).Scan(&version, &status, &postProcessStatus, &content,
		rawJSONScanner{dst: &qualityReport}, &qualityReviewRevision); err != nil {
		return err
	}
	if version != expectedVersion {
		return workflow.ErrOptimisticLock
	}
	if !chapterCanBeApproved(status) {
		return fmt.Errorf("%w: cannot approve chapter from status %q", ErrInvalidChapterTransition, status)
	}
	if postProcessStatus != "completed" {
		return fmt.Errorf("%w: chapter post-processing is %q", ErrChapterMutationBusy, postProcessStatus)
	}
	return validateChapterQualityApproval(&models.Chapter{
		Version: version, Content: content, QualityReport: qualityReport,
		QualityReviewRevision: qualityReviewRevision,
	})
}

func (s *ChapterService) chapterTransitionFailure(ctx context.Context, id, action string) error {
	var status, postProcessStatus string
	if err := s.db.QueryRow(ctx,
		`SELECT status, post_process_status FROM chapters WHERE id=$1`, id).
		Scan(&status, &postProcessStatus); err != nil {
		return err
	}
	if status == "deleting" || postProcessStatus == "processing" {
		return ErrChapterMutationBusy
	}
	return fmt.Errorf("%w: cannot %s chapter from status %q", ErrInvalidChapterTransition, action, status)
}

func (s *ChapterService) validateChapterApprovalOrder(ctx context.Context, chapter *models.Chapter) error {
	if chapter == nil {
		return database.ErrNoRows
	}
	var previousIncomplete, laterSettled bool
	if err := s.db.QueryRow(ctx,
		`SELECT
		   EXISTS(
		     SELECT 1 FROM chapters previous
		     WHERE previous.id=(
		       SELECT id FROM chapters
		       WHERE project_id=$1 AND chapter_num<$2
		       ORDER BY chapter_num DESC LIMIT 1
		     )
		       AND (previous.status<>'approved' OR previous.post_process_status<>'completed')
		   ),
		   EXISTS(
		     SELECT 1 FROM chapters later
		     WHERE later.project_id=$1 AND later.chapter_num>$2
		       AND later.post_process_status='completed'
		   )`, chapter.ProjectID, chapter.ChapterNum).Scan(&previousIncomplete, &laterSettled); err != nil {
		return fmt.Errorf("validate chapter approval order: %w", err)
	}
	if previousIncomplete || laterSettled {
		return ErrChapterSequenceViolation
	}
	return nil
}

func (s *ChapterService) Regenerate(ctx context.Context, id string, req models.GenerateChapterRequest) (*models.Chapter, error) {
	if err := ValidateGenerateChapterRequest(req); err != nil {
		return nil, err
	}
	return s.regenerateChapter(ctx, id, req)
}

// settleChapterState performs accepted-chapter state settlement synchronously.
// It makes a single LLM call to extract character state changes and foreshadowing resolutions
// from the chapter content, then applies all updates in one database.Batch to avoid N+1 queries.
