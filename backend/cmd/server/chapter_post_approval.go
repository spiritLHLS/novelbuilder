package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/novelbuilder/backend/internal/models"
	"github.com/novelbuilder/backend/internal/services"
	"go.uber.org/zap"
)

type chapterPostApprovalQuality interface {
	PrepareVolumeAICleanupAfterChapter(
		context.Context,
		string,
		string,
	) (models.VolumeAICleanupTaskPayload, bool, error)
	RunLongTermReviewsAfterChapter(
		context.Context,
		string,
	) ([]*models.NarrativeReviewReport, error)
}

type chapterPostApprovalQueue interface {
	EnqueueExclusiveProjectTask(context.Context, models.CreateTaskRequest) (*models.TaskQueueItem, error)
	FindActiveTask(context.Context, string, string) (*models.TaskQueueItem, error)
}

type chapterPostApprovalCoordinator struct {
	quality chapterPostApprovalQuality
	queue   chapterPostApprovalQueue
	logger  *zap.Logger
}

func (c chapterPostApprovalCoordinator) Run(
	ctx context.Context,
	projectID, chapterID string,
) error {
	projectID = strings.TrimSpace(projectID)
	chapterID = strings.TrimSpace(chapterID)
	if projectID == "" || chapterID == "" {
		return fmt.Errorf("project id and chapter id are required for post-approval work")
	}
	if c.quality == nil || c.queue == nil {
		return fmt.Errorf("post-approval quality service and task queue are required")
	}

	cleanup, due, err := c.quality.PrepareVolumeAICleanupAfterChapter(ctx, projectID, chapterID)
	if err != nil {
		return fmt.Errorf("inspect volume AI cleanup checkpoint: %w", err)
	}
	if strings.TrimSpace(cleanup.VolumeID) != "" {
		if !due {
			return nil
		}
		if err := c.queueVolumeAICleanup(ctx, projectID, cleanup); err != nil {
			return fmt.Errorf("queue volume AI cleanup: %w", err)
		}
		return nil
	}

	if _, err := c.quality.RunLongTermReviewsAfterChapter(ctx, chapterID); err != nil {
		if errors.Is(err, services.ErrNarrativeReviewPrerequisiteIncomplete) {
			c.log().Info("long-term narrative review deferred until short-review prefix is complete",
				zap.String("project_id", projectID), zap.String("chapter_id", chapterID), zap.Error(err))
			return nil
		}
		c.log().Warn("inline long-term narrative review failed; queueing durable retry",
			zap.String("project_id", projectID), zap.String("chapter_id", chapterID), zap.Error(err))
		if queueErr := c.queueLongTermReview(ctx, projectID, chapterID); queueErr != nil {
			return errors.Join(
				fmt.Errorf("run inline long-term narrative review: %w", err),
				fmt.Errorf("queue long-term narrative review retry: %w", queueErr),
			)
		}
	}
	return nil
}

func (c chapterPostApprovalCoordinator) queueLongTermReview(
	ctx context.Context,
	projectID, chapterID string,
) error {
	payload, err := json.Marshal(models.NarrativeReviewTaskPayload{ChapterID: chapterID})
	if err != nil {
		return fmt.Errorf("encode long-term narrative review task: %w", err)
	}
	request := models.CreateTaskRequest{
		ProjectID: projectID, TaskType: "narrative_long_review", Payload: payload,
		Priority: 4, MaxAttempts: 3,
	}
	if _, err := c.queue.EnqueueExclusiveProjectTask(ctx, request); err != nil {
		if !errors.Is(err, services.ErrTaskAlreadyActive) {
			return err
		}
		active, lookupErr := c.queue.FindActiveTask(ctx, projectID, request.TaskType)
		if lookupErr != nil {
			return errors.Join(err, lookupErr)
		}
		if activeNarrativeReviewCoversChapter(active, chapterID) {
			c.log().Debug("long-term narrative review retry already covered",
				zap.String("project_id", projectID), zap.String("chapter_id", chapterID))
			return nil
		}
		return fmt.Errorf("%w: active quality task does not cover chapter %s", err, chapterID)
	}
	return nil
}

func (c chapterPostApprovalCoordinator) queueVolumeAICleanup(
	ctx context.Context,
	projectID string,
	payload models.VolumeAICleanupTaskPayload,
) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encode volume AI cleanup task: %w", err)
	}
	request := models.CreateTaskRequest{
		ProjectID: projectID, TaskType: "volume_ai_cleanup", Payload: raw,
		Priority: 9, MaxAttempts: 3,
	}
	if _, err := c.queue.EnqueueExclusiveProjectTask(ctx, request); err != nil {
		if !errors.Is(err, services.ErrTaskAlreadyActive) {
			return err
		}
		active, lookupErr := c.queue.FindActiveTask(ctx, projectID, request.TaskType)
		if lookupErr != nil {
			return errors.Join(err, lookupErr)
		}
		if activeVolumeCleanupCoversVolume(active, payload.VolumeID) {
			c.log().Debug("volume AI cleanup already covered",
				zap.String("project_id", projectID), zap.String("volume_id", payload.VolumeID))
			return nil
		}
		return fmt.Errorf("%w: active quality task does not cover volume %s", err, payload.VolumeID)
	}
	return nil
}

func activeNarrativeReviewCoversChapter(task *models.TaskQueueItem, chapterID string) bool {
	if task == nil || task.TaskType != "narrative_long_review" {
		return false
	}
	var payload models.NarrativeReviewTaskPayload
	return json.Unmarshal(task.Payload, &payload) == nil &&
		strings.TrimSpace(payload.ChapterID) == strings.TrimSpace(chapterID)
}

func activeVolumeCleanupCoversVolume(task *models.TaskQueueItem, volumeID string) bool {
	if task == nil || task.TaskType != "volume_ai_cleanup" {
		return false
	}
	var payload models.VolumeAICleanupTaskPayload
	return json.Unmarshal(task.Payload, &payload) == nil &&
		strings.TrimSpace(payload.VolumeID) == strings.TrimSpace(volumeID)
}

func (c chapterPostApprovalCoordinator) log() *zap.Logger {
	if c.logger != nil {
		return c.logger
	}
	return zap.NewNop()
}
