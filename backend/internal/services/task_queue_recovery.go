package services

import (
	"context"
	"fmt"
	"time"

	"github.com/novelbuilder/backend/internal/database"
	"go.uber.org/zap"
)

const staleTaskRecoveryBatchSize = 256

type staleTaskRecoveryCursor struct {
	updatedAt time.Time
	id        string
}

type staleTaskRecoveryBatchResult struct {
	scanned   int
	recovered int64
	cursor    staleTaskRecoveryCursor
}

// recoverStaleRunning resets tasks that have been stuck in 'running' state for more
// than 5 minutes back to 'pending' so they can be retried. It also releases the
// execution marker left by a process which crashed while stopping a paused or
// cancelled task. Each transaction is bounded even when a large installation
// restarts with many abandoned workers.
func (s *TaskQueueService) recoverStaleRunning(ctx context.Context) {
	cutoff := time.Now().Add(-5 * time.Minute)
	var cursor *staleTaskRecoveryCursor
	for {
		result, err := s.recoverStaleRunningBatch(ctx, cutoff, cursor)
		if err != nil {
			s.logger.Warn("failed to recover stale running tasks", zap.Error(err))
			return
		}
		if result.scanned < staleTaskRecoveryBatchSize {
			return
		}
		// Advance by rows inspected, not rows updated. A still-live local task is
		// deliberately skipped, but it must not starve older crashed tasks that
		// happen to sort after the first bounded batch.
		next := result.cursor
		cursor = &next
	}
}

func (s *TaskQueueService) recoverStaleRunningBatch(
	ctx context.Context,
	cutoff time.Time,
	cursor *staleTaskRecoveryCursor,
) (staleTaskRecoveryBatchResult, error) {
	var result staleTaskRecoveryBatchResult
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return result, fmt.Errorf("begin stale task recovery: %w", err)
	}
	defer tx.Rollback(ctx)

	query := `SELECT id, status, attempts, error_message, updated_at
		 FROM task_queue
		 WHERE status IN ('running','paused','cancelled')
		   AND started_at IS NOT NULL AND updated_at < $1
		 ORDER BY updated_at,id
		 LIMIT $2`
	args := []interface{}{cutoff, staleTaskRecoveryBatchSize}
	if cursor != nil {
		query = `SELECT id, status, attempts, error_message, updated_at
		 FROM task_queue
		 WHERE status IN ('running','paused','cancelled')
		   AND started_at IS NOT NULL AND updated_at < $1
		   AND (updated_at > $2 OR (updated_at = $2 AND id > $3))
		 ORDER BY updated_at,id
		 LIMIT $4`
		args = []interface{}{cutoff, cursor.updatedAt, cursor.id, staleTaskRecoveryBatchSize}
	}
	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return result, fmt.Errorf("list stale running tasks: %w", err)
	}

	type staleTask struct {
		id            string
		status        string
		attempts      int
		errorMessage  string
		lastHeartbeat time.Time
	}
	var stale []staleTask
	for rows.Next() {
		var task staleTask
		if err := rows.Scan(
			&task.id, &task.status, &task.attempts, &task.errorMessage, &task.lastHeartbeat,
		); err != nil {
			rows.Close()
			return result, fmt.Errorf("scan stale running task: %w", err)
		}
		stale = append(stale, task)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return result, fmt.Errorf("iterate stale running tasks: %w", err)
	}
	rows.Close()
	result.scanned = len(stale)
	if len(stale) == 0 {
		if err := tx.Commit(ctx); err != nil {
			return result, fmt.Errorf("commit empty stale task recovery: %w", err)
		}
		return result, nil
	}
	last := stale[len(stale)-1]
	result.cursor = staleTaskRecoveryCursor{updatedAt: last.lastHeartbeat, id: last.id}

	now := time.Now()
	batch := &database.Batch{}
	queuedTasks := make([]staleTask, 0, len(stale))
	for _, task := range stale {
		if _, stillRunningHere := s.runningCancel(task.id); stillRunningHere {
			continue
		}
		if task.status == "paused" {
			batch.Queue(
				`UPDATE task_queue
				 SET attempts=CASE WHEN attempts > 0 THEN attempts - 1 ELSE 0 END,
				     started_at=NULL, execution_token=NULL, updated_at=$1
				 WHERE id=$2 AND status='paused' AND updated_at < $3`,
				now, task.id, cutoff)
			queuedTasks = append(queuedTasks, task)
			continue
		}
		if task.status == "cancelled" {
			batch.Queue(
				`UPDATE task_queue SET started_at=NULL, execution_token=NULL, updated_at=$1
				 WHERE id=$2 AND status='cancelled' AND updated_at < $3`,
				now, task.id, cutoff)
			queuedTasks = append(queuedTasks, task)
			continue
		}
		recoveredMessage := appendTaskRecoveryMessage(task.errorMessage)
		batch.Queue(
			`UPDATE task_queue
			 SET status='pending',
			     attempts=CASE WHEN attempts > 0 THEN attempts - 1 ELSE 0 END,
			     error_message=$1, scheduled_at=$2,
			     started_at=NULL, execution_token=NULL, completed_at=NULL, updated_at=$3
			 WHERE id=$4 AND status='running' AND updated_at < $5`,
			recoveredMessage, now.Add(taskRetryBackoff(task.attempts)), now, task.id, cutoff)
		queuedTasks = append(queuedTasks, task)
	}
	if batch.Len() == 0 {
		if err := tx.Commit(ctx); err != nil {
			return result, fmt.Errorf("commit skipped stale task recovery: %w", err)
		}
		return result, nil
	}

	br := tx.SendBatch(ctx, batch)
	recoveredStops := make(map[string]time.Time, len(queuedTasks))
	for index := 0; index < batch.Len(); index++ {
		tag, err := br.Exec()
		if err != nil {
			_ = br.Close()
			return result, fmt.Errorf("update stale running task: %w", err)
		}
		rowsAffected := tag.RowsAffected()
		result.recovered += rowsAffected
		if rowsAffected > 0 {
			recoveredStops[queuedTasks[index].id] = queuedTasks[index].lastHeartbeat
		}
	}
	if err := br.Close(); err != nil {
		return result, fmt.Errorf("close stale task recovery batch: %w", err)
	}
	if len(recoveredStops) > 0 {
		if err := closeRecoveredOperationTimingsTx(ctx, tx, recoveredStops, cutoff, now); err != nil {
			return result, fmt.Errorf("close timings for recovered tasks: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return result, fmt.Errorf("commit stale task recovery: %w", err)
	}
	if result.recovered > 0 {
		s.logger.Info("recovered stale running tasks", zap.Int64("count", result.recovered))
	}
	return result, nil
}

func closeRecoveredOperationTimingsTx(
	ctx context.Context,
	tx *database.Tx,
	stoppedAt map[string]time.Time,
	cutoff, now time.Time,
) error {
	taskIDs := make([]string, 0, len(stoppedAt))
	for taskID := range stoppedAt {
		taskIDs = append(taskIDs, taskID)
	}
	if len(taskIDs) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx,
		`SELECT id,task_id,started_at FROM operation_timings
		 WHERE task_id=ANY($1::uuid[]) AND status='running' AND started_at < $2
		 ORDER BY id`, taskIDs, cutoff)
	if err != nil {
		return err
	}
	type staleTiming struct {
		id        string
		taskID    string
		startedAt time.Time
	}
	var timings []staleTiming
	for rows.Next() {
		var timing staleTiming
		if err := rows.Scan(&timing.id, &timing.taskID, &timing.startedAt); err != nil {
			rows.Close()
			return err
		}
		timings = append(timings, timing)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if len(timings) == 0 {
		return nil
	}
	batch := &database.Batch{}
	for _, timing := range timings {
		completedAt := stoppedAt[timing.taskID]
		if completedAt.IsZero() || completedAt.After(now) {
			completedAt = now
		}
		if completedAt.Before(timing.startedAt) {
			completedAt = timing.startedAt
		}
		duration := max(int64(0), completedAt.Sub(timing.startedAt).Milliseconds())
		batch.Queue(
			`UPDATE operation_timings
			 SET status='interrupted', completed_at=$1, duration_ms=$2, updated_at=$1
			 WHERE id=$3 AND status='running'`,
			completedAt, duration, timing.id)
	}
	results := tx.SendBatch(ctx, batch)
	for range timings {
		if _, err := results.Exec(); err != nil {
			_ = results.Close()
			return err
		}
	}
	return results.Close()
}

// recoveryWorker runs recoverStaleRunning every 5 minutes so tasks that become
// stale after startup are also cleaned up.
func (s *TaskQueueService) recoveryWorker() {
	defer s.wg.Done()
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-ticker.C:
			s.recoverStaleRunning(s.stopCtx)
		}
	}
}
