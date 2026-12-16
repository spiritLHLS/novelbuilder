package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
	"github.com/novelbuilder/backend/internal/workflow"
)

const qualityBestDraftRestoreSource = "before_quality_best_restore"

type chapterQualityDraftCandidate struct {
	SnapshotID       string
	Version          int
	Title            string
	Content          string
	WordCount        int
	Summary          string
	OriginalityScore float64
	Report           models.QualityReport
	Current          bool
}

// RestoreBestReviewedQualityDraft keeps a bounded review cycle from ending on
// a mechanically newer but objectively weaker draft. Snapshot loading and
// ranking happen before the short restore transaction; state settlement and
// workflow writes happen after it commits.
func (s *ChapterService) RestoreBestReviewedQualityDraft(
	ctx context.Context,
	chapter *models.Chapter,
	report *models.QualityReport,
	maxAttempts int,
) (*models.Chapter, *models.QualityReport, bool, error) {
	if chapter == nil || report == nil || report.GenerationControl == nil ||
		maxAttempts < 1 || report.GenerationControl.AttemptCount != maxAttempts {
		return chapter, report, false, nil
	}

	limit := maxAttempts*4 + 8
	snapshots, err := s.ListSnapshots(ctx, chapter.ID, limit)
	if err != nil {
		return nil, nil, false, fmt.Errorf("load bounded quality draft snapshots: %w", err)
	}
	candidates := reviewedQualityCycleDrafts(
		chapter, report, snapshots, maxAttempts, chapter.QualityReviewRevision,
	)
	best, ok := bestReviewedQualityDraft(candidates)
	if !ok || best.Current {
		return chapter, report, false, nil
	}

	restored, finalReport, err := s.restoreReviewedQualityDraft(
		ctx, chapter, best, maxAttempts,
	)
	if err != nil {
		return nil, nil, false, err
	}
	settled, err := s.PrepareChapterForQualityReview(ctx, restored.ID)
	if err != nil {
		return restored, finalReport, true,
			fmt.Errorf("settle restored best quality draft: %w", err)
	}
	if err := s.trackGeneratedChapterWorkflow(ctx, settled); err != nil {
		return settled, finalReport, true,
			fmt.Errorf("track restored best quality draft: %w", err)
	}
	return settled, finalReport, true, nil
}

func reviewedQualityCycleDrafts(
	chapter *models.Chapter,
	report *models.QualityReport,
	snapshots []models.ChapterSnapshot,
	maxAttempts int,
	qualityReviewRevisions ...int64,
) []chapterQualityDraftCandidate {
	if chapter == nil || report == nil || report.GenerationControl == nil || maxAttempts < 1 {
		return nil
	}
	control := report.GenerationControl
	if control.AttemptCount < 1 || control.AttemptCount > maxAttempts ||
		control.MaxAttempts != maxAttempts {
		return nil
	}
	qualityReviewRevision := int64(0)
	if len(qualityReviewRevisions) > 0 {
		qualityReviewRevision = qualityReviewRevisions[0]
	}

	out := make([]chapterQualityDraftCandidate, 0, control.AttemptCount)
	current := chapterQualityDraftCandidate{
		Version:          chapter.Version,
		Title:            chapter.Title,
		Content:          chapter.Content,
		WordCount:        chapter.WordCount,
		Summary:          chapter.Summary,
		OriginalityScore: chapter.OriginalityScore,
		Report:           *report,
		Current:          true,
	}
	if reviewedQualityDraftEligible(current, maxAttempts, qualityReviewRevision) {
		out = append(out, current)
	}

	expectedAttempt := control.AttemptCount - 1
	lastVersion := chapter.Version
	for _, snapshot := range snapshots {
		if expectedAttempt < 1 {
			break
		}
		if !qualityRetrySnapshotSource(snapshot.Source) {
			continue
		}
		var snapshotReport models.QualityReport
		if json.Unmarshal(snapshot.QualityReport, &snapshotReport) != nil ||
			!models.ShortTermQualityReportStructurallyReviewed(&snapshotReport) {
			// A recognized retry boundary without complete review evidence ends
			// the provable cycle; older snapshots may belong to another run.
			break
		}
		snapshotControl := snapshotReport.GenerationControl
		if snapshot.Version > lastVersion || snapshotControl == nil ||
			snapshotReport.PolicyVersion != models.CurrentShortTermQualityPolicyVersion ||
			snapshotReport.ChapterVersion != snapshot.Version ||
			snapshotControl.MaxAttempts != maxAttempts ||
			snapshotControl.AttemptCount < 1 ||
			snapshotControl.AttemptCount > expectedAttempt ||
			(snapshotControl.AttemptCount < expectedAttempt && snapshot.Version != lastVersion) {
			break
		}
		candidate := chapterQualityDraftCandidate{
			SnapshotID:       snapshot.ID,
			Version:          snapshot.Version,
			Title:            snapshot.Title,
			Content:          snapshot.Content,
			WordCount:        snapshot.WordCount,
			Summary:          snapshot.Summary,
			OriginalityScore: snapshot.OriginalityScore,
			Report:           snapshotReport,
		}
		if reviewedQualityCycleDraftEligible(candidate, maxAttempts) {
			out = append(out, candidate)
		}
		lastVersion = snapshot.Version
		expectedAttempt = snapshotControl.AttemptCount - 1
	}
	return out
}

func qualityRetrySnapshotSource(source string) bool {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case "before_regenerate", "before_quality_revision":
		return true
	default:
		return false
	}
}

func reviewedQualityDraftEligible(
	candidate chapterQualityDraftCandidate,
	maxAttempts int,
	qualityReviewRevision int64,
) bool {
	control := candidate.Report.GenerationControl
	if strings.TrimSpace(candidate.Content) == "" || control == nil ||
		control.MaxAttempts != maxAttempts || control.AttemptCount < 1 ||
		control.AttemptCount > maxAttempts ||
		!models.ShortTermQualityReportReviewedAtRevision(
			&candidate.Report, candidate.Version, qualityReviewRevision,
		) ||
		models.ShortTermQualityReportHasPublicationContractDamage(&candidate.Report) {
		return false
	}
	for _, issue := range detectChapterManuscriptContractIssues(candidate.Content, nil) {
		if issue.Type == "manuscript_truncated_paragraph" &&
			utf8.RuneCountInString(candidate.Content) < 80 {
			continue
		}
		return false
	}
	return true
}

// A prior draft in the same proven retry cycle was reviewed before the later
// rewrite advanced this chapter's range fence. Its report remains valid for
// ranking that exact prose; restoreReviewedQualityDraft stamps the selected
// content with the current fence before it can be finalized.
func reviewedQualityCycleDraftEligible(
	candidate chapterQualityDraftCandidate,
	maxAttempts int,
) bool {
	return reviewedQualityDraftEligible(
		candidate, maxAttempts, candidate.Report.QualityReviewRevision,
	)
}

func bestReviewedQualityDraft(
	candidates []chapterQualityDraftCandidate,
) (chapterQualityDraftCandidate, bool) {
	if len(candidates) == 0 {
		return chapterQualityDraftCandidate{}, false
	}
	best := candidates[0]
	for _, candidate := range candidates[1:] {
		if reviewedQualityDraftBetter(candidate, best) {
			best = candidate
		}
	}
	return best, true
}

func reviewedQualityDraftBetter(left, right chapterQualityDraftCandidate) bool {
	leftPass := left.Report.Pass && models.ShortTermQualityReportPassesReadingGate(&left.Report)
	rightPass := right.Report.Pass && models.ShortTermQualityReportPassesReadingGate(&right.Report)
	if leftPass != rightPass {
		return leftPass
	}
	leftReading := math.Min(left.Report.Scores["editor"], left.Report.Scores["reader"])
	rightReading := math.Min(right.Report.Scores["editor"], right.Report.Scores["reader"])
	if leftReading != rightReading {
		return leftReading > rightReading
	}
	if left.Report.OverallScore != right.Report.OverallScore {
		return left.Report.OverallScore > right.Report.OverallScore
	}
	if left.Report.AIScoreEstimate != right.Report.AIScoreEstimate {
		return left.Report.AIScoreEstimate < right.Report.AIScoreEstimate
	}
	if left.Version != right.Version {
		return left.Version > right.Version
	}
	return left.Current && !right.Current
}

func finalBestDraftQualityReport(
	candidate chapterQualityDraftCandidate,
	chapterVersion, maxAttempts int,
	qualityReviewRevision int64,
) (*models.QualityReport, json.RawMessage, error) {
	report := candidate.Report
	report.ChapterVersion = chapterVersion
	report.QualityReviewRevision = qualityReviewRevision
	report.Pass = report.Pass && models.ShortTermQualityReportPassesReadingGate(&report)
	acceptedAfterLimit := !report.Pass
	report.GenerationControl = &models.QualityGenerationControl{
		AttemptCount:      maxAttempts,
		MaxAttempts:       maxAttempts,
		State:             qualityControlState(report.Pass, acceptedAfterLimit, false),
		Paused:            false,
		RecommendedAction: qualityControlAction(report.Pass, acceptedAfterLimit, false),
		LastIssues:        summarizeQualityIssues(report.Issues, 5),
	}
	raw, err := json.Marshal(&report)
	if err != nil {
		return nil, nil, fmt.Errorf("encode selected quality draft report: %w", err)
	}
	if err := validateChapterQualityApproval(&models.Chapter{
		Version: chapterVersion, Content: candidate.Content, QualityReport: raw,
		QualityReviewRevision: qualityReviewRevision,
	}); err != nil {
		return nil, nil, fmt.Errorf("validate selected quality draft: %w", err)
	}
	return &report, raw, nil
}

func (s *ChapterService) restoreReviewedQualityDraft(
	ctx context.Context,
	current *models.Chapter,
	candidate chapterQualityDraftCandidate,
	maxAttempts int,
) (*models.Chapter, *models.QualityReport, error) {
	if current == nil || candidate.Current || strings.TrimSpace(candidate.SnapshotID) == "" {
		return nil, nil, errors.New("a persisted prior quality draft is required")
	}
	if err := checkOperationTaskLease(ctx, s.db, current.ProjectID); err != nil {
		return nil, nil, err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("begin best quality draft restore: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockOperationTaskLease(ctx, tx, current.ProjectID); err != nil {
		return nil, nil, err
	}
	if err := lockProjectForReviewMutation(ctx, tx, current.ProjectID); err != nil {
		return nil, nil, err
	}
	var currentQualityRevision int64
	if err := tx.QueryRow(ctx,
		`SELECT quality_review_revision FROM projects WHERE id=$1`, current.ProjectID,
	).Scan(&currentQualityRevision); err != nil {
		return nil, nil, err
	}
	if candidate.Report.QualityReviewRevision > currentQualityRevision {
		return nil, nil, ErrQualityReviewEvidenceChanged
	}
	var version int
	var status, postProcessStatus string
	if err := tx.QueryRow(ctx,
		`SELECT chapter.version,chapter.status,chapter.post_process_status
		 FROM chapters chapter
		 WHERE chapter.id=$1 FOR UPDATE`,
		current.ID,
	).Scan(&version, &status, &postProcessStatus); err != nil {
		return nil, nil, err
	}
	if version != current.Version {
		return nil, nil, workflow.ErrOptimisticLock
	}
	if !reviewedQualityCycleDraftEligible(candidate, maxAttempts) {
		return nil, nil, ErrQualityReviewEvidenceChanged
	}
	if status == "approved" {
		return nil, nil, fmt.Errorf("cannot restore an approved chapter quality draft")
	}
	if postProcessStatus == "processing" {
		return nil, nil, ErrChapterMutationBusy
	}
	snapshotResult, err := tx.Exec(ctx,
		`INSERT INTO chapter_snapshots
		    (id,chapter_id,version,title,content,word_count,summary,gen_params,quality_report,
		     originality_score,source,note,created_at)
		 SELECT $1,id,version,title,content,word_count,summary,gen_params,quality_report,
		        originality_score,$3,$4,NOW()
		 FROM chapters WHERE id=$2 AND version=$5
		 ON CONFLICT (chapter_id,version,source) DO NOTHING`,
		uuid.NewString(), current.ID, qualityBestDraftRestoreSource,
		fmt.Sprintf("selected reviewed snapshot %s from version %d", candidate.SnapshotID, candidate.Version),
		current.Version,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("snapshot chapter before best draft restore: %w", err)
	}
	if snapshotResult.RowsAffected() == 0 {
		return nil, nil, workflow.ErrOptimisticLock
	}
	if err := clearChapterDerivedStateTx(ctx, tx, current.ID); err != nil {
		return nil, nil, err
	}
	if _, err := rollbackChapterSettlementTx(ctx, tx, current.ID); err != nil {
		return nil, nil, mapChapterMutationError(err)
	}
	// Clearing derived state advances the range fence for this chapter and its
	// suffix. Build the restored report only after that fence exists, otherwise
	// its own finalization check would immediately see stale evidence.
	var restoredQualityRevision int64
	if err := tx.QueryRow(ctx,
		`SELECT quality_review_revision FROM projects WHERE id=$1`, current.ProjectID,
	).Scan(&restoredQualityRevision); err != nil {
		return nil, nil, err
	}
	newVersion := current.Version + 1
	finalReport, reportRaw, err := finalBestDraftQualityReport(
		candidate, newVersion, maxAttempts, restoredQualityRevision,
	)
	if err != nil {
		return nil, nil, err
	}

	wordCount := utf8.RuneCountInString(candidate.Content)
	updated, err := tx.Exec(ctx,
		`UPDATE chapters
		 SET title=$1,content=$2,word_count=$3,summary=$4,quality_report=$5,
		     originality_score=0,genre_compliance_score=1.0,genre_violations='[]',
		     status='draft',review_comment='',post_process_status='pending',
		     post_process_attempt_id=NULL,post_process_task_id=NULL,
		     post_process_started_at=NULL,post_processed_at=NULL,
		     version=version+1,updated_at=NOW()
		 WHERE id=$6 AND version=$7`,
		candidate.Title, candidate.Content, wordCount, candidate.Summary, reportRaw,
		current.ID, current.Version,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("restore selected quality draft: %w", err)
	}
	if updated.RowsAffected() == 0 {
		return nil, nil, workflow.ErrOptimisticLock
	}
	if current.VolumeID != nil {
		if err := s.updateVolumeArcSummaryByVolumeWithExecutor(
			ctx, tx, current.ProjectID, *current.VolumeID,
		); err != nil {
			return nil, nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, nil, fmt.Errorf("commit best quality draft restore: %w", err)
	}
	s.invalidateChapterCachesForReprocessing(ctx, &models.Chapter{
		ID: current.ID, ProjectID: current.ProjectID, ChapterNum: current.ChapterNum,
	})
	restored, err := s.Get(ctx, current.ID)
	if err != nil {
		return nil, nil, err
	}
	if restored == nil {
		return nil, nil, database.ErrNoRows
	}
	return restored, finalReport, nil
}
