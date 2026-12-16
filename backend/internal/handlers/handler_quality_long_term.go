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

func (h *Handler) QueueVolumeAICleanup(c *gin.Context) {
	projectID := strings.TrimSpace(c.Param("id"))
	var request struct {
		VolumeID string `json:"volume_id"`
		Force    bool   `json:"force"`
	}
	if !bindOptionalJSON(c, &request) {
		return
	}
	payload, err := h.quality.PrepareVolumeAICleanup(
		c.Request.Context(), projectID, request.VolumeID, request.Force,
	)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, services.ErrInvalidVolumeAICleanupRequest) {
			status = http.StatusBadRequest
		}
		c.JSON(status, gin.H{"error": err.Error()})
		return
	}
	if payload.Phase == "done" {
		c.JSON(http.StatusOK, gin.H{"data": payload, "message": "volume cleanup is already current"})
		return
	}
	resumed, err := h.resumePausedVolumeCleanup(c.Request.Context(), projectID, payload.VolumeID)
	if err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}
	if resumed != nil {
		c.JSON(http.StatusAccepted, gin.H{"data": resumed, "message": "paused volume cleanup resumed"})
		return
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	task, err := h.taskQueue.EnqueueExclusiveProjectTask(c.Request.Context(), models.CreateTaskRequest{
		ProjectID: projectID, TaskType: "volume_ai_cleanup", Payload: raw,
		Priority: 9, MaxAttempts: 3,
	})
	if err != nil {
		c.JSON(taskQueueEnqueueHTTPStatus(err), gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusAccepted, gin.H{"data": task})
}

func (h *Handler) queueLongTermReviewAfterChapter(ctx context.Context, chapterID string) string {
	if h.quality == nil || h.taskQueue == nil {
		return "unavailable"
	}
	projectID, longReviewNeeded, err := h.quality.LongTermReviewCheckpointForChapter(ctx, chapterID)
	if err != nil {
		h.logger.Warn("could not inspect long-term review checkpoint",
			zap.String("chapter_id", chapterID), zap.Error(err))
		return "inspection_failed"
	}
	cleanupPayload, cleanupDue, err := h.quality.PrepareVolumeAICleanupAfterChapter(
		ctx, projectID, chapterID,
	)
	if err != nil {
		h.logger.Warn("could not inspect volume AI cleanup checkpoint",
			zap.String("chapter_id", chapterID), zap.Error(err))
		return "inspection_failed"
	}
	if cleanupPayload.VolumeID != "" {
		if !cleanupDue {
			return "not_due"
		}
		resumed, err := h.resumePausedVolumeCleanup(ctx, projectID, cleanupPayload.VolumeID)
		if err != nil {
			h.logger.Warn("could not resume volume AI cleanup after manual approval",
				zap.String("project_id", projectID), zap.String("chapter_id", chapterID), zap.Error(err))
			return "queue_failed"
		}
		if resumed != nil {
			return "resumed"
		}
		payload, err := json.Marshal(cleanupPayload)
		if err != nil {
			return "queue_failed"
		}
		if _, err := h.taskQueue.EnqueueExclusiveProjectTask(ctx, models.CreateTaskRequest{
			ProjectID: projectID, TaskType: "volume_ai_cleanup", Payload: payload,
			Priority: 9, MaxAttempts: 3,
		}); err != nil {
			if errors.Is(err, services.ErrTaskAlreadyActive) {
				return "already_queued"
			}
			h.logger.Warn("could not queue volume AI cleanup after manual approval",
				zap.String("project_id", projectID), zap.String("chapter_id", chapterID), zap.Error(err))
			return "queue_failed"
		}
		return "queued"
	}
	if !longReviewNeeded {
		return "not_due"
	}
	payload, err := json.Marshal(models.NarrativeReviewTaskPayload{ChapterID: chapterID})
	if err != nil {
		h.logger.Warn("could not encode long-term review task",
			zap.String("chapter_id", chapterID), zap.Error(err))
		return "queue_failed"
	}
	if _, err := h.taskQueue.EnqueueExclusiveProjectTask(ctx, models.CreateTaskRequest{
		ProjectID:   projectID,
		TaskType:    "narrative_long_review",
		Payload:     payload,
		Priority:    8,
		MaxAttempts: 3,
	}); err != nil {
		if errors.Is(err, services.ErrTaskAlreadyActive) {
			return "already_queued"
		}
		h.logger.Warn("could not queue long-term review after manual approval",
			zap.String("project_id", projectID), zap.String("chapter_id", chapterID), zap.Error(err))
		return "queue_failed"
	}
	return "queued"
}

func (h *Handler) resumePausedVolumeCleanup(
	ctx context.Context,
	projectID, volumeID string,
) (*models.TaskQueueItem, error) {
	tasks, _, err := h.taskQueue.List(ctx, services.TaskListParams{
		ProjectID: projectID, Status: "paused", TaskType: "volume_ai_cleanup",
		Page: 1, PageSize: 100,
	})
	if err != nil {
		return nil, fmt.Errorf("list paused volume cleanup tasks: %w", err)
	}
	for _, task := range tasks {
		var checkpoint models.VolumeAICleanupTaskPayload
		if err := json.Unmarshal(task.Payload, &checkpoint); err != nil {
			return nil, fmt.Errorf("parse paused volume cleanup task %s: %w", task.ID, err)
		}
		if checkpoint.VolumeID != volumeID {
			continue
		}
		_, changed, err := h.resetPausedVolumeCleanupPayload(ctx, task)
		if err != nil {
			return nil, err
		}
		if !changed {
			return nil, fmt.Errorf("paused volume cleanup task %s has no resumable checkpoint", task.ID)
		}
		mutate := services.TaskPayloadMutation(func(
			mutationCtx context.Context,
			tx *database.Tx,
			lockedTask models.TaskQueueItem,
		) (json.RawMessage, error) {
			resumePayload, _, err := h.preparePausedTaskPayload(mutationCtx, tx, lockedTask)
			return resumePayload, err
		})
		for attempt := 0; ; attempt++ {
			err = h.taskQueue.ResumeExclusiveProjectTaskWithPayloadTransition(
				ctx, task.ID, mutate, h.taskArtifactStopTransition("running"),
			)
			if err == nil {
				return h.taskQueue.Get(ctx, task.ID)
			}
			current, getErr := h.taskQueue.Get(ctx, task.ID)
			if getErr != nil {
				return nil, errors.Join(err, getErr)
			}
			if current != nil && (current.Status == "pending" || current.Status == "running" || current.Status == "done") {
				return current, nil
			}
			if current == nil || current.Status != "paused" || current.StartedAt == nil || attempt >= 20 {
				return nil, err
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
	return nil, nil
}

func (h *Handler) ListLongTermQualityReviews(c *gin.Context) {
	limit := 20
	if raw := strings.TrimSpace(c.Query("limit")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed <= 0 || parsed > 100 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "limit must be between 1 and 100"})
			return
		}
		limit = parsed
	}
	reports, err := h.quality.ListLongTermReviews(
		c.Request.Context(), c.Param("id"), c.Query("scope"), limit,
	)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, services.ErrInvalidNarrativeReviewRequest) {
			status = http.StatusBadRequest
		}
		c.JSON(status, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": reports})
}

func (h *Handler) RunLongTermQualityReview(c *gin.Context) {
	request := models.RunNarrativeReviewRequest{Scope: "global", Trigger: "manual"}
	if !bindOptionalJSON(c, &request) {
		return
	}
	if strings.TrimSpace(request.Trigger) == "" {
		request.Trigger = "manual"
	}
	report, err := h.quality.RunLongTermReview(c.Request.Context(), c.Param("id"), request)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, services.ErrInvalidNarrativeReviewRequest) {
			status = http.StatusBadRequest
		} else if errors.Is(err, services.ErrNarrativeReviewEvidenceChanged) {
			status = http.StatusConflict
		}
		c.JSON(status, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": report})
}

func (h *Handler) QueueLongTermQualityReview(c *gin.Context) {
	projectID := strings.TrimSpace(c.Param("id"))
	request := models.RunNarrativeReviewRequest{Scope: "global", Trigger: "manual"}
	if !bindOptionalJSON(c, &request) {
		return
	}
	if strings.TrimSpace(request.Trigger) == "" {
		request.Trigger = "manual"
	}
	request, err := h.quality.PrepareLongTermReviewRequest(c.Request.Context(), projectID, request)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, services.ErrInvalidNarrativeReviewRequest) {
			status = http.StatusBadRequest
		}
		c.JSON(status, gin.H{"error": err.Error()})
		return
	}
	payload, err := json.Marshal(models.NarrativeReviewTaskPayload{Request: request})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	task, err := h.taskQueue.EnqueueExclusiveProjectTask(c.Request.Context(), models.CreateTaskRequest{
		ProjectID: projectID, TaskType: "narrative_long_review", Payload: payload,
		Priority: 7, MaxAttempts: 3,
	})
	if err != nil {
		c.JSON(taskQueueEnqueueHTTPStatus(err), gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusAccepted, gin.H{"data": task})
}

func (h *Handler) StartProjectQualityRecheck(c *gin.Context) {
	projectID := strings.TrimSpace(c.Param("id"))
	count, endChapter, err := h.quality.QualityReviewBounds(c.Request.Context(), projectID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if count == 0 || endChapter == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "the project has no reviewable chapters"})
		return
	}
	payload, err := json.Marshal(models.QualityRecheckTaskPayload{
		Phase:         "short_review",
		EndChapter:    endChapter,
		NextChapter:   1,
		TotalChapters: count,
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	task, err := h.taskQueue.EnqueueExclusiveProjectTask(c.Request.Context(), models.CreateTaskRequest{
		ProjectID:   projectID,
		TaskType:    "quality_full_recheck",
		Payload:     payload,
		Priority:    6,
		MaxAttempts: 3,
	})
	if err != nil {
		c.JSON(taskQueueEnqueueHTTPStatus(err), gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusAccepted, gin.H{"data": task})
}
