package services

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/novelbuilder/backend/internal/models"
)

type targetedParagraphBlock struct {
	text      string
	separator bool
	protected bool
}

// normalizeTargetedProseParagraphContract repairs only layout after the model
// has completed a constrained prose revision. Removing adjacent paragraph
// boundaries is meaning-preserving: words and ordering stay byte-for-byte
// intact, while dialogue, scene, and exact ending boundaries receive priority.
func normalizeTargetedProseParagraphContract(
	content string,
	constraints *models.ChapterManuscriptConstraints,
) string {
	content = strings.TrimSpace(strings.ReplaceAll(content, "\r\n", "\n"))
	if constraints == nil || constraints.ParagraphsMax <= 0 {
		return content
	}

	blocks := make([]targetedParagraphBlock, 0)
	paragraphCount := 0
	for _, raw := range splitNarrativeParagraphs(content) {
		paragraph := strings.TrimSpace(raw)
		if paragraph == "" {
			continue
		}
		if paragraph == "***" {
			blocks = append(blocks, targetedParagraphBlock{text: paragraph, separator: true})
			continue
		}
		blocks = append(blocks, targetedParagraphBlock{text: paragraph})
		paragraphCount++
	}
	if paragraphCount <= constraints.ParagraphsMax {
		return content
	}

	narrativeIndexes := make([]int, 0, paragraphCount)
	for index := range blocks {
		if !blocks[index].separator {
			narrativeIndexes = append(narrativeIndexes, index)
		}
	}
	if strings.TrimSpace(constraints.RequiredFinalParagraph) != "" && len(narrativeIndexes) > 0 {
		blocks[narrativeIndexes[len(narrativeIndexes)-1]].protected = true
	}
	if (len(constraints.RequiredPenultimateTerms) > 0 ||
		len(constraints.ForbiddenPenultimateTerms) > 0) && len(narrativeIndexes) > 1 {
		blocks[narrativeIndexes[len(narrativeIndexes)-2]].protected = true
	}

	for paragraphCount > constraints.ParagraphsMax {
		bestIndex := -1
		bestCost := int(^uint(0) >> 1)
		for index := 0; index+1 < len(blocks); index++ {
			left, right := blocks[index], blocks[index+1]
			if left.separator || right.separator || left.protected || right.protected {
				continue
			}
			cost := targetedParagraphMergeCost(left.text, right.text, index == 0, index+1 == len(blocks)-1)
			if cost < bestCost {
				bestIndex, bestCost = index, cost
			}
		}
		if bestIndex < 0 {
			break
		}
		blocks[bestIndex].text = joinTargetedNarrativeParagraphs(
			blocks[bestIndex].text, blocks[bestIndex+1].text,
		)
		blocks = append(blocks[:bestIndex+1], blocks[bestIndex+2:]...)
		paragraphCount--
	}

	result := make([]string, 0, len(blocks))
	for _, block := range blocks {
		if block.text != "" {
			result = append(result, block.text)
		}
	}
	return strings.Join(result, "\n\n")
}

func targetedParagraphMergeCost(left, right string, first, last bool) int {
	combined := utf8.RuneCountInString(left) + utf8.RuneCountInString(right)
	cost := combined * 100
	if targetedParagraphStartsDialogue(right) {
		cost += 30_000
	}
	if targetedParagraphEndsDialogue(left) {
		cost += 20_000
	}
	if containsManuscriptDialogueQuote(left) && containsManuscriptDialogueQuote(right) {
		cost += 20_000
	}
	if targetedParagraphStartsSceneTransition(right) {
		cost += 40_000
	}
	if first || last {
		cost += 25_000
	}
	if combined > 500 {
		cost += (combined - 500) * 1_000
	}
	return cost
}

func targetedParagraphStartsDialogue(paragraph string) bool {
	paragraph = strings.TrimSpace(paragraph)
	return strings.HasPrefix(paragraph, "“") || strings.HasPrefix(paragraph, "\"") ||
		strings.HasPrefix(paragraph, "「") || strings.HasPrefix(paragraph, "『") ||
		strings.HasPrefix(paragraph, "‘")
}

func targetedParagraphEndsDialogue(paragraph string) bool {
	paragraph = strings.TrimSpace(strings.TrimRight(paragraph, "。！？!?；;"))
	return strings.HasSuffix(paragraph, "”") || strings.HasSuffix(paragraph, "\"") ||
		strings.HasSuffix(paragraph, "」") || strings.HasSuffix(paragraph, "』") ||
		strings.HasSuffix(paragraph, "’")
}

func targetedParagraphStartsSceneTransition(paragraph string) bool {
	paragraph = strings.TrimSpace(paragraph)
	for _, prefix := range []string{
		"与此同时", "另一边", "另一面", "另一处", "次日", "第二天", "翌日",
		"几天后", "几日后", "当天夜里", "入夜后", "天亮后", "黎明时",
	} {
		if strings.HasPrefix(paragraph, prefix) {
			return true
		}
	}
	return false
}

func joinTargetedNarrativeParagraphs(left, right string) string {
	left = strings.TrimSpace(left)
	right = strings.TrimSpace(right)
	if left == "" {
		return right
	}
	if right == "" {
		return left
	}
	last, _ := utf8.DecodeLastRuneInString(left)
	first, _ := utf8.DecodeRuneInString(right)
	if (unicode.IsLetter(last) || unicode.IsNumber(last)) &&
		(unicode.IsLetter(first) || unicode.IsNumber(first)) && last < utf8.RuneSelf && first < utf8.RuneSelf {
		return left + " " + right
	}
	return left + right
}

const (
	qualityRetryContextPrefix         = "上一版未通过质量检查。"
	qualityRetryOriginalContextMarker = "原始创作约束（修复上述问题时仍须遵守）："
)

func decodeChapterGenerationRequest(raw json.RawMessage) (models.GenerateChapterRequest, error) {
	var envelope struct {
		Request json.RawMessage `json:"request"`
	}
	if len(raw) == 0 || string(raw) == "null" {
		return models.GenerateChapterRequest{}, nil
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return models.GenerateChapterRequest{}, fmt.Errorf("decode chapter generation metadata: %w", err)
	}
	if len(envelope.Request) == 0 || string(envelope.Request) == "null" {
		return models.GenerateChapterRequest{}, nil
	}
	var req models.GenerateChapterRequest
	if err := json.Unmarshal(envelope.Request, &req); err != nil {
		return models.GenerateChapterRequest{}, fmt.Errorf("decode chapter generation request: %w", err)
	}
	return req, nil
}

func chapterGenerationReviewContract(req models.GenerateChapterRequest) string {
	var sections []string
	if hint := originalChapterContextHint(req.ContextHint); hint != "" {
		sections = append(sections, "本次人工/任务特别方向：\n"+truncatePromptRunes(hint, 8_000))
	}
	if constraints := formatChapterManuscriptConstraints(req.ManuscriptConstraints); constraints != "" {
		sections = append(sections, "本次机器可核验正文边界：\n"+constraints)
	}
	return strings.Join(sections, "\n")
}

func originalChapterContextHint(hint string) string {
	hint = strings.TrimSpace(hint)
	if hint == "" {
		return ""
	}
	if marker := strings.LastIndex(hint, qualityRetryOriginalContextMarker); marker >= 0 {
		return strings.TrimSpace(hint[marker+len(qualityRetryOriginalContextMarker):])
	}
	if strings.HasPrefix(hint, qualityRetryContextPrefix) {
		return ""
	}
	return hint
}

func detectChapterManuscriptConstraintIssues(
	content string,
	constraints *models.ChapterManuscriptConstraints,
) []models.QualityIssue {
	if constraints == nil {
		return nil
	}
	content = strings.TrimSpace(strings.ReplaceAll(content, "\r\n", "\n"))
	paragraphs := splitNarrativeParagraphs(content)
	kept := paragraphs[:0]
	for _, paragraph := range paragraphs {
		paragraph = strings.TrimSpace(paragraph)
		if paragraph != "" && paragraph != "***" {
			kept = append(kept, paragraph)
		}
	}
	paragraphs = kept

	issues := make([]models.QualityIssue, 0, 4)
	paragraphCount := len(paragraphs)
	if (constraints.ParagraphsMin > 0 && paragraphCount < constraints.ParagraphsMin) ||
		(constraints.ParagraphsMax > 0 && paragraphCount > constraints.ParagraphsMax) {
		issues = append(issues, models.QualityIssue{
			Reviewer: "deterministic", Type: "manuscript_paragraph_contract", Severity: "critical", Location: "全文",
			Message: fmt.Sprintf(
				"正文自然段数量为 %d，不符合本次任务要求的 %s。",
				paragraphCount, manuscriptParagraphRangeLabel(constraints),
			),
			Suggestion: "合并或拆分同一现场内的动作回合，使自然段数量落入合同范围；不得借此新增章纲外事件。",
		})
	}
	if expected := strings.TrimSpace(constraints.RequiredFinalParagraph); expected != "" {
		actual := ""
		if paragraphCount > 0 {
			actual = paragraphs[paragraphCount-1]
		}
		if actual != expected {
			issues = append(issues, models.QualityIssue{
				Reviewer: "deterministic", Type: "manuscript_final_paragraph_contract", Severity: "critical", Location: "最后一段",
				Message: fmt.Sprintf(
					"最后一个自然段没有逐字符合本次任务合同；要求 %q，实际 %q。",
					truncatePromptRunes(expected, 160), truncatePromptRunes(actual, 160),
				),
				Suggestion: "只保留合同指定的最后一段，删除其前后同段中的动作标签、解释、环境或预告文字。",
			})
		}
	}
	missing := make([]string, 0)
	for _, term := range normalizedManuscriptTerms(constraints.RequiredTerms) {
		if !strings.Contains(content, term) {
			missing = append(missing, term)
		}
	}
	if len(missing) > 0 {
		issues = append(issues, models.QualityIssue{
			Reviewer: "deterministic", Type: "manuscript_required_terms", Severity: "critical", Location: "全文",
			Message:    "正文缺少本次任务要求原样出现的词语：" + strings.Join(missing, "、"),
			Suggestion: "在对应章纲动作或物品首次明确落地的位置自然写出这些词语，不得以清单或元叙述补词。",
		})
	}
	present := make([]string, 0)
	for _, term := range normalizedManuscriptTerms(constraints.ForbiddenTerms) {
		if strings.Contains(content, term) {
			present = append(present, term)
		}
	}
	if len(present) > 0 {
		issues = append(issues, models.QualityIssue{
			Reviewer: "deterministic", Type: "manuscript_forbidden_terms", Severity: "critical", Location: "全文",
			Message:    "正文出现本次任务明确禁用的词语：" + strings.Join(present, "、"),
			Suggestion: "删除相关模板或用现场内真正成立的动作重写；不得只做同义词机械替换。",
		})
	}
	if required := normalizedManuscriptTerms(constraints.RequiredFirstParagraphTerms); len(required) > 0 {
		firstParagraph := ""
		if paragraphCount > 0 {
			firstParagraph = paragraphs[0]
		}
		missingFirst := make([]string, 0)
		for _, term := range required {
			if !strings.Contains(firstParagraph, term) {
				missingFirst = append(missingFirst, term)
			}
		}
		if len(missingFirst) > 0 {
			issues = append(issues, models.QualityIssue{
				Reviewer: "deterministic", Type: "manuscript_first_paragraph_required_terms", Severity: "critical", Location: "第一段",
				Message:    "正文第一个自然段缺少本次任务要求的词语：" + strings.Join(missingFirst, "、"),
				Suggestion: "从指定人物、地点和动作已经同场发生的现场写起；不得先写环境、回顾或其他人物，再把到场动作后移。",
			})
		}
	}
	for _, speaker := range normalizedManuscriptTerms(constraints.ForbiddenDialogueSpeakers) {
		for paragraphIndex, paragraph := range paragraphs {
			if !paragraphAttributesDirectDialogueTo(paragraph, speaker) {
				continue
			}
			issues = append(issues, models.QualityIssue{
				Reviewer: "deterministic", Type: "manuscript_forbidden_dialogue_speaker", Severity: "critical",
				Location:   fmt.Sprintf("第%d段", paragraphIndex+1),
				Message:    fmt.Sprintf("本次任务要求全程沉默的人物 %q 出现了直接台词。", speaker),
				Suggestion: "删除该人物的直接台词，只用细微动作、神态或明确未出口的话表现其反应。",
			})
			break
		}
	}
	if len(constraints.RequiredPenultimateTerms) > 0 || len(constraints.ForbiddenPenultimateTerms) > 0 {
		if paragraphCount < 2 {
			issues = append(issues, models.QualityIssue{
				Reviewer: "deterministic", Type: "manuscript_penultimate_contract", Severity: "critical", Location: "倒数第二段",
				Message:    "正文不足两个自然段，无法满足倒数第二段合同。",
				Suggestion: "保留独立的倒数第二个自然段，并只在该段落实指定的收束动作。",
			})
		} else {
			penultimate := paragraphs[paragraphCount-2]
			missingPenultimate := make([]string, 0)
			for _, term := range normalizedManuscriptTerms(constraints.RequiredPenultimateTerms) {
				if !strings.Contains(penultimate, term) {
					missingPenultimate = append(missingPenultimate, term)
				}
			}
			if len(missingPenultimate) > 0 {
				issues = append(issues, models.QualityIssue{
					Reviewer: "deterministic", Type: "manuscript_penultimate_required_terms", Severity: "critical", Location: "倒数第二段",
					Message:    "倒数第二段缺少本次任务要求的词语：" + strings.Join(missingPenultimate, "、"),
					Suggestion: "把指定动作集中写入倒数第二段，不得挪到更早段落或最后一段。",
				})
			}
			presentPenultimate := make([]string, 0)
			for _, term := range normalizedManuscriptTerms(constraints.ForbiddenPenultimateTerms) {
				if strings.Contains(penultimate, term) {
					presentPenultimate = append(presentPenultimate, term)
				}
			}
			if len(presentPenultimate) > 0 {
				issues = append(issues, models.QualityIssue{
					Reviewer: "deterministic", Type: "manuscript_penultimate_forbidden_terms", Severity: "critical", Location: "倒数第二段",
					Message:    "倒数第二段出现本次任务禁用的词语：" + strings.Join(presentPenultimate, "、"),
					Suggestion: "删除该段的环境、反应、总结或离场内容，只保留合同指定的收束动作。",
				})
			}
		}
	}
	return issues
}

func paragraphAttributesDirectDialogueTo(paragraph, speaker string) bool {
	paragraph = strings.TrimSpace(paragraph)
	speaker = strings.TrimSpace(speaker)
	if paragraph == "" || speaker == "" || !containsManuscriptDialogueQuote(paragraph) {
		return false
	}
	runes := []rune(paragraph)
	speakerRunes := []rune(speaker)
	for start := 0; start+len(speakerRunes) <= len(runes); start++ {
		if string(runes[start:start+len(speakerRunes)]) != speaker {
			continue
		}
		before := string(runes[max(0, start-16):start])
		if manuscriptSpeakerIsDialogueTarget(before) {
			continue
		}
		after := string(runes[start+len(speakerRunes) : min(len(runes), start+len(speakerRunes)+48)])
		if manuscriptSpeakerIntroducesDialogue(after) ||
			(manuscriptDialogueClosesNearEnd(before) && manuscriptSpeakerHasTrailingSpeechVerb(after)) {
			return true
		}
	}
	return false
}

func containsManuscriptDialogueQuote(value string) bool {
	return strings.ContainsAny(value, "“\"「『‘")
}

func manuscriptSpeakerIsDialogueTarget(before string) bool {
	before = strings.TrimSpace(before)
	for _, marker := range []string{
		"对", "向", "朝", "冲着", "问", "询问", "看向", "看着", "望向", "望着", "盯着",
		"转向", "面向", "告诉", "叫住", "喊住", "递给", "推给", "走向", "靠近",
	} {
		if strings.HasSuffix(before, marker) {
			return true
		}
	}
	return false
}

func manuscriptSpeakerIntroducesDialogue(after string) bool {
	opening := strings.IndexAny(after, "“\"「『‘")
	if opening < 0 {
		return false
	}
	prefix := strings.TrimSpace(after[:opening])
	if strings.ContainsAny(prefix, "。！？!?\n") || utf8.RuneCountInString(prefix) > 28 {
		return false
	}
	trimmed := strings.TrimSpace(strings.TrimRight(prefix, "：:,，"))
	if strings.HasSuffix(prefix, "：") || strings.HasSuffix(prefix, ":") {
		return true
	}
	return manuscriptSpeechVerbSuffix(trimmed)
}

func manuscriptDialogueClosesNearEnd(before string) bool {
	before = strings.TrimSpace(before)
	if before == "" {
		return false
	}
	lastClose := strings.LastIndexAny(before, "”\"」』’")
	return lastClose >= 0 && utf8.RuneCountInString(before[lastClose:]) <= 16
}

func manuscriptSpeakerHasTrailingSpeechVerb(after string) bool {
	end := strings.IndexAny(after, "。！？!?；;\n")
	if end >= 0 {
		after = after[:end]
	}
	return manuscriptSpeechVerbSuffix(strings.TrimSpace(strings.Trim(after, "，,：: \t")))
}

func manuscriptSpeechVerbSuffix(value string) bool {
	for _, suffix := range []string{
		"低声说道", "沉声说道", "轻声说道", "冷声说道", "厉声说道", "开口说道",
		"低声说", "沉声说", "轻声说", "冷声说", "厉声说", "开口说", "出声说",
		"问道", "答道", "喊道", "叫道", "喝道", "斥道", "吼道", "说道", "回应道", "反问道", "追问道",
		"开口", "出声", "低声", "沉声", "轻声", "冷声", "厉声", "嘀咕", "喃喃",
		"回应", "反问", "追问", "宣布", "宣告", "说", "问", "答", "喊", "叫",
	} {
		if strings.HasSuffix(value, suffix) {
			return true
		}
	}
	if strings.HasSuffix(value, "道") {
		for _, nonSpeech := range []string{"知道", "看到", "听到", "想到", "料到", "意识到", "注意到", "遇到", "等到", "直到"} {
			if strings.HasSuffix(value, nonSpeech) {
				return false
			}
		}
		return true
	}
	return false
}

func manuscriptParagraphRangeLabel(constraints *models.ChapterManuscriptConstraints) string {
	switch {
	case constraints == nil:
		return "未指定范围"
	case constraints.ParagraphsMin > 0 && constraints.ParagraphsMax > 0:
		return fmt.Sprintf("%d～%d 段", constraints.ParagraphsMin, constraints.ParagraphsMax)
	case constraints.ParagraphsMin > 0:
		return fmt.Sprintf("至少 %d 段", constraints.ParagraphsMin)
	default:
		return fmt.Sprintf("至多 %d 段", constraints.ParagraphsMax)
	}
}
