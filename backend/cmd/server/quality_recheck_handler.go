package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/gateway"
	"github.com/novelbuilder/backend/internal/models"
	"github.com/novelbuilder/backend/internal/services"
)

const (
	qualityRecheckPhaseShort = "short_review"
	qualityRecheckPhaseLong  = "long_review"
	qualityRecheckPhaseDone  = "done"
	qualityRecheckIssueLimit = 100
	// A yielded boundary resets the queue attempt counter, so a long audit does
	// not carry transient failures from already completed chapters forever.
	qualityRecheckYieldEvery = 25
	// A provider outage may defer a boundary for a bounded period, but must
	// eventually stop automatic work and leave an actionable task failure.
	qualityRecheckMaxProviderCooldownDeferrals = 6
)

type qualityRecheckProviderCooldownError struct {
	cause     error
	deferrals int
	limit     int
	terminal  bool
}

func (e qualityRecheckProviderCooldownError) Error() string {
	if e.cause == nil {
		return fmt.Sprintf(
			"quality recheck provider cooldown deferral %d/%d",
			e.deferrals, e.limit,
		)
	}
	if e.terminal {
		return fmt.Sprintf(
			"quality recheck provider cooldown limit reached (%d/%d): %v",
			e.deferrals, e.limit, e.cause,
		)
	}
	return fmt.Sprintf(
		"quality recheck provider cooldown deferral %d/%d: %v",
		e.deferrals, e.limit, e.cause,
	)
}

func (e qualityRecheckProviderCooldownError) Unwrap() error { return e.cause }

func (e qualityRecheckProviderCooldownError) RetryDelay() time.Duration {
	var delayed interface{ RetryDelay() time.Duration }
	if e.cause != nil && errors.As(e.cause, &delayed) {
		if delay := delayed.RetryDelay(); delay > 0 {
			return delay
		}
	}
	return time.Minute
}

func (e qualityRecheckProviderCooldownError) PreserveTaskAttempt() bool {
	return !e.terminal
}

func (qualityRecheckProviderCooldownError) ProviderHealthCooldown() bool { return true }
func (qualityRecheckProviderCooldownError) ProviderFailoverExhausted() bool {
	return true
}
func (e qualityRecheckProviderCooldownError) StopAutomaticTaskRetry() bool {
	return e.terminal
}

func deferQualityRecheckProviderCooldown(
	payload *models.QualityRecheckTaskPayload,
	checkpoint func(models.QualityRecheckTaskPayload) error,
	cause error,
	phase string,
) error {
	if payload == nil {
		return cause
	}
	payload.ProviderCooldownDeferrals++
	if checkpoint != nil {
		if err := checkpoint(*payload); err != nil {
			return fmt.Errorf(
				"quality_full_recheck: checkpoint provider cooldown at %s: %w",
				phase, err,
			)
		}
	}
	return qualityRecheckProviderCooldownError{
		cause:     cause,
		deferrals: payload.ProviderCooldownDeferrals,
		limit:     qualityRecheckMaxProviderCooldownDeferrals,
		terminal:  payload.ProviderCooldownDeferrals >= qualityRecheckMaxProviderCooldownDeferrals,
	}
}

type projectQualityRechecker interface {
	QualityReviewTargets(context.Context, string, int, int) ([]services.QualityReviewTarget, error)
	QualityReviewSnapshot(context.Context, string, int) (int, int, error)
	RunFullCheck(context.Context, string) (*models.QualityReport, error)
	InvalidateLongTermReviewsFromChapter(context.Context, string, int) error
	LongTermReviewCheckpointPlan(context.Context, string, int) ([]models.RunNarrativeReviewRequest, error)
	RunLongTermReview(context.Context, string, models.RunNarrativeReviewRequest) (*models.NarrativeReviewReport, error)
}

type projectQualityChapterPreparer interface {
	PrepareChapterForQualityReview(context.Context, string) (*models.Chapter, error)
	RollbackFailedDraftSettlement(context.Context, string, int) error
	RollbackUnreviewedDraftSettlement(context.Context, string, int) error
}

type qualityRecheckChapterFinalizer func(
	context.Context, string, *models.Chapter, *models.QualityReport,
) error

func registerQualityRecheckHandler(
	db *database.DB,
	taskQueue *services.TaskQueueService,
	chapters projectQualityChapterPreparer,
	quality projectQualityRechecker,
	finalizers ...qualityRecheckChapterFinalizer,
) {
	taskQueue.RegisterHandler("quality_full_recheck", func(ctx context.Context, task models.TaskQueueItem) error {
		if task.ProjectID == nil || *task.ProjectID == "" {
			return fmt.Errorf("quality_full_recheck requires project_id")
		}
		var payload models.QualityRecheckTaskPayload
		if err := json.Unmarshal(task.Payload, &payload); err != nil {
			return fmt.Errorf("quality_full_recheck: parse payload: %w", err)
		}
		if payload.Phase == "" {
			payload.Phase = qualityRecheckPhaseShort
		}
		// RetryTask resets attempts to zero. Treat that explicit operator action as
		// a fresh bounded cooldown window while retaining the chapter checkpoint.
		if task.Attempts == 0 &&
			payload.ProviderCooldownDeferrals >= qualityRecheckMaxProviderCooldownDeferrals {
			payload.ProviderCooldownDeferrals = 0
		}
		if err := validateQualityRecheckPayload(payload); err != nil {
			return fmt.Errorf("quality_full_recheck: %w", err)
		}
		settingsCtx, generationSettings, settingsLoaded, err := resolveTaskGenerationSettings(
			ctx, db, *task.ProjectID, payload.GenerationSettings,
		)
		if err != nil {
			return fmt.Errorf("quality_full_recheck: %w", err)
		}
		ctx = settingsCtx
		payload.GenerationSettings = generationSettings
		checkpoint := func(next models.QualityRecheckTaskPayload) error {
			raw, err := json.Marshal(next)
			if err != nil {
				return fmt.Errorf("quality_full_recheck: encode checkpoint: %w", err)
			}
			return taskQueue.CheckpointPayload(ctx, task.ID, raw)
		}
		if settingsLoaded {
			if err := checkpoint(payload); err != nil {
				return fmt.Errorf("quality_full_recheck: checkpoint generation settings: %w", err)
			}
		}
		yieldCheckpoint := func(next models.QualityRecheckTaskPayload) error {
			raw, err := json.Marshal(next)
			if err != nil {
				return fmt.Errorf("quality_full_recheck: encode yield checkpoint: %w", err)
			}
			return taskQueue.CheckpointPayloadAndYield(ctx, task.ID, raw)
		}
		return runProjectQualityRecheckWithYield(
			ctx, *task.ProjectID, payload, chapters, quality, checkpoint,
			yieldCheckpoint, finalizers...,
		)
	})
}

func runProjectQualityRecheck(
	ctx context.Context,
	projectID string,
	payload models.QualityRecheckTaskPayload,
	chapters projectQualityChapterPreparer,
	quality projectQualityRechecker,
	checkpoint func(models.QualityRecheckTaskPayload) error,
	finalizers ...qualityRecheckChapterFinalizer,
) error {
	return runProjectQualityRecheckWithYield(
		ctx, projectID, payload, chapters, quality, checkpoint, nil, finalizers...,
	)
}

func runProjectQualityRecheckWithYield(
	ctx context.Context,
	projectID string,
	payload models.QualityRecheckTaskPayload,
	chapters projectQualityChapterPreparer,
	quality projectQualityRechecker,
	checkpoint func(models.QualityRecheckTaskPayload) error,
	yieldCheckpoint func(models.QualityRecheckTaskPayload) error,
	finalizers ...qualityRecheckChapterFinalizer,
) error {
	if payload.Phase == qualityRecheckPhaseDone {
		return nil
	}
	if payload.Phase == qualityRecheckPhaseShort {
		if payload.ProcessedChapters == 0 {
			if err := quality.InvalidateLongTermReviewsFromChapter(ctx, projectID, 1); err != nil {
				return fmt.Errorf("quality_full_recheck: invalidate old long reviews: %w", err)
			}
		}
		targets, err := quality.QualityReviewTargets(
			ctx, projectID, payload.NextChapter, payload.EndChapter,
		)
		if err != nil {
			return fmt.Errorf("quality_full_recheck: load remaining chapters: %w", err)
		}
		for _, target := range targets {
			if err := ctx.Err(); err != nil {
				return err
			}
			prepared, err := chapters.PrepareChapterForQualityReview(ctx, target.ID)
			if err != nil {
				return fmt.Errorf(
					"quality_full_recheck: prepare chapter %d: %w",
					target.ChapterNum, err,
				)
			}
			report, reviewErr := quality.RunFullCheck(ctx, target.ID)
			if reviewErr != nil {
				if prepared != nil && prepared.Status != "approved" {
					if rollbackErr := chapters.RollbackUnreviewedDraftSettlement(
						ctx, target.ID, prepared.Version,
					); rollbackErr != nil {
						reviewErr = errors.Join(reviewErr, fmt.Errorf(
							"rollback unreviewed chapter %d settlement: %w",
							target.ChapterNum, rollbackErr,
						))
					}
				}
				failure := fmt.Errorf(
					"quality_full_recheck: short review chapter %d: %w",
					target.ChapterNum, reviewErr,
				)
				if gateway.IsProviderHealthCooldown(reviewErr) {
					return deferQualityRecheckProviderCooldown(
						&payload, checkpoint, failure, fmt.Sprintf("short_review/%d", target.ChapterNum),
					)
				}
				if errors.Is(reviewErr, services.ErrQualityReviewIncomplete) &&
					!gateway.IsProviderFailoverExhausted(reviewErr) {
					return services.NonRetryableTaskError(failure)
				}
				return failure
			}
			payload.ProcessedChapters++
			payload.NextChapter = target.ChapterNum + 1
			payload.ProviderCooldownDeferrals = 0
			finalizable := prepared != nil &&
				models.ShortTermQualityReportPassesFinalizationAtRevision(
					report, prepared.Version, prepared.QualityReviewRevision,
				)
			if finalizable && prepared != nil && prepared.Status != "approved" &&
				services.IsDeferredCompletionReviewComment(prepared.ReviewComment) && len(finalizers) > 0 && finalizers[0] != nil {
				if err := finalizers[0](ctx, projectID, prepared, report); err != nil {
					// A previous deferred chapter may have failed its review and
					// intentionally remain needs_recheck. Keep reviewing the generated
					// suffix; a later repair pass can approve it after the prefix is fixed.
					if !errors.Is(err, services.ErrChapterSequenceViolation) {
						return fmt.Errorf(
							"quality_full_recheck: finalize deferred chapter %d: %w",
							target.ChapterNum, err,
						)
					}
				}
			}
			if !finalizable {
				if prepared != nil && prepared.Status != "approved" {
					rollback := chapters.RollbackUnreviewedDraftSettlement
					if report != nil && !report.Pass && models.ShortTermQualityReportReviewedAtRevision(
						report, prepared.Version, prepared.QualityReviewRevision,
					) {
						rollback = chapters.RollbackFailedDraftSettlement
					}
					if err := rollback(ctx, target.ID, prepared.Version); err != nil {
						return fmt.Errorf(
							"quality_full_recheck: rollback failed chapter %d settlement: %w",
							target.ChapterNum, err,
						)
					}
				}
				payload.FailedChapterCount++
				payload.FailedChapters = appendBoundedChapter(
					payload.FailedChapters, target.ChapterNum,
				)
			}
			if err := checkpoint(payload); err != nil {
				return err
			}
			if yieldCheckpoint != nil &&
				payload.ProcessedChapters%qualityRecheckYieldEvery == 0 {
				if err := yieldCheckpoint(payload); err != nil {
					return err
				}
				return nil
			}
		}
		payload.NextChapter = payload.EndChapter + 1
		if payload.ErrorChapterCount > 0 {
			return fmt.Errorf("quality_full_recheck: payload contains unresolved short-review errors")
		}
		if err := ensureQualityRecheckSnapshot(
			ctx, projectID, &payload, quality, checkpoint,
		); err != nil {
			return err
		}

		requests, err := quality.LongTermReviewCheckpointPlan(ctx, projectID, payload.EndChapter)
		if err != nil {
			return fmt.Errorf("quality_full_recheck: build long-review plan: %w", err)
		}
		payload.LongReviewRequests = requests
		payload.LongReviewIndex = 0
		if len(requests) == 0 {
			payload.Phase = qualityRecheckPhaseDone
			payload.LongTermSkippedReason = "no_approved_checkpoints"
			return checkpoint(payload)
		}
		payload.Phase = qualityRecheckPhaseLong
		if err := checkpoint(payload); err != nil {
			return err
		}
	}
	if err := ensureQualityRecheckSnapshot(
		ctx, projectID, &payload, quality, checkpoint,
	); err != nil {
		return err
	}

	for payload.LongReviewIndex < len(payload.LongReviewRequests) {
		if err := ctx.Err(); err != nil {
			return err
		}
		request := payload.LongReviewRequests[payload.LongReviewIndex]
		// A saved report with the same evidence digest is the durable completion
		// marker if the worker exits between persistence and checkpointing.
		request.Force = false
		report, err := quality.RunLongTermReview(ctx, projectID, request)
		if err != nil {
			if gateway.IsProviderHealthCooldown(err) {
				failure := fmt.Errorf(
					"quality_full_recheck: long review %d/%d: %w",
					payload.LongReviewIndex+1, len(payload.LongReviewRequests), err,
				)
				return deferQualityRecheckProviderCooldown(
					&payload, checkpoint, failure, fmt.Sprintf("long_review/%d", payload.LongReviewIndex+1),
				)
			}
			return fmt.Errorf(
				"quality_full_recheck: long review %d/%d: %w",
				payload.LongReviewIndex+1, len(payload.LongReviewRequests), err,
			)
		}
		if report == nil || !report.Passed {
			payload.FailedLongReviewCount++
			payload.FailedLongReviews = appendBoundedReview(
				payload.FailedLongReviews,
				fmt.Sprintf("%s:%d", request.Scope, request.ChapterEnd),
			)
		}
		payload.LongReviewIndex++
		payload.ProviderCooldownDeferrals = 0
		if err := checkpoint(payload); err != nil {
			return err
		}
		if yieldCheckpoint != nil {
			if err := yieldCheckpoint(payload); err != nil {
				return err
			}
			return nil
		}
	}
	if err := ensureQualityRecheckSnapshot(
		ctx, projectID, &payload, quality, checkpoint,
	); err != nil {
		return err
	}
	payload.Phase = qualityRecheckPhaseDone
	payload.LongTermRefreshed = true
	payload.LongTermSkippedReason = ""
	return checkpoint(payload)
}

func ensureQualityRecheckSnapshot(
	ctx context.Context,
	projectID string,
	payload *models.QualityRecheckTaskPayload,
	quality projectQualityRechecker,
	checkpoint func(models.QualityRecheckTaskPayload) error,
) error {
	total, reviewed, err := quality.QualityReviewSnapshot(ctx, projectID, payload.EndChapter)
	if err != nil {
		return fmt.Errorf("quality_full_recheck: verify short-review snapshot: %w", err)
	}
	if total == payload.TotalChapters && reviewed == total {
		return nil
	}
	if total <= 0 {
		return fmt.Errorf("quality_full_recheck: all reviewable chapters were removed during review")
	}
	payload.Phase = qualityRecheckPhaseShort
	payload.NextChapter = 1
	payload.TotalChapters = total
	payload.ProcessedChapters = 0
	payload.FailedChapterCount = 0
	payload.FailedChapters = nil
	payload.ErrorChapterCount = 0
	payload.ErrorChapters = nil
	payload.ProviderCooldownDeferrals = 0
	payload.LongReviewRequests = nil
	payload.LongReviewIndex = 0
	payload.FailedLongReviewCount = 0
	payload.FailedLongReviews = nil
	payload.LongTermRefreshed = false
	payload.LongTermSkippedReason = ""
	if err := checkpoint(*payload); err != nil {
		return err
	}
	return fmt.Errorf("quality_full_recheck: %w; restarting short layer (%d/%d reports current)",
		services.ErrQualityReviewEvidenceChanged, reviewed, total)
}

func appendBoundedChapter(chapters []int, chapterNum int) []int {
	if len(chapters) >= qualityRecheckIssueLimit {
		return chapters
	}
	return append(chapters, chapterNum)
}

func appendBoundedReview(reviews []string, checkpoint string) []string {
	if len(reviews) >= qualityRecheckIssueLimit {
		return reviews
	}
	return append(reviews, checkpoint)
}

func validateQualityRecheckPayload(payload models.QualityRecheckTaskPayload) error {
	if payload.EndChapter <= 0 || payload.NextChapter <= 0 || payload.NextChapter > payload.EndChapter+1 {
		return fmt.Errorf("invalid chapter bounds or checkpoint")
	}
	if payload.ProviderCooldownDeferrals < 0 ||
		payload.ProviderCooldownDeferrals > qualityRecheckMaxProviderCooldownDeferrals {
		return fmt.Errorf("invalid provider cooldown deferral count")
	}
	if payload.TotalChapters <= 0 || payload.ProcessedChapters < 0 ||
		payload.ProcessedChapters > payload.TotalChapters {
		return fmt.Errorf("invalid short-review progress")
	}
	if payload.FailedChapterCount < len(payload.FailedChapters) ||
		payload.ErrorChapterCount < len(payload.ErrorChapters) ||
		len(payload.FailedChapters) > qualityRecheckIssueLimit ||
		len(payload.ErrorChapters) > qualityRecheckIssueLimit ||
		payload.FailedChapterCount+payload.ErrorChapterCount > payload.ProcessedChapters {
		return fmt.Errorf("invalid short-review result counts")
	}
	if payload.LongReviewIndex < 0 || payload.LongReviewIndex > len(payload.LongReviewRequests) {
		return fmt.Errorf("invalid long-review progress")
	}
	if payload.FailedLongReviewCount < len(payload.FailedLongReviews) ||
		len(payload.FailedLongReviews) > qualityRecheckIssueLimit ||
		payload.FailedLongReviewCount > payload.LongReviewIndex {
		return fmt.Errorf("invalid failed long-review progress")
	}
	switch payload.Phase {
	case qualityRecheckPhaseShort:
		if payload.LongReviewIndex != 0 || len(payload.LongReviewRequests) != 0 {
			return fmt.Errorf("short-review phase contains long-review progress")
		}
	case qualityRecheckPhaseLong, qualityRecheckPhaseDone:
	case "":
		return fmt.Errorf("missing review phase")
	default:
		return fmt.Errorf("invalid review phase %q", payload.Phase)
	}
	for _, request := range payload.LongReviewRequests {
		if request.ChapterEnd <= 0 || request.ChapterEnd > payload.EndChapter ||
			(request.Scope != "global" && request.Scope != "volume") ||
			(request.Scope == "volume" && request.VolumeID == "") {
			return fmt.Errorf("invalid long-review request")
		}
	}
	return nil
}
