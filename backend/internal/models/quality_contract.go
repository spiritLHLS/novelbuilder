package models

import (
	"math"
	"strings"
)

// CurrentShortTermQualityPolicyVersion identifies the hard-gate contract used
// to settle a chapter. Increment it when an existing report would not have run
// the current approval checks.
const CurrentShortTermQualityPolicyVersion = 29

// MinimumShortTermReadingRoleScore is deliberately shared with finalization so
// an externally saved report cannot claim Pass=true while bypassing the same
// editor/reader threshold used by the live review path.
const MinimumShortTermReadingRoleScore = 8.0

var shortTermQualityRoles = [...]string{
	"editor", "reader", "logic_reviewer", "anti_ai",
}

// ShortTermQualityReportDefersReview identifies the completion-first marker
// used to preserve generated prose while explicitly postponing model review.
// The marker is terminal for generation recovery, but it is not quality
// evidence and must not be presented as a scored or publishable review.
func ShortTermQualityReportDefersReview(report *QualityReport) bool {
	if report == nil {
		return false
	}
	if report.GenerationControl != nil && strings.EqualFold(
		strings.TrimSpace(report.GenerationControl.RecommendedAction),
		"defer_quality_review",
	) {
		return true
	}
	for _, issue := range report.Issues {
		if strings.EqualFold(strings.TrimSpace(issue.Type), "completion_priority") {
			return true
		}
	}
	return false
}

// ShortTermQualityFinalizationKind identifies why a complete short-term
// report may settle the current chapter version. The persisted Pass field is
// intentionally kept separate: bounded and sentence-cleaned terminal drafts
// retain their remaining diagnostic issues instead of pretending to be hard
// gate passes.
type ShortTermQualityFinalizationKind string

const (
	ShortTermQualityFinalizationHardPass            ShortTermQualityFinalizationKind = "hard_pass"
	ShortTermQualityFinalizationBoundedAcceptance   ShortTermQualityFinalizationKind = "accepted_after_limit"
	ShortTermQualityFinalizationVolumeCleanupAccept ShortTermQualityFinalizationKind = "accepted_after_volume_cleanup"
)

// ShortTermQualityReportStructurallyReviewed reports whether all reviewer roles
// returned a complete, internally valid result. It intentionally ignores the
// policy version so callers can identify reports that need policy revalidation.
func ShortTermQualityReportStructurallyReviewed(report *QualityReport) bool {
	if report == nil || report.ReviewLayer != "short_term" || report.ChapterVersion <= 0 ||
		report.ReviewedAt.IsZero() {
		return false
	}
	for _, role := range shortTermQualityRoles {
		score, ok := report.Scores[role]
		if !ok || math.IsNaN(score) || math.IsInf(score, 0) || score < 0 || score > 10 {
			return false
		}
	}
	for _, issue := range report.Issues {
		if strings.EqualFold(strings.TrimSpace(issue.Type), "review_integrity") &&
			!strings.EqualFold(strings.TrimSpace(issue.Severity), "info") {
			return false
		}
	}
	return true
}

// ShortTermQualityReportReviewed fences complete review evidence to the exact
// prose version and current policy. A stale report is useful feedback but must
// never approve, skip, or order a later chapter.
func ShortTermQualityReportReviewed(report *QualityReport, chapterVersion int) bool {
	return chapterVersion > 0 && ShortTermQualityReportStructurallyReviewed(report) &&
		report.PolicyVersion == CurrentShortTermQualityPolicyVersion &&
		report.ChapterVersion == chapterVersion
}

// ShortTermQualityReportReviewedAtRevision additionally requires the report
// to have been produced at or after the chapter's current quality-evidence
// fence. The supplied revision is a per-chapter lower bound from range
// invalidations, not the project's global counter: an unrelated later-chapter
// change must not make an earlier chapter's valid report disappear.
// Keep the older helper for isolated report-shape checks, but admission and
// reuse paths must use this fenced form.
func ShortTermQualityReportReviewedAtRevision(
	report *QualityReport,
	chapterVersion int,
	qualityReviewRevision int64,
) bool {
	return ShortTermQualityReportReviewed(report, chapterVersion) &&
		report.QualityReviewRevision >= qualityReviewRevision
}

// ShortTermQualityReportPassesReadingGate keeps the two reader-facing roles
// non-compensating. A strong editorial score must not hide that a reader found
// the chapter flat, confusing, or otherwise unpleasant to read.
func ShortTermQualityReportPassesReadingGate(report *QualityReport) bool {
	return report != nil && report.Scores["editor"] >= MinimumShortTermReadingRoleScore &&
		report.Scores["reader"] >= MinimumShortTermReadingRoleScore
}

// ShortTermQualityReportFinalizationKind is the single persisted contract for
// chapter finalization. A chapter either passes the hard gate or, after its
// configured bounded attempt count, keeps the final draft as the terminal
// version. A sentence-cleaned volume-end version likewise becomes terminal
// after one complete audit. Both retain Pass=false and their issues so later
// review can target remaining defects without regenerating the whole chapter
// again.
func ShortTermQualityReportFinalizationKind(
	report *QualityReport,
	chapterVersion int,
) (ShortTermQualityFinalizationKind, bool) {
	if !ShortTermQualityReportReviewed(report, chapterVersion) {
		return "", false
	}
	if ShortTermQualityReportHasPublicationContractDamage(report) {
		return "", false
	}
	control := report.GenerationControl
	if control == nil {
		return ShortTermQualityFinalizationHardPass,
			report.Pass && ShortTermQualityReportPassesReadingGate(report)
	}
	if control.Paused {
		return "", false
	}
	if !report.Pass && control.State == "accepted_after_volume_cleanup" {
		return ShortTermQualityFinalizationVolumeCleanupAccept,
			control.AttemptCount == 1 && control.MaxAttempts == 1
	}
	if control.MaxAttempts < 1 || control.MaxAttempts > 10 ||
		control.AttemptCount < 1 || control.AttemptCount > control.MaxAttempts {
		return "", false
	}
	if report.Pass {
		return ShortTermQualityFinalizationHardPass,
			control.State == "passed" && ShortTermQualityReportPassesReadingGate(report)
	}
	return ShortTermQualityFinalizationBoundedAcceptance,
		control.AttemptCount == control.MaxAttempts && control.State == "accepted_after_limit"
}

// ShortTermQualityReportFinalizationKindAtRevision is the production
// finalization gate. It prevents an otherwise valid report from approving a
// chapter after project-level quality evidence has changed.
func ShortTermQualityReportFinalizationKindAtRevision(
	report *QualityReport,
	chapterVersion int,
	qualityReviewRevision int64,
) (ShortTermQualityFinalizationKind, bool) {
	if !ShortTermQualityReportReviewedAtRevision(report, chapterVersion, qualityReviewRevision) {
		return "", false
	}
	if ShortTermQualityReportHasPublicationContractDamage(report) {
		return "", false
	}
	control := report.GenerationControl
	if control == nil {
		return ShortTermQualityFinalizationHardPass,
			report.Pass && ShortTermQualityReportPassesReadingGate(report)
	}
	if control.Paused {
		return "", false
	}
	if control.State == "accepted_after_volume_cleanup" {
		return ShortTermQualityFinalizationVolumeCleanupAccept,
			!report.Pass && control.AttemptCount == 1 && control.MaxAttempts == 1
	}
	if control.MaxAttempts < 1 || control.MaxAttempts > 10 ||
		control.AttemptCount < 1 || control.AttemptCount > control.MaxAttempts {
		return "", false
	}
	if report.Pass {
		return ShortTermQualityFinalizationHardPass,
			control.State == "passed" && ShortTermQualityReportPassesReadingGate(report)
	}
	return ShortTermQualityFinalizationBoundedAcceptance,
		control.AttemptCount == control.MaxAttempts && control.State == "accepted_after_limit"
}

// ShortTermQualityReportPassesFinalization reports whether the report has one
// of the terminal dispositions above. Callers that need user-facing analytics
// should use ShortTermQualityReportFinalizationKind so sentence-cleaned final
// drafts are not folded into ordinary bounded acceptance.
func ShortTermQualityReportPassesFinalization(report *QualityReport, chapterVersion int) bool {
	_, finalizable := ShortTermQualityReportFinalizationKind(report, chapterVersion)
	return finalizable
}

func ShortTermQualityReportPassesFinalizationAtRevision(
	report *QualityReport,
	chapterVersion int,
	qualityReviewRevision int64,
) bool {
	_, finalizable := ShortTermQualityReportFinalizationKindAtRevision(
		report, chapterVersion, qualityReviewRevision,
	)
	return finalizable
}

// ShortTermQualityReportHasPublicationContractDamage identifies deterministic
// manuscript corruption and critical story-contract failures that can never be
// accepted merely because the bounded prose-attempt budget was exhausted.
// Subjective style findings remain eligible for volume-end sentence cleanup.
func ShortTermQualityReportHasPublicationContractDamage(report *QualityReport) bool {
	if report == nil {
		return false
	}
	for _, issue := range report.Issues {
		if shortTermQualityIssueBlocksFinalization(issue) {
			return true
		}
	}
	return false
}

func shortTermQualityIssueBlocksFinalization(issue QualityIssue) bool {
	issueType := strings.ToLower(strings.TrimSpace(issue.Type))
	switch issueType {
	case "manuscript_empty", "manuscript_markup", "manuscript_truncated_paragraph",
		"manuscript_unbalanced_delimiter", "generation_contract_leakage",
		"outline_contract_leakage", "language_script", "paragraph_syntax_fragment",
		"ending_time_regression":
		return true
	}
	if !strings.EqualFold(strings.TrimSpace(issue.Severity), "critical") {
		return false
	}
	switch issueType {
	case "world", "character", "timeline", "logic", "continuity",
		"outline_deviation", "foreshadowing", "resource", "originality_threshold",
		"review_integrity":
		return true
	default:
		return false
	}
}
