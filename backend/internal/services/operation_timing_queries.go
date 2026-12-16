package services

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/novelbuilder/backend/internal/database"
)

func (s *OperationTimingService) loadOperationTimingSamples(
	ctx context.Context,
	projectID string,
	now time.Time,
	query *OperationTimingQuery,
	activeCohorts bool,
) ([]operationTimingSample, error) {
	if query != nil && query.Source == "estimated" {
		return []operationTimingSample{}, nil
	}
	statement := `SELECT timing.id, COALESCE(timing.task_id::text,''),
		        timing.operation_type, timing.status, timing.source, timing.attempt,
		        timing.chapter_start, timing.chapter_end, timing.chapter_num,
		        COALESCE(timing.volume_id::text,''), COALESCE(volume.volume_num,0),
		        COALESCE(volume.title,''), timing.duration_ms, timing.word_count,
		        timing.started_at, timing.completed_at
		 FROM operation_timings timing
		 LEFT JOIN volumes volume ON volume.id=timing.volume_id AND volume.project_id=timing.project_id
		 WHERE timing.project_id=$1`
	args := []interface{}{projectID}
	add := func(clause string, value interface{}) {
		args = append(args, value)
		statement += fmt.Sprintf(clause, len(args))
	}
	if activeCohorts {
		statement += ` AND (
		 timing.status='running'
		 OR (timing.task_id IS NOT NULL AND timing.task_id IN (
		   SELECT active.task_id FROM operation_timings active
		   WHERE active.project_id=timing.project_id AND active.status='running' AND active.task_id IS NOT NULL
		 )))`
	} else if query != nil {
		if query.Operation != "all" {
			add(" AND timing.operation_type=$%d", query.Operation)
		}
		switch query.Status {
		case "all":
		case "unsuccessful":
			statement += " AND timing.status NOT IN ('completed','running')"
		default:
			add(" AND timing.status=$%d", query.Status)
		}
		if query.Source == "exact" {
			add(" AND timing.source=$%d", query.Source)
		}
		if query.FromChapter > 0 {
			add(" AND COALESCE(NULLIF(timing.chapter_end,0),timing.chapter_num)>=$%d", query.FromChapter)
		}
		if query.ToChapter > 0 {
			add(" AND COALESCE(NULLIF(timing.chapter_start,0),timing.chapter_num)<=$%d", query.ToChapter)
		}
	}
	statement += " ORDER BY timing.started_at, timing.id"
	rows, err := s.db.Query(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("load operation timings: %w", err)
	}
	defer rows.Close()
	samples := make([]operationTimingSample, 0)
	for rows.Next() {
		var sample operationTimingSample
		var chapterNum int
		var durationMS int64
		if err := rows.Scan(
			&sample.ID, &sample.TaskID, &sample.Operation, &sample.Status, &sample.Source, &sample.Attempt,
			&sample.ChapterStart, &sample.ChapterEnd, &chapterNum,
			&sample.VolumeID, &sample.VolumeNum, &sample.VolumeTitle,
			&durationMS, &sample.WordCount, &sample.StartedAt, &sample.CompletedAt,
		); err != nil {
			return nil, fmt.Errorf("scan operation timing: %w", err)
		}
		if sample.ChapterStart <= 0 {
			sample.ChapterStart = chapterNum
		}
		if sample.ChapterEnd <= 0 {
			sample.ChapterEnd = chapterNum
		}
		if sample.Status == "running" {
			sample.Duration = max(0, now.Sub(sample.StartedAt).Seconds())
		} else {
			sample.Duration = max(0, float64(durationMS)/1000)
			if sample.Duration == 0 && sample.CompletedAt != nil {
				sample.Duration = max(0, sample.CompletedAt.Sub(sample.StartedAt).Seconds())
			}
		}
		samples = append(samples, sample)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate operation timings: %w", err)
	}
	return samples, nil
}

func (s *OperationTimingService) estimateOperationQueueDelay(
	ctx context.Context,
	projectID string,
	now time.Time,
	meanOperationSeconds float64,
) (float64, error) {
	var pending int
	if err := s.db.QueryRow(ctx,
		`SELECT COUNT(*) FROM task_queue
		 WHERE project_id=$1 AND status='pending' AND scheduled_at <= $2`,
		projectID, now,
	).Scan(&pending); err != nil {
		return 0, fmt.Errorf("load pending operation queue: %w", err)
	}
	if pending == 0 {
		return 0, nil
	}
	var oldest time.Time
	if err := s.db.QueryRow(ctx,
		`SELECT scheduled_at FROM task_queue
		 WHERE project_id=$1 AND status='pending' AND scheduled_at <= $2
		 ORDER BY scheduled_at ASC LIMIT 1`, projectID, now,
	).Scan(&oldest); err != nil {
		return 0, fmt.Errorf("load oldest pending operation: %w", err)
	}
	averageWait, sampleCount, err := s.averageOperationQueueWait(ctx, projectID)
	if err != nil {
		return 0, err
	}
	if sampleCount == 0 {
		averageWait, sampleCount, err = s.averageOperationQueueWait(ctx, "")
		if err != nil {
			return 0, err
		}
	}
	historicalRemaining := 0.0
	if sampleCount > 0 {
		historicalRemaining = max(0, averageWait-now.Sub(oldest).Seconds())
	}
	var otherRunning int
	if err := s.db.QueryRow(ctx,
		`SELECT COUNT(*) FROM task_queue
		 WHERE status='running' AND (project_id IS NULL OR project_id<>$1)`, projectID,
	).Scan(&otherRunning); err != nil {
		return 0, fmt.Errorf("load active queue occupancy: %w", err)
	}
	workers := operationTimingWorkerCount()
	busyDelay := 0.0
	if otherRunning >= workers {
		waves := math.Ceil(float64(otherRunning-workers+1) / float64(workers))
		busyDelay = waves * max(60, meanOperationSeconds)
	}
	serializedAhead := float64(max(0, pending-1)) * max(60, meanOperationSeconds)
	return max(historicalRemaining, busyDelay) + serializedAhead, nil
}

// estimateProjectSerialDelay accounts for the queue invariant that permits at
// most one running task per project. A running chapter pipeline is already
// represented by buildOperationTimingETAs' residual estimate, so its task is
// explicitly excluded to avoid charging the same work twice.
func (s *OperationTimingService) estimateProjectSerialDelay(
	ctx context.Context,
	projectID string,
	now time.Time,
	fallbackSeconds float64,
	excludedTaskID string,
	activeSamples []operationTimingSample,
) (float64, error) {
	var taskID string
	var startedAt time.Time
	err := s.db.QueryRow(ctx,
		`SELECT id, started_at FROM task_queue
		 WHERE project_id=$1 AND status='running'
		 ORDER BY started_at DESC LIMIT 1`, projectID,
	).Scan(&taskID, &startedAt)
	if errors.Is(err, database.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("load active project queue task: %w", err)
	}
	if taskID == "" || (excludedTaskID != "" && taskID == excludedTaskID) {
		return 0, nil
	}

	expectedSeconds := fallbackSeconds
	if operation := latestRunningOperationForTask(activeSamples, taskID); operation != "" {
		average, count, err := s.averageOperationTimingDuration(ctx, projectID, operation)
		if err != nil {
			return 0, err
		}
		if count > 0 {
			expectedSeconds = average
		}
	}
	remaining := expectedSeconds - max(0, now.Sub(startedAt).Seconds())
	return max(60, remaining), nil
}

func latestRunningOperationForTask(samples []operationTimingSample, taskID string) string {
	operation := ""
	var latest time.Time
	for _, sample := range samples {
		if sample.TaskID != taskID || sample.Status != "running" || sample.Operation == "" {
			continue
		}
		if operation == "" || sample.StartedAt.After(latest) {
			operation = sample.Operation
			latest = sample.StartedAt
		}
	}
	return operation
}

// averageOperationTimingDuration intentionally samples a bounded recent window
// instead of scanning the project's full history on every analytics refresh.
// It is used only for a currently running non-pipeline task; the chapter model
// remains the source of all chapter throughput predictions.
func (s *OperationTimingService) averageOperationTimingDuration(
	ctx context.Context,
	projectID, operation string,
) (float64, int, error) {
	if strings.TrimSpace(operation) == "" {
		return 0, 0, nil
	}
	rows, err := s.db.Query(ctx,
		`SELECT duration_ms FROM operation_timings
		 WHERE project_id=$1 AND operation_type=$2 AND status='completed'
		   AND source='exact' AND duration_ms>0
		 ORDER BY started_at DESC LIMIT 20`, projectID, operation)
	if err != nil {
		return 0, 0, fmt.Errorf("load operation duration history: %w", err)
	}
	defer rows.Close()
	total := 0.0
	count := 0
	for rows.Next() {
		var durationMS int64
		if err := rows.Scan(&durationMS); err != nil {
			return 0, 0, fmt.Errorf("scan operation duration history: %w", err)
		}
		if durationMS <= 0 {
			continue
		}
		total += float64(durationMS) / 1000
		count++
	}
	if err := rows.Err(); err != nil {
		return 0, 0, fmt.Errorf("iterate operation duration history: %w", err)
	}
	if count == 0 {
		return 0, 0, nil
	}
	return total / float64(count), count, nil
}

func (s *OperationTimingService) averageOperationQueueWait(
	ctx context.Context,
	projectID string,
) (float64, int, error) {
	statement := `SELECT scheduled_at, started_at FROM task_queue
		 WHERE scheduled_at IS NOT NULL AND started_at IS NOT NULL`
	args := []interface{}{}
	if projectID != "" {
		statement += " AND project_id=$1"
		args = append(args, projectID)
	}
	statement += " ORDER BY started_at DESC LIMIT 100"
	rows, err := s.db.Query(ctx, statement, args...)
	if err != nil {
		return 0, 0, fmt.Errorf("load queue wait history: %w", err)
	}
	defer rows.Close()
	totalWait := 0.0
	sampleCount := 0
	for rows.Next() {
		var scheduledAt, startedAt time.Time
		if err := rows.Scan(&scheduledAt, &startedAt); err != nil {
			return 0, 0, fmt.Errorf("scan queue wait history: %w", err)
		}
		if wait := startedAt.Sub(scheduledAt).Seconds(); wait >= 0 {
			totalWait += wait
			sampleCount++
		}
	}
	if err := rows.Err(); err != nil {
		return 0, 0, fmt.Errorf("iterate queue wait history: %w", err)
	}
	if sampleCount == 0 {
		return 0, 0, nil
	}
	return totalWait / float64(sampleCount), sampleCount, nil
}

func operationTimingWorkerCount() int {
	if strings.EqualFold(strings.TrimSpace(os.Getenv("APP_PROFILE")), "minimal") {
		return 1
	}
	workers := 4
	if raw := strings.TrimSpace(os.Getenv("TASK_WORKERS")); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil {
			workers = parsed
		}
	}
	return max(1, workers)
}
