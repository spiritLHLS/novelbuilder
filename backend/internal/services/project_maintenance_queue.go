package services

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
)

// queueProjectGraphSyncLocked durably attaches graph maintenance to the same
// transaction that publishes canonical data. A running sync is never reused:
// it may already have taken its snapshot, so a new pending pass is required.
func queueProjectGraphSyncLocked(ctx context.Context, tx *database.Tx, projectID string) (string, error) {
	var taskID, status string
	err := tx.QueryRow(ctx,
		`SELECT id,status FROM task_queue
		 WHERE project_id=$1 AND task_type='graph_sync' AND status IN ('pending','paused')
		 ORDER BY CASE status WHEN 'pending' THEN 0 ELSE 1 END, created_at
		 LIMIT 1 FOR UPDATE`, projectID,
	).Scan(&taskID, &status)
	if err == nil {
		if status == "pending" {
			if _, err := tx.Exec(ctx,
				`UPDATE task_queue SET scheduled_at=NOW(),updated_at=NOW()
				 WHERE id=$1 AND status='pending'`, taskID); err != nil {
				return "", fmt.Errorf("refresh pending graph sync: %w", err)
			}
		}
		return taskID, nil
	}
	if !errors.Is(err, database.ErrNoRows) {
		return "", fmt.Errorf("inspect pending graph sync: %w", err)
	}

	taskID = uuid.NewString()
	now := time.Now().UTC()
	if _, err := tx.Exec(ctx,
		`INSERT INTO task_queue
		    (id,project_id,task_type,payload,status,priority,attempts,max_attempts,
		     scheduled_at,created_at,updated_at)
		 VALUES ($1,$2,'graph_sync','{}','pending',3,0,3,$3,$3,$3)`,
		taskID, projectID, now,
	); err != nil {
		return "", fmt.Errorf("queue graph sync: %w", err)
	}
	return taskID, nil
}
