package services

import (
	"errors"
	"fmt"

	"github.com/novelbuilder/backend/internal/models"
)

var ErrNarrativeReviewFailed = errors.New("long-term narrative review did not pass")

// RequireNarrativeReviewsPassed turns persisted long-term findings into a
// generation checkpoint. Reports remain queryable, while a durable batch must
// not advance into later chapters after a failed volume/global review.
func RequireNarrativeReviewsPassed(reports []*models.NarrativeReviewReport) error {
	for _, report := range reports {
		if report == nil {
			return fmt.Errorf("%w: empty report", ErrNarrativeReviewFailed)
		}
		if report.Passed {
			continue
		}
		critical := 0
		unfixable := 0
		forwardFixes := 0
		deferredToVolumeCleanup := 0
		for _, issue := range report.Issues {
			if narrativeIssueDeferredAtRollingCheckpoint(report, issue) {
				deferredToVolumeCleanup++
				continue
			}
			if issue.Severity == "critical" {
				critical++
			}
			if issue.Severity != "critical" && issue.Severity != "warning" {
				continue
			}
			if issue.CanFixForward {
				forwardFixes++
			} else {
				unfixable++
			}
		}
		// A failed score made entirely of forward-fixable findings is a
		// carry-forward constraint, not a reason to retry the same immutable
		// checkpoint forever. Critical contradictions and required rewrites of
		// completed chapters remain hard stops.
		// Carry-forward text alone is not evidence that a failed checkpoint is
		// repairable. At least one concrete issue must explicitly permit a future
		// fix; otherwise a malformed or incomplete report would silently open the
		// gate.
		if critical == 0 && unfixable == 0 && (forwardFixes > 0 || deferredToVolumeCleanup > 0) {
			continue
		}
		return fmt.Errorf("%w: %s checkpoint ending at chapter %d scored %.1f with %d critical and %d past-rewrite issues",
			ErrNarrativeReviewFailed, report.Scope, report.ChapterEnd, report.OverallScore, critical, unfixable)
	}
	return nil
}

func narrativeIssueDeferredAtRollingCheckpoint(
	report *models.NarrativeReviewReport,
	issue models.NarrativeReviewIssue,
) bool {
	if report == nil || report.Trigger != "rolling_checkpoint" {
		return false
	}
	switch issue.Type {
	case "style_ai":
		return true
	case "pacing", "repetition":
		return issue.Severity != "critical"
	default:
		return false
	}
}

// A volume cleanup is the terminal, sentence-scoped style pass. Preserve the
// review's raw scores and findings, but do not reopen whole chapters for
// residual non-critical style_ai, pacing, or repetition findings after that
// pass.
// Every critical issue, every non-style dimension, and every unrelated
// continuity/plot issue keeps the normal hard gate.
func narrativeReportPassesAfterVolumeCleanup(report *models.NarrativeReviewReport) bool {
	if report == nil {
		return false
	}
	hasTerminalPacingOrRepetitionWarning := false
	for _, issue := range report.Issues {
		if issue.Severity == "critical" {
			return false
		}
		if issue.Type == "style_ai" {
			continue
		}
		if issue.Type == "pacing" || issue.Type == "repetition" {
			if issue.Severity == "warning" {
				hasTerminalPacingOrRepetitionWarning = true
			}
			continue
		}
		if issue.Severity == "warning" && !issue.CanFixForward {
			return false
		}
	}
	for _, key := range narrativeReviewDimensionKeys {
		if key == "style_naturalness" ||
			(key == "pacing_repetition" && hasTerminalPacingOrRepetitionWarning) {
			continue
		}
		score, exists := report.Dimensions[key]
		if !exists || score < narrativeReviewDimensionPassFloor {
			return false
		}
	}
	return true
}
