package services

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
)

// taskRequestProjectIDs produces a stable, unique project list for a bounded
// enqueue transaction. The filter is optional and is evaluated per task type.
func taskRequestProjectIDs(
	reqs []models.CreateTaskRequest,
	include func(string) bool,
) []string {
	seen := make(map[string]struct{})
	projectIDs := make([]string, 0, len(reqs))
	for _, req := range reqs {
		projectID := strings.TrimSpace(req.ProjectID)
		if projectID == "" || (include != nil && !include(req.TaskType)) {
			continue
		}
		if _, exists := seen[projectID]; exists {
			continue
		}
		seen[projectID] = struct{}{}
		projectIDs = append(projectIDs, projectID)
	}
	sort.Strings(projectIDs)
	return projectIDs
}

// lockProjectsForTaskEnqueue takes all project locks in one ordered query.
// Callers must keep the task count bounded; this avoids both lock-order races
// and one query per project when an administrative batch spans many stories.
func lockProjectsForTaskEnqueue(
	ctx context.Context,
	tx *database.Tx,
	projectIDs []string,
) error {
	if len(projectIDs) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx,
		`SELECT CAST(id AS TEXT),COALESCE(status,'draft')
		 FROM projects WHERE id=ANY($1::uuid[]) ORDER BY id FOR UPDATE`, projectIDs,
	)
	if err != nil {
		return fmt.Errorf("lock task projects: %w", err)
	}
	defer rows.Close()
	statuses := make(map[string]string, len(projectIDs))
	for rows.Next() {
		var projectID, status string
		if err := rows.Scan(&projectID, &status); err != nil {
			return fmt.Errorf("scan locked task project: %w", err)
		}
		statuses[projectID] = status
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate locked task projects: %w", err)
	}
	for _, projectID := range projectIDs {
		status, exists := statuses[projectID]
		if !exists {
			return fmt.Errorf("lock task project: %w", database.ErrNoRows)
		}
		switch status {
		case "terminated", "archived", "deleting", "cancelled":
			return fmt.Errorf("%w: project is %s", ErrProjectTaskUnavailable, status)
		}
	}
	return nil
}
