package services

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/novelbuilder/backend/internal/models"
)

var (
	manuscriptMarkdownBlockPattern = regexp.MustCompile(
		`(?m)^\s{0,3}(?:#{1,6}\s+|>\s+|(?:[-+*]|\d+[.)])\s+)`,
	)
	manuscriptMarkdownInlinePattern = regexp.MustCompile(
		"(?:\\*\\*[^*\\n][^\\n]*?\\*\\*|__[^_\\n][^\\n]*?__|~~[^~\\n][^\\n]*?~~|`[^`\\n]+`|\\[[^\\]\\n]+\\]\\([^\\n)]+\\))",
	)
	manuscriptFencePattern = regexp.MustCompile("(?m)^\\s*(?:```|~~~)")
	// Providers sometimes append a parenthesized word-count note despite the
	// prose-only contract. Restrict this to a terminal, numeric metadata line so
	// ordinary narrative mentions of words or chapter length remain untouched.
	manuscriptTailMetadataPattern = regexp.MustCompile(
		`(?i)^[（(【\[]?\s*(?:(?:本章)?正文字数|(?:本章)?字数统计|(?:本章)?字数|正文总字数|word\s*count|total\s*words?)\s*(?::|：|=|约|为|共)?\s*[^\r\n]*[0-9０-９][^\r\n]*[）)】\]]?\s*$`,
	)
	manuscriptContractLeakPattern = regexp.MustCompile(
		`(?:服务端事件推进里程碑|当前唯一可执行事件\d*|章纲事件\d*|原子验收项|` +
			`本段是事件\d+的最迟完成段|计划第\d+-\d+段|重写反馈执行方式|` +
			`整章剧情与文风合同|连续分段正文任务|` +
			`(?:本章|本节)(?:调查|剧情|事件|任务|目标|写作|内容|情节|线索|结尾|收束|推进|完成))`,
	)
)

// normalizeGeneratedManuscriptEnvelope removes only unambiguous editor
// envelopes: leading labels and a terminal numeric word-count note. Narrative
// wrapped in Markdown remains intact and is rejected by the manuscript
// contract below.
func normalizeGeneratedManuscriptEnvelope(content string) string {
	content = strings.TrimSpace(strings.ReplaceAll(content, "\r\n", "\n"))
	for content != "" {
		firstLine := content
		remainder := ""
		if split := strings.IndexByte(content, '\n'); split >= 0 {
			firstLine = content[:split]
			remainder = content[split+1:]
		}
		if !isGeneratedManuscriptEnvelopeLine(firstLine) {
			break
		}
		content = strings.TrimSpace(remainder)
	}
	// A model can add a final metadata line after an otherwise valid chapter.
	// Remove at most one such line; the line must be terminal and contain a
	// numeric count, which keeps this repair deterministic and reversible in the
	// chapter snapshot created by the caller.
	lines := strings.Split(content, "\n")
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) > 1 && isGeneratedManuscriptTailMetadataLine(lines[len(lines)-1]) {
		lines = lines[:len(lines)-1]
		for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
			lines = lines[:len(lines)-1]
		}
		content = strings.TrimSpace(strings.Join(lines, "\n"))
	}
	return content
}

// normalizeGeneratedManuscriptForConstraints applies only deterministic,
// meaning-preserving envelope repairs. In particular, it may restore the outer
// Chinese quotation marks of an exact required final line, but it never edits
// the words, punctuation, or surrounding narration of that line.
func normalizeGeneratedManuscriptForConstraints(
	content string,
	constraints *models.ChapterManuscriptConstraints,
) string {
	content = normalizeGeneratedManuscriptEnvelope(content)
	if constraints == nil {
		return content
	}
	expected := strings.TrimSpace(constraints.RequiredFinalParagraph)
	if !strings.HasPrefix(expected, "“") || !strings.HasSuffix(expected, "”") {
		return content
	}
	inner := strings.TrimSuffix(strings.TrimPrefix(expected, "“"), "”")
	if inner == "" {
		return content
	}

	trimmed := strings.TrimSpace(strings.ReplaceAll(content, "\r\n", "\n"))
	paragraphs := splitNarrativeParagraphs(trimmed)
	last := ""
	for i := len(paragraphs) - 1; i >= 0; i-- {
		if paragraph := strings.TrimSpace(paragraphs[i]); paragraph != "" && paragraph != "***" {
			last = paragraph
			break
		}
	}
	if last != inner || !strings.HasSuffix(trimmed, inner) {
		return content
	}
	return strings.TrimSuffix(trimmed, inner) + expected
}

func isGeneratedManuscriptTailMetadataLine(line string) bool {
	raw := strings.TrimSpace(line)
	return raw != "" && utf8.RuneCountInString(raw) <= 240 && manuscriptTailMetadataPattern.MatchString(raw)
}

func isGeneratedManuscriptEnvelopeLine(line string) bool {
	raw := strings.TrimSpace(line)
	if raw == "" || utf8.RuneCountInString(raw) > 80 {
		return false
	}
	decorated := strings.HasPrefix(raw, "**") || strings.HasPrefix(raw, "__") ||
		strings.HasPrefix(raw, "~~") || strings.HasPrefix(raw, "#") ||
		strings.HasPrefix(raw, "【") || strings.HasPrefix(raw, "[")
	label := strings.TrimSpace(strings.Trim(raw, "*_~`#>【】[]（）() \t"))
	label = strings.TrimSpace(strings.TrimRight(label, "：:"))
	compact := strings.ReplaceAll(label, " ", "")
	switch compact {
	case "正文", "章节正文", "正文如下", "修改后", "修订后", "修改稿", "修订稿",
		"改写稿", "重写稿", "终稿", "最终稿", "整理稿":
		return true
	case "整理":
		return decorated
	}
	return strings.HasPrefix(compact, "以下是") &&
		(strings.Contains(compact, "正文") || strings.Contains(compact, "修订") ||
			strings.Contains(compact, "改写") || strings.Contains(compact, "重写"))
}

func decodeChapterOutlineEvents(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var payload struct {
		Events []string `json:"events"`
	}
	if json.Unmarshal(raw, &payload) != nil {
		return nil
	}
	events := make([]string, 0, min(3, len(payload.Events)))
	for _, event := range payload.Events {
		event = strings.TrimSpace(event)
		if event == "" {
			continue
		}
		events = append(events, event)
		if len(events) == 3 {
			break
		}
	}
	return events
}

// This contract only covers format integrity. Subjective style and lexical AI
// residue remain in the bounded short review and volume-end sentence cleanup.
func detectChapterManuscriptContractIssues(content string, outlineEvents []string) []models.QualityIssue {
	content = strings.TrimSpace(strings.ReplaceAll(content, "\r\n", "\n"))
	if content == "" {
		return []models.QualityIssue{{
			Reviewer: "deterministic", Type: "manuscript_empty", Severity: "critical", Location: "全文",
			Message: "章节正文为空，无法作为终稿。", Suggestion: "恢复完整章节正文后重新审查。",
		}}
	}

	issues := make([]models.QualityIssue, 0, 6)
	if evidence := firstManuscriptMarkupEvidence(content); evidence != "" {
		issues = append(issues, models.QualityIssue{
			Reviewer: "deterministic", Type: "manuscript_markup", Severity: "critical", Location: "全文",
			Message: fmt.Sprintf(
				"正文包含 Markdown、列表、标题或编辑包装，不是可直接出版的纯小说正文：%q",
				truncatePromptRunes(evidence, 96),
			),
			Suggestion: "删除格式标记和编辑说明，把必要情节改写为人物可感知的现场正文；不得把章纲句直接去标记后原样保留。",
		})
	}
	if match := manuscriptContractLeakPattern.FindString(content); match != "" {
		issues = append(issues, models.QualityIssue{
			Reviewer: "deterministic", Type: "generation_contract_leakage", Severity: "critical", Location: "全文",
			Message:    fmt.Sprintf("正文泄漏了生成或验收合同词：%q", match),
			Suggestion: "删除生成过程、分段、服务端或验收相关元叙述，只保留故事世界内实际发生的内容。",
		})
	}

	paragraphs := splitNarrativeParagraphs(content)
	for index, paragraph := range paragraphs {
		paragraph = strings.TrimSpace(paragraph)
		if paragraph == "" || paragraph == "***" {
			continue
		}
		if manuscriptParagraphHasTerminalBoundary(paragraph) {
			continue
		}
		issues = append(issues, models.QualityIssue{
			Reviewer: "deterministic", Type: "manuscript_truncated_paragraph", Severity: "critical",
			Location: fmt.Sprintf("第%d段", index+1),
			Message: fmt.Sprintf(
				"自然段没有完整句末边界，疑似模型截断或分段拼接残句：%q",
				truncatePromptRunes(paragraph, 96),
			),
			Suggestion: "依据相邻动作和知情状态补全这一句，或删除不影响因果的残片；不得借修复新增章纲外事件。",
		})
		break
	}
	if delimiter := firstUnbalancedManuscriptDelimiter(content); delimiter != "" {
		issues = append(issues, models.QualityIssue{
			Reviewer: "deterministic", Type: "manuscript_unbalanced_delimiter", Severity: "critical", Location: "全文",
			Message:    fmt.Sprintf("正文中的%s没有成对闭合，疑似生成截断或拼接损坏。", delimiter),
			Suggestion: "恢复缺失的闭合边界或删除残片，并核对说话者、括注和相邻句意。",
		})
	}
	issues = append(issues, detectChapterOutlineLeakageIssues(content, outlineEvents)...)
	return issues
}

func firstManuscriptMarkupEvidence(content string) string {
	for _, pattern := range []*regexp.Regexp{
		manuscriptFencePattern,
		manuscriptMarkdownBlockPattern,
		manuscriptMarkdownInlinePattern,
	} {
		if match := pattern.FindString(content); match != "" {
			return strings.TrimSpace(match)
		}
	}
	return ""
}

func manuscriptParagraphHasTerminalBoundary(paragraph string) bool {
	runes := []rune(strings.TrimSpace(paragraph))
	for len(runes) > 0 && strings.ContainsRune("\"'”’」』）)]】》", runes[len(runes)-1]) {
		runes = runes[:len(runes)-1]
	}
	if len(runes) == 0 {
		return false
	}
	if strings.ContainsRune("。！？!?….；;：:.", runes[len(runes)-1]) {
		return true
	}
	return len(runes) >= 2 && runes[len(runes)-1] == '—' && runes[len(runes)-2] == '—'
}

func firstUnbalancedManuscriptDelimiter(content string) string {
	for _, pair := range []struct {
		open, close rune
		name        string
	}{
		{'“', '”', "中文双引号"},
		{'「', '」', "直角引号"},
		{'『', '』', "双直角引号"},
		{'（', '）', "中文圆括号"},
		{'【', '】', "中文方括号"},
		{'《', '》', "书名号"},
	} {
		if strings.Count(content, string(pair.open)) != strings.Count(content, string(pair.close)) {
			return pair.name
		}
	}
	return ""
}

func detectChapterOutlineLeakageIssues(content string, outlineEvents []string) []models.QualityIssue {
	if strings.TrimSpace(content) == "" || len(outlineEvents) == 0 {
		return nil
	}
	issues := make([]models.QualityIssue, 0, 2)
	for eventIndex, event := range outlineEvents {
		for _, clause := range manuscriptOutlineNarrativeClauses(event) {
			if utf8.RuneCountInString(clause) < 20 || !strings.Contains(content, clause) {
				continue
			}
			issues = append(issues, models.QualityIssue{
				Reviewer: "deterministic", Type: "outline_contract_leakage", Severity: "critical",
				Location: fmt.Sprintf("章纲事件%d", eventIndex+1),
				Message: fmt.Sprintf(
					"正文逐字粘贴了章纲叙述，呈现为提要或编辑标记而非现场：%q",
					truncatePromptRunes(clause, 96),
				),
				Suggestion: "保留事件事实、动作结果和代价，但从视角人物当场可感知的动作、判断与关系后果重新表达。",
			})
			break
		}
		if len(issues) == 2 {
			break
		}
	}
	return issues
}

func manuscriptOutlineNarrativeClauses(event string) []string {
	event = removeManuscriptQuotedSpans(event)
	parts := strings.FieldsFunc(event, func(r rune) bool {
		return strings.ContainsRune("，,。！？!?；;：:\n", r)
	})
	clauses := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.Trim(strings.TrimSpace(part), "*_`~—- ")
		if part != "" {
			clauses = append(clauses, part)
		}
	}
	return clauses
}

func removeManuscriptQuotedSpans(content string) string {
	runes := []rune(content)
	out := make([]rune, 0, len(runes))
	var closing rune
	for _, r := range runes {
		if closing != 0 {
			if r == closing {
				closing = 0
				out = append(out, ' ')
			}
			continue
		}
		switch r {
		case '“':
			closing = '”'
		case '「':
			closing = '」'
		case '『':
			closing = '』'
		case '"':
			closing = '"'
		default:
			out = append(out, r)
		}
	}
	return string(out)
}

func validateMimoSegmentManuscriptContract(candidate, outlineContract string) error {
	issues := detectChapterManuscriptContractIssues(
		candidate, parseMimoChapterOutlineEvents(outlineContract),
	)
	if len(issues) == 0 {
		return nil
	}
	return fmt.Errorf("%s: %s", issues[0].Type, issues[0].Message)
}
