package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
)

const qualityReconciliationRuleVersion = 3

var ErrQualityReportNotReconciliable = errors.New("quality report cannot be reconciled deterministically")

// ReconcileCurrentReport re-evaluates verifiable findings against the immutable
// manuscript and its outline evidence. It never calls a model
// and therefore cannot grant another prose or review attempt after the bounded
// quality cycle has stopped.
func (s *QualityService) ReconcileCurrentReport(
	ctx context.Context,
	chapterID string,
) (*models.QualityReport, bool, error) {
	var (
		projectID                                                       string
		content                                                         string
		chapterVersion                                                  int
		qualityRevision, qualityValidityRevision, derivedReviewRevision int64
		raw                                                             json.RawMessage
	)
	err := s.db.QueryRow(ctx,
		`SELECT chapter.project_id,chapter.content,chapter.version,
		        COALESCE(chapter.quality_report,'{}'),
		        project.quality_review_revision,`+shortReviewEvidenceMinimumRevisionSQL("chapter")+`,project.derived_review_revision
		 FROM chapters chapter
		 JOIN projects project ON project.id=chapter.project_id
		 WHERE chapter.id=$1`, chapterID,
	).Scan(
		&projectID, &content, &chapterVersion, rawJSONScanner{dst: &raw},
		&qualityRevision, &qualityValidityRevision, &derivedReviewRevision,
	)
	if err != nil {
		return nil, false, err
	}
	var report models.QualityReport
	if err := json.Unmarshal(raw, &report); err != nil {
		return nil, false, fmt.Errorf("%w: decode current report: %v", ErrQualityReportNotReconciliable, err)
	}
	if report.ChapterVersion != chapterVersion ||
		!qualityReportReviewedForVersionAtRevision(&report, chapterVersion, qualityValidityRevision) {
		return nil, false, fmt.Errorf(
			"%w: a complete current-version short review is required",
			ErrQualityReportNotReconciliable,
		)
	}

	requirements, err := s.loadLogicContractRequirements(ctx, projectID, chapterID)
	if err != nil {
		return nil, false, err
	}
	requirementByID := make(map[string]logicContractRequirement, len(requirements))
	for _, requirement := range requirements {
		requirementByID[requirement.ID] = requirement
	}
	evidenceCatalog := buildLogicEvidenceCatalog(content)
	recovered := make([]models.QualityRecoveredIssue, 0)
	remaining := make([]models.QualityIssue, 0, len(report.Issues))
	for _, issue := range report.Issues {
		if audit, ok := reconcileNarrativeClockIssue(issue, content); ok {
			recovered = append(recovered, audit)
			continue
		}
		if corrected, audit, ok := reconcileTransitionFormattingIssue(issue, content); ok {
			remaining = append(remaining, corrected)
			recovered = append(recovered, audit)
			continue
		}
		requirement, exists := requirementByID[strings.TrimSpace(issue.Location)]
		if !exists || !strings.EqualFold(strings.TrimSpace(issue.Reviewer), "logic_reviewer") ||
			!strings.EqualFold(strings.TrimSpace(issue.Type), "outline_deviation") ||
			!strings.EqualFold(strings.TrimSpace(issue.Severity), "critical") {
			remaining = append(remaining, issue)
			continue
		}
		quote, ok := recoverExplicitTerminalLogicOutcome(requirement.Text, evidenceCatalog)
		if !ok {
			remaining = append(remaining, issue)
			continue
		}
		recovered = append(recovered, models.QualityRecoveredIssue{
			Location: requirement.ID, Requirement: requirement.Text,
			EvidenceID: quote.ID, Evidence: quote.Text, OriginalMessage: issue.Message,
		})
	}
	if len(recovered) == 0 {
		return &report, false, nil
	}

	reconciled := report
	reconciled.Issues = remaining
	recalculateReconciledQualityReport(&reconciled)
	reconciled.Reconciliations = append(
		append([]models.QualityReconciliation(nil), report.Reconciliations...),
		models.QualityReconciliation{
			RuleVersion: qualityReconciliationRuleVersion, ChapterVersion: chapterVersion,
			ReconciledAt: time.Now().UTC(), Recovered: recovered,
		},
	)
	if reconciled.GenerationControl != nil {
		control := *reconciled.GenerationControl
		wasVolumeCleanupReview := control.State == "accepted_after_volume_cleanup" &&
			control.AttemptCount == 1 && control.MaxAttempts == 1
		acceptedAfterVolumeCleanup := !reconciled.Pass && wasVolumeCleanupReview
		acceptedAfterLimit, pausedAfterLimit := chapterQualityFinalAttemptDisposition(
			&reconciled, control.AttemptCount, control.MaxAttempts,
		)
		if reconciled.Pass && wasVolumeCleanupReview {
			reconciled.GenerationControl = nil
		} else if acceptedAfterVolumeCleanup {
			control.Paused = false
			control.RecommendedAction = "long_term_review"
		} else {
			control.State = qualityControlState(reconciled.Pass, acceptedAfterLimit, pausedAfterLimit)
			control.Paused = pausedAfterLimit
			control.RecommendedAction = qualityControlAction(reconciled.Pass, acceptedAfterLimit, pausedAfterLimit)
		}
		if reconciled.GenerationControl != nil {
			control.LastIssues = summarizeQualityIssues(reconciled.Issues, 5)
			reconciled.GenerationControl = &control
		}
	}
	if err := s.saveReportForVersionAtRevisions(
		ctx, chapterID, chapterVersion, qualityRevision, derivedReviewRevision, &reconciled,
	); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return nil, false, ErrQualityReviewEvidenceChanged
		}
		return nil, false, err
	}
	return &reconciled, true, nil
}

// Re-run the exact deterministic rule. A model's independent timeline
// finding can never be cleared on the basis of this narrower check.
func reconcileNarrativeClockIssue(issue models.QualityIssue, content string) (models.QualityRecoveredIssue, bool) {
	if issue.Reviewer != "deterministic" || issue.Type != "ending_time_regression" || issue.Severity != "critical" {
		return models.QualityRecoveredIssue{}, false
	}
	paragraphs := proseStructureParagraphs(content)
	if len(paragraphs) < 3 || hasTailTimeRegression(paragraphs) {
		return models.QualityRecoveredIssue{}, false
	}
	return models.QualityRecoveredIssue{
		Location:        issue.Location,
		Requirement:     "仅依据场景叙述核对时段，排除对白并识别跨日转场后未发现章末时间倒退",
		Evidence:        truncatePromptRunes(paragraphs[len(paragraphs)-1], 320),
		OriginalMessage: issue.Message,
	}, true
}

func reconcileTransitionFormattingIssue(
	issue models.QualityIssue,
	content string,
) (models.QualityIssue, models.QualityRecoveredIssue, bool) {
	if !strings.EqualFold(strings.TrimSpace(issue.Reviewer), "logic_reviewer") ||
		!strings.EqualFold(strings.TrimSpace(issue.Severity), "critical") ||
		(!strings.EqualFold(strings.TrimSpace(issue.Type), "timeline") &&
			!strings.EqualFold(strings.TrimSpace(issue.Type), "logic")) ||
		!isTransitionFormattingOnlyLogicIssue(issue) ||
		!logicIssueHasExactQuotedEvidence(issue, "", content) {
		return issue, models.QualityRecoveredIssue{}, false
	}

	corrected := issue
	corrected.Severity = "warning"
	quotes := extractLogicIssueQuotedEvidence(issue.Message)
	return corrected, models.QualityRecoveredIssue{
		Location:        strings.TrimSpace(issue.Location),
		Requirement:     "相邻连续动作缺少额外分隔不构成硬时间线矛盾",
		Evidence:        strings.Join(quotes, " | "),
		OriginalMessage: issue.Message,
	}, true
}

func recalculateReconciledQualityReport(report *models.QualityReport) {
	if report == nil {
		return
	}
	logicIssues := make([]models.QualityIssue, 0)
	report.WorldConsistency = true
	report.CharConsistency = true
	report.TimeConsistency = true
	criticalCount := 0
	blockingCriticalCount := 0
	warningCount := 0
	for _, issue := range report.Issues {
		if strings.EqualFold(strings.TrimSpace(issue.Reviewer), "logic_reviewer") {
			logicIssues = append(logicIssues, issue)
		}
		switch strings.ToLower(strings.TrimSpace(issue.Severity)) {
		case "critical":
			criticalCount++
			if qualityIssueBlocksChapterFinalization(issue) {
				blockingCriticalCount++
			}
		case "warning":
			warningCount++
		}
	}
	applyHardConsistencyFlags(report, logicIssues)
	if report.Scores == nil {
		report.Scores = make(map[string]float64, 4)
	}
	report.Scores["logic_reviewer"] = scoreIssues(logicIssues)
	avgRoleScore := (report.Scores["editor"] + report.Scores["reader"] +
		report.Scores["logic_reviewer"] + report.Scores["anti_ai"]) / 4.0
	report.OverallScore = clampScore(
		avgRoleScore - float64(criticalCount)*0.4 - float64(warningCount)*0.1,
	)
	originalityMinimum := report.Thresholds["originality_min"]
	if originalityMinimum <= 0 {
		originalityMinimum = 0.7
	}
	report.Pass = passesShortTermQualityGate(
		blockingCriticalCount, report.OriginalityScore >= originalityMinimum,
	) && passesShortTermReadingGate(report.Scores)
}
