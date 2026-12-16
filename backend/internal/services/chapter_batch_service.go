package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/novelbuilder/backend/internal/models"
)

var ErrTargetExceedsPlannedCapacity = errors.New("target words exceed planned chapter capacity")
var ErrTargetWordCountNotReached = errors.New("target word count not reached")

// ChapterGenerationState is the small amount of persisted state needed to
// resume a sequential batch without loading every chapter body.
type ChapterGenerationState struct {
	ChapterID             string
	Status                string
	PostProcessStatus     string
	WordCount             int
	QualityPass           bool
	QualityReviewed       bool
	QualityPolicyStale    bool
	QualityAttemptFailed  bool
	QualityReviewFailed   bool
	QualityAttemptPaused  bool
	QualityReviewRevision int64
}

// BatchComplete requires both publication and the derived-state settlement.
// Treating an approved-but-unsettled chapter as complete would let later
// chapters observe stale character, foreshadowing, and summary state.
func (state ChapterGenerationState) BatchComplete() bool {
	return state.Status == "approved" && state.PostProcessStatus == "completed" && state.QualityPass
}

// CanResumeApproval is true only for a crash between quality review and final
// approval. Newly generated chapter rows remain draft until auto-approval. A
// needs_recheck row has stale upstream inputs even if an old report passed.
func (state ChapterGenerationState) CanResumeApproval() bool {
	if !state.QualityPass {
		return false
	}
	return state.Status == "draft" || state.Status == "generated" || state.Status == "pending_review"
}

// CanResumeQualityCheck identifies a persisted generated body whose review did
// not finish, plus a needs_recheck body invalidated solely by a newer quality
// policy. Manual/upstream invalidations clear the report and still require a
// rewrite because their narrative evidence changed.
func (state ChapterGenerationState) CanResumeQualityCheck() bool {
	if state.WordCount <= 0 || state.QualityPass || state.QualityReviewed ||
		state.QualityAttemptPaused || state.QualityAttemptFailed && !state.QualityReviewFailed {
		return false
	}
	return state.Status == "draft" || (state.Status == "needs_recheck" && state.QualityPolicyStale)
}

func qualityReportStructurallyReviewed(report *models.QualityReport) bool {
	return models.ShortTermQualityReportStructurallyReviewed(report)
}

func qualityReportReviewed(report *models.QualityReport) bool {
	return report != nil && models.ShortTermQualityReportReviewed(report, report.ChapterVersion)
}

func qualityReportReviewedForVersion(report *models.QualityReport, chapterVersion int) bool {
	return models.ShortTermQualityReportReviewed(report, chapterVersion)
}

func qualityReportReviewedForVersionAtRevision(
	report *models.QualityReport,
	chapterVersion int,
	qualityReviewRevision int64,
) bool {
	return models.ShortTermQualityReportReviewedAtRevision(
		report, chapterVersion, qualityReviewRevision,
	)
}

func qualityReportPassesApproval(report *models.QualityReport) bool {
	return report != nil && models.ShortTermQualityReportPassesFinalization(report, report.ChapterVersion)
}

func qualityReportPassesApprovalAtRevision(
	report *models.QualityReport,
	chapterVersion int,
	qualityReviewRevision int64,
) bool {
	return models.ShortTermQualityReportPassesFinalizationAtRevision(
		report, chapterVersion, qualityReviewRevision,
	)
}

// TargetChapterWordRange spreads the remaining target across unfinished
// chapters. The final chapter has a hard lower bound equal to the remaining
// target so a successful batch cannot finish slightly short.
func TargetChapterWordRange(targetWords, currentWords, chapterNum, endChapter int) (int, int, bool) {
	if targetWords <= 0 {
		return 0, 0, false
	}
	if currentWords >= targetWords {
		return 0, 0, true
	}
	chaptersLeft := endChapter - chapterNum + 1
	if chaptersLeft <= 0 {
		return 0, 0, false
	}
	remainingWords := targetWords - currentWords
	if chaptersLeft == 1 {
		wordsMin := min(20_000, max(500, remainingWords))
		tolerance := max(20, wordsMin/100)
		wordsMax := min(20_000, max(wordsMin, wordsMin+tolerance))
		return wordsMin, wordsMax, false
	}
	desiredWords := min(20_000, max(500, (remainingWords+chaptersLeft-1)/chaptersLeft))
	tolerance := max(20, desiredWords/100)
	wordsMin := max(500, desiredWords-tolerance)
	wordsMax := min(20_000, max(wordsMin, desiredWords+tolerance))
	return wordsMin, wordsMax, false
}

// TargetChapterWordRangeForPlan preserves a complete selected blueprint range.
// If earlier chapters already reached the project target, later planned chapters
// still receive the smallest legal range so the final volume is not truncated.
func TargetChapterWordRangeForPlan(
	targetWords, currentWords, chapterNum, endChapter int,
	completePlan bool,
) (int, int, bool) {
	wordsMin, wordsMax, done := TargetChapterWordRange(targetWords, currentWords, chapterNum, endChapter)
	if done && completePlan && chapterNum <= endChapter {
		return 500, 520, false
	}
	return wordsMin, wordsMax, done
}

// PlannedChapterWordRange keeps a complete blueprint inside the user's chapter
// length contract. The total word target is a minimum, so reaching it early must
// not turn the remaining planned chapters into 500-character stubs.
func PlannedChapterWordRange(
	targetWords, currentWords, chapterNum, endChapter, configuredMin, configuredMax int,
) (int, int, error) {
	if configuredMin < 500 {
		configuredMin = 500
	}
	if configuredMax <= 0 || configuredMax > 20_000 {
		configuredMax = 20_000
	}
	chaptersLeft := endChapter - chapterNum + 1
	if chaptersLeft <= 0 {
		return 0, 0, ErrTargetExceedsPlannedCapacity
	}
	remaining := max(0, targetWords-currentWords)
	minimumNeededNow := remaining - (chaptersLeft-1)*configuredMax
	averageNeeded := 0
	if remaining > 0 {
		averageNeeded = (remaining + chaptersLeft - 1) / chaptersLeft
	}
	// Keep the request broad enough for natural prose while gently steering the
	// rolling average. The hard lower bound only rises when later chapters could
	// no longer make up the remaining target within configuredMax.
	wordsMin := max(configuredMin, minimumNeededNow, averageNeeded*85/100)
	if wordsMin > configuredMax {
		return 0, 0, ErrTargetExceedsPlannedCapacity
	}
	return wordsMin, configuredMax, nil
}

// TotalWordCount returns the authoritative exportable character count for a
// project. Draft, failed, or approved-but-unsettled bodies are resumable work,
// not completed novel content, and therefore cannot satisfy a batch target.
func (s *ChapterService) TotalWordCount(ctx context.Context, projectID string) (int, error) {
	var total int
	if err := s.db.QueryRow(ctx,
		`SELECT COALESCE(SUM(word_count), 0) FROM chapters
		 WHERE project_id=$1 AND status='approved' AND post_process_status='completed'`,
		projectID).Scan(&total); err != nil {
		return 0, fmt.Errorf("load project word count: %w", err)
	}
	return total, nil
}

func (s *ChapterService) EnsureTargetWordCount(ctx context.Context, projectID string, targetWords int) error {
	if targetWords <= 0 {
		return nil
	}
	total, err := s.TotalWordCount(ctx, projectID)
	if err != nil {
		return err
	}
	if total < targetWords {
		return fmt.Errorf("%w: current=%d target=%d", ErrTargetWordCountNotReached, total, targetWords)
	}
	return nil
}

// CalculateTargetChapterCount resolves the fixed end of a resumable target-word
// task. A volume plan is authoritative unless it would force sub-500 chapters.
func CalculateTargetChapterCount(remainingWords, averageWords, plannedAvailable int, usePlannedRange bool) (int, error) {
	if remainingWords <= 0 {
		return 0, nil
	}
	if usePlannedRange {
		if plannedAvailable <= 0 {
			return 0, ErrTargetExceedsPlannedCapacity
		}
		minimumRequired := (remainingWords + 20_000 - 1) / 20_000
		if minimumRequired > plannedAvailable {
			return 0, ErrTargetExceedsPlannedCapacity
		}
		maximumUseful := (remainingWords + 500 - 1) / 500
		return min(plannedAvailable, maximumUseful), nil
	}
	if averageWords < 500 {
		averageWords = models.DefaultProjectChapterWords
	}
	averageWords = min(20_000, averageWords)
	return (remainingWords + averageWords - 1) / averageWords, nil
}

// GenerationStatesInRange loads resumable state for a contiguous chapter range
// in one bounded query. Callers can then avoid one existence query per chapter.
func (s *ChapterService) GenerationStatesInRange(
	ctx context.Context,
	projectID string,
	startChapter int,
	endChapter int,
) (map[int]ChapterGenerationState, error) {
	if startChapter <= 0 || endChapter < startChapter {
		return nil, fmt.Errorf("invalid chapter range %d..%d", startChapter, endChapter)
	}
	rows, err := s.db.Query(ctx,
		`SELECT chapter.id, chapter.chapter_num, chapter.status,
		        COALESCE(chapter.post_process_status, 'not_required'),
		        COALESCE(chapter.word_count, 0), chapter.version,
		        COALESCE(chapter.quality_report, '{}'), `+shortReviewEvidenceMinimumRevisionSQL("chapter")+`
		 FROM chapters chapter
		 JOIN projects project ON project.id=chapter.project_id
		 WHERE chapter.project_id=$1 AND chapter.chapter_num BETWEEN $2 AND $3
		 ORDER BY chapter.chapter_num`,
		projectID, startChapter, endChapter)
	if err != nil {
		return nil, fmt.Errorf("load chapter generation states: %w", err)
	}
	defer rows.Close()

	states := make(map[int]ChapterGenerationState)
	for rows.Next() {
		var (
			chapterID         string
			chapterNum        int
			status            string
			postProcessStatus string
			wordCount         int
			version           int
			qualityRevision   int64
			reportRaw         json.RawMessage
		)
		if err := rows.Scan(
			&chapterID, &chapterNum, &status, &postProcessStatus, &wordCount, &version,
			rawJSONScanner{dst: &reportRaw}, &qualityRevision,
		); err != nil {
			return nil, fmt.Errorf("scan chapter generation state: %w", err)
		}
		var report models.QualityReport
		if err := json.Unmarshal(reportRaw, &report); err != nil {
			return nil, fmt.Errorf("decode chapter %d quality report: %w", chapterNum, err)
		}
		qualityFailureState := ""
		qualityAttemptPaused := false
		if report.PolicyVersion == CurrentShortTermQualityPolicyVersion &&
			report.ChapterVersion == version && report.GenerationControl != nil {
			qualityFailureState = report.GenerationControl.State
			qualityAttemptPaused = report.GenerationControl.Paused
		}
		qualityAttemptFailed := chapterQualityAttemptFailureState(qualityFailureState)
		states[chapterNum] = ChapterGenerationState{
			ChapterID:         chapterID,
			Status:            status,
			PostProcessStatus: postProcessStatus,
			WordCount:         wordCount,
			QualityPass:       qualityReportPassesApprovalAtRevision(&report, version, qualityRevision),
			QualityReviewed:   qualityReportReviewedForVersionAtRevision(&report, version, qualityRevision),
			QualityPolicyStale: qualityReportStructurallyReviewed(&report) &&
				report.ChapterVersion == version &&
				(report.PolicyVersion != CurrentShortTermQualityPolicyVersion ||
					report.QualityReviewRevision < qualityRevision),
			QualityAttemptFailed:  qualityAttemptFailed,
			QualityReviewFailed:   qualityAttemptFailed && qualityFailureState == "review_failed",
			QualityAttemptPaused:  qualityAttemptPaused,
			QualityReviewRevision: qualityRevision,
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate chapter generation states: %w", err)
	}
	return states, nil
}
