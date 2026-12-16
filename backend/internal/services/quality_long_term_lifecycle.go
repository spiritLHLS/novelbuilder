package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
)

const narrativeIssueLifecycleEvidenceRunes = 10_000

var narrativeResolutionChapterPattern = regexp.MustCompile(`第\s*([0-9]{1,7})\s*章`)

func prepareNarrativeIssueTracking(issues []models.NarrativeReviewIssue, chapterEnd int) {
	for i := range issues {
		issue := &issues[i]
		if strings.TrimSpace(issue.TrackingID) == "" {
			issue.TrackingID = uuid.NewString()
		}
		if issue.FirstSeenChapter <= 0 {
			issue.FirstSeenChapter = chapterEnd
		}
		if issue.LastSeenChapter < issue.FirstSeenChapter {
			issue.LastSeenChapter = chapterEnd
		}
		if issue.OccurrenceCount <= 0 {
			issue.OccurrenceCount = 1
		}
		if strings.TrimSpace(issue.Lifecycle) == "" {
			issue.Lifecycle = "new"
		}
	}
}

func (s *QualityService) loadPriorNarrativeIssues(
	ctx context.Context,
	projectID, scopeKey string,
	chapterEnd int,
	existing *models.NarrativeReviewReport,
	resolvedTrackingIDs []string,
) ([]models.NarrativeReviewIssue, error) {
	priorEnd := 0
	issues := make([]models.NarrativeReviewIssue, 0)
	resolved := make(map[string]struct{}, len(resolvedTrackingIDs))
	for _, trackingID := range resolvedTrackingIDs {
		if trackingID = strings.TrimSpace(trackingID); trackingID != "" {
			resolved[trackingID] = struct{}{}
		}
	}
	seen := make(map[string]struct{})
	appendIssues := func(incoming []models.NarrativeReviewIssue, seenAt int) {
		prepareNarrativeIssueTracking(incoming, seenAt)
		for _, issue := range incoming {
			trackingID := strings.TrimSpace(issue.TrackingID)
			if _, closed := resolved[trackingID]; closed {
				continue
			}
			if _, duplicate := seen[trackingID]; duplicate {
				continue
			}
			seen[trackingID] = struct{}{}
			issues = append(issues, issue)
		}
	}

	var priorRaw json.RawMessage
	priorErr := s.db.QueryRow(ctx,
		`SELECT chapter_end, issues
		 FROM narrative_reviews
		 WHERE project_id=$1 AND scope_key=$2 AND chapter_end<$3
	   AND `+narrativeReviewEvidenceCurrentSQL("narrative_reviews")+`
		 ORDER BY chapter_end DESC, updated_at DESC, id DESC LIMIT 1`,
		projectID, scopeKey, chapterEnd,
	).Scan(&priorEnd, rawJSONScanner{dst: &priorRaw})
	if priorErr != nil && !errors.Is(priorErr, database.ErrNoRows) {
		return nil, fmt.Errorf("load prior long-term issue state: %w", priorErr)
	}
	if existing != nil {
		appendIssues(append([]models.NarrativeReviewIssue(nil), existing.Issues...), existing.ChapterEnd)
	} else if priorErr == nil {
		var priorIssues []models.NarrativeReviewIssue
		if err := json.Unmarshal(priorRaw, &priorIssues); err != nil {
			return nil, fmt.Errorf("decode prior long-term issue state: %w", err)
		}
		appendIssues(priorIssues, priorEnd)
	}

	// A volume closes only once, so its unresolved findings move into the next
	// global checkpoint after the previous global boundary. From then on the
	// global report carries the same tracking IDs until they are resolved.
	if scopeKey == "global" && priorEnd < chapterEnd {
		rows, err := s.db.Query(ctx,
			`WITH ranked AS (
			   SELECT chapter_end, issues,
			          ROW_NUMBER() OVER (
			            PARTITION BY scope_key ORDER BY chapter_end DESC, updated_at DESC, id DESC
			          ) AS scope_rank
	   FROM narrative_reviews
	   WHERE project_id=$1 AND scope='volume'
	     AND `+narrativeReviewEvidenceCurrentSQL("narrative_reviews")+`
			     AND chapter_end>$2 AND chapter_end<=$3
			 )
			 SELECT chapter_end, issues FROM ranked WHERE scope_rank=1 ORDER BY chapter_end`,
			projectID, priorEnd, chapterEnd)
		if err != nil {
			return nil, fmt.Errorf("load volume issues for global review: %w", err)
		}
		for rows.Next() {
			var volumeEnd int
			var raw json.RawMessage
			if err := rows.Scan(&volumeEnd, rawJSONScanner{dst: &raw}); err != nil {
				rows.Close()
				return nil, fmt.Errorf("scan volume issues for global review: %w", err)
			}
			var volumeIssues []models.NarrativeReviewIssue
			if err := json.Unmarshal(raw, &volumeIssues); err != nil {
				rows.Close()
				return nil, fmt.Errorf("decode volume issues for global review: %w", err)
			}
			appendIssues(volumeIssues, volumeEnd)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("iterate volume issues for global review: %w", err)
		}
		rows.Close()
	}
	return issues, nil
}

func (s *QualityService) loadPriorNarrativeResolvedTrackingIDs(
	ctx context.Context,
	projectID, scopeKey string,
	chapterEnd int,
	existing *models.NarrativeReviewReport,
) ([]string, error) {
	if existing != nil {
		return append([]string(nil), existing.ResolvedTrackingIDs...), nil
	}
	var raw json.RawMessage
	err := s.db.QueryRow(ctx,
		`SELECT resolved_tracking_ids
		 FROM narrative_reviews
		 WHERE project_id=$1 AND scope_key=$2 AND chapter_end<$3
	   AND `+narrativeReviewEvidenceCurrentSQL("narrative_reviews")+`
		 ORDER BY chapter_end DESC, updated_at DESC, id DESC LIMIT 1`,
		projectID, scopeKey, chapterEnd,
	).Scan(rawJSONScanner{dst: &raw})
	if errors.Is(err, database.ErrNoRows) {
		return []string{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load prior resolved long-term issue IDs: %w", err)
	}
	var trackingIDs []string
	if err := json.Unmarshal(raw, &trackingIDs); err != nil {
		return nil, fmt.Errorf("decode prior resolved long-term issue IDs: %w", err)
	}
	return trackingIDs, nil
}

func mergeNarrativeResolvedTrackingIDs(
	prior []string,
	resolved []models.NarrativeReviewResolution,
) []string {
	seen := make(map[string]struct{}, len(prior)+len(resolved))
	merged := make([]string, 0, len(prior)+len(resolved))
	appendID := func(trackingID string) {
		trackingID = strings.TrimSpace(trackingID)
		if trackingID == "" {
			return
		}
		if _, exists := seen[trackingID]; exists {
			return
		}
		seen[trackingID] = struct{}{}
		merged = append(merged, trackingID)
	}
	for _, trackingID := range prior {
		appendID(trackingID)
	}
	for _, resolution := range resolved {
		appendID(resolution.TrackingID)
	}
	return merged
}

func excludeOpenNarrativeTrackingIDs(
	resolved []string,
	openIssues []models.NarrativeReviewIssue,
) []string {
	open := make(map[string]struct{}, len(openIssues))
	for _, issue := range openIssues {
		if trackingID := strings.TrimSpace(issue.TrackingID); trackingID != "" {
			open[trackingID] = struct{}{}
		}
	}
	filtered := resolved[:0]
	for _, trackingID := range resolved {
		if _, stillOpen := open[strings.TrimSpace(trackingID)]; !stillOpen {
			filtered = append(filtered, trackingID)
		}
	}
	return filtered
}

func renderNarrativeIssueLifecycle(issues []models.NarrativeReviewIssue) string {
	if len(issues) == 0 {
		return ""
	}
	var evidence strings.Builder
	evidence.WriteString("以下问题来自同一审查范围的上一检查点。每个问题必须在本次返回中二选一：保留原 tracking_id 继续列入 issues，或在 resolved_issues 中用具体新证据关闭。不得静默丢弃。\n")
	for _, issue := range issues {
		evidence.WriteString(fmt.Sprintf(
			"- tracking_id=%s；首见第%d章；最近第%d章；累计%d次；[%s/%s]证据：%s；问题：%s；建议：%s；可向前修复：%t\n",
			issue.TrackingID, issue.FirstSeenChapter, issue.LastSeenChapter,
			issue.OccurrenceCount, issue.Severity, issue.Type,
			truncatePromptRunes(issue.Evidence, 400), truncatePromptRunes(issue.Message, 600),
			truncatePromptRunes(issue.Suggestion, 600), issue.CanFixForward,
		))
	}
	return strings.TrimSpace(evidence.String())
}

func composeNarrativeReviewEvidence(baseEvidence string, priorIssues []models.NarrativeReviewIssue) string {
	lifecycle := renderNarrativeIssueLifecycle(priorIssues)
	if lifecycle == "" {
		return baseEvidence
	}
	lifecycle = truncatePromptRunesBalanced(lifecycle, narrativeIssueLifecycleEvidenceRunes)
	prefix := "【长期问题闭环账本】\n" + lifecycle + "\n\n"
	remaining := longTermReviewEvidenceMaxRunes - len([]rune(prefix))
	if remaining <= 0 {
		return truncatePromptRunesBalanced(prefix, longTermReviewEvidenceMaxRunes)
	}
	return prefix + truncatePromptRunesBalanced(baseEvidence, remaining)
}

// mergeNarrativeReviewIssue folds a model's repeated rendering of the same
// tracking ID into one issue. Models occasionally repeat a finding while
// elaborating its evidence; treating that harmless response-shape error as a
// task failure used to strand an otherwise valid long-term checkpoint.
func mergeNarrativeReviewIssue(primary *models.NarrativeReviewIssue, duplicate models.NarrativeReviewIssue) {
	if primary == nil {
		return
	}
	if strings.TrimSpace(primary.Type) == "" {
		primary.Type = duplicate.Type
	}
	if narrativeIssueSeverityRank(duplicate.Severity) > narrativeIssueSeverityRank(primary.Severity) {
		primary.Severity = duplicate.Severity
	}
	if primary.ChapterStart <= 0 || (duplicate.ChapterStart > 0 && duplicate.ChapterStart < primary.ChapterStart) {
		primary.ChapterStart = duplicate.ChapterStart
	}
	if duplicate.ChapterEnd > primary.ChapterEnd {
		primary.ChapterEnd = duplicate.ChapterEnd
	}
	primary.CanFixForward = primary.CanFixForward || duplicate.CanFixForward
	primary.OccurrenceCount = max(primary.OccurrenceCount, duplicate.OccurrenceCount)
	if primary.FirstSeenChapter <= 0 || (duplicate.FirstSeenChapter > 0 && duplicate.FirstSeenChapter < primary.FirstSeenChapter) {
		primary.FirstSeenChapter = duplicate.FirstSeenChapter
	}
	if duplicate.LastSeenChapter > primary.LastSeenChapter {
		primary.LastSeenChapter = duplicate.LastSeenChapter
	}
	mergeNarrativeIssueField(&primary.Evidence, duplicate.Evidence, 1_200)
	mergeNarrativeIssueField(&primary.Message, duplicate.Message, 1_600)
	mergeNarrativeIssueField(&primary.Suggestion, duplicate.Suggestion, 1_600)
}

func mergeNarrativeIssueField(primary *string, duplicate string, limit int) {
	if primary == nil {
		return
	}
	left := strings.TrimSpace(*primary)
	right := strings.TrimSpace(duplicate)
	if right == "" || right == left || strings.Contains(left, right) {
		return
	}
	if left == "" {
		*primary = truncatePromptRunes(right, limit)
		return
	}
	*primary = truncatePromptRunes(left+"；"+right, limit)
}

func narrativeIssueSeverityRank(severity string) int {
	switch strings.ToLower(strings.TrimSpace(severity)) {
	case "critical":
		return 4
	case "error":
		return 3
	case "warning":
		return 2
	case "info":
		return 1
	default:
		return 0
	}
}

func reconcileNarrativeIssueLifecycle(
	result *narrativeReviewLLMResult,
	priorIssues []models.NarrativeReviewIssue,
	chapterStart int,
	chapterEnd int,
	baseEvidence string,
) error {
	priorByID := make(map[string]models.NarrativeReviewIssue, len(priorIssues))
	for _, issue := range priorIssues {
		trackingID := strings.TrimSpace(issue.TrackingID)
		if trackingID == "" {
			return errors.New("prior long-term issue is missing tracking_id")
		}
		if _, exists := priorByID[trackingID]; exists {
			return fmt.Errorf("prior long-term issue contains duplicate tracking_id %s", trackingID)
		}
		priorByID[trackingID] = issue
	}

	// Collapse duplicate IDs before lifecycle normalization. The first issue
	// keeps the durable identity and subsequent copies contribute their distinct
	// evidence/messages. Prior/database duplicates remain strict errors above.
	collapsedIssues := make([]models.NarrativeReviewIssue, 0, len(result.Issues))
	resultIssueIndex := make(map[string]int, len(result.Issues))
	for _, incoming := range result.Issues {
		trackingID := strings.TrimSpace(incoming.TrackingID)
		if trackingID == "" {
			collapsedIssues = append(collapsedIssues, incoming)
			continue
		}
		if index, exists := resultIssueIndex[trackingID]; exists {
			mergeNarrativeReviewIssue(&collapsedIssues[index], incoming)
			continue
		}
		resultIssueIndex[trackingID] = len(collapsedIssues)
		collapsedIssues = append(collapsedIssues, incoming)
	}
	result.Issues = collapsedIssues

	accounted := make(map[string]struct{}, len(priorIssues))
	for i := range result.Issues {
		issue := &result.Issues[i]
		trackingID := strings.TrimSpace(issue.TrackingID)
		if trackingID == "" {
			issue.TrackingID = uuid.NewString()
			issue.Lifecycle = "new"
			issue.FirstSeenChapter = chapterEnd
			issue.LastSeenChapter = chapterEnd
			issue.OccurrenceCount = 1
			continue
		}
		prior, exists := priorByID[trackingID]
		if !exists {
			// A reviewer can see reports from another scope in the evidence
			// packet and copy that scope's ID into a new volume report. It is
			// not valid to link the issue across scopes, but the issue itself
			// still has evidence and must not discard the whole review. Treat
			// it as a new issue and assign a local durable ID. Resolutions stay
			// strict below because closing an unknown ID would fabricate a
			// lifecycle transition.
			issue.TrackingID = uuid.NewString()
			issue.Lifecycle = "new"
			issue.FirstSeenChapter = chapterEnd
			issue.LastSeenChapter = chapterEnd
			issue.OccurrenceCount = 1
			continue
		}
		accounted[trackingID] = struct{}{}
		issue.TrackingID = trackingID
		issue.Lifecycle = "ongoing"
		issue.FirstSeenChapter = prior.FirstSeenChapter
		if issue.FirstSeenChapter <= 0 {
			issue.FirstSeenChapter = prior.LastSeenChapter
		}
		issue.LastSeenChapter = chapterEnd
		issue.OccurrenceCount = max(1, prior.OccurrenceCount) + 1
	}

	seenResolutions := make(map[string]struct{}, len(result.ResolvedIssues))
	normalizedResolutions := make([]models.NarrativeReviewResolution, 0, len(result.ResolvedIssues))
	for _, resolution := range result.ResolvedIssues {
		trackingID := strings.TrimSpace(resolution.TrackingID)
		if _, exists := priorByID[trackingID]; !exists {
			// Historical reports from another scope are part of the evidence
			// packet. Ignore attempts to close one of their IDs here instead of
			// fabricating a local transition or aborting the generation task.
			continue
		}
		if _, stillOpen := accounted[trackingID]; stillOpen {
			return fmt.Errorf("long-term review both retained and resolved tracking_id %s", trackingID)
		}
		if _, duplicate := seenResolutions[trackingID]; duplicate {
			return fmt.Errorf("long-term review repeated resolution for tracking_id %s", trackingID)
		}
		resolution.Evidence = truncatePromptRunes(resolution.Evidence, 1_000)
		if resolution.Evidence == "" {
			return fmt.Errorf("long-term review resolution for tracking_id %s lacks evidence", trackingID)
		}
		if err := validateNarrativeResolutionEvidence(
			resolution.Evidence, baseEvidence, priorByID[trackingID], chapterStart, chapterEnd,
		); err != nil {
			return fmt.Errorf("long-term review resolution for tracking_id %s: %w", trackingID, err)
		}
		resolution.TrackingID = trackingID
		resolution.ResolvedAtChapter = chapterEnd
		seenResolutions[trackingID] = struct{}{}
		accounted[trackingID] = struct{}{}
		normalizedResolutions = append(normalizedResolutions, resolution)
	}
	result.ResolvedIssues = normalizedResolutions

	for trackingID := range priorByID {
		if _, exists := accounted[trackingID]; !exists {
			return fmt.Errorf("long-term review silently dropped unresolved tracking_id %s", trackingID)
		}
	}
	return nil
}

func validateNarrativeResolutionEvidence(
	resolution, evidencePacket string,
	prior models.NarrativeReviewIssue,
	chapterStart, chapterEnd int,
) error {
	matches := narrativeResolutionChapterPattern.FindAllStringSubmatch(resolution, -1)
	minimumChapter := max(chapterStart, prior.LastSeenChapter+1)
	// A forced rerun of the same checkpoint may be reviewing rewritten evidence
	// at the same chapter boundary.
	if prior.LastSeenChapter >= chapterEnd {
		minimumChapter = chapterStart
	}
	anchored := false
	for _, match := range matches {
		chapter, err := strconv.Atoi(match[1])
		if err == nil && chapter >= minimumChapter && chapter <= chapterEnd {
			anchored = true
			break
		}
	}
	if !anchored {
		return fmt.Errorf("evidence must cite a chapter between %d and %d", minimumChapter, chapterEnd)
	}

	claim := narrativeResolutionChapterPattern.ReplaceAllString(strings.ToLower(resolution), "")
	for _, generic := range []string{
		"已经", "问题", "修复", "解决", "兑现", "证据", "表明", "说明", "当前", "章节", "状态", "明确",
	} {
		claim = strings.ReplaceAll(claim, generic, "")
	}
	claimRunes := []rune(normalizeNarrativeGroundingText(claim))
	if len(claimRunes) < 4 {
		return errors.New("evidence is too vague to ground in the current review packet")
	}
	packet := normalizeNarrativeGroundingText(evidencePacket)
	for index := 0; index+4 <= len(claimRunes); index++ {
		if strings.Contains(packet, string(claimRunes[index:index+4])) {
			return nil
		}
	}
	return errors.New("evidence does not contain a concrete phrase from the current review packet")
}

func normalizeNarrativeGroundingText(value string) string {
	var normalized strings.Builder
	for _, char := range strings.ToLower(value) {
		if unicode.IsLetter(char) || unicode.IsNumber(char) {
			normalized.WriteRune(char)
		}
	}
	return normalized.String()
}
