package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
	"github.com/novelbuilder/backend/internal/services"
)

type chapterAutoApprover func(context.Context, string, *models.Chapter, *models.QualityReport) error

type priorChapterRecoveryMode string

const (
	priorChapterResumeApproval priorChapterRecoveryMode = "resume_approval"
	priorChapterResumeReview   priorChapterRecoveryMode = "resume_review"
	priorChapterRegenerate     priorChapterRecoveryMode = "regenerate"
	priorChapterFinalize       priorChapterRecoveryMode = "finalize"

	chapterBatchVolumeCleanupPhaseRewrite = "rewrite"
	chapterBatchVolumeCleanupPhasePaused  = "paused"
	chapterBatchVolumeCleanupPhaseDone    = "done"
)

type chapterBatchRecoveryStage string

const (
	chapterBatchRecoverVolumeCleanup chapterBatchRecoveryStage = "resume_volume_cleanup"
	chapterBatchRecoverChapters      chapterBatchRecoveryStage = "resume_chapters"
)

// planChapterBatchRecovery keeps a persisted volume-end cleanup ahead of the
// ordinary chapter recovery scan. Cleanup can deliberately invalidate the
// quality and settlement state of earlier chapters while it rebuilds them. If
// that checkpoint is ignored, those invalidated rows look like interrupted
// drafts and the batch incorrectly regenerates already approved prose.
func planChapterBatchRecovery(payload models.ChapterBatchGenerateTaskPayload) chapterBatchRecoveryStage {
	if payload.VolumeCleanup != nil &&
		strings.TrimSpace(payload.VolumeCleanup.Phase) != chapterBatchVolumeCleanupPhaseDone {
		return chapterBatchRecoverVolumeCleanup
	}
	return chapterBatchRecoverChapters
}

// planPriorChapterRecovery is deliberately pure so resume decisions remain
// testable without invoking a model. A persisted body without a current short
// report is only reviewed; a body with a current failed report is rewritten.
func planPriorChapterRecovery(
	state services.ChapterGenerationState,
) priorChapterRecoveryMode {
	if state.Status == "approved" && state.PostProcessStatus != "completed" {
		return priorChapterFinalize
	}
	if state.CanResumeApproval() {
		return priorChapterResumeApproval
	}
	if state.CanResumeQualityCheck() {
		return priorChapterResumeReview
	}
	return priorChapterRegenerate
}

func registerChapterBatchHandler(
	db *database.DB,
	taskQueue *services.TaskQueueService,
	chapters *services.ChapterService,
	quality *services.QualityService,
	timings *services.OperationTimingService,
	routing *services.AgentRoutingService,
	autoApprove chapterAutoApprover,
) {
	taskQueue.RegisterHandler("chapter_batch_generate", func(ctx context.Context, task models.TaskQueueItem) error {
		if task.ProjectID == nil || *task.ProjectID == "" {
			return fmt.Errorf("chapter_batch_generate requires project_id")
		}
		projectID := *task.ProjectID
		var payload models.ChapterBatchGenerateTaskPayload
		if err := json.Unmarshal(task.Payload, &payload); err != nil {
			return fmt.Errorf("chapter_batch_generate: parse payload: %w", err)
		}
		if payload.NextChapter == 0 {
			payload.NextChapter = payload.StartChapter
		}
		if payload.StartChapter <= 0 || payload.EndChapter < payload.StartChapter ||
			payload.EndChapter-payload.StartChapter+1 > 10_000 ||
			payload.NextChapter < payload.StartChapter || payload.NextChapter > payload.EndChapter+1 ||
			payload.TargetWords < 0 || payload.TargetWords > 100_000_000 {
			return fmt.Errorf("chapter_batch_generate: invalid chapter range or checkpoint")
		}
		if len([]rune(payload.ContextHint)) > 10_000 {
			return fmt.Errorf("chapter_batch_generate: context_hint exceeds 10000 characters")
		}
		for key, hint := range payload.OutlineHints {
			chapterNum, err := strconv.Atoi(key)
			if err != nil || chapterNum < payload.StartChapter || chapterNum > payload.EndChapter {
				return fmt.Errorf("chapter_batch_generate: outline hint references chapter %q outside the batch", key)
			}
			if err := services.ValidateGenerateChapterRequest(models.GenerateChapterRequest{
				ChapterNum:      chapterNum,
				ChapterWordsMin: payload.ChapterWordsMin,
				ChapterWordsMax: payload.ChapterWordsMax,
				ContextHint:     mergeBatchContextHints(hint, payload.ContextHint),
			}); err != nil {
				return fmt.Errorf("chapter_batch_generate: invalid chapter %d request: %w", chapterNum, err)
			}
		}
		settingsCtx, generationSettings, settingsLoaded, err := resolveTaskGenerationSettings(
			ctx, db, projectID, payload.GenerationSettings,
		)
		if err != nil {
			return fmt.Errorf("chapter_batch_generate: %w", err)
		}
		ctx = settingsCtx
		payload.GenerationSettings = generationSettings
		if settingsLoaded {
			if err := checkpointChapterBatch(ctx, taskQueue, task.ID, payload); err != nil {
				return fmt.Errorf("chapter_batch_generate: checkpoint generation settings: %w", err)
			}
		}
		if payload.CompletionPriority {
			payload.VolumeCleanup = nil
			if err := chapters.AcceptChapterPrefixForCompletionPriority(
				ctx, projectID, payload.NextChapter-1,
			); err != nil {
				return fmt.Errorf("chapter_batch_generate: preserve existing chapter prefix: %w", err)
			}
		}
		// Volume-end cleanup owns the temporary needs_recheck state it creates for
		// changed chapters and their downstream dependants. Resume that durable
		// checkpoint before scanning earlier chapters, otherwise its invalidated
		// rows would be mistaken for lost drafts and regenerated from chapter one.
		if !payload.CompletionPriority && planChapterBatchRecovery(payload) == chapterBatchRecoverVolumeCleanup {
			if err := resumeChapterBatchVolumeCleanup(
				ctx, task.ID, projectID, &payload,
				func() error { return checkpointChapterBatch(ctx, taskQueue, task.ID, payload) },
				chapters, quality, timings,
			); err != nil {
				if pauseErr := pauseChapterBatchForQuality(ctx, taskQueue, task.ID, err); pauseErr != nil {
					return pauseErr
				}
				return fmt.Errorf("chapter_batch_generate: resume volume-end cleanup: %w", err)
			}
		}

		// A worker can crash after checkpointing the final chapter but before
		// returning. Re-open that chapter when an old checkpoint is short rather
		// than treating next=end+1 as proof that the target was reached.
		if payload.NextChapter > payload.EndChapter {
			targetErr := chapters.EnsureTargetWordCount(ctx, projectID, payload.TargetWords)
			if targetErr == nil {
				return nil
			}
			if !errors.Is(targetErr, services.ErrTargetWordCountNotReached) {
				return fmt.Errorf("chapter_batch_generate: verify completed target: %w", targetErr)
			}
			payload.NextChapter = payload.EndChapter
		}

		llmCfg, err := routing.ResolveForAgent(ctx, "writer", projectID)
		if err != nil {
			return fmt.Errorf("chapter_batch_generate: resolve llm config: %w", err)
		}
		if llmCfg == nil {
			return fmt.Errorf("chapter_batch_generate: no writer llm profile configured")
		}
		if !payload.CompletionPriority {
			if _, err := chapters.InvalidateOutdatedQualityPolicy(
				ctx, projectID, payload.EndChapter,
			); err != nil {
				return fmt.Errorf("chapter_batch_generate: invalidate outdated quality policy: %w", err)
			}
		}
		if !payload.CompletionPriority && payload.NextChapter > 1 {
			priorStates, stateErr := chapters.GenerationStatesInRange(
				ctx, projectID, 1, payload.NextChapter-1,
			)
			if stateErr != nil {
				return fmt.Errorf("chapter_batch_generate: inspect prior chapter states: %w", stateErr)
			}
			for incompleteChapter := 1; incompleteChapter < payload.NextChapter; incompleteChapter++ {
				state, exists := priorStates[incompleteChapter]
				if !exists || state.BatchComplete() {
					continue
				}
				mode := planPriorChapterRecovery(state)
				incompleteReq := chapterBatchRewriteRequest(payload, incompleteChapter, llmCfg)
				sessionID := fmt.Sprintf("chapter_batch_generate:%s:chapter-%d:task-%s", projectID, incompleteChapter, task.ID)
				incompleteCtx, chapterCfg := attachTaskSession(ctx, llmCfg, sessionID)
				incompleteReq.LLMConfig = chapterCfg

				var restored *models.Chapter
				var report *models.QualityReport
				switch mode {
				case priorChapterResumeApproval:
					restored, stateErr = chapters.Get(incompleteCtx, state.ChapterID)
					if stateErr == nil && restored != nil {
						report = &models.QualityReport{}
						stateErr = json.Unmarshal(restored.QualityReport, report)
					}
				case priorChapterFinalize:
					if stateErr = chapters.FinalizeChapter(incompleteCtx, state.ChapterID); stateErr != nil {
						return fmt.Errorf("chapter_batch_generate: finalize restored prior chapter %d: %w", incompleteChapter, stateErr)
					}
					restored, stateErr = chapters.Get(incompleteCtx, state.ChapterID)
					if stateErr != nil {
						return fmt.Errorf("chapter_batch_generate: reload finalized prior chapter %d: %w", incompleteChapter, stateErr)
					}
				case priorChapterResumeReview:
					restored, report, stateErr = services.ReviewExistingChapterWithQualityRetries(
						incompleteCtx, chapters, quality, state.ChapterID, incompleteReq,
					)
				case priorChapterRegenerate:
					restored, report, stateErr = services.ResumeRegenerateChapterWithQualityRetries(
						incompleteCtx, chapters, quality, state.ChapterID, incompleteReq,
					)
				default:
					stateErr = fmt.Errorf("unsupported recovery mode %q", mode)
				}
				if stateErr != nil {
					return fmt.Errorf("chapter_batch_generate: restore prior chapter %d: %w", incompleteChapter, stateErr)
				}
				if mode != priorChapterFinalize &&
					(restored == nil || !models.ShortTermQualityReportPassesFinalizationAtRevision(
						report, restored.Version, restored.QualityReviewRevision,
					)) {
					return services.NonRetryableTaskError(fmt.Errorf(
						"chapter_batch_generate: prior chapter %d still fails short-term quality gate", incompleteChapter,
					))
				}
				if mode != priorChapterFinalize {
					if err := autoApprove(incompleteCtx, projectID, restored, report); err != nil {
						return fmt.Errorf("chapter_batch_generate: approve restored prior chapter %d: %w", incompleteChapter, err)
					}
				}
				if err := completeChapterReviewCheckpoint(
					incompleteCtx, task.ID, projectID, restored, &payload,
					func() error { return checkpointChapterBatch(ctx, taskQueue, task.ID, payload) },
					chapters, quality, timings,
				); err != nil {
					if pauseErr := pauseChapterBatchForQuality(ctx, taskQueue, task.ID, err); pauseErr != nil {
						return pauseErr
					}
					return fmt.Errorf("chapter_batch_generate: close restored prior chapter %d: %w", incompleteChapter, err)
				}
				if payload.NextChapter <= payload.EndChapter {
					return yieldChapterBatchCheckpoint(ctx, taskQueue, task.ID, payload)
				}
			}
		}
		states, err := chapters.GenerationStatesInRange(ctx, projectID, payload.NextChapter, payload.EndChapter)
		if err != nil {
			return fmt.Errorf("chapter_batch_generate: load resume state: %w", err)
		}
		currentWords := 0
		if payload.TargetWords > 0 {
			if err := db.QueryRow(ctx,
				`SELECT COALESCE(SUM(word_count), 0) FROM chapters
					 WHERE project_id=$1 AND chapter_num<$2
					   AND status='approved' AND post_process_status='completed'`,
				projectID, payload.NextChapter).Scan(&currentWords); err != nil {
				return fmt.Errorf("chapter_batch_generate: load completed word count: %w", err)
			}
		}

		for chapterNum := payload.NextChapter; chapterNum <= payload.EndChapter; chapterNum++ {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !payload.CompletionPriority {
				if err := quality.EnsureLongTermReviewBeforeChapter(ctx, projectID, chapterNum); err != nil {
					if pauseErr := pauseChapterBatchForQuality(ctx, taskQueue, task.ID, err); pauseErr != nil {
						return pauseErr
					}
					return fmt.Errorf("chapter_batch_generate: long-term gate before chapter %d: %w", chapterNum, err)
				}
			}
			if payload.TargetWords > 0 && currentWords >= payload.TargetWords && !payload.CompletePlan {
				payload.NextChapter = payload.EndChapter + 1
				if err := checkpointChapterBatch(ctx, taskQueue, task.ID, payload); err != nil {
					return err
				}
				break
			}

			state, exists := states[chapterNum]
			finalChapterIsShort := payload.TargetWords > 0 && chapterNum == payload.EndChapter &&
				currentWords+state.WordCount < payload.TargetWords
			// Revalidate the repaired chapter after dequeue. A deletion, an
			// invalidated review or a target shortfall must never fall through
			// to generation on a retry of an exhausted quality cycle.
			if payload.RequireApprovedChapter == chapterNum && (!state.BatchComplete() || finalChapterIsShort) {
				return services.ChapterApprovalRequired(chapterNum)
			}
			if exists && state.Status == "approved" && state.PostProcessStatus != "completed" {
				chapterCtx := ctx
				if llmCfg != nil {
					sessionID := fmt.Sprintf("chapter_batch_generate:%s:chapter-%d:task-%s", projectID, chapterNum, task.ID)
					chapterCtx, _ = attachTaskSession(ctx, llmCfg, sessionID)
				}
				if err := chapters.FinalizeChapter(chapterCtx, state.ChapterID); err != nil {
					return fmt.Errorf("chapter_batch_generate: finalize chapter %d: %w", chapterNum, err)
				}
				refreshed, err := chapters.Get(chapterCtx, state.ChapterID)
				if err != nil || refreshed == nil {
					if err == nil {
						err = database.ErrNoRows
					}
					return fmt.Errorf("chapter_batch_generate: reload finalized chapter %d: %w", chapterNum, err)
				}
				state.Status = refreshed.Status
				state.PostProcessStatus = "completed"
				state.WordCount = refreshed.WordCount
			}
			if exists && (state.BatchComplete() || (payload.CompletionPriority && state.WordCount > 0)) && !finalChapterIsShort {
				chapterCtx := ctx
				chapterCfg := llmCfg
				if llmCfg != nil {
					sessionID := fmt.Sprintf("chapter_batch_generate:%s:chapter-%d:task-%s", projectID, chapterNum, task.ID)
					chapterCtx, chapterCfg = attachTaskSession(ctx, llmCfg, sessionID)
				}
				restored := &models.Chapter{
					ID: state.ChapterID, ProjectID: projectID, ChapterNum: chapterNum,
					Status: state.Status, WordCount: state.WordCount,
				}
				restoredReq := models.GenerateChapterRequest{
					ChapterNum: chapterNum, ChapterWordsMin: payload.ChapterWordsMin,
					ChapterWordsMax: payload.ChapterWordsMax,
					ContextHint:     mergeBatchContextHints(payload.OutlineHints[strconv.Itoa(chapterNum)], payload.ContextHint), LLMConfig: chapterCfg,
				}
				if payload.TargetWords > 0 && payload.CompletePlan {
					restoredReq.ChapterWordsMin, restoredReq.ChapterWordsMax, err = services.PlannedChapterWordRange(
						payload.TargetWords, currentWords, chapterNum, payload.EndChapter,
						payload.ChapterWordsMin, payload.ChapterWordsMax,
					)
					if err != nil {
						return fmt.Errorf("chapter_batch_generate: restore chapter %d word range: %w", chapterNum, err)
					}
				}
				if payload.CompletionPriority {
					restored, err = chapters.AcceptChapterForCompletionPriority(chapterCtx, restored.ID)
				} else {
					err = completeChapterReviewCheckpoint(
						chapterCtx, task.ID, projectID, restored, &payload,
						func() error { return checkpointChapterBatch(ctx, taskQueue, task.ID, payload) },
						chapters, quality, timings,
					)
				}
				if err != nil {
					return fmt.Errorf("chapter_batch_generate: restore checkpoint at chapter %d: %w", chapterNum, err)
				}
				if payload.TargetWords > 0 {
					currentWords += restored.WordCount
				}
				payload.NextChapter = chapterNum + 1
				if payload.NextChapter <= payload.EndChapter {
					return yieldChapterBatchCheckpoint(ctx, taskQueue, task.ID, payload)
				}
				if err := checkpointChapterBatch(ctx, taskQueue, task.ID, payload); err != nil {
					return err
				}
				continue
			}

			req := models.GenerateChapterRequest{
				ChapterNum:      chapterNum,
				ChapterWordsMin: payload.ChapterWordsMin,
				ChapterWordsMax: payload.ChapterWordsMax,
				ContextHint:     mergeBatchContextHints(payload.OutlineHints[strconv.Itoa(chapterNum)], payload.ContextHint),
			}
			if payload.TargetWords > 0 {
				if chapterNum == payload.EndChapter && payload.TargetWords-currentWords > 20_000 {
					return fmt.Errorf("chapter_batch_generate: %w: final chapter would require more than 20000 characters", services.ErrTargetExceedsPlannedCapacity)
				}
				if payload.CompletePlan {
					req.ChapterWordsMin, req.ChapterWordsMax, err = services.PlannedChapterWordRange(
						payload.TargetWords, currentWords, chapterNum, payload.EndChapter,
						payload.ChapterWordsMin, payload.ChapterWordsMax,
					)
					if err != nil {
						return fmt.Errorf("chapter_batch_generate: chapter %d: %w", chapterNum, err)
					}
				} else {
					req.ChapterWordsMin, req.ChapterWordsMax, _ = services.TargetChapterWordRangeForPlan(
						payload.TargetWords, currentWords, chapterNum, payload.EndChapter, false)
				}
			}
			if err := services.ValidateGenerateChapterRequest(req); err != nil {
				return fmt.Errorf("chapter_batch_generate: invalid chapter %d request: %w", chapterNum, err)
			}
			sessionID := fmt.Sprintf("chapter_batch_generate:%s:chapter-%d:task-%s", projectID, chapterNum, task.ID)
			chapterCtx, chapterCfg := attachTaskSession(ctx, llmCfg, sessionID)
			req.LLMConfig = chapterCfg
			timer := timings.Start(chapterCtx, services.OperationTimingStart{
				ProjectID: projectID, ChapterNum: chapterNum,
				ChapterStart: chapterNum, ChapterEnd: chapterNum,
				Operation: services.OperationChapterPipeline,
				Metadata:  map[string]interface{}{"entrypoint": "chapter_batch_generate"},
			})

			var chapter *models.Chapter
			var report *models.QualityReport
			chapter, report, err = func() (*models.Chapter, *models.QualityReport, error) {
				if payload.CompletionPriority {
					if exists {
						chapter, err = chapters.Get(chapterCtx, state.ChapterID)
					} else {
						chapter, err = chapters.GenerateForCompletionPriority(
							chapterCtx, projectID, chapterNum, req,
						)
					}
					if err != nil || chapter == nil {
						return chapter, nil, err
					}
					chapter, err = chapters.AcceptChapterForCompletionPriority(chapterCtx, chapter.ID)
					return chapter, nil, err
				}
				if exists && state.CanResumeApproval() && !finalChapterIsShort {
					chapter, err = chapters.Get(chapterCtx, state.ChapterID)
					if err == nil && chapter != nil {
						report = &models.QualityReport{}
						err = json.Unmarshal(chapter.QualityReport, report)
					}
				} else if exists && state.CanResumeQualityCheck() && !finalChapterIsShort {
					chapter, report, err = services.ReviewExistingChapterWithQualityRetries(
						chapterCtx, chapters, quality, state.ChapterID, req)
				} else if exists {
					chapter, report, err = services.ResumeRegenerateChapterWithQualityRetries(
						chapterCtx, chapters, quality, state.ChapterID, req)
				} else {
					chapter, report, err = services.GenerateChapterWithQualityRetries(
						chapterCtx, chapters, quality, projectID, chapterNum, req)
				}
				if err != nil {
					return chapter, report, err
				}
				if chapter == nil || !models.ShortTermQualityReportPassesFinalizationAtRevision(
					report, chapter.Version, chapter.QualityReviewRevision,
				) {
					return chapter, report, services.NonRetryableTaskError(
						fmt.Errorf("chapter paused after failing the quality gate"),
					)
				}
				if err := autoApprove(chapterCtx, projectID, chapter, report); err != nil {
					return chapter, report, fmt.Errorf("approve chapter: %w", err)
				}
				err = completeChapterReviewCheckpoint(
					chapterCtx, task.ID, projectID, chapter, &payload,
					func() error { return checkpointChapterBatch(ctx, taskQueue, task.ID, payload) },
					chapters, quality, timings,
				)
				return chapter, report, err
			}()
			if err != nil {
				if pauseErr := pauseChapterBatchForQuality(ctx, taskQueue, task.ID, err); pauseErr != nil {
					return pauseErr
				}
				chapterID, volumeID, wordCount := "", "", 0
				if chapter != nil {
					chapterID, wordCount = chapter.ID, chapter.WordCount
					if chapter.VolumeID != nil {
						volumeID = *chapter.VolumeID
					}
				}
				timer.Finish(chapterCtx, services.OperationTimingFinish{
					Status: services.OperationTimingStatus(err), ChapterID: chapterID, VolumeID: volumeID, WordCount: wordCount,
					ErrorMessage: err.Error(),
				})
				return fmt.Errorf("chapter_batch_generate: chapter %d: %w", chapterNum, err)
			}
			recountedWords := false
			if volumeCleanupCompletedAtChapter(payload.VolumeCleanup, chapterNum) {
				chapter, err = chapters.Get(chapterCtx, chapter.ID)
				if err != nil || chapter == nil {
					if err == nil {
						err = database.ErrNoRows
					}
					return fmt.Errorf("chapter_batch_generate: reload volume-end chapter %d after cleanup: %w", chapterNum, err)
				}
				if payload.TargetWords > 0 {
					if err := db.QueryRow(ctx,
						`SELECT COALESCE(SUM(word_count),0) FROM chapters
						 WHERE project_id=$1 AND chapter_num<=$2
						   AND status='approved' AND post_process_status='completed'`,
						projectID, chapterNum,
					).Scan(&currentWords); err != nil {
						return fmt.Errorf("chapter_batch_generate: recount words after volume %d cleanup: %w",
							payload.VolumeCleanup.ChapterEnd, err)
					}
					recountedWords = true
				}
			}
			volumeID := ""
			if chapter.VolumeID != nil {
				volumeID = *chapter.VolumeID
			}
			timer.Finish(chapterCtx, services.OperationTimingFinish{
				Status: "completed", ChapterID: chapter.ID, VolumeID: volumeID,
				WordCount: chapter.WordCount,
			})
			if payload.TargetWords > 0 && !recountedWords {
				currentWords += chapter.WordCount
			}

			payload.NextChapter = chapterNum + 1
			if payload.NextChapter <= payload.EndChapter {
				return yieldChapterBatchCheckpoint(ctx, taskQueue, task.ID, payload)
			}
			if err := checkpointChapterBatch(ctx, taskQueue, task.ID, payload); err != nil {
				return err
			}
		}
		if err := chapters.EnsureTargetWordCount(ctx, projectID, payload.TargetWords); err != nil {
			return fmt.Errorf("chapter_batch_generate: %w", err)
		}
		if err := chapters.CompleteGenerationWorkflowIfReady(ctx, projectID); err != nil {
			return fmt.Errorf("chapter_batch_generate: complete workflow: %w", err)
		}
		return nil
	})
}

func volumeCleanupCompletedAtChapter(cleanup *models.VolumeAICleanupTaskPayload, chapterNum int) bool {
	return cleanup != nil && strings.TrimSpace(cleanup.Phase) == "done" && cleanup.ChapterEnd == chapterNum
}

func completeChapterReviewCheckpoint(
	ctx context.Context,
	taskID string,
	projectID string,
	chapter *models.Chapter,
	payload *models.ChapterBatchGenerateTaskPayload,
	checkpoint func() error,
	chapters *services.ChapterService,
	quality *services.QualityService,
	timings *services.OperationTimingService,
) error {
	if chapter == nil || payload == nil {
		return fmt.Errorf("chapter and batch payload are required")
	}
	prepared, due, err := quality.PrepareVolumeAICleanupAfterChapter(ctx, projectID, chapter.ID)
	if err != nil {
		return fmt.Errorf("inspect volume-end cleanup: %w", err)
	}
	if prepared.VolumeID != "" {
		if payload.VolumeCleanup != nil && payload.VolumeCleanup.VolumeID != prepared.VolumeID {
			if payload.VolumeCleanup.Phase != "done" {
				return fmt.Errorf(
					"volume cleanup checkpoint changed from %s to %s before completion",
					payload.VolumeCleanup.VolumeID, prepared.VolumeID,
				)
			}
			payload.VolumeCleanup = nil
		}
		if payload.VolumeCleanup == nil {
			if !due {
				return nil
			}
			payload.VolumeCleanup = &prepared
			if checkpoint != nil {
				if err := checkpoint(); err != nil {
					return err
				}
			}
		}
		return resumeChapterBatchVolumeCleanup(
			ctx, taskID, projectID, payload, checkpoint, chapters, quality, timings,
		)
	}
	reports, err := quality.RunLongTermReviewsAfterChapter(ctx, chapter.ID)
	if err != nil {
		return fmt.Errorf("run long-term review: %w", err)
	}
	return services.RequireNarrativeReviewsPassed(reports)
}

// resumeChapterBatchVolumeCleanup resumes a cleanup owned by the same batch
// task. It deliberately does not inspect or generate chapters: cleanup has its
// own rewrite, rebuild, and long-review checkpoints and must finish those
// phases before the ordinary batch recovery logic observes chapter state.
func resumeChapterBatchVolumeCleanup(
	ctx context.Context,
	taskID, projectID string,
	payload *models.ChapterBatchGenerateTaskPayload,
	checkpoint func() error,
	chapters *services.ChapterService,
	quality *services.QualityService,
	timings *services.OperationTimingService,
) error {
	if payload == nil || payload.VolumeCleanup == nil {
		return nil
	}
	cleanup := *payload.VolumeCleanup
	cleanup.Phase = strings.TrimSpace(cleanup.Phase)
	if cleanup.Phase == "" {
		// Older checkpoints predate an explicit phase. Their counters describe
		// rewrite progress, which is the safe conservative restart point.
		cleanup.Phase = chapterBatchVolumeCleanupPhaseRewrite
	}
	if cleanup.Phase == chapterBatchVolumeCleanupPhaseDone {
		payload.VolumeCleanup = &cleanup
		return nil
	}
	if cleanup.Phase == chapterBatchVolumeCleanupPhasePaused {
		return fmt.Errorf("%w: %s", services.ErrVolumeAICleanupPaused, cleanup.PauseReason)
	}

	updated, err := services.TrackVolumeCleanup(
		ctx, timings, projectID, cleanup,
		func() (models.VolumeAICleanupTaskPayload, error) {
			return quality.RunVolumeAICleanup(
				ctx, taskID, projectID, cleanup, chapters,
				func(next models.VolumeAICleanupTaskPayload) error {
					payload.VolumeCleanup = &next
					if checkpoint == nil {
						return nil
					}
					return checkpoint()
				},
			)
		},
	)
	payload.VolumeCleanup = &updated
	return err
}

func pauseChapterBatchForQuality(
	ctx context.Context,
	taskQueue *services.TaskQueueService,
	taskID string,
	cause error,
) error {
	if cause == nil || (!errors.Is(cause, services.ErrVolumeAICleanupPaused) &&
		!errors.Is(cause, services.ErrNarrativeReviewFailed) &&
		!errors.Is(cause, services.ErrVolumeAICleanupRequired)) {
		return nil
	}
	pauseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := taskQueue.Pause(pauseCtx, taskID); err != nil {
		return errors.Join(cause, fmt.Errorf("pause chapter batch after quality conflict: %w", err))
	}
	return nil
}

func chapterBatchRewriteRequest(
	payload models.ChapterBatchGenerateTaskPayload,
	chapterNum int,
	llmCfg map[string]interface{},
) models.GenerateChapterRequest {
	hint := mergeBatchContextHints(payload.OutlineHints[strconv.Itoa(chapterNum)], payload.ContextHint)
	return models.GenerateChapterRequest{
		ChapterNum: chapterNum, ChapterWordsMin: payload.ChapterWordsMin,
		ChapterWordsMax: payload.ChapterWordsMax, ContextHint: hint, LLMConfig: llmCfg,
	}
}

func mergeBatchContextHints(chapterHint, batchHint string) string {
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

func checkpointChapterBatch(
	ctx context.Context,
	taskQueue *services.TaskQueueService,
	taskID string,
	payload models.ChapterBatchGenerateTaskPayload,
) error {
	checkpoint, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("chapter_batch_generate: encode checkpoint: %w", err)
	}
	return taskQueue.CheckpointPayload(ctx, taskID, checkpoint)
}

func yieldChapterBatchCheckpoint(
	ctx context.Context,
	taskQueue *services.TaskQueueService,
	taskID string,
	payload models.ChapterBatchGenerateTaskPayload,
) error {
	checkpoint, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("chapter_batch_generate: encode yield checkpoint: %w", err)
	}
	return taskQueue.CheckpointPayloadAndYield(ctx, taskID, checkpoint)
}
