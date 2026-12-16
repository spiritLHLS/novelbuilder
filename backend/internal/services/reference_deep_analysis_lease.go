package services

import (
	"context"
	"errors"
	"fmt"

	"github.com/novelbuilder/backend/internal/database"
)

var ErrReferenceDeepAnalysisLeaseLost = errors.New("reference deep analysis execution lease was lost")

func lockReferenceDeepAnalysisLease(ctx context.Context, tx *database.Tx, jobID string) error {
	task := operationTaskFromContext(ctx)
	if task.ID == "" {
		return nil
	}
	if task.ExecutionToken == "" || task.Type != taskTypeRefAnalysis {
		return fmt.Errorf("%w: invalid task context", ErrReferenceDeepAnalysisLeaseLost)
	}

	var taskProjectID, taskType, status string
	var executionToken *string
	if err := tx.QueryRow(ctx,
		`SELECT COALESCE(project_id::text,''),task_type,status,execution_token
		 FROM task_queue WHERE id=$1 FOR UPDATE`, task.ID,
	).Scan(&taskProjectID, &taskType, &status, &executionToken); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return fmt.Errorf("%w: task row no longer exists", ErrReferenceDeepAnalysisLeaseLost)
		}
		return fmt.Errorf("lock reference deep analysis task lease: %w", err)
	}
	if taskType != taskTypeRefAnalysis || status != "running" ||
		executionToken == nil || *executionToken != task.ExecutionToken {
		return fmt.Errorf("%w: task is no longer the running owner", ErrReferenceDeepAnalysisLeaseLost)
	}

	var currentTaskID *string
	var refID, projectID string
	if err := tx.QueryRow(ctx,
		`SELECT task_id,ref_id::text,project_id::text
		 FROM reference_analysis_jobs WHERE id=$1`, jobID,
	).Scan(&currentTaskID, &refID, &projectID); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return fmt.Errorf("%w: analysis job no longer exists", ErrReferenceDeepAnalysisLeaseLost)
		}
		return fmt.Errorf("load reference deep analysis owner: %w", err)
	}
	if currentTaskID == nil || *currentTaskID != task.ID {
		return fmt.Errorf("%w: analysis job belongs to a different task", ErrReferenceDeepAnalysisLeaseLost)
	}

	// A reset, content overwrite, or project/reference replacement can commit
	// after the worker has started a remote call. Task ownership alone is not
	// enough in that window: reject every later checkpoint from the old worker
	// once the durable reference lease has changed.
	var referenceProjectID, referenceJobID, referenceStatus string
	var resetToken, cleanupToken *string
	if err := tx.QueryRow(ctx,
		`SELECT project_id::text,COALESCE(analysis_job_id::text,''),status,
		        analysis_reset_token,content_cleanup_token
		 FROM reference_materials WHERE id=$1`, refID,
	).Scan(&referenceProjectID, &referenceJobID, &referenceStatus, &resetToken, &cleanupToken); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return fmt.Errorf("%w: reference row no longer exists", ErrReferenceDeepAnalysisLeaseLost)
		}
		return fmt.Errorf("load reference deep analysis state: %w", err)
	}
	if taskProjectID != projectID || referenceProjectID != projectID || referenceJobID != jobID || resetToken != nil || cleanupToken != nil ||
		referenceStatus == "deleting" || referenceStatus == "importing" || referenceStatus == "import_failed" {
		return fmt.Errorf("%w: reference analysis ownership changed", ErrReferenceDeepAnalysisLeaseLost)
	}
	return nil
}

func (s *ReferenceDeepAnalysisService) execAnalysisJobUpdateWithLease(
	ctx context.Context,
	jobID string,
	query string,
	args ...interface{},
) (database.CommandTag, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return database.CommandTag{}, err
	}
	defer tx.Rollback(ctx)
	if err := lockReferenceDeepAnalysisLease(ctx, tx, jobID); err != nil {
		return database.CommandTag{}, err
	}
	tag, err := tx.Exec(ctx, query, args...)
	if err != nil {
		return database.CommandTag{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return database.CommandTag{}, err
	}
	return tag, nil
}
