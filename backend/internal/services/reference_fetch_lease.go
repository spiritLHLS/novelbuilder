package services

import (
	"context"
	"errors"
	"fmt"

	"github.com/novelbuilder/backend/internal/database"
)

var (
	ErrReferenceFetchLeaseLost    = errors.New("reference download execution lease was lost")
	ErrReferenceAnalysisLeaseLost = errors.New("reference analysis execution lease was lost")
)

// lockReferenceFetchLease fences business-row writes made by queue workers.
// Manual recovery calls do not carry an operation task and remain available.
// Queue-backed calls lock the task row first, matching task pause/cancel order,
// so the execution token cannot be replaced before the short transaction ends.
func lockReferenceFetchLease(ctx context.Context, tx *database.Tx, refID string) error {
	task := operationTaskFromContext(ctx)
	if task.ID == "" {
		return nil
	}
	if task.ExecutionToken == "" || task.Type != "reference_fetch_import" {
		return fmt.Errorf("%w: invalid task context", ErrReferenceFetchLeaseLost)
	}

	var taskType, status string
	var executionToken *string
	if err := tx.QueryRow(ctx,
		`SELECT task_type,status,execution_token
		 FROM task_queue WHERE id=$1 FOR UPDATE`, task.ID,
	).Scan(&taskType, &status, &executionToken); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return fmt.Errorf("%w: task row no longer exists", ErrReferenceFetchLeaseLost)
		}
		return fmt.Errorf("lock reference download task lease: %w", err)
	}
	if taskType != "reference_fetch_import" || status != "running" ||
		executionToken == nil || *executionToken != task.ExecutionToken {
		return fmt.Errorf("%w: task is no longer the running owner", ErrReferenceFetchLeaseLost)
	}

	var fetchTaskID *string
	if err := tx.QueryRow(ctx,
		`SELECT fetch_task_id FROM reference_materials WHERE id=$1`, refID,
	).Scan(&fetchTaskID); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return fmt.Errorf("%w: reference row no longer exists", ErrReferenceFetchLeaseLost)
		}
		return fmt.Errorf("load reference download owner: %w", err)
	}
	if fetchTaskID == nil || *fetchTaskID != task.ID {
		return fmt.Errorf("%w: reference belongs to a different task", ErrReferenceFetchLeaseLost)
	}
	return nil
}

func lockReferenceAnalysisLease(ctx context.Context, tx *database.Tx, refID string) error {
	task := operationTaskFromContext(ctx)
	if task.ID == "" {
		return nil
	}
	if task.ExecutionToken == "" || task.Type != "reference_analyze" {
		return fmt.Errorf("%w: invalid task context", ErrReferenceAnalysisLeaseLost)
	}

	var taskType, status string
	var executionToken *string
	if err := tx.QueryRow(ctx,
		`SELECT task_type,status,execution_token
		 FROM task_queue WHERE id=$1 FOR UPDATE`, task.ID,
	).Scan(&taskType, &status, &executionToken); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return fmt.Errorf("%w: task row no longer exists", ErrReferenceAnalysisLeaseLost)
		}
		return fmt.Errorf("lock reference analysis task lease: %w", err)
	}
	if taskType != "reference_analyze" || status != "running" ||
		executionToken == nil || *executionToken != task.ExecutionToken {
		return fmt.Errorf("%w: task is no longer the running owner", ErrReferenceAnalysisLeaseLost)
	}

	var analysisTaskID *string
	if err := tx.QueryRow(ctx,
		`SELECT analysis_task_id FROM reference_materials WHERE id=$1`, refID,
	).Scan(&analysisTaskID); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return fmt.Errorf("%w: reference row no longer exists", ErrReferenceAnalysisLeaseLost)
		}
		return fmt.Errorf("load reference analysis owner: %w", err)
	}
	if analysisTaskID == nil || *analysisTaskID != task.ID {
		return fmt.Errorf("%w: reference belongs to a different task", ErrReferenceAnalysisLeaseLost)
	}
	return nil
}
