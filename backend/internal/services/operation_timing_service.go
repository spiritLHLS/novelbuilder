package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
	"go.uber.org/zap"
)

const (
	OperationChapterPipeline = "chapter_pipeline"
	OperationShortReview     = "short_review"
	OperationLongReview      = "long_review"
	OperationVolumeCleanup   = "volume_cleanup"
)

type operationTaskContext struct {
	ID             string
	ProjectID      string
	Type           string
	ExecutionToken string
	Attempt        int
}

type operationTaskContextKey struct{}

func withOperationTaskContext(ctx context.Context, task models.TaskQueueItem) context.Context {
	executionToken := ""
	if task.ExecutionToken != nil {
		executionToken = *task.ExecutionToken
	}
	projectID := ""
	if task.ProjectID != nil {
		projectID = *task.ProjectID
	}
	return context.WithValue(ctx, operationTaskContextKey{}, operationTaskContext{
		ID: task.ID, ProjectID: projectID, Type: task.TaskType, ExecutionToken: executionToken,
		Attempt: max(1, task.Attempts+1),
	})
}

func operationTaskFromContext(ctx context.Context) operationTaskContext {
	if ctx == nil {
		return operationTaskContext{}
	}
	value, _ := ctx.Value(operationTaskContextKey{}).(operationTaskContext)
	return value
}

type OperationTimingStart struct {
	ProjectID    string
	ChapterID    string
	VolumeID     string
	ChapterNum   int
	ChapterStart int
	ChapterEnd   int
	Operation    string
	Metadata     map[string]interface{}
}

type OperationTimingFinish struct {
	Status       string
	ChapterID    string
	VolumeID     string
	WordCount    int
	ErrorMessage string
}

func TrackChapterPipeline(
	ctx context.Context,
	timings *OperationTimingService,
	projectID string,
	chapterNum int,
	entrypoint string,
	run func() (*models.Chapter, *models.QualityReport, error),
) (chapter *models.Chapter, report *models.QualityReport, err error) {
	timer := timings.Start(ctx, OperationTimingStart{
		ProjectID: projectID, ChapterNum: chapterNum,
		ChapterStart: chapterNum, ChapterEnd: chapterNum,
		Operation: OperationChapterPipeline,
		Metadata:  map[string]interface{}{"entrypoint": entrypoint},
	})
	defer func() {
		finish := OperationTimingFinish{Status: OperationTimingStatus(err)}
		if chapter != nil {
			finish.ChapterID = chapter.ID
			finish.WordCount = chapter.WordCount
			if chapter.VolumeID != nil {
				finish.VolumeID = *chapter.VolumeID
			}
		}
		if err != nil {
			finish.ErrorMessage = err.Error()
		}
		timer.Finish(ctx, finish)
	}()
	return run()
}

func TrackVolumeCleanup(
	ctx context.Context,
	timings *OperationTimingService,
	projectID string,
	payload models.VolumeAICleanupTaskPayload,
	run func() (models.VolumeAICleanupTaskPayload, error),
) (updated models.VolumeAICleanupTaskPayload, err error) {
	timer := timings.Start(ctx, OperationTimingStart{
		ProjectID: projectID, VolumeID: payload.VolumeID, ChapterNum: payload.ChapterEnd,
		ChapterStart: payload.ChapterStart, ChapterEnd: payload.ChapterEnd,
		Operation: OperationVolumeCleanup,
		Metadata:  map[string]interface{}{"phase": payload.Phase},
	})
	defer func() {
		status := OperationTimingStatus(err)
		if errors.Is(err, ErrVolumeAICleanupPaused) {
			status = "paused"
		}
		finish := OperationTimingFinish{
			Status: status, VolumeID: payload.VolumeID,
		}
		if updated.VolumeID != "" {
			finish.VolumeID = updated.VolumeID
		}
		if err != nil {
			finish.ErrorMessage = err.Error()
		}
		timer.Finish(ctx, finish)
	}()
	return run()
}

func OperationTimingStatus(err error) string {
	if err == nil {
		return "completed"
	}
	if errors.Is(err, context.Canceled) {
		return "interrupted"
	}
	if taskErrorPreservesAttempt(err) {
		return "deferred"
	}
	return "failed"
}

type OperationTimer struct {
	service *OperationTimingService
	id      string
	started time.Time
	taskID  string
	token   string
}

type OperationTimingService struct {
	db     *database.DB
	logger *zap.Logger
}

type interruptedTimingRow struct {
	id      string
	started time.Time
}

func NewOperationTimingService(db *database.DB, logger *zap.Logger) *OperationTimingService {
	return &OperationTimingService{db: db, logger: logger}
}

func (s *OperationTimingService) Start(ctx context.Context, input OperationTimingStart) *OperationTimer {
	if s == nil || s.db == nil || strings.TrimSpace(input.ProjectID) == "" ||
		strings.TrimSpace(input.Operation) == "" {
		return nil
	}
	now := time.Now().UTC()
	task := operationTaskFromContext(ctx)
	metadata := make(map[string]interface{}, len(input.Metadata)+1)
	for key, value := range input.Metadata {
		metadata[key] = value
	}
	if task.Type != "" {
		metadata["task_type"] = task.Type
	}
	metadataRaw, err := json.Marshal(metadata)
	if err != nil {
		s.warn("encode operation timing metadata", err)
		metadataRaw = []byte(`{}`)
	}

	// A process can stop between starting and finishing a span. The next attempt
	// closes only the matching task/chapter/operation rows before inserting its
	// own span, keeping retries visible without leaving permanent running points.
	if task.ID != "" {
		if err := s.closeInterruptedTimings(
			ctx, now, input.ProjectID, task.ID, input.Operation, input.ChapterNum,
		); err != nil {
			s.warn("close stale operation timing", err)
		}
	}
	id := uuid.NewString()
	var taskID interface{}
	if task.ID != "" {
		taskID = task.ID
	}
	var chapterID interface{}
	if input.ChapterID != "" {
		chapterID = input.ChapterID
	}
	var volumeID interface{}
	if input.VolumeID != "" {
		volumeID = input.VolumeID
	}
	_, err = s.db.Exec(ctx,
		`INSERT INTO operation_timings
		 (id,project_id,task_id,chapter_id,volume_id,chapter_num,chapter_start,chapter_end,
		  operation_type,attempt,status,source,started_at,metadata,created_at,updated_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,'running','exact',$11,$12,$11,$11)`,
		id, input.ProjectID, taskID, chapterID, volumeID, input.ChapterNum,
		input.ChapterStart, input.ChapterEnd, input.Operation, max(1, task.Attempt), now, metadataRaw,
	)
	if err != nil {
		s.warn("start operation timing", err)
		return nil
	}
	return &OperationTimer{
		service: s, id: id, started: now, taskID: task.ID, token: task.ExecutionToken,
	}
}

func (s *OperationTimingService) closeInterruptedTimings(
	ctx context.Context,
	now time.Time,
	projectID, taskID, operation string,
	chapterNum int,
) error {
	matchingOperation := operation
	if operation == OperationChapterPipeline {
		matchingOperation = ""
	}
	rows, err := s.db.Query(ctx,
		`SELECT id, started_at FROM operation_timings
		 WHERE project_id=$1 AND task_id=$2 AND chapter_num=$3
		   AND ($4='' OR operation_type=$4)
		   AND status='running'`,
		projectID, taskID, chapterNum, matchingOperation)
	if err != nil {
		return err
	}
	var timings []interruptedTimingRow
	for rows.Next() {
		var timing interruptedTimingRow
		if err := rows.Scan(&timing.id, &timing.started); err != nil {
			rows.Close()
			return err
		}
		timings = append(timings, timing)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if len(timings) == 0 {
		return nil
	}
	return s.updateInterruptedTimingRows(ctx, now, timings)
}

// SQLite expands every repeated PostgreSQL placeholder into a separate bind.
// Each row below uses its id in CASE and IN, plus one duration value; the two
// timestamp references account for the remaining two binds. Keep every SQL
// statement below the shared cross-dialect limit while retaining one update per
// bounded batch instead of one update per stale timing row.
const interruptedTimingUpdateBatchSize = (bulkWriteParameterLimit - 2) / 3

func (s *OperationTimingService) updateInterruptedTimingRows(
	ctx context.Context,
	now time.Time,
	timings []interruptedTimingRow,
) error {
	for start := 0; start < len(timings); start += interruptedTimingUpdateBatchSize {
		end := min(len(timings), start+interruptedTimingUpdateBatchSize)
		batch := timings[start:end]
		args := make([]interface{}, 1, 1+len(batch)*2)
		args[0] = now
		ids := make([]string, 0, len(batch))
		var query strings.Builder
		query.WriteString("UPDATE operation_timings SET status='interrupted', completed_at=$1, duration_ms=CASE id")
		for _, timing := range batch {
			idArg := len(args) + 1
			durationArg := idArg + 1
			fmt.Fprintf(&query, " WHEN $%d THEN $%d", idArg, durationArg)
			args = append(args, timing.id, max(int64(0), now.Sub(timing.started).Milliseconds()))
			ids = append(ids, fmt.Sprintf("$%d", idArg))
		}
		query.WriteString(" ELSE duration_ms END, updated_at=$1 WHERE status='running' AND id IN (")
		query.WriteString(strings.Join(ids, ","))
		query.WriteString(")")
		if _, err := s.db.Exec(ctx, query.String(), args...); err != nil {
			return err
		}
	}
	return nil
}

func (t *OperationTimer) Finish(ctx context.Context, result OperationTimingFinish) {
	if t == nil || t.service == nil || t.id == "" {
		return
	}
	status := strings.ToLower(strings.TrimSpace(result.Status))
	switch status {
	case "completed", "failed", "interrupted", "cancelled", "paused", "deferred":
	default:
		status = "failed"
	}
	finishCtx, cancel := operationTimingWriteContext(ctx)
	defer cancel()
	if t.taskID != "" && t.token != "" {
		var taskStatus string
		var executionToken *string
		err := t.service.db.QueryRow(finishCtx,
			`SELECT status,execution_token FROM task_queue WHERE id=$1`, t.taskID,
		).Scan(&taskStatus, &executionToken)
		switch {
		case err != nil || executionToken == nil || *executionToken != t.token:
			status = "interrupted"
		case taskStatus == "paused" || taskStatus == "cancelled":
			status = taskStatus
		case taskStatus != "running":
			status = "interrupted"
		}
	}
	now := time.Now().UTC()
	duration := now.Sub(t.started).Milliseconds()
	if duration < 0 {
		duration = 0
	}
	message := truncateOperationTimingError(result.ErrorMessage)
	var chapterID interface{}
	if result.ChapterID != "" {
		chapterID = result.ChapterID
	}
	var volumeID interface{}
	if result.VolumeID != "" {
		volumeID = result.VolumeID
	}
	if _, err := t.service.db.Exec(finishCtx,
		`UPDATE operation_timings
		 SET status=$1, completed_at=$2, duration_ms=$3, word_count=$4,
		     error_message=$5, chapter_id=COALESCE($6,chapter_id),
		     volume_id=COALESCE($7,volume_id), updated_at=$2
		 WHERE id=$8 AND status='running'`,
		status, now, duration, max(0, result.WordCount), message,
		chapterID, volumeID, t.id,
	); err != nil {
		t.service.warn("finish operation timing", err)
	}
}

func operationTimingWriteContext(parent context.Context) (context.Context, context.CancelFunc) {
	if parent != nil && parent.Err() == nil {
		return context.WithTimeout(parent, 5*time.Second)
	}
	return context.WithTimeout(context.Background(), 5*time.Second)
}

func truncateOperationTimingError(message string) string {
	message = truncateTaskError(message)
	const maxRunes = 2_000
	runes := []rune(message)
	if len(runes) <= maxRunes {
		return string(runes)
	}
	return string(runes[:maxRunes])
}

func (s *OperationTimingService) warn(message string, err error) {
	if s != nil && s.logger != nil {
		s.logger.Warn(message, zap.Error(err))
	}
}
