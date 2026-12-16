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

type singleChapterRecoveryMode string

const (
	singleChapterRegenerate     singleChapterRecoveryMode = "regenerate"
	singleChapterStale          singleChapterRecoveryMode = "stale"
	singleChapterResumeReview   singleChapterRecoveryMode = "resume_review"
	singleChapterResumeRewrite  singleChapterRecoveryMode = "resume_rewrite"
	singleChapterResumeApproval singleChapterRecoveryMode = "resume_approval"
	singleChapterFinalize       singleChapterRecoveryMode = "finalize"
	singleChapterComplete       singleChapterRecoveryMode = "complete"
)

func planSingleChapterRecovery(
	checkpointVersion int,
	chapterVersion int,
	state services.ChapterGenerationState,
) singleChapterRecoveryMode {
	if checkpointVersion == 0 {
		return singleChapterRegenerate
	}
	approvalAdvancedVersion := checkpointVersion+1 == chapterVersion && state.Status == "approved" && state.QualityPass
	if checkpointVersion != chapterVersion && !approvalAdvancedVersion {
		return singleChapterStale
	}
	if state.BatchComplete() {
		return singleChapterComplete
	}
	if state.Status == "approved" && state.QualityPass {
		return singleChapterFinalize
	}
	if state.CanResumeApproval() {
		return singleChapterResumeApproval
	}
	if state.CanResumeQualityCheck() {
		return singleChapterResumeReview
	}
	return singleChapterResumeRewrite
}

func registerSingleChapterTaskHandlers(
	db *database.DB,
	taskQueue *services.TaskQueueService,
	chapters *services.ChapterService,
	quality *services.QualityService,
	timings *services.OperationTimingService,
	agentRouting *services.AgentRoutingService,
	autoApprove func(context.Context, string, *models.Chapter, *models.QualityReport) error,
) {
	taskQueue.RegisterHandler("chapter_generate", func(ctx context.Context, task models.TaskQueueItem) error {
		if task.ProjectID == nil || *task.ProjectID == "" {
			return fmt.Errorf("chapter_generate requires project_id")
		}

		var payload models.ChapterGenerateTaskPayload
		if len(task.Payload) > 0 {
			if err := json.Unmarshal(task.Payload, &payload); err != nil {
				return fmt.Errorf("chapter_generate: parse payload: %w", err)
			}
		}
		if payload.Request.ChapterNum <= 0 {
			return fmt.Errorf("chapter_generate: invalid chapter_num")
		}
		settingsCtx, generationSettings, settingsLoaded, err := resolveTaskGenerationSettings(
			ctx, db, *task.ProjectID, payload.GenerationSettings,
		)
		if err != nil {
			return fmt.Errorf("chapter_generate: %w", err)
		}
		ctx = settingsCtx
		payload.GenerationSettings = generationSettings
		if settingsLoaded {
			raw, err := json.Marshal(payload)
			if err != nil {
				return fmt.Errorf("chapter_generate: encode generation settings checkpoint: %w", err)
			}
			if err := taskQueue.CheckpointPayload(ctx, task.ID, raw); err != nil {
				return fmt.Errorf("chapter_generate: persist generation settings checkpoint: %w", err)
			}
		}
		if err := quality.EnsureLongTermReviewBeforeChapter(
			ctx, *task.ProjectID, payload.Request.ChapterNum,
		); err != nil {
			return fmt.Errorf("chapter_generate: %w", err)
		}

		llmCfg, err := agentRouting.ResolveForAgent(ctx, "writer", *task.ProjectID)
		if err != nil {
			return fmt.Errorf("chapter_generate: resolve llm config: %w", err)
		}
		if llmCfg == nil {
			return fmt.Errorf("chapter_generate: no writer llm profile configured")
		}
		sessionID := chapterTaskSessionID("chapter_generate", *task.ProjectID, payload.Request.ChapterNum, task.ID)
		ctx, payload.Request.LLMConfig = attachTaskSession(ctx, llmCfg, sessionID)

		_, _, err = services.TrackChapterPipeline(
			ctx, timings, *task.ProjectID, payload.Request.ChapterNum, "chapter_generate",
			func() (*models.Chapter, *models.QualityReport, error) {
				chapter, report, err := services.GenerateOrResumeChapterWithQualityRetries(
					ctx, chapters, quality, *task.ProjectID, payload.Request.ChapterNum, payload.Request)
				if err != nil {
					return chapter, report, err
				}
				err = completeSingleChapterAcceptance(
					ctx, *task.ProjectID, chapter, report, autoApprove,
				)
				return chapter, report, err
			},
		)
		return err
	})

	taskQueue.RegisterHandler("chapter_regenerate", func(ctx context.Context, task models.TaskQueueItem) error {
		if task.ProjectID == nil || *task.ProjectID == "" {
			return fmt.Errorf("chapter_regenerate requires project_id")
		}

		var payload models.ChapterRegenerateTaskPayload
		if len(task.Payload) > 0 {
			if err := json.Unmarshal(task.Payload, &payload); err != nil {
				return fmt.Errorf("chapter_regenerate: parse payload: %w", err)
			}
		}
		if payload.ChapterID == "" {
			return fmt.Errorf("chapter_regenerate: missing chapter_id")
		}
		settingsCtx, generationSettings, settingsLoaded, err := resolveTaskGenerationSettings(
			ctx, db, *task.ProjectID, payload.GenerationSettings,
		)
		if err != nil {
			return fmt.Errorf("chapter_regenerate: %w", err)
		}
		ctx = settingsCtx
		payload.GenerationSettings = generationSettings
		if settingsLoaded {
			raw, err := json.Marshal(payload)
			if err != nil {
				return fmt.Errorf("chapter_regenerate: encode generation settings checkpoint: %w", err)
			}
			if err := taskQueue.CheckpointPayload(ctx, task.ID, raw); err != nil {
				return fmt.Errorf("chapter_regenerate: persist generation settings checkpoint: %w", err)
			}
		}
		storedChapter, err := chapters.Get(ctx, payload.ChapterID)
		if err != nil {
			return fmt.Errorf("chapter_regenerate: load chapter: %w", err)
		}
		if storedChapter == nil {
			return fmt.Errorf("chapter_regenerate: chapter not found")
		}
		if storedChapter.ProjectID != *task.ProjectID {
			return fmt.Errorf("chapter_regenerate: chapter does not belong to task project")
		}
		if payload.CompletedBookRepair == nil && payload.RegenerationVersion() <= 0 {
			return services.NonRetryableTaskError(fmt.Errorf("旧任务没有章节版本记录，请从最新正文重新发起生成"))
		}
		if payload.ReviewPendingVersion == 0 && payload.BaseVersion > 0 && storedChapter.Version != payload.BaseVersion {
			return services.NonRetryableTaskError(fmt.Errorf("章节版本已变化，请核对新版后重新发起生成"))
		}
		payload.Request.ChapterNum = storedChapter.ChapterNum

		llmCfg, err := agentRouting.ResolveForAgent(ctx, "writer", *task.ProjectID)
		if err != nil {
			return fmt.Errorf("chapter_regenerate: resolve llm config: %w", err)
		}
		if llmCfg == nil {
			return fmt.Errorf("chapter_regenerate: no writer llm profile configured")
		}
		sessionID := chapterTaskSessionID("chapter_regenerate", *task.ProjectID, payload.Request.ChapterNum, task.ID)
		ctx, payload.Request.LLMConfig = attachTaskSession(ctx, llmCfg, sessionID)
		if payload.CompletedBookRepair != nil {
			contract := *payload.CompletedBookRepair
			maintenanceCheckpoint := func(chapter *models.Chapter, attempt int) error {
				if chapter == nil || chapter.Version <= 0 || attempt <= 0 {
					return fmt.Errorf("chapter_regenerate: invalid completed-book repair checkpoint")
				}
				payload.ReviewPendingVersion = chapter.Version
				payload.CompletedBookRepairAttempt = attempt
				raw, err := json.Marshal(payload)
				if err != nil {
					return fmt.Errorf("chapter_regenerate: encode completed-book repair checkpoint: %w", err)
				}
				return taskQueue.CheckpointPayload(ctx, task.ID, raw)
			}
			_, _, err = services.TrackChapterPipeline(
				ctx, timings, *task.ProjectID, payload.Request.ChapterNum, "chapter_regenerate",
				func() (*models.Chapter, *models.QualityReport, error) {
					return chapters.RunCompletedBookRepairWithQualityRetries(
						ctx, quality, payload.ChapterID, payload.Request,
						contract, task.ID, maintenanceCheckpoint,
					)
				},
			)
			return err
		}
		states, err := chapters.GenerationStatesInRange(
			ctx, *task.ProjectID, storedChapter.ChapterNum, storedChapter.ChapterNum,
		)
		if err != nil {
			return fmt.Errorf("chapter_regenerate: load recovery state: %w", err)
		}
		state, ok := states[storedChapter.ChapterNum]
		if !ok || state.ChapterID != storedChapter.ID {
			return fmt.Errorf("chapter_regenerate: recovery state missing")
		}
		recoveryMode := planSingleChapterRecovery(
			payload.ReviewPendingVersion, storedChapter.Version, state,
		)
		if recoveryMode == singleChapterStale {
			return services.NonRetryableTaskError(fmt.Errorf("重生成任务的章节版本已过期，已保留当前正文"))
		}
		checkpoint := func(chapter *models.Chapter) error {
			if chapter == nil || chapter.Version <= 0 {
				return fmt.Errorf("chapter_regenerate: invalid chapter checkpoint")
			}
			payload.ReviewPendingVersion = chapter.Version
			raw, err := json.Marshal(payload)
			if err != nil {
				return fmt.Errorf("chapter_regenerate: encode checkpoint: %w", err)
			}
			if err := taskQueue.CheckpointPayload(ctx, task.ID, raw); err != nil {
				return fmt.Errorf("chapter_regenerate: persist checkpoint: %w", err)
			}
			return nil
		}

		_, _, err = services.TrackChapterPipeline(
			ctx, timings, *task.ProjectID, payload.Request.ChapterNum, "chapter_regenerate",
			func() (*models.Chapter, *models.QualityReport, error) {
				var chapter *models.Chapter
				var report *models.QualityReport
				var err error
				switch recoveryMode {
				case singleChapterComplete:
					// Approval and chapter post-processing are complete, but a crash may
					// have happened before volume cleanup or long-review orchestration.
					err = autoApprove(ctx, *task.ProjectID, storedChapter, nil)
					return storedChapter, nil, err
				case singleChapterFinalize:
					err = chapters.FinalizeChapter(ctx, payload.ChapterID)
					if err == nil {
						err = autoApprove(ctx, *task.ProjectID, storedChapter, nil)
					}
					return storedChapter, nil, err
				case singleChapterResumeApproval:
					chapter = storedChapter
					report = &models.QualityReport{}
					err = json.Unmarshal(storedChapter.QualityReport, report)
				case singleChapterResumeReview:
					chapter, report, err = services.ReviewExistingChapterWithStrictQualityRetriesCheckpoint(
						ctx, chapters, quality, payload.ChapterID, payload.Request, checkpoint)
				case singleChapterResumeRewrite:
					chapter, report, err = services.ResumeRegenerateChapterWithQualityRetriesCheckpoint(
						ctx, chapters, quality, payload.ChapterID, payload.Request, checkpoint)
				default:
					chapter, report, err = services.RegenerateChapterWithQualityRetriesCheckpoint(
						ctx, chapters, quality, payload.ChapterID, payload.Request, checkpoint)
				}
				if err != nil {
					return chapter, report, err
				}
				err = completeSingleChapterRegenerationAcceptance(
					ctx, *task.ProjectID, chapter, report, autoApprove,
				)
				return chapter, report, err
			},
		)
		return err
	})

	// A quality review can require four serial provider calls and therefore
	// cannot be held open behind a reverse proxy's request deadline. The task
	// owns the same short transaction boundaries as the synchronous endpoint,
	// while the queue supplies durable status, cancellation, retries, and a
	// generation-settings snapshot.
	taskQueue.RegisterHandler("chapter_quality_check", func(ctx context.Context, task models.TaskQueueItem) error {
		if task.ProjectID == nil || *task.ProjectID == "" {
			return fmt.Errorf("chapter_quality_check requires project_id")
		}
		var payload models.ChapterQualityCheckTaskPayload
		if err := json.Unmarshal(task.Payload, &payload); err != nil {
			return fmt.Errorf("chapter_quality_check: parse payload: %w", err)
		}
		if payload.ChapterID == "" {
			return fmt.Errorf("chapter_quality_check: missing chapter_id")
		}
		settingsCtx, generationSettings, settingsLoaded, err := resolveTaskGenerationSettings(
			ctx, db, *task.ProjectID, payload.GenerationSettings,
		)
		if err != nil {
			return fmt.Errorf("chapter_quality_check: %w", err)
		}
		ctx = settingsCtx
		payload.GenerationSettings = generationSettings
		if settingsLoaded {
			raw, err := json.Marshal(payload)
			if err != nil {
				return fmt.Errorf("chapter_quality_check: encode generation settings checkpoint: %w", err)
			}
			if err := taskQueue.CheckpointPayload(ctx, task.ID, raw); err != nil {
				return fmt.Errorf("chapter_quality_check: persist generation settings checkpoint: %w", err)
			}
		}

		current, err := chapters.Get(ctx, payload.ChapterID)
		if err != nil {
			return fmt.Errorf("chapter_quality_check: load chapter: %w", err)
		}
		if current == nil {
			return services.NonRetryableTaskError(fmt.Errorf("chapter_quality_check: chapter not found"))
		}
		if current.ProjectID != *task.ProjectID {
			return services.NonRetryableTaskError(fmt.Errorf("chapter_quality_check: chapter does not belong to task project"))
		}
		if report, reviewed := services.CurrentChapterQualityReport(current); reviewed {
			if services.CurrentChapterQualityReviewPaused(current) {
				return services.NonRetryableTaskError(fmt.Errorf(
					"chapter_quality_check: current chapter version exhausted its quality attempts",
				))
			}
			// Another request or a recovered worker may have completed this exact
			// version after the task was enqueued. Treat the durable report as the
			// idempotent completion marker.
			if report != nil {
				return nil
			}
		}

		prepared, err := chapters.PrepareChapterForQualityReview(ctx, payload.ChapterID)
		if err != nil {
			return fmt.Errorf("chapter_quality_check: prepare chapter: %w", err)
		}
		report, reviewErr := quality.RunFullCheck(ctx, payload.ChapterID)
		if reviewErr != nil {
			if prepared != nil && prepared.Status != "approved" {
				rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
				rollbackErr := chapters.RollbackUnreviewedDraftSettlement(
					rollbackCtx, payload.ChapterID, prepared.Version,
				)
				cancel()
				if rollbackErr != nil {
					reviewErr = errors.Join(reviewErr, fmt.Errorf(
						"rollback unreviewed draft settlement: %w", rollbackErr,
					))
				}
			}
			return reviewErr
		}
		if report == nil {
			return fmt.Errorf("chapter_quality_check: quality review returned no report")
		}
		finalizable := prepared != nil && models.ShortTermQualityReportPassesFinalizationAtRevision(
			report, prepared.Version, prepared.QualityReviewRevision,
		)
		if !finalizable && prepared != nil && prepared.Status != "approved" {
			rollback := chapters.RollbackUnreviewedDraftSettlement
			if !report.Pass && models.ShortTermQualityReportReviewedAtRevision(
				report, prepared.Version, prepared.QualityReviewRevision,
			) {
				rollback = chapters.RollbackFailedDraftSettlement
			}
			if err := rollback(ctx, payload.ChapterID, prepared.Version); err != nil {
				return fmt.Errorf("chapter_quality_check: rollback failed draft settlement: %w", err)
			}
		}
		return nil
	})

	taskQueue.RegisterHandler("generate_next_chapter", func(ctx context.Context, task models.TaskQueueItem) error {
		if task.ProjectID == nil || *task.ProjectID == "" {
			return fmt.Errorf("generate_next_chapter requires project_id")
		}

		var payload models.GenerateNextChapterTaskPayload
		if len(task.Payload) > 0 {
			if err := json.Unmarshal(task.Payload, &payload); err != nil {
				return fmt.Errorf("generate_next_chapter: parse payload: %w", err)
			}
		}
		settingsCtx, generationSettings, settingsLoaded, err := resolveTaskGenerationSettings(
			ctx, db, *task.ProjectID, payload.GenerationSettings,
		)
		if err != nil {
			return fmt.Errorf("generate_next_chapter: %w", err)
		}
		ctx = settingsCtx
		payload.GenerationSettings = generationSettings
		if settingsLoaded {
			raw, err := json.Marshal(payload)
			if err != nil {
				return fmt.Errorf("generate_next_chapter: encode generation settings checkpoint: %w", err)
			}
			if err := taskQueue.CheckpointPayload(ctx, task.ID, raw); err != nil {
				return fmt.Errorf("generate_next_chapter: persist generation settings checkpoint: %w", err)
			}
		}

		nextNum := payload.ResolvedChapterNum
		if nextNum <= 0 {
			var err error
			nextNum, err = chapters.NextChapterNum(ctx, *task.ProjectID)
			if err != nil {
				return fmt.Errorf("generate_next_chapter: get next chapter: %w", err)
			}
			payload.ResolvedChapterNum = nextNum
			raw, err := json.Marshal(payload)
			if err != nil {
				return fmt.Errorf("generate_next_chapter: encode chapter checkpoint: %w", err)
			}
			if err := taskQueue.CheckpointPayload(ctx, task.ID, raw); err != nil {
				return fmt.Errorf("generate_next_chapter: persist chapter checkpoint: %w", err)
			}
		}
		if err := quality.EnsureLongTermReviewBeforeChapter(ctx, *task.ProjectID, nextNum); err != nil {
			return fmt.Errorf("generate_next_chapter: %w", err)
		}

		llmCfg, err := agentRouting.ResolveForAgent(ctx, "writer", *task.ProjectID)
		if err != nil {
			return fmt.Errorf("generate_next_chapter: resolve llm config: %w", err)
		}
		if llmCfg == nil {
			return fmt.Errorf("generate_next_chapter: no writer llm profile configured")
		}
		payload.Request.ChapterNum = nextNum
		sessionID := chapterTaskSessionID("generate_next_chapter", *task.ProjectID, nextNum, task.ID)
		ctx, payload.Request.LLMConfig = attachTaskSession(ctx, llmCfg, sessionID)

		_, _, err = services.TrackChapterPipeline(
			ctx, timings, *task.ProjectID, nextNum, "generate_next_chapter",
			func() (*models.Chapter, *models.QualityReport, error) {
				chapter, report, err := services.GenerateOrResumeChapterWithQualityRetries(
					ctx, chapters, quality, *task.ProjectID, nextNum, payload.Request)
				if err != nil {
					return chapter, report, err
				}
				err = completeSingleChapterAcceptance(
					ctx, *task.ProjectID, chapter, report, autoApprove,
				)
				return chapter, report, err
			},
		)
		return err
	})
}

func completeSingleChapterAcceptance(
	ctx context.Context,
	projectID string,
	chapter *models.Chapter,
	report *models.QualityReport,
	autoApprove func(context.Context, string, *models.Chapter, *models.QualityReport) error,
) error {
	if chapter != nil && chapter.Status == "approved" {
		return autoApprove(ctx, projectID, chapter, report)
	}
	if err := requireSingleChapterQualityPass(chapter, report); err != nil {
		return err
	}
	return autoApprove(ctx, projectID, chapter, report)
}

func completeSingleChapterRegenerationAcceptance(
	ctx context.Context,
	projectID string,
	chapter *models.Chapter,
	report *models.QualityReport,
	autoApprove func(context.Context, string, *models.Chapter, *models.QualityReport) error,
) error {
	if chapter != nil && chapter.Status == "approved" {
		return autoApprove(ctx, projectID, chapter, report)
	}
	if err := requireSingleChapterHardQualityPass(chapter, report); err != nil {
		return err
	}
	return autoApprove(ctx, projectID, chapter, report)
}

func requireSingleChapterQualityPass(chapter *models.Chapter, report *models.QualityReport) error {
	if report == nil {
		return fmt.Errorf("chapter quality review did not return a report")
	}
	if chapter != nil && models.ShortTermQualityReportPassesFinalizationAtRevision(
		report, chapter.Version, chapter.QualityReviewRevision,
	) {
		return nil
	}
	if report.GenerationControl != nil && report.GenerationControl.Paused {
		return services.NonRetryableTaskError(fmt.Errorf("chapter paused after failing the quality gate"))
	}
	return fmt.Errorf("chapter failed the quality gate")
}

func requireSingleChapterHardQualityPass(chapter *models.Chapter, report *models.QualityReport) error {
	if report == nil {
		return fmt.Errorf("chapter quality review did not return a report")
	}
	if chapter != nil && report.Pass {
		kind, finalizable := models.ShortTermQualityReportFinalizationKindAtRevision(
			report, chapter.Version, chapter.QualityReviewRevision,
		)
		if finalizable && kind == models.ShortTermQualityFinalizationHardPass {
			return nil
		}
	}
	if !report.Pass || report.GenerationControl != nil && report.GenerationControl.Paused {
		return services.NonRetryableTaskError(fmt.Errorf(
			"explicit chapter regeneration did not pass the hard quality gate",
		))
	}
	return fmt.Errorf("chapter failed the hard quality gate")
}

func chapterTaskSessionID(taskType, projectID string, chapterNum int, taskID string) string {
	return fmt.Sprintf("%s:%s:chapter-%d:task-%s", taskType, projectID, chapterNum, taskID)
}
