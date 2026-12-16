package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
)

var (
	ErrInvalidChapterAICleanupRequest = errors.New("invalid chapter AI cleanup request")
	ErrNoChapterAICleanupCandidates   = errors.New("chapter has no sentence-level AI cleanup candidates")
)

type ChapterAICleanupResult struct {
	Chapter            *models.Chapter       `json:"chapter"`
	QualityReport      *models.QualityReport `json:"quality_report"`
	CandidateSentences int                   `json:"candidate_sentences"`
	RewrittenSentences int                   `json:"rewritten_sentences"`
	DeletedSentences   int                   `json:"deleted_sentences"`
	SkippedSentences   int                   `json:"skipped_sentences"`
	InputTokens        int                   `json:"input_tokens"`
	OutputTokens       int                   `json:"output_tokens"`
}

// RunExhaustedChapterAICleanup reuses the volume-end sentence editor for the
// current tail chapter after its bounded whole-chapter finalization cycle is
// exhausted. It never opens a transaction around a model request.
func (s *QualityService) RunExhaustedChapterAICleanup(
	ctx context.Context,
	chapterID string,
	chapters *ChapterService,
) (*ChapterAICleanupResult, error) {
	if s == nil || s.db == nil || chapters == nil || strings.TrimSpace(chapterID) == "" {
		return nil, fmt.Errorf("%w: quality and chapter services are required", ErrInvalidChapterAICleanupRequest)
	}
	chapter, err := chapters.Get(ctx, chapterID)
	if err != nil {
		return nil, err
	}
	if chapter == nil {
		return nil, database.ErrNoRows
	}
	if err := chapters.CheckChapterMutable(ctx, chapter.ID); err != nil {
		return nil, err
	}
	if err := s.validateExhaustedChapterAICleanup(ctx, chapter); err != nil {
		return nil, err
	}

	ctx, _, err = EnsureProjectGenerationSettings(ctx, s.db, chapter.ProjectID)
	if err != nil {
		return nil, err
	}
	language, err := chapters.loadProjectLanguage(ctx, chapter.ProjectID)
	if err != nil {
		return nil, err
	}
	protectedTerms, err := s.loadVolumeAICleanupProtectedTerms(ctx, chapter.ProjectID)
	if err != nil {
		return nil, err
	}
	cleanupChapter := volumeAICleanupChapter{
		ID: chapter.ID, ProjectID: chapter.ProjectID, ChapterNum: chapter.ChapterNum,
		Title: chapter.Title, Content: chapter.Content, Version: chapter.Version,
		Status: chapter.Status, PostProcess: chapter.PostProcessStatus,
	}
	specs := selectVolumeAIFingerprintSpecs([]volumeAICleanupChapter{cleanupChapter}, language)
	spans := collectVolumeAICleanupSpansForLanguage(chapter.Content, specs, nil, language)
	if len(spans) == 0 {
		return nil, ErrNoChapterAICleanupCandidates
	}

	applied, inputTokens, outputTokens, err := s.requestConvergedVolumeAICleanupActions(
		ctx, chapter.ProjectID, language, chapter.Content, spans, specs, protectedTerms,
	)
	if err != nil {
		return nil, err
	}

	cleanupID := uuid.NewString()
	updated, err := chapters.applyVolumeAICleanupChapter(
		ctx, cleanupID, "", cleanupChapter, applied, true, []int{chapter.ChapterNum}, inputTokens, outputTokens,
	)
	if err != nil {
		return nil, err
	}
	prepared, err := chapters.PrepareChapterForQualityReview(ctx, updated.ID)
	if err != nil {
		return nil, fmt.Errorf("prepare sentence-cleaned chapter review: %w", err)
	}
	report, reviewErr := s.runFullCheck(ctx, updated.ID, markVolumeCleanupReviewFinal)
	if reviewErr != nil {
		if prepared != nil && prepared.Status != "approved" {
			if rollbackErr := chapters.RollbackUnreviewedDraftSettlement(ctx, updated.ID, prepared.Version); rollbackErr != nil {
				reviewErr = errors.Join(reviewErr, rollbackErr)
			}
		}
		return nil, fmt.Errorf("review sentence-cleaned chapter: %w", reviewErr)
	}
	if prepared == nil || !models.ShortTermQualityReportPassesFinalizationAtRevision(
		report, prepared.Version, prepared.QualityReviewRevision,
	) {
		if prepared != nil && prepared.Status != "approved" {
			rollback := chapters.RollbackUnreviewedDraftSettlement
			if report != nil && !report.Pass && models.ShortTermQualityReportReviewedAtRevision(
				report, prepared.Version, prepared.QualityReviewRevision,
			) {
				rollback = chapters.RollbackFailedDraftSettlement
			}
			if rollbackErr := rollback(ctx, updated.ID, prepared.Version); rollbackErr != nil {
				return nil, errors.Join(ErrInvalidChapterAICleanupRequest, rollbackErr)
			}
		}
		return nil, fmt.Errorf("%w: sentence-cleaned chapter did not pass final review contract",
			ErrInvalidChapterAICleanupRequest)
	}
	if err := chapters.AutoApprove(ctx, updated.ID, "auto-approved after bounded sentence cleanup"); err != nil {
		return nil, err
	}
	latest, err := chapters.Get(ctx, updated.ID)
	if err != nil {
		return nil, err
	}
	latestReport, err := finalizedChapterQualityReport(latest)
	if err != nil {
		return nil, fmt.Errorf("load finalized sentence-cleaned chapter report: %w", err)
	}
	return &ChapterAICleanupResult{
		Chapter: latest, QualityReport: latestReport,
		CandidateSentences: applied.Candidate, RewrittenSentences: applied.Rewritten,
		DeletedSentences: applied.Deleted, SkippedSentences: applied.Skipped,
		InputTokens: inputTokens, OutputTokens: outputTokens,
	}, nil
}

func finalizedChapterQualityReport(chapter *models.Chapter) (*models.QualityReport, error) {
	if chapter == nil {
		return nil, database.ErrNoRows
	}
	var report models.QualityReport
	if len(chapter.QualityReport) == 0 || json.Unmarshal(chapter.QualityReport, &report) != nil ||
		!models.ShortTermQualityReportPassesFinalizationAtRevision(
			&report, chapter.Version, chapter.QualityReviewRevision,
		) {
		return nil, fmt.Errorf("chapter version %d lacks current finalized short-review evidence", chapter.Version)
	}
	return &report, nil
}

func (s *QualityService) validateExhaustedChapterAICleanup(ctx context.Context, chapter *models.Chapter) error {
	var report models.QualityReport
	if chapter == nil || json.Unmarshal(chapter.QualityReport, &report) != nil ||
		!models.ShortTermQualityReportReviewedAtRevision(
			&report, chapter.Version, chapter.QualityReviewRevision,
		) || report.GenerationControl == nil {
		return fmt.Errorf("%w: current chapter lacks complete terminal short-review evidence",
			ErrInvalidChapterAICleanupRequest)
	}
	control := report.GenerationControl
	if report.Pass || control.Paused || control.State != "accepted_after_limit" ||
		control.MaxAttempts < 1 || control.AttemptCount != control.MaxAttempts {
		return fmt.Errorf("%w: cleanup requires an accepted_after_limit chapter with exhausted attempts",
			ErrInvalidChapterAICleanupRequest)
	}
	var laterExists bool
	if err := s.db.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM chapters later
		 WHERE later.project_id=$1 AND later.chapter_num>$2)`,
		chapter.ProjectID, chapter.ChapterNum,
	).Scan(&laterExists); err != nil {
		return err
	}
	if laterExists {
		return fmt.Errorf("%w: only the current tail chapter can run early sentence cleanup",
			ErrInvalidChapterAICleanupRequest)
	}
	if chapter.Status != "approved" || chapter.PostProcessStatus != "completed" {
		return fmt.Errorf("%w: chapter must be approved and fully settled",
			ErrInvalidChapterAICleanupRequest)
	}
	return nil
}
