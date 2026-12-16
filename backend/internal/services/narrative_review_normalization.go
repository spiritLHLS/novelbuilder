package services

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/novelbuilder/backend/internal/models"
)

var narrativeChapterReferencePattern = regexp.MustCompile(`第\s*(\d+)\s*章`)
var explicitHistoricalEditPattern = regexp.MustCompile(`(?:在|将|把|修改|重写|改写|补写|扩展)\s*第\s*\d+\s*章`)
var imperativeHistoricalChapterPattern = regexp.MustCompile(`(?:必须|需要|需|应当|应该|务必)(?:回到)?(?:在)?\s*第\s*\d+\s*章`)
var historicalSceneEditPattern = regexp.MustCompile(`(?:在|将|把)[^。；\n]{1,100}(?:时|场景|段落|开头|结尾|章末|前文|此前|已写)[^。；\n]{0,50}(?:增加|添加|补充|修改|重写|改写|插入|删除|扩展)`)

func cleanNarrativeCarryForward(
	items []string,
	issues []models.NarrativeReviewIssue,
	chapterEnd int,
) []string {
	for i := range issues {
		if issues[i].CanFixForward && isBackwardOnlyNarrativeInstruction(issues[i].Suggestion, chapterEnd) {
			issues[i].CanFixForward = false
		}
	}
	seen := make(map[string]struct{}, len(items))
	cleaned := make([]string, 0, min(12, len(items)))
	for _, item := range items {
		item = truncatePromptRunes(item, 500)
		if item == "" || isBackwardOnlyNarrativeInstruction(item, chapterEnd) {
			continue
		}
		key := strings.ToLower(item)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		cleaned = append(cleaned, item)
		if len(cleaned) == 12 {
			break
		}
	}
	return cleaned
}

func isBackwardOnlyNarrativeInstruction(text string, chapterEnd int) bool {
	text = strings.TrimSpace(text)
	if text == "" {
		return false
	}
	for _, marker := range []string{"回改旧章", "修改已写", "重写已写", "回头修改", "回溯修改"} {
		if strings.Contains(text, marker) {
			return true
		}
	}
	matches := narrativeChapterReferencePattern.FindAllStringSubmatch(text, -1)
	allHistorical := true
	for _, match := range matches {
		chapterNum, err := strconv.Atoi(match[1])
		if err == nil && chapterNum > chapterEnd {
			allHistorical = false
			break
		}
	}
	if len(matches) > 0 && !allHistorical {
		return false
	}
	// An explicit command to edit a completed chapter remains backward-only
	// even if the same sentence also mentions future work.
	if len(matches) > 0 && explicitHistoricalEditPattern.MatchString(text) {
		return true
	}
	if len(matches) > 0 && imperativeHistoricalChapterPattern.MatchString(text) {
		return true
	}
	for _, futureMarker := range []string{"后续", "下一章", "下章", "未来", "接下来", "今后", "后文"} {
		if strings.Contains(text, futureMarker) {
			return false
		}
	}
	if historicalSceneEditPattern.MatchString(text) {
		return true
	}
	if len(matches) == 0 {
		return false
	}
	for _, marker := range []string{"增加", "补充", "修改", "重写", "改写", "提前", "插入", "删除", "回改", "补写", "扩展"} {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

func normalizeVolumeEndNarrativeResult(result *narrativeReviewLLMResult) {
	if result == nil {
		return
	}
	for i := range result.Issues {
		issue := &result.Issues[i]
		if issue.Type != "volume_structure" {
			continue
		}
		combined := issue.Message + "\n" + issue.Evidence
		for _, marker := range []string{"未达到", "尚未完成", "未完成", "未兑现", "延后", "缺失"} {
			if strings.Contains(combined, marker) {
				if issue.Severity == "info" {
					issue.Severity = "warning"
				}
				issue.CanFixForward = false
				break
			}
		}
	}
	filtered := result.CarryForward[:0]
	for _, item := range result.CarryForward {
		if strings.Contains(item, "卷结束前") && !strings.Contains(item, "下一卷结束前") {
			continue
		}
		filtered = append(filtered, item)
	}
	result.CarryForward = filtered
}
