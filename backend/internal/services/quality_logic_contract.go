package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
)

const maximumLogicContractRequirements = 32

const (
	maximumLogicEvidenceQuotes = 480
	maximumLogicEvidenceRunes  = 120
)

type logicContractRequirement struct {
	ID     string
	Text   string
	Source string
	Global bool
}

type logicContractCheck struct {
	ID         string   `json:"id"`
	Status     string   `json:"status"`
	EvidenceID string   `json:"evidence_id,omitempty"`
	SupportIDs []string `json:"support_ids,omitempty"`
	Evidence   string   `json:"evidence"`
	Note       string   `json:"note"`
}

type logicEvidenceQuote struct {
	ID   string
	Text string
}

type logicReviewResult struct {
	ContractChecks []logicContractCheck  `json:"contract_checks"`
	Issues         []models.QualityIssue `json:"issues"`
}

func (s *QualityService) loadLogicContractRequirements(
	ctx context.Context,
	projectID, chapterID string,
) ([]logicContractRequirement, error) {
	return s.loadLogicContractRequirementsForRequest(ctx, projectID, chapterID, nil)
}

func (s *QualityService) loadLogicContractRequirementsForRequest(
	ctx context.Context,
	projectID, chapterID string,
	override *models.GenerateChapterRequest,
) ([]logicContractRequirement, error) {
	var raw, generationMetadata json.RawMessage
	err := s.db.QueryRow(ctx,
		`SELECT outline.content, COALESCE(chapter.gen_params,'{}')
		 FROM chapters chapter
		 JOIN outlines outline
		   ON outline.project_id=chapter.project_id
		  AND outline.level='chapter'
		  AND outline.order_num=chapter.chapter_num
		  AND outline.source_ref_id IS NULL
		 WHERE chapter.id=$1 AND chapter.project_id=$2
		 ORDER BY outline.updated_at DESC, outline.id DESC
		 LIMIT 1`, chapterID, projectID,
	).Scan(rawJSONScanner{dst: &raw}, rawJSONScanner{dst: &generationMetadata})
	if errors.Is(err, database.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load logic contract requirements: %w", err)
	}
	var outline struct {
		Events []string `json:"events"`
	}
	if err := json.Unmarshal(raw, &outline); err != nil {
		return nil, fmt.Errorf("decode logic contract requirements: %w", err)
	}
	generationRequest, err := decodeChapterGenerationRequest(generationMetadata)
	if err != nil {
		return nil, err
	}
	if override != nil {
		generationRequest = *override
	}
	requirements := applyManuscriptConstraintsToLogicRequirements(
		atomizeLogicContractRequirements(outline.Events),
		generationRequest.ManuscriptConstraints,
	)
	return appendTaskLogicContractRequirements(
		requirements, originalChapterContextHint(generationRequest.ContextHint),
	), nil
}

func applyManuscriptConstraintsToLogicRequirements(
	requirements []logicContractRequirement,
	constraints *models.ChapterManuscriptConstraints,
) []logicContractRequirement {
	if constraints == nil || len(constraints.ForbiddenTerms) == 0 {
		return requirements
	}
	forbidden := normalizedManuscriptTerms(constraints.ForbiddenTerms)
	out := append([]logicContractRequirement(nil), requirements...)
	for index := range out {
		redacted := make([]string, 0)
		for _, term := range forbidden {
			if !strings.Contains(out[index].Text, term) {
				continue
			}
			out[index].Text = strings.ReplaceAll(
				out[index].Text, term, "【本次任务已禁用的旧表面细节】",
			)
			redacted = append(redacted, term)
		}
		if len(redacted) > 0 {
			out[index].Text += "（本次正文不得复现已禁用词；只核对该条其余人物动作、结果与场景边界。）"
		}
	}
	return out
}

func appendTaskLogicContractRequirements(
	requirements []logicContractRequirement,
	hint string,
) []logicContractRequirement {
	hint = strings.TrimSpace(hint)
	if hint == "" || len(requirements) >= maximumLogicContractRequirements {
		return requirements
	}
	// Each requested action needs its own bounded quote as evidence.
	for _, marker := range []string{
		"，但不得", "，必须", "，不得", "，禁止", "，务必", "，全程", "，只用", "，只能",
		"，勿", "，切勿", "，请勿",
		"，并让", "，并使", "，并由", "，同时", "、众人", "、盟友", "、双方", "、所有人",
	} {
		hint = strings.ReplaceAll(hint, marker, "；"+strings.TrimLeft(marker, "，、"))
	}
	parts := strings.FieldsFunc(hint, func(r rune) bool {
		return strings.ContainsRune("；;。！？!?\n\r", r)
	})
	seen := make(map[string]struct{}, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(strings.Trim(part, "，,：:。；;！!？?"))
		if utf8.RuneCountInString(part) < 4 || isTaskLogicMetaClause(part) {
			continue
		}
		if _, duplicate := seen[part]; duplicate {
			continue
		}
		seen[part] = struct{}{}
		global := logicRequirementNeedsWholeChapterReview(part) || isNarrativeDirection(part)
		requirements = append(requirements, logicContractRequirement{
			ID: fmt.Sprintf("H%d", len(requirements)+1), Text: part,
			Source: "task", Global: global,
		})
		if len(requirements) == maximumLogicContractRequirements {
			break
		}
	}
	return requirements
}

// A point of view or an instruction to connect outline beats is checked
// across the chapter. Requiring a character to say it in a single quote
// turns author instructions into dialogue. The underlying E items still
// require their own evidence, as do actions following a POV clause.
func isNarrativeDirection(part string) bool {
	for _, prefix := range []string{
		"第一人称", "第三人称", "第二人称", "限知视角", "全知视角",
		"逐一落实本章章纲", "逐项落实本章章纲", "按本章章纲逐项",
	} {
		if strings.HasPrefix(part, prefix) {
			return true
		}
	}
	return false
}

func isTaskLogicMetaClause(part string) bool {
	part = strings.TrimSpace(part)
	if part == "" || strings.HasPrefix(part, "标题") || strings.Contains(part, "标题必须") ||
		((strings.HasPrefix(part, "本章是第") || strings.HasPrefix(part, "这是第") ||
			strings.HasPrefix(part, "这是全书第")) && strings.Contains(part, "章")) {
		return true
	}
	// Generation, repair, and formatting instructions are enforced by the
	// deterministic manuscript/length gates. They cannot be proven by quoting
	// story prose and therefore must not become logic-review contracts.
	for _, marker := range []string{
		"字数", "字词", "字符", "长度要求", "目标长度", "生成参数", "低于下限", "超过上限",
		"元数据", "思考过程", "自然段", "段落数量", "质量检查", "审稿建议", "修复过程",
		"同义词机械替换", "只重写第", "机器可核验", "正文边界",
		"为底稿", "减法优先", "终稿优化", "重新构思", "续写成半章", "只做减法",
		"同一动作链", "同一说话者连续台词", "紧随其后的反应自然合并",
		"解释性总结", "逐项复述", "高密度比喻", "压缩冻结机制说明",
		"概述成", "改成背景", "减少雾气", "抽象情绪重复", "成组比喻",
		"完整问答", "承载信息",
		"近距离视角", "锁定视角", "规则解释", "成对否定", "称呼边界",
		"事实、动作与称呼", "视角漂移", "文风要求",
	} {
		if strings.Contains(part, marker) {
			return true
		}
	}
	// Book/chapter identity and editorial completion declarations describe the
	// generation job, not an observable story action. They cannot be proven by
	// one exact prose quote and otherwise create impossible H contracts in final
	// chapters (for example, "all major narrative lines end in this chapter").
	if strings.Contains(part, "最后一章") || strings.Contains(part, "最终一章") ||
		(strings.Contains(part, "所有主要叙事线") && strings.Contains(part, "本章落定")) ||
		(strings.Contains(part, "全书") &&
			(strings.Contains(part, "真正结束") || strings.Contains(part, "正式结束") ||
				strings.Contains(part, "完整收束") || strings.Contains(part, "完结"))) ||
		(strings.HasPrefix(part, "终章") && strings.Contains(part, "收束")) {
		return true
	}
	if strings.HasPrefix(part, "减少") ||
		(strings.HasPrefix(part, "用") && strings.Contains(part, "视角")) {
		return true
	}
	return false
}

func logicRequirementNeedsWholeChapterReview(part string) bool {
	part = strings.TrimSpace(part)
	for _, marker := range []string{
		"不得", "禁止", "不可", "不要", "不能", "不应", "避免", "不再",
		"无法", "再无", "却没有", "不使用", "不产生", "不恢复", "不新增", "不提前",
		"只能", "全程", "顺序", "依次", "先后", "第一段", "首段", "开篇", "写起",
		"正文从", "承接", "只用", "只写", "旧稿", "结尾", "章末", "停在",
		"写出动作", "写出权柄动作", "写出两人的具体行动",
	} {
		if strings.Contains(part, marker) {
			return true
		}
	}
	return strings.HasPrefix(part, "不") || strings.HasPrefix(part, "勿") ||
		strings.HasPrefix(part, "请勿") || strings.HasPrefix(part, "切勿")
}

func atomizeLogicContractRequirements(events []string) []logicContractRequirement {
	requirements := make([]logicContractRequirement, 0, len(events)*2)
	for eventIndex, event := range events {
		parts := strings.FieldsFunc(event, func(r rune) bool {
			switch r {
			case '，', ',', '；', ';', '。', '\n', '\r':
				return true
			default:
				return false
			}
		})
		clauseIndex := 0
		for _, part := range parts {
			part = strings.TrimSpace(part)
			if utf8.RuneCountInString(part) < 4 {
				continue
			}
			clauseIndex++
			requirements = append(requirements, logicContractRequirement{
				ID:     fmt.Sprintf("E%d.%d", eventIndex+1, clauseIndex),
				Text:   part,
				Global: logicRequirementNeedsWholeChapterReview(part),
			})
			if len(requirements) == maximumLogicContractRequirements {
				return requirements
			}
		}
	}
	return requirements
}

func formatLogicContractRequirements(requirements []logicContractRequirement) string {
	if len(requirements) == 0 {
		return "（本章没有结构化章纲或任务方向条目；contract_checks 必须返回空数组。）"
	}
	var result strings.Builder
	for _, requirement := range requirements {
		if requirement.Global {
			fmt.Fprintf(&result, "%s [全章/顺序约束] %s\n", requirement.ID, requirement.Text)
			continue
		}
		fmt.Fprintf(&result, "%s %s\n", requirement.ID, requirement.Text)
	}
	return strings.TrimSpace(result.String())
}

// buildLogicEvidenceCatalog turns immutable chapter text into stable quote IDs.
// Reviewers choose an ID instead of retyping Chinese prose, which prevents a
// semantically correct verdict from failing because the relay changed one word
// or punctuation mark. The server still maps every ID back to exact source text.
func buildLogicEvidenceCatalog(content string) []logicEvidenceQuote {
	paragraphs := splitNarrativeParagraphs(strings.ReplaceAll(content, "\r\n", "\n"))
	quotes := make([]logicEvidenceQuote, 0, min(len(paragraphs)*2, maximumLogicEvidenceQuotes))
	seen := make(map[string]struct{}, cap(quotes))
	groups := make([][]string, 0, len(paragraphs))
	add := func(text string) bool {
		text = strings.TrimSpace(text)
		count := utf8.RuneCountInString(text)
		if count < 6 || count > maximumLogicEvidenceRunes {
			return true
		}
		if _, exists := seen[text]; exists {
			return true
		}
		if len(quotes) == maximumLogicEvidenceQuotes {
			return false
		}
		seen[text] = struct{}{}
		quotes = append(quotes, logicEvidenceQuote{
			ID: fmt.Sprintf("Q%04d", len(quotes)+1), Text: text,
		})
		return true
	}

	for _, paragraph := range paragraphs {
		paragraph = strings.TrimSpace(paragraph)
		if paragraph == "" || paragraph == "***" {
			continue
		}
		if utf8.RuneCountInString(paragraph) <= maximumLogicEvidenceRunes {
			groups = append(groups, []string{paragraph})
			continue
		}
		groups = append(groups, splitLogicEvidenceUnits(paragraph))
	}

	// First reserve the beginning and ending evidence of every paragraph. This
	// prevents long early paragraphs from exhausting the catalog before the
	// reviewer can cite a chapter-ending outcome.
	for _, units := range groups {
		if len(units) == 0 {
			continue
		}
		if !add(units[0]) {
			return quotes
		}
		if len(units) > 1 && !add(units[len(units)-1]) {
			return quotes
		}
	}

	// Fill remaining primary capacity breadth-first so middle evidence from all
	// paragraphs is represented before any overlap variants are added.
	for unitIndex := 1; ; unitIndex++ {
		addedAtDepth := false
		for _, units := range groups {
			if unitIndex >= len(units)-1 {
				continue
			}
			addedAtDepth = true
			if !add(units[unitIndex]) {
				return quotes
			}
		}
		if !addedAtDepth {
			break
		}
	}

	// Use only remaining capacity for adjacent combinations that can prove an
	// action and its immediate result when they cross a sentence boundary.
	for _, units := range groups {
		for index := range units {
			combined := units[index]
			for next := index + 1; next < len(units) && next <= index+2; next++ {
				combined += units[next]
				if utf8.RuneCountInString(strings.TrimSpace(combined)) > maximumLogicEvidenceRunes {
					break
				}
				if !add(combined) {
					return quotes
				}
			}
		}
	}
	// A short reply (e.g. a name) can be shorter than the minimum evidence
	// length. Keep an exact, bounded slice with the preceding question instead
	// of inviting the reviewer to join unrelated quotes. Use original byte
	// offsets so CRLF, indentation and blank lines survive unchanged.
	starts := make([]int, 0, 4)
	for offset := 0; offset < len(content) && len(quotes) < maximumLogicEvidenceQuotes; {
		line, _, _ := strings.Cut(content[offset:], "\n")
		end := offset + len(line)
		start := offset
		offset = end + 1
		plain := strings.TrimSpace(line)
		if plain == "" {
			continue
		}
		if plain == "***" || utf8.RuneCountInString(plain) > maximumLogicEvidenceRunes {
			starts = starts[:0]
			continue
		}
		starts = append(starts, start)
		for len(starts) > 1 && (len(starts) > 4 || end-starts[0] > maximumLogicEvidenceRunes*utf8.UTFMax ||
			utf8.RuneCountInString(content[starts[0]:end]) > maximumLogicEvidenceRunes) {
			starts = starts[1:]
		}
		if len(starts) > 1 && (strings.ContainsAny(plain, "“”「」\"") || utf8.RuneCountInString(plain) < 6) {
			add(content[starts[0]:end])
		}
	}
	return quotes
}

func splitLogicEvidenceUnits(paragraph string) []string {
	runes := []rune(paragraph)
	units := make([]string, 0, max(1, len(runes)/40))
	start := 0
	flush := func(end int) {
		if end <= start {
			return
		}
		piece := strings.TrimSpace(string(runes[start:end]))
		for utf8.RuneCountInString(piece) > maximumLogicEvidenceRunes {
			pieceRunes := []rune(piece)
			units = append(units, strings.TrimSpace(string(pieceRunes[:maximumLogicEvidenceRunes])))
			piece = strings.TrimSpace(string(pieceRunes[maximumLogicEvidenceRunes:]))
		}
		if piece != "" {
			units = append(units, piece)
		}
	}
	for index, r := range runes {
		if strings.ContainsRune("。！？!?；;", r) {
			flush(index + 1)
			start = index + 1
		}
	}
	flush(len(runes))
	return units
}

func formatLogicEvidenceCatalog(quotes []logicEvidenceQuote) string {
	if len(quotes) == 0 {
		return "（正文没有可引用的连续证据；所有合同项只能判为 missing 或 contradicted。）"
	}
	var result strings.Builder
	for _, quote := range quotes {
		encoded, _ := json.Marshal(quote.Text)
		fmt.Fprintf(&result, "%s %s\n", quote.ID, encoded)
	}
	return strings.TrimSpace(result.String())
}

func logicEvidenceQuoteByID(quotes []logicEvidenceQuote, id string) (string, bool) {
	id = strings.ToUpper(strings.TrimSpace(id))
	for _, quote := range quotes {
		if quote.ID == id {
			return quote.Text, true
		}
	}
	return "", false
}

// A claim may depend on a name, place or earlier action in another paragraph.
// Keep the primary result quote intact: never concatenate fragments into an
// invented passage or count a contextual detail as a terminal outcome.
func resolveLogicEvidence(check *logicContractCheck, quotes []logicEvidenceQuote, content string) error {
	check.EvidenceID = strings.ToUpper(strings.TrimSpace(check.EvidenceID))
	if len(check.SupportIDs) > 4 || (len(check.SupportIDs) > 0 && check.EvidenceID == "") {
		return fmt.Errorf("contract check %s requires a primary evidence_id and at most four support_ids", check.ID)
	}
	if check.EvidenceID == "" {
		return nil // Backward-compatible direct quotes are verified by the caller.
	}
	primary, ok := logicEvidenceQuoteByID(quotes, check.EvidenceID)
	if !ok {
		return fmt.Errorf("contract check %s cites unknown evidence_id %q", check.ID, check.EvidenceID)
	}
	check.Evidence = primary
	seen := map[string]bool{check.EvidenceID: true}
	for i, raw := range check.SupportIDs {
		id := strings.ToUpper(strings.TrimSpace(raw))
		quote, found := logicEvidenceQuoteByID(quotes, id)
		if !found || seen[id] || utf8.RuneCountInString(quote) < 6 || !chapterEvidenceAppearsInContent(content, quote) {
			return fmt.Errorf("contract check %s cites invalid or duplicate supporting evidence_id %q", check.ID, id)
		}
		check.SupportIDs[i] = id
		seen[id] = true
	}
	return nil
}

func parseLogicReviewResult(
	raw string,
	requirements []logicContractRequirement,
	content string,
	evidenceCatalogs ...[]logicEvidenceQuote,
) (logicReviewResult, error) {
	var result logicReviewResult
	candidate := extractJSON(raw)
	decoder := json.NewDecoder(strings.NewReader(candidate))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&result); err != nil {
		return result, fmt.Errorf("decode logic review object: %w", err)
	}
	if len(result.ContractChecks) != len(requirements) {
		return result, fmt.Errorf("logic review returned %d contract checks, want %d",
			len(result.ContractChecks), len(requirements))
	}
	expected := make(map[string]logicContractRequirement, len(requirements))
	for _, requirement := range requirements {
		expected[requirement.ID] = requirement
	}
	seen := make(map[string]struct{}, len(result.ContractChecks))
	var evidenceCatalog []logicEvidenceQuote
	if len(evidenceCatalogs) > 0 {
		evidenceCatalog = evidenceCatalogs[0]
	}
	for index := range result.ContractChecks {
		check := &result.ContractChecks[index]
		check.ID = strings.TrimSpace(check.ID)
		check.Status = strings.ToLower(strings.TrimSpace(check.Status))
		check.Evidence = strings.TrimSpace(check.Evidence)
		check.Note = strings.TrimSpace(check.Note)
		if _, duplicate := seen[check.ID]; duplicate {
			return result, fmt.Errorf("duplicate logic contract check %q", check.ID)
		}
		requirement, exists := expected[check.ID]
		if !exists {
			return result, fmt.Errorf("unknown logic contract check %q", check.ID)
		}
		seen[check.ID] = struct{}{}
		// A satisfied global constraint is proved by reviewing the whole chapter,
		// not by one positive quote. The prompt asks reviewers to leave evidence
		// empty for these checks, but some providers still return a paraphrase or
		// an invented catalog ID. Canonicalize that redundant output instead of
		// exhausting the structured-review retries. Contradictions still require
		// a valid controlled quote below.
		if requirement.Global && check.Status == "satisfied" {
			check.EvidenceID = ""
			check.Evidence = ""
			check.Note = ""
			check.SupportIDs = nil
		} else if err := resolveLogicEvidence(check, evidenceCatalog, content); err != nil {
			return result, err
		}
		switch check.Status {
		case "satisfied":
			if requirement.Global {
				break
			}
			if utf8.RuneCountInString(check.Evidence) < 6 ||
				!chapterEvidenceAppearsInContent(content, check.Evidence) {
				return result, fmt.Errorf("satisfied contract check %s lacks an exact chapter quote", check.ID)
			}
		case "missing", "contradicted":
			if check.Note == "" {
				return result, fmt.Errorf("%s contract check %s lacks a note", check.Status, check.ID)
			}
			if check.Evidence != "" && !chapterEvidenceAppearsInContent(content, check.Evidence) {
				return result, fmt.Errorf("contract check %s cites text absent from chapter", check.ID)
			}
		default:
			return result, fmt.Errorf("contract check %s has invalid status %q", check.ID, check.Status)
		}
	}
	return result, nil
}

// recoverLogicContractChecks converts an exhausted or malformed reviewer
// response into a complete fail-closed contract result. A claimed success is
// retained only when its evidence is an exact chapter quote; every ambiguous,
// duplicate, absent, or unsupported check becomes missing so rewrite feedback
// still names the concrete outline outcome that must be repaired.
func recoverLogicContractChecks(
	requirements []logicContractRequirement,
	checks []logicContractCheck,
	content string,
) []logicContractCheck {
	evidenceCatalog := buildLogicEvidenceCatalog(content)
	counts := make(map[string]int, len(checks))
	byID := make(map[string]logicContractCheck, len(checks))
	for _, check := range checks {
		check.ID = strings.TrimSpace(check.ID)
		check.Status = strings.ToLower(strings.TrimSpace(check.Status))
		check.Evidence = strings.TrimSpace(check.Evidence)
		// Parsing may stop at an earlier invalid claim. Resolve later catalog
		// references independently so one bad check cannot make every following
		// evidence-backed event appear missing. Unknown IDs fail closed.
		if err := resolveLogicEvidence(&check, evidenceCatalog, content); err != nil {
			check.Evidence = ""
			check.EvidenceID = ""
			check.SupportIDs = nil
		}
		check.Note = strings.TrimSpace(check.Note)
		counts[check.ID]++
		if _, exists := byID[check.ID]; !exists {
			byID[check.ID] = check
		}
	}

	recovered := make([]logicContractCheck, 0, len(requirements))
	for _, requirement := range requirements {
		check, exists := byID[requirement.ID]
		if !exists || counts[requirement.ID] != 1 {
			recovered = append(recovered, logicContractCheck{
				ID: requirement.ID, Status: "missing",
				Note: "逻辑审稿未提供唯一且可核验的合同检查结果",
			})
			continue
		}

		switch check.Status {
		case "satisfied":
			if requirement.Global {
				check.EvidenceID = ""
				check.SupportIDs = nil
				check.Evidence = ""
				check.Note = ""
				break
			}
			if utf8.RuneCountInString(check.Evidence) < 6 ||
				!chapterEvidenceAppearsInContent(content, check.Evidence) {
				check.Status = "missing"
				check.Evidence = ""
				check.Note = "审稿声称该结果已发生，但没有提供可在正文中逐字核验的证据"
			} else if !requirement.Global {
				if gap := explicitLogicOutcomeEvidenceGap(requirement.Text, check.Evidence); gap != "" {
					check.Status = "missing"
					check.Evidence = ""
					check.Note = gap
				}
			}
		case "missing", "contradicted":
			if check.Note == "" {
				check.Note = "审稿未说明该原子结果的缺口"
			}
			if check.Evidence != "" && !chapterEvidenceAppearsInContent(content, check.Evidence) {
				check.Evidence = ""
				check.Note += "；所引文字不在正文中"
			}
			if check.Status == "missing" && !requirement.Global {
				if quote, ok := recoverExplicitTerminalLogicOutcome(requirement.Text, evidenceCatalog); ok {
					check.Status = "satisfied"
					check.SupportIDs = nil
					check.EvidenceID = quote.ID
					check.Evidence = quote.Text
					check.Note = ""
				}
			}
		default:
			check.Status = "missing"
			check.Evidence = ""
			check.Note = "逻辑审稿返回了无效状态，无法证明该结果已经发生"
		}
		recovered = append(recovered, check)
	}
	return recovered
}

// recoverExplicitTerminalLogicOutcome handles a narrow reviewer false-negative:
// the model can mark an event missing after choosing a nearby but incomplete
// quote even though another controlled quote states the terminal result
// verbatim. Only explicit, already-completed relationship, authorization and
// memory-restoration phrases are recovered; plans, conditions, negations and
// conflicts stay missing for the ordinary hard gate.
func recoverExplicitTerminalLogicOutcome(
	requirement string,
	catalog []logicEvidenceQuote,
) (logicEvidenceQuote, bool) {
	requirement = compactLogicOutcomeText(requirement)
	relationship := containsAny(requirement, "关系破裂", "关系决裂", "彻底决裂")
	authorization := containsAny(requirement, "获准进驻", "授权进驻", "批准进驻", "获得进驻授权")
	memoryRestoration := isExplicitMemoryRestorationRequirement(requirement)
	if !relationship && !authorization && !memoryRestoration {
		return logicEvidenceQuote{}, false
	}
	for _, quote := range catalog {
		evidence := compactLogicOutcomeText(quote.Text)
		affirmative := false
		if relationship {
			affirmative = containsAny(evidence,
				"关系已经破裂", "关系彻底破裂", "关系破裂了",
				"已经决裂", "彻底决裂", "正式决裂",
			) && !containsAny(evidence,
				"关系没有破裂", "关系并未破裂", "关系尚未破裂", "关系不会破裂",
				"不能让关系破裂", "避免关系破裂", "防止关系破裂", "如果关系破裂",
				"若关系破裂", "一旦关系破裂", "可能关系破裂", "差点关系破裂", "险些关系破裂",
			)
		}
		if authorization {
			affirmative = containsAny(evidence,
				"已获准进驻", "获准进驻", "已授权进驻", "正式授权进驻",
				"已批准进驻", "正式批准进驻", "已许可进驻",
			) && !containsAny(evidence,
				"未获准进驻", "尚未获准进驻", "没有获准进驻", "没获准进驻",
				"如果获准进驻", "若获准进驻", "一旦获准进驻", "能否获准进驻",
				"申请获准进驻", "争取获准进驻", "希望获准进驻", "等待获准进驻",
			)
		}
		if memoryRestoration {
			affirmative = isAffirmativeMemoryRestorationEvidence(evidence)
			if affirmative && memoryRestorationRequiresCausalAnchor(requirement) &&
				!isAffirmativeMemoryCausalAnchor(evidence) {
				affirmative = false
			}
		}
		if affirmative && explicitLogicOutcomeEvidenceGap(requirement, quote.Text) == "" {
			return quote, true
		}
	}
	return logicEvidenceQuote{}, false
}

func isExplicitMemoryRestorationRequirement(requirement string) bool {
	return strings.Contains(requirement, "记忆") && containsAny(requirement,
		"归位", "恢复", "复原", "找回", "重获", "唤醒",
	)
}

func memoryRestorationRequiresCausalAnchor(requirement string) bool {
	return containsAny(requirement, "广播", "播报", "信号", "呼唤")
}

func isAffirmativeMemoryCausalAnchor(evidence string) bool {
	return containsAny(evidence, "广播", "播报", "信号", "脉冲", "频率", "回声", "亮起") &&
		!containsAny(evidence,
			"没有广播", "没有任何广播", "并无广播", "未出现广播",
			"没有播报", "并无播报", "未出现播报",
			"没有信号", "并无信号", "未出现信号",
			"没有脉冲", "没有任何脉冲", "并无脉冲", "未出现脉冲",
		)
}

func isAffirmativeMemoryRestorationEvidence(evidence string) bool {
	if !containsAny(evidence,
		"记忆归位", "记忆恢复", "记忆复原", "记忆找回", "记忆回来", "记忆重现",
		"重新想起", "又想起", "想了起来", "想起来", "记了起来", "记起来", "记起了",
		"突然认出", "忽然认出", "认出来了", "叫出了",
		"记忆种子被唤醒", "记忆种子醒了", "种子被唤醒", "种子醒了",
	) {
		return false
	}
	return !containsAny(evidence,
		"没想起来", "没有想起来", "未想起来", "尚未想起来", "想不起来", "无法想起来",
		"没记起来", "没有记起来", "未记起来", "尚未记起来", "记不起来", "无法记起来",
		"没有恢复", "未恢复", "尚未恢复", "无法恢复", "不能恢复", "不会恢复",
		"没有归位", "未归位", "尚未归位", "无法归位",
		"没有认出", "没认出", "未认出", "尚未认出", "无法认出", "认不出",
		"没有被唤醒", "未被唤醒", "尚未被唤醒", "无法被唤醒",
		"如果", "若", "一旦", "希望", "试图", "尝试", "打算", "准备", "等待",
		"可能", "也许", "能否", "似乎", "仿佛", "好像", "几乎", "差点", "险些",
	)
}

// explicitLogicOutcomeEvidenceGap rejects a narrow set of high-confidence
// semantic false positives that exact-quote validation alone cannot catch. A
// reviewer may cite real prose about preparing, perceiving, or discussing an
// event and still incorrectly claim that the required terminal result occurred.
// Keep these checks limited to explicit result verbs so ordinary paraphrase and
// implicit character work remain the model reviewer's responsibility.
func explicitLogicOutcomeEvidenceGap(requirement, evidence string) string {
	requirement = compactLogicOutcomeText(requirement)
	evidence = compactLogicOutcomeText(evidence)
	if requirement == "" || evidence == "" {
		return ""
	}

	if strings.Contains(requirement, "记忆") && containsAny(requirement,
		"归位", "恢复", "复原", "找回", "重获", "唤醒",
	) && !containsAny(evidence,
		"归位", "恢复", "复原", "找回", "重获", "唤醒", "重新想起",
		"又想起", "想了起来", "想起来", "记了起来", "记起来", "记起",
		"记忆回来", "记忆重现", "突然认出", "忽然认出", "叫出了",
	) {
		return "所引原文只显示接触、感知或记忆画面，没有直接证明“记忆归位/恢复”的结果已经发生"
	}

	if containsAny(requirement, "永久失去", "彻底失去", "永久遗忘", "彻底遗忘") &&
		!containsAny(evidence,
			"永久失去", "彻底失去", "永久遗忘", "彻底遗忘",
			"再也想不起", "再也记不起", "已经无法想起", "永远想不起",
			"永远无法想起", "全都消失", "一片空白", "已经没了",
			"彻底没有了", "彻底忘了", "无法挽回",
		) {
		return "所引原文没有直接证明大纲要求的永久失去或不可逆遗忘结果"
	}

	if object, condition, ok := explicitExchangeRequirement(requirement); ok {
		objectAnchored := strings.Contains(evidence, object)
		if !objectAnchored {
			objectAnchored = strings.Contains(evidence, trailingLogicNounAnchor(object))
		}
		requestAnchored := containsAny(evidence, "交出", "交来", "交给", "拿出", "给我", "上缴")
		conditionAnchored := condition == "" || strings.Contains(evidence, condition) ||
			containsAny(evidence, "换取", "交换", "赦免", "免罪", "不予追究", "撤销指控", "保留身份")
		if !objectAnchored || !requestAnchored || !conditionAnchored {
			return fmt.Sprintf("所引原文没有同时证明要求交出具体物品“%s”及其交换条件“%s”", object, condition)
		}
	}

	if containsAny(requirement, "关系破裂", "关系决裂", "彻底决裂") &&
		!containsAny(evidence, "关系破裂", "关系已经破裂", "关系已破裂", "关系彻底破裂",
			"决裂", "反目", "断绝", "调解失败", "调解努力失败", "放弃了他") {
		return "所引原文只证明当下冲突，没有直接证明大纲要求的关系破裂结果"
	}

	if containsAny(requirement, "获准进驻", "授权进驻", "批准进驻", "获得进驻授权") &&
		(!containsAny(evidence, "获准", "授权", "批准", "许可", "通行令") ||
			!containsAny(evidence, "进驻", "进入", "进城", "踏足")) {
		return "所引原文没有同时证明正式授权与进驻结果"
	}

	return ""
}

func compactLogicOutcomeText(value string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || unicode.IsPunct(r) {
			return -1
		}
		return unicode.ToLower(r)
	}, strings.TrimSpace(value))
}

func containsAny(value string, candidates ...string) bool {
	for _, candidate := range candidates {
		if candidate != "" && strings.Contains(value, candidate) {
			return true
		}
	}
	return false
}

func explicitExchangeRequirement(requirement string) (object, condition string, ok bool) {
	start := strings.Index(requirement, "交出")
	if start < 0 || !containsAny(requirement[:start], "要求", "命令", "提出", "必须") {
		return "", "", false
	}
	remainder := requirement[start+len([]byte("交出")):]
	separator := strings.Index(remainder, "换取")
	separatorSize := len([]byte("换取"))
	if separator < 0 {
		separator = strings.Index(remainder, "交换")
		separatorSize = len([]byte("交换"))
	}
	if separator < 0 {
		return "", "", false
	}
	object = strings.TrimSuffix(strings.TrimSpace(remainder[:separator]), "以")
	condition = strings.TrimSpace(remainder[separator+separatorSize:])
	return object, condition, utf8.RuneCountInString(object) >= 2
}

func trailingLogicNounAnchor(value string) string {
	runes := []rune(strings.TrimSpace(value))
	if len(runes) <= 2 {
		return string(runes)
	}
	return string(runes[len(runes)-2:])
}

func chapterEvidenceAppearsInContent(content, evidence string) bool {
	normalizeWhitespace := func(value string) string {
		return strings.Join(strings.Fields(strings.TrimSpace(value)), "")
	}
	contentWithoutSpace := normalizeWhitespace(content)
	evidenceWithoutSpace := normalizeWhitespace(evidence)
	if strings.Contains(contentWithoutSpace, evidenceWithoutSpace) {
		return true
	}
	evidenceWithoutSpace = strings.Trim(evidenceWithoutSpace, "\"'“”‘’「」『』")
	if utf8.RuneCountInString(evidenceWithoutSpace) >= 6 &&
		strings.Contains(contentWithoutSpace, evidenceWithoutSpace) {
		return true
	}

	// Relays and reviewers sometimes normalize Chinese/ASCII punctuation or
	// line breaks around an otherwise verbatim quote. Ignoring only whitespace
	// and punctuation preserves the exact lexical sequence while rejecting
	// paraphrases, omitted words, and evidence assembled from separate spans.
	compact := func(value string) string {
		return strings.Map(func(r rune) rune {
			if unicode.IsSpace(r) || unicode.IsPunct(r) {
				return -1
			}
			return r
		}, value)
	}
	compactEvidence := compact(evidence)
	return utf8.RuneCountInString(compactEvidence) >= 6 &&
		strings.Contains(compact(content), compactEvidence)
}

func logicContractCheckIssues(
	requirements []logicContractRequirement,
	checks []logicContractCheck,
) []models.QualityIssue {
	byID := make(map[string]logicContractCheck, len(checks))
	for _, check := range checks {
		byID[check.ID] = check
	}
	issues := make([]models.QualityIssue, 0)
	for _, requirement := range requirements {
		check := byID[requirement.ID]
		if check.Status == "satisfied" {
			continue
		}
		contractName := "本章章纲"
		if requirement.Source == "task" {
			contractName = "本次任务合同"
		}
		message := contractName + "没有在正文中落实"
		if check.Status == "contradicted" {
			message = "正文结果与" + contractName + "互斥"
		}
		if check.Note != "" {
			message += "：" + check.Note
		}
		issues = append(issues, models.QualityIssue{
			Reviewer:   "logic_reviewer",
			Type:       "outline_deviation",
			Severity:   "critical",
			Location:   requirement.ID,
			Message:    message + "；合同要求：" + requirement.Text,
			Suggestion: "在不新增章纲外事件的前提下，现场写出该动作或结果，并保持与前后动作链连续。",
		})
	}
	return issues
}
