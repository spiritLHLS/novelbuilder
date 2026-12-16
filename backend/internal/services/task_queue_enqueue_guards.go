package services

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
)

var (
	ErrTaskAlreadyActive      = errors.New("an active task of this type already exists for the project")
	ErrProjectTaskUnavailable = errors.New("project does not accept new tasks")
)

func (s *TaskQueueService) enqueueProjectTaskTx(
	ctx context.Context,
	tx *database.Tx,
	req models.CreateTaskRequest,
) (*models.TaskQueueItem, error) {
	if err := validateTaskPayloadProjectScopeBatchTx(ctx, tx, []models.CreateTaskRequest{req}); err != nil {
		return nil, err
	}
	if err := ensureProjectTaskCanReadReferenceCanonTx(ctx, tx, req.ProjectID, req.TaskType); err != nil {
		return nil, err
	}
	payload := req.Payload
	payload, err := snapshotProjectGenerationSettingsPayload(
		ctx, tx, req.ProjectID, req.TaskType, payload, nil,
	)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	scheduledAt := taskScheduledAt(now, req.NotBefore)
	task := &models.TaskQueueItem{
		ID: uuid.NewString(), ProjectID: &req.ProjectID, TaskType: req.TaskType,
		Payload: payload, Status: "pending", Priority: req.Priority,
		MaxAttempts: s.maxAttempts(req.MaxAttempts), ScheduledAt: scheduledAt,
		CreatedAt: now, UpdatedAt: now,
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO task_queue
		 (id,project_id,task_type,payload,status,priority,attempts,max_attempts,scheduled_at,created_at,updated_at)
		 VALUES ($1,$2,$3,$4,'pending',$5,0,$6,$7,$8,$8)`,
		task.ID, req.ProjectID, req.TaskType, payload, req.Priority, task.MaxAttempts, scheduledAt, now,
	); err != nil {
		return nil, err
	}
	return task, nil
}

func lockProjectForTaskEnqueue(ctx context.Context, tx *database.Tx, projectID string) error {
	return lockProjectsForTaskEnqueue(ctx, tx, []string{projectID})
}

func (s *TaskQueueService) lockTaskProject(ctx context.Context, tx *database.Tx, projectID string) error {
	return lockProjectForTaskEnqueue(ctx, tx, projectID)
}

func exclusiveProjectTaskTypes(taskType string) []string {
	switch taskType {
	case "chapter_generate", "chapter_regenerate", "generate_next_chapter", "chapter_batch_generate":
		return []string{
			"chapter_generate", "chapter_regenerate", "generate_next_chapter", "chapter_batch_generate",
		}
	case "chapter_quality_check", "quality_full_recheck", "narrative_long_review", "volume_ai_cleanup":
		return []string{"chapter_quality_check", "quality_full_recheck", "narrative_long_review", "volume_ai_cleanup"}
	default:
		return []string{taskType}
	}
}

func normalizedExcludedTaskID(taskID string) string {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		// task_queue.id is a UUID in PostgreSQL. Passing an empty string to the
		// exclusion predicate fails before the enqueue transaction can run.
		return uuid.Nil.String()
	}
	return taskID
}

func (s *TaskQueueService) ensureExclusiveProjectTaskGroupAvailableTx(
	ctx context.Context,
	tx *database.Tx,
	projectID, taskType, excludedTaskID string,
) error {
	excludedTaskID = normalizedExcludedTaskID(excludedTaskID)
	var active bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(
		   SELECT 1 FROM task_queue
		    WHERE project_id=$1 AND task_type=ANY($2::text[])
		      AND status IN ('pending','running','paused')
		      AND id<>$3
		 )`, projectID, exclusiveProjectTaskTypes(taskType), excludedTaskID).Scan(&active); err != nil {
		return err
	}
	if active {
		return ErrTaskAlreadyActive
	}
	return nil
}

// EnqueueExclusiveProjectTask atomically rejects a second pending/running/
// paused task in the same conflict group. It is intended for chain roots and
// scheduled work that must coalesce with an already active pipeline.
func (s *TaskQueueService) EnqueueExclusiveProjectTask(
	ctx context.Context,
	req models.CreateTaskRequest,
) (*models.TaskQueueItem, error) {
	normalizeTaskCreateRequest(&req)
	if err := s.validateTaskRequest(req); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidTaskRequest, err)
	}
	if req.ProjectID == "" {
		return nil, fmt.Errorf("%w: project_id is required", ErrInvalidTaskRequest)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if err := lockOperationTaskLease(ctx, tx, req.ProjectID); err != nil {
		return nil, err
	}
	if err := s.lockTaskProject(ctx, tx, req.ProjectID); err != nil {
		return nil, err
	}
	if err := ensureProjectTaskCanReadReferenceCanonTx(ctx, tx, req.ProjectID, req.TaskType); err != nil {
		return nil, err
	}
	if err := s.ensureExclusiveProjectTaskGroupAvailableTx(ctx, tx, req.ProjectID, req.TaskType, ""); err != nil {
		return nil, err
	}
	task, err := s.enqueueProjectTaskTx(ctx, tx, req)
	if err != nil {
		return nil, fmt.Errorf("enqueue exclusive project task: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return task, nil
}

// EnqueueCoalescedPendingProjectTask keeps at most one not-yet-running task of
// a type for a project. A running task is not reused because callers may need a
// fresh pass over mutations committed after that task took its snapshot.
func (s *TaskQueueService) EnqueueCoalescedPendingProjectTask(
	ctx context.Context,
	req models.CreateTaskRequest,
) (taskID string, reused bool, err error) {
	normalizeTaskCreateRequest(&req)
	if err := s.validateTaskRequest(req); err != nil {
		return "", false, fmt.Errorf("%w: %v", ErrInvalidTaskRequest, err)
	}
	if req.ProjectID == "" {
		return "", false, fmt.Errorf("%w: project_id is required", ErrInvalidTaskRequest)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return "", false, err
	}
	defer tx.Rollback(ctx)
	if err := lockOperationTaskLease(ctx, tx, req.ProjectID); err != nil {
		return "", false, err
	}
	if err := s.lockTaskProject(ctx, tx, req.ProjectID); err != nil {
		return "", false, err
	}
	if err := ensureProjectTaskCanReadReferenceCanonTx(ctx, tx, req.ProjectID, req.TaskType); err != nil {
		return "", false, err
	}
	err = tx.QueryRow(ctx,
		`SELECT id FROM task_queue
		 WHERE project_id=$1 AND task_type=$2 AND status IN ('pending','paused')
		 ORDER BY created_at LIMIT 1`, req.ProjectID, req.TaskType,
	).Scan(&taskID)
	if err == nil {
		if err := tx.Commit(ctx); err != nil {
			return "", false, err
		}
		return taskID, true, nil
	}
	if !errors.Is(err, database.ErrNoRows) {
		return "", false, err
	}
	task, err := s.enqueueProjectTaskTx(ctx, tx, req)
	if err != nil {
		return "", false, fmt.Errorf("enqueue coalesced project task: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return "", false, err
	}
	return task.ID, false, nil
}

// EnqueueProjectFollowup reuses an already queued follow-up when a recovered
// running task repeats its chaining step. The current running task is excluded.
func (s *TaskQueueService) EnqueueProjectFollowup(
	ctx context.Context,
	currentTaskID string,
	req models.CreateTaskRequest,
) (taskID string, reused bool, err error) {
	normalizeTaskCreateRequest(&req)
	currentTaskID = strings.TrimSpace(currentTaskID)
	if err := s.validateTaskRequest(req); err != nil {
		return "", false, fmt.Errorf("%w: %v", ErrInvalidTaskRequest, err)
	}
	if req.ProjectID == "" || currentTaskID == "" {
		return "", false, fmt.Errorf("%w: project_id and current task id are required", ErrInvalidTaskRequest)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return "", false, err
	}
	defer tx.Rollback(ctx)
	if task := operationTaskFromContext(ctx); task.ID != "" && task.ID != currentTaskID {
		return "", false, fmt.Errorf("current task does not own the operation context")
	}
	if err := lockOperationTaskLease(ctx, tx, req.ProjectID); err != nil {
		return "", false, err
	}
	if err := s.lockTaskProject(ctx, tx, req.ProjectID); err != nil {
		return "", false, err
	}
	if err := ensureProjectTaskCanReadReferenceCanonTx(ctx, tx, req.ProjectID, req.TaskType); err != nil {
		return "", false, err
	}
	executionToken := ""
	if task := operationTaskFromContext(ctx); task.ID == currentTaskID {
		executionToken = task.ExecutionToken
	}
	var current bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(
			   SELECT 1 FROM task_queue
			    WHERE id=$1 AND project_id=$2 AND task_type=$3 AND status='running'
			      AND ($4='' OR CAST(execution_token AS TEXT)=$4)
		 )`, currentTaskID, req.ProjectID, req.TaskType, executionToken).Scan(&current); err != nil {
		return "", false, err
	}
	if !current {
		return "", false, fmt.Errorf("current task is no longer the running project chain owner")
	}
	err = tx.QueryRow(ctx,
		`SELECT id FROM task_queue
		 WHERE project_id=$1 AND task_type=$2 AND CAST(id AS TEXT)<>$3
		   AND status IN ('pending','running','paused')
		 ORDER BY created_at LIMIT 1`, req.ProjectID, req.TaskType, currentTaskID,
	).Scan(&taskID)
	if err == nil {
		if err := tx.Commit(ctx); err != nil {
			return "", false, err
		}
		return taskID, true, nil
	}
	if !errors.Is(err, database.ErrNoRows) {
		return "", false, err
	}
	task, err := s.enqueueProjectTaskTx(ctx, tx, req)
	if err != nil {
		return "", false, fmt.Errorf("enqueue project follow-up: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return "", false, err
	}
	return task.ID, false, nil
}
