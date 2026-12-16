package services

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
)

// validateClaimedTaskProject serializes a project-scoped claim after the
// candidate task row has been locked. The task -> project order is shared by
// queue workers, single-task controls, and worker-owned persistence. Rechecking
// under the project lock closes the window where two workers selected different
// pending rows before either one committed its running state.
func (s *TaskQueueService) validateClaimedTaskProject(
	ctx context.Context,
	tx *database.Tx,
	task models.TaskQueueItem,
) (bool, error) {
	if task.ProjectID == nil || strings.TrimSpace(*task.ProjectID) == "" {
		return true, nil
	}
	projectID := strings.TrimSpace(*task.ProjectID)

	var projectStatus string
	if err := tx.QueryRow(ctx,
		`SELECT COALESCE(status,'draft') FROM projects WHERE id=$1 FOR UPDATE`, projectID,
	).Scan(&projectStatus); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			// A project cleanup task may outlive the project row. Its payload is
			// already fenced and it must remain executable so external resources
			// are not stranded. Other task types are invalid once their owner is
			// gone.
			return isProjectMaintenanceCleanupTask(task.TaskType), nil
		}
		return false, fmt.Errorf("lock task project %q: %w", projectID, err)
	}

	if !isProjectMaintenanceCleanupTask(task.TaskType) {
		switch projectStatus {
		case "paused", "cancelled", "terminated", "archived", "deleting":
			return false, nil
		}
	}

	var active bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(
			SELECT 1 FROM task_queue
			 WHERE project_id=$1
			   AND id<>$2
			   AND (
				 status='running'
				 OR (started_at IS NOT NULL AND status IN ('paused','cancelled'))
			   )
		)`, projectID, task.ID,
	).Scan(&active); err != nil {
		return false, fmt.Errorf("recheck active project task %q: %w", projectID, err)
	}
	if active {
		return false, nil
	}

	if isChapterGenerationQueueTask(task.TaskType) {
		if projectStatus != "active" {
			return false, nil
		}
		var activeAgent bool
		if err := tx.QueryRow(ctx,
			`SELECT EXISTS(
				SELECT 1 FROM agent_sessions
				 WHERE project_id=$1
				   AND task_type IN ('generate_chapter','batch_generate_chapter')
				   AND status IN ('starting','queued','running','syncing')
			)`, projectID,
		).Scan(&activeAgent); err != nil {
			return false, fmt.Errorf("recheck active project writer %q: %w", projectID, err)
		}
		if activeAgent {
			return false, nil
		}
	}
	return true, nil
}

func isChapterGenerationQueueTask(taskType string) bool {
	switch taskType {
	case "chapter_generate", "chapter_regenerate", "generate_next_chapter", "chapter_batch_generate":
		return true
	default:
		return false
	}
}

// Maintenance cleanups remove data that was already fenced from ordinary
// readers. They must complete even while a project is paused, cancelled, or
// being recovered after a process restart; otherwise their durable leases can
// indefinitely block the next generation request.
func isProjectMaintenanceCleanupTask(taskType string) bool {
	switch taskType {
	case externalDataCleanupTaskType, ReferenceContentMutationCleanupTaskType:
		return true
	default:
		return false
	}
}
