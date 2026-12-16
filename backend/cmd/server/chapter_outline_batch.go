package main

import (
	"time"

	"github.com/novelbuilder/backend/internal/models"
	"github.com/novelbuilder/backend/internal/services"
)

// Calls are strictly sequential and commonly take longer than a minute. A
// short cooldown protects relays that settle usage asynchronously without
// adding hours of idle time to a full-book outline chain.
const chapterOutlineChainCooldown = 15 * time.Second

func effectiveChapterOutlineBatchSize(requested int, chainVolumes bool) int {
	if chainVolumes && requested > services.RecommendedChapterOutlineChainBatchSize {
		return services.RecommendedChapterOutlineChainBatchSize
	}
	return requested
}

func firstMissingChapterOutline(start, end int, existing []int) int {
	next := start
	for _, chapterNum := range existing {
		if chapterNum < next {
			continue
		}
		if chapterNum > next || next > end {
			break
		}
		next++
	}
	return next
}

func automaticChapterOutlineBatchEnd(start, requestedEnd int, existing []int) int {
	end := requestedEnd
	for _, chapterNum := range existing {
		if chapterNum <= start {
			continue
		}
		if chapterNum <= end {
			return chapterNum - 1
		}
		break
	}
	return end
}

func nextChapterOutlineRepairPayload(
	payload models.ChapterOutlineGenerateTaskPayload,
	volumeEnd int,
) (models.ChapterOutlineGenerateTaskPayload, bool) {
	if !payload.RepairExistingChapters || !payload.PreserveSuffix ||
		payload.ResolvedEndChapter <= 0 || payload.ResolvedEndChapter >= volumeEnd {
		return models.ChapterOutlineGenerateTaskPayload{}, false
	}
	next := models.ChapterOutlineGenerateTaskPayload{
		VolumeNum:              payload.VolumeNum,
		BatchSize:              payload.BatchSize,
		StartChapter:           payload.ResolvedEndChapter + 1,
		PreserveSuffix:         true,
		RepairExistingChapters: true,
		GenerationSettings:     payload.GenerationSettings,
	}
	return next, true
}
