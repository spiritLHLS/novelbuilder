package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
	"github.com/novelbuilder/backend/internal/services"
)

func registerVolumeAICleanupHandler(
	db *database.DB,
	taskQueue *services.TaskQueueService,
	chapters *services.ChapterService,
	quality *services.QualityService,
	timings *services.OperationTimingService,
) {
	taskQueue.RegisterHandler("volume_ai_cleanup", func(ctx context.Context, task models.TaskQueueItem) error {
		if task.ProjectID == nil || *task.ProjectID == "" {
			return fmt.Errorf("volume_ai_cleanup requires project_id")
		}
		var payload models.VolumeAICleanupTaskPayload
		if err := json.Unmarshal(task.Payload, &payload); err != nil {
			return fmt.Errorf("volume_ai_cleanup: parse payload: %w", err)
		}
		settingsCtx, generationSettings, settingsLoaded, err := resolveTaskGenerationSettings(
			ctx, db, *task.ProjectID, payload.GenerationSettings,
		)
		if err != nil {
			return fmt.Errorf("volume_ai_cleanup: %w", err)
		}
		ctx = settingsCtx
		payload.GenerationSettings = generationSettings
		checkpoint := func(next models.VolumeAICleanupTaskPayload) error {
			raw, err := json.Marshal(next)
			if err != nil {
				return fmt.Errorf("volume_ai_cleanup: encode checkpoint: %w", err)
			}
			return taskQueue.CheckpointPayload(ctx, task.ID, raw)
		}
		if settingsLoaded {
			if err := checkpoint(payload); err != nil {
				return fmt.Errorf("volume_ai_cleanup: checkpoint generation settings: %w", err)
			}
		}
		_, err = services.TrackVolumeCleanup(
			ctx, timings, *task.ProjectID, payload,
			func() (models.VolumeAICleanupTaskPayload, error) {
				return quality.RunVolumeAICleanup(
					ctx, task.ID, *task.ProjectID, payload, chapters, checkpoint,
				)
			},
		)
		if !errors.Is(err, services.ErrVolumeAICleanupPaused) {
			return err
		}
		pauseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if pauseErr := taskQueue.Pause(pauseCtx, task.ID); pauseErr != nil {
			return errors.Join(err, fmt.Errorf("pause volume cleanup task: %w", pauseErr))
		}
		return err
	})
}
