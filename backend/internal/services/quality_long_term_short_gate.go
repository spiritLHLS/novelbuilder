package services

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/novelbuilder/backend/internal/models"
)

type shortTermReviewGateFailure struct {
	ChapterNum   int
	OverallScore float64
	Reason       string
}

func narrativeIssuesRequiringModelReview(
	priorIssues []models.NarrativeReviewIssue,
	failures []shortTermReviewGateFailure,
) []models.NarrativeReviewIssue {
	failedChapters := make(map[int]struct{}, len(failures))
	for _, failure := range failures {
		failedChapters[failure.ChapterNum] = struct{}{}
	}
	filtered := make([]models.NarrativeReviewIssue, 0, len(priorIssues))
	for _, issue := range priorIssues {
		if issue.Type == "short_term_gate" && issue.ChapterStart == issue.ChapterEnd {
			if _, stillFailed := failedChapters[issue.ChapterStart]; !stillFailed {
				continue
			}
		}
		filtered = append(filtered, issue)
	}
	return filtered
}

func (s *QualityService) loadLongTermShortReviewGate(
	ctx context.Context,
	projectID string,
	chapterStart, chapterEnd int,
) ([]shortTermReviewGateFailure, string, error) {
	if chapterStart <= 0 || chapterEnd < chapterStart {
		return nil, "", fmt.Errorf("%w: invalid short-review range %d-%d",
			ErrInvalidNarrativeReviewRequest, chapterStart, chapterEnd)
	}
	rows, err := s.db.Query(ctx,
		`SELECT chapter.chapter_num, chapter.version, COALESCE(chapter.quality_report,'{}'),
		        `+shortReviewEvidenceMinimumRevisionSQL("chapter")+`,
		        chapter.status, COALESCE(chapter.post_process_status,'not_required')
		 FROM chapters chapter
		 JOIN projects project ON project.id=chapter.project_id
		 WHERE chapter.project_id=$1 AND chapter.chapter_num BETWEEN $2 AND $3
		 ORDER BY chapter.chapter_num`,
		projectID, chapterStart, chapterEnd,
	)
	if err != nil {
		return nil, "", fmt.Errorf("load long-term short-review gate: %w", err)
	}
	defer rows.Close()

	failures := make([]shortTermReviewGateFailure, 0)
	allGateState := make([]string, 0, chapterEnd-chapterStart+1)
	expectedChapterNum := chapterStart
	rowCount := 0
	for rows.Next() {
		var chapterNum, chapterVersion int
		var qualityRevision int64
		var status, postProcessStatus string
		var raw json.RawMessage
		if err := rows.Scan(
			&chapterNum, &chapterVersion, rawJSONScanner{dst: &raw}, &qualityRevision,
			&status, &postProcessStatus,
		); err != nil {
			return nil, "", fmt.Errorf("scan long-term short-review gate: %w", err)
		}
		rowCount++
		if chapterNum != expectedChapterNum {
			return nil, "", fmt.Errorf("%w: chapter %d is missing from review range %d-%d",
				ErrNarrativeReviewPrerequisiteIncomplete, expectedChapterNum, chapterStart, chapterEnd)
		}
		expectedChapterNum++
		if status != "approved" {
			return nil, "", fmt.Errorf("%w: chapter %d status is %q, want approved",
				ErrNarrativeReviewPrerequisiteIncomplete, chapterNum, status)
		}
		if postProcessStatus != "completed" {
			return nil, "", fmt.Errorf("%w: chapter %d post-processing status is %q, want completed",
				ErrNarrativeReviewPrerequisiteIncomplete, chapterNum, postProcessStatus)
		}
		var report models.QualityReport
		if err := json.Unmarshal(raw, &report); err != nil {
			return nil, "", fmt.Errorf("%w: decode current short review for chapter %d: %v",
				ErrNarrativeReviewPrerequisiteIncomplete, chapterNum, err)
		}
		if !qualityReportReviewedForVersionAtRevision(&report, chapterVersion, qualityRevision) {
			return nil, "", fmt.Errorf("%w: approved chapter %d lacks a current complete short-term review",
				ErrNarrativeReviewPrerequisiteIncomplete, chapterNum)
		}
		state := fmt.Sprintf("%d:%d:%t:%.4f:%t", chapterNum, chapterVersion, report.Pass,
			report.OverallScore, report.GenerationControl != nil && report.GenerationControl.Paused)
		allGateState = append(allGateState, state)
		if qualityReportPassesApprovalAtRevision(&report, chapterVersion, qualityRevision) {
			continue
		}
		reason := fmt.Sprintf("总分 %.2f，pass=%t", report.OverallScore, report.Pass)
		if report.GenerationControl != nil && report.GenerationControl.Paused {
			reason += "，生成门禁暂停"
		}
		failures = append(failures, shortTermReviewGateFailure{
			ChapterNum: chapterNum, OverallScore: report.OverallScore, Reason: reason,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("iterate long-term short-review gate: %w", err)
	}
	expectedCount := chapterEnd - chapterStart + 1
	if rowCount != expectedCount {
		return nil, "", fmt.Errorf("%w: review range %d-%d contains %d of %d chapters",
			ErrNarrativeReviewPrerequisiteIncomplete, chapterStart, chapterEnd, rowCount, expectedCount)
	}
	digest := sha256.Sum256([]byte(strings.Join(allGateState, "\n")))
	var evidence strings.Builder
	evidence.WriteString(fmt.Sprintf(
		"范围内短审状态哈希：%s；当前短审失败：%d章。",
		hex.EncodeToString(digest[:]), len(failures),
	))
	for index, failure := range failures {
		if index == 60 {
			evidence.WriteString(fmt.Sprintf("\n其余%d章失败状态仅计入完整哈希。", len(failures)-index))
			break
		}
		evidence.WriteString(fmt.Sprintf("\n第%d章：%s", failure.ChapterNum, failure.Reason))
	}
	return failures, evidence.String(), nil
}

func reconcileShortTermGateInNarrativeResult(
	result *narrativeReviewLLMResult,
	priorIssues []models.NarrativeReviewIssue,
	failures []shortTermReviewGateFailure,
	reviewChapterEnd int,
) {
	if result == nil {
		return
	}
	priorByChapter := make(map[int]models.NarrativeReviewIssue)
	for _, issue := range priorIssues {
		if issue.Type == "short_term_gate" && issue.ChapterStart == issue.ChapterEnd {
			priorByChapter[issue.ChapterStart] = issue
		}
	}
	openByTrackingID := make(map[string]int)
	for index, issue := range result.Issues {
		if issue.TrackingID != "" {
			openByTrackingID[issue.TrackingID] = index
		}
	}
	failedChapters := make(map[int]struct{}, len(failures))
	failedTrackingIDs := make(map[string]struct{})
	for _, failure := range failures {
		failedChapters[failure.ChapterNum] = struct{}{}
		issue, existed := priorByChapter[failure.ChapterNum]
		if !existed {
			issue = models.NarrativeReviewIssue{
				ChapterStart: failure.ChapterNum,
				ChapterEnd:   failure.ChapterNum,
			}
		}
		openIndex, retained := openByTrackingID[issue.TrackingID]
		if retained && issue.TrackingID != "" {
			issue = result.Issues[openIndex]
		} else if existed {
			issue.Lifecycle = "ongoing"
			issue.LastSeenChapter = reviewChapterEnd
			issue.OccurrenceCount = max(1, issue.OccurrenceCount) + 1
		}
		issue.Type = "short_term_gate"
		issue.Severity = "critical"
		issue.Evidence = fmt.Sprintf("short_term_gate:chapter=%d;%s", failure.ChapterNum, failure.Reason)
		issue.Message = fmt.Sprintf("第%d章当前短期审查未通过", failure.ChapterNum)
		issue.Suggestion = "修订该章并重新完成四角色短期审查后，再重跑长期检查点"
		issue.CanFixForward = false
		issue.ChapterStart = failure.ChapterNum
		issue.ChapterEnd = failure.ChapterNum
		if retained && issue.TrackingID != "" {
			result.Issues[openIndex] = issue
		} else {
			result.Issues = append(result.Issues, issue)
		}
		if issue.TrackingID != "" {
			failedTrackingIDs[issue.TrackingID] = struct{}{}
		}
	}
	keptResolutions := result.ResolvedIssues[:0]
	for _, resolution := range result.ResolvedIssues {
		if _, stillFailed := failedTrackingIDs[resolution.TrackingID]; !stillFailed {
			keptResolutions = append(keptResolutions, resolution)
		}
	}
	result.ResolvedIssues = keptResolutions

	// A short-term gate is a deterministic fact derived from the current chapter
	// report. Once that report passes, an older gate must close even if the model
	// mistakenly carries it forward. Conversely, the model cannot invent a gate
	// for a chapter whose current short review passed.
	keptIssues := result.Issues[:0]
	for _, issue := range result.Issues {
		if issue.Type != "short_term_gate" || issue.ChapterStart != issue.ChapterEnd {
			keptIssues = append(keptIssues, issue)
			continue
		}
		if _, stillFailed := failedChapters[issue.ChapterStart]; stillFailed {
			keptIssues = append(keptIssues, issue)
		}
	}
	result.Issues = keptIssues

	resolvedIndex := make(map[string]int, len(result.ResolvedIssues))
	for index, resolution := range result.ResolvedIssues {
		if trackingID := strings.TrimSpace(resolution.TrackingID); trackingID != "" {
			resolvedIndex[trackingID] = index
		}
	}
	for chapterNum, issue := range priorByChapter {
		if _, stillFailed := failedChapters[chapterNum]; stillFailed {
			continue
		}
		trackingID := strings.TrimSpace(issue.TrackingID)
		if trackingID == "" {
			continue
		}
		resolution := models.NarrativeReviewResolution{
			TrackingID:        trackingID,
			ResolvedAtChapter: reviewChapterEnd,
			Evidence: fmt.Sprintf(
				"short_term_gate:chapter=%d;当前版本已完成四角色短期审查并通过确定性门禁",
				chapterNum,
			),
		}
		if index, exists := resolvedIndex[trackingID]; exists {
			result.ResolvedIssues[index] = resolution
			continue
		}
		resolvedIndex[trackingID] = len(result.ResolvedIssues)
		result.ResolvedIssues = append(result.ResolvedIssues, resolution)
	}
}
