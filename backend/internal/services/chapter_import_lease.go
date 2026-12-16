package services

import (
	"context"
	"errors"
	"fmt"

	"github.com/novelbuilder/backend/internal/database"
)

var ErrChapterImportLeaseLost = errors.New("chapter import execution lease was lost")

func lockChapterImportLease(ctx context.Context, tx *database.Tx, importID string) error {
	task := operationTaskFromContext(ctx)
	if task.ID == "" {
		return nil
	}
	if task.ExecutionToken == "" || task.Type != "chapter_import_process" {
		return fmt.Errorf("%w: invalid task context", ErrChapterImportLeaseLost)
	}

	var taskType, status string
	var executionToken *string
	if err := tx.QueryRow(ctx,
		`SELECT task_type,status,execution_token
		 FROM task_queue WHERE id=$1 FOR UPDATE`, task.ID,
	).Scan(&taskType, &status, &executionToken); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return fmt.Errorf("%w: task row no longer exists", ErrChapterImportLeaseLost)
		}
		return fmt.Errorf("lock chapter import task lease: %w", err)
	}
	if taskType != "chapter_import_process" || status != "running" ||
		executionToken == nil || *executionToken != task.ExecutionToken {
		return fmt.Errorf("%w: task is no longer the running owner", ErrChapterImportLeaseLost)
	}

	var currentTaskID *string
	if err := tx.QueryRow(ctx,
		`SELECT task_id FROM chapter_imports WHERE id=$1`, importID,
	).Scan(&currentTaskID); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return fmt.Errorf("%w: import row no longer exists", ErrChapterImportLeaseLost)
		}
		return fmt.Errorf("load chapter import owner: %w", err)
	}
	if currentTaskID == nil || *currentTaskID != task.ID {
		return fmt.Errorf("%w: import belongs to a different task", ErrChapterImportLeaseLost)
	}
	return nil
}
