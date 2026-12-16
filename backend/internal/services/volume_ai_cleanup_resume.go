package services

import (
	"encoding/json"
	"fmt"

	"github.com/novelbuilder/backend/internal/models"
)

// RestorePausedVolumeCleanupTaskPayload reopens a durable volume-cleanup
// checkpoint without touching the volume row. The queue transition owns the
// status change; this helper only derives the next safe phase for a paused
// payload and is therefore usable by both single-task and project resume.
func RestorePausedVolumeCleanupTaskPayload(
	task models.TaskQueueItem,
) (json.RawMessage, bool, error) {
	if task.ProjectID == nil || *task.ProjectID == "" {
		return task.Payload, false, nil
	}
	switch task.TaskType {
	case "volume_ai_cleanup":
		var payload models.VolumeAICleanupTaskPayload
		if err := json.Unmarshal(task.Payload, &payload); err != nil {
			return nil, false, fmt.Errorf("parse volume cleanup payload: %w", err)
		}
		if payload.Phase != "paused" {
			return task.Payload, false, nil
		}
		if err := RestorePausedVolumeCleanupCheckpoint(&payload); err != nil {
			return nil, false, err
		}
		payload.ResumedFromPause = true
		encoded, err := json.Marshal(payload)
		if err != nil {
			return nil, false, fmt.Errorf("encode resumed volume cleanup: %w", err)
		}
		return encoded, true, nil
	case "chapter_batch_generate":
		var payload models.ChapterBatchGenerateTaskPayload
		if err := json.Unmarshal(task.Payload, &payload); err != nil {
			return nil, false, fmt.Errorf("parse chapter batch payload: %w", err)
		}
		if payload.VolumeCleanup == nil || payload.VolumeCleanup.Phase != "paused" {
			return task.Payload, false, nil
		}
		if err := RestorePausedVolumeCleanupCheckpoint(payload.VolumeCleanup); err != nil {
			return nil, false, err
		}
		payload.VolumeCleanup.ResumedFromPause = true
		encoded, err := json.Marshal(payload)
		if err != nil {
			return nil, false, fmt.Errorf("encode resumed chapter batch: %w", err)
		}
		return encoded, true, nil
	default:
		return task.Payload, false, nil
	}
}

// RestorePausedVolumeCleanupCheckpoint validates the durable boundaries before
// moving a paused cleanup back to rewrite, rebuild, or long-term review.
func RestorePausedVolumeCleanupCheckpoint(payload *models.VolumeAICleanupTaskPayload) error {
	if payload == nil || payload.VolumeID == "" || payload.ChapterStart <= 0 ||
		payload.ChapterEnd < payload.ChapterStart ||
		payload.PlannedBookEndChapter < payload.ChapterEnd ||
		payload.RebuildEndChapter < payload.ChapterEnd {
		return fmt.Errorf("invalid paused volume cleanup checkpoint")
	}
	payload.Force = true
	payload.PauseReason = ""
	switch {
	case payload.NextChapter <= payload.ChapterEnd:
		if payload.NextChapter < payload.ChapterStart {
			payload.NextChapter = payload.ChapterStart
		}
		payload.Phase = "rewrite"
	case payload.EarliestChangedChapter > 0 && payload.NextRebuildChapter <= payload.RebuildEndChapter:
		if payload.NextRebuildChapter < payload.EarliestChangedChapter {
			payload.NextRebuildChapter = payload.EarliestChangedChapter
		}
		payload.Phase = "rebuild"
	default:
		payload.Phase = "long_review"
	}
	return nil
}
