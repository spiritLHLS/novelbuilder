package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
)

// CheckpointPayload persists resumable progress from the task that currently
// owns the running row. It deliberately performs one short statement and does
// not hold a transaction across external calls or chapter generation.
func (s *TaskQueueService) CheckpointPayload(ctx context.Context, id string, payload json.RawMessage) error {
	if len(payload) == 0 || !json.Valid(payload) {
		return fmt.Errorf("checkpoint payload must be valid JSON")
	}
	if len(payload) > maxTaskPayloadBytes {
		return fmt.Errorf("checkpoint payload exceeds 1 MiB")
	}
	if err := validateTaskPayloadForPersistence(payload); err != nil {
		return err
	}
	task := operationTaskFromContext(ctx)
	query := `UPDATE task_queue SET payload=$2, updated_at=NOW()
		 WHERE id=$1 AND status='running'`
	args := []interface{}{id, payload}
	if task.ID != "" {
		if task.ID != id || task.ExecutionToken == "" {
			return fmt.Errorf("task %s has no matching execution lease for checkpoint", id)
		}
		query += ` AND execution_token=$3`
		args = append(args, task.ExecutionToken)
	}
	tag, err := s.db.Exec(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("checkpoint task payload: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("task %s is no longer running", id)
	}
	return nil
}

// CheckpointPayloadAndYield closes one resumable work unit without completing
// the logical task. Long-running batch handlers use it after a durable chapter
// boundary so the next chapter receives a fresh retry budget instead of
// inheriting failures accumulated by earlier chapters.
func (s *TaskQueueService) CheckpointPayloadAndYield(
	ctx context.Context,
	id string,
	payload json.RawMessage,
) error {
	if len(payload) == 0 || !json.Valid(payload) {
		return fmt.Errorf("yield checkpoint payload must be valid JSON")
	}
	if len(payload) > maxTaskPayloadBytes {
		return fmt.Errorf("yield checkpoint payload exceeds 1 MiB")
	}
	if err := validateTaskPayloadForPersistence(payload); err != nil {
		return err
	}
	task := operationTaskFromContext(ctx)
	if task.ID != id || task.ExecutionToken == "" {
		return fmt.Errorf("task %s has no matching execution lease for checkpoint yield", id)
	}
	tag, err := s.db.Exec(ctx,
		`UPDATE task_queue
		 SET payload=$2, status='pending', attempts=0, provider_deferrals=0, error_message='',
		     scheduled_at=NOW(), started_at=NULL, completed_at=NULL,
		     execution_token=NULL, updated_at=NOW()
		 WHERE id=$1 AND status='running' AND execution_token=$3`,
		id, payload, task.ExecutionToken,
	)
	if err != nil {
		return fmt.Errorf("yield task after checkpoint: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("task %s is no longer owned by this execution lease", id)
	}
	return nil
}

// HasAnyActiveTask checks a fixed task family in one query. The database's
// matching partial unique index remains the final guard against concurrent
// submissions from different server instances.
func (s *TaskQueueService) HasAnyActiveTask(
	ctx context.Context,
	projectID string,
	taskTypes []string,
) (bool, error) {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" || len(taskTypes) == 0 {
		return false, fmt.Errorf("project id and task types are required")
	}
	normalized := make([]string, 0, len(taskTypes))
	seen := make(map[string]struct{}, len(taskTypes))
	for _, taskType := range taskTypes {
		taskType = strings.TrimSpace(taskType)
		if taskType == "" {
			return false, fmt.Errorf("task type is required")
		}
		if _, duplicate := seen[taskType]; duplicate {
			continue
		}
		seen[taskType] = struct{}{}
		normalized = append(normalized, taskType)
	}
	var active bool
	err := s.db.QueryRow(ctx,
		`SELECT EXISTS(
		   SELECT 1 FROM task_queue
		   WHERE project_id=$1 AND task_type=ANY($2::text[])
		     AND status IN ('pending','running','paused')
		 )`,
		projectID, normalized,
	).Scan(&active)
	if err != nil {
		return false, fmt.Errorf("check active task family: %w", err)
	}
	return active, nil
}

// HasActiveTask avoids accidentally queuing duplicate long-running jobs from
// repeated UI submissions. Completed and failed jobs do not block a new run.
func (s *TaskQueueService) HasActiveTask(ctx context.Context, projectID, taskType string) (bool, error) {
	var active bool
	err := s.db.QueryRow(ctx,
		`SELECT EXISTS(
		   SELECT 1 FROM task_queue
		   WHERE project_id=$1 AND task_type=$2 AND status IN ('pending','running','paused')
		 )`,
		projectID, taskType).Scan(&active)
	if err != nil {
		if err == database.ErrNoRows {
			return false, nil
		}
		return false, fmt.Errorf("check active task: %w", err)
	}
	return active, nil
}

// FindActiveTask returns the oldest active task of one exact type. Callers use
// the payload to distinguish an equivalent durable follow-up from another task
// in the same exclusive project pipeline.
func (s *TaskQueueService) FindActiveTask(
	ctx context.Context,
	projectID, taskType string,
) (*models.TaskQueueItem, error) {
	projectID = strings.TrimSpace(projectID)
	taskType = strings.TrimSpace(taskType)
	if projectID == "" || taskType == "" {
		return nil, fmt.Errorf("project id and task type are required")
	}
	var task models.TaskQueueItem
	err := s.db.QueryRow(ctx,
		`SELECT id,project_id,task_type,payload,status,priority,attempts,max_attempts,
		        error_message,scheduled_at,started_at,completed_at,created_at,updated_at
		 FROM task_queue
		 WHERE project_id=$1 AND task_type=$2
		   AND status IN ('pending','running','paused')
		 ORDER BY created_at,id LIMIT 1`,
		projectID, taskType,
	).Scan(
		&task.ID, &task.ProjectID, &task.TaskType, &task.Payload, &task.Status,
		&task.Priority, &task.Attempts, &task.MaxAttempts, &task.ErrorMessage,
		&task.ScheduledAt, &task.StartedAt, &task.CompletedAt,
		&task.CreatedAt, &task.UpdatedAt,
	)
	if errors.Is(err, database.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("find active task: %w", err)
	}
	populateTaskMetrics(&task, time.Now())
	return &task, nil
}
