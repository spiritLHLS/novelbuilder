package services

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
)

// Hash the stored representation, not a client reserialization. Unlike
// updated_at this also detects two saves in the same SQLite clock tick.
func taskPayloadRevision(payload json.RawMessage) string {
	return fmt.Sprintf("%x", sha256.Sum256(payload))
}

// UpdatePayload edits only stopped or not-yet-started work. It locks and
// validates the latest durable payload before updating, so concurrent editors
// cannot bypass identity or execution-checkpoint protection with a stale read.
func (s *TaskQueueService) UpdatePayload(
	ctx context.Context,
	id string,
	payload json.RawMessage,
) (*models.TaskQueueItem, error) {
	return s.UpdatePayloadAtRevision(ctx, id, payload, "")
}

func (s *TaskQueueService) UpdatePayloadAtRevision(
	ctx context.Context, id string, payload json.RawMessage, expected string,
) (*models.TaskQueueItem, error) {
	if len(payload) == 0 || !json.Valid(payload) {
		return nil, invalidTaskRequest("payload must be valid JSON")
	}
	if len(payload) > maxTaskPayloadBytes {
		return nil, invalidTaskRequest("task payload exceeds 1 MiB")
	}
	if err := validateTaskPayloadForPersistence(payload); err != nil {
		return nil, invalidTaskRequest("%v", err)
	}
	if _, stopping := s.runningCancel(id); stopping {
		return nil, taskStateConflict("task %s is still stopping; payload cannot be edited yet", id)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin task payload update: %w", err)
	}
	defer tx.Rollback(ctx)

	var current models.TaskQueueItem
	var controlToken *string
	if err := tx.QueryRow(ctx,
		`SELECT id,project_id,task_type,payload,status,started_at,control_token
		 FROM task_queue WHERE id=$1 FOR UPDATE`, id,
	).Scan(&current.ID, &current.ProjectID, &current.TaskType, &current.Payload, &current.Status, &current.StartedAt, &controlToken); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return nil, taskNotFound(id)
		}
		return nil, fmt.Errorf("lock task payload: %w", err)
	}
	if controlToken != nil {
		return nil, fmt.Errorf("%w; wait for the project lifecycle transition to finish", ErrProjectTaskControlInProgress)
	}
	if expected != "" && expected != taskPayloadRevision(current.Payload) {
		return nil, taskStateConflict("任务参数已更新，请复制当前编辑内容并重新打开任务核对")
	}
	if current.StartedAt != nil && current.Status != "failed" {
		return nil, taskStateConflict("task %s is still stopping; payload cannot be edited yet", id)
	}
	switch current.Status {
	case "pending", "paused", "failed", "cancelled":
	default:
		return nil, taskStateConflict("task payload can only be edited while pending, paused, failed, or cancelled")
	}
	if err := ValidateTaskPayloadEdit(current.Payload, payload); err != nil {
		return nil, err
	}
	projectID := ""
	if current.ProjectID != nil {
		projectID = *current.ProjectID
	}
	if err := validateTaskPayloadProjectScopeBatchTx(ctx, tx, []models.CreateTaskRequest{{
		ProjectID: projectID, TaskType: current.TaskType, Payload: payload,
	}}); err != nil {
		return nil, err
	}
	// Return our own write, even when another editor saves immediately after
	// commit. A separate Get could hand out another payload's revision.
	if err := tx.QueryRow(ctx,
		`UPDATE task_queue SET payload=$2, updated_at=NOW() WHERE id=$1
		 RETURNING payload, priority, attempts, max_attempts, error_message, scheduled_at,
		           completed_at, created_at, updated_at`, id, payload,
	).Scan(&current.Payload, &current.Priority, &current.Attempts, &current.MaxAttempts,
		&current.ErrorMessage, &current.ScheduledAt, &current.CompletedAt, &current.CreatedAt, &current.UpdatedAt); err != nil {
		return nil, fmt.Errorf("update task payload: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit task payload update: %w", err)
	}
	current.PayloadRevision = taskPayloadRevision(current.Payload)
	populateTaskMetrics(&current, time.Now())
	return &current, nil
}
