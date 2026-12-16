package services

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/novelbuilder/backend/internal/database"
)

var ErrOperationTaskLeaseLost = errors.New("operation task execution lease was lost")

func checkOperationTaskLease(
	ctx context.Context,
	db *database.DB,
	expectedProjectID string,
) error {
	if err := checkAgentSessionExecutionLease(ctx, db, expectedProjectID); err != nil {
		return err
	}
	task := operationTaskFromContext(ctx)
	if task.ID == "" {
		return nil
	}
	if task.ExecutionToken == "" || strings.TrimSpace(task.Type) == "" {
		return fmt.Errorf("%w: invalid task context", ErrOperationTaskLeaseLost)
	}

	var projectID, taskType, status string
	var executionToken *string
	if err := db.QueryRow(ctx,
		`SELECT COALESCE(CAST(project_id AS TEXT),''),task_type,status,execution_token
		 FROM task_queue WHERE id=$1`, task.ID,
	).Scan(&projectID, &taskType, &status, &executionToken); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return fmt.Errorf("%w: task row no longer exists", ErrOperationTaskLeaseLost)
		}
		return fmt.Errorf("check operation task lease: %w", err)
	}
	return validateOperationTaskLease(
		task, expectedProjectID, projectID, taskType, status, executionToken,
	)
}

// CheckOperationTaskLease allows thin queue handlers to fence external work
// before invoking a service that intentionally has no database dependency.
func CheckOperationTaskLease(
	ctx context.Context,
	db *database.DB,
	expectedProjectID string,
) error {
	return checkOperationTaskLease(ctx, db, expectedProjectID)
}

// lockOperationTaskLease fences business writes made by queue workers. Manual
// API calls carry no operation task and remain unaffected. Queue-backed writes
// lock the task row before project or chapter rows, matching pause/cancel order.
func lockOperationTaskLease(
	ctx context.Context,
	tx *database.Tx,
	expectedProjectID string,
) error {
	task := operationTaskFromContext(ctx)
	if task.ID != "" {
		if task.ExecutionToken == "" || strings.TrimSpace(task.Type) == "" {
			return fmt.Errorf("%w: invalid task context", ErrOperationTaskLeaseLost)
		}

		var projectID, taskType, status string
		var executionToken *string
		if err := tx.QueryRow(ctx,
			`SELECT COALESCE(CAST(project_id AS TEXT),''),task_type,status,execution_token
			 FROM task_queue WHERE id=$1 FOR UPDATE`, task.ID,
		).Scan(&projectID, &taskType, &status, &executionToken); err != nil {
			if errors.Is(err, database.ErrNoRows) {
				return fmt.Errorf("%w: task row no longer exists", ErrOperationTaskLeaseLost)
			}
			return fmt.Errorf("lock operation task lease: %w", err)
		}
		if err := validateOperationTaskLease(
			task, expectedProjectID, projectID, taskType, status, executionToken,
		); err != nil {
			return err
		}
	}
	return lockAgentSessionExecutionLease(ctx, tx, expectedProjectID)
}

// LockOperationTaskLease is the workflow mutation guard. It is exported only
// so the workflow package can receive the guard without importing services and
// creating a package cycle.
func LockOperationTaskLease(
	ctx context.Context,
	tx *database.Tx,
	expectedProjectID string,
) error {
	return lockOperationTaskLease(ctx, tx, expectedProjectID)
}

func validateOperationTaskLease(
	task operationTaskContext,
	expectedProjectID, projectID, taskType, status string,
	executionToken *string,
) error {
	if taskType != task.Type || status != "running" || executionToken == nil ||
		*executionToken != task.ExecutionToken {
		return fmt.Errorf("%w: task is no longer the running owner", ErrOperationTaskLeaseLost)
	}
	if expectedProjectID = strings.TrimSpace(expectedProjectID); expectedProjectID != "" && projectID != expectedProjectID {
		return fmt.Errorf(
			"%w: task project %q does not own project %q",
			ErrOperationTaskLeaseLost, projectID, expectedProjectID,
		)
	}
	return nil
}
