package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/novelbuilder/backend/internal/models"
	"go.uber.org/zap"
)

func (s *QualityService) reviewAsEditor(
	ctx context.Context,
	content, projectID, contract string,
	languages ...string,
) ([]models.QualityIssue, float64, float64, []models.QualityRewardEvent, error) {
	language := firstQualityLanguage(languages)
	contentRunes := len([]rune(content))
	evidenceCatalog := buildLogicEvidenceCatalog(content)
	numbered, paragraphs := editorReviewManuscript(content)
	editorPrompt := qualityReviewPreamble(language) + fmt.Sprintf(`你是一位资深网文编辑，从读者留存和阅读体验角度审核章节质量。

请检查以下方面并以JSON对象返回结果：
1. 节奏是否拖沓或过快
2. 章节是否有与其功能相称的有效进展；不得按字数推导应有多少回报事件，也不得要求所有题材都持续给出胜利
3. 章末钩子是否有力（读者是否想看下一章）
4. 描写是否过度或不足，景物、形容和感官细节是否真正改变人物判断、压力或行动；是否连续叠加同义比喻，或在可感知异常已经成立后穷举它没有什么、不是什么，并追加解释意义的结论尾句
5. 对话是否自然有趣：是否出现连续提问—回答—解释，是否能清楚辨认说话者，双方是否轮流复述共同已知信息，公开说法与真实目的之间是否存在符合人物处境的偏差
6. 情绪是否可信地参与因果：关键刺激是否引起与人物欲望、偏见和利害一致的心理阻力、自我辩解或误判，并在注意偏移、不合算的选择、动作或关系后果中留下痕迹；人物可以改变态度，也可以拒绝改变，但后者造成的压力或代价应当可见，而不是全程只贴情绪标签、增加成段自我分析，或面无表情地交代事件。不得把章首章末态度位移设为每章配额，也不得要求每个场景机械重复“触发—波动—后果”三段式
7. 是否解释过满：是否把每个异常、动机和伏笔立刻说透，是否缺少让读者根据细节推断的留白
8. 段落是否碎裂：是否把大量20-60字短句逐句单独成段；同一动作、视角和信息单元应合并，短段只保留给强调和断章
9. 是否把一段时间按“接着发生什么、然后发生什么”的顺序概括成流水账，缺少可见的当场目标、阻力、选择、反应和后果；时间顺序本身不是问题，只有用概述替代关键场景才是问题

改进建议必须以减少赘余、合并同义信息、恢复人物因果或保留信息差为优先；不得把普通俗套替换成更华丽更长的比喻，不得建议增加无功能的形容词、感官、库存生理反应或解释性心理。
心理深度不按内心独白字数判断；人物选择性注意、避开的念头、错误反应、沉默造成的交流后果和后续选择都可以构成有效心理证据。留白也不能靠隐藏视角人物必然知道且会影响行动的事实制造。
判断情绪因果前，先通读刺激发生处到章末，核对最能反驳该判断的一次选择及其代价。若人物因刺激而误判、隐瞒、毁损物品、拒绝原本有利的交易或另选了代价更高的路，不能以缺少心理独白、反应短或隔了几段为由判定毫无反应。不要把人物已在做的事再作为缺失项要求补写。
若本章主要刺激或冲突已经现场发生，但视角人物前后的注意、判断、话语、动作、选择和关系均无任何可追踪响应，或只直述情绪后立即无后果复位，必须列为 severity=critical、type=emotion。此类问题的 location 必须写成“第X段（刺激）→第Y段（后续）”，X、Y 取自正文行首标号，且 X 小于 Y。message 中必须用中文引号逐字摘录第X段、第Y段各一段不同的连续原文（各4～80字），逐项核对并说明为何后续行为没有承受任何影响。不得把别段的句子移到此处，不可拼接、概括或用省略号代替。低强度日常场景、克制型人物或没有态度反转，本身不等于情绪平直。
正文行首的【第X段】仅供定位，引用时去掉标号。每条问题须有正文依据；无法指出实际阅读障碍的个人措辞偏好无需列出。warning 用于明显影响阅读的问题，局部可选润色用 info。不得为凑足条数假设问题。
提交前逐条核对结论与严重程度。若你的核对结果是刺激已经改变人物行为，且建议保留原有反应，无需改动，说明该项检查通过，不能把这条正面评价写入 issues。

本章约 %d 字，共 %d 个自然段。空行与分隔符不计段数，Q 编号是证据编号，不是自然段号。reward_event_count 只如实统计本章中真正改变角色处境的进展、兑现、反转、获益或局部胜利，同一因果结果只计一次；纯能力展示、重复信息和无代价巧合不得计入。该数值只用于跨章观察，不存在本章目标值，不得据此拆分事件、虚增反转，或把自然的心理余波、关系停顿和信息留白判成无效内容。

	必须在 reward_events 中逐项列出每个有效小回报的正文位置、发生事件、可观察结果、角色付出的代价，并从下方受控正文证据目录选择一个能同时支撑行动与可观察结果的 evidence_id。不得手工改写、概括、拼接多个编号或引用审稿合同，evidence 字段始终留空，由系统映射原文；目录中没有单项完整证据的事件不得列入。reward_event_count 必须严格等于 reward_events 的条数；同义重复、没有结果、没有代价或没有可核验证据的条目不得列入。低于参考值时如实计数即可，不得仅因数值不足建议新增事件或拆分现有事件；只有正文确实缺少与本章功能相称的处境、信息、关系、选择、风险或代价变化时，才另列 pacing 问题并引用具体证据。hook_strength 是章末继续阅读吸引力，范围0到1。

	【受控正文证据目录】
	%s

	返回格式：{"reward_event_count":2,"reward_events":[{"location":"第X段","event":"角色采取的动作","result":"改变处境的可观察结果","cost":"为结果付出的代价","evidence_id":"Q0001","evidence":""}],"hook_strength":0.8,"issues":[{"type":"pacing|reward|hook|description|dialogue|emotion|exposition|paragraph|narrative_summary","severity":"critical|warning|info","location":"第X段","message":"问题描述","suggestion":"改进建议"}]}
issues最多返回5条最重要问题；没有问题时返回空数组。
	只返回JSON对象，不要其他文字。`, contentRunes, paragraphs, formatLogicEvidenceCatalog(evidenceCatalog))
	raw, complete, reviewErr := s.requestStructuredQualityReview(
		ctx, projectID, "editor", editorPrompt+"\n\n【本章审查合同】\n"+contract, numbered,
		func(raw string) error {
			return validateEditorReviewResponseForContent(raw, content)
		},
	)
	if raw == "" && reviewErr != nil {
		return nil, 0, 0, nil, reviewErr
	}
	candidate := extractJSON(raw)
	if !strings.HasPrefix(strings.TrimSpace(candidate), "{") {
		return nil, 0, 0, nil, fmt.Errorf("editor review returned no JSON object")
	}
	result, repaired, parseErr := parseEditorReview(candidate)
	if parseErr != nil {
		if !complete {
			return nil, 0, 0, nil, incompleteQualityReviewError("editor", reviewErr)
		}
		return nil, 0, 0, nil, fmt.Errorf("parse editor review: %w", parseErr)
	}
	resolvedRewardEvents, evidenceIDMismatch := resolveEditorRewardEvidenceIDs(
		result.RewardEvents, evidenceCatalog,
	)
	if evidenceIDMismatch {
		repaired = true
	}
	verifiedRewardEvents := normalizeEditorRewardEventsForContent(resolvedRewardEvents, content)
	if len(verifiedRewardEvents) != len(result.RewardEvents) {
		repaired = true
	}
	result.RewardEvents = verifiedRewardEvents
	result.RewardEventCount = len(verifiedRewardEvents)
	evidenceRecovered := false
	if !complete {
		if recovered, ok := recoverEditorEvidenceIssuesAfterExhaustion(
			result.Issues, content, reviewErr,
		); ok {
			result.Issues = recovered
			complete = true
			evidenceRecovered = true
		}
	}
	if !complete {
		result.Issues = append([]models.QualityIssue{{
			Type:       "review_integrity",
			Severity:   "critical",
			Location:   "全章",
			Message:    "编辑审稿在角色内重试后仍不完整，或回报计数、逐项字段与正文原文证据不一致",
			Suggestion: "必须重新审稿并为每个真实回报提供逐字摘自本章的完整、去重证据后才能通过",
		}}, result.Issues...)
	} else {
		integrityIssues := make([]models.QualityIssue, 0, 2)
		if evidenceRecovered {
			integrityIssues = append(integrityIssues, models.QualityIssue{
				Type:       "review_integrity",
				Severity:   "info",
				Location:   "全章",
				Message:    "编辑审稿重试后仍有无效段号、顺序错误或缺少对应段落的原文证据，系统已删除越界项并将证据不完整的观察降为警告",
				Suggestion: "正文质量仍由其他有效审稿结果和确定性门禁判断；该证据修复本身不触发正文增写",
			})
		}
		if repaired {
			integrityIssues = append(integrityIssues, models.QualityIssue{
				Type:       "reward_evidence",
				Severity:   "info",
				Location:   "全章",
				Message:    "编辑审稿的回报计数、去重结果或逐字证据不一致，已仅保留正文中可核验的事件",
				Suggestion: "该指标只用于跨章观察，不触发正文增写；后续统计以已核验事件为准",
			})
		}
		result.Issues = append(integrityIssues, result.Issues...)
	}
	result.Issues = normalizeQualityIssues(result.Issues, 6)
	if result.RewardEventCount < 0 {
		result.RewardEventCount = 0
	}
	rewardDensity := 0.0
	if contentRunes > 0 {
		rewardDensity = math.Round((float64(result.RewardEventCount)*1000/float64(contentRunes))*100) / 100
	}
	if !complete {
		return result.Issues, rewardDensity, clampProbability(result.HookStrength), result.RewardEvents,
			incompleteQualityReviewError("editor", reviewErr)
	}
	return result.Issues, rewardDensity, clampProbability(result.HookStrength), result.RewardEvents, nil
}

func validateEditorReviewResponse(raw string) error {
	candidate := extractJSON(raw)
	if !strings.HasPrefix(strings.TrimSpace(candidate), "{") {
		return errors.New("editor review returned no JSON object")
	}
	_, repaired, err := parseEditorReview(candidate)
	if err != nil {
		return err
	}
	if repaired {
		return errors.New("editor review has incomplete or inconsistent reward evidence")
	}
	return nil
}

func validateEditorReviewResponseForContent(raw, content string) error {
	candidate := extractJSON(raw)
	if !strings.HasPrefix(strings.TrimSpace(candidate), "{") {
		return errors.New("editor review returned no JSON object")
	}
	var envelope struct {
		RewardEventCount *int                   `json:"reward_event_count"`
		RewardEvents     *[]editorRewardEvent   `json:"reward_events"`
		HookStrength     *float64               `json:"hook_strength"`
		Issues           *[]models.QualityIssue `json:"issues"`
	}
	if err := json.Unmarshal([]byte(candidate), &envelope); err != nil {
		return fmt.Errorf("decode complete editor review: %w", err)
	}
	if envelope.RewardEventCount == nil || envelope.RewardEvents == nil ||
		envelope.HookStrength == nil || envelope.Issues == nil {
		return errors.New("editor review lacks required fields")
	}
	_, _, err := parseEditorReview(candidate)
	if err != nil {
		return err
	}
	if err := validateEditorCriticalEmotionEvidence(*envelope.Issues, content); err != nil {
		return err
	}
	if err := validateEditorIssueParagraphReferences(*envelope.Issues, content); err != nil {
		return err
	}
	// Reward density is advisory. The caller still verifies each quote, drops
	// unsupported or duplicate events and records an informational issue. JSON
	// envelope damage remains retryable and eventually fails closed.
	return nil
}

var editorParagraphLocationPattern = regexp.MustCompile(`(?:第\s*)?([0-9]{1,6})(?:\s*[-—–~～至到]\s*([0-9]{1,6}))?\s*段`)

// Only paragraph-based reviewers see these labels. Keep the original
// manuscript for word counts, exact-quote resolution and persistence.
func editorReviewManuscript(content string) (string, int) {
	var out strings.Builder
	out.Grow(len(content))
	count := walkEditorParagraphs(content, func(number int, line string) {
		if number > 0 {
			fmt.Fprintf(&out, "【第%d段】", number)
		}
		out.WriteString(line)
		out.WriteByte('\n')
	})
	return strings.TrimSuffix(out.String(), "\n"), count
}

func narrativeParagraphCount(content string) int {
	return walkEditorParagraphs(content, nil)
}

func walkEditorParagraphs(content string, visit func(int, string)) int {
	count := 0
	for line := range strings.SplitSeq(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		number := 0
		if line != "***" {
			count++
			number = count
		}
		if visit != nil {
			visit(number, line)
		}
	}
	return count
}

func editorIssueParagraphReferences(issue models.QualityIssue) []int {
	return editorParagraphReferences(issue.Location + " " + issue.Message + " " + issue.Suggestion)
}

func editorParagraphReferences(text string) []int {
	matches := editorParagraphLocationPattern.FindAllStringSubmatch(text, -1)
	references := make([]int, 0, len(matches)*2)
	for _, match := range matches {
		for _, raw := range match[1:] {
			if raw == "" {
				continue
			}
			paragraph, err := strconv.Atoi(raw)
			if err == nil {
				references = append(references, paragraph)
			}
		}
	}
	return references
}

func orderedEditorEmotionLocation(location string) bool {
	// A paragraph in the suggested rewrite cannot serve as evidence that
	// the original chapter contains a second, later scene.
	positions := editorParagraphReferences(location)
	return len(positions) == 2 && positions[0] > 0 && positions[0] < positions[1]
}

func validateEditorIssueParagraphReferences(issues []models.QualityIssue, content string) error {
	paragraphCount := narrativeParagraphCount(content)
	for _, issue := range issues {
		for _, paragraph := range editorIssueParagraphReferences(issue) {
			if paragraph < 1 || paragraph > paragraphCount {
				return fmt.Errorf(
					"editor issue paragraph reference %d outside chapter range 1-%d",
					paragraph, paragraphCount,
				)
			}
		}
	}
	return nil
}

func editorParagraphText(content string) []string {
	var paragraphs []string
	walkEditorParagraphs(content, func(number int, line string) {
		if number != 0 {
			paragraphs = append(paragraphs, line)
		}
	})
	return paragraphs
}

// A valid pair of paragraph numbers alone does not ground a critical claim.
// Match two distinct quotes to the two cited paragraphs, never to the
// suggestion, the whole chapter or the reviewer's other observations.
func editorEmotionQuotesMatch(issue models.QualityIssue, paragraphs []string) bool {
	positions := editorParagraphReferences(issue.Location)
	if len(positions) != 2 || positions[0] <= 0 || positions[0] >= positions[1] || positions[1] > len(paragraphs) {
		return false
	}
	var first, second string
	for _, quote := range extractLogicIssueQuotedEvidence(issue.Message) {
		key := strings.Join(strings.Fields(quote), "")
		if len([]rune(key)) < 4 {
			continue
		}
		if chapterEvidenceAppearsInContent(paragraphs[positions[0]-1], quote) {
			if second != "" && second != key {
				return true
			}
			first = key
		}
		if chapterEvidenceAppearsInContent(paragraphs[positions[1]-1], quote) {
			if first != "" && first != key {
				return true
			}
			second = key
		}
	}
	return false
}

// A reviewer sometimes returns a successful check as a critical finding.
// Never decide the score from keywords. Ask the reviewer for a consistent
// verdict, and fail closed on exhaustion. Ignore dialogue and mixed critiques.
func contradictoryEmotionFinding(issue models.QualityIssue) bool {
	analysis := logicIssueQuotedEvidencePattern.ReplaceAllString(issue.Message, " ")
	advice := logicIssueQuotedEvidencePattern.ReplaceAllString(issue.Suggestion, " ")
	if !containsAny(analysis, "直接改变了", "确实改变了", "已经改变了", "已改变了", "明确推动了", "已经推动了", "产生了可追踪", "已有可追踪") ||
		!containsAny(analysis, "选择", "反应", "动作", "行为", "注意", "判断") ||
		!containsAny(advice, "无需改", "不用改", "无需补", "不必补", "不需修改", "可保留", "建议保留", "保持原文") {
		return false
	}
	return !containsAny(analysis+" "+advice, "但", "却", "然而", "仍", "并非", "反而", "不过", "不足", "不够",
		"缺", "未", "没有", "并不", "无后果", "无反应", "不成立", "不可信", "复位", "断裂", "需要补", "建议补", "应当补")
}

func validateEditorCriticalEmotionEvidence(issues []models.QualityIssue, content string) error {
	paragraphs := editorParagraphText(content)
	paragraphCount := len(paragraphs)
	for _, issue := range issues {
		if !strings.EqualFold(strings.TrimSpace(issue.Type), "emotion") ||
			!isCriticalSeverity(issue.Severity) {
			continue
		}
		references := editorIssueParagraphReferences(issue)
		for _, paragraph := range references {
			if paragraph < 1 || paragraph > paragraphCount {
				return fmt.Errorf(
					"editor critical emotion evidence cites paragraph outside chapter range 1-%d",
					paragraphCount,
				)
			}
		}
		if !orderedEditorEmotionLocation(issue.Location) {
			return fmt.Errorf(
				"editor critical emotion evidence must cite two distinct valid paragraph positions in location, stimulus before response within chapter range 1-%d",
				paragraphCount,
			)
		}
		if !editorEmotionQuotesMatch(issue, paragraphs) {
			return errors.New("editor critical emotion evidence requires separate exact quotes from both cited paragraphs")
		}
		if contradictoryEmotionFinding(issue) {
			return errors.New("editor contradictory emotion finding: positive conclusion and preservation advice marked critical")
		}
	}
	return nil
}

func recoverEditorEvidenceIssuesAfterExhaustion(
	issues []models.QualityIssue,
	content string,
	reviewErr error,
) ([]models.QualityIssue, bool) {
	if reviewErr == nil {
		return issues, false
	}
	message := strings.ToLower(reviewErr.Error())
	if !strings.Contains(message, "editor critical emotion evidence") &&
		!strings.Contains(message, "editor issue paragraph reference") {
		return issues, false
	}

	paragraphs := editorParagraphText(content)
	paragraphCount := len(paragraphs)
	recovered := make([]models.QualityIssue, 0, len(issues))
	for _, issue := range issues {
		references := editorIssueParagraphReferences(issue)
		outOfRange := false
		for _, paragraph := range references {
			if paragraph < 1 || paragraph > paragraphCount {
				outOfRange = true
				break
			}
		}
		if outOfRange {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(issue.Type), "emotion") &&
			isCriticalSeverity(issue.Severity) && !editorEmotionQuotesMatch(issue, paragraphs) {
			if len(references) == 0 {
				continue
			}
			issue.Severity = "warning"
		}
		recovered = append(recovered, issue)
	}
	if validateEditorCriticalEmotionEvidence(recovered, content) != nil ||
		validateEditorIssueParagraphReferences(recovered, content) != nil {
		return issues, false
	}
	return recovered, true
}

type editorReviewResult struct {
	RewardEventCount int                   `json:"reward_event_count"`
	RewardEvents     []editorRewardEvent   `json:"reward_events"`
	HookStrength     float64               `json:"hook_strength"`
	Issues           []models.QualityIssue `json:"issues"`
}

type editorRewardEvent = models.QualityRewardEvent

var (
	editorRewardCountRe  = regexp.MustCompile(`"reward_event_count"\s*:\s*([0-9]+)`)
	editorHookStrengthRe = regexp.MustCompile(`"hook_strength"\s*:\s*([0-9]+(?:\.[0-9]+)?)`)
)

func parseEditorReview(raw string) (editorReviewResult, bool, error) {
	var payload struct {
		RewardEventCount *int                  `json:"reward_event_count"`
		RewardEvents     *[]editorRewardEvent  `json:"reward_events"`
		HookStrength     *float64              `json:"hook_strength"`
		Issues           []models.QualityIssue `json:"issues"`
	}
	if err := json.Unmarshal([]byte(raw), &payload); err == nil {
		if payload.RewardEventCount == nil || payload.RewardEvents == nil || payload.HookStrength == nil {
			return editorReviewResult{}, false, errors.New("response lacks reward_event_count, reward_events, or hook_strength")
		}
		events := normalizeEditorRewardEvents(*payload.RewardEvents)
		integrityMismatch := *payload.RewardEventCount != len(events)
		return editorReviewResult{
			RewardEventCount: len(events),
			RewardEvents:     events,
			HookStrength:     *payload.HookStrength,
			Issues:           payload.Issues,
		}, integrityMismatch, nil
	}
	var result editorReviewResult
	rewardMatch := editorRewardCountRe.FindStringSubmatch(raw)
	hookMatch := editorHookStrengthRe.FindStringSubmatch(raw)
	if len(rewardMatch) != 2 || len(hookMatch) != 2 {
		return result, false, fmt.Errorf("truncated response lacks required scalar fields")
	}
	reward, rewardErr := strconv.Atoi(rewardMatch[1])
	hook, hookErr := strconv.ParseFloat(hookMatch[1], 64)
	if rewardErr != nil || hookErr != nil {
		return result, false, fmt.Errorf("invalid recovered scalar fields")
	}
	result.RewardEventCount = reward
	result.HookStrength = hook
	if start := strings.Index(raw, `"issues"`); start >= 0 {
		array := raw[start:]
		if left, right := strings.Index(array, "["), strings.LastIndex(array, "]"); left >= 0 && right > left {
			if err := json.Unmarshal([]byte(array[left:right+1]), &result.Issues); err != nil {
				// The scalar fields are still useful for the metric gate, while a
				// damaged UTF-8/issues tail must not abort all four reviewers. The
				// caller adds a critical review_integrity issue and forces a retry.
				result.Issues = nil
			}
		}
	}
	return result, true, nil
}

func normalizeEditorRewardEvents(events []editorRewardEvent) []editorRewardEvent {
	normalized := make([]editorRewardEvent, 0, len(events))
	seen := make(map[string]struct{}, len(events))
	for _, event := range events {
		event.Location = strings.TrimSpace(event.Location)
		event.Event = strings.TrimSpace(event.Event)
		event.Result = strings.TrimSpace(event.Result)
		event.Cost = strings.TrimSpace(event.Cost)
		event.EvidenceID = strings.ToUpper(strings.TrimSpace(event.EvidenceID))
		event.Evidence = strings.TrimSpace(event.Evidence)
		if event.Location == "" || event.Event == "" || event.Result == "" || event.Cost == "" {
			continue
		}
		key := strings.ToLower(event.Event + "\x00" + event.Result)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		normalized = append(normalized, event)
	}
	return normalized
}

func resolveEditorRewardEvidenceIDs(
	events []editorRewardEvent,
	catalog []logicEvidenceQuote,
) ([]editorRewardEvent, bool) {
	resolved := make([]editorRewardEvent, 0, len(events))
	mismatch := false
	for _, event := range events {
		event.EvidenceID = strings.ToUpper(strings.TrimSpace(event.EvidenceID))
		if event.EvidenceID != "" {
			quote, exists := logicEvidenceQuoteByID(catalog, event.EvidenceID)
			if !exists {
				mismatch = true
				continue
			}
			event.Evidence = quote
		}
		resolved = append(resolved, event)
	}
	return resolved, mismatch
}

func normalizeEditorRewardEventsForContent(events []editorRewardEvent, content string) []editorRewardEvent {
	verified := make([]editorRewardEvent, 0, len(events))
	for _, event := range normalizeEditorRewardEvents(events) {
		evidenceRunes := len([]rune(event.Evidence))
		if evidenceRunes < 8 || evidenceRunes > 240 || !chapterEvidenceAppearsInContent(content, event.Evidence) {
			continue
		}
		verified = append(verified, event)
	}
	return verified
}

func (s *QualityService) reviewAsReader(
	ctx context.Context,
	content, projectID, contract string,
	languages ...string,
) ([]models.QualityIssue, error) {
	language := firstQualityLanguage(languages)
	numbered, _ := editorReviewManuscript(content)
	paragraphs := editorParagraphText(content)
	systemPrompt := qualityReviewPreamble(language) + `你是一位资深网文读者，善于识别AI生成的文本"味道"。

请检查以下AI味特征：
1. 对话是否每句都完整规范（人类对话有省略、打断、答非所问）
2. 全章或关键场景的情绪是否长期平直，是否只有标签或库存动作，而没有与人物欲望、偏见和利害一致的具体触发、心理阻力、误判和选择后果；直述情绪本身不能单独判为AI味，也不得要求每场机械套用同一情绪公式
3. 句法、停顿和段落是否跨场景机械重复；不得建议按固定比例轮换长短句或刻意插入极短句
4. 主语、代词或人名是否以不符合目标语言自然句法的方式机械重复；不得把中文省略主语规则套用于英语或日语
5. 是否使用了"他心想"/"想到这里"等AI常用过渡
6. 章节结尾是否有AI式总结/展望/升华段（"他知道这只是开始""更大的挑战还在后面"等）
7. 是否把所有线索、动机和事实一次性解释清楚，是否在异常细节之后穷举“没有什么、也不是什么”，或用“这意味着/这说明/他终于意识到”替读者下结论，缺少矛盾行为、半句线索和读者推断空间
8. 是否大量使用“没有X，也没有Y”“不是X，也不是Y”或“不是X，更像Y”等整齐的先否定后辨析句架，在具体描写后重复解释同一信息
9. 是否把大量20-60字短句逐句单独成段，或用连续问答对白替代叙事、心理因果和人物反应
10. 对话换人时是否难以辨认说话者，人物声线是否趋同，问答是否总是完整、正确地交代剧情，是否让双方轮流复述彼此已经知道的信息
11. 是否把一段时间按先后顺序概括成事项清单，用“随后、接着、几天里”串联结果却略过关键选择、人物反应和关系后果；时间顺序本身不是AI证据，只有概述替代了应当现场化的关键场景才是问题
12. 一章内是否塞入了过多事件（超过3件主要事件=信息过载=AI感强烈）
13. 是否把人物体验写成“困惑37%、恐惧18%”式诊断报告，或在动作与比喻之后用“这很关键”等短结论替读者判断；世界观中的仪器读数只有在会改变人物选择时才有叙事价值
14. 是否全章密集使用“像是/仿佛/犹如”等装饰性比喻，或出现语法残缺、搭配断裂的句子；必须引用具体原句，不能仅凭某个“像”字判定

校准规则：
- 单章按时间顺序推进完全正常；不得仅因没有插叙、倒叙或闪回而判定AI味。
- 单一POV和以空行或 *** 明确分隔的多POV都可以是稳定叙事。当章纲明确要求展示另一角色的行动、且正文使用场景分隔时，不得把这种叙事判为视角泄露；只有同一场景内无分隔跳切、同一段从甲的观察突然切到远处乙的身体感受/内心且没有可见转场，或角色把不可能知道的信息当作行动依据，才是视角问题。视角问题必须引用跳切前后的连续原句。
- 不得建议为了变化而额外切换视角。
- 品牌、食物、感官细节、负面情绪或某个常见词单独出现都不能作为AI证据；必须结合人物、地域、场景功能和跨段重复判断。
- 不得把一种库存表达替换成另一种库存生理反应，也不得为了“人味”强塞形容词、感官或负面情绪。
- 改进建议优先删除、合并或改写人物因果，不提供更华丽、更长的替换句；审稿意见会进入自动重写上下文，任何建议都必须避免制造新的赘述和模板。
- 每条问题必须引用正文中的具体位置或短语。只有多处重复、明显破坏阅读体验的问题才可标为warning；本角色不得给出critical，硬性拦截由一致性审稿、量化阈值和确定性指纹规则负责。
- 以正文行首【第X段】为唯一自然段编号，标号本身不属于原文。后一句仍在同一行就是同一段。判断“单独成段”前必须核对该段的全部文字，勿把停顿或短句误认为另起一段。单段问题在 location 写对应段号并在 message 中用中文引号引用该段原文；跨段问题列出涉及的段号或写全文。注意通读下一段，不能将人物已作出的选择判作缺失。
- 没有具体证据时返回空数组，不要为了凑数制造问题。

返回格式：[{"type": "ai_smell", "severity": "warning|info", "location": "第X段/第X句", "message": "问题描述", "suggestion": "具体改写方向"}]
	只返回JSON数组。` + "\n\n【本章审查合同】\n" + contract
	raw, complete, err := s.requestStructuredQualityReview(
		ctx, projectID, "reader", systemPrompt, numbered, func(raw string) error {
			return validateReaderReviewResponse(raw, paragraphs)
		},
	)
	if raw == "" && err != nil {
		return nil, err
	}
	issues := parseIssues(raw)
	if !complete && s.logger != nil {
		s.logger.Warn("reader review exhausted structured retries", zap.Error(err))
	}
	if !complete {
		issues = append([]models.QualityIssue{{
			Type:       "review_integrity",
			Severity:   "critical",
			Location:   "全章",
			Message:    "读者审稿重试后仍存在结构不完整或段落证据不一致的问题",
			Suggestion: "请重新审稿并核对原文引句、实际段号和分段情况",
		}}, issues...)
	}
	normalized := normalizeReaderIssues(issues)
	if !complete {
		return normalized, incompleteQualityReviewError("reader", err)
	}
	return normalized, nil
}

var readerStandaloneClaim = regexp.MustCompile(`(?:^|[，。；：！？、]|且|又)\s*“([^”\n]{2,80})”\s*(?:被)?(?:单独|独立)成段`)

// Ask for a correction when a reader cites a passage from another paragraph
// or labels a sentence inside a longer paragraph as a paragraph of its own.
// Do not infer an error from a paraphrase, or try to grade aesthetic judgments.
func validateReaderReviewResponse(raw string, paragraphs []string) error {
	issues, err := parseIssuesStrict(raw)
	if err != nil {
		return err
	}
	trim := func(s string) string {
		return strings.TrimFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsPunct(r) })
	}
	manuscript := strings.Join(paragraphs, "\n")
	for _, issue := range issues {
		positions := editorParagraphReferences(issue.Location)
		for _, p := range positions {
			if p < 1 || p > len(paragraphs) {
				return errors.New("reader paragraph evidence outside chapter range")
			}
		}
		scope := paragraphs
		if len(positions) == 1 {
			p := positions[0] - 1
			scope = paragraphs[p : p+1]
			matchesHere, matchesElsewhere := false, false
			for _, quote := range extractLogicIssueQuotedEvidence(issue.Message) {
				if len([]rune(quote)) < 4 {
					continue
				}
				if strings.Contains(paragraphs[p], quote) {
					matchesHere = true
					break
				}
				matchesElsewhere = matchesElsewhere || strings.Contains(manuscript, quote)
			}
			if matchesElsewhere && !matchesHere {
				return errors.New("reader paragraph evidence quotes a different paragraph")
			}
		}
		for _, match := range readerStandaloneClaim.FindAllStringSubmatch(issue.Message, -1) {
			detail := trim(match[1])
			embedded := false
			for _, line := range scope {
				if trim(line) == detail {
					embedded = false
					break
				}
				embedded = embedded || (detail != "" && strings.Contains(line, detail))
			}
			if embedded {
				return errors.New("reader paragraph evidence mistakes a sentence for a standalone paragraph")
			}
		}
	}
	return nil
}

func normalizeReaderIssues(issues []models.QualityIssue) []models.QualityIssue {
	for i := range issues {
		if strings.EqualFold(strings.TrimSpace(issues[i].Type), "review_integrity") {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(issues[i].Severity), "critical") {
			issues[i].Severity = "warning"
		}
		description := strings.ToLower(issues[i].Message + " " + issues[i].Suggestion)
		if strings.Contains(description, "线性") ||
			strings.Contains(description, "缺少插叙") ||
			strings.Contains(description, "缺少倒叙") ||
			strings.Contains(description, "缺少闪回") ||
			strings.Contains(description, "缺少视角切换") {
			issues[i].Severity = "info"
		}
	}
	return issues
}

func (s *QualityService) reviewAsLogicReviewer(
	ctx context.Context,
	content, projectID, chapterID, contract string,
	generationRequests ...models.GenerateChapterRequest,
) ([]models.QualityIssue, error) {
	contextPack, priorProse, err := s.buildLogicReviewContext(ctx, projectID, chapterID, content, contract)
	if err != nil {
		return nil, err
	}
	var requestOverride *models.GenerateChapterRequest
	if len(generationRequests) > 0 {
		requestOverride = &generationRequests[0]
	}
	requirements, err := s.loadLogicContractRequirementsForRequest(
		ctx, projectID, chapterID, requestOverride,
	)
	if err != nil {
		return nil, err
	}
	evidenceCatalog := buildLogicEvidenceCatalog(content)

	systemPrompt := fmt.Sprintf(`你是一位逻辑审稿人，专门检查小说的世界观、人物、时间线一致性。

以下是本章审稿必须优先使用的结构化上下文。世界宪法、正式蓝图、章纲、本次生成验收合同和已审批前序正文是硬事实；角色 current_state、章节摘要、关系聚合与自动跟踪账本是正文派生的可修复索引，不得反过来凌驾于产生它们的正文。若正文只与派生索引冲突，应返回 type=logic、severity=warning，明确要求重新结算或同步索引，不能要求重写正文，也不能关闭世界观、人物或时间线硬门。角色档案中的 desire、flaw、growth_cost、final_state 和家族秘密描述全书跨度，不是每章清单；只有本章大纲、到期伏笔计划、本次任务合同或已审批前序正文明确要求本章兑现时，缺席才是问题。不得仅因某个角色在本章没有展示未来愿望、学者背景、成长线或未到期秘密，就建议向正文增写细节。只有正文与硬事实存在可引用的明确互斥证据时才可标 critical。参考作品角色已从正式角色证据中排除，不得凭参考作品身份审判当前小说角色。若上下文不足，也要标明需要补充的信息。

%s

请检查以下方面：
1. 逐句核对正文涉及的具名人物职业、亲属关系、身份、来历、年龄、能力、持有物与角色档案；正文主动说出的事实与硬档案互斥时必须报 critical，不得因情节大体合理而略过
2. 世界观规则是否被违反
3. 时间线是否有矛盾；必须逐段检查相邻动作链，人物已经被锁在房内、开始逃亡、抵达新地点或获得新知后，若无场景分隔、回忆标记或明确转场却突然倒回较早审讯/动作阶段，应标记为 critical timeline，而不是只检查“上午/下午”等时间词。仅仅两个动作写在相邻自然段、没有 *** 或额外时间标记，不构成时间线问题；同一地点内按章纲顺序连续发生的动作不需要场景分隔。只有两处原句能证明动作阶段倒回、同一人物位置互斥、同一结果重复发生或不可能的时间跨度时，才能判 critical，不得只以“建议添加转场/分隔”作为硬问题
4. 对照已审批前序正文节选，逐项检查是谁为谁做了什么、物品在谁手中、债务是否已付、伤势和时限。人物关系或动作主体颠倒、未经事件就把未完成事项说成已经完成时，若有明确互斥原句，列为 logic 或 timeline 的 critical。跨章问题须在 message 中用中文引号分别逐字引用一处已审批前序正文和一处本章正文，注明前文章号。不得用摘要代替原文，不要把推测、人物撒谎、有过程的变化或节选没有提及的事当作矛盾。
5. 是否违背本章大纲、前序摘要、伏笔埋设/回收计划或术语定义
6. 是否出现人工修改后状态未同步导致的连续性错误
7. 章纲的最后一个事件是本章的断章边界：如果它只要求决定、出发、接近、准备或提出方案，正文在该动作/直接结果后不得继续写抵达后的新场景、执行下一步、植入/战斗/揭示等后续结果。若正文确实越过该边界，必须返回一条 type=timeline、severity=critical 的问题，并在 message 中用中文引号逐字引用“最后一个章纲事件已经落地”的正文句和“越界后续动作”的正文句；不得仅用段号或概括。

审查只报告缺失或冲突，不报告“时间线清晰”“符合逻辑”“完整呈现”等肯定性观察。角色弧和伏笔必须按明确计划节点判断，不能把人物档案中的长期可能性改写成本章新增任务。

【必须逐条证明的章纲与本次任务原子合同】
%s

【受控正文证据目录】
%s

contract_checks 必须覆盖上方每个 ID，顺序不限但不得遗漏或重复。没有全章标记的 H 项与 E 项均须逐条引用证据，H 只是任务来源标识。status 只能是 satisfied、missing、contradicted。普通动作/结果项必须以正文中已经发生的事实为准。将直接体现核心动作、判断或最终结果的一个 Q 编号放在 evidence_id。地点、人物、物品来历、前因、动作的另一步等若分布在同一事件的不同段落，可将至多四个互不相同的其他 Q 编号放进 support_ids，逐条核验主体、时序和因果，不要求一个段落同时说完所有事实。单条足够时 support_ids 返回 []。不得拼接成新引文，不能用无关人物或其他事件补证。只准备、打算或尝试，不能证明动作已经完成。例如“解开身份牌”不能证明“撕毁身份牌”。限知叙事中的错认、误解或暂时隐瞒应核对可见线索、角色判断及行为后果，不要求旁白提前揭晓答案。未行动项须核对可行动时段、替代行动和章末状态，不能仅凭没写就推断。证据合起来仍未落实要求时必须判为 missing。只有明确标有“全章/顺序约束”的项目必须检查全文、开篇顺序、人物是否始终沉默以及禁止事项是否出现：全文确实符合时可标 satisfied 且 evidence_id 留空；一旦违反必须标 contradicted，并从目录选择直接证明违反的正文 Q 编号。missing/contradicted 必须在 note 说明缺口；evidence 字段始终返回空字符串，由系统按 evidence_id 映射原文。

issues 只返回已经证实的其他矛盾、风险或缺失证据。若某项与大纲或世界观完全一致、逻辑自洽、符合角色、未违反规则或无需修改，请不要为它生成 issues 条目；肯定性观察不能作为 critical 问题返回。每条 character/world 问题的 message 必须用中文引号逐字引用一处上方结构化硬事实和一处与之互斥的正文原句；每条 timeline/logic 问题必须逐字引用两处互斥或重复的正文原句。章纲最后事件后的越界继续属于 timeline critical，必须引用边界动作和越界动作两处原句。只给结论、段号、Q编号、概括或不存在于证据包中的所谓档案事实一律不得返回。章纲缺失只通过 contract_checks 表达，不要在 issues 中重复。

返回格式：{"contract_checks":[{"id":"E1.1","status":"satisfied|missing|contradicted","evidence_id":"Q0001或空字符串","support_ids":[],"evidence":"","note":"缺口说明或空字符串"}],"issues":[{"type": "world|character|timeline|logic|outline_deviation", "severity": "critical|warning|info", "location": "第X段", "message": "问题描述", "suggestion": "修正建议"}]}
只返回JSON对象。`, contextPack, formatLogicContractRequirements(requirements), formatLogicEvidenceCatalog(evidenceCatalog))

	raw, complete, err := s.requestStructuredQualityReview(
		ctx, projectID, "logic_reviewer", systemPrompt, content,
		func(raw string) error {
			_, parseErr := parseLogicReviewResult(raw, requirements, content, evidenceCatalog)
			return parseErr
		},
	)
	if raw == "" && err != nil {
		return nil, err
	}
	result, parseErr := parseLogicReviewResult(raw, requirements, content, evidenceCatalog)
	issues := result.Issues
	if parseErr != nil {
		complete = false
	}
	evidenceRecovered := false
	if !complete && recoverableLogicReviewEvidenceFailure(
		parseErr, requirements, result.ContractChecks,
	) {
		// The response is structurally complete, but at least one claimed success
		// lacks deterministic evidence. Recovery below turns every such claim into
		// a concrete missing contract. This remains fail-closed while allowing the
		// revision loop to act on the actual prose gap instead of treating it as a
		// transport failure and reviewing the same immutable draft again.
		complete = true
		evidenceRecovered = true
	}
	contractIssues := logicContractCheckIssues(
		requirements,
		recoverLogicContractChecks(requirements, result.ContractChecks, content),
	)
	if !complete && s.logger != nil {
		s.logger.Warn("logic review exhausted structured retries", zap.Error(err))
	}
	ordered := make([]models.QualityIssue, 0, len(contractIssues)+len(issues)+1)
	ordered = append(ordered, contractIssues...)
	if evidenceRecovered {
		ordered = append(ordered, models.QualityIssue{
			Type:       "review_integrity",
			Severity:   "info",
			Location:   "全章",
			Message:    "逻辑审稿中无法逐字核验的满足声明已安全降为缺失合同",
			Suggestion: "只修复已降级为 missing 的具体合同项，不得将未核验证据当作通过依据",
		})
	}
	if !complete {
		ordered = append(ordered, models.QualityIssue{
			Type:       "review_integrity",
			Severity:   "critical",
			Location:   "全章",
			Message:    "逻辑审稿在角色内重试后仍未返回完整结构化结果",
			Suggestion: "必须重新审稿并获得完整问题数组后才能通过",
		})
	}
	ordered = append(ordered, issues...)
	normalized := normalizeLogicIssuesWithEvidence(ordered, contextPack, content, priorProse...)
	if !complete {
		return normalized, incompleteQualityReviewError("logic reviewer", err)
	}
	return normalized, nil
}

func recoverableLogicReviewEvidenceFailure(
	err error,
	requirements []logicContractRequirement,
	checks []logicContractCheck,
) bool {
	if err == nil || len(requirements) == 0 || len(checks) != len(requirements) {
		return false
	}
	message := strings.ToLower(err.Error())
	if !strings.Contains(message, "lacks an exact chapter quote") &&
		!strings.Contains(message, "not an exact chapter quote") &&
		!strings.Contains(message, "cites text absent from chapter") {
		return false
	}
	expected := make(map[string]struct{}, len(requirements))
	for _, requirement := range requirements {
		expected[requirement.ID] = struct{}{}
	}
	seen := make(map[string]struct{}, len(checks))
	for _, check := range checks {
		id := strings.TrimSpace(check.ID)
		if _, exists := expected[id]; !exists {
			return false
		}
		if _, duplicate := seen[id]; duplicate {
			return false
		}
		seen[id] = struct{}{}
	}
	return len(seen) == len(expected)
}

func (s *QualityService) validateTargetedRevisionLogicContract(
	ctx context.Context,
	content, projectID, chapterID, contract string,
	req models.GenerateChapterRequest,
) error {
	issues, err := s.reviewAsLogicReviewer(ctx, content, projectID, chapterID, contract, req)
	if err != nil {
		return fmt.Errorf("targeted revision atomic logic precheck: %w", err)
	}
	for _, issue := range issues {
		if !strings.EqualFold(strings.TrimSpace(issue.Severity), "critical") {
			continue
		}
		message := strings.TrimSpace(issue.Message)
		if message == "" {
			message = strings.TrimSpace(issue.Type)
		}
		return fmt.Errorf(
			"%w: targeted revision atomic logic precheck rejected candidate: %s",
			errTargetedQualityRevisionNotApplicable, message,
		)
	}
	return nil
}

// Logic reviewers occasionally describe a consistent passage in the issue
// array and assign it a hard severity. Those observations are not findings and
// must not block generation or lower the quality score.
func normalizeLogicIssues(issues []models.QualityIssue) []models.QualityIssue {
	normalized := normalizeQualityIssues(issues, 8)
	filtered := make([]models.QualityIssue, 0, len(normalized))
	for _, issue := range normalized {
		description := strings.ToLower(strings.TrimSpace(issue.Message + " " + issue.Suggestion))
		if isAffirmativeLogicObservation(description) {
			continue
		}
		if isUnscheduledCharacterArcSuggestion(issue, description) {
			continue
		}
		if isDerivedStateSyncIssue(description) {
			issue.Type = "logic"
			if strings.EqualFold(strings.TrimSpace(issue.Severity), "critical") {
				issue.Severity = "warning"
			}
		}
		filtered = append(filtered, issue)
	}
	return filtered
}

var (
	logicContractIssueLocationPattern = regexp.MustCompile(`^E\d+\.\d+$`)
	logicIssueQuotedEvidencePattern   = regexp.MustCompile(
		`“([^”\n]{2,160})”|‘([^’\n]{2,160})’|「([^」\n]{2,160})」|『([^』\n]{2,160})』|"([^"\n]{2,160})"|'([^'\n]{2,160})'`,
	)
)

// Additional model-written logic issues are advisory until their quoted facts
// can be mapped back to both sides of the claimed contradiction. Outline
// outcomes use the stricter atomized contract above and therefore do not need
// this heuristic evidence layer.
func normalizeLogicIssuesWithEvidence(
	issues []models.QualityIssue,
	contextPack, content string,
	priorProse ...string,
) []models.QualityIssue {
	normalized := normalizeLogicIssues(issues)
	filtered := make([]models.QualityIssue, 0, len(normalized))
	for _, issue := range normalized {
		issueType := strings.ToLower(strings.TrimSpace(issue.Type))
		if issueType == "outline_deviation" {
			if logicContractIssueLocationPattern.MatchString(strings.TrimSpace(issue.Location)) {
				filtered = append(filtered, issue)
			}
			continue
		}
		switch issueType {
		case "character", "world", "timeline", "logic", "continuity":
			if !logicIssueHasExactQuotedEvidence(issue, contextPack, content, priorProse...) {
				continue
			}
			if isTransitionFormattingOnlyLogicIssue(issue) &&
				strings.EqualFold(strings.TrimSpace(issue.Severity), "critical") {
				// A paragraph boundary is presentation, not chronology. Preserve the
				// reviewer's suggestion for later editing, but do not let a request for
				// an extra divider close the hard timeline gate unless it also names a
				// substantive reversal, impossible relocation, or duplicate result.
				issue.Severity = "warning"
			}
		}
		filtered = append(filtered, issue)
	}
	return filtered
}

func isTransitionFormattingOnlyLogicIssue(issue models.QualityIssue) bool {
	description := strings.ToLower(strings.TrimSpace(issue.Message + " " + issue.Suggestion))
	if !containsQualityMarker(description,
		"场景分隔", "转场标记", "明确转场", "时间标记", "场景切换", "分隔标记",
	) || !containsQualityMarker(description,
		"缺乏", "缺少", "没有", "未见", "未交代", "建议添加", "添加明确", "补充明确",
	) {
		return false
	}
	return !containsQualityMarker(description,
		"动作阶段倒回", "倒回较早", "时间倒回", "时间倒置", "先后矛盾",
		"重复发生", "再次发生", "同一结果", "位置互斥", "位置冲突",
		"地点跳跃", "瞬间抵达", "已经离开", "已经抵达", "已经死亡",
		"死亡后", "失去后", "却又", "但又", "互斥", "不可能",
		"越过断章", "断章边界", "章纲最后", "提前完成",
	)
}

func logicIssueHasExactQuotedEvidence(
	issue models.QualityIssue,
	contextPack, content string,
	priorProse ...string,
) bool {
	quotes := extractLogicIssueQuotedEvidence(issue.Message)
	if len(quotes) == 0 {
		return false
	}
	contextQuotes := make(map[string]struct{})
	contentQuotes := make(map[string]struct{})
	issueType := strings.ToLower(strings.TrimSpace(issue.Type))
	crossChapter := issueType == "timeline" || issueType == "logic" || issueType == "continuity"
	for _, quote := range quotes {
		key := strings.Join(strings.Fields(strings.TrimSpace(quote)), "")
		if len([]rune(key)) < 4 {
			continue
		}
		if crossChapter {
			for _, prior := range priorProse {
				if chapterEvidenceAppearsInContent(prior, quote) {
					contextQuotes[key] = struct{}{}
					break
				}
			}
		} else if chapterEvidenceAppearsInContent(contextPack, quote) {
			contextQuotes[key] = struct{}{}
		}
		if chapterEvidenceAppearsInContent(content, quote) {
			contentQuotes[key] = struct{}{}
		}
	}

	if crossChapter && len(contentQuotes) >= 2 {
		return true
	}
	switch issueType {
	case "character", "world", "timeline", "logic", "continuity":
		for contextQuote := range contextQuotes {
			for contentQuote := range contentQuotes {
				if contextQuote != contentQuote {
					return true
				}
			}
		}
		return false
	default:
		return true
	}
}

func extractLogicIssueQuotedEvidence(message string) []string {
	matches := logicIssueQuotedEvidencePattern.FindAllStringSubmatch(message, -1)
	quotes := make([]string, 0, len(matches))
	for _, match := range matches {
		for _, candidate := range match[1:] {
			candidate = strings.TrimSpace(candidate)
			if candidate != "" {
				quotes = append(quotes, candidate)
				break
			}
		}
	}
	return quotes
}

func isUnscheduledCharacterArcSuggestion(issue models.QualityIssue, description string) bool {
	if strings.EqualFold(strings.TrimSpace(issue.Severity), "critical") {
		return false
	}
	if containsQualityMarker(description,
		"本章大纲", "章纲要求", "本章必须", "本章计划", "本章事件", "到期伏笔", "计划本章",
	) {
		return false
	}
	if !containsQualityMarker(description,
		"核心愿望", "愿望", "欲望", "成长线", "成长弧", "成长代价", "最终状态",
		"家族秘密", "未来伏笔", "后续伏笔", "未来动摇", "学者背景",
	) {
		return false
	}
	return containsQualityMarker(description,
		"未体现", "未展示", "未包含", "未提及", "没有体现", "没有展示", "没有包含",
		"可以提及", "可加入", "需通过细节", "后续章节或修订", "自然展现", "埋下",
	)
}

func isDerivedStateSyncIssue(description string) bool {
	derivedMarkers := []string{
		"current_state", "角色状态", "状态摘要", "状态档案", "人工状态摘要",
		"章节摘要", "关系聚合", "跟踪账本", "派生索引", "状态索引", "当前状态索引",
	}
	syncMarkers := []string{
		"未同步", "不同步", "同步状态", "更新状态", "更新摘要", "重新结算",
		"状态未更新", "摘要未更新", "索引冲突", "派生状态",
	}
	return containsQualityMarker(description, derivedMarkers...) &&
		containsQualityMarker(description, syncMarkers...)
}

func containsQualityMarker(value string, markers ...string) bool {
	for _, marker := range markers {
		if strings.Contains(value, marker) {
			return true
		}
	}
	return false
}

func isAffirmativeLogicObservation(description string) bool {
	positive := []string{
		"完全一致", "逻辑自洽", "符合角色", "符合世界观", "一致性良好",
		"未违反", "无需修改", "合理的伏笔", "属于合理", "一致性无问题", "仅作风格说明",
		"无矛盾", "清晰连贯", "得到完整呈现", "符合逻辑", "符合设定",
	}
	negative := []string{
		"不一致", "冲突", "矛盾", "违反", "错误", "缺少", "未提及",
		"不符合", "差异", "需要修正", "需修正", "应修正", "风险",
	}
	hasPositive := false
	remaining := description
	for _, marker := range positive {
		if strings.Contains(description, marker) {
			hasPositive = true
			remaining = strings.ReplaceAll(remaining, marker, "")
		}
	}
	if !hasPositive {
		return false
	}
	for _, marker := range negative {
		if strings.Contains(remaining, marker) {
			return false
		}
	}
	return true
}
