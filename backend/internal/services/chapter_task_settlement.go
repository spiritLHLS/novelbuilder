package services

import (
	"context"
	"fmt"
	"strings"

	"github.com/novelbuilder/backend/internal/database"
)

// RollbackStoppedChapterTaskTx removes provisional state owned by one stopped
// chapter task. It intentionally preserves the generated draft and short-review
// report so a paused task can resume without losing the author's visible work.
func (s *ChapterService) RollbackStoppedChapterTaskTx(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
	taskID string,
) error {
	projectID = strings.TrimSpace(projectID)
	taskID = strings.TrimSpace(taskID)
	if projectID == "" || taskID == "" {
		return nil
	}
	return rollbackStoppedChapterTasksTx(ctx, tx, projectID, []string{taskID})
}

// RollbackStoppedProjectChapterTasksTx rolls back only the task IDs selected by
// one bounded project-control batch. The queue rows have already been stopped
// durably before this transaction, so a worker cannot add a new settlement.
func (s *ChapterService) RollbackStoppedProjectChapterTasksTx(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
	taskIDs []string,
) error {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" || len(taskIDs) == 0 {
		return nil
	}
	return rollbackStoppedChapterTasksTx(ctx, tx, projectID, taskIDs)
}

type stoppedChapterTaskCandidate struct {
	id                string
	chapterNum        int
	version           int
	postProcessStatus string
	postProcessTaskID string
	settlementTaskID  string
}

func rollbackStoppedChapterTasksTx(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
	taskIDs []string,
) error {
	if len(taskIDs) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx,
		`SELECT chapter.id,chapter.chapter_num,chapter.version,chapter.post_process_status,
		        COALESCE(CAST(chapter.post_process_task_id AS TEXT),''),
		        COALESCE(CAST(settlement.task_id AS TEXT),'')
		 FROM chapters chapter
		 LEFT JOIN chapter_state_settlements settlement ON settlement.chapter_id=chapter.id
		 WHERE chapter.project_id=$1
		   AND chapter.status<>'approved'
		   AND (
		     chapter.post_process_task_id=ANY($2::uuid[])
		     OR settlement.task_id=ANY($2::uuid[])
		   )
		 ORDER BY chapter.chapter_num
		 FOR UPDATE OF chapter`, projectID, taskIDs)
	if err != nil {
		return fmt.Errorf("load task-owned chapter settlements: %w", err)
	}
	var candidates []stoppedChapterTaskCandidate
	for rows.Next() {
		var candidate stoppedChapterTaskCandidate
		if err := rows.Scan(
			&candidate.id,
			&candidate.chapterNum,
			&candidate.version,
			&candidate.postProcessStatus,
			&candidate.postProcessTaskID,
			&candidate.settlementTaskID,
		); err != nil {
			rows.Close()
			return fmt.Errorf("scan task-owned chapter settlement: %w", err)
		}
		candidates = append(candidates, candidate)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate task-owned chapter settlements: %w", err)
	}
	rows.Close()
	if len(candidates) == 0 {
		return nil
	}

	sourceIDs := make([]string, 0, len(candidates))
	deleteRevisions := make(map[string]string, len(candidates))
	cleaned := make(map[string]struct{}, len(candidates))
	reviewBoundary := 0
	markForCleanup := func(candidate stoppedChapterTaskCandidate) {
		if _, exists := cleaned[candidate.id]; exists {
			return
		}
		cleaned[candidate.id] = struct{}{}
		sourceIDs = append(sourceIDs, candidate.id)
		deleteRevisions[candidate.id] = fmt.Sprintf("v:%d", candidate.version)
		if candidate.chapterNum > 0 && (reviewBoundary == 0 || candidate.chapterNum < reviewBoundary) {
			reviewBoundary = candidate.chapterNum
		}
	}

	// A post-processing attempt may have written a summary outbox or vector before
	// reaching the atomic story-state settlement. Fence its lease first, then
	// clear those partial artifacts while the queue task is still locked.
	processingIDs := make([]string, 0, len(candidates))
	var settlementBoundary *stoppedChapterTaskCandidate
	for _, candidate := range candidates {
		if candidate.postProcessStatus == "processing" && candidate.postProcessTaskID != "" {
			processingIDs = append(processingIDs, candidate.id)
			markForCleanup(candidate)
		}
		if candidate.settlementTaskID != "" && settlementBoundary == nil {
			value := candidate
			settlementBoundary = &value
		}
	}
	if len(processingIDs) > 0 {
		reset, err := tx.Exec(ctx,
			`UPDATE chapters
			 SET post_process_status='pending',post_process_attempt_id=NULL,
			     post_process_task_id=NULL,post_process_started_at=NULL,
			     post_processed_at=NULL,updated_at=NOW()
			 WHERE project_id=$1 AND id=ANY($2::uuid[])
			   AND post_process_status='processing'
			   AND post_process_task_id=ANY($3::uuid[])`,
			projectID, processingIDs, taskIDs)
		if err != nil {
			return fmt.Errorf("fence stopped chapter post-processing: %w", err)
		}
		if reset.RowsAffected() != int64(len(processingIDs)) {
			return fmt.Errorf("chapter post-processing owners changed while stopping tasks")
		}
	}

	// Strictly ordered chapter pipelines can have only one current unapproved
	// settlement. Choosing the earliest candidate repairs the whole suffix. Load
	// that suffix before cleanup so resource ledgers and external vector outboxes
	// cover every chapter the settlement rollback will invalidate, including rows
	// produced by an older task.
	if settlementBoundary != nil {
		rows, err := tx.Query(ctx,
			`SELECT chapter.id,chapter.chapter_num,chapter.version
			 FROM chapters chapter
			 LEFT JOIN chapter_state_settlements settlement ON settlement.chapter_id=chapter.id
			 WHERE chapter.project_id=$1 AND chapter.chapter_num>=$2
			   AND (chapter.post_process_status='completed' OR settlement.id IS NOT NULL)
			 ORDER BY chapter.chapter_num
			 FOR UPDATE OF chapter`, projectID, settlementBoundary.chapterNum)
		if err != nil {
			return fmt.Errorf("load stopped chapter settlement suffix: %w", err)
		}
		for rows.Next() {
			var candidate stoppedChapterTaskCandidate
			if err := rows.Scan(&candidate.id, &candidate.chapterNum, &candidate.version); err != nil {
				rows.Close()
				return fmt.Errorf("scan stopped chapter settlement suffix: %w", err)
			}
			markForCleanup(candidate)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("iterate stopped chapter settlement suffix: %w", err)
		}
		rows.Close()
	}

	if len(sourceIDs) == 0 {
		return nil
	}
	if err := clearChapterDerivedStatesTx(ctx, tx, projectID, sourceIDs, reviewBoundary); err != nil {
		return fmt.Errorf("clear stopped chapter derived artifacts: %w", err)
	}
	if settlementBoundary != nil {
		rolledBack, err := rollbackChapterSettlementTx(ctx, tx, settlementBoundary.id)
		if err != nil {
			return mapChapterMutationError(err)
		}
		if !rolledBack {
			return fmt.Errorf("chapter %d task-owned settlement disappeared while stopping task", settlementBoundary.chapterNum)
		}
	}
	if _, err := queueExternalDataCleanup(ctx, tx, externalDataCleanupPayload{
		ProjectID:            projectID,
		SourceIDs:            sourceIDs,
		DeleteSourceRevision: deleteRevisions,
		DeleteVector:         true,
	}); err != nil {
		return fmt.Errorf("queue stopped chapter external cleanup: %w", err)
	}
	return nil
}
