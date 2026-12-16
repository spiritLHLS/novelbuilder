package services

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
)

// ProjectTaskStopTransition applies a project-owned artifact transition. A
// non-empty taskID batch is one bounded durable queue-control batch; an empty
// batch is the final project-wide artifact transition for that action.
type ProjectTaskStopTransition func(context.Context, *database.Tx, string, string, []string) error

func (s *TaskQueueService) PauseProject(ctx context.Context, projectID string) (int64, error) {
	return s.PauseProjectWithTransition(ctx, projectID, nil)
}

func (s *TaskQueueService) PauseProjectWithTransition(
	ctx context.Context,
	projectID string,
	transition ProjectTaskStopTransition,
) (int64, error) {
	return s.stopProjectWithTransition(ctx, projectID, "paused", "paused", transition, false, nil)
}

// PauseProjectWithTransitionAtLifecycleRevision rejects a pause that belongs
// to an older project-state request. The handler records the revision before
// it starts background control so a later resume/cancel/reset wins cleanly.
func (s *TaskQueueService) PauseProjectWithTransitionAtLifecycleRevision(
	ctx context.Context,
	projectID string,
	lifecycleRevision int64,
	transition ProjectTaskStopTransition,
) (int64, error) {
	return s.stopProjectWithTransition(ctx, projectID, "paused", "paused", transition, false, &lifecycleRevision)
}

func (s *TaskQueueService) ResumeProject(ctx context.Context, projectID string) (int64, error) {
	return s.ResumeProjectWithTransition(ctx, projectID, nil)
}

func (s *TaskQueueService) ResumeProjectWithTransition(
	ctx context.Context,
	projectID string,
	transition ProjectTaskStopTransition,
) (int64, error) {
	return s.resumeProjectFinalTransition(ctx, projectID, transition, nil)
}

// ResumeProjectWithGenerationSettingsTransition refreshes only paused tasks
// that use generation settings. It never keeps every paused task locked in one
// transaction: each small batch reads the current policy after locking only
// that batch, repairs durable cleanup checkpoints, and persists all payloads
// for the batch together. A concurrent policy save restarts the bounded pass
// so no task becomes pending with a mixed settings revision.
func (s *TaskQueueService) ResumeProjectWithGenerationSettingsTransition(
	ctx context.Context,
	projectID string,
	transition ProjectTaskStopTransition,
) (int64, error) {
	return s.resumeProjectWithGenerationSettingsTransition(ctx, projectID, transition, false, nil)
}

// ResumeProjectWithGenerationSettingsAndActivateTransition keeps a paused
// project unavailable to workers until its paused task checkpoints and policy
// snapshots have been refreshed. The final status and task transition commit
// together, so a worker cannot observe an active project with stale paused
// task payloads.
func (s *TaskQueueService) ResumeProjectWithGenerationSettingsAndActivateTransition(
	ctx context.Context,
	projectID string,
	transition ProjectTaskStopTransition,
) (int64, error) {
	return s.resumeProjectWithGenerationSettingsTransition(ctx, projectID, transition, true, nil)
}

// ResumeProjectWithGenerationSettingsAndActivateTransitionAtLifecycleRevision
// activates a project only if the same lifecycle request that paused it is
// still current after all paused payloads are refreshed.
func (s *TaskQueueService) ResumeProjectWithGenerationSettingsAndActivateTransitionAtLifecycleRevision(
	ctx context.Context,
	projectID string,
	lifecycleRevision int64,
	transition ProjectTaskStopTransition,
) (int64, error) {
	return s.resumeProjectWithGenerationSettingsTransition(
		ctx, projectID, transition, true, &lifecycleRevision,
	)
}

func (s *TaskQueueService) resumeProjectWithGenerationSettingsTransition(
	ctx context.Context,
	projectID string,
	transition ProjectTaskStopTransition,
	activateProject bool,
	expectedLifecycleRevision *int64,
) (int64, error) {
	if err := ensureProjectLifecycleRevision(ctx, s.db, projectID, expectedLifecycleRevision); err != nil {
		return 0, err
	}
	if err := s.drainProjectStopTransitions(ctx, projectID, expectedLifecycleRevision, transition); err != nil {
		return 0, err
	}
	if err := ensureProjectLifecycleRevision(ctx, s.db, projectID, expectedLifecycleRevision); err != nil {
		return 0, err
	}
	for attempt := 0; attempt < projectResumeGenerationSettingsAttempts; attempt++ {
		settings, err := LoadProjectGenerationSettings(ctx, s.db, projectID)
		if err != nil {
			return 0, err
		}
		if err := s.refreshPausedProjectGenerationTaskPayloads(
			ctx, projectID, *settings, expectedLifecycleRevision,
		); err != nil {
			if errors.Is(err, errProjectResumeGenerationSettingsChanged) {
				continue
			}
			return 0, err
		}
		affected, err := s.resumeProjectFinalTransitionWithActivationAtLifecycleRevision(
			ctx, projectID, transition, &settings.Revision, activateProject, expectedLifecycleRevision,
		)
		if errors.Is(err, errProjectResumeGenerationSettingsChanged) {
			continue
		}
		return affected, err
	}
	return 0, fmt.Errorf("%w while resuming project after %d attempts",
		ErrProjectGenerationSettingsConflict, projectResumeGenerationSettingsAttempts)
}

func (s *TaskQueueService) ResumeProjectWithPayloadTransition(
	ctx context.Context,
	projectID string,
	mutate ProjectTaskPayloadMutation,
	transition ProjectTaskStopTransition,
) (int64, error) {
	if err := s.drainProjectStopTransitions(ctx, projectID, nil, transition); err != nil {
		return 0, err
	}
	if mutate != nil {
		if err := s.mutatePausedProjectTaskPayloads(ctx, projectID, nil, false, nil, nil, mutate); err != nil {
			return 0, err
		}
	}
	return s.resumeProjectFinalTransition(ctx, projectID, transition, nil)
}

const (
	projectResumePayloadBatchSize           = 32
	projectResumeStatusBatchSize            = 32
	projectResumeGenerationSettingsAttempts = 3
)

var errProjectResumeGenerationSettingsChanged = errors.New("project generation settings changed during resume")

// refreshPausedProjectGenerationTaskPayloads refreshes one policy revision at
// a time. Every database round trip is bounded by projectResumePayloadBatchSize
// rows and contains no model or network calls.
func (s *TaskQueueService) refreshPausedProjectGenerationTaskPayloads(
	ctx context.Context,
	projectID string,
	settings models.ProjectGenerationSettings,
	expectedLifecycleRevision *int64,
) error {
	// A prior attempt may have moved a bounded status batch to pending before a
	// concurrent policy save forced a retry. The project remains paused, so
	// those rows are not claimable; refresh them together with the remaining
	// paused rows to prevent mixed policy revisions at final activation.
	return s.mutatePausedProjectTaskPayloads(ctx, projectID, projectGenerationSettingsTaskTypeList, true, &settings,
		expectedLifecycleRevision,
		func(_ context.Context, _ *database.Tx, task models.TaskQueueItem) (json.RawMessage, error) {
			payload, _, err := RestorePausedVolumeCleanupTaskPayload(task)
			if err != nil {
				return nil, err
			}
			task.Payload = payload
			refreshed, _, err := refreshPausedTaskGenerationSettingsSnapshot(task, settings)
			return refreshed, err
		},
	)
}

// mutatePausedProjectTaskPayloads walks paused rows using a stable cursor. A
// short transaction locks one batch, optionally verifies the project-policy
// revision after the task locks, then writes every changed JSON payload with a
// bounded CASE update. This avoids both N+1 writes and project-size transactions.
func (s *TaskQueueService) mutatePausedProjectTaskPayloads(
	ctx context.Context,
	projectID string,
	taskTypes []string,
	includePending bool,
	expectedSettings *models.ProjectGenerationSettings,
	expectedLifecycleRevision *int64,
	mutate ProjectTaskPayloadMutation,
) error {
	if mutate == nil {
		return nil
	}
	var cursor pausedProjectTaskPayloadCursor
	for {
		next, done, err := s.mutatePausedProjectTaskPayloadBatch(
			ctx, projectID, taskTypes, includePending, cursor, expectedSettings, expectedLifecycleRevision, mutate,
		)
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		cursor = next
	}
}

func (s *TaskQueueService) mutatePausedProjectTaskPayloadBatch(
	ctx context.Context,
	projectID string,
	taskTypes []string,
	includePending bool,
	cursor pausedProjectTaskPayloadCursor,
	expectedSettings *models.ProjectGenerationSettings,
	expectedLifecycleRevision *int64,
	mutate ProjectTaskPayloadMutation,
) (pausedProjectTaskPayloadCursor, bool, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return pausedProjectTaskPayloadCursor{}, false, err
	}
	defer tx.Rollback(ctx)
	stoppingID, err := findStoppingProjectTask(ctx, tx, projectID)
	if err != nil {
		return pausedProjectTaskPayloadCursor{}, false, err
	}
	if stoppingID != "" {
		return pausedProjectTaskPayloadCursor{}, false, fmt.Errorf("task %s is still stopping; retry project resume shortly", stoppingID)
	}
	pausedTasks, next, err := loadPausedProjectTaskPayloadBatch(
		ctx, tx, projectID, taskTypes, includePending, cursor, projectResumePayloadBatchSize,
	)
	if err != nil {
		return pausedProjectTaskPayloadCursor{}, false, err
	}
	if len(pausedTasks) == 0 {
		if err := ensureProjectLifecycleRevisionTx(ctx, tx, projectID, expectedLifecycleRevision); err != nil {
			return pausedProjectTaskPayloadCursor{}, false, err
		}
		if err := tx.Commit(ctx); err != nil {
			return pausedProjectTaskPayloadCursor{}, false, err
		}
		return pausedProjectTaskPayloadCursor{}, true, nil
	}
	if expectedSettings != nil || expectedLifecycleRevision != nil {
		// Workers and single-task resume lock task rows before reading the
		// project row. Preserve that order here to avoid lock inversion.
		current, lifecycleRevision, err := loadProjectGenerationSettingsForTaskResumeWithLifecycle(ctx, tx, projectID)
		if err != nil {
			return pausedProjectTaskPayloadCursor{}, false, err
		}
		if expectedLifecycleRevision != nil && lifecycleRevision != *expectedLifecycleRevision {
			return pausedProjectTaskPayloadCursor{}, false, fmt.Errorf(
				"%w: expected revision %d, got %d",
				ErrProjectLifecycleSuperseded, *expectedLifecycleRevision, lifecycleRevision,
			)
		}
		if expectedSettings != nil && current.Revision != expectedSettings.Revision {
			return pausedProjectTaskPayloadCursor{}, false, fmt.Errorf(
				"%w: expected revision %d, got %d",
				errProjectResumeGenerationSettingsChanged, expectedSettings.Revision, current.Revision,
			)
		}
	}
	updates, err := collectPausedProjectTaskPayloadUpdates(ctx, tx, pausedTasks, mutate)
	if err != nil {
		return pausedProjectTaskPayloadCursor{}, false, err
	}
	if err := updatePausedProjectTaskPayloads(ctx, tx, projectID, updates, includePending); err != nil {
		return pausedProjectTaskPayloadCursor{}, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return pausedProjectTaskPayloadCursor{}, false, err
	}
	return next, false, nil
}

// resumeProjectFinalTransition moves rows to pending after all optional JSON
// preparation has committed. Each status change is kept in a small task-first
// transaction so generation settings and lifecycle checks follow the queue's
// established task -> project lock order.
func (s *TaskQueueService) resumeProjectFinalTransition(
	ctx context.Context,
	projectID string,
	transition ProjectTaskStopTransition,
	expectedSettingsRevision *int64,
) (int64, error) {
	return s.resumeProjectFinalTransitionAtLifecycleRevision(
		ctx, projectID, transition, expectedSettingsRevision, nil,
	)
}

func (s *TaskQueueService) resumeProjectFinalTransitionAtLifecycleRevision(
	ctx context.Context,
	projectID string,
	transition ProjectTaskStopTransition,
	expectedSettingsRevision *int64,
	expectedLifecycleRevision *int64,
) (int64, error) {
	if err := ensureProjectLifecycleRevision(ctx, s.db, projectID, expectedLifecycleRevision); err != nil {
		return 0, err
	}
	if err := s.drainProjectStopTransitions(ctx, projectID, expectedLifecycleRevision, transition); err != nil {
		return 0, err
	}
	if err := ensureProjectLifecycleRevision(ctx, s.db, projectID, expectedLifecycleRevision); err != nil {
		return 0, err
	}
	return s.resumeProjectFinalTransitionWithActivationAtLifecycleRevision(
		ctx, projectID, transition, expectedSettingsRevision, false, expectedLifecycleRevision,
	)
}

func (s *TaskQueueService) resumeProjectFinalTransitionWithActivation(
	ctx context.Context,
	projectID string,
	transition ProjectTaskStopTransition,
	expectedSettingsRevision *int64,
	activateProject bool,
) (int64, error) {
	return s.resumeProjectFinalTransitionWithActivationAtLifecycleRevision(
		ctx, projectID, transition, expectedSettingsRevision, activateProject, nil,
	)
}

func (s *TaskQueueService) resumeProjectFinalTransitionWithActivationAtLifecycleRevision(
	ctx context.Context,
	projectID string,
	transition ProjectTaskStopTransition,
	expectedSettingsRevision *int64,
	activateProject bool,
	expectedLifecycleRevision *int64,
) (int64, error) {
	// Project lifecycle actions move the project to paused before calling this
	// method. Validate an activation request before releasing any task so an
	// invalid project state cannot leave a large project only partially resumed.
	if activateProject {
		if err := s.validateProjectResumeActivation(
			ctx, projectID, expectedSettingsRevision, expectedLifecycleRevision,
		); err != nil {
			return 0, err
		}
	}

	affected, err := s.resumePausedProjectTaskStatusBatches(
		ctx, projectID, expectedSettingsRevision, expectedLifecycleRevision,
	)
	if err != nil {
		return 0, err
	}

	if err := s.finishProjectResumeTransition(
		ctx, projectID, transition, expectedSettingsRevision, activateProject, expectedLifecycleRevision,
	); err != nil {
		return 0, err
	}
	return affected, nil
}

// validateProjectResumeActivation fails before task status changes when an
// activation cannot complete. The project lock is deliberately short-lived;
// long projects are resumed in the bounded batches below.
func (s *TaskQueueService) validateProjectResumeActivation(
	ctx context.Context,
	projectID string,
	expectedSettingsRevision *int64,
	expectedLifecycleRevision *int64,
) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := ensureProjectLifecycleRevisionTx(ctx, tx, projectID, expectedLifecycleRevision); err != nil {
		return err
	}
	if expectedSettingsRevision != nil {
		current, lifecycleRevision, err := loadProjectGenerationSettingsForTaskResumeWithLifecycle(ctx, tx, projectID)
		if err != nil {
			return err
		}
		if expectedLifecycleRevision != nil && lifecycleRevision != *expectedLifecycleRevision {
			return fmt.Errorf("%w: expected revision %d, got %d",
				ErrProjectLifecycleSuperseded, *expectedLifecycleRevision, lifecycleRevision)
		}
		if current.Revision != *expectedSettingsRevision {
			return fmt.Errorf("%w: expected revision %d, got %d",
				errProjectResumeGenerationSettingsChanged, *expectedSettingsRevision, current.Revision)
		}
	}
	var status string
	if err := tx.QueryRow(ctx, `SELECT status FROM projects WHERE id=$1 FOR UPDATE`, projectID).Scan(&status); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return ErrProjectNotFound
		}
		return fmt.Errorf("lock project before resume: %w", err)
	}
	if status != "paused" && status != "active" {
		return fmt.Errorf("%w: cannot resume project from %q", ErrInvalidProjectTransition, status)
	}
	return tx.Commit(ctx)
}

// resumePausedProjectTaskStatusBatches releases paused tasks in short,
// fixed-size transactions. Projects remain paused until the final activation,
// so workers cannot claim an early batch while a later batch is still being
// committed.
func (s *TaskQueueService) resumePausedProjectTaskStatusBatches(
	ctx context.Context,
	projectID string,
	expectedSettingsRevision *int64,
	expectedLifecycleRevision *int64,
) (int64, error) {
	var affected int64
	for {
		count, done, err := s.resumePausedProjectTaskStatusBatch(
			ctx, projectID, expectedSettingsRevision, expectedLifecycleRevision,
		)
		if err != nil {
			return 0, err
		}
		affected += count
		if done {
			return affected, nil
		}
	}
}

func (s *TaskQueueService) resumePausedProjectTaskStatusBatch(
	ctx context.Context,
	projectID string,
	expectedSettingsRevision *int64,
	expectedLifecycleRevision *int64,
) (int64, bool, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback(ctx)
	stoppingID, err := findStoppingProjectTask(ctx, tx, projectID)
	if err != nil {
		return 0, false, err
	}
	if stoppingID != "" {
		return 0, false, fmt.Errorf("task %s is still stopping; retry project resume shortly", stoppingID)
	}
	rows, err := tx.Query(ctx,
		`SELECT CAST(id AS TEXT) FROM task_queue
		 WHERE project_id=$1 AND status='paused' AND started_at IS NULL
		 ORDER BY created_at,id LIMIT $2 FOR UPDATE`,
		projectID, projectResumeStatusBatchSize,
	)
	if err != nil {
		return 0, false, err
	}
	ids := make([]string, 0, projectResumeStatusBatchSize)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, false, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, false, err
	}
	rows.Close()
	if err := ensureProjectLifecycleRevisionTx(ctx, tx, projectID, expectedLifecycleRevision); err != nil {
		return 0, false, err
	}
	if expectedSettingsRevision != nil {
		current, lifecycleRevision, err := loadProjectGenerationSettingsForTaskResumeWithLifecycle(ctx, tx, projectID)
		if err != nil {
			return 0, false, err
		}
		if expectedLifecycleRevision != nil && lifecycleRevision != *expectedLifecycleRevision {
			return 0, false, fmt.Errorf("%w: expected revision %d, got %d",
				ErrProjectLifecycleSuperseded, *expectedLifecycleRevision, lifecycleRevision)
		}
		if current.Revision != *expectedSettingsRevision {
			return 0, false, fmt.Errorf("%w: expected revision %d, got %d",
				errProjectResumeGenerationSettingsChanged, *expectedSettingsRevision, current.Revision)
		}
	}
	if len(ids) == 0 {
		if err := tx.Commit(ctx); err != nil {
			return 0, false, err
		}
		return 0, true, nil
	}
	tag, err := tx.Exec(ctx,
		`UPDATE task_queue
		 SET status='pending', provider_deferrals=0, error_message='', scheduled_at=NOW(),
		     started_at=NULL, execution_token=NULL, completed_at=NULL, updated_at=NOW()
		 WHERE project_id=$1 AND id=ANY($2::uuid[])
		   AND status='paused' AND started_at IS NULL`,
		projectID, ids,
	)
	if err != nil {
		return 0, false, err
	}
	if tag.RowsAffected() != int64(len(ids)) {
		return 0, false, fmt.Errorf("paused project tasks changed concurrently while resuming")
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, false, err
	}
	return int64(len(ids)), false, nil
}

// finishProjectResumeTransition runs only after every stopped task has been
// moved to pending. It keeps the final artifact synchronization and project
// activation atomic without holding locks for the full project task set.
func (s *TaskQueueService) finishProjectResumeTransition(
	ctx context.Context,
	projectID string,
	transition ProjectTaskStopTransition,
	expectedSettingsRevision *int64,
	activateProject bool,
	expectedLifecycleRevision *int64,
) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	stoppingID, err := findStoppingProjectTask(ctx, tx, projectID)
	if err != nil {
		return err
	}
	if stoppingID != "" {
		return fmt.Errorf("task %s is still stopping; retry project resume shortly", stoppingID)
	}
	if err := ensureProjectLifecycleRevisionTx(ctx, tx, projectID, expectedLifecycleRevision); err != nil {
		return err
	}
	if expectedSettingsRevision != nil {
		current, lifecycleRevision, err := loadProjectGenerationSettingsForTaskResumeWithLifecycle(ctx, tx, projectID)
		if err != nil {
			return err
		}
		if expectedLifecycleRevision != nil && lifecycleRevision != *expectedLifecycleRevision {
			return fmt.Errorf("%w: expected revision %d, got %d",
				ErrProjectLifecycleSuperseded, *expectedLifecycleRevision, lifecycleRevision)
		}
		if current.Revision != *expectedSettingsRevision {
			return fmt.Errorf("%w: expected revision %d, got %d",
				errProjectResumeGenerationSettingsChanged, *expectedSettingsRevision, current.Revision)
		}
	}
	if transition != nil {
		if err := transition(ctx, tx, projectID, "running", nil); err != nil {
			return err
		}
	}
	if activateProject {
		if err := activateProjectForResumeAtLifecycleRevision(ctx, tx, projectID, expectedLifecycleRevision); err != nil {
			return err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	return nil
}

// activateProjectForResume runs after paused task rows have been prepared and
// locked. It shares their transaction, so workers only see the active project
// once every resumed payload and artifact state is durable.
func activateProjectForResume(ctx context.Context, tx *database.Tx, projectID string) error {
	return activateProjectForResumeAtLifecycleRevision(ctx, tx, projectID, nil)
}

func activateProjectForResumeAtLifecycleRevision(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
	expectedLifecycleRevision *int64,
) error {
	var status string
	var lifecycleRevision int64
	if err := tx.QueryRow(ctx,
		`SELECT status,COALESCE(lifecycle_revision,0) FROM projects WHERE id=$1 FOR UPDATE`, projectID,
	).Scan(&status, &lifecycleRevision); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return ErrProjectNotFound
		}
		return fmt.Errorf("lock project for resume activation: %w", err)
	}
	if expectedLifecycleRevision != nil && lifecycleRevision != *expectedLifecycleRevision {
		return fmt.Errorf("%w: expected revision %d, got %d",
			ErrProjectLifecycleSuperseded, *expectedLifecycleRevision, lifecycleRevision)
	}
	switch status {
	case "active":
		return nil
	case "paused":
		updateQuery := `UPDATE projects SET status='active', updated_at=NOW() WHERE id=$1 AND status='paused'`
		updateArgs := []interface{}{projectID}
		if expectedLifecycleRevision != nil {
			updateQuery += ` AND COALESCE(lifecycle_revision,0)=$2`
			updateArgs = append(updateArgs, *expectedLifecycleRevision)
		}
		updated, err := tx.Exec(ctx,
			updateQuery, updateArgs...,
		)
		if err != nil {
			return fmt.Errorf("activate resumed project: %w", err)
		}
		if updated.RowsAffected() != 1 {
			return ErrInvalidProjectTransition
		}
		return nil
	default:
		return fmt.Errorf("%w: cannot resume project from %q", ErrInvalidProjectTransition, status)
	}
}

type pausedProjectTaskPayloadUpdate struct {
	TaskID  string
	Payload json.RawMessage
}

// PostgreSQL can reuse the task ID parameter in CASE and IN. SQLite expands
// every occurrence into a separate positional bind, so each task consumes its
// ID twice plus one payload bind, followed by the project bind. Keep batches
// below the shared cross-dialect limit rather than relying on a driver's much
// larger compiled maximum.
const pausedProjectTaskPayloadUpdateBatchSize = (bulkWriteParameterLimit - 1) / 3

type pausedProjectTaskPayloadCursor struct {
	CreatedAt string
	TaskID    string
}

func findStoppingProjectTask(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
) (string, error) {
	var stoppingID string
	err := tx.QueryRow(ctx,
		`SELECT id FROM task_queue
		 WHERE project_id=$1 AND status='paused' AND started_at IS NOT NULL
		 ORDER BY updated_at LIMIT 1`, projectID,
	).Scan(&stoppingID)
	if errors.Is(err, database.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return stoppingID, nil
}

func loadPausedProjectTaskPayloadBatch(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
	taskTypes []string,
	includePending bool,
	cursor pausedProjectTaskPayloadCursor,
	limit int,
) ([]models.TaskQueueItem, pausedProjectTaskPayloadCursor, error) {
	if limit <= 0 {
		return nil, pausedProjectTaskPayloadCursor{}, errors.New("paused project task payload batch limit must be positive")
	}
	query := `SELECT id,project_id,task_type,payload,status,started_at,CAST(created_at AS TEXT)
		 FROM task_queue
		 WHERE project_id=$1 AND status='paused' AND started_at IS NULL`
	if includePending {
		query = `SELECT id,project_id,task_type,payload,status,started_at,CAST(created_at AS TEXT)
		 FROM task_queue
		 WHERE project_id=$1 AND status IN ('paused','pending') AND started_at IS NULL`
	}
	args := []interface{}{projectID}
	if len(taskTypes) > 0 {
		query += fmt.Sprintf(" AND task_type=ANY($%d::text[])", len(args)+1)
		args = append(args, taskTypes)
	}
	if cursor.TaskID != "" {
		createdAtArg := len(args) + 1
		taskIDArg := createdAtArg + 1
		query += fmt.Sprintf(" AND (CAST(created_at AS TEXT)>$%d OR (CAST(created_at AS TEXT)=$%d AND id>$%d))",
			createdAtArg, createdAtArg, taskIDArg)
		args = append(args, cursor.CreatedAt, cursor.TaskID)
	}
	limitArg := len(args) + 1
	query += fmt.Sprintf(" ORDER BY created_at,id LIMIT $%d FOR UPDATE", limitArg)
	args = append(args, limit)
	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return nil, pausedProjectTaskPayloadCursor{}, err
	}
	tasks := make([]models.TaskQueueItem, 0, limit)
	lastCreatedAt := ""
	for rows.Next() {
		var task models.TaskQueueItem
		var createdAt string
		if err := rows.Scan(
			&task.ID, &task.ProjectID, &task.TaskType, &task.Payload, &task.Status, &task.StartedAt, &createdAt,
		); err != nil {
			rows.Close()
			return nil, pausedProjectTaskPayloadCursor{}, err
		}
		tasks = append(tasks, task)
		lastCreatedAt = createdAt
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, pausedProjectTaskPayloadCursor{}, err
	}
	// Release the cursor before reading project-level policy on the same
	// transaction. Some drivers keep a connection busy until Close is called,
	// even after Next has consumed the final row.
	rows.Close()
	if len(tasks) == 0 {
		return nil, pausedProjectTaskPayloadCursor{}, nil
	}
	last := tasks[len(tasks)-1]
	if lastCreatedAt == "" {
		return nil, pausedProjectTaskPayloadCursor{}, errors.New("paused project task has no created_at cursor")
	}
	return tasks, pausedProjectTaskPayloadCursor{CreatedAt: lastCreatedAt, TaskID: last.ID}, nil
}

func collectPausedProjectTaskPayloadUpdates(
	ctx context.Context,
	tx *database.Tx,
	tasks []models.TaskQueueItem,
	mutate ProjectTaskPayloadMutation,
) ([]pausedProjectTaskPayloadUpdate, error) {
	updates := make([]pausedProjectTaskPayloadUpdate, 0, len(tasks))
	for _, task := range tasks {
		payload, err := mutate(ctx, tx, task)
		if err != nil {
			return nil, err
		}
		if len(payload) == 0 || !json.Valid(payload) {
			return nil, fmt.Errorf("mutated project task payload for %s must be valid JSON", task.ID)
		}
		if len(payload) > maxTaskPayloadBytes {
			return nil, fmt.Errorf("task payload for %s exceeds 1 MiB", task.ID)
		}
		if err := validateTaskPayloadForPersistence(payload); err != nil {
			return nil, err
		}
		if !bytes.Equal(payload, task.Payload) {
			updates = append(updates, pausedProjectTaskPayloadUpdate{TaskID: task.ID, Payload: payload})
		}
	}
	return updates, nil
}

// updatePausedProjectTaskPayloads writes each bounded group with one CASE
// update. This avoids a per-task write/query loop when a project resumes many
// queued chapters, while remaining under SQLite's conservative bind limit.
func updatePausedProjectTaskPayloads(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
	updates []pausedProjectTaskPayloadUpdate,
	includePending bool,
) error {
	for start := 0; start < len(updates); start += pausedProjectTaskPayloadUpdateBatchSize {
		end := start + pausedProjectTaskPayloadUpdateBatchSize
		if end > len(updates) {
			end = len(updates)
		}
		batch := updates[start:end]
		args := make([]interface{}, 0, len(batch)*2+1)
		ids := make([]string, 0, len(batch))
		var query strings.Builder
		query.WriteString("UPDATE task_queue SET payload=CASE id")
		for _, update := range batch {
			idArg := len(args) + 1
			payloadArg := idArg + 1
			fmt.Fprintf(&query, " WHEN $%d THEN $%d::jsonb", idArg, payloadArg)
			args = append(args, update.TaskID, string(update.Payload))
			ids = append(ids, fmt.Sprintf("$%d", idArg))
		}
		projectArg := len(args) + 1
		args = append(args, projectID)
		query.WriteString(" ELSE payload END, updated_at=NOW() WHERE project_id=")
		fmt.Fprintf(&query, "$%d", projectArg)
		if includePending {
			query.WriteString(" AND status IN ('paused','pending')")
		} else {
			query.WriteString(" AND status='paused'")
		}
		query.WriteString(" AND started_at IS NULL AND id IN (")
		query.WriteString(strings.Join(ids, ","))
		query.WriteString(")")

		tag, err := tx.Exec(ctx, query.String(), args...)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != int64(len(batch)) {
			return fmt.Errorf("project resume tasks changed concurrently while refreshing payloads")
		}
	}
	return nil
}

// WaitProjectStopped waits until all handlers for a project have acknowledged
// cancellation. The persistent execution marker keeps this correct when the
// control request and the worker run in different server processes.
func (s *TaskQueueService) WaitProjectStopped(ctx context.Context, projectID string) error {
	return s.waitStopped(ctx, func() (int64, error) {
		var count int64
		err := s.db.QueryRow(ctx,
			`SELECT COUNT(*) FROM task_queue
					 WHERE project_id=$1 AND started_at IS NOT NULL
					   AND status IN ('running','paused','cancelled')
					   AND task_type NOT IN ('external_data_cleanup','reference_content_cleanup')`, projectID,
		).Scan(&count)
		return count, err
	})
}

func (s *TaskQueueService) WaitTasksStopped(ctx context.Context, taskIDs []string) error {
	return s.waitTasksStopped(ctx, taskIDs)
}

func (s *TaskQueueService) waitTasksStopped(ctx context.Context, taskIDs []string) error {
	if len(taskIDs) == 0 {
		return nil
	}
	return s.waitStopped(ctx, func() (int64, error) {
		var count int64
		err := s.db.GORM().WithContext(ctx).Table("task_queue").
			Where("id IN ? AND started_at IS NOT NULL AND status IN ?",
				taskIDs, []string{"running", "paused", "cancelled"}).
			Count(&count).Error
		return count, err
	})
}

func (s *TaskQueueService) waitStopped(ctx context.Context, countStopping func() (int64, error)) error {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		count, err := countStopping()
		if err != nil {
			return err
		}
		if count == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for project tasks to stop: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

func (s *TaskQueueService) ResetProjectTasks(ctx context.Context, projectID string) (int64, error) {
	return s.ResetProjectTasksWithTransition(ctx, projectID, nil)
}

func (s *TaskQueueService) ResetProjectTasksWithTransition(
	ctx context.Context,
	projectID string,
	transition ProjectTaskStopTransition,
) (int64, error) {
	return s.stopProjectWithTransition(ctx, projectID, "cancelled", "reset", transition, true, nil)
}

func (s *TaskQueueService) ResetProjectTasksWithTransitionAtLifecycleRevision(
	ctx context.Context,
	projectID string,
	lifecycleRevision int64,
	transition ProjectTaskStopTransition,
) (int64, error) {
	return s.stopProjectWithTransition(ctx, projectID, "cancelled", "reset", transition, true, &lifecycleRevision)
}
