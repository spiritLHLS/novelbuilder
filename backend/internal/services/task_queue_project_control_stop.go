package services

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
)

const projectStopTaskBatchSize = 32

func (s *TaskQueueService) CancelProject(ctx context.Context, projectID string) (int64, error) {
	return s.CancelProjectWithTransition(ctx, projectID, nil)
}

func (s *TaskQueueService) CancelProjectWithTransition(
	ctx context.Context,
	projectID string,
	transition ProjectTaskStopTransition,
) (int64, error) {
	return s.stopProjectWithTransition(ctx, projectID, "cancelled", "cancelled", transition, false, nil)
}

func (s *TaskQueueService) CancelProjectWithTransitionAtLifecycleRevision(
	ctx context.Context,
	projectID string,
	lifecycleRevision int64,
	transition ProjectTaskStopTransition,
) (int64, error) {
	return s.stopProjectWithTransition(ctx, projectID, "cancelled", "cancelled", transition, false, &lifecycleRevision)
}

func (s *TaskQueueService) stopProjectWithTransition(
	ctx context.Context,
	projectID, targetStatus, transitionAction string,
	transition ProjectTaskStopTransition,
	resetAttempts bool,
	expectedLifecycleRevision *int64,
) (int64, error) {
	if targetStatus != "paused" && targetStatus != "cancelled" {
		return 0, fmt.Errorf("unsupported project task stop status %q", targetStatus)
	}
	if !isProjectStopTransitionAction(transitionAction) {
		return 0, fmt.Errorf("unsupported project artifact stop action %q", transitionAction)
	}
	if err := ensureProjectLifecycleRevision(ctx, s.db, projectID, expectedLifecycleRevision); err != nil {
		return 0, err
	}
	// Complete a durable batch left by an interrupted older request before
	// claiming the next action. Recovery invokes artifact callbacks, so it must
	// use the same lifecycle fence as the caller. Batches are token-scoped, so a
	// cancel can never accidentally finalize a different pause/reset request
	// merely because the action text is the same.
	if err := s.drainProjectStopTransitions(ctx, projectID, expectedLifecycleRevision, transition); err != nil {
		return 0, err
	}
	// A newer lifecycle request can arrive while an older durable batch is being
	// drained. Do not mark new queue rows after that request has taken control.
	if err := ensureProjectLifecycleRevision(ctx, s.db, projectID, expectedLifecycleRevision); err != nil {
		return 0, err
	}

	// Mark all affected tasks in one short set operation. The durable marker lets
	// later transactions roll back task-owned artifacts in fixed batches without
	// retaining project-sized row locks or stopping cleanup work queued by the
	// rollback itself.
	controlToken := uuid.NewString()
	var (
		tag database.CommandTag
		err error
	)
	stopQuery := ""
	stopArgs := []interface{}{}
	if targetStatus == "paused" {
		stopQuery = `UPDATE task_queue
			 SET status='paused', error_message=$1,
			     started_at=CASE WHEN status='pending' THEN NULL ELSE started_at END,
			     control_token=$3, control_action=$4, updated_at=NOW()
				 WHERE project_id=$2 AND status IN ('pending','running')
				   AND task_type NOT IN ('external_data_cleanup','reference_content_cleanup')`
		stopArgs = []interface{}{"project pause requested", projectID, controlToken, transitionAction}
	} else {
		stopQuery = `UPDATE task_queue
			 SET status='cancelled', error_message=$1, completed_at=NOW(),
			     control_token=$3, control_action=$4, updated_at=NOW()
				 WHERE project_id=$2 AND status IN ('pending','running','paused')
				   AND task_type NOT IN ('external_data_cleanup','reference_content_cleanup')`
		stopArgs = []interface{}{"project cancel requested", projectID, controlToken, transitionAction}
	}
	if expectedLifecycleRevision != nil {
		stopQuery += ` AND EXISTS(
			SELECT 1 FROM projects
			WHERE id=$2 AND COALESCE(lifecycle_revision,0)=$5
		)`
		stopArgs = append(stopArgs, *expectedLifecycleRevision)
	}
	tag, err = s.db.Exec(ctx, stopQuery, stopArgs...)
	if err != nil {
		return 0, err
	}
	if err := ensureProjectLifecycleRevision(ctx, s.db, projectID, expectedLifecycleRevision); err != nil {
		return 0, err
	}
	runningIDs, err := loadProjectControlRunningTaskIDs(ctx, s.db, projectID, controlToken)
	if err != nil {
		return 0, err
	}
	for _, id := range runningIDs {
		s.interruptRunning(id)
	}

	if err := s.drainProjectStopTransitionToken(
		ctx, projectID, controlToken, transitionAction, expectedLifecycleRevision, transition, true,
	); err != nil {
		return 0, err
	}
	if resetAttempts {
		if err := s.resetProjectTaskAttempts(ctx, projectID, expectedLifecycleRevision); err != nil {
			return 0, err
		}
	}
	return tag.RowsAffected(), nil
}

func isProjectStopTransitionAction(action string) bool {
	switch action {
	case "paused", "cancelled", "reset":
		return true
	default:
		return false
	}
}

func ensureProjectLifecycleRevision(
	ctx context.Context,
	db *database.DB,
	projectID string,
	expectedRevision *int64,
) error {
	if expectedRevision == nil {
		return nil
	}
	var current int64
	if err := db.QueryRow(ctx,
		`SELECT COALESCE(lifecycle_revision,0) FROM projects WHERE id=$1`, projectID,
	).Scan(&current); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return ErrProjectNotFound
		}
		return fmt.Errorf("load project lifecycle revision: %w", err)
	}
	if current != *expectedRevision {
		return fmt.Errorf("%w: expected revision %d, got %d",
			ErrProjectLifecycleSuperseded, *expectedRevision, current)
	}
	return nil
}

func ensureProjectLifecycleRevisionTx(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
	expectedRevision *int64,
) error {
	if expectedRevision == nil {
		return nil
	}
	var current int64
	if err := tx.QueryRow(ctx,
		`SELECT COALESCE(lifecycle_revision,0) FROM projects WHERE id=$1 FOR UPDATE`, projectID,
	).Scan(&current); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return ErrProjectNotFound
		}
		return fmt.Errorf("load project lifecycle revision in queue transition: %w", err)
	}
	if current != *expectedRevision {
		return fmt.Errorf("%w: expected revision %d, got %d",
			ErrProjectLifecycleSuperseded, *expectedRevision, current)
	}
	return nil
}

func loadProjectControlRunningTaskIDs(
	ctx context.Context,
	db *database.DB,
	projectID, controlToken string,
) ([]string, error) {
	rows, err := db.Query(ctx,
		`SELECT CAST(id AS TEXT) FROM task_queue
		 WHERE project_id=$1 AND control_token=$2 AND started_at IS NOT NULL
		 ORDER BY created_at,id`, projectID, controlToken)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := make([]string, 0, 1)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return ids, nil
}

// drainProjectStopTransitions finishes any durable project-control markers.
// A request interrupted after the set update can therefore be recovered by a
// later pause, cancel, reset, or resume without re-running model calls.
func (s *TaskQueueService) drainProjectStopTransitions(
	ctx context.Context,
	projectID string,
	expectedLifecycleRevision *int64,
	transition ProjectTaskStopTransition,
) error {
	if err := ensureProjectLifecycleRevision(ctx, s.db, projectID, expectedLifecycleRevision); err != nil {
		return err
	}
	for {
		var controlToken, action string
		err := s.db.QueryRow(ctx,
			`SELECT control_token,control_action FROM task_queue
			 WHERE project_id=$1 AND control_token IS NOT NULL AND control_action<>''
			 ORDER BY updated_at,id LIMIT 1`, projectID,
		).Scan(&controlToken, &action)
		if errors.Is(err, database.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if !isProjectStopTransitionAction(action) {
			return fmt.Errorf("invalid durable project stop action %q", action)
		}
		if err := s.drainProjectStopTransitionToken(
			ctx, projectID, controlToken, action, expectedLifecycleRevision, transition, false,
		); err != nil {
			return err
		}
	}
}

// drainProjectStopTransitionToken drains exactly one durable request. The
// token is important: action names repeat across user requests, while a token
// identifies the one state transition whose artifact callback may finalize.
func (s *TaskQueueService) drainProjectStopTransitionToken(
	ctx context.Context,
	projectID string,
	controlToken, action string,
	expectedLifecycleRevision *int64,
	transition ProjectTaskStopTransition,
	allowEmptyFinal bool,
) error {
	for {
		done, err := s.drainProjectStopTransitionTokenBatch(
			ctx, projectID, controlToken, action, expectedLifecycleRevision, transition, allowEmptyFinal,
		)
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		allowEmptyFinal = false
	}
}

func (s *TaskQueueService) drainProjectStopTransitionTokenBatch(
	ctx context.Context,
	projectID string,
	controlToken, action string,
	expectedLifecycleRevision *int64,
	transition ProjectTaskStopTransition,
	allowEmptyFinal bool,
) (bool, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)

	if !isProjectStopTransitionAction(action) {
		return false, fmt.Errorf("invalid durable project stop action %q", action)
	}
	rows, err := tx.Query(ctx,
		`SELECT CAST(id AS TEXT) FROM task_queue
		 WHERE project_id=$1 AND control_token=$2 AND control_action=$3
		 ORDER BY created_at,id LIMIT $4 FOR UPDATE`,
		projectID, controlToken, action, projectStopTaskBatchSize)
	if err != nil {
		return false, err
	}
	taskIDs := make([]string, 0, projectStopTaskBatchSize)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return false, err
		}
		taskIDs = append(taskIDs, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return false, err
	}
	rows.Close()
	// Queue workers and single-task controls lock task rows before the owning
	// project. Keep the same order here; taking the project first can deadlock a
	// worker that already owns one of this batch's task rows.
	if err := ensureProjectLifecycleRevisionTx(ctx, tx, projectID, expectedLifecycleRevision); err != nil {
		return false, err
	}
	if len(taskIDs) == 0 {
		if allowEmptyFinal {
			if transition != nil {
				if err := transition(ctx, tx, projectID, action, nil); err != nil {
					return false, err
				}
			}
		}
		if err := tx.Commit(ctx); err != nil {
			return false, err
		}
		return true, nil
	}

	if transition != nil {
		if err := transition(ctx, tx, projectID, action, taskIDs); err != nil {
			return false, err
		}
	}
	cleared, err := tx.Exec(ctx,
		`UPDATE task_queue SET control_token=NULL,control_action='',updated_at=NOW()
		 WHERE project_id=$1 AND control_token=$2 AND control_action=$3 AND id=ANY($4::uuid[])`,
		projectID, controlToken, action, taskIDs)
	if err != nil {
		return false, err
	}
	if cleared.RowsAffected() != int64(len(taskIDs)) {
		if lifecycleErr := ensureProjectLifecycleRevisionTx(ctx, tx, projectID, expectedLifecycleRevision); lifecycleErr != nil {
			return false, lifecycleErr
		}
		return false, fmt.Errorf("project stop task batch changed concurrently")
	}
	var remaining bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM task_queue
		 WHERE project_id=$1 AND control_token=$2)`,
		projectID, controlToken,
	).Scan(&remaining); err != nil {
		return false, err
	}
	if !remaining && transition != nil {
		if err := ensureProjectLifecycleRevisionTx(ctx, tx, projectID, expectedLifecycleRevision); err != nil {
			return false, err
		}
		if err := transition(ctx, tx, projectID, action, nil); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return !remaining, nil
}

// resetProjectTaskAttempts keeps each task group small and locks the current
// lifecycle revision after its task rows. That order matches the rest of queue
// control and prevents an older reset sweep from modifying a task after a newer
// pause, resume, or terminate request has taken ownership of the project.
func (s *TaskQueueService) resetProjectTaskAttempts(
	ctx context.Context,
	projectID string,
	expectedLifecycleRevision *int64,
) error {
	for {
		tx, err := s.db.Begin(ctx)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx,
			`SELECT CAST(id AS TEXT) FROM task_queue
			 WHERE project_id=$1 AND status IN ('failed','cancelled')
			   AND (attempts<>0 OR error_message<>'reset requested')
			 ORDER BY updated_at,id LIMIT $2 FOR UPDATE SKIP LOCKED`, projectID, projectStopTaskBatchSize)
		if err != nil {
			tx.Rollback(ctx)
			return err
		}
		ids := make([]string, 0, projectStopTaskBatchSize)
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				tx.Rollback(ctx)
				return err
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			tx.Rollback(ctx)
			return err
		}
		rows.Close()
		if err := ensureProjectLifecycleRevisionTx(ctx, tx, projectID, expectedLifecycleRevision); err != nil {
			tx.Rollback(ctx)
			return err
		}
		if len(ids) == 0 {
			if err := tx.Commit(ctx); err != nil {
				return err
			}
			return nil
		}
		if _, err := tx.Exec(ctx,
			`UPDATE task_queue SET attempts=0,provider_deferrals=0,error_message='reset requested',updated_at=NOW()
			 WHERE project_id=$1 AND id=ANY($2::uuid[])`, projectID, ids); err != nil {
			tx.Rollback(ctx)
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
	}
}
