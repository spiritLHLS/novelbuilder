package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
)

var ErrProjectTaskControlInProgress = errors.New("task is awaiting a project lifecycle transition")

// Cancel marks a pending/running/paused task as cancelled. Running handlers receive a
// cancelled context; completion code re-checks the DB status before writing done.
func (s *TaskQueueService) Cancel(ctx context.Context, id string) error {
	return s.CancelWithTransition(ctx, id, nil)
}

func (s *TaskQueueService) CancelWithTransition(ctx context.Context, id string, transition TaskStopTransition) error {
	return s.stopWithTransition(ctx, id, "cancelled", "cancel requested", transition)
}

func (s *TaskQueueService) CancelForCleanup(ctx context.Context, id string) error {
	return s.CancelManyForCleanup(ctx, []string{id})
}

func (s *TaskQueueService) CancelManyForCleanup(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	if len(ids) > 10_000 {
		return fmt.Errorf("cannot cancel more than 10000 cleanup tasks at once")
	}
	normalized := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			return fmt.Errorf("cleanup task id is required")
		}
		if _, duplicate := seen[id]; duplicate {
			continue
		}
		seen[id] = struct{}{}
		normalized = append(normalized, id)
	}
	if _, err := s.db.Exec(ctx,
		`UPDATE task_queue
		 SET status='cancelled', error_message=$1, completed_at=NOW(), updated_at=NOW()
		 WHERE id=ANY($2::uuid[]) AND status IN ('pending','running','paused')`,
		"owning artifact deleted", normalized); err != nil {
		return err
	}
	for _, id := range normalized {
		s.interruptRunning(id)
	}
	return nil
}

func (s *TaskQueueService) Pause(ctx context.Context, id string) error {
	return s.PauseWithTransition(ctx, id, nil)
}

func (s *TaskQueueService) PauseWithTransition(ctx context.Context, id string, transition TaskStopTransition) error {
	return s.stopWithTransition(ctx, id, "paused", "pause requested", transition)
}

func (s *TaskQueueService) stopWithTransition(
	ctx context.Context,
	id, targetStatus, message string,
	transition TaskStopTransition,
) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var task models.TaskQueueItem
	var controlToken *string
	if err := tx.QueryRow(ctx,
		`SELECT id, project_id, task_type, payload, status, control_token
		 FROM task_queue WHERE id=$1 FOR UPDATE`, id,
	).Scan(&task.ID, &task.ProjectID, &task.TaskType, &task.Payload, &task.Status, &controlToken); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return taskNotFound(id)
		}
		return err
	}
	if controlToken != nil {
		return fmt.Errorf("%w; use the project lifecycle action instead", ErrProjectTaskControlInProgress)
	}
	if task.Status == targetStatus {
		if err := tx.Commit(ctx); err != nil {
			return err
		}
		s.interruptRunning(id)
		return nil
	}

	allowed := task.Status == "pending" || task.Status == "running"
	if targetStatus == "cancelled" {
		allowed = allowed || task.Status == "paused"
	}
	if !allowed {
		return taskStateConflict("task %s is already %s and cannot be %s", id, task.Status, targetStatus)
	}
	if transition != nil {
		if err := transition(ctx, tx, task); err != nil {
			return err
		}
	}

	var tag database.CommandTag
	if targetStatus == "paused" {
		tag, err = tx.Exec(ctx,
			`UPDATE task_queue
			 SET status='paused', error_message=$1,
			     started_at=CASE WHEN status='pending' THEN NULL ELSE started_at END,
			     updated_at=NOW()
			 WHERE id=$2 AND status=$3`, message, id, task.Status)
	} else {
		tag, err = tx.Exec(ctx,
			`UPDATE task_queue
			 SET status='cancelled', error_message=$1, completed_at=NOW(), updated_at=NOW()
			 WHERE id=$2 AND status=$3`, message, id, task.Status)
	}
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return taskStateConflict("task %s changed concurrently", id)
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	s.interruptRunning(id)
	return nil
}

func (s *TaskQueueService) Resume(ctx context.Context, id string) error {
	return s.ResumeWithTransition(ctx, id, nil)
}

func (s *TaskQueueService) ResumeWithTransition(ctx context.Context, id string, transition TaskStopTransition) error {
	return s.ResumeWithPayloadTransition(ctx, id, nil, transition)
}

func (s *TaskQueueService) ResumeWithPayloadTransition(
	ctx context.Context,
	id string,
	mutate TaskPayloadMutation,
	transition TaskStopTransition,
) error {
	return s.resumeWithPayloadTransition(ctx, id, mutate, transition, false)
}

// ResumeExclusiveProjectTaskWithPayloadTransition resumes a paused task only
// when no other pending, running, or paused task in its exclusion group owns
// the project. It is intended for resumable pipelines such as volume cleanup
// whose paused checkpoints must remain mutually exclusive with other quality
// workflows.
func (s *TaskQueueService) ResumeExclusiveProjectTaskWithPayloadTransition(
	ctx context.Context,
	id string,
	mutate TaskPayloadMutation,
	transition TaskStopTransition,
) error {
	return s.resumeWithPayloadTransition(ctx, id, mutate, transition, true)
}

func (s *TaskQueueService) resumeWithPayloadTransition(
	ctx context.Context,
	id string,
	mutate TaskPayloadMutation,
	transition TaskStopTransition,
	exclusiveProjectTask bool,
) error {
	if _, stopping := s.runningCancel(id); stopping {
		return taskStateConflict("task %s is still stopping; retry resume after the running handler exits", id)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var task models.TaskQueueItem
	var controlToken *string
	if err := tx.QueryRow(ctx,
		`SELECT id,project_id,task_type,payload,status,started_at,control_token
		 FROM task_queue WHERE id=$1 FOR UPDATE`, id,
	).Scan(&task.ID, &task.ProjectID, &task.TaskType, &task.Payload, &task.Status, &task.StartedAt, &controlToken); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return taskNotFound(id)
		}
		return err
	}
	if controlToken != nil {
		return fmt.Errorf("%w; resume the project after its stop transition finishes", ErrProjectTaskControlInProgress)
	}
	if task.Status != "paused" {
		return taskStateConflict("task %s is %s and cannot be resumed", id, task.Status)
	}
	if task.StartedAt != nil {
		return taskStateConflict("task %s is still stopping; retry resume after the running handler exits", id)
	}
	projectID := ""
	if task.ProjectID != nil {
		projectID = strings.TrimSpace(*task.ProjectID)
	}
	if projectID != "" {
		// The task row is already locked. Keep that order before the project row
		// so this follows worker and project-resume lock ordering.
		if err := s.lockTaskProject(ctx, tx, projectID); err != nil {
			return err
		}
	}
	// A generic resume must honor the same generation/review exclusion
	// groups as the original enqueue, including when launched from Tasks.
	if exclusiveProjectTask || (projectID != "" && len(exclusiveProjectTaskTypes(task.TaskType)) > 1) {
		if projectID == "" {
			return fmt.Errorf("%w: project_id is required", ErrInvalidTaskRequest)
		}
		if err := s.ensureExclusiveProjectTaskGroupAvailableTx(ctx, tx, projectID, task.TaskType, task.ID); err != nil {
			return err
		}
	}
	payload := task.Payload
	if mutate != nil {
		payload, err = mutate(ctx, tx, task)
		if err != nil {
			return err
		}
		if len(payload) == 0 || !json.Valid(payload) {
			return invalidTaskRequest("mutated task payload must be valid JSON")
		}
		if len(payload) > maxTaskPayloadBytes {
			return invalidTaskRequest("task payload exceeds 1 MiB")
		}
		task.Payload = payload
	}
	if err := validateTaskPayloadForPersistence(payload); err != nil {
		return invalidTaskRequest("%v", err)
	}
	if err := validateRegenerationResumeTx(ctx, tx, task); err != nil {
		return err
	}
	if transition != nil {
		if err := transition(ctx, tx, task); err != nil {
			return err
		}
	}
	tag, err := tx.Exec(ctx,
		`UPDATE task_queue
		 SET payload=$2, status='pending', provider_deferrals=0, error_message='', scheduled_at=NOW(),
		     started_at=NULL, execution_token=NULL, completed_at=NULL, updated_at=NOW()
		 WHERE id=$1 AND status='paused' AND started_at IS NULL`, id, payload)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return taskStateConflict("task %s changed concurrently while resuming", id)
	}
	return tx.Commit(ctx)
}

func (s *TaskQueueService) Retry(ctx context.Context, id string) error {
	return s.RetryWithTransition(ctx, id, nil)
}

func (s *TaskQueueService) RetryWithTransition(
	ctx context.Context,
	id string,
	transition TaskStopTransition,
) error {
	if _, stopping := s.runningCancel(id); stopping {
		return taskStateConflict("task %s is still stopping; retry after the running handler exits", id)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var task models.TaskQueueItem
	var controlToken *string
	if err := tx.QueryRow(ctx,
		`SELECT id,project_id,task_type,payload,status,started_at,error_message,control_token
		 FROM task_queue WHERE id=$1 FOR UPDATE`, id,
	).Scan(
		&task.ID, &task.ProjectID, &task.TaskType, &task.Payload, &task.Status,
		&task.StartedAt, &task.ErrorMessage, &controlToken,
	); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return taskNotFound(id)
		}
		return err
	}
	if controlToken != nil {
		return fmt.Errorf("%w; wait for the project lifecycle transition to finish", ErrProjectTaskControlInProgress)
	}
	if task.Status != "failed" && task.Status != "cancelled" {
		return taskStateConflict("task %s is %s and cannot be retried", id, task.Status)
	}
	if task.Status == "cancelled" && task.StartedAt != nil {
		return taskStateConflict("task %s is still stopping; retry after the running handler exits", id)
	}
	if task.ProjectID != nil && strings.TrimSpace(*task.ProjectID) != "" {
		projectID := strings.TrimSpace(*task.ProjectID)
		if err := s.lockTaskProject(ctx, tx, projectID); err != nil {
			return err
		}
		if len(exclusiveProjectTaskTypes(task.TaskType)) > 1 {
			if err := s.ensureExclusiveProjectTaskGroupAvailableTx(ctx, tx, projectID, task.TaskType, task.ID); err != nil {
				return err
			}
		}
	}
	if task.Status == "failed" && persistedTaskFailureIsNonRetryable(task.ErrorMessage) {
		if err := prepareApprovedBatchRetry(ctx, tx, &task); err != nil {
			return err
		}
	}
	if err := validateRegenerationResumeTx(ctx, tx, task); err != nil {
		return err
	}
	payload, _, err := RefreshPausedTaskGenerationSettingsSnapshotInTransaction(ctx, tx, task)
	if err != nil {
		return err
	}
	task.Payload = payload
	if transition != nil {
		if err := transition(ctx, tx, task); err != nil {
			return err
		}
	}
	tag, err := tx.Exec(ctx,
		`UPDATE task_queue SET payload=$2, status='pending', attempts=0, provider_deferrals=0, error_message='', scheduled_at=NOW(),
		        started_at=NULL, execution_token=NULL, completed_at=NULL, updated_at=NOW()
		 WHERE id=$1 AND status=$3 AND (status='failed' OR started_at IS NULL)`, id, payload, task.Status)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return taskStateConflict("task %s changed concurrently while retrying", id)
	}
	return tx.Commit(ctx)
}

// A writer can repair an exhausted chapter by hand, review it and approve it.
// Only this exact failure at the saved cursor can then continue. Never reset
// the model budget on an unfinished draft or on a stale quality report.
func prepareApprovedBatchRetry(ctx context.Context, tx *database.Tx, task *models.TaskQueueItem) error {
	blocked := taskStateConflict("task %s has a non-retryable failure", task.ID)
	if task.TaskType != "chapter_batch_generate" || task.ProjectID == nil || strings.TrimSpace(*task.ProjectID) == "" {
		return blocked
	}
	var batch models.ChapterBatchGenerateTaskPayload
	if err := json.Unmarshal(task.Payload, &batch); err != nil || batch.CompletionPriority {
		return blocked
	}
	num := batch.NextChapter
	if num == 0 {
		num = batch.StartChapter
	}
	if num <= 0 || num < batch.StartChapter || num > batch.EndChapter ||
		task.ErrorMessage != fmt.Sprintf("chapter_batch_generate: chapter %d: %schapter paused after failing the quality gate", num, nonRetryableTaskPrefix) {
		return blocked
	}
	var version int
	var revision int64
	var raw json.RawMessage
	err := tx.QueryRow(ctx, `SELECT chapter.version, COALESCE(chapter.quality_report,'{}'),
		`+shortReviewEvidenceMinimumRevisionSQL("chapter")+`
		FROM chapters chapter WHERE chapter.project_id=$1 AND chapter.chapter_num=$2
		AND chapter.status='approved' AND chapter.post_process_status='completed'`, *task.ProjectID, num).
		Scan(&version, rawJSONScanner{dst: &raw}, &revision)
	if err != nil && !errors.Is(err, database.ErrNoRows) {
		return fmt.Errorf("load approved chapter checkpoint: %w", err)
	}
	var report models.QualityReport
	if err != nil || json.Unmarshal(raw, &report) != nil || !qualityReportPassesApprovalAtRevision(&report, version, revision) {
		return taskStateConflict("第 %d 章已用完自动重写次数，请修订、复审并批准该章后再继续批次", num)
	}
	batch.RequireApprovedChapter = num
	task.Payload, err = json.Marshal(batch)
	return err
}

// Validate under the existing task/project locks before changing the stopped
// job, so a conflict leaves its original status and retry budget intact.
func validateRegenerationResumeTx(ctx context.Context, tx *database.Tx, task models.TaskQueueItem) error {
	if task.TaskType != "chapter_regenerate" || task.ProjectID == nil {
		return nil
	}
	var payload models.ChapterRegenerateTaskPayload
	if err := json.Unmarshal(task.Payload, &payload); err != nil {
		return invalidTaskRequest("decode regeneration checkpoint: %v", err)
	}
	if payload.CompletedBookRepair != nil {
		return nil
	}
	want := payload.RegenerationVersion()
	if want <= 0 {
		return taskStateConflict("旧任务没有章节版本记录，请从最新正文重新发起生成")
	}
	var version int
	var status string
	err := tx.QueryRow(ctx, `SELECT version,status FROM chapters WHERE project_id=$1 AND id=$2`,
		*task.ProjectID, payload.ChapterID).Scan(&version, &status)
	if errors.Is(err, database.ErrNoRows) {
		return taskStateConflict("原章节不存在，不能恢复重生成任务")
	}
	if err != nil {
		return fmt.Errorf("check regeneration version: %w", err)
	}
	// Approval advances the version without changing prose. The worker will
	// additionally require current passing evidence before resuming it.
	if payload.ReviewPendingVersion > 0 && version == want+1 && status == "approved" {
		return nil
	}
	if version != want || status == "deleting" {
		return taskStateConflict("章节版本已变化，请核对新版后重新发起生成")
	}
	return nil
}
