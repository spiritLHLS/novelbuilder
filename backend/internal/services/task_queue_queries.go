package services

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
)

func (s *TaskQueueService) Get(ctx context.Context, id string) (*models.TaskQueueItem, error) {
	var task models.TaskQueueItem
	err := s.db.QueryRow(ctx,
		`SELECT id, project_id, task_type, payload, status, priority, attempts, max_attempts,
		        error_message, scheduled_at, started_at, completed_at, created_at, updated_at
		 FROM task_queue WHERE id = $1`, id).Scan(
		&task.ID, &task.ProjectID, &task.TaskType, &task.Payload, &task.Status, &task.Priority,
		&task.Attempts, &task.MaxAttempts, &task.ErrorMessage, &task.ScheduledAt,
		&task.StartedAt, &task.CompletedAt, &task.CreatedAt, &task.UpdatedAt)
	if errors.Is(err, database.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get task: %w", err)
	}
	populateTaskMetrics(&task, time.Now())
	task.PayloadRevision = taskPayloadRevision(task.Payload)
	return &task, nil
}

// TaskListParams contains pagination and optional list filters.
type TaskListParams struct {
	ProjectID string
	Status    string
	TaskType  string
	Page      int
	PageSize  int
}

func (s *TaskQueueService) List(ctx context.Context, params TaskListParams) ([]models.TaskQueueItem, int, error) {
	if params.Page < 1 {
		params.Page = 1
	}
	if params.PageSize < 1 || params.PageSize > 100 {
		params.PageSize = 10
	}

	whereClauses := []string{"1 = 1"}
	args := []interface{}{}
	argIdx := 1
	if params.ProjectID != "" {
		whereClauses = append(whereClauses, fmt.Sprintf("project_id = $%d", argIdx))
		args = append(args, params.ProjectID)
		argIdx++
	}
	if params.Status != "" {
		whereClauses = append(whereClauses, fmt.Sprintf("status = $%d", argIdx))
		args = append(args, params.Status)
		argIdx++
	}
	if params.TaskType != "" {
		whereClauses = append(whereClauses, fmt.Sprintf("task_type = $%d", argIdx))
		args = append(args, params.TaskType)
		argIdx++
	}
	whereClause := strings.Join(whereClauses, " AND ")

	var total int
	if err := s.db.QueryRow(ctx,
		fmt.Sprintf("SELECT COUNT(*) FROM task_queue WHERE %s", whereClause), args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count tasks: %w", err)
	}

	// Avoid integer overflow and pointless deep OFFSET scans on empty pages.
	if total == 0 || params.Page-1 > (total-1)/params.PageSize {
		return []models.TaskQueueItem{}, total, nil
	}
	offset := (params.Page - 1) * params.PageSize
	args = append(args, params.PageSize, offset)
	query := fmt.Sprintf(
		`SELECT id, project_id, task_type, payload, status, priority, attempts, max_attempts,
		        error_message, scheduled_at, started_at, completed_at, created_at, updated_at
		 FROM task_queue WHERE %s
		 ORDER BY created_at DESC, id DESC LIMIT $%d OFFSET $%d`,
		whereClause, argIdx, argIdx+1)
	rows, err := s.db.Query(ctx, query, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("list tasks: %w", err)
	}
	defer rows.Close()

	tasks := make([]models.TaskQueueItem, 0)
	for rows.Next() {
		var task models.TaskQueueItem
		if err := rows.Scan(&task.ID, &task.ProjectID, &task.TaskType, &task.Payload, &task.Status, &task.Priority,
			&task.Attempts, &task.MaxAttempts, &task.ErrorMessage, &task.ScheduledAt,
			&task.StartedAt, &task.CompletedAt, &task.CreatedAt, &task.UpdatedAt); err != nil {
			return nil, 0, err
		}
		populateTaskMetrics(&task, time.Now())
		tasks = append(tasks, task)
	}
	return tasks, total, rows.Err()
}

func (s *TaskQueueService) Stats(ctx context.Context, projectID string) (*models.TaskQueueStats, error) {
	whereClause := "1 = 1"
	args := []interface{}{}
	if projectID != "" {
		whereClause = "project_id = $1"
		args = append(args, projectID)
	}
	stats := &models.TaskQueueStats{
		ByStatus: make(map[string]int),
		ByType:   make(map[string]int),
	}

	queueMetric := "EXTRACT(EPOCH FROM (started_at - scheduled_at)) * 1000"
	runtimeMetric := "EXTRACT(EPOCH FROM (COALESCE(completed_at, NOW()) - started_at)) * 1000"
	elapsedMetric := "EXTRACT(EPOCH FROM (completed_at - created_at)) * 1000"
	if s.db.DriverName() == "sqlite" {
		queueMetric = "(julianday(started_at) - julianday(scheduled_at)) * 86400000"
		runtimeMetric = "(julianday(COALESCE(completed_at, CURRENT_TIMESTAMP)) - julianday(started_at)) * 86400000"
		elapsedMetric = "(julianday(completed_at) - julianday(created_at)) * 86400000"
	}
	dayAgo := time.Now().Add(-24 * time.Hour)
	summaryArgs := append(append([]interface{}{}, args...), dayAgo)
	dayArg := len(summaryArgs)
	var avgQueue, avgRuntime, avgElapsed sql.NullFloat64
	summarySQL := fmt.Sprintf(
		`SELECT COUNT(*),
		        COALESCE(SUM(CASE WHEN status='pending' THEN 1 ELSE 0 END),0),
		        COALESCE(SUM(CASE WHEN status='running' THEN 1 ELSE 0 END),0),
		        COALESCE(SUM(CASE WHEN status='paused' THEN 1 ELSE 0 END),0),
		        COALESCE(SUM(CASE WHEN status='done' THEN 1 ELSE 0 END),0),
		        COALESCE(SUM(CASE WHEN status='failed' THEN 1 ELSE 0 END),0),
		        COALESCE(SUM(CASE WHEN status='cancelled' THEN 1 ELSE 0 END),0),
		        COALESCE(SUM(CASE WHEN attempts > 1 THEN 1 ELSE 0 END),0),
		        COALESCE(SUM(CASE WHEN status='done' AND completed_at >= $%d THEN 1 ELSE 0 END),0),
		        AVG(CASE WHEN started_at IS NOT NULL AND started_at >= scheduled_at THEN %s END),
		        AVG(CASE WHEN started_at IS NOT NULL AND COALESCE(completed_at, NOW()) >= started_at THEN %s END),
		        AVG(CASE WHEN status IN ('done','failed','cancelled') AND completed_at IS NOT NULL AND completed_at >= created_at THEN %s END)
		 FROM task_queue WHERE %s`, dayArg, queueMetric, runtimeMetric, elapsedMetric, whereClause)
	if err := s.db.QueryRow(ctx, summarySQL, summaryArgs...).Scan(
		&stats.Total, &stats.Pending, &stats.Running, &stats.Paused, &stats.Done,
		&stats.Failed, &stats.Cancelled, &stats.Retried, &stats.Done24h,
		&avgQueue, &avgRuntime, &avgElapsed,
	); err != nil {
		return nil, fmt.Errorf("query task summary stats: %w", err)
	}
	for status, count := range map[string]int{
		"pending": stats.Pending, "running": stats.Running, "paused": stats.Paused,
		"done": stats.Done, "failed": stats.Failed, "cancelled": stats.Cancelled,
	} {
		if count > 0 {
			stats.ByStatus[status] = count
		}
	}
	if avgQueue.Valid && avgQueue.Float64 > 0 {
		stats.AverageQueueMs = int64(avgQueue.Float64)
	}
	if avgRuntime.Valid && avgRuntime.Float64 > 0 {
		stats.AverageRuntimeMs = int64(avgRuntime.Float64)
	}
	if avgElapsed.Valid && avgElapsed.Float64 > 0 {
		stats.AverageElapsedMs = int64(avgElapsed.Float64)
	}

	typeRows, err := s.db.Query(ctx,
		fmt.Sprintf(`SELECT task_type, COUNT(*) FROM task_queue WHERE %s GROUP BY task_type`, whereClause),
		args...)
	if err != nil {
		return nil, fmt.Errorf("query task type stats: %w", err)
	}
	for typeRows.Next() {
		var taskType string
		var count int
		if err := typeRows.Scan(&taskType, &count); err != nil {
			typeRows.Close()
			return nil, fmt.Errorf("scan task type stats: %w", err)
		}
		stats.ByType[taskType] = count
	}
	if err := typeRows.Err(); err != nil {
		typeRows.Close()
		return nil, fmt.Errorf("iterate task type stats: %w", err)
	}
	typeRows.Close()

	failureRows, err := s.db.Query(ctx, fmt.Sprintf(
		`SELECT error_message, COUNT(*) AS failure_count
		 FROM task_queue WHERE %s AND status='failed'
		 GROUP BY error_message ORDER BY failure_count DESC LIMIT 50`, whereClause), args...)
	if err != nil {
		return nil, fmt.Errorf("query task failure stats: %w", err)
	}
	failures := map[string]int{}
	for failureRows.Next() {
		var message string
		var count int
		if err := failureRows.Scan(&message, &count); err != nil {
			failureRows.Close()
			return nil, fmt.Errorf("scan task failure stats: %w", err)
		}
		failures[normalizeTaskFailureReason(message)] += count
	}
	if err := failureRows.Err(); err != nil {
		failureRows.Close()
		return nil, fmt.Errorf("iterate task failure stats: %w", err)
	}
	failureRows.Close()
	stats.FailureReasons = sortedFailureReasons(failures, 5)

	throughputArgs := append(append([]interface{}{}, args...), dayAgo)
	throughputRows, err := s.db.Query(ctx, fmt.Sprintf(
		`SELECT project_id, COUNT(*) AS done_count
		 FROM task_queue
		 WHERE %s AND status='done' AND completed_at >= $%d AND project_id IS NOT NULL
		 GROUP BY project_id ORDER BY done_count DESC LIMIT 10`, whereClause, len(throughputArgs)), throughputArgs...)
	if err != nil {
		return nil, fmt.Errorf("query task throughput stats: %w", err)
	}
	projectDone := map[string]int{}
	for throughputRows.Next() {
		var rowProjectID string
		var count int
		if err := throughputRows.Scan(&rowProjectID, &count); err != nil {
			throughputRows.Close()
			return nil, fmt.Errorf("scan task throughput stats: %w", err)
		}
		projectDone[rowProjectID] = count
	}
	if err := throughputRows.Err(); err != nil {
		throughputRows.Close()
		return nil, fmt.Errorf("iterate task throughput stats: %w", err)
	}
	throughputRows.Close()
	stats.ProjectThroughput = sortedProjectThroughput(projectDone, 10)
	return stats, nil
}
