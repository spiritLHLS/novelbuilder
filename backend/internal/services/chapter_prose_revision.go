package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/novelbuilder/backend/internal/gateway"
	"github.com/novelbuilder/backend/internal/models"
	"go.uber.org/zap"
)

const chapterCriticalProseRevisionTimeout = 15 * time.Minute
const chapterCriticalProseRevisionPasses = 1
const minimumProseRevisionNgramOverlap = 0.30
const minimumProseRevisionSourcePercent = 75
const minimumStructuralProseRevisionSourcePercent = 60
const maximumProseRevisionSourcePercent = 115
const maximumProseRevisionSourceRuneTolerance = 64

var stableProseNumberPattern = regexp.MustCompile(`\d+(?:\.\d+)?(?:分钟|秒钟|小时|万元|年|月|日|时|分|秒|层|楼|号|次|步|人|枚|道|卷|章|岁|里|米|斤|成|元|块|角)?|第[零〇一二两三四五六七八九十百千万]{1,8}(?:分钟|秒钟|小时|年|月|日|时|分|秒|层|楼|号|次|步|人|枚|道|卷|章|岁|里|米|斤|成)|[零〇一二两三四五六七八九十百千万]{2,8}(?:分钟|秒钟|小时|万元|年|月|日|时|分|秒|层|楼|号|次|步|人|枚|道|卷|章|岁|里|米|斤|成|元|块|角)|[零〇一二两三四五六七八九十百千万](?:分钟|秒钟|小时|万元|年|月|日|时|分|秒|楼|号|卷|章|岁|成|元|块|角)`)

var errTargetedQualityRevisionNotApplicable = errors.New("targeted quality revision is not applicable")

type chapterProseCandidateValidator func(context.Context, string) error

// reviseChapterForQualityRetry spends one quality-attempt slot on a constrained
// edit of the persisted draft. It is selected only for deterministic structure
// failures; story-contract failures still use full chapter regeneration.
func (s *ChapterService) reviseChapterForQualityRetry(
	ctx context.Context,
	id string,
	req models.GenerateChapterRequest,
	additionalIssues []models.QualityIssue,
	candidateValidators ...chapterProseCandidateValidator,
) (*models.Chapter, error) {
	if err := s.CheckChapterMutable(ctx, id); err != nil {
		return nil, err
	}
	var projectID, currentContent string
	var chapterNum, expectedVersion int
	if err := s.db.QueryRow(ctx,
		`SELECT project_id, chapter_num, version, content FROM chapters WHERE id=$1`, id,
	).Scan(&projectID, &chapterNum, &expectedVersion, &currentContent); err != nil {
		return nil, fmt.Errorf("load targeted quality revision chapter: %w", err)
	}
	ctx = gateway.WithoutSession(ctx)
	if err := checkOperationTaskLease(ctx, s.db, projectID); err != nil {
		return nil, err
	}

	wordsMin, wordsMax, err := s.resolveChapterWordRange(ctx, projectID, req)
	if err != nil {
		return nil, err
	}
	outlineEvents, err := s.loadOutlineEvents(ctx, projectID, chapterNum)
	if err != nil {
		return nil, err
	}
	contractIssues := targetedManuscriptConstraintRevisionIssues(
		currentContent, req.ManuscriptConstraints,
	)
	contractIssues = appendUniqueTargetedRevisionIssues(contractIssues, additionalIssues)
	if len(criticalChapterProseIssues(currentContent)) == 0 && len(contractIssues) == 0 {
		return nil, errTargetedQualityRevisionNotApplicable
	}
	if err := s.CreateSnapshot(
		ctx, id, "before_quality_revision", "before targeted quality revision",
	); err != nil {
		return nil, fmt.Errorf("create pre-quality-revision snapshot: %w", err)
	}

	candidate, inputTokens, outputTokens, applied, err := s.reviseCriticalProseWithAdditionalIssues(
		ctx, projectID, currentContent, outlineEvents,
		wordsMin, wordsMax, req.LLMConfig, contractIssues, req.ManuscriptConstraints,
		chapterGenerationReviewContract(req),
	)
	if err != nil {
		return nil, err
	}
	if !applied {
		return nil, errTargetedQualityRevisionNotApplicable
	}
	if issues := detectChapterManuscriptConstraintIssues(candidate, req.ManuscriptConstraints); len(issues) > 0 {
		return nil, fmt.Errorf(
			"%w: targeted quality revision violated manuscript contract: %s",
			errTargetedQualityRevisionNotApplicable, issues[0].Message,
		)
	}
	if err := validateTargetedProseOutlineCompletion(
		currentContent, candidate, outlineEvents,
	); err != nil {
		return nil, fmt.Errorf("%w: targeted quality revision changed required outline events: %v",
			errTargetedQualityRevisionNotApplicable, err)
	}
	for _, validateCandidate := range candidateValidators {
		if validateCandidate == nil {
			continue
		}
		if err := validateCandidate(ctx, candidate); err != nil {
			return nil, fmt.Errorf("validate targeted quality revision candidate: %w", err)
		}
	}

	updated, err := s.updateContentWithUsage(
		ctx, id, candidate, "draft", inputTokens, outputTokens, nil, expectedVersion, nil, outlineEvents,
	)
	if err != nil {
		return nil, fmt.Errorf("persist targeted quality revision: %w", err)
	}
	if err := s.createSnapshotForVersion(
		ctx, id, updated.Version, "quality_revision", "after targeted quality revision",
	); err != nil {
		return nil, fmt.Errorf("create targeted quality revision snapshot: %w", err)
	}
	if err := s.ensureOriginalityAudit(ctx, updated); err != nil {
		return nil, err
	}
	if err := s.trackGeneratedChapterWorkflow(ctx, updated); err != nil {
		return nil, err
	}
	return updated, nil
}

func validateTargetedProseOutlineCompletion(source, candidate, outlineContract string) error {
	events := parseMimoChapterOutlineEvents(outlineContract)
	if len(events) == 0 {
		return nil
	}
	sourceCompleted := mimoCompletedOutlineEventCount(source, outlineContract)
	candidateCompleted := mimoCompletedOutlineEventCount(candidate, outlineContract)
	if candidateCompleted < sourceCompleted {
		return fmt.Errorf(
			"candidate reduces recognized outline completion from %d to %d of %d ordered events",
			sourceCompleted, candidateCompleted, len(events),
		)
	}
	return nil
}

// reviseCriticalProse makes at most one whole-chapter line edit. The chapter
// quality state machine owns the configured draft-to-final budget; giving
// this helper its own retry loop would multiply that budget. Rejected prose is
// preserved and its sentence-level residue is handled once at volume end.
func (s *ChapterService) reviseCriticalProse(
	ctx context.Context,
	projectID, content, outlineEvents string,
	wordsMin, wordsMax int,
	llmConfig map[string]interface{},
	revisionContracts ...string,
) (string, int, int, bool, error) {
	return s.reviseCriticalProseWithAdditionalIssues(
		ctx, projectID, content, outlineEvents, wordsMin, wordsMax,
		llmConfig, nil, nil, revisionContracts...,
	)
}

func (s *ChapterService) reviseCriticalProseWithAdditionalIssues(
	ctx context.Context,
	projectID, content, outlineEvents string,
	wordsMin, wordsMax int,
	llmConfig map[string]interface{},
	additionalIssues []models.QualityIssue,
	manuscriptConstraints *models.ChapterManuscriptConstraints,
	revisionContracts ...string,
) (string, int, int, bool, error) {
	projectLanguage := "zh-CN"
	if s.db != nil && strings.TrimSpace(projectID) != "" {
		var err error
		projectLanguage, err = s.loadProjectLanguage(ctx, projectID)
		if err != nil {
			return content, 0, 0, false, err
		}
	}
	critical := criticalChapterProseIssues(content, projectLanguage)
	for _, issue := range additionalIssues {
		if targetedQualityRevisionIssue(issue) {
			critical = append(critical, issue)
		}
	}
	if len(critical) == 0 {
		return content, 0, 0, false, nil
	}
	if s.ai == nil {
		return content, 0, 0, false, fmt.Errorf("critical prose revision requires an AI gateway")
	}
	anchors, err := s.loadProseRevisionAnchors(ctx, projectID, content)
	if err != nil {
		return content, 0, 0, false, fmt.Errorf("load critical prose revision anchors: %w", err)
	}

	revisionCtx, cancel := context.WithTimeout(
		gateway.WithoutSession(ctx), chapterCriticalProseRevisionTimeout,
	)
	defer cancel()
	original := strings.TrimSpace(content)
	totalInputTokens := 0
	totalOutputTokens := 0
	revisionContract := ""
	if len(revisionContracts) > 0 {
		revisionContract = strings.TrimSpace(revisionContracts[0])
	}
	prompt := buildCriticalProseRevisionPrompt(
		critical, outlineEvents, anchors, revisionContract, wordsMin, wordsMax, projectLanguage,
	)
	response, callErr := s.ai.ChatWithConfig(revisionCtx, gateway.ChatRequest{
		Task:            "chapter_style_revision",
		MaxTokens:       chapterStyleRevisionTokenBudget(wordsMax),
		Temperature:     0.35,
		ReasoningEffort: "low",
		Messages: []gateway.ChatMessage{
			{Role: "system", Content: prompt},
			{Role: "user", Content: original},
		},
	}, llmConfig)
	if callErr != nil {
		return content, 0, 0, false, fmt.Errorf("single chapter prose finalization call failed: %w", callErr)
	}
	totalInputTokens += response.InputTokens
	totalOutputTokens += response.OutputTokens
	candidate := normalizeGeneratedManuscriptForConstraints(
		response.Content, manuscriptConstraints,
	)
	paragraphsBefore := len(chapterLengthParagraphs(candidate))
	candidate = normalizeTargetedProseParagraphContract(candidate, manuscriptConstraints)
	paragraphsAfter := len(chapterLengthParagraphs(candidate))
	if paragraphsAfter < paragraphsBefore && s.logger != nil {
		s.logger.Info("normalized targeted prose paragraph contract",
			zap.Int("paragraphs_before", paragraphsBefore),
			zap.Int("paragraphs_after", paragraphsAfter))
	}
	accepted, reason := acceptCriticalChapterProseCandidateWithAdditionalIssues(
		original, candidate, wordsMin, wordsMax, anchors, projectLanguage, additionalIssues,
	)
	if !accepted {
		if s.logger != nil {
			s.logger.Warn("single chapter style revision candidate rejected",
				zap.Int("candidate_word_count", utf8.RuneCountInString(candidate)),
				zap.String("reason", reason))
		}
		return content, totalInputTokens, totalOutputTokens, false,
			fmt.Errorf("%w: single chapter prose finalization candidate rejected: %s",
				errTargetedQualityRevisionNotApplicable, reason)
	}
	return candidate, totalInputTokens, totalOutputTokens, true, nil
}

func targetedManuscriptConstraintRevisionIssues(
	content string,
	constraints *models.ChapterManuscriptConstraints,
) []models.QualityIssue {
	issues := detectChapterManuscriptConstraintIssues(content, constraints)
	eligible := make([]models.QualityIssue, 0, len(issues))
	for _, issue := range issues {
		if strings.EqualFold(strings.TrimSpace(issue.Reviewer), "deterministic") &&
			strings.EqualFold(strings.TrimSpace(issue.Severity), "critical") &&
			targetedProseRevisionIssueType(issue.Type) {
			eligible = append(eligible, issue)
		}
	}
	return eligible
}

func appendUniqueTargetedRevisionIssues(
	base []models.QualityIssue,
	additional []models.QualityIssue,
) []models.QualityIssue {
	result := append([]models.QualityIssue(nil), base...)
	seen := make(map[string]struct{}, len(result)+len(additional))
	keyFor := func(issue models.QualityIssue) string {
		return strings.ToLower(strings.TrimSpace(issue.Reviewer)) + "\x00" +
			strings.ToLower(strings.TrimSpace(issue.Type)) + "\x00" +
			strings.TrimSpace(issue.Location) + "\x00" + strings.TrimSpace(issue.Message)
	}
	for _, issue := range result {
		seen[keyFor(issue)] = struct{}{}
	}
	for _, issue := range additional {
		if !targetedQualityRevisionIssue(issue) {
			continue
		}
		key := keyFor(issue)
		if _, duplicate := seen[key]; duplicate {
			continue
		}
		seen[key] = struct{}{}
		result = append(result, issue)
	}
	return result
}

func buildCriticalProseRevisionPrompt(
	issues []models.QualityIssue,
	outlineEvents string,
	requiredAnchors []string,
	revisionContract string,
	wordsMin, wordsMax int,
	languages ...string,
) string {
	language := firstQualityLanguage(languages)
	var issueList strings.Builder
	for index, issue := range issues {
		if index >= 8 {
			break
		}
		fmt.Fprintf(&issueList, "%d. %s", index+1, strings.TrimSpace(issue.Message))
		if suggestion := strings.TrimSpace(issue.Suggestion); suggestion != "" {
			issueList.WriteString("；")
			issueList.WriteString(suggestion)
		}
		issueList.WriteString("\n")
	}
	outline := strings.TrimSpace(outlineEvents)
	if outline == "" {
		outline = "（本章没有结构化事件清单；以当前正文已经发生的事件为不可增删的事实合同。）"
	}
	revisionContract = strings.TrimSpace(revisionContract)
	if revisionContract == "" {
		revisionContract = "（本次没有额外人工或机器正文合同。）"
	}
	anchorJSON, err := json.Marshal(uniqueProseAnchors(requiredAnchors))
	if err != nil {
		anchorJSON = []byte("[]")
	}
	return qualityReviewPreamble(language) + fmt.Sprintf(`你是长篇小说的终稿编辑。当前正文已经完成剧情写作，只做一次局部、减法优先的关键文风修订，不得重新构思章节。

【本章不可变事件合同】
%s

【本次修订必须继续满足的人工与机器合同】
%s

【必须逐字保留的事实锚点】
%s
上述 JSON 数组中的每个非空字符串都必须在终稿中至少原样出现一次。可以移动它所在的句子，但不得删除、缩写、换同义词、改单位或改写数字（例如不得把“十二年”换成“十二载”）。数组为空时不增加额外限制。

【必须全部消除的局部阻断问题】
%s
编辑边界：
1. 保留全部事件、场景顺序、动作结果、因果关系、人物位置、能力与道具来源、知情边界、关系变化、伏笔证据和章末发生的事实；不得新增或删除剧情事件，不得改变谁做了什么、谁知道什么。
2. 只在问题实际出现处删掉同义复述、多余形容、第二个比喻和替读者作结论的尾句，或以人物已有动作、有限判断、口误、回避和潜台词局部重写句法。具体描写已经成立时，停在角色可感知的证据上，不要继续穷举它缺少什么或不是什么；不要把普通句换成更华丽、更长的句子。
3. 高频“不是X，而是Y”“不是X，更像Y”“没有X，也没有Y”必须逐处改写，不能只换同义词或换成另一组成对辨析；能靠前后动作看出的信息直接留白。
4. 不要给角色补库存生理反应，不要增加感官空镜、解释性心理、问答对白或新比喻。情绪只能从原文已有触发、偏见、自辩、注意偏移、不合算的选择和后果中变得清楚。
4a. 删除“困惑37%%、恐惧18%%”式情绪成分表和不影响选择的仪器读数；降低全章“像是/仿佛/犹如”密度，并修通语法残缺、搭配断裂的句子。不得为了修句补出新事实。
5. 段落按同一动作链、视角判断和信息回合自然合并；对白换人、视角或叙事功能真正改变时才换段。不得把句子逐个单独占行，也不得合成文本墙。
6. 全章只能保留一个最终时间与状态。若正文已经推进到更晚时段、更新地点或更后的动作结果，删除其后倒退到较早时段/地点的概括性旧尾；不得在具体选择或动作之后另加“继续前行、融入远方”式总结。
7. 若原文用“随后/接着/之后/几天里”等连续串起事项，压缩无关过场，把大纲规定的关键选择留在现场；只能利用原文已有欲望、偏见、回避、动作和后果恢复人物体验，不能新增事件、解释性独白或情绪戏。
8. 终稿必须保持在%d-%d字，通常与最初待修正文长度差异不超过约15%%；若确定性问题本身来自成片的复述、比喻和解释，可在不触碰事件合同且不低于字数下限时做最多约25%%的纯减法；若问题明确包含逐句切段或段落过度碎裂，可通过合并动作链并删除紧邻复述做最多约40%%的纯减法。不得扩写超过原稿约15%%。如果输入是上一轮产生的超长临时候选，必须以严格上限为准做更大幅度减法压缩，不得继续扩写。输出前在内部逐项核对事件合同和上述问题，但不要输出核对过程。
	9. 只输出修订后的完整正文。不得输出章节号、标题、前言、修改说明、问题清单、Markdown代码块或字数统计。`,
		outline, revisionContract, string(anchorJSON), strings.TrimSpace(issueList.String()), wordsMin, wordsMax)
}

func acceptCriticalProseCandidate(source, candidate string, wordsMin, wordsMax int) (bool, string) {
	return acceptCriticalProseCandidateWithAnchors(source, candidate, wordsMin, wordsMax, nil)
}

func acceptCriticalProseCandidateWithAnchors(
	source, candidate string,
	wordsMin, wordsMax int,
	requiredAnchors []string,
) (bool, string) {
	return acceptProseRevisionCandidateWithAnchors(
		source, candidate, wordsMin, wordsMax, requiredAnchors, true, 0,
	)
}

func acceptProseRevisionCandidateWithAnchors(
	source, candidate string,
	wordsMin, wordsMax int,
	requiredAnchors []string,
	requireCriticalFree bool,
	sourceRiskBonus int,
	languages ...string,
) (bool, string) {
	language := firstQualityLanguage(languages)
	candidate = strings.TrimSpace(candidate)
	if candidate == "" {
		return false, "empty candidate"
	}
	if strings.TrimSpace(source) == candidate {
		return false, "candidate is unchanged"
	}
	if hasProseRevisionWrapper(candidate) {
		return false, "candidate contains a title, wrapper, or edit explanation"
	}

	sourceRunes := utf8.RuneCountInString(strings.TrimSpace(source))
	candidateRunes := utf8.RuneCountInString(candidate)
	lowerBound, upperBound := proseRevisionFinalBounds(wordsMin, wordsMax)
	if lowerBound > 0 && candidateRunes < lowerBound {
		return false, fmt.Sprintf("candidate length %d is below tolerated lower bound %d (requested %d)", candidateRunes, lowerBound, wordsMin)
	}
	if upperBound > 0 && candidateRunes > upperBound {
		return false, fmt.Sprintf("candidate length %d exceeds tolerated upper bound %d (requested %d)", candidateRunes, upperBound, wordsMax)
	}
	minimumSourcePercent := proseRevisionMinimumSourcePercent(source, language)
	minimumSourceRunes := proseRevisionMinimumSourceRunes(sourceRunes, minimumSourcePercent)
	if sourceRunes > 0 && (candidateRunes < minimumSourceRunes ||
		candidateRunes*100 > sourceRunes*maximumProseRevisionSourcePercent) {
		return false, fmt.Sprintf(
			"candidate length %d is outside the tolerated local-edit range %d-%d from source %d",
			candidateRunes, minimumSourceRunes,
			(sourceRunes*maximumProseRevisionSourcePercent)/100, sourceRunes,
		)
	}
	if overlap := proseNgramOverlap(source, candidate, 4); overlap < minimumProseRevisionNgramOverlap {
		return false, fmt.Sprintf("candidate four-rune overlap %.2f is too low for a local edit", overlap)
	}
	for _, anchor := range requiredAnchors {
		if anchor = strings.TrimSpace(anchor); anchor != "" && !strings.Contains(candidate, anchor) {
			return false, fmt.Sprintf("candidate removed required story anchor %q", anchor)
		}
	}

	if critical := criticalDeterministicProseIssues(candidate, language); requireCriticalFree && len(critical) > 0 {
		return false, formatCriticalProseRejection(critical)
	}
	sourceRisk := deterministicProseRiskScore(source, language) + max(0, sourceRiskBonus)
	candidateRisk := deterministicProseRiskScore(candidate, language)
	if candidateRisk > sourceRisk {
		return false, "candidate increases deterministic prose risk"
	}
	if candidateRisk == sourceRisk {
		// Returning an oversized improving intermediate to the requested word
		// range is itself a measurable repair. Permit equal prose risk only for
		// that transition; ordinary same-risk rewrites remain rejected.
		reducedOverlong := upperBound > 0 && sourceRunes > upperBound && candidateRunes <= upperBound
		if !reducedOverlong {
			return false, "candidate does not reduce deterministic prose risk"
		}
	}
	return true, ""
}

func proseRevisionMinimumSourceRunes(sourceRunes, minimumSourcePercent int) int {
	if sourceRunes <= 0 || minimumSourcePercent <= 0 {
		return 0
	}
	// Providers cannot count Unicode runes exactly. Permit a sub-percent miss at
	// the ratio boundary while keeping the absolute tolerance tightly bounded;
	// anchors, overlap, deterministic checks, and the logic contract still gate
	// the candidate before it can be persisted.
	strict := (sourceRunes*minimumSourcePercent + 99) / 100
	tolerance := min(max(1, sourceRunes/200), maximumProseRevisionSourceRuneTolerance)
	return max(1, strict-tolerance)
}

func proseRevisionMinimumSourcePercent(source, language string) int {
	for _, issue := range criticalChapterProseIssues(source, language) {
		switch strings.ToLower(strings.TrimSpace(issue.Type)) {
		case "paragraph_fragmentation", "paragraph_oversegmentation":
			return minimumStructuralProseRevisionSourcePercent
		}
	}
	return minimumProseRevisionSourcePercent
}

func formatCriticalProseRejection(issues []models.QualityIssue) string {
	if len(issues) == 0 {
		return "candidate retains critical deterministic prose issues"
	}
	const maxDetails = 4
	const maxRunes = 1_200
	var details strings.Builder
	for index, issue := range issues {
		if index >= maxDetails {
			break
		}
		issueType := strings.TrimSpace(issue.Type)
		if issueType == "" {
			issueType = "prose"
		}
		message := strings.TrimSpace(issue.Message)
		if message == "" {
			message = "programmatic quality check still fails"
		}
		if details.Len() > 0 {
			details.WriteString("; ")
		}
		fmt.Fprintf(&details, "%s: %s", issueType, message)
	}
	if remaining := len(issues) - maxDetails; remaining > 0 {
		fmt.Fprintf(&details, "; and %d more", remaining)
	}
	detailRunes := []rune(details.String())
	if len(detailRunes) > maxRunes {
		detailRunes = detailRunes[:maxRunes]
	}
	return fmt.Sprintf(
		"candidate retains %d critical deterministic prose issue(s): %s",
		len(issues), strings.TrimSpace(string(detailRunes)),
	)
}

func acceptOversizedProseIntermediate(
	source, candidate string,
	wordsMax int,
	requiredAnchors []string,
	languages ...string,
) (bool, string) {
	language := firstQualityLanguage(languages)
	source = strings.TrimSpace(source)
	candidate = strings.TrimSpace(candidate)
	if candidate == "" {
		return false, "empty candidate"
	}
	if source == candidate {
		return false, "candidate is unchanged"
	}
	if hasProseRevisionWrapper(candidate) {
		return false, "candidate contains a title, wrapper, or edit explanation"
	}

	sourceRunes := utf8.RuneCountInString(source)
	candidateRunes := utf8.RuneCountInString(candidate)
	if wordsMax <= 0 || candidateRunes <= wordsMax {
		return false, "candidate is not an oversized intermediate"
	}
	upperBound := max(wordsMax, sourceRunes) * 135 / 100
	if upperBound > 0 && candidateRunes > upperBound {
		return false, fmt.Sprintf("oversized intermediate length %d exceeds bounded ceiling %d", candidateRunes, upperBound)
	}
	if overlap := proseNgramOverlap(source, candidate, 4); overlap < minimumProseRevisionNgramOverlap {
		return false, fmt.Sprintf("candidate four-rune overlap %.2f is too low for a local edit", overlap)
	}
	for _, anchor := range requiredAnchors {
		if anchor = strings.TrimSpace(anchor); anchor != "" && !strings.Contains(candidate, anchor) {
			return false, fmt.Sprintf("candidate removed required story anchor %q", anchor)
		}
	}
	if deterministicProseRiskScore(candidate, language) >= deterministicProseRiskScore(source, language) {
		return false, "oversized candidate does not reduce deterministic prose risk"
	}
	return true, ""
}

func proseRevisionCandidateWithinBounds(candidate string, wordsMin, wordsMax int) bool {
	runes := utf8.RuneCountInString(strings.TrimSpace(candidate))
	lowerBound, upperBound := proseRevisionFinalBounds(wordsMin, wordsMax)
	return (lowerBound <= 0 || runes >= lowerBound) &&
		(upperBound <= 0 || runes <= upperBound)
}

func proseRevisionFinalBounds(wordsMin, wordsMax int) (int, int) {
	// A prose-only edit is part of the same bounded chapter-finalization path as
	// length repair. Providers cannot count Unicode runes exactly, so rejecting a
	// safer 1-3% miss here only triggers a costly whole-chapter regeneration and
	// contradicts the final chapter acceptance policy.
	tolerance := chapterLengthFinalTolerance(wordsMin, wordsMax)
	lowerBound := wordsMin
	upperBound := wordsMax
	if wordsMin > 0 {
		lowerBound = max(1, wordsMin-tolerance)
	}
	if wordsMax > 0 {
		upperBound = wordsMax + tolerance
	}
	return lowerBound, upperBound
}

func proseNgramOverlap(source, candidate string, n int) float64 {
	sourceGrams := buildNgramSet(source, n)
	candidateGrams := buildNgramSet(candidate, n)
	if len(sourceGrams) == 0 && len(candidateGrams) == 0 {
		return 1
	}
	intersection := 0
	for gram := range sourceGrams {
		if _, exists := candidateGrams[gram]; exists {
			intersection++
		}
	}
	return float64(2*intersection) / float64(len(sourceGrams)+len(candidateGrams))
}

func (s *ChapterService) loadProseRevisionAnchors(
	ctx context.Context,
	projectID, content string,
) ([]string, error) {
	anchors := stableProseNumberAnchors(content)
	if s.db == nil || strings.TrimSpace(projectID) == "" {
		return uniqueProseAnchors(anchors), nil
	}

	// One bounded query loads all candidate names; filtering happens in memory.
	// The query runs before the external model call and outside any transaction.
	rows, err := s.db.Query(ctx,
		`SELECT character.name, COALESCE(character.profile,'{}'),
		        COALESCE(project.creation_mode,'prompt_only')
		 FROM characters character
		 JOIN projects project ON project.id=character.project_id
		 WHERE character.project_id=$1 AND character.name<>''
		 ORDER BY character.name`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var name, creationMode string
		var profile json.RawMessage
		if err := rows.Scan(&name, rawJSONScanner{dst: &profile}, &creationMode); err != nil {
			return nil, err
		}
		if !creationModeImportsReferenceCharacters(creationMode) && characterImportedFromReference(profile) {
			continue
		}
		name = strings.TrimSpace(name)
		if name != "" && strings.Contains(content, name) {
			anchors = append(anchors, name)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return uniqueProseAnchors(anchors), nil
}

func filterStableProseNumberAnchors(anchors []string) []string {
	filtered := make([]string, 0, len(anchors))
	for _, anchor := range anchors {
		if isApproximateChineseQuantity(anchor) || isAmbiguousChineseDegree(anchor) {
			continue
		}
		filtered = append(filtered, anchor)
	}
	return filtered
}

func stableProseNumberAnchors(content string) []string {
	matches := stableProseNumberPattern.FindAllStringIndex(content, -1)
	anchors := make([]string, 0, len(matches))
	for _, match := range matches {
		anchor := content[match[0]:match[1]]
		if isApproximateChineseQuantity(anchor) || isAmbiguousChineseDegree(anchor) {
			continue
		}
		if isAmbiguousSingleChineseCurrencyUnit(content[match[1]:], anchor) {
			continue
		}
		anchors = append(anchors, anchor)
	}
	return anchors
}

func isAmbiguousSingleChineseCurrencyUnit(suffix, anchor string) bool {
	if anchor != "一块" && anchor != "一角" {
		return false
	}
	for _, currency := range []string{"钱", "银元", "金币", "银币", "铜币", "硬币", "钱币"} {
		if strings.HasPrefix(suffix, currency) {
			return false
		}
	}
	return true
}

func isAmbiguousChineseDegree(anchor string) bool {
	// Bare “一分” normally expresses a slight degree in prose (for example,
	// “背脊又塌下一分”), and “一时” is usually a temporal adverb rather than
	// a measurable hour. Actual durations are conventionally written as
	// “一分钟” or “一小时” and are matched separately above.
	switch strings.TrimSpace(anchor) {
	case "一分", "一时":
		return true
	default:
		return false
	}
}

func containsStableProseNumberAnchor(content string) bool {
	return len(stableProseNumberAnchors(content)) > 0
}

func isApproximateChineseQuantity(anchor string) bool {
	runes := []rune(strings.TrimSpace(anchor))
	if len(runes) != 3 || !strings.ContainsRune(
		"年月日时分秒层楼号次步人枚道卷章岁里米斤成", runes[2],
	) {
		return false
	}
	values := map[rune]int{'一': 1, '二': 2, '三': 3, '四': 4, '五': 5, '六': 6, '七': 7, '八': 8, '九': 9}
	first, firstOK := values[runes[0]]
	second, secondOK := values[runes[1]]
	return firstOK && secondOK && second == first+1
}

func uniqueProseAnchors(anchors []string) []string {
	seen := make(map[string]struct{}, len(anchors))
	result := make([]string, 0, len(anchors))
	for _, anchor := range anchors {
		anchor = strings.TrimSpace(anchor)
		if anchor == "" {
			continue
		}
		if _, exists := seen[anchor]; exists {
			continue
		}
		seen[anchor] = struct{}{}
		result = append(result, anchor)
	}
	return result
}

func criticalDeterministicProseIssues(content string, languages ...string) []models.QualityIssue {
	issues := deterministicProseIssues(content, languages...)
	critical := make([]models.QualityIssue, 0, len(issues))
	for _, issue := range issues {
		if strings.EqualFold(strings.TrimSpace(issue.Severity), "critical") {
			critical = append(critical, issue)
		}
	}
	return critical
}

// Chapter generation fixes failures that make the current chapter structurally
// unreadable, plus fingerprint saturation that already crossed the critical
// hard limit. Ordinary fingerprint warnings and dense figurative language stay
// deferred to the volume-end sentence cleanup.
func criticalChapterProseIssues(content string, languages ...string) []models.QualityIssue {
	issues := criticalDeterministicProseIssues(content, languages...)
	filtered := make([]models.QualityIssue, 0, len(issues))
	for _, issue := range issues {
		switch strings.ToLower(strings.TrimSpace(issue.Type)) {
		case "simile_density":
			continue
		default:
			filtered = append(filtered, issue)
		}
	}
	return filtered
}

func acceptCriticalChapterProseCandidateWithAnchors(
	source, candidate string,
	wordsMin, wordsMax int,
	requiredAnchors []string,
	language string,
) (bool, string) {
	return acceptCriticalChapterProseCandidateWithAdditionalIssues(
		source, candidate, wordsMin, wordsMax, requiredAnchors, language, nil,
	)
}

func acceptCriticalChapterProseCandidateWithAdditionalIssues(
	source, candidate string,
	wordsMin, wordsMax int,
	requiredAnchors []string,
	language string,
	additionalIssues []models.QualityIssue,
) (bool, string) {
	baseSourceRisk := deterministicProseRiskScore(source, language)
	if candidateRisk := deterministicProseRiskScore(candidate, language); candidateRisk > baseSourceRisk {
		return false, "candidate increases deterministic prose risk"
	}
	accepted, reason := acceptProseRevisionCandidateWithAnchors(
		source, candidate, wordsMin, wordsMax, requiredAnchors, false,
		len(additionalIssues)*100, language,
	)
	if !accepted {
		return false, reason
	}
	if critical := criticalChapterProseIssues(candidate, language); len(critical) > 0 {
		return false, formatCriticalProseRejection(critical)
	}
	return true, ""
}

func deterministicProseRiskScore(content string, languages ...string) int {
	language := firstQualityLanguage(languages)
	score := 0
	for _, issue := range deterministicProseIssues(content, language) {
		switch strings.ToLower(strings.TrimSpace(issue.Severity)) {
		case "critical":
			score += 100
		case "warning":
			score += 10
		default:
			score++
		}
	}
	// Severity buckets alone cannot tell whether a first pass reduced six
	// repeated templates to four: both are still critical. Preserve that useful
	// monotonic signal so an improving candidate can feed the final cleanup pass.
	if !isChineseQualityLanguage(language) {
		return score
	}
	for _, spec := range aiFingerprintSpecs {
		if count := countFingerprintPattern(content, spec); count >= spec.Threshold {
			score += count
		}
	}
	return score
}

func deterministicProseIssues(content string, languages ...string) []models.QualityIssue {
	language := firstQualityLanguage(languages)
	var fingerprint []models.QualityIssue
	if isChineseQualityLanguage(language) {
		fingerprint, _ = detectAIFingerprintIssues(content, 0)
	}
	return append(fingerprint, detectProseStructureIssues(content, language)...)
}

func hasProseRevisionWrapper(content string) bool {
	trimmed := strings.TrimSpace(content)
	if strings.HasPrefix(trimmed, "```") {
		return true
	}
	firstLine := trimmed
	if split := strings.IndexByte(firstLine, '\n'); split >= 0 {
		firstLine = strings.TrimSpace(firstLine[:split])
	}
	lower := strings.ToLower(firstLine)
	for _, prefix := range []string{
		"修改后", "修订后", "修改稿", "修订稿", "以下是", "正文如下", "chapter ",
	} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return strings.HasPrefix(firstLine, "第") && strings.Contains(firstLine, "章")
}

func chapterStyleRevisionTokenBudget(wordsMax int) int {
	if wordsMax <= 0 {
		return 16_384
	}
	return min(32_768, max(8_192, wordsMax*3+4_096))
}
