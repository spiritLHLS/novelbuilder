package handlers

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
	"github.com/novelbuilder/backend/internal/services"
	"github.com/novelbuilder/backend/internal/workflow"
	"go.uber.org/zap"
)

func (h *Handler) ListVolumes(c *gin.Context) {
	vols, err := h.volumes.List(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"data": vols})
}

func (h *Handler) SubmitVolumeReview(c *gin.Context) {
	if err := h.volumes.SubmitReview(c.Request.Context(), c.Param("id")); err != nil {
		if errors.Is(err, services.ErrInvalidVolumeTransition) {
			c.JSON(409, gin.H{"error": err.Error()})
		} else if errors.Is(err, database.ErrNoRows) {
			c.JSON(404, gin.H{"error": "volume not found"})
		} else {
			c.JSON(500, gin.H{"error": err.Error()})
		}
		return
	}
	c.JSON(200, gin.H{"status": "pending_review"})
}

func (h *Handler) ApproveVolume(c *gin.Context) {
	var req models.ReviewRequest
	if !bindOptionalJSON(c, &req) {
		return
	}
	if err := h.volumes.Approve(c.Request.Context(), c.Param("id"), req.ReviewComment); err != nil {
		if errors.Is(err, services.ErrInvalidVolumeTransition) {
			c.JSON(409, gin.H{"error": err.Error()})
		} else {
			c.JSON(500, gin.H{"error": err.Error()})
		}
		return
	}
	c.JSON(200, gin.H{"status": "approved"})
}

func (h *Handler) RejectVolume(c *gin.Context) {
	var req models.ReviewRequest
	if !bindOptionalJSON(c, &req) {
		return
	}
	if err := h.volumes.Reject(c.Request.Context(), c.Param("id"), req.ReviewComment); err != nil {
		if errors.Is(err, services.ErrInvalidVolumeTransition) {
			c.JSON(409, gin.H{"error": err.Error()})
		} else {
			c.JSON(500, gin.H{"error": err.Error()})
		}
		return
	}
	c.JSON(200, gin.H{"status": "rejected"})
}

func (h *Handler) ListChapters(c *gin.Context) {
	metadataOnly, err := strconv.ParseBool(c.DefaultQuery("metadata_only", "false"))
	if err != nil {
		c.JSON(400, gin.H{"error": "metadata_only must be a boolean"})
		return
	}
	var chapters []models.Chapter
	includeQualityReport, err := strconv.ParseBool(c.DefaultQuery("include_quality_report", "false"))
	if err != nil {
		c.JSON(400, gin.H{"error": "include_quality_report must be a boolean"})
		return
	}
	var importFrom int
	if raw, ok := c.GetQuery("import_from"); ok {
		importFrom, err = strconv.Atoi(raw)
		if err != nil || importFrom < 1 || !metadataOnly {
			c.JSON(400, gin.H{"error": "import_from requires a positive chapter number and metadata_only=true"})
			return
		}
	}
	if metadataOnly && includeQualityReport {
		chapters, err = h.chapters.ListReviewMetadata(c.Request.Context(), c.Param("id"))
	} else if metadataOnly {
		chapters, err = h.chapters.ListMetadata(c.Request.Context(), c.Param("id"))
	} else {
		chapters, err = h.chapters.List(c.Request.Context(), c.Param("id"))
	}
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	response := gin.H{"data": chapters}
	if importFrom > 0 {
		response["chapter_revision"] = services.ChapterImportRevision(c.Param("id"), importFrom, chapters)
	}
	c.JSON(200, response)
}

func (h *Handler) resolveRequestedChapterNum(c *gin.Context, projectID string, req models.GenerateChapterRequest) (int, bool) {
	chapterNum := req.ChapterNum
	if chapterNum == 0 {
		rawChapterNum := strings.TrimSpace(c.Query("chapter_num"))
		if rawChapterNum != "" {
			n, err := strconv.Atoi(rawChapterNum)
			if err != nil || n <= 0 {
				c.JSON(400, gin.H{"error": "chapter_num must be a positive integer"})
				return 0, false
			}
			chapterNum = n
		}
	}
	nextNum, err := h.chapters.NextChapterNum(c.Request.Context(), projectID)
	if err != nil {
		c.JSON(500, gin.H{"error": "failed to determine writable chapter range"})
		return 0, false
	}
	if chapterNum == 0 || chapterNum == nextNum {
		return nextNum, true
	}
	if chapterNum < nextNum {
		c.JSON(400, gin.H{
			"error":            "chapter_num is before the writable continuation range",
			"message":          fmt.Sprintf("新章节只能从第 %d 章开始，不能覆盖已有正文或参考书章节。修改已有正文请在章节列表中选择编辑或重新生成。", nextNum),
			"next_chapter_num": nextNum,
		})
	} else {
		c.JSON(400, gin.H{
			"error":            "chapter_num must equal the next writable chapter number",
			"message":          "章节必须连续生成，请先完成当前下一章。",
			"next_chapter_num": nextNum,
		})
	}
	return 0, false
}

func (h *Handler) PreviewChapterPrompt(c *gin.Context) {
	var req models.GenerateChapterRequest
	if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	if !validateChapterGenerationRequest(c, req) {
		return
	}

	projectID := c.Param("id")
	chapterNum, ok := h.resolveRequestedChapterNum(c, projectID, req)
	if !ok {
		return
	}
	preview, err := h.chapters.BuildChapterPromptPreview(c.Request.Context(), projectID, chapterNum, req)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"data": preview})
}

type chapterRegenerationInput struct {
	models.GenerateChapterRequest
	ExpectedVersion *int `json:"expected_version" binding:"omitempty,min=1"`
}

func (h *Handler) PreviewChapterRegeneratePrompt(c *gin.Context) {
	chapterID := c.Param("id")
	var input chapterRegenerationInput
	if !bindOptionalJSON(c, &input) {
		return
	}
	req := input.GenerateChapterRequest
	if !validateChapterGenerationRequest(c, req) {
		return
	}

	ch, err := h.chapters.Get(c.Request.Context(), chapterID)
	if err != nil || ch == nil {
		c.JSON(404, gin.H{"error": "chapter not found"})
		return
	}
	if input.ExpectedVersion != nil && *input.ExpectedVersion != ch.Version {
		writeChapterMutationConflict(c, workflow.ErrOptimisticLock)
		return
	}
	req.ChapterNum = ch.ChapterNum
	preview, err := h.chapters.BuildChapterPromptPreview(c.Request.Context(), ch.ProjectID, ch.ChapterNum, req)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"data": preview})
}

func (h *Handler) GenerateChapter(c *gin.Context) {
	var req models.GenerateChapterRequest
	if !bindOptionalJSON(c, &req) {
		return
	}
	if !validateChapterGenerationRequest(c, req) {
		return
	}

	projectID := c.Param("id")
	if !h.ensureNoActiveChapterGeneration(c, projectID) {
		return
	}

	// Check workflow gates synchronously for immediate user feedback.
	if err := h.workflow.CanGenerateNextChapter(c.Request.Context(), projectID); err != nil {
		writeChapterGenerationWorkflowConflict(c, err)
		return
	}

	chapterNum, ok := h.resolveRequestedChapterNum(c, projectID, req)
	if !ok {
		return
	}
	if !h.ensureProjectActiveForChapterGeneration(c, projectID) {
		return
	}
	req.ChapterNum = chapterNum
	req.LLMConfig = nil
	payload, err := json.Marshal(models.ChapterGenerateTaskPayload{Request: req})
	if err != nil {
		c.JSON(500, gin.H{"error": "failed to encode chapter generation task: " + err.Error()})
		return
	}
	task, err := h.taskQueue.Enqueue(c.Request.Context(), models.CreateTaskRequest{
		ProjectID:   projectID,
		TaskType:    "chapter_generate",
		Payload:     payload,
		Priority:    5,
		MaxAttempts: 1,
	})
	if err != nil {
		if h.writeActiveChapterGenerationConflict(c, projectID) {
			return
		}
		h.logger.Error("failed to enqueue chapter generation",
			zap.String("project_id", projectID),
			zap.Int("chapter_num", chapterNum),
			zap.Error(err))
		c.JSON(taskQueueEnqueueHTTPStatus(err), gin.H{"error": err.Error()})
		return
	}
	c.JSON(202, gin.H{"status": "queued", "task_id": task.ID, "chapter_num": chapterNum, "message": "章节生成任务已创建，请在任务队列查看进度"})
}

func (h *Handler) ContinueGenerate(c *gin.Context) {
	projectID := c.Param("id")
	var req models.GenerateChapterRequest
	if !bindOptionalJSON(c, &req) {
		return
	}
	if !validateChapterGenerationRequest(c, req) {
		return
	}
	req.LLMConfig = nil // resolved at task execution time
	normalizedRequest, err := json.Marshal(req)
	if err != nil {
		c.JSON(400, gin.H{"error": "invalid generation request"})
		return
	}
	requestHash := fmt.Sprintf("%x", sha256.Sum256(normalizedRequest))

	idempotencyKey := strings.TrimSpace(c.GetHeader("Idempotency-Key"))
	if idempotencyKey == "" {
		idempotencyKey = uuid.New().String()
	}
	if len(idempotencyKey) > 128 {
		c.JSON(400, gin.H{"error": "Idempotency-Key must not exceed 128 characters"})
		return
	}

	// Replay the exact original status/body before evaluating mutable workflow
	// gates. This preserves HTTP idempotency after the first task advances state.
	if body, status, exists, err := h.taskQueue.LookupIdempotency(
		c.Request.Context(), projectID, idempotencyKey, "chapters/continue", requestHash,
	); err != nil {
		if errors.Is(err, services.ErrIdempotencyConflict) {
			c.JSON(409, gin.H{"error": err.Error()})
		} else if errors.Is(err, services.ErrIdempotencyInProgress) {
			c.Header("Retry-After", "1")
			c.JSON(409, gin.H{"error": err.Error()})
		} else {
			c.JSON(500, gin.H{"error": err.Error()})
		}
		return
	} else if exists {
		c.Data(status, "application/json", body)
		return
	}
	if !h.ensureNoActiveChapterGeneration(c, projectID) {
		return
	}

	if err := h.workflow.CanGenerateNextChapter(c.Request.Context(), projectID); err != nil {
		writeChapterGenerationWorkflowConflict(c, err)
		return
	}
	if !h.ensureProjectActiveForChapterGeneration(c, projectID) {
		return
	}

	payload, err := json.Marshal(models.GenerateNextChapterTaskPayload{Request: req})
	if err != nil {
		c.JSON(500, gin.H{"error": "failed to encode continuation task: " + err.Error()})
		return
	}
	task, responseBody, statusCode, _, err := h.taskQueue.EnqueueIdempotent(c.Request.Context(), models.CreateTaskRequest{
		ProjectID:   projectID,
		TaskType:    "generate_next_chapter",
		Payload:     payload,
		Priority:    5,
		MaxAttempts: 1,
	}, idempotencyKey, "chapters/continue", requestHash, 202, func(task *models.TaskQueueItem) ([]byte, error) {
		return json.Marshal(gin.H{
			"status":  "queued",
			"task_id": task.ID,
			"message": "章节生成任务已创建，请在任务队列查看进度",
		})
	})
	if err != nil {
		if errors.Is(err, services.ErrIdempotencyConflict) {
			c.JSON(409, gin.H{"error": err.Error()})
			return
		}
		if errors.Is(err, services.ErrIdempotencyInProgress) {
			c.Header("Retry-After", "1")
			c.JSON(409, gin.H{"error": err.Error()})
			return
		}
		if h.writeActiveChapterGenerationConflict(c, projectID) {
			return
		}
		h.logger.Error("failed to enqueue continue generate",
			zap.String("project_id", projectID),
			zap.Error(err))
		c.JSON(taskQueueEnqueueHTTPStatus(err), gin.H{"error": err.Error()})
		return
	}
	if task == nil {
		c.JSON(500, gin.H{"error": "idempotent task result is missing"})
		return
	}
	c.Data(statusCode, "application/json", responseBody)
}

func (h *Handler) GetChapter(c *gin.Context) {
	ch, err := h.chapters.Get(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	if ch == nil {
		c.JSON(404, gin.H{"error": "chapter not found"})
		return
	}
	c.JSON(200, gin.H{"data": ch})
}

func (h *Handler) UpdateChapter(c *gin.Context) {
	var req models.UpdateChapterContentRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	updated, err := h.chapters.UpdateManualChapter(c.Request.Context(), c.Param("id"), req)
	if err != nil {
		if errors.Is(err, services.ErrInvalidChapterContent) {
			c.JSON(400, gin.H{"error": err.Error()})
		} else if errors.Is(err, workflow.ErrOptimisticLock) {
			c.JSON(409, gin.H{"error": err.Error(), "code": "WF_006", "message": "当前章节版本已过期，请刷新后重试。"})
		} else if writeChapterMutationConflict(c, err) {
			return
		} else {
			c.JSON(500, gin.H{"error": err.Error()})
		}
		return
	}
	c.JSON(200, gin.H{"data": updated})
}

func writeChapterMutationConflict(c *gin.Context, err error) bool {
	switch {
	case errors.Is(err, workflow.ErrOptimisticLock):
		c.JSON(409, gin.H{"error": err.Error(), "code": "WF_006", "message": "章节版本已变化，请刷新核对后再操作。"})
	case errors.Is(err, services.ErrChapterHasSettledSuccessors):
		c.JSON(409, gin.H{"error": err.Error(), "code": "CH_002", "message": "后续章节已完成状态结算，请先从最后一章起按倒序回退。"})
	case errors.Is(err, services.ErrChapterPublishedExternally):
		c.JSON(409, gin.H{"error": err.Error(), "code": "CH_003", "message": "该章节正在发布或已发布到外部平台，不能直接修改本地正文。"})
	case errors.Is(err, services.ErrChapterMutationBusy), errors.Is(err, services.ErrChapterDeleteBusy):
		c.JSON(409, gin.H{"error": err.Error(), "code": "CH_004", "message": "该章节正在执行其他操作，请稍后重试。"})
	case errors.Is(err, services.ErrInvalidChapterTransition):
		c.JSON(409, gin.H{"error": err.Error(), "code": "CH_005", "message": "章节当前状态不允许执行此操作，请刷新页面后重试。"})
	case errors.Is(err, services.ErrChapterSequenceViolation):
		c.JSON(409, gin.H{"error": err.Error(), "code": "CH_006", "message": "章节必须按顺序完成审核与状态结算。"})
	case errors.Is(err, services.ErrChapterQualityGate):
		c.JSON(409, gin.H{"error": err.Error(), "code": "CH_007", "message": "当前版本尚未通过完整的四角色质量审查，请先运行质量检查并修复阻断问题。"})
	default:
		return false
	}
	return true
}

func (h *Handler) DeleteChapter(c *gin.Context) {
	var expected int
	if raw, exists := c.GetQuery("version"); exists {
		version, err := strconv.Atoi(raw)
		if err != nil || version <= 0 {
			c.JSON(400, gin.H{"error": "version must be a positive integer"})
			return
		}
		expected = version
	}
	err := h.chapters.DeleteAtVersion(c.Request.Context(), c.Param("id"), expected)
	if errors.Is(err, workflow.ErrOptimisticLock) {
		writeChapterMutationConflict(c, err)
		return
	}
	if errors.Is(err, services.ErrOnlyLatestChapterDeletable) {
		c.JSON(409, gin.H{"error": err.Error(), "code": "CH_001", "message": "为了避免打乱后续章节与依赖关系，目前只允许删除最后一章。"})
		return
	}
	if errors.Is(err, services.ErrChapterPublishedExternally) {
		c.JSON(409, gin.H{"error": err.Error(), "code": "CH_003", "message": "该章节正在发布或已发布到外部平台；本地删除无法撤销远端内容。"})
		return
	}
	if errors.Is(err, services.ErrChapterDeleteBusy) {
		c.JSON(409, gin.H{"error": err.Error(), "code": "CH_004", "message": "该章节正在结算、修订或删除，请等待当前操作完成。"})
		return
	}
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"status": "deleted"})
}

func (h *Handler) SubmitChapterReview(c *gin.Context) {
	if err := h.chapters.SubmitReview(c.Request.Context(), c.Param("id")); err != nil {
		if writeChapterMutationConflict(c, err) {
			return
		}
		if errors.Is(err, database.ErrNoRows) {
			c.JSON(404, gin.H{"error": "chapter not found"})
		} else {
			c.JSON(500, gin.H{"error": err.Error()})
		}
		return
	}
	c.JSON(200, gin.H{"status": "pending_review"})
}

func (h *Handler) ApproveChapter(c *gin.Context) {
	var req struct {
		ReviewComment string `json:"review_comment"`
		Version       int    `json:"version"`
	}
	if !bindOptionalJSON(c, &req) {
		return
	}
	if req.Version <= 0 {
		c.JSON(400, gin.H{"error": "version must be a positive integer"})
		return
	}
	if err := h.chapters.Approve(c.Request.Context(), c.Param("id"), req.ReviewComment, req.Version); err != nil {
		if errors.Is(err, workflow.ErrOptimisticLock) {
			c.JSON(409, gin.H{"error": err.Error(), "code": "WF_006", "message": "当前页面版本已过期。"})
		} else if writeChapterMutationConflict(c, err) {
			return
		} else {
			c.JSON(500, gin.H{"error": err.Error()})
		}
		return
	}
	longReviewStatus := h.queueLongTermReviewAfterChapter(c.Request.Context(), c.Param("id"))
	c.JSON(200, gin.H{
		"status":              "approved",
		"version":             req.Version + 1,
		"post_process_status": "completed",
		"next_action":         "chapter_continue_available",
		"long_review_status":  longReviewStatus,
	})
}

func (h *Handler) RejectChapter(c *gin.Context) {
	var req struct {
		ReviewComment string `json:"review_comment"`
		Version       int    `json:"version"`
	}
	if !bindOptionalJSON(c, &req) {
		return
	}
	if req.Version <= 0 {
		c.JSON(400, gin.H{"error": "version must be a positive integer"})
		return
	}
	if err := h.chapters.Reject(c.Request.Context(), c.Param("id"), req.ReviewComment, req.Version); err != nil {
		if errors.Is(err, workflow.ErrOptimisticLock) {
			c.JSON(409, gin.H{"error": err.Error(), "code": "WF_006", "message": "当前页面版本已过期。"})
		} else if writeChapterMutationConflict(c, err) {
			return
		} else {
			c.JSON(500, gin.H{"error": err.Error()})
		}
		return
	}
	c.JSON(200, gin.H{"status": "rejected"})
}

func (h *Handler) RegenerateChapter(c *gin.Context) {
	chapterID := c.Param("id")
	var input chapterRegenerationInput
	if !bindOptionalJSON(c, &input) {
		return
	}
	req := input.GenerateChapterRequest
	if !validateChapterGenerationRequest(c, req) {
		return
	}

	// Fetch the chapter to get project_id and chapter_num.
	ch, err := h.chapters.Get(c.Request.Context(), chapterID)
	if err != nil || ch == nil {
		c.JSON(404, gin.H{"error": "chapter not found"})
		return
	}
	if input.ExpectedVersion != nil && *input.ExpectedVersion != ch.Version {
		writeChapterMutationConflict(c, workflow.ErrOptimisticLock)
		return
	}
	if err := h.chapters.CheckChapterMutable(c.Request.Context(), chapterID); err != nil {
		if writeChapterMutationConflict(c, err) {
			return
		}
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	if !h.ensureNoActiveChapterGeneration(c, ch.ProjectID) {
		return
	}
	if !h.ensureProjectActiveForChapterGeneration(c, ch.ProjectID) {
		return
	}
	req.ChapterNum = ch.ChapterNum
	req.LLMConfig = nil
	payload, err := json.Marshal(models.ChapterRegenerateTaskPayload{ChapterID: chapterID, Request: req, BaseVersion: ch.Version})
	if err != nil {
		c.JSON(500, gin.H{"error": "failed to encode chapter regeneration task: " + err.Error()})
		return
	}
	task, err := h.taskQueue.Enqueue(c.Request.Context(), models.CreateTaskRequest{
		ProjectID:   ch.ProjectID,
		TaskType:    "chapter_regenerate",
		Payload:     payload,
		Priority:    6,
		MaxAttempts: 3,
	})
	if err != nil {
		if h.writeActiveChapterGenerationConflict(c, ch.ProjectID) {
			return
		}
		h.logger.Error("failed to enqueue chapter regenerate",
			zap.String("project_id", ch.ProjectID),
			zap.String("chapter_id", chapterID),
			zap.Error(err))
		c.JSON(taskQueueEnqueueHTTPStatus(err), gin.H{"error": err.Error()})
		return
	}
	c.JSON(202, gin.H{"status": "queued", "task_id": task.ID, "chapter_num": ch.ChapterNum, "message": "章节重生成任务已创建，请在任务队列查看进度"})
}

func (h *Handler) QualityCheck(c *gin.Context) {
	chapterID := c.Param("id")
	current, err := h.chapters.Get(c.Request.Context(), chapterID)
	if err != nil {
		if errors.Is(err, database.ErrNoRows) {
			c.JSON(404, gin.H{"error": "chapter not found"})
		} else {
			c.JSON(500, gin.H{"error": err.Error()})
		}
		return
	}
	currentReport, reviewed := services.CurrentChapterQualityReport(current)
	if reviewed && services.CurrentChapterQualityReviewPaused(current) {
		maxAttempts := currentReport.GenerationControl.MaxAttempts
		c.JSON(409, gin.H{
			"error":   fmt.Sprintf("current chapter version exhausted its %d quality attempts", maxAttempts),
			"code":    "QUALITY_REVIEW_EXHAUSTED",
			"message": fmt.Sprintf("当前章节已用尽%d次终稿尝试，不会继续调用模型。请先重整正文证据，或修改正文后对新版本质检。", maxAttempts),
		})
		return
	}
	if reviewed {
		c.JSON(200, gin.H{"data": currentReport, "reused": true})
		return
	}
	if qualityCheckWantsAsync(c) {
		if h.taskQueue == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "quality task queue is unavailable"})
			return
		}
		payload, marshalErr := json.Marshal(models.ChapterQualityCheckTaskPayload{ChapterID: chapterID})
		if marshalErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": marshalErr.Error()})
			return
		}
		task, enqueueErr := h.taskQueue.EnqueueExclusiveProjectTask(c.Request.Context(), models.CreateTaskRequest{
			ProjectID:   current.ProjectID,
			TaskType:    "chapter_quality_check",
			Payload:     payload,
			Priority:    6,
			MaxAttempts: 3,
		})
		if enqueueErr != nil {
			// A repeated request for the same chapter is idempotent while its
			// durable task is active. Other quality work remains a conflict so
			// two review pipelines cannot mutate the same project concurrently.
			if errors.Is(enqueueErr, services.ErrTaskAlreadyActive) {
				active, findErr := h.taskQueue.FindActiveTask(
					c.Request.Context(), current.ProjectID, "chapter_quality_check",
				)
				if findErr == nil && active != nil {
					var activePayload models.ChapterQualityCheckTaskPayload
					if json.Unmarshal(active.Payload, &activePayload) == nil && activePayload.ChapterID == chapterID {
						c.JSON(http.StatusAccepted, gin.H{
							"status": "queued", "data": active, "reused": true,
							"message": "当前章节质量检查任务仍在执行",
						})
						return
					}
				}
			}
			c.JSON(taskQueueEnqueueHTTPStatus(enqueueErr), gin.H{"error": enqueueErr.Error()})
			return
		}
		c.JSON(http.StatusAccepted, gin.H{
			"status": "queued", "data": task, "message": "质量检查已进入任务队列，请稍候查看结果",
		})
		return
	}
	prepared, err := h.chapters.PrepareChapterForQualityReview(c.Request.Context(), chapterID)
	if err != nil {
		if errors.Is(err, workflow.ErrOptimisticLock) {
			c.JSON(409, gin.H{"error": err.Error(), "code": "WF_006", "message": "当前章节版本已变化，请刷新后重新运行质检。"})
		} else if !writeChapterMutationConflict(c, err) {
			c.JSON(500, gin.H{"error": "prepare chapter for quality review: " + err.Error()})
		}
		return
	}
	report, err := h.quality.RunFullCheck(c.Request.Context(), chapterID)
	if err != nil {
		if prepared != nil && prepared.Status != "approved" {
			if rollbackErr := h.chapters.RollbackUnreviewedDraftSettlement(
				c.Request.Context(), chapterID, prepared.Version,
			); rollbackErr != nil {
				err = errors.Join(err, fmt.Errorf("rollback unreviewed draft settlement: %w", rollbackErr))
			}
		}
		if errors.Is(err, workflow.ErrOptimisticLock) || errors.Is(err, services.ErrQualityReviewEvidenceChanged) {
			c.JSON(409, gin.H{"error": err.Error(), "code": "WF_006", "message": "质检期间章节内容已变化，请重新运行质检。"})
		} else {
			c.JSON(500, gin.H{"error": err.Error()})
		}
		return
	}
	finalizable := prepared != nil && report != nil &&
		models.ShortTermQualityReportPassesFinalizationAtRevision(
			report, prepared.Version, prepared.QualityReviewRevision,
		)
	if !finalizable && prepared != nil && prepared.Status != "approved" {
		rollback := h.chapters.RollbackUnreviewedDraftSettlement
		if report != nil && !report.Pass && models.ShortTermQualityReportReviewedAtRevision(
			report, prepared.Version, prepared.QualityReviewRevision,
		) {
			rollback = h.chapters.RollbackFailedDraftSettlement
		}
		if err := rollback(c.Request.Context(), chapterID, prepared.Version); err != nil {
			if writeChapterMutationConflict(c, err) {
				return
			}
			c.JSON(500, gin.H{"error": "rollback failed draft settlement: " + err.Error()})
			return
		}
	}
	if report == nil {
		c.JSON(500, gin.H{"error": "quality review returned no report"})
		return
	}
	c.JSON(200, gin.H{"data": report})
}

func qualityCheckWantsAsync(c *gin.Context) bool {
	if c == nil {
		return false
	}
	if queryBool(c.Query("async")) {
		return true
	}
	for _, preference := range strings.Split(c.GetHeader("Prefer"), ",") {
		if strings.EqualFold(strings.TrimSpace(preference), "respond-async") {
			return true
		}
	}
	return false
}

func (h *Handler) CleanupExhaustedChapterAI(c *gin.Context) {
	result, err := h.quality.RunExhaustedChapterAICleanup(
		c.Request.Context(), c.Param("id"), h.chapters,
	)
	if err != nil {
		switch {
		case errors.Is(err, database.ErrNoRows):
			c.JSON(404, gin.H{"error": "chapter not found"})
		case errors.Is(err, services.ErrInvalidChapterAICleanupRequest),
			errors.Is(err, services.ErrNoChapterAICleanupCandidates),
			errors.Is(err, services.ErrChapterHasSettledSuccessors),
			errors.Is(err, services.ErrChapterMutationBusy):
			c.JSON(409, gin.H{"error": err.Error()})
		case errors.Is(err, workflow.ErrOptimisticLock),
			errors.Is(err, services.ErrQualityReviewEvidenceChanged):
			c.JSON(409, gin.H{"error": err.Error(), "code": "WF_006"})
		default:
			c.JSON(502, gin.H{"error": err.Error()})
		}
		return
	}
	c.JSON(200, gin.H{"data": result})
}

func (h *Handler) ReconcileChapterQualityReport(c *gin.Context) {
	report, changed, err := h.quality.ReconcileCurrentReport(
		c.Request.Context(), c.Param("id"),
	)
	if err != nil {
		switch {
		case errors.Is(err, database.ErrNoRows):
			c.JSON(404, gin.H{"error": "chapter not found"})
		case errors.Is(err, services.ErrQualityReviewEvidenceChanged), errors.Is(err, workflow.ErrOptimisticLock):
			c.JSON(409, gin.H{"error": err.Error(), "code": "WF_006"})
		case errors.Is(err, services.ErrQualityReportNotReconciliable):
			c.JSON(409, gin.H{"error": err.Error(), "code": "QUALITY_RECONCILE_UNAVAILABLE"})
		default:
			c.JSON(500, gin.H{"error": err.Error()})
		}
		return
	}
	c.JSON(200, gin.H{"data": report, "changed": changed})
}
