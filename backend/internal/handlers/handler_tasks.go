package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
	"github.com/novelbuilder/backend/internal/services"
	"go.uber.org/zap"
)

// ── Task Queue ────────────────────────────────────────────────────────────────

func (h *Handler) ListTasks(c *gin.Context) {
	params := taskListParamsFromRequest(c)

	tasks, total, err := h.taskQueue.List(c.Request.Context(), params)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}

	c.JSON(200, gin.H{
		"data":       tasks,
		"pagination": taskPagination(total, params.PageSize, params.Page),
	})
}

func taskListParamsFromRequest(c *gin.Context) services.TaskListParams {
	page := 1
	if p := c.Query("page"); p != "" {
		if parsed, err := strconv.Atoi(p); err == nil && parsed > 0 {
			page = parsed
		}
	}

	pageSize := 10
	if ps := c.Query("page_size"); ps != "" {
		if parsed, err := strconv.Atoi(ps); err == nil && parsed > 0 && parsed <= 100 {
			pageSize = parsed
		}
	}

	taskType := strings.TrimSpace(c.Query("task_type"))
	// Keep accepting the pre-task_type query name for older clients, while
	// making the persisted/API field name the canonical contract.
	if taskType == "" {
		taskType = strings.TrimSpace(c.Query("type"))
	}

	return services.TaskListParams{
		ProjectID: c.Param("id"),
		Status:    c.Query("status"),
		TaskType:  taskType,
		Page:      page,
		PageSize:  pageSize,
	}
}

func taskPagination(total, pageSize, page int) gin.H {
	totalPages := 0
	if pageSize > 0 {
		totalPages = (total + pageSize - 1) / pageSize
	}
	return gin.H{
		"page":        page,
		"page_size":   pageSize,
		"total":       total,
		"total_pages": totalPages,
	}
}

func taskQueueEnqueueHTTPStatus(err error) int {
	switch {
	case errors.Is(err, services.ErrInvalidTaskRequest):
		return http.StatusBadRequest
	case errors.Is(err, services.ErrProjectTaskUnavailable),
		errors.Is(err, services.ErrTaskAlreadyActive),
		errors.Is(err, services.ErrIdempotencyConflict),
		errors.Is(err, services.ErrIdempotencyInProgress):
		return http.StatusConflict
	default:
		return http.StatusInternalServerError
	}
}

func (h *Handler) writeTaskControlError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, services.ErrInvalidTaskRequest):
		c.JSON(http.StatusBadRequest, gin.H{"code": "INVALID_TASK_REQUEST", "error": err.Error()})
	case errors.Is(err, services.ErrTaskNotFound):
		c.JSON(http.StatusNotFound, gin.H{"code": "TASK_NOT_FOUND", "error": "task not found"})
	case errors.Is(err, services.ErrProjectTaskControlInProgress),
		errors.Is(err, services.ErrTaskAlreadyActive),
		errors.Is(err, services.ErrProjectTaskUnavailable),
		errors.Is(err, services.ErrTaskStateConflict):
		c.JSON(http.StatusConflict, gin.H{"code": "TASK_STATE_CONFLICT", "error": err.Error()})
	default:
		if h.logger != nil {
			h.logger.Error("task control request failed", zap.Error(err))
		}
		c.JSON(http.StatusInternalServerError, gin.H{"code": "INTERNAL_ERROR", "error": "internal server error"})
	}
}

func (h *Handler) taskSnapshot(ctx context.Context, params services.TaskListParams) (gin.H, error) {
	tasks, total, err := h.taskQueue.List(ctx, params)
	if err != nil {
		return nil, err
	}
	stats, err := h.taskQueue.Stats(ctx, params.ProjectID)
	if err != nil {
		return nil, err
	}
	return gin.H{
		"data":       tasks,
		"pagination": taskPagination(total, params.PageSize, params.Page),
		"stats":      stats,
		"sent_at":    time.Now().UTC(),
	}, nil
}

func (h *Handler) StreamTasks(c *gin.Context) {
	flusher, ok := c.Writer.(http.Flusher)
	if !ok {
		c.JSON(500, gin.H{"error": "streaming unsupported"})
		return
	}

	params := taskListParamsFromRequest(c)
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")

	sendSnapshot := func() bool {
		payload, err := h.taskSnapshot(c.Request.Context(), params)
		eventName := "snapshot"
		if err != nil {
			eventName = "task_error"
			payload = gin.H{"error": err.Error(), "sent_at": time.Now().UTC()}
		}
		b, marshalErr := json.Marshal(payload)
		if marshalErr != nil {
			b, marshalErr = json.Marshal(gin.H{"error": marshalErr.Error(), "sent_at": time.Now().UTC()})
			if marshalErr != nil {
				b = []byte(`{"error":"task snapshot encoding failed"}`)
			}
			eventName = "task_error"
		}
		if _, err := fmt.Fprintf(c.Writer, "event: %s\ndata: %s\n\n", eventName, b); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	if !sendSnapshot() {
		return
	}
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-c.Request.Context().Done():
			return
		case <-ticker.C:
			if !sendSnapshot() {
				return
			}
		}
	}
}

func (h *Handler) GetTaskStats(c *gin.Context) {
	stats, err := h.taskQueue.Stats(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"data": stats})
}

func (h *Handler) EnqueueTask(c *gin.Context) {
	var req models.CreateTaskRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	task, err := h.taskQueue.Enqueue(c.Request.Context(), req)
	if err != nil {
		c.JSON(taskQueueEnqueueHTTPStatus(err), gin.H{"error": err.Error()})
		return
	}
	c.JSON(201, gin.H{"data": task})
}

func (h *Handler) GetTask(c *gin.Context) {
	task, err := h.taskQueue.Get(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	if task == nil {
		c.JSON(404, gin.H{"error": "task not found"})
		return
	}
	// Task status is polled by the runtime probe and can also be refreshed by
	// clients outside the queue page. Building a prompt preview performs graph
	// and vector retrieval, so keep the normal detail read side-effect free and
	// only pay that cost when the caller explicitly opens the preview UI.
	if queryBool(c.Query("include_prompt_preview")) {
		previewCtx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
		defer cancel()
		h.attachTaskPromptPreview(previewCtx, task)
	}
	c.JSON(200, gin.H{"data": task})
}

func queryBool(value string) bool {
	parsed, err := strconv.ParseBool(strings.TrimSpace(value))
	return err == nil && parsed
}

func (h *Handler) attachTaskPromptPreview(ctx context.Context, task *models.TaskQueueItem) {
	if task == nil {
		return
	}
	task.PromptPreview = nil
	task.PromptPreviewError = ""
	if err := h.populateTaskPromptPreview(ctx, task); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			task.PromptPreviewError = "prompt preview timed out; task details remain available"
		} else if !errors.Is(err, context.Canceled) {
			task.PromptPreviewError = "prompt preview unavailable: " + err.Error()
		}
	}
}

func (h *Handler) buildTaskChapterPromptPreview(
	ctx context.Context,
	projectID string,
	chapterNum int,
	req models.GenerateChapterRequest,
	snapshot *models.ProjectGenerationSettings,
) (*services.ChapterPromptPreview, error) {
	if h == nil || h.projects == nil || h.chapters == nil {
		return nil, errors.New("task prompt preview services are unavailable")
	}
	previewCtx, _, _, err := services.ResolveProjectGenerationSettingsSnapshot(
		ctx, h.projects.DB(), projectID, snapshot,
	)
	if err != nil {
		return nil, fmt.Errorf("resolve task generation settings snapshot: %w", err)
	}
	return h.chapters.BuildChapterPromptPreview(previewCtx, projectID, chapterNum, req)
}

func (h *Handler) populateTaskPromptPreview(ctx context.Context, task *models.TaskQueueItem) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if task == nil || task.ProjectID == nil || *task.ProjectID == "" {
		return nil
	}
	projectID := *task.ProjectID

	switch task.TaskType {
	case "chapter_generate":
		var payload models.ChapterGenerateTaskPayload
		if err := json.Unmarshal(task.Payload, &payload); err != nil {
			return fmt.Errorf("decode chapter generation payload: %w", err)
		}
		chapterNum := payload.Request.ChapterNum
		if chapterNum <= 0 {
			nextNum, err := h.chapters.NextChapterNum(ctx, projectID)
			if err != nil {
				return err
			}
			chapterNum = nextNum
		}
		preview, err := h.buildTaskChapterPromptPreview(
			ctx, projectID, chapterNum, payload.Request, payload.GenerationSettings,
		)
		if err != nil {
			return err
		}
		task.PromptPreview = preview
	case "chapter_batch_generate":
		var payload models.ChapterBatchGenerateTaskPayload
		if err := json.Unmarshal(task.Payload, &payload); err != nil {
			return fmt.Errorf("decode chapter batch payload: %w", err)
		}
		chapterNum := payload.NextChapter
		if chapterNum <= 0 {
			chapterNum = payload.StartChapter
		}
		if chapterNum <= 0 || chapterNum > payload.EndChapter {
			return nil
		}
		req := models.GenerateChapterRequest{
			ChapterNum:      chapterNum,
			ChapterWordsMin: payload.ChapterWordsMin,
			ChapterWordsMax: payload.ChapterWordsMax,
			ContextHint:     mergeTaskContextHints(payload.OutlineHints[strconv.Itoa(chapterNum)], payload.ContextHint),
		}
		preview, err := h.buildTaskChapterPromptPreview(
			ctx, projectID, chapterNum, req, payload.GenerationSettings,
		)
		if err != nil {
			return err
		}
		task.PromptPreview = preview
	case "generate_next_chapter":
		var payload models.GenerateNextChapterTaskPayload
		if err := json.Unmarshal(task.Payload, &payload); err != nil {
			return fmt.Errorf("decode next chapter payload: %w", err)
		}
		chapterNum := payload.ResolvedChapterNum
		if chapterNum <= 0 {
			var err error
			chapterNum, err = h.chapters.NextChapterNum(ctx, projectID)
			if err != nil {
				return err
			}
		}
		preview, err := h.buildTaskChapterPromptPreview(
			ctx, projectID, chapterNum, payload.Request, payload.GenerationSettings,
		)
		if err != nil {
			return err
		}
		task.PromptPreview = preview
	case "chapter_regenerate":
		var payload models.ChapterRegenerateTaskPayload
		if err := json.Unmarshal(task.Payload, &payload); err != nil {
			return fmt.Errorf("decode chapter regeneration payload: %w", err)
		}
		chapterNum := payload.Request.ChapterNum
		if payload.ChapterID != "" {
			var chapterProjectID string
			var storedChapterNum int
			err := h.projects.DB().QueryRow(ctx,
				`SELECT project_id, chapter_num FROM chapters WHERE id=$1`, payload.ChapterID).
				Scan(&chapterProjectID, &storedChapterNum)
			switch {
			case errors.Is(err, database.ErrNoRows):
				return fmt.Errorf("regeneration chapter %s not found", payload.ChapterID)
			case err != nil:
				return fmt.Errorf("load regeneration chapter %s: %w", payload.ChapterID, err)
			case chapterProjectID != projectID:
				return fmt.Errorf("regeneration chapter %s does not belong to task project", payload.ChapterID)
			default:
				chapterNum = storedChapterNum
			}
		}
		if chapterNum <= 0 {
			return nil
		}
		preview, err := h.buildTaskChapterPromptPreview(
			ctx, projectID, chapterNum, payload.Request, payload.GenerationSettings,
		)
		if err != nil {
			return err
		}
		task.PromptPreview = preview
	}
	return nil
}

func (h *Handler) CancelTask(c *gin.Context) {
	taskID := c.Param("id")
	if err := h.taskQueue.CancelWithTransition(
		c.Request.Context(), taskID, h.taskArtifactStopTransition("cancelled"),
	); err != nil {
		h.writeTaskControlError(c, err)
		return
	}
	stopErr := h.waitTaskStopped(c.Request.Context(), taskID)
	if stopErr != nil {
		c.JSON(http.StatusConflict, gin.H{"error": stopErr.Error()})
		return
	}
	c.JSON(200, gin.H{"message": "task cancelled"})
}

func (h *Handler) PauseTask(c *gin.Context) {
	taskID := c.Param("id")
	if err := h.taskQueue.PauseWithTransition(
		c.Request.Context(), taskID, h.taskArtifactStopTransition("paused"),
	); err != nil {
		h.writeTaskControlError(c, err)
		return
	}
	stopErr := h.waitTaskStopped(c.Request.Context(), taskID)
	if stopErr != nil {
		c.JSON(http.StatusConflict, gin.H{"error": stopErr.Error()})
		return
	}
	c.JSON(200, gin.H{"message": "task paused"})
}

func (h *Handler) ResumeTask(c *gin.Context) {
	taskID := c.Param("id")
	var req struct {
		ContextHint string `json:"context_hint"`
	}
	if !bindOptionalJSON(c, &req) {
		return
	}
	contextHint := strings.TrimSpace(req.ContextHint)
	if len([]rune(contextHint)) > 5_000 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "context_hint must not exceed 5000 characters"})
		return
	}
	task, err := h.taskQueue.Get(c.Request.Context(), taskID)
	if err != nil {
		h.writeTaskControlError(c, err)
		return
	}
	if task == nil {
		h.writeTaskControlError(c, services.ErrTaskNotFound)
		return
	}
	if task.Status != "paused" {
		h.writeTaskControlError(c, fmt.Errorf("%w: task is not paused", services.ErrTaskStateConflict))
		return
	}
	mutate := services.TaskPayloadMutation(func(
		ctx context.Context,
		tx *database.Tx,
		lockedTask models.TaskQueueItem,
	) (json.RawMessage, error) {
		resumePayload, _, err := h.preparePausedTaskPayload(ctx, tx, lockedTask)
		if err != nil {
			return nil, err
		}
		if contextHint == "" {
			return resumePayload, nil
		}
		lockedTask.Payload = resumePayload
		return appendChapterTaskContextHint(lockedTask, contextHint)
	})
	if err := h.taskQueue.ResumeWithPayloadTransition(
		c.Request.Context(), taskID, mutate, h.taskArtifactStopTransition("running"),
	); err != nil {
		h.writeTaskControlError(c, err)
		return
	}
	c.JSON(200, gin.H{"message": "task resumed"})
}

// preparePausedTaskPayload applies all deterministic resume changes while the
// queue row is locked. Checkpoint repair and a saved project-policy revision
// therefore become visible together with the pending state, never midway
// through a running generation.
func (h *Handler) preparePausedTaskPayload(
	ctx context.Context,
	tx *database.Tx,
	task models.TaskQueueItem,
) (json.RawMessage, bool, error) {
	payload, checkpointChanged, err := h.resetPausedVolumeCleanupPayload(ctx, task)
	if err != nil {
		return nil, false, err
	}
	task.Payload = payload
	refreshed, settingsChanged, err := services.RefreshPausedTaskGenerationSettingsSnapshotInTransaction(ctx, tx, task)
	if err != nil {
		return nil, false, err
	}
	return refreshed, checkpointChanged || settingsChanged, nil
}

func (h *Handler) resetPausedVolumeCleanupPayload(
	ctx context.Context,
	task models.TaskQueueItem,
) (json.RawMessage, bool, error) {
	if h.quality == nil || task.ProjectID == nil || *task.ProjectID == "" {
		return task.Payload, false, nil
	}
	return services.RestorePausedVolumeCleanupTaskPayload(task)
}

func appendChapterTaskContextHint(task models.TaskQueueItem, addition string) (json.RawMessage, error) {
	merge := func(existing string) (string, error) {
		merged := strings.TrimSpace(existing)
		if merged != "" {
			merged += "\n\n"
		}
		merged += strings.TrimSpace(addition)
		if len([]rune(merged)) > 10_000 {
			return "", errors.New("combined context_hint must not exceed 10000 characters")
		}
		return merged, nil
	}
	marshal := func(value interface{}) (json.RawMessage, error) {
		encoded, err := json.Marshal(value)
		if err != nil {
			return nil, fmt.Errorf("encode resumed task payload: %w", err)
		}
		return encoded, nil
	}

	switch task.TaskType {
	case "chapter_generate":
		var payload models.ChapterGenerateTaskPayload
		if err := json.Unmarshal(task.Payload, &payload); err != nil {
			return nil, fmt.Errorf("parse chapter_generate payload: %w", err)
		}
		var err error
		payload.Request.ContextHint, err = merge(payload.Request.ContextHint)
		if err != nil {
			return nil, err
		}
		return marshal(payload)
	case "chapter_regenerate":
		var payload models.ChapterRegenerateTaskPayload
		if err := json.Unmarshal(task.Payload, &payload); err != nil {
			return nil, fmt.Errorf("parse chapter_regenerate payload: %w", err)
		}
		var err error
		payload.Request.ContextHint, err = merge(payload.Request.ContextHint)
		if err != nil {
			return nil, err
		}
		return marshal(payload)
	case "generate_next_chapter":
		var payload models.GenerateNextChapterTaskPayload
		if err := json.Unmarshal(task.Payload, &payload); err != nil {
			return nil, fmt.Errorf("parse generate_next_chapter payload: %w", err)
		}
		var err error
		payload.Request.ContextHint, err = merge(payload.Request.ContextHint)
		if err != nil {
			return nil, err
		}
		return marshal(payload)
	case "chapter_batch_generate":
		var payload models.ChapterBatchGenerateTaskPayload
		if err := json.Unmarshal(task.Payload, &payload); err != nil {
			return nil, fmt.Errorf("parse chapter_batch_generate payload: %w", err)
		}
		var err error
		payload.ContextHint, err = merge(payload.ContextHint)
		if err != nil {
			return nil, err
		}
		return marshal(payload)
	default:
		return nil, fmt.Errorf("task type %s does not support context hints on resume", task.TaskType)
	}
}

func mergeTaskContextHints(chapterHint, batchHint string) string {
	chapterHint = strings.TrimSpace(chapterHint)
	batchHint = strings.TrimSpace(batchHint)
	if chapterHint == "" {
		return batchHint
	}
	if batchHint == "" {
		return chapterHint
	}
	return chapterHint + "\n\n" + batchHint
}

func (h *Handler) RetryTask(c *gin.Context) {
	taskID := c.Param("id")
	task, err := h.taskQueue.Get(c.Request.Context(), taskID)
	if err != nil {
		h.writeTaskControlError(c, err)
		return
	}
	if task == nil {
		h.writeTaskControlError(c, services.ErrTaskNotFound)
		return
	}
	if task.Status != "failed" && task.Status != "cancelled" {
		h.writeTaskControlError(c, fmt.Errorf("%w: task is not retryable", services.ErrTaskStateConflict))
		return
	}
	if err := h.taskQueue.RetryWithTransition(
		c.Request.Context(), taskID, h.taskArtifactStopTransition("running"),
	); err != nil {
		h.writeTaskControlError(c, err)
		return
	}
	c.JSON(200, gin.H{"message": "task queued for retry"})
}

func (h *Handler) waitTaskStopped(ctx context.Context, taskID string) error {
	waitCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return h.taskQueue.WaitTasksStopped(waitCtx, []string{taskID})
}

func (h *Handler) UpdateTaskPayload(c *gin.Context) {
	var req struct {
		Payload          json.RawMessage `json:"payload" binding:"required"`
		ExpectedRevision string          `json:"expected_revision"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	if !json.Valid(req.Payload) {
		c.JSON(400, gin.H{"error": "payload must be valid JSON"})
		return
	}
	task, err := h.taskQueue.UpdatePayloadAtRevision(c.Request.Context(), c.Param("id"), req.Payload, req.ExpectedRevision)
	if err != nil {
		h.writeTaskControlError(c, err)
		return
	}
	if task == nil {
		c.JSON(404, gin.H{"error": "task not found"})
		return
	}
	previewCtx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()
	h.attachTaskPromptPreview(previewCtx, task)
	c.JSON(200, gin.H{"data": task})
}

func (h *Handler) syncTaskArtifactState(ctx context.Context, taskID, state string) error {
	task, err := h.taskQueue.Get(ctx, taskID)
	if err != nil {
		return err
	}
	if task == nil {
		return fmt.Errorf("task not found")
	}
	exec := func(query string, args ...interface{}) (database.CommandTag, error) {
		return h.projects.DB().Exec(ctx, query, args...)
	}
	return syncTaskArtifactStateForTask(*task, state, false, exec)
}

type taskArtifactStateExec func(string, ...interface{}) (database.CommandTag, error)

func (h *Handler) taskArtifactStopTransition(state string) services.TaskStopTransition {
	return func(ctx context.Context, tx *database.Tx, task models.TaskQueueItem) error {
		if isChapterGenerationTask(task.TaskType) && isTaskStopArtifactState(state) {
			if h.chapters == nil || task.ProjectID == nil {
				return fmt.Errorf("chapter task %s cannot roll back provisional state", task.ID)
			}
			if err := h.chapters.RollbackStoppedChapterTaskTx(
				ctx, tx, *task.ProjectID, task.ID,
			); err != nil {
				return fmt.Errorf("roll back stopped chapter task %s: %w", task.ID, err)
			}
		}
		exec := func(query string, args ...interface{}) (database.CommandTag, error) {
			return tx.Exec(ctx, query, args...)
		}
		return syncTaskArtifactStateForTask(task, state, true, exec)
	}
}

func isChapterGenerationTask(taskType string) bool {
	switch taskType {
	case "chapter_generate", "chapter_regenerate", "generate_next_chapter", "chapter_batch_generate":
		return true
	default:
		return false
	}
}

func isTaskStopArtifactState(state string) bool {
	switch state {
	case "paused", "cancelled", "failed", "reset":
		return true
	default:
		return false
	}
}

func syncTaskArtifactStateForTask(
	task models.TaskQueueItem,
	state string,
	requireMatch bool,
	exec taskArtifactStateExec,
) error {
	if task.ProjectID == nil || *task.ProjectID == "" {
		return nil
	}
	projectID := *task.ProjectID
	run := func(query string, args ...interface{}) error {
		tag, err := exec(query, args...)
		if err != nil {
			return fmt.Errorf("sync %s artifact state for task %s: %w", task.TaskType, task.ID, err)
		}
		if requireMatch && tag.RowsAffected() == 0 {
			return fmt.Errorf("%s artifact state changed before task %s could be %s", task.TaskType, task.ID, state)
		}
		return nil
	}
	runOptional := func(query string, args ...interface{}) error {
		if _, err := exec(query, args...); err != nil {
			return fmt.Errorf("sync %s companion state for task %s: %w", task.TaskType, task.ID, err)
		}
		return nil
	}
	switch task.TaskType {
	case "volume_ai_cleanup":
		var payload models.VolumeAICleanupTaskPayload
		if err := json.Unmarshal(task.Payload, &payload); err != nil || payload.VolumeID == "" {
			return fmt.Errorf("invalid volume AI cleanup task payload")
		}
		stats, err := json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("encode volume AI cleanup task state: %w", err)
		}
		switch state {
		case "paused":
			return run(
				`UPDATE volumes SET ai_cleanup_status='paused',ai_cleanup_task_id=$1,
				     ai_cleanup_stats=$2,ai_cleanup_completed_at=NULL,updated_at=NOW()
				 WHERE id=$3 AND project_id=$4 AND ai_cleanup_status<>'done'
				   AND (ai_cleanup_task_id IS NULL OR ai_cleanup_task_id=$1)`,
				task.ID, stats, payload.VolumeID, projectID)
		case "running":
			return run(
				`UPDATE volumes SET ai_cleanup_status='pending',ai_cleanup_task_id=$1,
				     ai_cleanup_stats=$2,ai_cleanup_completed_at=NULL,updated_at=NOW()
				 WHERE id=$3 AND project_id=$4 AND ai_cleanup_status<>'done'
				   AND (ai_cleanup_task_id IS NULL OR ai_cleanup_task_id=$1)`,
				task.ID, stats, payload.VolumeID, projectID)
		case "cancelled", "failed", "reset":
			return run(
				`UPDATE volumes SET ai_cleanup_status='pending',ai_cleanup_task_id=NULL,
				     ai_cleanup_stats='{}',ai_cleanup_completed_at=NULL,updated_at=NOW()
				 WHERE id=$1 AND project_id=$2 AND ai_cleanup_status<>'done'
				   AND (ai_cleanup_task_id IS NULL OR ai_cleanup_task_id=$3)`,
				payload.VolumeID, projectID, task.ID)
		}
	case "chapter_batch_generate":
		var payload models.ChapterBatchGenerateTaskPayload
		if err := json.Unmarshal(task.Payload, &payload); err != nil {
			return fmt.Errorf("invalid chapter batch task payload")
		}
		cleanup := payload.VolumeCleanup
		if cleanup == nil || cleanup.VolumeID == "" || cleanup.Phase == "done" {
			return nil
		}
		stats, err := json.Marshal(cleanup)
		if err != nil {
			return fmt.Errorf("encode batch volume AI cleanup task state: %w", err)
		}
		switch state {
		case "paused":
			return run(
				`UPDATE volumes SET ai_cleanup_status='paused',ai_cleanup_task_id=$1,
				     ai_cleanup_stats=$2,ai_cleanup_completed_at=NULL,updated_at=NOW()
				 WHERE id=$3 AND project_id=$4
				   AND (ai_cleanup_task_id=$1 OR ai_cleanup_task_id IS NULL)
				   AND ai_cleanup_status<>'done'`,
				task.ID, stats, cleanup.VolumeID, projectID)
		case "running":
			return run(
				`UPDATE volumes SET ai_cleanup_status='pending',ai_cleanup_task_id=$1,
				     ai_cleanup_stats=$2,ai_cleanup_completed_at=NULL,updated_at=NOW()
				 WHERE id=$3 AND project_id=$4 AND ai_cleanup_status<>'done'
				   AND (ai_cleanup_task_id IS NULL OR ai_cleanup_task_id=$1)`,
				task.ID, stats, cleanup.VolumeID, projectID)
		case "cancelled", "failed", "reset":
			return run(
				`UPDATE volumes SET ai_cleanup_status='pending',ai_cleanup_task_id=NULL,
				     ai_cleanup_stats='{}',ai_cleanup_completed_at=NULL,updated_at=NOW()
				 WHERE id=$1 AND project_id=$2 AND ai_cleanup_task_id=$3
				   AND ai_cleanup_status<>'done'`, cleanup.VolumeID, projectID, task.ID)
		}
	case "blueprint_generate":
		var payload models.BlueprintGenerateTaskPayload
		if err := json.Unmarshal(task.Payload, &payload); err != nil || payload.BlueprintID == "" {
			return fmt.Errorf("invalid blueprint task payload")
		}
		switch state {
		case "paused":
			return run(
				`UPDATE book_blueprints SET status='paused', error_message='', updated_at=NOW()
				 WHERE id=$1 AND project_id=$2 AND status='generating'`,
				payload.BlueprintID, projectID)
		case "running":
			return run(
				`UPDATE book_blueprints SET status='generating', error_message='', updated_at=NOW()
				 WHERE id=$1 AND project_id=$2 AND status IN ('paused','failed')`,
				payload.BlueprintID, projectID)
		case "cancelled", "failed":
			return run(
				`UPDATE book_blueprints SET status='failed', error_message='cancel requested', updated_at=NOW()
				 WHERE id=$1 AND project_id=$2 AND status IN ('generating','paused')`,
				payload.BlueprintID, projectID)
		}
	case "chapter_import_process":
		var payload struct {
			ImportID string `json:"import_id"`
		}
		if err := json.Unmarshal(task.Payload, &payload); err != nil || payload.ImportID == "" {
			return fmt.Errorf("invalid chapter import task payload")
		}
		switch state {
		case "paused":
			return run(
				`UPDATE chapter_imports SET status='paused', error_message='', updated_at=NOW()
				 WHERE id=$1 AND project_id=$2 AND status IN ('queued','processing')`,
				payload.ImportID, projectID)
		case "running":
			return run(
				`UPDATE chapter_imports SET status='queued', error_message='', updated_at=NOW()
				 WHERE id=$1 AND project_id=$2 AND status IN ('paused','failed')`,
				payload.ImportID, projectID)
		case "cancelled", "failed":
			return run(
				`UPDATE chapter_imports SET status='failed', error_message='cancel requested', updated_at=NOW()
				 WHERE id=$1 AND project_id=$2 AND status IN ('processing','paused','queued')`,
				payload.ImportID, projectID)
		}
	case "reference_fetch_import":
		var payload struct {
			RefID string `json:"ref_id"`
		}
		if err := json.Unmarshal(task.Payload, &payload); err != nil || payload.RefID == "" {
			return fmt.Errorf("invalid reference fetch task payload")
		}
		switch state {
		case "paused":
			return run(
				`UPDATE reference_materials SET fetch_status='paused', fetch_error=''
				 WHERE id=$1 AND project_id=$2 AND fetch_status='downloading'`,
				payload.RefID, projectID)
		case "running":
			return run(
				`UPDATE reference_materials SET fetch_status='downloading', fetch_error=''
				 WHERE id=$1 AND project_id=$2 AND fetch_status IN ('paused','failed')`,
				payload.RefID, projectID)
		case "cancelled", "failed":
			return run(
				`UPDATE reference_materials SET fetch_status='failed', fetch_error='cancel requested'
				 WHERE id=$1 AND project_id=$2 AND fetch_status IN ('downloading','paused')`,
				payload.RefID, projectID)
		}
	case "reference_analyze":
		var payload struct {
			RefID string `json:"ref_id"`
		}
		if err := json.Unmarshal(task.Payload, &payload); err != nil || payload.RefID == "" {
			return fmt.Errorf("invalid reference analysis task payload")
		}
		switch state {
		case "paused":
			return run(
				`UPDATE reference_materials SET status='paused'
				 WHERE id=$1 AND project_id=$2 AND status='analyzing'`,
				payload.RefID, projectID)
		case "running":
			return run(
				`UPDATE reference_materials SET status='analyzing'
				 WHERE id=$1 AND project_id=$2 AND status IN ('paused','failed')`,
				payload.RefID, projectID)
		case "cancelled", "failed":
			return run(
				`UPDATE reference_materials SET status='failed'
				 WHERE id=$1 AND project_id=$2 AND status IN ('analyzing','paused')`,
				payload.RefID, projectID)
		}
	case "reference_analysis":
		var payload struct {
			JobID string `json:"job_id"`
		}
		if err := json.Unmarshal(task.Payload, &payload); err != nil || payload.JobID == "" {
			return fmt.Errorf("invalid deep analysis task payload")
		}
		switch state {
		case "paused":
			if err := run(
				`UPDATE reference_analysis_jobs SET status='paused', updated_at=NOW()
				 WHERE id=$1 AND project_id=$2 AND status IN ('pending','running','failed')`,
				payload.JobID, projectID); err != nil {
				return err
			}
			return runOptional(
				`UPDATE reference_materials SET status='paused'
				 WHERE project_id=$1 AND analysis_job_id=$2 AND status='analyzing'`,
				projectID, payload.JobID)
		case "running":
			if err := run(
				`UPDATE reference_analysis_jobs SET status='pending', error_message='', updated_at=NOW()
				 WHERE id=$1 AND project_id=$2 AND status IN ('paused','failed','cancelled')`,
				payload.JobID, projectID); err != nil {
				return err
			}
			return runOptional(
				`UPDATE reference_materials SET status='analyzing'
				 WHERE project_id=$1 AND analysis_job_id=$2 AND status IN ('paused','failed')`,
				projectID, payload.JobID)
		case "cancelled":
			if err := run(
				`UPDATE reference_analysis_jobs SET status='cancelled', updated_at=NOW()
				 WHERE id=$1 AND project_id=$2 AND status IN ('pending','running','paused')`,
				payload.JobID, projectID); err != nil {
				return err
			}
			return runOptional(
				`UPDATE reference_materials SET status='failed'
				 WHERE project_id=$1 AND analysis_job_id=$2 AND status IN ('analyzing','paused')`,
				projectID, payload.JobID)
		case "failed":
			if err := run(
				`UPDATE reference_analysis_jobs SET status='failed', updated_at=NOW()
				 WHERE id=$1 AND project_id=$2 AND status IN ('pending','running','paused')`,
				payload.JobID, projectID); err != nil {
				return err
			}
			return runOptional(
				`UPDATE reference_materials SET status='failed'
				 WHERE project_id=$1 AND analysis_job_id=$2 AND status IN ('analyzing','paused')`,
				projectID, payload.JobID)
		}
	}
	return nil
}

func (h *Handler) latestTaskByType(ctx context.Context, projectID, taskType string) (*models.TaskQueueItem, error) {
	var t models.TaskQueueItem
	err := h.projects.DB().QueryRow(ctx,
		`SELECT id, project_id, task_type, payload, status, priority, attempts, max_attempts,
		        error_message, scheduled_at, started_at, completed_at, created_at, updated_at
		 FROM task_queue
		 WHERE project_id = $1 AND task_type = $2
		 ORDER BY created_at DESC
		 LIMIT 1`,
		projectID, taskType).Scan(
		&t.ID, &t.ProjectID, &t.TaskType, &t.Payload, &t.Status, &t.Priority,
		&t.Attempts, &t.MaxAttempts, &t.ErrorMessage, &t.ScheduledAt,
		&t.StartedAt, &t.CompletedAt, &t.CreatedAt, &t.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &t, nil
}
