package services

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
)

var projectGenerationSettingsTaskTypes = map[string]struct{}{
	"blueprint_generate":        {},
	"blueprint_discuss":         {},
	"chapter_batch_generate":    {},
	"chapter_generate":          {},
	"chapter_import_process":    {},
	"chapter_regenerate":        {},
	"chapter_quality_check":     {},
	"generate_chapter_outlines": {},
	"generate_next_chapter":     {},
	"narrative_long_review":     {},
	"quality_full_recheck":      {},
	"reference_analysis":        {},
	"volume_ai_cleanup":         {},
}

// projectGenerationSettingsTaskTypeList is intentionally stable because it is
// passed to the queue's bounded resume query. Keep it in sync with the set
// above, which remains the O(1) classification used by enqueue and resume.
var projectGenerationSettingsTaskTypeList = []string{
	"blueprint_generate",
	"blueprint_discuss",
	"chapter_batch_generate",
	"chapter_generate",
	"chapter_import_process",
	"chapter_regenerate",
	"chapter_quality_check",
	"generate_chapter_outlines",
	"generate_next_chapter",
	"narrative_long_review",
	"quality_full_recheck",
	"reference_analysis",
	"volume_ai_cleanup",
}

func isProjectGenerationSettingsTask(taskType string) bool {
	_, ok := projectGenerationSettingsTaskTypes[strings.TrimSpace(taskType)]
	return ok
}

type projectGenerationSettingsSnapshotCache map[string]models.ProjectGenerationSettings

// loadProjectGenerationSettingsSnapshotBatch reads every project policy needed
// by one bounded enqueue transaction at once. A large multi-project batch must
// not turn policy snapshotting into one query per task.
func loadProjectGenerationSettingsSnapshotBatch(
	ctx context.Context,
	tx *database.Tx,
	projectIDs []string,
) (projectGenerationSettingsSnapshotCache, error) {
	cache := make(projectGenerationSettingsSnapshotCache, len(projectIDs))
	if len(projectIDs) == 0 {
		return cache, nil
	}
	rows, err := tx.Query(ctx,
		`SELECT CAST(id AS TEXT),COALESCE(CAST(generation_settings AS TEXT),'{}'),
		        COALESCE(generation_settings_revision,0)
		 FROM projects WHERE id=ANY($1::uuid[]) ORDER BY id`, projectIDs,
	)
	if err != nil {
		return nil, fmt.Errorf("load project generation settings for batch tasks: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var projectID, raw string
		var revision int64
		if err := rows.Scan(&projectID, &raw, &revision); err != nil {
			return nil, fmt.Errorf("scan project generation settings for batch tasks: %w", err)
		}
		settings, err := decodeStoredProjectGenerationSettings(raw, revision)
		if err != nil {
			return nil, err
		}
		cache[projectID] = settings
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate project generation settings for batch tasks: %w", err)
	}
	for _, projectID := range projectIDs {
		if _, ok := cache[projectID]; !ok {
			return nil, fmt.Errorf("load project generation settings for batch tasks: %w", database.ErrNoRows)
		}
	}
	return cache, nil
}

func hasTrustedTaskGenerationSettingsSnapshot(ctx context.Context, projectID string) bool {
	task := operationTaskFromContext(ctx)
	return task.ID != "" && strings.TrimSpace(task.ProjectID) == projectID &&
		strings.TrimSpace(task.Type) != "" && task.ExecutionToken != ""
}

// snapshotProjectGenerationSettingsPayload stores a non-secret project-policy
// baseline while the project row is locked. It prevents an HTTP caller from
// selecting its own generation policy and gives paused/retried work a valid
// payload, while a still-pending task is deliberately refreshed immediately
// before its worker starts it. Existing snapshots are trusted only when a
// running queue worker for the same project explicitly chains follow-up work.
func snapshotProjectGenerationSettingsPayload(
	ctx context.Context,
	tx *database.Tx,
	projectID, taskType string,
	payload json.RawMessage,
	cache projectGenerationSettingsSnapshotCache,
) (json.RawMessage, error) {
	if len(payload) == 0 {
		payload = json.RawMessage("{}")
	}
	if err := validateTaskPayloadForPersistence(payload); err != nil {
		return nil, err
	}
	if !isProjectGenerationSettingsTask(taskType) {
		return payload, nil
	}

	var object map[string]json.RawMessage
	if err := json.Unmarshal(payload, &object); err != nil || object == nil {
		if err == nil {
			err = fmt.Errorf("payload must be a JSON object")
		}
		return nil, fmt.Errorf("snapshot project generation settings: %w", err)
	}
	if existing, ok := object["generation_settings"]; ok &&
		len(bytes.TrimSpace(existing)) > 0 && !bytes.Equal(bytes.TrimSpace(existing), []byte("null")) {
		if hasTrustedTaskGenerationSettingsSnapshot(ctx, projectID) {
			var settings models.ProjectGenerationSettings
			if err := json.Unmarshal(existing, &settings); err != nil {
				return nil, fmt.Errorf("decode trusted task generation settings snapshot: %w", err)
			}
			if _, err := NormalizeProjectGenerationSettings(settings); err != nil {
				return nil, fmt.Errorf("validate trusted task generation settings snapshot: %w", err)
			}
			return payload, nil
		}
	}

	settings, ok := cache[projectID]
	if !ok {
		var raw string
		var revision int64
		if err := tx.QueryRow(ctx,
			`SELECT COALESCE(CAST(generation_settings AS TEXT),'{}'),
			        COALESCE(generation_settings_revision,0)
			 FROM projects WHERE id=$1`, projectID,
		).Scan(&raw, &revision); err != nil {
			return nil, fmt.Errorf("load project generation settings for task: %w", err)
		}
		settings = DefaultProjectGenerationSettings()
		if strings.TrimSpace(raw) != "" && strings.TrimSpace(raw) != "{}" {
			if err := json.Unmarshal([]byte(raw), &settings); err != nil {
				return nil, fmt.Errorf("decode project generation settings for task: %w", err)
			}
		}
		settings.Revision = revision
		normalized, err := NormalizeProjectGenerationSettings(settings)
		if err != nil {
			return nil, fmt.Errorf("normalize project generation settings for task: %w", err)
		}
		settings = normalized
		if cache != nil {
			cache[projectID] = settings
		}
	}
	encoded, err := json.Marshal(settings)
	if err != nil {
		return nil, fmt.Errorf("encode project generation settings for task: %w", err)
	}
	object["generation_settings"] = encoded
	snapshotted, err := json.Marshal(object)
	if err != nil {
		return nil, fmt.Errorf("encode task generation settings snapshot: %w", err)
	}
	if len(snapshotted) > maxTaskPayloadBytes {
		return nil, fmt.Errorf("task payload exceeds 1 MiB after generation settings snapshot")
	}
	return snapshotted, nil
}

// RefreshPausedTaskGenerationSettingsSnapshot applies an explicitly saved
// project policy at a pause/resume boundary. Running work keeps the snapshot it
// claimed, while pending work is refreshed separately at its claim boundary.
func RefreshPausedTaskGenerationSettingsSnapshot(
	ctx context.Context,
	db *database.DB,
	task models.TaskQueueItem,
) (json.RawMessage, bool, error) {
	if db == nil || task.ProjectID == nil || strings.TrimSpace(*task.ProjectID) == "" {
		return task.Payload, false, nil
	}
	if !isProjectGenerationSettingsTask(task.TaskType) {
		return task.Payload, false, nil
	}
	current, err := LoadProjectGenerationSettings(ctx, db, *task.ProjectID)
	if err != nil {
		return nil, false, fmt.Errorf("load project generation settings for paused task: %w", err)
	}
	return refreshPausedTaskGenerationSettingsSnapshot(task, *current)
}

// RefreshPausedTaskGenerationSettingsSnapshotInTransaction is the atomic
// variant used by queue resume. It reads the project policy while the task row
// is locked, so a paused task cannot resume with a stale policy due to a race
// between its preflight and status transition.
func RefreshPausedTaskGenerationSettingsSnapshotInTransaction(
	ctx context.Context,
	tx *database.Tx,
	task models.TaskQueueItem,
) (json.RawMessage, bool, error) {
	if task.ProjectID == nil || strings.TrimSpace(*task.ProjectID) == "" ||
		!isProjectGenerationSettingsTask(task.TaskType) {
		return task.Payload, false, nil
	}
	if tx == nil {
		return nil, false, errors.New("transaction is required to refresh paused task generation settings")
	}
	current, err := loadProjectGenerationSettingsForTaskResume(ctx, tx, *task.ProjectID)
	if err != nil {
		return nil, false, err
	}
	return refreshPausedTaskGenerationSettingsSnapshot(task, current)
}

// RefreshPendingTaskGenerationSettingsSnapshotInTransaction updates the policy
// only while a worker owns the pending task row and has not transitioned it to
// running. The caller must keep the queue's task-then-project lock order. This
// makes a newly saved advanced setting effective for work that has not started,
// without changing the snapshot of an already running handler.
func RefreshPendingTaskGenerationSettingsSnapshotInTransaction(
	ctx context.Context,
	tx *database.Tx,
	task models.TaskQueueItem,
) (json.RawMessage, bool, error) {
	if task.ProjectID == nil || strings.TrimSpace(*task.ProjectID) == "" ||
		!isProjectGenerationSettingsTask(task.TaskType) {
		return task.Payload, false, nil
	}
	if tx == nil {
		return nil, false, errors.New("transaction is required to refresh pending task generation settings")
	}
	current, err := loadProjectGenerationSettingsForTaskResume(ctx, tx, *task.ProjectID)
	if err != nil {
		return nil, false, err
	}
	return refreshPausedTaskGenerationSettingsSnapshot(task, current)
}

func loadProjectGenerationSettingsForTaskResume(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
) (models.ProjectGenerationSettings, error) {
	settings, _, err := loadProjectGenerationSettingsForTaskResumeWithLifecycle(ctx, tx, projectID)
	return settings, err
}

// loadProjectGenerationSettingsForTaskResumeWithLifecycle keeps the generation
// policy and project lifecycle fence in the same row lock. Project-level resume
// code calls it after locking its bounded task batch, preserving the queue's
// task-then-project lock order.
func loadProjectGenerationSettingsForTaskResumeWithLifecycle(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
) (models.ProjectGenerationSettings, int64, error) {
	var raw string
	var revision int64
	var lifecycleRevision int64
	if err := tx.QueryRow(ctx,
		`SELECT COALESCE(CAST(generation_settings AS TEXT),'{}'),
		        COALESCE(generation_settings_revision,0),
		        COALESCE(lifecycle_revision,0)
		 FROM projects WHERE id=$1 FOR UPDATE`, projectID,
	).Scan(&raw, &revision, &lifecycleRevision); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return models.ProjectGenerationSettings{}, 0, ErrProjectNotFound
		}
		return models.ProjectGenerationSettings{}, 0, fmt.Errorf("load project generation settings for paused task: %w", err)
	}
	settings, err := decodeStoredProjectGenerationSettings(raw, revision)
	if err != nil {
		return models.ProjectGenerationSettings{}, 0, err
	}
	return settings, lifecycleRevision, nil
}

func refreshPausedTaskGenerationSettingsSnapshot(
	task models.TaskQueueItem,
	current models.ProjectGenerationSettings,
) (json.RawMessage, bool, error) {
	if err := validateTaskPayloadForPersistence(task.Payload); err != nil {
		return nil, false, err
	}
	if task.ProjectID == nil || strings.TrimSpace(*task.ProjectID) == "" ||
		!isProjectGenerationSettingsTask(task.TaskType) {
		return task.Payload, false, nil
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(task.Payload, &object); err != nil || object == nil {
		if err == nil {
			err = fmt.Errorf("payload must be a JSON object")
		}
		return nil, false, fmt.Errorf("refresh paused task generation settings: %w", err)
	}

	if existing, ok := object["generation_settings"]; ok &&
		len(bytes.TrimSpace(existing)) > 0 && !bytes.Equal(bytes.TrimSpace(existing), []byte("null")) {
		var snapshot models.ProjectGenerationSettings
		if err := json.Unmarshal(existing, &snapshot); err != nil {
			return nil, false, fmt.Errorf("decode paused task generation settings snapshot: %w", err)
		}
		if _, err := NormalizeProjectGenerationSettings(snapshot); err != nil {
			return nil, false, fmt.Errorf("validate paused task generation settings snapshot: %w", err)
		}
		if snapshot.Revision == current.Revision {
			return task.Payload, false, nil
		}
	}

	encoded, err := json.Marshal(current)
	if err != nil {
		return nil, false, fmt.Errorf("encode refreshed task generation settings snapshot: %w", err)
	}
	object["generation_settings"] = encoded
	refreshed, err := json.Marshal(object)
	if err != nil {
		return nil, false, fmt.Errorf("encode refreshed paused task payload: %w", err)
	}
	if len(refreshed) > maxTaskPayloadBytes {
		return nil, false, fmt.Errorf("task payload exceeds 1 MiB after generation settings refresh")
	}
	return refreshed, true, nil
}
