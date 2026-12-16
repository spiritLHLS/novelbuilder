package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/gateway"
	"github.com/novelbuilder/backend/internal/models"
	"go.uber.org/zap"
)

var errChapterLengthCandidateExhausted = errors.New("chapter length candidate attempts exhausted")

func (s *ChapterService) ensureChapterWordCount(
	ctx context.Context,
	systemPrompt, content string,
	wordsMin, wordsMax int,
	constraints *models.ChapterManuscriptConstraints,
	llmConfig map[string]interface{},
) (string, int, int, error) {
	content = normalizeGeneratedManuscriptForConstraints(content, constraints)
	if wordsMin <= 0 || wordsMax <= 0 {
		return content, 0, 0, nil
	}
	current := utf8.RuneCountInString(content)
	if current >= wordsMin && current <= wordsMax {
		return content, 0, 0, nil
	}

	adjusted := content
	best := strings.TrimSpace(content)
	bestDistance := chapterLengthDistance(utf8.RuneCountInString(best), wordsMin, wordsMax)
	totalInputTokens := 0
	totalOutputTokens := 0
	expansionRejection := ""
	constraintReminder := chapterLengthConstraintReminder(content, constraints)
	// Keep whole-chapter length repair in the same bounded project budget as
	// segmented length repair. A project-level override must apply regardless
	// of whether the provider selected the one-shot or segmented prose path.
	maxAttempts := configuredGenerationAttempts(
		mimoSegmentAdjustmentAttempts,
		ProjectGenerationSettingsFromContext(ctx).Recovery.SegmentAdjustmentAttempts,
	)

	for attempt := 0; attempt < maxAttempts; attempt++ {
		current = utf8.RuneCountInString(adjusted)
		if current >= wordsMin && current <= wordsMax {
			return adjusted, totalInputTokens, totalOutputTokens, nil
		}
		expanding := current < wordsMin
		request := gateway.ChatRequest{
			Task:            "chapter_length_adjustment",
			MaxTokens:       chapterAdjustmentTokenBudget(wordsMin, wordsMax, current),
			ReasoningEffort: "low",
		}
		if expanding {
			hardMissing := wordsMin - current
			targetMissing := chapterExpansionTargetFloor(wordsMin, wordsMax) - current
			fragmentMax := chapterExpansionFragmentMax(targetMissing)
			request.Messages = []gateway.ChatMessage{
				{Role: "system", Content: systemPrompt + "\n\n你只负责为现有章节补写可插入的正文片段。不得重写或复述原文，不得添加大纲外事件，不得输出标题、解释、总结或展望。只选择能改变判断、关系、风险或行动的动作、心理阻力、必要对白或环境证据扩充既有场景，不要逐项凑齐感官和描写。输出必须是新增片段，严禁返回完整章节。" + constraintReminder},
				{Role: "user", Content: fmt.Sprintf("现有正文约%d字，距最低下限还差%d字。为吸收模型计数误差，请只输出一段约%d-%d字、可插入章末钩子之前的扩写正文；保持人物状态、时间线和已发生事件不变。%s\n\n现有正文：\n%s", current, hardMissing, targetMissing, fragmentMax, expansionRejection, adjusted)},
			}
		} else {
			targetMin, targetMax := compressionTargetRange(wordsMin, wordsMax, current, attempt)
			requiredRemoval := max(1, current-targetMax)
			request.Messages = []gateway.ChatMessage{
				{Role: "system", Content: systemPrompt + "\n\n你只负责做减法式压缩：删除重复心理、冗余环境、同义复述和多余过渡，不得补写，不删大纲事件、人物状态变化、有效因果进展与章末钩子。结尾不得添加总结/展望段。不得输出解释、标题、字数统计或修改说明，只输出压缩后的完整正文。" + constraintReminder},
				{Role: "user", Content: fmt.Sprintf("当前正文约%d字，系统硬上限为%d字。本轮必须净删至少%d字，并将完整正文严格压缩到%d-%d字；宁可接近%d字，也不得再次超过%d字。输出前在内部核对长度，但不要输出核对过程。\n\n%s", current, wordsMax, requiredRemoval, targetMin, targetMax, targetMax, targetMax, adjusted)},
			}
		}

		resp, err := s.ai.ChatWithConfig(ctx, request, llmConfig)
		if err != nil {
			fallback := normalizeGeneratedManuscriptForConstraints(best, constraints)
			if chapterLengthReviewableFallback(fallback, wordsMin, wordsMax, constraints) {
				s.logger.Warn("chapter length provider unavailable; preserving complete near-range draft",
					zap.Int("length", utf8.RuneCountInString(fallback)),
					zap.Int("min", wordsMin),
					zap.Int("max", wordsMax),
					zap.Error(err),
				)
				return fallback, totalInputTokens, totalOutputTokens, nil
			}
			return fallback, totalInputTokens, totalOutputTokens, fmt.Errorf("adjust chapter length: %w", err)
		}

		candidate := normalizeGeneratedManuscriptEnvelope(resp.Content)
		if expanding {
			targetMissing := chapterExpansionTargetFloor(wordsMin, wordsMax) - current
			if rejection := validateChapterExpansionFragment(adjusted, candidate, targetMissing); rejection != "" {
				replacement := normalizeGeneratedManuscriptForConstraints(candidate, constraints)
				if chapterExpansionReplacementUsable(adjusted, replacement, wordsMin, wordsMax, constraints) {
					candidate = replacement
					expansionRejection = ""
					s.logger.Warn("using complete replacement returned by chapter length adjustment",
						zap.Int("source_length", current),
						zap.Int("replacement_length", utf8.RuneCountInString(candidate)),
						zap.Int("target_min", wordsMin),
						zap.Int("target_max", wordsMax),
					)
				} else {
					expansionRejection = "\n上一候选已被服务端拒绝：" + rejection + "。本次不得复演原文，且片段不得超过上述上限。"
					totalInputTokens += resp.InputTokens
					totalOutputTokens += resp.OutputTokens
					continue
				}
			} else {
				expansionRejection = ""
				candidate = insertChapterExpansionFragment(adjusted, candidate, constraints)
			}
		}
		candidate = normalizeGeneratedManuscriptForConstraints(candidate, constraints)
		if rejection := validateChapterLengthCandidate(adjusted, candidate, constraints); rejection != "" {
			expansionRejection = "\n上一候选已被服务端拒绝：" + rejection + "。本次必须保留机器硬合同。"
			totalInputTokens += resp.InputTokens
			totalOutputTokens += resp.OutputTokens
			continue
		}
		if candidate != "" {
			distance := chapterLengthDistance(utf8.RuneCountInString(candidate), wordsMin, wordsMax)
			if distance < bestDistance {
				best = candidate
				bestDistance = distance
			}
		}
		adjusted = best
		totalInputTokens += resp.InputTokens
		totalOutputTokens += resp.OutputTokens
	}

	adjusted = best
	current = utf8.RuneCountInString(adjusted)
	// Providers cannot count Unicode runes exactly while revising prose. After
	// the bounded repair budget is exhausted, keep the closest complete draft
	// when it is within three percent of the requested range; larger misses still
	// fail closed and never create a chapter.
	tolerance := chapterLengthFinalTolerance(wordsMin, wordsMax)
	lowerBound := wordsMin - tolerance
	if constraints != nil && constraints.RequireMinimumLength {
		lowerBound = wordsMin
	}
	if current < lowerBound || current > wordsMax+tolerance {
		if current < wordsMin && chapterLengthExhaustedShortFallback(
			adjusted, wordsMin, wordsMax, constraints,
		) {
			s.logger.Warn("chapter length repair exhausted; preserving complete bounded short draft",
				zap.Int("length", current),
				zap.Int("min", wordsMin),
				zap.Int("max", wordsMax),
				zap.Int("attempts", maxAttempts),
			)
			return adjusted, totalInputTokens, totalOutputTokens, nil
		}
		s.logger.Warn("chapter length still out of range after adjustment",
			zap.Int("length", current),
			zap.Int("min", wordsMin),
			zap.Int("max", wordsMax),
		)
		return adjusted, totalInputTokens, totalOutputTokens, fmt.Errorf(
			"%w: chapter length %d remains outside tolerated range %d-%d after %d adjustments",
			errChapterLengthCandidateExhausted,
			current, lowerBound, wordsMax+tolerance, maxAttempts)
	}

	return adjusted, totalInputTokens, totalOutputTokens, nil
}

// ensureCompletedBookRepairWordCount adjusts an unaccepted maintenance draft
// as one complete chapter. The ordinary generation path can safely insert a
// fragment before a still-open hook; a completed-book repair cannot, because
// doing so may replay an action stage after the chapter has already reached its
// settled ending. Every accepted response therefore replaces the whole draft,
// retains its literal terminal anchor, and stays inside the hard word range.
func (s *ChapterService) ensureCompletedBookRepairWordCount(
	ctx context.Context,
	systemPrompt, content, originalContent, maintenanceContract string,
	wordsMin, wordsMax int,
	constraints *models.ChapterManuscriptConstraints,
	llmConfig map[string]interface{},
) (string, int, int, error) {
	content = normalizeGeneratedManuscriptForConstraints(content, constraints)
	if wordsMin <= 0 || wordsMax <= 0 {
		return content, 0, 0, nil
	}
	current := utf8.RuneCountInString(content)
	if current >= wordsMin && current <= wordsMax {
		return content, 0, 0, nil
	}

	source := strings.TrimSpace(content)
	best := source
	bestDistance := chapterLengthDistance(current, wordsMin, wordsMax)
	tailAnchor := mimoSegmentTailAnchor(source)
	originalEnding := completedBookRepairEndingExcerpt(originalContent)
	totalInputTokens := 0
	totalOutputTokens := 0
	lastRejection := ""
	maxAttempts := configuredGenerationAttempts(
		mimoSegmentAdjustmentAttempts,
		ProjectGenerationSettingsFromContext(ctx).Recovery.SegmentAdjustmentAttempts,
	)

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		current = utf8.RuneCountInString(best)
		action := fmt.Sprintf(
			"当前完整候选约%d字，须在既有场景和动作链内部补足至少%d字",
			current, max(1, wordsMin-current),
		)
		if current > wordsMax {
			action = fmt.Sprintf(
				"当前完整候选约%d字，须删除至少%d字的重复解释、空镜和同义复述",
				current, max(1, current-wordsMax),
			)
		}
		priorFailure := ""
		if lastRejection != "" {
			priorFailure = "\n上一轮完整候选已被服务端拒绝：" + lastRejection + "。本轮必须纠正，不能改成续写片段。"
		}
		request := gateway.ChatRequest{
			Task:            "chapter_length_adjustment",
			MaxTokens:       chapterGenerationTokenBudget(wordsMax),
			ReasoningEffort: "medium",
			Messages: []gateway.ChatMessage{
				{Role: "system", Content: systemPrompt + `

你正在执行已完结长篇的定点维护字数修订。输入是尚未采纳但情节完整的整章候选；你必须返回修订后的完整章节，严禁只返回新增片段，也严禁在候选已经闭合的结尾之后续写。保持事件先后、人物最终位置、知情边界、持有物、关系结果、伏笔状态和下章承接不变。只在已经存在的场景与动作链内部增密或做减法，不得重新开始、倒回或复演任何已经完成的到场、交付、发现、选择、离开、归家、敲门或收束动作。不得输出标题、解释、总结、展望、修改说明或字数统计。` + chapterLengthConstraintReminder(source, constraints)},
				{Role: "user", Content: fmt.Sprintf(`%s。将正文严格修订到%d-%d字，并输出从第一字到最后一字都完整的替换稿。输出前必须按时间顺序核对所有动作：后文只能承接前文结果，不能让人物回到已经完成动作之前的阶段。%s

【完成书维护合同】
%s

【不可后移或续写的候选末尾事实锚点】
最终稿必须仍以这段原文作为最后后缀，不得改写、前移、删除，也不得在其后增加任何内容：
%s

【原章终态参照】
只用于校验人物最终位置、持有物、警戒与下章承接；不得把它拼接到候选后面，也不得从其中较早的动作阶段重新起步：
%s

【待修订的完整候选】
%s`, action, wordsMin, wordsMax, priorFailure,
					strings.TrimSpace(maintenanceContract), tailAnchor, originalEnding, best)},
			},
		}

		resp, err := s.ai.ChatWithConfig(ctx, request, llmConfig)
		if err != nil {
			return best, totalInputTokens, totalOutputTokens, fmt.Errorf(
				"adjust completed-book repair length: %w", err,
			)
		}
		totalInputTokens += resp.InputTokens
		totalOutputTokens += resp.OutputTokens
		candidate := normalizeGeneratedManuscriptForConstraints(resp.Content, constraints)
		if rejection := validateCompletedBookLengthReplacement(
			source, candidate, tailAnchor, constraints,
		); rejection != "" {
			lastRejection = rejection
			continue
		}

		candidateLength := utf8.RuneCountInString(candidate)
		distance := chapterLengthDistance(candidateLength, wordsMin, wordsMax)
		if distance < bestDistance {
			best = candidate
			bestDistance = distance
		}
		if candidateLength >= wordsMin && candidateLength <= wordsMax {
			return candidate, totalInputTokens, totalOutputTokens, nil
		}
		lastRejection = fmt.Sprintf(
			"完整候选为%d字，仍不在硬范围%d-%d字内", candidateLength, wordsMin, wordsMax,
		)
	}

	return best, totalInputTokens, totalOutputTokens, fmt.Errorf(
		"%w: completed-book replacement remains outside hard range %d-%d after %d adjustments: %s",
		errChapterLengthCandidateExhausted, wordsMin, wordsMax, maxAttempts, lastRejection,
	)
}

func completedBookRepairEndingExcerpt(content string) string {
	paragraphs := chapterLengthParagraphs(content)
	if len(paragraphs) == 0 {
		return truncatePromptRunes(strings.TrimSpace(content), 1_200)
	}
	start := max(0, len(paragraphs)-2)
	return truncatePromptRunes(strings.Join(paragraphs[start:], "\n\n"), 1_200)
}

func validateCompletedBookLengthReplacement(
	source, candidate, tailAnchor string,
	constraints *models.ChapterManuscriptConstraints,
) string {
	source = strings.TrimSpace(source)
	candidate = strings.TrimSpace(candidate)
	if valid, reason := validateMimoSegmentRevisionCandidateWithNumericAnchors(
		source, candidate, false, source,
	); !valid {
		return reason
	}
	if tailAnchor != "" && !strings.HasSuffix(candidate, tailAnchor) {
		return "完整候选改变、前移或续写了已闭合的末尾事实锚点"
	}
	if err := validateMimoSegmentManuscriptContract(candidate, ""); err != nil {
		return err.Error()
	}
	if rejection := validateChapterLengthCandidate(source, candidate, constraints); rejection != "" {
		return rejection
	}
	paragraphs := splitNarrativeParagraphs(candidate)
	if len(chapterLengthParagraphs(candidate)) < 3 {
		return "完整候选少于三个自然段，疑似只返回了局部片段"
	}
	if len(detectIntraChapterNarrativeRepetition(paragraphs)) > 0 ||
		len(detectIntraChapterSemanticReplay(paragraphs)) > 0 {
		return "完整候选出现章内叙述复演"
	}
	return ""
}

func chapterExpansionFragmentMax(missing int) int {
	return max(1, missing) + max(200, missing/5)
}

func chapterExpansionTargetFloor(wordsMin, wordsMax int) int {
	if wordsMin <= 0 {
		return wordsMin
	}
	target := wordsMin + max(100, wordsMin/20)
	if wordsMax > 0 {
		target = min(target, wordsMax)
	}
	return target
}

// validateChapterExpansionFragment prevents a provider from returning a full
// rewritten chapter when the contract asks for one insertion. Appending that
// response used to create two copies of the same scene while still satisfying
// the numeric word range.
func validateChapterExpansionFragment(source, fragment string, missing int) string {
	fragment = strings.TrimSpace(fragment)
	if fragment == "" {
		return "扩写片段为空"
	}
	fragmentRunes := utf8.RuneCountInString(fragment)
	fragmentMax := chapterExpansionFragmentMax(missing)
	if fragmentRunes > fragmentMax {
		return fmt.Sprintf("返回了%d字，超过新增片段上限%d字，疑似返回完整重写稿", fragmentRunes, fragmentMax)
	}

	sourceSentences := narrativeSentencesForReuse(source)
	fragmentSentences := narrativeSentencesForReuse(fragment)
	replayed := 0
	seen := make(map[string]struct{})
	for _, added := range fragmentSentences {
		if utf8.RuneCountInString(added.norm) < minimumIntraChapterRepeatRunes {
			continue
		}
		for _, existing := range sourceSentences {
			if utf8.RuneCountInString(existing.norm) < minimumIntraChapterRepeatRunes {
				continue
			}
			if _, matched := intraChapterNarrativeSentenceMatch(existing.norm, added.norm); !matched {
				continue
			}
			key := shorterNormalizedSentence(existing.norm, added.norm)
			if _, duplicate := seen[key]; duplicate {
				break
			}
			seen[key] = struct{}{}
			replayed++
			break
		}
		if replayed >= 2 {
			return "片段复演了现有正文中的多句叙述"
		}
	}
	return ""
}

// A provider can ignore the fragment-only instruction and return a coherent
// full revision. Never append that response to the source. A strictly better,
// bounded, publication-shaped replacement may instead continue through the
// normal quality gate; repetitive or malformed rewrites remain rejected.
func chapterExpansionReplacementUsable(
	source, candidate string,
	wordsMin, wordsMax int,
	constraints *models.ChapterManuscriptConstraints,
) bool {
	source = strings.TrimSpace(source)
	candidate = strings.TrimSpace(candidate)
	if source == "" || candidate == "" || wordsMin <= 0 || wordsMax <= 0 {
		return false
	}
	sourceLength := utf8.RuneCountInString(source)
	candidateLength := utf8.RuneCountInString(candidate)
	missing := wordsMin - sourceLength
	if missing <= 0 || candidateLength <= chapterExpansionFragmentMax(missing) ||
		candidateLength > wordsMax ||
		chapterLengthDistance(candidateLength, wordsMin, wordsMax) >=
			chapterLengthDistance(sourceLength, wordsMin, wordsMax) {
		return false
	}
	if validateMimoSegmentManuscriptContract(candidate, "") != nil {
		return false
	}
	if rejection := validateChapterLengthCandidate(source, candidate, constraints); rejection != "" {
		return false
	}
	paragraphs := splitNarrativeParagraphs(candidate)
	nonEmptyParagraphs := 0
	for _, paragraph := range paragraphs {
		if strings.TrimSpace(paragraph) != "" {
			nonEmptyParagraphs++
		}
	}
	if nonEmptyParagraphs < 3 ||
		len(detectIntraChapterNarrativeRepetition(paragraphs)) > 0 ||
		len(detectIntraChapterSemanticReplay(paragraphs)) > 0 {
		return false
	}
	uniqueSentences := make(map[string]struct{})
	for _, sentence := range narrativeSentencesForReuse(candidate) {
		if utf8.RuneCountInString(sentence.norm) >= minimumIntraChapterRepeatRunes {
			uniqueSentences[sentence.norm] = struct{}{}
		}
	}
	return len(uniqueSentences) >= 6
}

func chapterLengthConstraintReminder(
	content string,
	constraints *models.ChapterManuscriptConstraints,
) string {
	contract := formatChapterManuscriptConstraints(constraints)
	if contract == "" {
		return ""
	}
	paragraphInstruction := ""
	if constraints.ParagraphsMax > 0 &&
		len(chapterLengthParagraphs(content)) >= constraints.ParagraphsMax {
		paragraphInstruction = " 当前正文段数已达上限，新增片段不得另起自然段。"
	}
	return "\n\n【长度修复机器硬合同】\n" + contract +
		"\n本轮只能调整长度，不得删除必需词、引入禁词或改变指定末段。" + paragraphInstruction
}

func chapterLengthReviewableFallback(
	content string,
	wordsMin, wordsMax int,
	constraints *models.ChapterManuscriptConstraints,
) bool {
	content = normalizeGeneratedManuscriptForConstraints(content, constraints)
	length := utf8.RuneCountInString(content)
	tolerance := chapterLengthFinalTolerance(wordsMin, wordsMax)
	lowerBound := wordsMin - tolerance
	if constraints != nil && constraints.RequireMinimumLength {
		lowerBound = wordsMin
	}
	if length < lowerBound || length > wordsMax+tolerance {
		return false
	}
	return chapterLengthPublicationSafe(content, constraints)
}

// A complete manuscript remains more valuable than repeatedly discarding the
// same near-target prose after every bounded provider repair attempt. Keep this
// fallback deliberately narrower than ordinary tolerance: it applies only to
// short drafts, requires at least 80% of the requested minimum, and still
// passes every deterministic manuscript and caller-supplied hard constraint.
// The normal four-role review remains mandatory before the chapter can settle.
func chapterLengthExhaustedShortFallback(
	content string,
	wordsMin, wordsMax int,
	constraints *models.ChapterManuscriptConstraints,
) bool {
	if wordsMin <= 0 || wordsMax <= 0 {
		return false
	}
	if constraints != nil && constraints.RequireMinimumLength {
		return false
	}
	content = normalizeGeneratedManuscriptForConstraints(content, constraints)
	length := utf8.RuneCountInString(content)
	minimumCompleteLength := max(min(wordsMin, 1_000), wordsMin*4/5)
	if length < minimumCompleteLength || length >= wordsMin || length > wordsMax {
		return false
	}
	return chapterLengthPublicationSafe(content, constraints)
}

func chapterLengthPublicationSafe(
	content string,
	constraints *models.ChapterManuscriptConstraints,
) bool {
	content = normalizeGeneratedManuscriptForConstraints(content, constraints)
	if strings.TrimSpace(content) == "" {
		return false
	}
	if len(detectChapterManuscriptContractIssues(content, nil)) > 0 {
		return false
	}
	return len(detectChapterManuscriptConstraintIssues(content, constraints)) == 0
}

// validateChapterLengthCandidate rejects a length-only rewrite that regresses
// a machine contract already satisfied by the source. A quality retry may still
// repair a pre-existing violation, but it cannot drop a required term, add a
// forbidden term, change a valid final paragraph, or worsen paragraph distance.
func validateChapterLengthCandidate(
	source, candidate string,
	constraints *models.ChapterManuscriptConstraints,
) string {
	if constraints == nil {
		return ""
	}
	source = normalizeGeneratedManuscriptForConstraints(source, constraints)
	candidate = normalizeGeneratedManuscriptForConstraints(candidate, constraints)
	if candidate == "" {
		return "长度调整候选为空"
	}
	if issues := detectChapterManuscriptContractIssues(candidate, nil); len(issues) > 0 {
		return issues[0].Message
	}
	if len(detectChapterManuscriptConstraintIssues(source, constraints)) == 0 {
		if issues := detectChapterManuscriptConstraintIssues(candidate, constraints); len(issues) > 0 {
			return issues[0].Message
		}
	}

	sourceParagraphs := chapterLengthParagraphs(source)
	candidateParagraphs := chapterLengthParagraphs(candidate)
	sourceDistance := manuscriptParagraphDistance(len(sourceParagraphs), constraints)
	candidateDistance := manuscriptParagraphDistance(len(candidateParagraphs), constraints)
	if candidateDistance > sourceDistance {
		return fmt.Sprintf("自然段数量从%d段退化为%d段", len(sourceParagraphs), len(candidateParagraphs))
	}

	for _, term := range normalizedManuscriptTerms(constraints.RequiredTerms) {
		if strings.Contains(source, term) && !strings.Contains(candidate, term) {
			return fmt.Sprintf("删除了必需词 %q", term)
		}
	}
	for _, term := range normalizedManuscriptTerms(constraints.ForbiddenTerms) {
		if strings.Count(candidate, term) > strings.Count(source, term) {
			return fmt.Sprintf("新增了禁用词 %q", term)
		}
	}

	expectedFinal := strings.TrimSpace(constraints.RequiredFinalParagraph)
	if expectedFinal != "" {
		sourceFinal := chapterLengthLastParagraph(sourceParagraphs)
		candidateFinal := chapterLengthLastParagraph(candidateParagraphs)
		if sourceFinal == expectedFinal && candidateFinal != expectedFinal {
			return "改变了指定的最后一个自然段"
		}
		if sourceFinal != expectedFinal && candidateFinal != expectedFinal && candidateFinal != sourceFinal {
			return "继续改坏了尚未满足的指定末段"
		}
	}

	sourcePenultimate := chapterLengthPenultimateParagraph(sourceParagraphs)
	candidatePenultimate := chapterLengthPenultimateParagraph(candidateParagraphs)
	for _, term := range normalizedManuscriptTerms(constraints.RequiredPenultimateTerms) {
		if strings.Contains(sourcePenultimate, term) && !strings.Contains(candidatePenultimate, term) {
			return fmt.Sprintf("从倒数第二段删除了必需词 %q", term)
		}
	}
	for _, term := range normalizedManuscriptTerms(constraints.ForbiddenPenultimateTerms) {
		if strings.Count(candidatePenultimate, term) > strings.Count(sourcePenultimate, term) {
			return fmt.Sprintf("在倒数第二段新增了禁用词 %q", term)
		}
	}
	return ""
}

func chapterLengthParagraphs(content string) []string {
	paragraphs := splitNarrativeParagraphs(strings.TrimSpace(strings.ReplaceAll(content, "\r\n", "\n")))
	out := make([]string, 0, len(paragraphs))
	for _, paragraph := range paragraphs {
		paragraph = strings.TrimSpace(paragraph)
		if paragraph != "" && paragraph != "***" {
			out = append(out, paragraph)
		}
	}
	return out
}

func manuscriptParagraphDistance(count int, constraints *models.ChapterManuscriptConstraints) int {
	if constraints == nil {
		return 0
	}
	if constraints.ParagraphsMin > 0 && count < constraints.ParagraphsMin {
		return constraints.ParagraphsMin - count
	}
	if constraints.ParagraphsMax > 0 && count > constraints.ParagraphsMax {
		return count - constraints.ParagraphsMax
	}
	return 0
}

func chapterLengthLastParagraph(paragraphs []string) string {
	if len(paragraphs) == 0 {
		return ""
	}
	return paragraphs[len(paragraphs)-1]
}

func chapterLengthPenultimateParagraph(paragraphs []string) string {
	if len(paragraphs) < 2 {
		return ""
	}
	return paragraphs[len(paragraphs)-2]
}

func chapterLengthFinalTolerance(wordsMin, wordsMax int) int {
	target := max(wordsMin, wordsMax)
	return max(20, target*3/100)
}

func chapterLengthDistance(current, wordsMin, wordsMax int) int {
	if current < wordsMin {
		return wordsMin - current
	}
	if current > wordsMax {
		return current - wordsMax
	}
	return 0
}

func compressionTargetRange(wordsMin, wordsMax, current, attempt int) (int, int) {
	overshoot := max(1, current-wordsMax)
	headroom := max(200, overshoot/2)
	headroom += max(0, attempt) * max(100, headroom/2)
	targetMax := max(wordsMin, wordsMax-headroom)
	width := max(300, (targetMax-wordsMin)/2)
	targetMin := max(wordsMin, targetMax-width)
	return targetMin, targetMax
}

func chapterGenerationTokenBudget(wordsMax int) int {
	if wordsMax <= 0 {
		return 24_576
	}
	// Chinese prose is close to one token per visible rune on the configured
	// reasoning model. Reserve roughly one additional chapter for planning plus
	// a fixed reasoning margin, but do not hand the provider a profile-sized
	// completion budget: MiMo can otherwise spend tens of thousands of tokens on
	// hidden reasoning before it commits the first paragraph.
	return min(49_152, max(16_384, wordsMax*2+8_192))
}

func chapterAdjustmentTokenBudget(wordsMin, wordsMax, current int) int {
	target := wordsMax
	if current < wordsMin {
		target = wordsMin - current
	}
	if target <= 0 {
		target = 1_000
	}
	return min(32_768, max(4_096, target*2+2_048))
}

func insertBeforeChapterEnding(content, fragment string) string {
	content = strings.TrimSpace(content)
	fragment = strings.TrimSpace(fragment)
	if fragment == "" {
		return content
	}
	if split := strings.LastIndex(content, "\n\n"); split > 0 {
		return strings.TrimSpace(content[:split]) + "\n\n" + fragment + "\n\n" + strings.TrimSpace(content[split:])
	}
	return content + "\n\n" + fragment
}

func insertChapterExpansionFragment(
	content, fragment string,
	constraints *models.ChapterManuscriptConstraints,
) string {
	content = strings.TrimSpace(content)
	fragment = strings.TrimSpace(fragment)
	if fragment == "" {
		return content
	}
	paragraphs := chapterLengthParagraphs(content)
	if constraints == nil || constraints.ParagraphsMax <= 0 ||
		len(paragraphs) < constraints.ParagraphsMax || len(paragraphs) < 2 {
		return insertBeforeChapterEnding(content, fragment)
	}

	fragmentParagraphs := chapterLengthParagraphs(fragment)
	if len(fragmentParagraphs) == 0 {
		return content
	}
	// Keep a fixed paragraph contract stable by folding the fragment into the
	// scene immediately before the hook. If the penultimate paragraph itself has
	// a term contract, use the preceding scene paragraph instead.
	mergedFragment := strings.Join(fragmentParagraphs, "")
	target := len(paragraphs) - 2
	if (len(constraints.RequiredPenultimateTerms) > 0 ||
		len(constraints.ForbiddenPenultimateTerms) > 0) && len(paragraphs) >= 3 {
		target = len(paragraphs) - 3
	}
	paragraphs[target] = strings.TrimSpace(paragraphs[target]) + mergedFragment
	return strings.Join(paragraphs, "\n\n")
}

func (s *ChapterService) logChapterSimilarity(ctx context.Context, projectID, chapterID, content string, chapterNum int) {
	if chapterNum <= 1 {
		return
	}
	rows, err := s.db.Query(ctx,
		`SELECT id, chapter_num, content
		 FROM chapters
		 WHERE project_id = $1 AND chapter_num < $2 AND chapter_num >= $3
		 ORDER BY chapter_num DESC`,
		projectID, chapterNum, max(1, chapterNum-10))
	if err != nil {
		s.logger.Debug("similarity check: failed to load recent chapters", zap.Error(err))
		return
	}
	defer rows.Close()

	newGrams := buildNgramSet(content, 4)
	if len(newGrams) == 0 {
		return
	}

	batch := &database.Batch{}
	for rows.Next() {
		var prevID string
		var prevNum int
		var prevContent string
		if err := rows.Scan(&prevID, &prevNum, &prevContent); err != nil {
			s.logger.Warn("similarity check: failed to scan recent chapter", zap.Error(err))
			return
		}
		prevGrams := buildNgramSet(prevContent, 4)
		if len(prevGrams) == 0 {
			continue
		}
		sim := jaccardSimilarity(newGrams, prevGrams)
		segments, err := json.Marshal([]map[string]interface{}{
			{
				"detection_method": "ngram_jaccard",
				"chapter_num":      chapterNum,
				"similar_chapter":  prevNum,
			},
		})
		if err != nil {
			s.logger.Warn("similarity check: failed to encode evidence", zap.Error(err))
			continue
		}
		batch.Queue(
			`INSERT INTO chapter_similarity_log (id, project_id, chapter_id, similar_chapter_id, similarity_score, similar_segments, created_at)
			 VALUES ($1, $2, $3, $4, $5, $6, NOW())
			 ON CONFLICT DO NOTHING`,
			uuid.New().String(), projectID, chapterID, prevID, sim, segments)
		if sim > 0.4 {
			s.logger.Warn("high chapter similarity detected",
				zap.String("project_id", projectID),
				zap.Int("new_chapter", chapterNum),
				zap.Int("prev_chapter", prevNum),
				zap.Float64("similarity", sim))
		}
	}
	if err := rows.Err(); err != nil {
		s.logger.Warn("similarity check: failed while reading recent chapters", zap.Error(err))
		return
	}
	if batch.Len() > 0 {
		br := s.db.SendBatch(ctx, batch)
		defer br.Close()
		for i := 0; i < batch.Len(); i++ {
			if _, err := br.Exec(); err != nil {
				s.logger.Warn("similarity log insert failed", zap.Int("index", i), zap.Error(err))
			}
		}
	}
}

func buildNgramSet(text string, n int) map[string]struct{} {
	runes := []rune(text)
	filtered := make([]rune, 0, len(runes))
	for _, r := range runes {
		if r != '\n' && r != '\r' && r != ' ' && r != '\t' {
			filtered = append(filtered, r)
		}
	}
	if len(filtered) < n {
		return nil
	}
	set := make(map[string]struct{}, len(filtered)-n+1)
	for i := 0; i <= len(filtered)-n; i++ {
		set[string(filtered[i:i+n])] = struct{}{}
	}
	return set
}

func jaccardSimilarity(a, b map[string]struct{}) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	intersection := 0
	for k := range a {
		if _, ok := b[k]; ok {
			intersection++
		}
	}
	union := len(a) + len(b) - intersection
	if union == 0 {
		return 0
	}
	return float64(intersection) / float64(union)
}
