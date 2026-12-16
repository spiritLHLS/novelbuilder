package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
	"github.com/novelbuilder/backend/internal/workflow"
	"go.uber.org/zap"
)

var errChapterPostProcessingInProgress = errors.New("chapter post-processing is already in progress")

// FinalizeChapter applies content-derived state only after the chapter is accepted
// for publication. Generation retries therefore cannot leak discarded character or
// foreshadowing state into the next attempt.
func (s *ChapterService) FinalizeChapter(ctx context.Context, chapterID string) error {
	chapter, err := s.Get(ctx, chapterID)
	if err != nil {
		return fmt.Errorf("load chapter for finalization: %w", err)
	}
	if chapter == nil {
		return errors.New("chapter not found")
	}
	if err := s.runChapterPostProcessing(ctx, chapter); err != nil {
		return err
	}
	if chapter.Status == "approved" {
		s.queueAcceptedChapterMemory(chapter, chapter.Version)
	}
	return nil
}

func (s *ChapterService) runChapterPostProcessing(ctx context.Context, chapter *models.Chapter) (err error) {
	if chapter == nil {
		return errors.New("chapter is required for post-processing")
	}
	if err := checkOperationTaskLease(ctx, s.db, chapter.ProjectID); err != nil {
		return err
	}

	attemptID, claimed, err := s.claimChapterPostProcessing(ctx, chapter.ID, chapter.Version)
	if err != nil {
		return err
	}
	if !claimed {
		return nil
	}
	stopHeartbeat := s.startChapterPostProcessingHeartbeat(chapter.ID, chapter.Version, attemptID)
	defer stopHeartbeat()
	defer func() {
		if err != nil {
			writeCtx, cancel := backgroundWriteContext()
			stateErr := s.failChapterPostProcessingAttempt(
				writeCtx, chapter.ID, chapter.Version, attemptID,
			)
			cancel()
			if stateErr != nil {
				err = errors.Join(err, fmt.Errorf("mark chapter post-processing failed: %w", stateErr))
			}
		}
	}()

	if err = s.checkChapterPostProcessingLease(ctx, chapter.ID, chapter.Version, attemptID); err != nil {
		return err
	}
	if err = s.ensureOriginalityAudit(ctx, chapter); err != nil {
		return err
	}
	if s.rdb != nil {
		if cacheErr := s.rdb.Set(ctx, fmt.Sprintf("chapter_summary:%s:%d", chapter.ProjectID, chapter.ChapterNum), chapter.Summary, 7*24*time.Hour).Err(); cacheErr != nil {
			s.logger.Warn("cache chapter summary", zap.String("chapter_id", chapter.ID), zap.Error(cacheErr))
		}
		if cacheErr := s.rdb.Set(ctx, fmt.Sprintf("chapter_content:%s:%d", chapter.ProjectID, chapter.ChapterNum), chapter.Content, 24*time.Hour).Err(); cacheErr != nil {
			s.logger.Warn("cache chapter content", zap.String("chapter_id", chapter.ID), zap.Error(cacheErr))
		}
	}

	s.logChapterSimilarity(ctx, chapter.ProjectID, chapter.ID, chapter.Content, chapter.ChapterNum)
	if err = s.persistChapterSummaryOutbox(ctx, chapter, attemptID); err != nil {
		return fmt.Errorf("persist chapter summary outbox: %w", err)
	}
	if s.rag != nil {
		var stored bool
		if stored, err = s.rag.StoreEmbeddingWithStatus(ctx, chapter.ProjectID, "chapter_summaries", chapter.Summary, "chapter", chapter.ID, map[string]interface{}{
			"chapter_num":     chapter.ChapterNum,
			"source_revision": fmt.Sprintf("v:%d", chapter.Version),
		}); err != nil {
			return fmt.Errorf("store chapter summary embedding: %w", err)
		}
		if stored {
			if err = s.markChapterSummarySynchronized(ctx, chapter); err != nil {
				if errors.Is(err, workflow.ErrOptimisticLock) {
					repairErr := queueProjectRAGRebuildDurably(ctx, s.db, chapter.ProjectID)
					if repairErr != nil {
						return errors.Join(err, fmt.Errorf("queue RAG repair after stale chapter vector: %w", repairErr))
					}
				}
				return fmt.Errorf("mark chapter summary synchronized: %w", err)
			}
		}
	}
	if s.propagation != nil {
		if err = s.propagation.recordChapterDependencies(ctx, chapter.ProjectID, chapter.ID, chapter.Version, attemptID); err != nil {
			return fmt.Errorf("record chapter dependencies: %w", err)
		}
	}
	if err = s.settleChapterState(
		ctx, chapter.ProjectID, chapter.ID, chapter.Content, chapter.Version, attemptID,
	); err != nil {
		return fmt.Errorf("settle chapter state: %w", err)
	}

	if s.webhook != nil {
		s.webhook.Fire(context.Background(), chapter.ProjectID, "chapter_generated", map[string]any{
			"chapter_id":  chapter.ID,
			"chapter_num": chapter.ChapterNum,
			"word_count":  chapter.WordCount,
		})
	}
	return nil
}

// PrepareChapterForQualityReview completes state settlement before reviewers
// inspect an externally generated chapter. The normal writer path already does
// this before returning from Generate; agent imports need the same ordering.
func (s *ChapterService) PrepareChapterForQualityReview(
	ctx context.Context,
	chapterID string,
) (*models.Chapter, error) {
	chapter, err := s.Get(ctx, chapterID)
	if err != nil {
		return nil, err
	}
	if chapter == nil {
		return nil, database.ErrNoRows
	}
	var postProcessStatus string
	if err := s.db.QueryRow(ctx,
		`SELECT post_process_status FROM chapters WHERE id=$1 AND version=$2`,
		chapter.ID, chapter.Version,
	).Scan(&postProcessStatus); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return nil, workflow.ErrOptimisticLock
		}
		return nil, err
	}
	if postProcessStatus == "completed" {
		return chapter, nil
	}
	// Completion-first chapters are intentionally reviewed as a recoverable
	// suffix. A failed earlier suffix chapter must not prevent the reviewer from
	// inspecting later already-generated prose; ordinary drafts retain the
	// sequential approval guard.
	if !IsDeferredCompletionReviewComment(chapter.ReviewComment) {
		if err := s.validateChapterApprovalOrder(ctx, chapter); err != nil {
			return nil, err
		}
	}
	if err := s.runChapterPostProcessing(ctx, chapter); err != nil {
		return nil, err
	}
	return s.Get(ctx, chapterID)
}

// RollbackPausedChapterSettlement removes the provisional story-state effects
// of a draft that exhausted automatic short-review retries. The failed report
// and chapter content remain available for manual revision, but unapproved
// character and foreshadowing state must not be visible as current canon.
func (s *ChapterService) RollbackPausedChapterSettlement(
	ctx context.Context,
	chapterID string,
	expectedVersion int,
) error {
	return s.rollbackFailedChapterSettlement(ctx, chapterID, expectedVersion, true)
}

// RollbackFailedDraftSettlement applies the same fail-closed rule to an
// explicit UI quality check. Approved chapters retain their canonical state
// during later rechecks; only a current, unapproved, failing draft is reversed.
func (s *ChapterService) RollbackFailedDraftSettlement(
	ctx context.Context,
	chapterID string,
	expectedVersion int,
) error {
	return s.rollbackFailedChapterSettlement(ctx, chapterID, expectedVersion, false)
}

// RollbackUnreviewedDraftSettlement is the transport-error counterpart of the
// failed-report rollback. It removes only a current unapproved settlement, so
// an approved chapter recheck that times out cannot mutate canonical state.
func (s *ChapterService) RollbackUnreviewedDraftSettlement(
	ctx context.Context,
	chapterID string,
	expectedVersion int,
) error {
	cleanupCtx, cancel := backgroundWriteContext()
	defer cancel()
	ctx = cleanupCtx
	if strings.TrimSpace(chapterID) == "" || expectedVersion <= 0 {
		return fmt.Errorf("chapter id and positive version are required")
	}
	var projectID string
	var chapterNum int
	if err := s.db.QueryRow(ctx,
		`SELECT project_id,chapter_num FROM chapters WHERE id=$1`, chapterID,
	).Scan(&projectID, &chapterNum); err != nil {
		return err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin unreviewed chapter settlement rollback: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return err
	}
	var version int
	var status, postProcessStatus string
	if err := tx.QueryRow(ctx,
		`SELECT version,status,post_process_status FROM chapters WHERE id=$1 FOR UPDATE`, chapterID,
	).Scan(&version, &status, &postProcessStatus); err != nil {
		return err
	}
	if version != expectedVersion {
		return workflow.ErrOptimisticLock
	}
	if status == "approved" {
		return nil
	}
	if postProcessStatus == "processing" {
		return ErrChapterMutationBusy
	}
	if _, err := rollbackChapterSettlementTx(ctx, tx, chapterID); err != nil {
		return mapChapterMutationError(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit unreviewed chapter settlement rollback: %w", err)
	}
	s.invalidateChapterCachesForReprocessing(ctx, &models.Chapter{
		ID: chapterID, ProjectID: projectID, ChapterNum: chapterNum,
	})
	return nil
}

func (s *ChapterService) rollbackFailedChapterSettlement(
	ctx context.Context,
	chapterID string,
	expectedVersion int,
	requirePaused bool,
) error {
	cleanupCtx, cancel := backgroundWriteContext()
	defer cancel()
	ctx = cleanupCtx
	if strings.TrimSpace(chapterID) == "" || expectedVersion <= 0 {
		return fmt.Errorf("chapter id and positive version are required")
	}

	var projectID string
	var chapterNum int
	if err := s.db.QueryRow(ctx,
		`SELECT project_id,chapter_num FROM chapters WHERE id=$1`, chapterID,
	).Scan(&projectID, &chapterNum); err != nil {
		return err
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin paused chapter settlement rollback: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return err
	}

	var version int
	var qualityRevision int64
	var status, postProcessStatus string
	var qualityRaw json.RawMessage
	if err := tx.QueryRow(ctx,
		`SELECT chapter.version,chapter.status,chapter.post_process_status,
		        COALESCE(chapter.quality_report,'{}'),`+shortReviewEvidenceMinimumRevisionSQL("chapter")+`
		 FROM chapters chapter WHERE chapter.id=$1 FOR UPDATE`, chapterID,
	).Scan(&version, &status, &postProcessStatus, rawJSONScanner{dst: &qualityRaw}, &qualityRevision); err != nil {
		return err
	}
	if version != expectedVersion {
		return workflow.ErrOptimisticLock
	}
	var report models.QualityReport
	if err := json.Unmarshal(qualityRaw, &report); err != nil {
		return fmt.Errorf("decode paused chapter quality report: %w", err)
	}
	if report.Pass || status == "approved" ||
		!qualityReportReviewedForVersionAtRevision(&report, version, qualityRevision) {
		return fmt.Errorf("chapter does not have a current failing unapproved short-review report")
	}
	if requirePaused && (report.GenerationControl == nil || !report.GenerationControl.Paused) {
		return fmt.Errorf("chapter does not have a current paused short-review report")
	}
	if postProcessStatus == "processing" {
		return ErrChapterMutationBusy
	}
	if _, err := rollbackChapterSettlementTx(ctx, tx, chapterID); err != nil {
		return mapChapterMutationError(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit paused chapter settlement rollback: %w", err)
	}

	s.invalidateChapterCachesForReprocessing(ctx, &models.Chapter{
		ID: chapterID, ProjectID: projectID, ChapterNum: chapterNum,
	})
	return nil
}

const chapterPostProcessingHeartbeatInterval = time.Minute

func (s *ChapterService) failChapterPostProcessingAttempt(
	ctx context.Context,
	chapterID string,
	chapterVersion int,
	attemptID string,
) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin failed chapter post-processing cleanup: %w", err)
	}
	defer tx.Rollback(ctx)
	failed, err := tx.Exec(ctx,
		`UPDATE chapters
		 SET post_process_status='failed',post_process_attempt_id=NULL,
		     post_process_task_id=NULL,post_process_started_at=NULL,updated_at=NOW()
		 WHERE id=$1 AND version=$2 AND post_process_status='processing'
		   AND post_process_attempt_id=$3`, chapterID, chapterVersion, attemptID)
	if err != nil {
		return fmt.Errorf("release failed chapter post-processing attempt: %w", err)
	}
	if failed.RowsAffected() == 0 {
		return tx.Commit(ctx)
	}
	var projectID string
	var chapterNum int
	if err := tx.QueryRow(ctx,
		`SELECT project_id::text,chapter_num FROM chapters WHERE id=$1 AND version=$2`,
		chapterID, chapterVersion,
	).Scan(&projectID, &chapterNum); err != nil {
		return fmt.Errorf("load failed chapter post-processing source: %w", err)
	}
	batch := &database.Batch{}
	batch.Queue(
		`DELETE FROM chapter_summaries WHERE chapter_id=$1 AND chapter_version=$2`,
		chapterID, chapterVersion)
	batch.Queue(
		`DELETE FROM content_dependencies WHERE dependent_type='chapter' AND dependent_id=$1`,
		chapterID)
	batch.Queue(
		`DELETE FROM chapter_similarity_log WHERE chapter_id=$1 OR similar_chapter_id=$1`,
		chapterID)
	batch.Queue(
		`DELETE FROM graph_sync_log WHERE entity_type='chapter' AND entity_id=$1`,
		chapterID)
	batch.Queue(
		`DELETE FROM vector_store WHERE project_id=$2 AND source_id=$1`,
		chapterID, projectID)
	results := tx.SendBatch(ctx, batch)
	for index := 0; index < batch.Len(); index++ {
		if _, err := results.Exec(); err != nil {
			_ = results.Close()
			return fmt.Errorf("clean failed chapter post-processing data %d: %w", index+1, err)
		}
	}
	if err := results.Close(); err != nil {
		return fmt.Errorf("close failed chapter post-processing cleanup: %w", err)
	}
	if _, parseErr := uuid.Parse(chapterID); parseErr == nil {
		if _, err := queueExternalDataCleanup(ctx, tx, externalDataCleanupPayload{
			ProjectID: projectID, SourceID: chapterID, DeleteVector: true,
			DeleteSourceRevision: map[string]string{
				chapterID: fmt.Sprintf("v:%d", chapterVersion),
			},
		}); err != nil {
			return fmt.Errorf("queue failed chapter vector cleanup: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit failed chapter post-processing cleanup: %w", err)
	}
	if s.rdb != nil {
		_ = s.rdb.Del(ctx,
			fmt.Sprintf("chapter_summary:%s:%d", projectID, chapterNum),
			fmt.Sprintf("chapter_content:%s:%d", projectID, chapterNum),
		).Err()
	}
	return nil
}

func (s *ChapterService) checkChapterPostProcessingLease(
	ctx context.Context,
	chapterID string,
	chapterVersion int,
	attemptID string,
) error {
	var current bool
	if err := s.db.QueryRow(ctx,
		`SELECT EXISTS(
		   SELECT 1 FROM chapters
		   WHERE id=$1 AND version=$2 AND post_process_status='processing'
		     AND post_process_attempt_id=$3
		 )`, chapterID, chapterVersion, attemptID,
	).Scan(&current); err != nil {
		return fmt.Errorf("check chapter post-processing lease: %w", err)
	}
	if !current {
		return workflow.ErrOptimisticLock
	}
	return nil
}

func (s *ChapterService) persistChapterSummaryOutbox(
	ctx context.Context,
	chapter *models.Chapter,
	attemptID string,
) error {
	if chapter == nil {
		return fmt.Errorf("chapter is required")
	}
	written, err := s.db.Exec(ctx,
		`INSERT INTO chapter_summaries
		    (id,project_id,chapter_id,chapter_num,chapter_version,summary,qdrant_sync,created_at,updated_at)
		 SELECT $1,$2,$3,$4,$5,$6,FALSE,NOW(),NOW()
		 FROM chapters current
		 WHERE current.id=$3 AND current.version=$5
		   AND current.post_process_status='processing' AND current.post_process_attempt_id=$7
		 ON CONFLICT (chapter_id) DO UPDATE
		 SET chapter_num=$4,chapter_version=$5,summary=$6,qdrant_sync=FALSE,updated_at=NOW()`,
		uuid.NewString(), chapter.ProjectID, chapter.ID, chapter.ChapterNum,
		chapter.Version, chapter.Summary, attemptID)
	if err != nil {
		return err
	}
	if written.RowsAffected() == 0 {
		return workflow.ErrOptimisticLock
	}
	return nil
}

func (s *ChapterService) markChapterSummarySynchronized(ctx context.Context, chapter *models.Chapter) error {
	if chapter == nil {
		return fmt.Errorf("chapter is required")
	}
	synchronized, err := s.db.Exec(ctx,
		`UPDATE chapter_summaries
		 SET qdrant_sync=TRUE,updated_at=NOW()
		 WHERE chapter_id=$1 AND chapter_version=$2 AND summary=$3
		   AND EXISTS(
		     SELECT 1 FROM chapters current
		     WHERE current.id=$1 AND current.version=$2 AND current.summary=$3
		   )`, chapter.ID, chapter.Version, chapter.Summary)
	if err != nil {
		return err
	}
	if synchronized.RowsAffected() == 0 {
		return workflow.ErrOptimisticLock
	}
	return nil
}

func (s *ChapterService) claimChapterPostProcessing(
	ctx context.Context,
	chapterID string,
	chapterVersion int,
) (string, bool, error) {
	attemptID := uuid.NewString()
	var taskID interface{}
	if currentTaskID := strings.TrimSpace(operationTaskFromContext(ctx).ID); currentTaskID != "" {
		taskID = currentTaskID
	}
	var projectID string
	if err := s.db.QueryRow(ctx, `SELECT project_id FROM chapters WHERE id=$1`, chapterID).
		Scan(&projectID); err != nil {
		return "", false, fmt.Errorf("load chapter post-processing project: %w", err)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return "", false, fmt.Errorf("begin chapter post-processing claim: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockOperationTaskLease(ctx, tx, projectID); err != nil {
		return "", false, err
	}
	claimed, err := tx.Exec(ctx,
		`UPDATE chapters
		 SET post_process_status = 'processing', post_process_attempt_id = $3,
		     post_process_task_id = $4, post_process_started_at = NOW(), updated_at = NOW()
		 WHERE id = $1 AND version = $2
		   AND (
		     post_process_status IN ('not_required', 'pending', 'failed')
		     OR (post_process_status = 'processing'
		         AND post_process_started_at < NOW() - INTERVAL '5 minutes')
		   )`, chapterID, chapterVersion, attemptID, taskID)
	if err != nil {
		return "", false, fmt.Errorf("claim chapter post-processing: %w", err)
	}
	if claimed.RowsAffected() > 0 {
		if err := tx.Commit(ctx); err != nil {
			return "", false, fmt.Errorf("commit chapter post-processing claim: %w", err)
		}
		return attemptID, true, nil
	}

	var status string
	var currentVersion int
	if err := tx.QueryRow(ctx,
		`SELECT post_process_status, version FROM chapters WHERE id = $1`, chapterID).Scan(&status, &currentVersion); err != nil {
		return "", false, fmt.Errorf("load chapter post-processing status: %w", err)
	}
	if currentVersion != chapterVersion {
		return "", false, workflow.ErrOptimisticLock
	}
	switch status {
	case "completed":
		return "", false, nil
	case "processing":
		return "", false, errChapterPostProcessingInProgress
	default:
		return "", false, fmt.Errorf("chapter post-processing has invalid status %q", status)
	}
}

func (s *ChapterService) startChapterPostProcessingHeartbeat(
	chapterID string,
	chapterVersion int,
	attemptID string,
) context.CancelFunc {
	heartbeatCtx, cancel := context.WithCancel(context.Background())
	go func() {
		ticker := time.NewTicker(chapterPostProcessingHeartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-heartbeatCtx.Done():
				return
			case <-ticker.C:
				writeCtx, writeCancel := backgroundWriteContext()
				tag, err := s.db.Exec(writeCtx,
					`UPDATE chapters SET post_process_started_at=NOW(), updated_at=NOW()
					 WHERE id=$1 AND version=$2 AND post_process_status='processing'
					   AND post_process_attempt_id=$3`, chapterID, chapterVersion, attemptID)
				writeCancel()
				if err != nil {
					s.logger.Warn("refresh chapter post-processing lease",
						zap.String("chapter_id", chapterID), zap.Error(err))
					continue
				}
				if tag.RowsAffected() == 0 {
					return
				}
			}
		}
	}()
	return cancel
}
