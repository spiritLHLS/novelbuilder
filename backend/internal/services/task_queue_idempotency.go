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
)

func (s *TaskQueueService) LookupIdempotency(
	ctx context.Context, projectID, key, action, requestHash string,
) ([]byte, int, bool, error) {
	var storedHash string
	var statusCode int
	var responseBody []byte
	err := s.db.QueryRow(ctx,
		`SELECT request_hash, status_code, response_body
		 FROM idempotency_keys
		 WHERE project_id=$1 AND idempotency_key=$2 AND action=$3`,
		projectID, key, action).Scan(&storedHash, &statusCode, &responseBody)
	if errors.Is(err, database.ErrNoRows) {
		return nil, 0, false, nil
	}
	if err != nil {
		return nil, 0, false, err
	}
	if storedHash != requestHash {
		return nil, 0, false, ErrIdempotencyConflict
	}
	if statusCode == 0 {
		return nil, 0, false, ErrIdempotencyInProgress
	}
	if !json.Valid(responseBody) {
		return nil, 0, false, fmt.Errorf("stored idempotency response is invalid")
	}
	return responseBody, statusCode, true, nil
}

// EnqueueIdempotent claims an idempotency key, creates the task, and stores the
// exact HTTP response in one transaction. Concurrent retries therefore cannot
// enqueue duplicate work or observe another project's response.
func (s *TaskQueueService) EnqueueIdempotent(
	ctx context.Context,
	req models.CreateTaskRequest,
	key, action, requestHash string,
	statusCode int,
	buildResponse func(*models.TaskQueueItem) ([]byte, error),
) (*models.TaskQueueItem, []byte, int, bool, error) {
	normalizeTaskCreateRequest(&req)
	if err := s.validateTaskRequest(req); err != nil {
		return nil, nil, 0, false, fmt.Errorf("%w: %v", ErrInvalidTaskRequest, err)
	}
	key = strings.TrimSpace(key)
	action = strings.TrimSpace(action)
	if req.ProjectID == "" {
		return nil, nil, 0, false, fmt.Errorf("%w: project_id is required", ErrInvalidTaskRequest)
	}
	if key == "" || len(key) > 128 || action == "" || len(action) > 200 || len(requestHash) > 128 {
		return nil, nil, 0, false, fmt.Errorf("%w: invalid idempotency metadata", ErrInvalidTaskRequest)
	}
	if statusCode < 200 || statusCode > 599 || buildResponse == nil {
		return nil, nil, 0, false, fmt.Errorf("%w: invalid idempotent response configuration", ErrInvalidTaskRequest)
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, nil, 0, false, err
	}
	defer tx.Rollback(ctx)
	if err := lockOperationTaskLease(ctx, tx, req.ProjectID); err != nil {
		return nil, nil, 0, false, err
	}
	if err := s.lockTaskProject(ctx, tx, req.ProjectID); err != nil {
		return nil, nil, 0, false, err
	}
	if err := validateTaskPayloadProjectScopeBatchTx(ctx, tx, []models.CreateTaskRequest{req}); err != nil {
		return nil, nil, 0, false, err
	}
	if err := ensureProjectTaskCanReadReferenceCanonTx(ctx, tx, req.ProjectID, req.TaskType); err != nil {
		return nil, nil, 0, false, err
	}
	idempotencyID := uuid.New().String()
	claimed, err := tx.Exec(ctx,
		`INSERT INTO idempotency_keys
		    (id, project_id, idempotency_key, action, request_hash, status_code, response_body, created_at)
		 VALUES ($1,$2,$3,$4,$5,0,NULL,NOW())
		 ON CONFLICT (project_id, idempotency_key, action) DO NOTHING`,
		idempotencyID, req.ProjectID, key, action, requestHash)
	if err != nil {
		return nil, nil, 0, false, fmt.Errorf("claim idempotency key: %w", err)
	}
	if claimed.RowsAffected() == 0 {
		var storedHash string
		var storedStatus int
		var storedBody []byte
		if err := tx.QueryRow(ctx,
			`SELECT request_hash, status_code, response_body
			 FROM idempotency_keys
			 WHERE project_id=$1 AND idempotency_key=$2 AND action=$3`,
			req.ProjectID, key, action).Scan(&storedHash, &storedStatus, &storedBody); err != nil {
			return nil, nil, 0, false, fmt.Errorf("load idempotency result: %w", err)
		}
		if storedHash != requestHash {
			return nil, nil, 0, false, ErrIdempotencyConflict
		}
		if storedStatus == 0 {
			return nil, nil, 0, false, ErrIdempotencyInProgress
		}
		if !json.Valid(storedBody) {
			return nil, nil, 0, false, fmt.Errorf("stored idempotency response is invalid")
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, nil, 0, false, err
		}
		return nil, storedBody, storedStatus, true, nil
	}

	now := time.Now()
	scheduledAt := taskScheduledAt(now, req.NotBefore)
	payload, err := snapshotProjectGenerationSettingsPayload(
		ctx, tx, req.ProjectID, req.TaskType, req.Payload, nil,
	)
	if err != nil {
		return nil, nil, 0, false, err
	}
	maxAttempts := s.maxAttempts(req.MaxAttempts)
	taskID := uuid.New().String()
	if _, err := tx.Exec(ctx,
		`INSERT INTO task_queue
		    (id, project_id, task_type, payload, status, priority, attempts, max_attempts, scheduled_at, created_at, updated_at)
		 VALUES ($1,$2,$3,$4,'pending',$5,0,$6,$7,$8,$8)`,
		taskID, req.ProjectID, req.TaskType, payload, req.Priority, maxAttempts, scheduledAt, now); err != nil {
		return nil, nil, 0, false, fmt.Errorf("enqueue idempotent task: %w", err)
	}
	task := &models.TaskQueueItem{
		ID: taskID, ProjectID: &req.ProjectID, TaskType: req.TaskType,
		Payload: payload, Status: "pending", Priority: req.Priority,
		Attempts: 0, MaxAttempts: maxAttempts, ScheduledAt: scheduledAt,
		CreatedAt: now, UpdatedAt: now,
	}
	responseBody, err := buildResponse(task)
	if err != nil || !json.Valid(responseBody) {
		if err == nil {
			err = errors.New("response builder returned invalid JSON")
		}
		return nil, nil, 0, false, err
	}
	completed, err := tx.Exec(ctx,
		`UPDATE idempotency_keys SET status_code=$2, response_body=$3
		 WHERE id=$1 AND status_code=0`, idempotencyID, statusCode, responseBody)
	if err != nil {
		return nil, nil, 0, false, fmt.Errorf("complete idempotency result: %w", err)
	}
	if completed.RowsAffected() == 0 {
		return nil, nil, 0, false, fmt.Errorf("idempotency claim changed before completion")
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, nil, 0, false, err
	}
	return task, responseBody, statusCode, false, nil
}
