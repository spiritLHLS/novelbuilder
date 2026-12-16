package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
	"github.com/novelbuilder/backend/internal/workflow"
)

const (
	volumeAICleanupPhaseRewrite    = "rewrite"
	volumeAICleanupPhaseRebuild    = "rebuild"
	volumeAICleanupPhaseLongReview = "long_review"
	volumeAICleanupPhasePaused     = "paused"
	volumeAICleanupPhaseDone       = "done"
	volumeAICleanupModelAttempts   = 3
)

var (
	ErrInvalidVolumeAICleanupRequest  = errors.New("invalid volume AI cleanup request")
	ErrVolumeAICleanupPaused          = errors.New("volume AI cleanup paused")
	ErrVolumeAICleanupEvidenceChanged = errors.New("volume AI cleanup evidence changed")
)

type VolumeAICleanupCheckpoint func(models.VolumeAICleanupTaskPayload) error

// Range-only membership is a fallback for older imports. A later assignment
// to another volume always takes precedence, including when resuming a task.
const volumeCleanupChapterJoin = `chapter.project_id=volume.project_id
		   AND chapter.chapter_num BETWEEN volume.chapter_start AND volume.chapter_end
		   AND (chapter.volume_id IS NULL OR chapter.volume_id=volume.id)`

func (s *QualityService) PrepareVolumeAICleanup(
	ctx context.Context,
	projectID, volumeID string,
	force bool,
) (models.VolumeAICleanupTaskPayload, error) {
	projectID = strings.TrimSpace(projectID)
	volumeID = strings.TrimSpace(volumeID)
	if projectID == "" {
		return models.VolumeAICleanupTaskPayload{}, fmt.Errorf("%w: project id is required", ErrInvalidVolumeAICleanupRequest)
	}
	if volumeID == "" {
		if err := s.db.QueryRow(ctx,
			`SELECT volume.id
			 FROM volumes volume
			 WHERE volume.project_id=$1
			   AND volume.chapter_start>0 AND volume.chapter_end>=volume.chapter_start
			   AND (SELECT COUNT(*) FROM chapters chapter
			        WHERE `+volumeCleanupChapterJoin+`
			          AND chapter.status='approved' AND chapter.post_process_status='completed')
			       = volume.chapter_end-volume.chapter_start+1
			 ORDER BY volume.volume_num DESC,volume.id DESC LIMIT 1`, projectID,
		).Scan(&volumeID); err != nil {
			if errors.Is(err, database.ErrNoRows) {
				return models.VolumeAICleanupTaskPayload{}, fmt.Errorf("%w: no completed volume is available", ErrInvalidVolumeAICleanupRequest)
			}
			return models.VolumeAICleanupTaskPayload{}, fmt.Errorf("resolve latest completed volume: %w", err)
		}
	}

	var chapterStart, chapterEnd, chapterCount, exportableCount, rebuildEnd, plannedBookEnd int
	var cleanupStatus string
	var cleanupTaskID *string
	if err := s.db.QueryRow(ctx,
		`SELECT COALESCE(volume.chapter_start,0),COALESCE(volume.chapter_end,0),COALESCE(volume.ai_cleanup_status,'pending'),
		        volume.ai_cleanup_task_id,
		        COUNT(chapter.id),
		        COALESCE(SUM(CASE WHEN chapter.status='approved' AND chapter.post_process_status='completed' THEN 1 ELSE 0 END),0),
		        COALESCE((SELECT MAX(later.chapter_num) FROM chapters later
		                  WHERE later.project_id=volume.project_id
		                    AND later.status='approved' AND later.post_process_status='completed'),0),
		        CASE WHEN EXISTS (SELECT 1 FROM book_blueprints WHERE project_id=volume.project_id AND plan_mode='serial') THEN 0
		        ELSE COALESCE((SELECT MAX(planned.chapter_end) FROM volumes planned
		                  WHERE planned.project_id=volume.project_id),0) END
		 FROM volumes volume
		 LEFT JOIN chapters chapter ON `+volumeCleanupChapterJoin+`
		 WHERE volume.id=$1 AND volume.project_id=$2
		 GROUP BY volume.id,volume.chapter_start,volume.chapter_end,volume.ai_cleanup_status,volume.ai_cleanup_task_id`,
		volumeID, projectID,
	).Scan(
		&chapterStart, &chapterEnd, &cleanupStatus, &cleanupTaskID,
		&chapterCount, &exportableCount, &rebuildEnd, &plannedBookEnd,
	); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return models.VolumeAICleanupTaskPayload{}, fmt.Errorf("%w: volume was not found", ErrInvalidVolumeAICleanupRequest)
		}
		return models.VolumeAICleanupTaskPayload{}, fmt.Errorf("load volume cleanup boundary: %w", err)
	}
	expected := chapterEnd - chapterStart + 1
	if chapterStart <= 0 || expected <= 0 || chapterCount != expected || exportableCount != expected {
		return models.VolumeAICleanupTaskPayload{}, fmt.Errorf(
			"%w: volume %d-%d must contain %d contiguous approved, settled chapters (found %d, exportable %d)",
			ErrInvalidVolumeAICleanupRequest, chapterStart, chapterEnd, expected, chapterCount, exportableCount,
		)
	}
	phase := volumeAICleanupPhaseRewrite
	if cleanupStatus == volumeAICleanupPhaseDone && !force {
		phase = volumeAICleanupPhaseDone
	}
	payload := models.VolumeAICleanupTaskPayload{
		VolumeID: volumeID, Force: force, Phase: phase,
		ChapterStart: chapterStart, ChapterEnd: chapterEnd, PlannedBookEndChapter: plannedBookEnd,
		NextChapter:       chapterStart,
		RebuildEndChapter: rebuildEnd, NextRebuildChapter: chapterStart,
		TotalChapters: expected, SourceVersions: make(map[string]int),
	}
	if force && cleanupStatus == volumeAICleanupPhaseDone && cleanupTaskID != nil {
		payload.SupersedesCleanupTaskID = strings.TrimSpace(*cleanupTaskID)
	}
	return payload, nil
}

func (s *QualityService) PrepareVolumeAICleanupAfterChapter(
	ctx context.Context,
	projectID, chapterID string,
) (models.VolumeAICleanupTaskPayload, bool, error) {
	var actualProjectID, volumeID, status, postProcessStatus string
	var chapterNum, volumeEnd int
	if err := s.db.QueryRow(ctx,
		`SELECT chapter.project_id,
		        COALESCE(CAST(chapter.volume_id AS TEXT),
		          (SELECT CAST(volume.id AS TEXT) FROM volumes volume
		           WHERE volume.project_id=chapter.project_id
		             AND chapter.chapter_num BETWEEN volume.chapter_start AND volume.chapter_end
		           ORDER BY volume.volume_num,volume.id LIMIT 1),''),
		        chapter.chapter_num,chapter.status,chapter.post_process_status,
		        COALESCE(
		          (SELECT volume.chapter_end FROM volumes volume
		           WHERE volume.project_id=chapter.project_id AND volume.id=chapter.volume_id LIMIT 1),
		          (SELECT volume.chapter_end FROM volumes volume
		           WHERE volume.project_id=chapter.project_id
		             AND chapter.chapter_num BETWEEN volume.chapter_start AND volume.chapter_end
		           ORDER BY volume.volume_num,volume.id LIMIT 1),0)
		 FROM chapters chapter WHERE chapter.id=$1`, chapterID,
	).Scan(&actualProjectID, &volumeID, &chapterNum, &status, &postProcessStatus, &volumeEnd); err != nil {
		return models.VolumeAICleanupTaskPayload{}, false, err
	}
	if actualProjectID != projectID {
		return models.VolumeAICleanupTaskPayload{}, false, fmt.Errorf("chapter does not belong to project")
	}
	if volumeID == "" || chapterNum != volumeEnd || status != "approved" || postProcessStatus != "completed" {
		return models.VolumeAICleanupTaskPayload{}, false, nil
	}
	payload, err := s.PrepareVolumeAICleanup(ctx, projectID, volumeID, false)
	if err != nil {
		return models.VolumeAICleanupTaskPayload{}, false, err
	}
	return payload, payload.Phase != volumeAICleanupPhaseDone, nil
}

func (s *QualityService) RunVolumeAICleanup(
	ctx context.Context,
	taskID, projectID string,
	payload models.VolumeAICleanupTaskPayload,
	chapters *ChapterService,
	checkpoint VolumeAICleanupCheckpoint,
) (models.VolumeAICleanupTaskPayload, error) {
	if chapters == nil || checkpoint == nil {
		return payload, fmt.Errorf("chapter service and checkpoint callback are required")
	}
	ctx, settings, err := EnsureProjectGenerationSettings(ctx, s.db, projectID)
	if err != nil {
		return payload, err
	}
	externalCheckpoint := checkpoint
	checkpoint = func(next models.VolumeAICleanupTaskPayload) error {
		if err := externalCheckpoint(next); err != nil {
			return err
		}
		state := strings.TrimSpace(next.Phase)
		if state == "" {
			state = volumeAICleanupPhaseRewrite
		}
		err := s.markVolumeAICleanupState(
			ctx, projectID, next.VolumeID, taskID, state, next,
		)
		if !errors.Is(err, ErrVolumeAICleanupEvidenceChanged) {
			return err
		}
		paused := next
		paused.Phase = volumeAICleanupPhasePaused
		if strings.TrimSpace(paused.PauseReason) == "" {
			paused.PauseReason = "project content, rules, or story evidence changed during volume cleanup"
		}
		if state != volumeAICleanupPhasePaused {
			if checkpointErr := externalCheckpoint(paused); checkpointErr != nil {
				return errors.Join(err, checkpointErr)
			}
		}
		if claimErr := s.claimVolumeAICleanupState(
			ctx, projectID, paused.VolumeID, taskID, paused,
		); claimErr != nil {
			return errors.Join(err, claimErr)
		}
		if state == volumeAICleanupPhasePaused {
			return nil
		}
		return fmt.Errorf("%w: %s", ErrVolumeAICleanupPaused, paused.PauseReason)
	}
	if payload.VolumeID == "" || payload.TotalChapters <= 0 || payload.ChapterStart <= 0 || payload.ChapterEnd < payload.ChapterStart ||
		payload.PlannedBookEndChapter < payload.ChapterEnd ||
		payload.RebuildEndChapter < payload.ChapterEnd {
		return payload, fmt.Errorf("%w: invalid durable boundary", ErrInvalidVolumeAICleanupRequest)
	}
	if payload.Phase == volumeAICleanupPhaseDone {
		if err := s.claimVolumeAICleanupState(ctx, projectID, payload.VolumeID, taskID, payload); err != nil {
			return payload, fmt.Errorf("settle completed volume cleanup: %w", err)
		}
		return payload, nil
	}
	if payload.Phase == volumeAICleanupPhasePaused {
		return payload, fmt.Errorf("%w: %s", ErrVolumeAICleanupPaused, payload.PauseReason)
	}
	if !payload.Force {
		var currentState string
		if err := s.db.QueryRow(ctx,
			`SELECT COALESCE(ai_cleanup_status,'pending') FROM volumes
			 WHERE id=$1 AND project_id=$2`, payload.VolumeID, projectID,
		).Scan(&currentState); err != nil {
			return payload, fmt.Errorf("load current volume cleanup state: %w", err)
		}
		if currentState == volumeAICleanupPhaseDone {
			payload.Phase = volumeAICleanupPhaseDone
			payload.PauseReason = ""
			if err := externalCheckpoint(payload); err != nil {
				return payload, err
			}
			return payload, nil
		}
	}
	if err := s.claimVolumeAICleanupState(ctx, projectID, payload.VolumeID, taskID, payload); err != nil {
		return payload, fmt.Errorf("mark volume cleanup running: %w", err)
	}

	volumeChapters, language, err := s.loadVolumeAICleanupChapters(ctx, projectID, payload.VolumeID)
	if err != nil {
		return payload, err
	}
	if len(volumeChapters) == 0 || len(volumeChapters) != payload.TotalChapters || volumeChapters[0].ChapterNum != payload.ChapterStart ||
		volumeChapters[len(volumeChapters)-1].ChapterNum != payload.ChapterEnd {
		return payload, fmt.Errorf("%w: volume chapter boundary changed", ErrInvalidVolumeAICleanupRequest)
	}
	mutationBoundary, err := s.loadVolumeAICleanupMutationBoundary(ctx, projectID, payload.ChapterStart)
	if err != nil {
		return payload, err
	}
	if payload.ResumedFromPause {
		rebaseVolumeAICleanupCheckpointAfterResume(&payload, volumeChapters, taskID)
		if err := checkpoint(payload); err != nil {
			return payload, err
		}
	}
	protectedTerms, err := s.loadVolumeAICleanupProtectedTerms(ctx, projectID)
	if err != nil {
		return payload, err
	}
	if payload.SourceVersions == nil {
		payload.SourceVersions = make(map[string]int)
	}
	if len(payload.ActiveFingerprintLabels) == 0 && payload.Phase == volumeAICleanupPhaseRewrite {
		specs := selectVolumeAIFingerprintSpecs(volumeChapters, language)
		for _, spec := range specs {
			payload.ActiveFingerprintLabels = append(payload.ActiveFingerprintLabels, spec.Label)
		}
		if err := checkpoint(payload); err != nil {
			return payload, err
		}
	}
	specs, err := volumeAIFingerprintSpecsByLabels(payload.ActiveFingerprintLabels)
	if err != nil {
		return payload, err
	}

	if payload.Phase == volumeAICleanupPhaseRewrite {
		suffixChapterNums, err := s.loadVolumeAICleanupSuffix(ctx, projectID, payload.ChapterStart, payload.RebuildEndChapter)
		if err != nil {
			return payload, err
		}
		similesSeen := 0
		for _, chapter := range volumeChapters {
			spans := collectVolumeAICleanupSpansForLanguage(chapter.Content, specs, &similesSeen, language)
			if chapter.ChapterNum < payload.NextChapter {
				continue
			}
			key := strconv.Itoa(chapter.ChapterNum)
			sourceVersion, versionPinned := payload.SourceVersions[key]
			if !versionPinned {
				sourceVersion = chapter.Version
				payload.SourceVersions[key] = sourceVersion
				if err := checkpoint(payload); err != nil {
					return payload, err
				}
			}
			if chapter.Version == sourceVersion+1 {
				if note, committed := decodeVolumeAICleanupSnapshotNote(chapter.CleanupNote, taskID); committed {
					payload.ScannedChapters++
					payload.CandidateSentences += note.Candidate
					payload.ChangedChapters++
					payload.RewrittenSentences += note.Rewritten
					payload.DeletedSentences += note.Deleted
					payload.SkippedSentences += note.Skipped
					if payload.EarliestChangedChapter == 0 || chapter.ChapterNum < payload.EarliestChangedChapter {
						payload.EarliestChangedChapter = chapter.ChapterNum
						payload.NextRebuildChapter = chapter.ChapterNum
					}
					payload.NextChapter = chapter.ChapterNum + 1
					if err := checkpoint(payload); err != nil {
						return payload, err
					}
					continue
				}
			}
			if chapter.Version != sourceVersion {
				return s.pauseVolumeAICleanup(ctx, taskID, projectID, payload,
					fmt.Sprintf("chapter %d changed from pinned version %d to %d", chapter.ChapterNum, sourceVersion, chapter.Version), checkpoint)
			}
			if len(spans) == 0 {
				payload.ScannedChapters++
				payload.NextChapter = chapter.ChapterNum + 1
				if err := checkpoint(payload); err != nil {
					return payload, err
				}
				continue
			}
			if err := validateVolumeAICleanupChapterMutable(chapter, mutationBoundary); err != nil {
				return payload, err
			}
			applied, inputTokens, outputTokens, err := s.requestConvergedVolumeAICleanupActions(
				ctx, projectID, language, chapter.Content, spans, specs, protectedTerms,
			)
			if err != nil {
				return s.pauseVolumeAICleanup(
					ctx, taskID, projectID, payload,
					fmt.Sprintf("chapter %d sentence cleanup stopped after %d final attempts: %v",
						chapter.ChapterNum, settings.Quality.VolumeCleanupAttempts, err),
					checkpoint,
				)
			}
			if applied.Content != chapter.Content {
				firstChanged := payload.EarliestChangedChapter == 0
				chapterSuffix := suffixChapterNums
				if firstChanged {
					chapterSuffix = suffixFromChapter(suffixChapterNums, chapter.ChapterNum)
				}
				updated, err := chapters.applyVolumeAICleanupChapter(
					ctx, taskID, payload.VolumeID, chapter, applied, firstChanged, chapterSuffix, inputTokens, outputTokens,
				)
				if err != nil {
					if errors.Is(err, workflow.ErrOptimisticLock) || errors.Is(err, ErrVolumeAICleanupEvidenceChanged) {
						return s.pauseVolumeAICleanup(ctx, taskID, projectID, payload,
							fmt.Sprintf("chapter %d changed before cleanup commit", chapter.ChapterNum), checkpoint)
					}
					return payload, err
				}
				chapter.Version = updated.Version
				chapter.Content = updated.Content
				payload.ChangedChapters++
				payload.RewrittenSentences += applied.Rewritten
				payload.DeletedSentences += applied.Deleted
				if firstChanged {
					payload.EarliestChangedChapter = chapter.ChapterNum
					payload.NextRebuildChapter = chapter.ChapterNum
				}
			}
			payload.ScannedChapters++
			payload.CandidateSentences += len(spans)
			// Advisory candidates may all be safely kept. They still consumed a
			// deterministic review decision and must be reflected in progress,
			// even though no chapter snapshot or version change was needed.
			payload.SkippedSentences += applied.Skipped
			payload.NextChapter = chapter.ChapterNum + 1
			if err := checkpoint(payload); err != nil {
				return payload, err
			}
		}
		if payload.EarliestChangedChapter > 0 {
			payload.Phase = volumeAICleanupPhaseRebuild
			payload.NextRebuildChapter = payload.EarliestChangedChapter
		} else {
			payload.Phase = volumeAICleanupPhaseLongReview
		}
		if err := checkpoint(payload); err != nil {
			return payload, err
		}
	}

	if payload.Phase == volumeAICleanupPhaseRebuild {
		targets, err := s.loadVolumeAICleanupRebuildTargets(
			ctx, projectID, payload.NextRebuildChapter, payload.RebuildEndChapter,
		)
		if err != nil {
			return payload, err
		}
		for _, target := range targets {
			if target.State.BatchComplete() {
				payload.NextRebuildChapter = target.ChapterNum + 1
				if err := checkpoint(payload); err != nil {
					return payload, err
				}
				continue
			}
			prepared, err := chapters.PrepareChapterForQualityReview(
				withPreservedDownstreamShortReviews(ctx), target.ID,
			)
			if err != nil {
				return payload, fmt.Errorf("rebuild chapter %d settlement: %w", target.ChapterNum, err)
			}
			report, reused := reusableVolumeCleanupQualityReport(prepared, target.State)
			if !reused {
				var reviewErr error
				report, reviewErr = s.runFullCheck(ctx, target.ID, markVolumeCleanupReviewFinal)
				if reviewErr != nil {
					if prepared != nil && prepared.Status != "approved" {
						if rollbackErr := chapters.RollbackUnreviewedDraftSettlement(ctx, target.ID, prepared.Version); rollbackErr != nil {
							reviewErr = errors.Join(reviewErr, rollbackErr)
						}
					}
					return payload, fmt.Errorf("short-review rebuilt chapter %d: %w", target.ChapterNum, reviewErr)
				}
			}
			finalizable := prepared != nil && report != nil &&
				models.ShortTermQualityReportPassesFinalizationAtRevision(
					report, prepared.Version, prepared.QualityReviewRevision,
				)
			if !finalizable {
				if prepared != nil && prepared.Status != "approved" {
					rollback := chapters.RollbackUnreviewedDraftSettlement
					if report != nil && !report.Pass && models.ShortTermQualityReportReviewedAtRevision(
						report, prepared.Version, prepared.QualityReviewRevision,
					) {
						rollback = chapters.RollbackFailedDraftSettlement
					}
					if err := rollback(ctx, target.ID, prepared.Version); err != nil {
						return payload, fmt.Errorf("rollback failed rebuilt chapter %d: %w", target.ChapterNum, err)
					}
				}
				return s.pauseVolumeAICleanup(ctx, taskID, projectID, payload,
					fmt.Sprintf("rebuilt chapter %d has incomplete final short-review evidence", target.ChapterNum), checkpoint)
			}
			if err := chapters.AutoApprove(ctx, target.ID, "auto-approved after volume-end sentence cleanup"); err != nil {
				return payload, fmt.Errorf("approve rebuilt chapter %d: %w", target.ChapterNum, err)
			}
			latest, err := chapters.Get(ctx, target.ID)
			if err != nil {
				return payload, err
			}
			if latest == nil || latest.Status != "approved" || latest.PostProcessStatus != "completed" {
				return s.pauseVolumeAICleanup(ctx, taskID, projectID, payload,
					fmt.Sprintf("rebuilt chapter %d requires manual approval", target.ChapterNum), checkpoint)
			}
			payload.NextRebuildChapter = target.ChapterNum + 1
			if err := checkpoint(payload); err != nil {
				return payload, err
			}
		}
		payload.Phase = volumeAICleanupPhaseLongReview
		if err := checkpoint(payload); err != nil {
			return payload, err
		}
	}

	if payload.Phase == volumeAICleanupPhaseLongReview {
		if len(payload.LongReviewRequests) == 0 {
			requests, err := s.planVolumeAICleanupLongReviews(ctx, projectID, payload)
			if err != nil {
				return payload, err
			}
			payload.LongReviewRequests = requests
			payload.NextLongReview = 0
			payload.LongReviewReportIDs = nil
			payload.LongReviewPassed = nil
			if err := checkpoint(payload); err != nil {
				return payload, err
			}
		}
		if payload.NextLongReview < 0 || payload.NextLongReview > len(payload.LongReviewRequests) {
			return payload, fmt.Errorf("%w: invalid long-review checkpoint", ErrInvalidVolumeAICleanupRequest)
		}
		for payload.NextLongReview < len(payload.LongReviewRequests) {
			request := payload.LongReviewRequests[payload.NextLongReview]
			request.Force = payload.Force
			report, err := s.runLongTermReview(ctx, projectID, request, true)
			if err != nil {
				if errors.Is(err, ErrNarrativeReviewEvidenceChanged) {
					return s.pauseVolumeAICleanup(
						ctx, taskID, projectID, payload,
						fmt.Sprintf(
							"long-term review evidence changed at checkpoint %d/%d (%s)",
							payload.NextLongReview+1, len(payload.LongReviewRequests), request.Scope,
						),
						checkpoint,
					)
				}
				return payload, fmt.Errorf(
					"run volume cleanup long review %d/%d (%s): %w",
					payload.NextLongReview+1, len(payload.LongReviewRequests), request.Scope, err,
				)
			}
			payload.LongReviewReportID = report.ID
			payload.LongReviewReportIDs = setVolumeCleanupLongReviewReportID(
				payload.LongReviewReportIDs, payload.NextLongReview, report.ID,
			)
			if err := RequireNarrativeReviewsPassed([]*models.NarrativeReviewReport{report}); err != nil {
				payload.LongReviewPassed = new(bool)
				*payload.LongReviewPassed = false
				return s.pauseVolumeAICleanup(ctx, taskID, projectID, payload, err.Error(), checkpoint)
			}
			payload.NextLongReview++
			if err := checkpoint(payload); err != nil {
				return payload, err
			}
		}
		payload.LongReviewPassed = new(bool)
		*payload.LongReviewPassed = true
		payload.Phase = volumeAICleanupPhaseDone
		payload.PauseReason = ""
		if err := checkpoint(payload); err != nil {
			return payload, err
		}
	}
	return payload, nil
}

// rebaseVolumeAICleanupCheckpointAfterResume only resets a paused checkpoint
// after its pinned source evidence no longer matches the currently loaded
// chapters. A chapter changed once by this cleanup is valid when its snapshot
// belongs to the same task; any other version drift starts a fresh bounded
// cleanup pass before a model request or long-term review can consume stale
// evidence.
func rebaseVolumeAICleanupCheckpointAfterResume(
	payload *models.VolumeAICleanupTaskPayload,
	chapters []volumeAICleanupChapter,
	taskID string,
) {
	if payload == nil || !payload.ResumedFromPause {
		return
	}
	payload.ResumedFromPause = false
	if volumeAICleanupSourceVersionsMatch(payload.SourceVersions, chapters, taskID) {
		return
	}

	payload.Phase = volumeAICleanupPhaseRewrite
	payload.NextChapter = payload.ChapterStart
	payload.NextRebuildChapter = payload.ChapterStart
	payload.ScannedChapters = 0
	payload.CandidateSentences = 0
	payload.ChangedChapters = 0
	payload.RewrittenSentences = 0
	payload.DeletedSentences = 0
	payload.SkippedSentences = 0
	payload.EarliestChangedChapter = 0
	payload.SourceVersions = make(map[string]int)
	payload.ActiveFingerprintLabels = nil
	payload.LongReviewRequests = nil
	payload.NextLongReview = 0
	payload.LongReviewReportIDs = nil
	payload.LongReviewReportID = ""
	payload.LongReviewPassed = nil
	payload.PauseReason = ""
}

func volumeAICleanupSourceVersionsMatch(
	sourceVersions map[string]int,
	chapters []volumeAICleanupChapter,
	taskID string,
) bool {
	if len(sourceVersions) == 0 {
		return true
	}
	byNumber := make(map[int]volumeAICleanupChapter, len(chapters))
	for _, chapter := range chapters {
		byNumber[chapter.ChapterNum] = chapter
	}
	for rawChapterNum, pinnedVersion := range sourceVersions {
		chapterNum, err := strconv.Atoi(rawChapterNum)
		if err != nil || chapterNum <= 0 {
			return false
		}
		chapter, ok := byNumber[chapterNum]
		if !ok {
			return false
		}
		if chapter.Version == pinnedVersion {
			continue
		}
		if chapter.Version == pinnedVersion+1 {
			if _, committed := decodeVolumeAICleanupSnapshotNote(chapter.CleanupNote, taskID); committed {
				continue
			}
		}
		return false
	}
	return true
}

func markVolumeCleanupReviewFinal(report *models.QualityReport) {
	if report == nil || report.Pass {
		return
	}
	if models.ShortTermQualityReportHasPublicationContractDamage(report) {
		report.GenerationControl = &models.QualityGenerationControl{
			AttemptCount:      1,
			MaxAttempts:       1,
			State:             "paused",
			Paused:            true,
			RecommendedAction: "manual_edit",
			LastIssues:        summarizeQualityIssues(report.Issues, 5),
		}
		return
	}
	report.GenerationControl = &models.QualityGenerationControl{
		AttemptCount:      1,
		MaxAttempts:       1,
		State:             "accepted_after_volume_cleanup",
		RecommendedAction: "long_term_review",
		LastIssues:        summarizeQualityIssues(report.Issues, 5),
	}
}

func volumeAICleanupLongReviewPlan(
	volumeID string,
	chapterEnd, plannedBookEnd int,
) []models.RunNarrativeReviewRequest {
	return longTermReviewRequestsForChapter(
		chapterEnd, chapterEnd, plannedBookEnd, strings.TrimSpace(volumeID),
	)
}

// A forced cleanup of an older volume can invalidate already-written later
// volumes. Rebuild every affected long-review checkpoint, not only the volume
// where sentence edits originated.
func (s *QualityService) planVolumeAICleanupLongReviews(
	ctx context.Context,
	projectID string,
	payload models.VolumeAICleanupTaskPayload,
) ([]models.RunNarrativeReviewRequest, error) {
	currentVolume := volumeAICleanupLongReviewPlan(
		payload.VolumeID, payload.ChapterEnd, payload.PlannedBookEndChapter,
	)
	if payload.EarliestChangedChapter <= 0 {
		return currentVolume, nil
	}
	requests, err := s.LongTermReviewCheckpointPlan(ctx, projectID, payload.RebuildEndChapter)
	if err != nil {
		return nil, fmt.Errorf("plan long reviews after volume cleanup: %w", err)
	}
	affected := make([]models.RunNarrativeReviewRequest, 0, len(requests))
	for _, request := range requests {
		// A full-recheck boundary is an ad-hoc diagnostic added by the generic
		// planner. Volume cleanup rebuilds only durable volume, rolling, and
		// book-end checkpoints.
		if request.Trigger != "full_recheck_boundary" &&
			request.ChapterEnd >= payload.EarliestChangedChapter {
			affected = append(affected, request)
		}
	}
	if len(affected) == 0 {
		return nil, fmt.Errorf("%w: no long-review checkpoint covers rebuilt chapters %d-%d",
			ErrInvalidVolumeAICleanupRequest, payload.EarliestChangedChapter, payload.RebuildEndChapter)
	}
	return affected, nil
}

func setVolumeCleanupLongReviewReportID(ids []string, index int, reportID string) []string {
	if index < 0 {
		return ids
	}
	for len(ids) <= index {
		ids = append(ids, "")
	}
	ids[index] = strings.TrimSpace(reportID)
	return ids
}

func (s *QualityService) pauseVolumeAICleanup(
	ctx context.Context,
	taskID, projectID string,
	payload models.VolumeAICleanupTaskPayload,
	reason string,
	checkpoint VolumeAICleanupCheckpoint,
) (models.VolumeAICleanupTaskPayload, error) {
	payload.Phase = volumeAICleanupPhasePaused
	payload.PauseReason = truncatePromptRunes(strings.TrimSpace(reason), 2_000)
	if err := checkpoint(payload); err != nil {
		return payload, err
	}
	return payload, fmt.Errorf("%w: %s", ErrVolumeAICleanupPaused, payload.PauseReason)
}

func (s *QualityService) loadVolumeAICleanupChapters(
	ctx context.Context,
	projectID, volumeID string,
) ([]volumeAICleanupChapter, string, error) {
	rows, err := s.db.Query(ctx,
		`SELECT chapter.id,chapter.project_id,chapter.chapter_num,chapter.title,chapter.content,
		        chapter.version,chapter.status,chapter.post_process_status,project.language,
		        COALESCE((SELECT snapshot.note FROM chapter_snapshots snapshot
		                  WHERE snapshot.chapter_id=chapter.id AND snapshot.source='before_volume_ai_cleanup'
		                  ORDER BY snapshot.version DESC,snapshot.created_at DESC LIMIT 1),'')
		 FROM volumes volume
		 JOIN chapters chapter ON `+volumeCleanupChapterJoin+`
		 JOIN projects project ON project.id=volume.project_id
		 WHERE volume.id=$1 AND volume.project_id=$2
		 ORDER BY chapter.chapter_num,chapter.id`, volumeID, projectID,
	)
	if err != nil {
		return nil, "", fmt.Errorf("load volume cleanup chapters: %w", err)
	}
	defer rows.Close()
	result := make([]volumeAICleanupChapter, 0)
	language := "zh-CN"
	for rows.Next() {
		var chapter volumeAICleanupChapter
		if err := rows.Scan(
			&chapter.ID, &chapter.ProjectID, &chapter.ChapterNum, &chapter.Title, &chapter.Content,
			&chapter.Version, &chapter.Status, &chapter.PostProcess, &language, &chapter.CleanupNote,
		); err != nil {
			return nil, "", fmt.Errorf("scan volume cleanup chapter: %w", err)
		}
		result = append(result, chapter)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	return result, language, nil
}

type volumeAICleanupMutationBoundary struct {
	maxExternalPublicationChapter int
	maxProcessingChapter          int
}

// loadVolumeAICleanupMutationBoundary snapshots the project-wide conditions
// that make a chapter unsafe to send to the model. The final write still
// rechecks the chapter inside its short transaction because this snapshot can
// become stale while the remote request is running.
func (s *QualityService) loadVolumeAICleanupMutationBoundary(
	ctx context.Context,
	projectID string,
	minimumChapter int,
) (volumeAICleanupMutationBoundary, error) {
	var boundary volumeAICleanupMutationBoundary
	err := s.db.QueryRow(ctx,
		`SELECT
			 COALESCE((SELECT MAX(chapter.chapter_num)
			           FROM chapters chapter
			           JOIN fanqie_uploads upload ON upload.chapter_id=chapter.id
			           WHERE chapter.project_id=$1
			             AND chapter.chapter_num>=$2
			             AND upload.status IN ('uploading','success','uncertain')),0),
			 COALESCE((SELECT MAX(chapter_num)
			           FROM chapters
			           WHERE project_id=$1
			             AND chapter_num>=$2
			             AND post_process_status='processing'),0)`,
		projectID, minimumChapter,
	).Scan(&boundary.maxExternalPublicationChapter, &boundary.maxProcessingChapter)
	if err != nil {
		return volumeAICleanupMutationBoundary{}, fmt.Errorf("load volume cleanup mutation boundary: %w", err)
	}
	return boundary, nil
}

func validateVolumeAICleanupChapterMutable(
	chapter volumeAICleanupChapter,
	boundary volumeAICleanupMutationBoundary,
) error {
	if boundary.maxExternalPublicationChapter >= chapter.ChapterNum {
		return mapChapterMutationError(ErrChapterPublishedExternally)
	}
	if chapter.Status == "deleting" || chapter.PostProcess == "processing" ||
		boundary.maxProcessingChapter >= chapter.ChapterNum {
		return ErrChapterMutationBusy
	}
	return nil
}

func (s *QualityService) loadVolumeAICleanupProtectedTerms(ctx context.Context, projectID string) ([]string, error) {
	rows, err := s.db.Query(ctx,
		`SELECT source_kind,value,aliases FROM (
		   SELECT 'character' AS source_kind,name AS value,'[]' AS aliases
		     FROM characters WHERE project_id=$1
		   UNION ALL
		   SELECT 'glossary' AS source_kind,term AS value,COALESCE(aliases,'[]') AS aliases
		     FROM glossary_terms WHERE project_id=$1
		 ) protected
		 WHERE LENGTH(TRIM(value))>=2
		 ORDER BY source_kind,value LIMIT 2000`, projectID,
	)
	if err != nil {
		return nil, fmt.Errorf("load volume cleanup protected terms: %w", err)
	}
	defer rows.Close()
	termSet := make(map[string]struct{})
	addTerm := func(value string) {
		value = strings.TrimSpace(value)
		if utf8.RuneCountInString(value) >= 2 {
			termSet[value] = struct{}{}
		}
	}
	for rows.Next() {
		var sourceKind, term string
		var aliases json.RawMessage
		if err := rows.Scan(&sourceKind, &term, rawJSONScanner{dst: &aliases}); err != nil {
			return nil, err
		}
		addTerm(term)
		switch sourceKind {
		case "character":
			for _, alias := range volumeAICleanupCharacterAliases(term) {
				addTerm(alias)
			}
		case "glossary":
			var parsed []string
			if json.Unmarshal(aliases, &parsed) == nil {
				for _, alias := range parsed {
					addTerm(alias)
				}
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	terms := make([]string, 0, len(termSet))
	for term := range termSet {
		terms = append(terms, term)
	}
	sort.Strings(terms)
	return terms, nil
}

// Preserve unambiguous short forms when checking a rewrite against the original characters.
func volumeAICleanupCharacterAliases(name string) []string {
	parts := strings.FieldsFunc(strings.TrimSpace(name), func(r rune) bool {
		return r == '·' || r == '・' || r == '‧'
	})
	if len(parts) < 2 || len(parts) > 3 {
		return nil
	}
	aliases := make([]string, 0, len(parts))
	seen := make(map[string]struct{}, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if !isVolumeAICleanupCJKNamePart(part) {
			return nil
		}
		if _, exists := seen[part]; !exists {
			seen[part] = struct{}{}
			aliases = append(aliases, part)
		}
	}
	return aliases
}

func isVolumeAICleanupCJKNamePart(value string) bool {
	if count := utf8.RuneCountInString(value); count < 2 || count > 24 {
		return false
	}
	hasCJKScript := false
	for _, r := range value {
		if unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) {
			hasCJKScript = true
		}
		if !unicode.IsLetter(r) && !unicode.IsMark(r) {
			return false
		}
	}
	return hasCJKScript
}

func (s *QualityService) loadVolumeAICleanupSuffix(
	ctx context.Context,
	projectID string,
	startChapter, endChapter int,
) ([]int, error) {
	rows, err := s.db.Query(ctx,
		`SELECT chapter_num FROM chapters
		 WHERE project_id=$1 AND chapter_num BETWEEN $2 AND $3
		 ORDER BY chapter_num`, projectID, startChapter, endChapter,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]int, 0)
	for rows.Next() {
		var chapterNum int
		if err := rows.Scan(&chapterNum); err != nil {
			return nil, err
		}
		result = append(result, chapterNum)
	}
	return result, rows.Err()
}

func suffixFromChapter(chapterNums []int, start int) []int {
	index := sort.SearchInts(chapterNums, start)
	if index >= len(chapterNums) || chapterNums[index] != start {
		return nil
	}
	return chapterNums[index:]
}

type volumeAICleanupRebuildTarget struct {
	ID         string
	ChapterNum int
	State      ChapterGenerationState
}

func (s *QualityService) loadVolumeAICleanupRebuildTargets(
	ctx context.Context,
	projectID string,
	startChapter, endChapter int,
) ([]volumeAICleanupRebuildTarget, error) {
	rows, err := s.db.Query(ctx,
		`SELECT chapter.id,chapter.chapter_num,chapter.status,COALESCE(chapter.post_process_status,'pending'),
		        COALESCE(chapter.word_count,0),chapter.version,COALESCE(chapter.quality_report,'{}'),
		        `+shortReviewEvidenceMinimumRevisionSQL("chapter")+`
		 FROM chapters chapter
		 JOIN projects project ON project.id=chapter.project_id
		 WHERE chapter.project_id=$1 AND chapter.chapter_num BETWEEN $2 AND $3
		 ORDER BY chapter.chapter_num,chapter.id`, projectID, startChapter, endChapter,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]volumeAICleanupRebuildTarget, 0)
	for rows.Next() {
		var target volumeAICleanupRebuildTarget
		var version int
		var qualityRevision int64
		var reportRaw json.RawMessage
		if err := rows.Scan(
			&target.ID, &target.ChapterNum, &target.State.Status, &target.State.PostProcessStatus,
			&target.State.WordCount, &version, rawJSONScanner{dst: &reportRaw}, &qualityRevision,
		); err != nil {
			return nil, err
		}
		target.State.ChapterID = target.ID
		var report models.QualityReport
		if err := json.Unmarshal(reportRaw, &report); err != nil {
			return nil, err
		}
		target.State.QualityPass = qualityReportPassesApprovalAtRevision(&report, version, qualityRevision)
		target.State.QualityReviewed = qualityReportReviewedForVersionAtRevision(&report, version, qualityRevision)
		target.State.QualityReviewRevision = qualityRevision
		result = append(result, target)
	}
	return result, rows.Err()
}

// Sentence cleanup rolls back every later state settlement so character,
// foreshadowing, resource, vector, and graph state can be replayed in order.
// An unchanged suffix chapter still has a current passing prose review; only
// its derived state was invalidated. Reuse that evidence instead of paying for
// another multi-role review. Chapters whose text changed have a new version
// and an empty report, so they continue through one final short review.
func reusableVolumeCleanupQualityReport(
	chapter *models.Chapter,
	state ChapterGenerationState,
) (*models.QualityReport, bool) {
	if chapter == nil || !state.QualityPass {
		return nil, false
	}
	report, current := CurrentChapterQualityReportAtRevision(chapter, chapter.QualityReviewRevision)
	if !current || !models.ShortTermQualityReportPassesFinalizationAtRevision(
		report, chapter.Version, chapter.QualityReviewRevision,
	) {
		return nil, false
	}
	return report, true
}
