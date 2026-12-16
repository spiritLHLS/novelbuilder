package services

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"go.uber.org/zap"
)

const (
	mimoCompletedEventsFinalMinimumRunes = 120
	mimoCompletedEventsFinalSlackRunes   = 160
	mimoCompletedEventsFinalBaseMaxRunes = 320
)

func splitMimoSegmentOverflow(content string, segment chapterProseSegment) (string, string, bool) {
	content = strings.TrimSpace(content)
	runes := []rune(content)
	if len(runes) <= segment.Max {
		return content, "", false
	}
	primaryParagraphCut := -1
	primarySentenceCut := -1
	naturalParagraphCut := -1
	naturalSentenceCut := -1
	naturalMax := min(len(runes), segment.Max+mimoSegmentNaturalBoundaryOverflowRunes)
	for index := max(0, segment.Min-1); index < naturalMax; index++ {
		switch runes[index] {
		case '\n':
			if !mimoNarrativePrefixComplete(runes, index) {
				continue
			}
			naturalParagraphCut = index
			if index <= segment.Max {
				primaryParagraphCut = index
			}
		case '。', '！', '？', '；', '!', '?', ';':
			cut, ok := completeMimoNarrativeSentenceCut(runes, index, naturalMax)
			if !ok {
				continue
			}
			naturalSentenceCut = cut
			if cut <= segment.Max {
				primarySentenceCut = cut
			}
		}
	}
	cut := primaryParagraphCut
	if cut < segment.Min {
		cut = primarySentenceCut
	}
	if cut < segment.Min || cut > segment.Max {
		// A complete sentence may finish a few characters after the adaptive
		// soft ceiling. Keep that natural boundary when it is close enough;
		// otherwise the caller uses the bounded revision path.
		cut = naturalParagraphCut
		if cut < segment.Min {
			cut = naturalSentenceCut
		}
		if cut < segment.Min || cut > naturalMax {
			return content, "", false
		}
	}
	prefix := strings.TrimSpace(string(runes[:cut]))
	overflow := strings.TrimSpace(string(runes[cut:]))
	if utf8.RuneCountInString(prefix) < segment.Min || overflow == "" {
		return content, "", false
	}
	return prefix, overflow, true
}

func mimoNarrativePrefixComplete(runes []rune, cut int) bool {
	if cut <= 0 || cut > len(runes) {
		return false
	}
	return hasCompleteMimoNarrativeEnding(strings.TrimSpace(string(runes[:cut])))
}

func completeMimoNarrativeSentenceCut(runes []rune, punctuationIndex, maxCut int) (int, bool) {
	if punctuationIndex < 0 || punctuationIndex >= len(runes) || maxCut <= 0 {
		return 0, false
	}
	cut := punctuationIndex + 1
	for cut < len(runes) && strings.ContainsRune("\"'”’」』）)]】》", runes[cut]) {
		cut++
	}
	if cut > maxCut || !mimoNarrativePrefixComplete(runes, cut) {
		return 0, false
	}
	return cut, true
}

func fitMimoFinalSegmentSuffix(content string, segment chapterProseSegment) (string, bool) {
	content = strings.TrimSpace(content)
	if content == "" || hasProseRevisionWrapper(content) {
		return "", false
	}
	if !hasCompleteMimoNarrativeEnding(content) {
		var trimmed bool
		content, trimmed = trimIncompleteMimoNarrativeEnding(content)
		if !trimmed {
			return "", false
		}
	}
	runes := []rune(content)
	if len(runes) >= segment.Min && len(runes) <= segment.Max {
		return content, true
	}
	if len(runes) <= segment.Max {
		return "", false
	}
	startMin := max(0, len(runes)-segment.Max)
	startMax := max(0, len(runes)-segment.Min)
	paragraphStart := -1
	sentenceStart := -1
	for index := startMin; index <= startMax && index < len(runes); index++ {
		if index > 0 && runes[index-1] == '\n' && runes[index] != '\n' && paragraphStart < 0 {
			candidate := strings.TrimSpace(string(runes[index:]))
			if mimoNarrativeDelimitersBalanced(candidate) {
				paragraphStart = index
			}
		}
		if index > 0 && strings.ContainsRune("。！？；!?;", runes[index-1]) && sentenceStart < 0 {
			start := index
			for start < len(runes) && strings.ContainsRune("\"'”’」』）)]】》", runes[start]) {
				start++
			}
			candidate := strings.TrimSpace(string(runes[start:]))
			if mimoNarrativeDelimitersBalanced(candidate) {
				sentenceStart = start
			}
		}
	}
	start := paragraphStart
	if start < 0 {
		start = sentenceStart
	}
	if start < 0 {
		return "", false
	}
	ending := strings.TrimSpace(string(runes[start:]))
	length := utf8.RuneCountInString(ending)
	if length < segment.Min || length > segment.Max {
		return "", false
	}
	return ending, hasCompleteMimoNarrativeEnding(ending)
}

func fitMimoValidatedFinalSegmentSuffix(
	content string,
	segment chapterProseSegment,
	validate func(string) bool,
) (string, bool) {
	content = strings.TrimSpace(content)
	if content == "" || segment.Min < 1 || segment.Max < segment.Min || validate == nil ||
		hasProseRevisionWrapper(content) {
		return "", false
	}
	if !hasCompleteMimoNarrativeEnding(content) {
		trimmed, ok := trimIncompleteMimoNarrativeEnding(content)
		if !ok {
			return "", false
		}
		content = trimmed
	}

	runes := []rune(content)
	starts := make([]bool, len(runes)+1)
	starts[0] = true
	for index, value := range runes {
		if value != '\n' && !strings.ContainsRune("。！？!?；;…", value) {
			continue
		}
		start := index + 1
		for start < len(runes) && strings.ContainsRune(" \t\r\n\"'”’」』）)]】》", runes[start]) {
			start++
		}
		if start < len(runes) {
			starts[start] = true
		}
	}

	minimumStart := max(0, len(runes)-segment.Max)
	maximumStart := max(0, len(runes)-segment.Min)
	for start := minimumStart; start <= maximumStart && start < len(runes); start++ {
		if !starts[start] {
			continue
		}
		suffix := strings.TrimSpace(string(runes[start:]))
		length := utf8.RuneCountInString(suffix)
		if length < segment.Min || length > segment.Max ||
			!hasCompleteMimoNarrativeEnding(suffix) || !validate(suffix) {
			continue
		}
		return suffix, true
	}
	return "", false
}

func mimoFinalSegmentMinimum(wordsMin int, completed []string) int {
	used := utf8.RuneCountInString(strings.Join(completed, "\n\n"))
	if len(completed) > 0 {
		used += 2
	}
	return max(1, wordsMin-used)
}

func mimoAdaptiveSegmentMinimum(
	wordsMin int,
	completed []string,
	segments []chapterProseSegment,
	index int,
) int {
	if index < 0 || index >= len(segments) {
		return 1
	}
	planned := segments[index].Min
	qualityFloor := max(1, (planned*3+3)/4)
	completedRunes := utf8.RuneCountInString(strings.Join(completed, "\n\n"))
	futurePlannedMin := 0
	for _, future := range segments[index+1:] {
		futurePlannedMin += future.Min
	}
	separatorRunes := 2 * max(0, len(segments)-index-1)
	if len(completed) > 0 {
		separatorRunes += 2
	}
	requiredForChapterMinimum := wordsMin - completedRunes - futurePlannedMin - separatorRunes
	return max(qualityFloor, requiredForChapterMinimum)
}

func mimoCompletedEventsFinalSegmentRange(
	target chapterProseSegment,
	wordsMin, hardMax int,
	completed []string,
	allOutlineEventsCompleted bool,
) chapterProseSegment {
	if !allOutlineEventsCompleted || hardMax <= 0 {
		return target
	}
	minimum := max(
		mimoCompletedEventsFinalMinimumRunes,
		mimoFinalSegmentMinimum(wordsMin, completed),
	)
	minimum = min(minimum, hardMax)
	maximum := max(
		mimoCompletedEventsFinalBaseMaxRunes,
		minimum+mimoCompletedEventsFinalSlackRunes,
	)
	maximum = min(maximum, target.Max)
	maximum = min(maximum, hardMax)
	if maximum < minimum {
		maximum = minimum
	}
	return chapterProseSegment{Min: minimum, Max: maximum}
}

func mimoEventBridgeHardMax(repairHardMax, remainingHardMax, attempt, maxAttempts int) int {
	if attempt >= maxAttempts {
		// The final bounded repair may consume unused future-segment headroom.
		// remainingHardMax still reserves every later segment minimum and keeps the
		// merged chapter inside its absolute maximum.
		return max(repairHardMax, remainingHardMax)
	}
	return repairHardMax
}

func hasCompleteMimoNarrativeEnding(content string) bool {
	content = strings.TrimSpace(content)
	if content == "" || !mimoNarrativeDelimitersBalanced(content) {
		return false
	}
	runes := []rune(content)
	for len(runes) > 0 && strings.ContainsRune("\"'”’」』）)]】》", runes[len(runes)-1]) {
		runes = runes[:len(runes)-1]
	}
	if len(runes) == 0 {
		return false
	}
	return strings.ContainsRune("。！？!?….", runes[len(runes)-1]) ||
		(len(runes) >= 2 && runes[len(runes)-1] == '—' && runes[len(runes)-2] == '—')
}

func trimIncompleteMimoNarrativeEnding(content string) (string, bool) {
	runes := []rune(strings.TrimSpace(content))
	for index := len(runes) - 1; index >= 0; index-- {
		if !strings.ContainsRune("。！？!?….", runes[index]) {
			continue
		}
		cut := index + 1
		for cut < len(runes) && strings.ContainsRune("\"'”’」』）)]】》", runes[cut]) {
			cut++
		}
		trimmed := strings.TrimSpace(string(runes[:cut]))
		if trimmed != "" && hasCompleteMimoNarrativeEnding(trimmed) {
			return trimmed, true
		}
	}
	return "", false
}

// A visible sentence boundary is not enough when a suffix or prefix begins or
// ends inside dialogue. The caller can otherwise retain a dangling closing
// quote after a natural-boundary fallback. Keep this intentionally narrow: it
// validates only manuscript delimiters whose pairing is deterministic.
func mimoNarrativeDelimitersBalanced(content string) bool {
	var doubleQuote, cornerQuote, doubleCornerQuote int
	var parentheses, brackets, bookTitles int
	for _, value := range content {
		switch value {
		case '“':
			doubleQuote++
		case '”':
			if doubleQuote == 0 {
				return false
			}
			doubleQuote--
		case '「':
			cornerQuote++
		case '」':
			if cornerQuote == 0 {
				return false
			}
			cornerQuote--
		case '『':
			doubleCornerQuote++
		case '』':
			if doubleCornerQuote == 0 {
				return false
			}
			doubleCornerQuote--
		case '（':
			parentheses++
		case '）':
			if parentheses == 0 {
				return false
			}
			parentheses--
		case '【':
			brackets++
		case '】':
			if brackets == 0 {
				return false
			}
			brackets--
		case '《':
			bookTitles++
		case '》':
			if bookTitles == 0 {
				return false
			}
			bookTitles--
		}
	}
	return doubleQuote == 0 && cornerQuote == 0 && doubleCornerQuote == 0 &&
		parentheses == 0 && brackets == 0 && bookTitles == 0
}

func normalizeMimoGeneratedSegmentCandidate(content string) (string, bool) {
	candidate := normalizeGeneratedManuscriptEnvelope(content)
	if candidate == "" || hasCompleteMimoNarrativeEnding(candidate) {
		return candidate, false
	}
	trimmed, ok := trimIncompleteMimoNarrativeEnding(candidate)
	if !ok {
		return candidate, false
	}
	return trimmed, trimmed != candidate
}

// The hard maximum is the absolute remainder after reserving every later
// segment's minimum and the separators used when the pieces are joined. The
// planned segment maximum remains the acceptance target so one early model
// response cannot consume the narrative room reserved for later events.
func mimoSegmentHardMax(
	wordsMax int,
	completed []string,
	segments []chapterProseSegment,
	index int,
) int {
	completedRunes := utf8.RuneCountInString(strings.Join(completed, "\n\n"))
	remainingMin := 0
	for _, future := range segments[index+1:] {
		remainingMin += future.Min
	}
	separatorRunes := 0
	if len(completed) > 0 {
		separatorRunes += 2
	}
	separatorRunes += 2 * max(0, len(segments)-index-1)
	return wordsMax - completedRunes - remainingMin - separatorRunes
}

// Deadline-event repairs may grow beyond the planned segment maximum, but they
// must not consume the usable scene budget of later events. Reserving future
// maxima here keeps a short early segment's slack available to the final scene
// instead of letting one difficult bridge leave only the chapter minimum.
func mimoSegmentEventRepairHardMax(
	wordsMax int,
	completed []string,
	segments []chapterProseSegment,
	index int,
) int {
	completedRunes := utf8.RuneCountInString(strings.Join(completed, "\n\n"))
	remainingMax := 0
	for _, future := range segments[index+1:] {
		remainingMax += future.Max
	}
	separatorRunes := 0
	if len(completed) > 0 {
		separatorRunes += 2
	}
	separatorRunes += 2 * max(0, len(segments)-index-1)
	return wordsMax - completedRunes - remainingMax - separatorRunes
}

func mimoSegmentDeadlineMax(plannedMax, hardMax int) int {
	if hardMax <= 0 {
		return plannedMax
	}
	return min(hardMax, plannedMax*mimoSegmentDeadlineMaxPercent/100)
}

func mimoSegmentDeadlineTerminalMax(deadlineMax, hardMax int) int {
	if hardMax <= 0 {
		return deadlineMax
	}
	return min(hardMax, deadlineMax*mimoSegmentDeadlineTerminalMaxPercent/100)
}

func (s *ChapterService) adjustMimoChapterSegmentLength(
	ctx context.Context,
	content string,
	segment chapterProseSegment,
	hardMax int,
	llmConfig map[string]interface{},
	preservationContracts ...string,
) (string, int, int, error) {
	content = strings.TrimSpace(content)
	preservationContract := ""
	if len(preservationContracts) > 0 {
		preservationContract = strings.TrimSpace(preservationContracts[0])
	}
	requireEventCompletion := mimoSegmentMilestoneRequiresEventCompletion(preservationContract)
	if hardMax > 0 {
		if hardMax < segment.Max {
			segment.Max = hardMax
		} else if requireEventCompletion {
			segment.Max = mimoSegmentDeadlineMax(segment.Max, hardMax)
		}
	}
	if segment.Max < segment.Min {
		return content, 0, 0, fmt.Errorf(
			"segment hard maximum %d is below planned minimum %d", segment.Max, segment.Min,
		)
	}
	current := utf8.RuneCountInString(content)
	if current >= segment.Min && current <= segment.Max {
		return content, 0, 0, nil
	}
	if !requireEventCompletion && current > segment.Max && hasCompleteMimoNarrativeEnding(content) {
		naturalMax := segment.Max + mimoSegmentNaturalBoundaryOverflowRunes
		if hardMax > 0 {
			naturalMax = min(naturalMax, hardMax)
		}
		if current <= naturalMax {
			return content, 0, 0, nil
		}
	}

	best := content
	bestDistance := chapterLengthDistance(current, segment.Min, segment.Max)
	bestValidated := false
	totalInputTokens := 0
	totalOutputTokens := 0
	lastReason := ""
	lastLength := 0
	tailAnchor := mimoSegmentTailAnchor(content)
	requireLiteralTail := preservationContract == ""
	numericAnchorSource := content
	eventContract := mimoSegmentMilestoneEventContract(preservationContract)
	if requireEventCompletion && eventContract != "" {
		if accepted, ok := acceptMimoEventDeadlineOverflowCandidate(
			content, content, segment, hardMax, eventContract,
		); ok {
			return accepted, 0, 0, nil
		}
	}
	maxAttempts := ProjectGenerationSettingsFromContext(ctx).Recovery.SegmentAdjustmentAttempts
	if !requireLiteralTail {
		// The source is an unaccepted model draft. Incidental numbers invented in
		// that draft must not become canonical merely because a bounded editor is
		// compressing it. Only numbers in the server-owned current outline event
		// are contractual at this stage.
		numericAnchorSource = mimoSegmentMilestoneEventContract(preservationContract)
	}
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		current = utf8.RuneCountInString(best)
		action := "做减法式压缩，删除同义复述、空镜、重复解释和不改变行动的修饰"
		change := fmt.Sprintf("当前约%d字，必须净删至少%d字", current, max(1, current-segment.Max))
		preservationRule := "保留原段全部事件、先后顺序、动作结果、人物位置、知情边界、数字、专名、因果、伏笔证据和段末状态；不新增冲突、角色、道具、能力或结论。"
		if preservationContract != "" {
			action = "依据服务端事件里程碑做重写式压缩，允许整段删除未采纳草稿中的支线动作、过场、重复对白、额外道具和解释"
			preservationRule = "只把服务端事件里程碑、其中的数字与专名、当前事件已经成立的动作、直接结果、代价以及段首段末连续状态视为必须保留；输入仍是未采纳草稿，其余微小动作、对话、过场、感官和解释不得固化为新合同，可整段删除。不得新增冲突、角色、道具、能力或结论。"
		}
		if current < segment.Min {
			action = "只扩充原段已经存在的动作步骤、心理阻力、关系反应或有效环境证据"
			change = fmt.Sprintf("当前约%d字，至少补足%d字", current, segment.Min-current)
		}
		priorFailure := ""
		if lastLength > 0 {
			priorFailure = fmt.Sprintf("\n上一轮候选为%d字，未进入目标范围（%s）。本轮必须纠正该偏差，不得再次同幅度过度删减或扩写。", lastLength, lastReason)
		}
		preservation := ""
		if preservationContract != "" {
			preservation += "\n\n【本段事件里程碑，压缩后仍须兑现】\n" + preservationContract
		}
		if requireLiteralTail && tailAnchor != "" {
			preservation += fmt.Sprintf("\n\n【段末事实锚点】候选必须仍以以下原文结尾，不得改写、前移或删除：\n%s", tailAnchor)
		}
		tailRule := "允许为压缩重写段末句法，但不得改变本段事件里程碑已经发生的动作、结果、代价或段末状态。"
		if requireLiteralTail {
			tailRule = "段末事实锚点代表本段已经到达的最终动作或状态，必须原样保留在候选末尾；压缩只能发生在它之前。"
		}
		prompt := fmt.Sprintf(`你是长篇小说的段内终稿编辑。%s；%s，把下列同一段连续正文修订到 %d-%d 字。%s

硬边界：
1. %s
2. 这是整章中间片段，不得补标题、段号、摘要、前后文复述、总结、展望、断章或修改说明。
3. 优先删减而非改得华丽；不得增加成对否定、连续问答、库存生理反应、逐句短段或解释性结论。
4. %s
5. 只输出修订后的完整片段。输出前核对字数，超出范围视为失败。
%s

待修订片段：
	%s`, action, change, segment.Min, segment.Max, priorFailure, preservationRule, tailRule, preservation, best)
		request := chapterSegmentChatRequest("chapter_segment_revision", segment.Max,
			"只执行局部段内编辑，不重新构思章节。保留事实与承接，输出目标语言的连续小说正文。", prompt)
		response, err := s.ai.ChatWithConfig(ctx, request, llmConfig)
		if err != nil {
			return content, totalInputTokens, totalOutputTokens, err
		}
		totalInputTokens += response.InputTokens
		totalOutputTokens += response.OutputTokens
		candidate := strings.TrimSpace(response.Content)
		accepted, reason := acceptMimoAdjustedSegmentCandidate(
			content, candidate, segment, requireLiteralTail, numericAnchorSource,
			eventContract, requireEventCompletion,
		)
		if accepted {
			return candidate, totalInputTokens, totalOutputTokens, nil
		}
		if s.logger != nil {
			s.logger.Warn("chapter segment length candidate rejected",
				zap.Int("attempt", attempt),
				zap.Int("source_word_count", utf8.RuneCountInString(content)),
				zap.Int("candidate_word_count", utf8.RuneCountInString(candidate)),
				zap.Int("target_min", segment.Min),
				zap.Int("target_max", segment.Max),
				zap.Bool("requires_event_completion", requireEventCompletion),
				zap.String("reason", reason))
		}
		lastReason = reason
		lastLength = utf8.RuneCountInString(candidate)
		if valid, _ := validateMimoSegmentRevisionCandidateWithNumericAnchors(
			content, candidate, requireLiteralTail, numericAnchorSource,
		); valid {
			if eventContract != "" {
				valid, _ = acceptMimoEventSegmentRevisionCandidate(
					content, candidate,
					chapterProseSegment{Min: 1, Max: max(1, lastLength)},
					eventContract, requireEventCompletion,
				)
			}
			if !valid {
				continue
			}
			distance := chapterLengthDistance(lastLength, segment.Min, segment.Max)
			if !bestValidated || distance < bestDistance {
				best = candidate
				bestDistance = distance
				bestValidated = true
			}
		}
	}
	if eventContract != "" {
		fallbacks := []string{best}
		if strings.TrimSpace(best) != content {
			fallbacks = append(fallbacks, content)
		}
		for _, fallback := range fallbacks {
			if fitted, ok := fitMimoEventSegmentPrefix(
				content, fallback, segment, eventContract, requireEventCompletion,
			); ok {
				return fitted, totalInputTokens, totalOutputTokens, nil
			}
		}
		if requireEventCompletion {
			for _, fallback := range fallbacks {
				if accepted, ok := acceptMimoEventDeadlineOverflowCandidate(
					content, fallback, segment, hardMax, eventContract,
				); ok {
					return accepted, totalInputTokens, totalOutputTokens, nil
				}
			}
		}
	}
	return content, totalInputTokens, totalOutputTokens, fmt.Errorf(
		"%w: segment length candidate rejected after %d adjustments: %s",
		errMimoSegmentCandidateExhausted,
		maxAttempts, lastReason,
	)
}

func acceptMimoEventDeadlineOverflowCandidate(
	source, candidate string,
	segment chapterProseSegment,
	hardMax int,
	eventContract string,
) (string, bool) {
	// A deadline segment may need a few extra lines to retain the event result
	// after all three bounded edits. This is a terminal fallback only: normal
	// segment targets and the absolute room reserved for later segments remain
	// unchanged.
	if hardMax <= segment.Max || strings.TrimSpace(eventContract) == "" {
		return "", false
	}
	terminalMax := mimoSegmentDeadlineTerminalMax(segment.Max, hardMax)
	candidate = strings.TrimSpace(candidate)
	length := utf8.RuneCountInString(candidate)
	if length <= segment.Max || length > terminalMax {
		return "", false
	}
	if strings.TrimSpace(source) != candidate {
		if valid, _ := validateMimoSegmentRevisionCandidateWithNumericAnchors(
			source, candidate, false, eventContract,
		); !valid {
			return "", false
		}
	}
	terminalRange := segment
	terminalRange.Max = terminalMax
	if accepted, _ := acceptMimoEventSegmentRevisionCandidate(
		source, candidate, terminalRange, eventContract, true,
	); !accepted {
		return "", false
	}
	return candidate, true
}

func acceptMimoAdjustedSegmentCandidate(
	source, candidate string,
	segment chapterProseSegment,
	requireLiteralTail bool,
	numericAnchorSource, eventContract string,
	requireEventCompletion bool,
) (bool, string) {
	accepted, reason := acceptMimoSegmentLengthCandidateWithNumericAnchors(
		source, candidate, segment, requireLiteralTail, numericAnchorSource,
	)
	if strings.TrimSpace(eventContract) == "" {
		return accepted, reason
	}
	eventAccepted, eventReason := acceptMimoEventSegmentRevisionCandidate(
		source, candidate, segment, eventContract, requireEventCompletion,
	)
	if eventAccepted {
		return true, ""
	}
	if accepted {
		return false, eventReason
	}
	return false, reason
}

func acceptMimoEventSegmentRevisionCandidate(
	source, candidate string,
	segment chapterProseSegment,
	eventContract string,
	requireCompletionOptions ...bool,
) (bool, string) {
	requireCompletion := true
	if len(requireCompletionOptions) > 0 {
		requireCompletion = requireCompletionOptions[0]
	}
	candidate = strings.TrimSpace(candidate)
	length := utf8.RuneCountInString(candidate)
	if length < segment.Min || length > segment.Max {
		return false, fmt.Sprintf("candidate length %d is outside %d-%d", length, segment.Min, segment.Max)
	}
	if strings.TrimSpace(eventContract) == "" {
		return false, "event contract is empty"
	}
	if hasProseRevisionWrapper(candidate) {
		return false, "candidate contains a title, wrapper, or edit explanation"
	}
	if overlap := proseNgramOverlap(source, candidate, 4); overlap < 0.10 {
		return false, fmt.Sprintf("event revision four-rune overlap %.2f is too low", overlap)
	}
	for _, anchor := range uniqueProseAnchors(stableProseNumberAnchors(eventContract)) {
		if !strings.Contains(candidate, anchor) {
			return false, fmt.Sprintf("candidate removed event numeric anchor %q", anchor)
		}
	}
	oneEventOutline := "1. " + strings.TrimSpace(eventContract)
	sourceDiagnostic := diagnoseMimoEventCompletion([]string{eventContract}, 0, source)
	candidateDiagnostic := diagnoseMimoEventCompletion([]string{eventContract}, 0, candidate)
	if requireCompletion || sourceDiagnostic.Complete {
		if err := validateMimoFinalOutlineCompletion(candidate, oneEventOutline); err != nil {
			return false, fmt.Sprintf("candidate no longer completes the current event: %v", err)
		}
		return true, ""
	}

	sourceMissing := make(map[string]struct{}, len(sourceDiagnostic.MissingClauses))
	for _, clause := range sourceDiagnostic.MissingClauses {
		sourceMissing[clause] = struct{}{}
	}
	candidateMissing := make(map[string]struct{}, len(candidateDiagnostic.MissingClauses))
	for _, clause := range candidateDiagnostic.MissingClauses {
		candidateMissing[clause] = struct{}{}
	}
	for _, clause := range splitMimoEventClauses(eventContract) {
		if _, wasMissing := sourceMissing[clause]; wasMissing {
			continue
		}
		if _, nowMissing := candidateMissing[clause]; nowMissing {
			return false, fmt.Sprintf("candidate removed established current-event evidence for %q", clause)
		}
	}
	if !sourceDiagnostic.NeedsAffirmativeResult && candidateDiagnostic.NeedsAffirmativeResult {
		return false, "candidate regressed the current event from an affirmative result to setup or uncertainty"
	}
	if anchors := distinctiveMimoEventAnchors(
		[]string{eventContract}, 0,
		string(compactMimoSemanticRunes(source)), string(compactMimoSemanticRunes(candidate)),
	); len(anchors) == 0 && len(distinctiveMimoEventAnchors(
		[]string{eventContract}, 0, string(compactMimoSemanticRunes(source)),
	)) > 0 {
		return false, "candidate removed every current-event semantic anchor established by the source"
	}
	if err := validateMimoFinalOutlineCompletion(candidate, oneEventOutline); err == nil {
		return true, ""
	}
	return true, ""
}

func fitMimoEventSegmentPrefix(
	source, candidate string,
	segment chapterProseSegment,
	eventContract string,
	requireCompletionOptions ...bool,
) (string, bool) {
	prefix, _, split := splitMimoSegmentOverflow(candidate, segment)
	if !split {
		return "", false
	}
	requireCompletion := true
	if len(requireCompletionOptions) > 0 {
		requireCompletion = requireCompletionOptions[0]
	}
	if !requireCompletion {
		// Before the current event's deadline, the tail of an overlong model
		// response is still an unaccepted draft. It may contain evidence intended
		// for the next segment, so dropping that tail is not a story regression.
		// Preserve only the local-edit relationship to the source here; the next
		// segment's scheduled milestone remains responsible for completing every
		// event atom.
		accepted, _ := validateMimoSegmentRevisionCandidateWithNumericAnchors(
			source, prefix, false, "",
		)
		return prefix, accepted
	}
	accepted, _ := acceptMimoEventSegmentRevisionCandidate(
		source, prefix, segment, eventContract, requireCompletionOptions...,
	)
	return prefix, accepted
}

func acceptMimoSegmentLengthCandidate(
	source, candidate string,
	segment chapterProseSegment,
	requireLiteralTailOptions ...bool,
) (bool, string) {
	requireLiteralTail := true
	if len(requireLiteralTailOptions) > 0 {
		requireLiteralTail = requireLiteralTailOptions[0]
	}
	return acceptMimoSegmentLengthCandidateWithNumericAnchors(
		source, candidate, segment, requireLiteralTail, source,
	)
}

func acceptMimoSegmentLengthCandidateWithNumericAnchors(
	source, candidate string,
	segment chapterProseSegment,
	requireLiteralTail bool,
	numericAnchorSource string,
) (bool, string) {
	candidate = strings.TrimSpace(candidate)
	candidateRunes := utf8.RuneCountInString(candidate)
	if candidateRunes < segment.Min || candidateRunes > segment.Max {
		return false, fmt.Sprintf("candidate length %d is outside %d-%d", candidateRunes, segment.Min, segment.Max)
	}
	return validateMimoSegmentRevisionCandidateWithNumericAnchors(
		source, candidate, requireLiteralTail, numericAnchorSource,
	)
}

func validateMimoSegmentRevisionCandidate(
	source, candidate string,
	requireLiteralTailOptions ...bool,
) (bool, string) {
	requireLiteralTail := true
	if len(requireLiteralTailOptions) > 0 {
		requireLiteralTail = requireLiteralTailOptions[0]
	}
	return validateMimoSegmentRevisionCandidateWithNumericAnchors(
		source, candidate, requireLiteralTail, source,
	)
}

func validateMimoSegmentRevisionCandidateWithNumericAnchors(
	source, candidate string,
	requireLiteralTail bool,
	numericAnchorSource string,
) (bool, string) {
	candidate = strings.TrimSpace(candidate)
	if candidate == "" {
		return false, "empty candidate"
	}
	if hasProseRevisionWrapper(candidate) {
		return false, "candidate contains a title, wrapper, or edit explanation"
	}
	if strings.TrimSpace(source) == candidate {
		return false, "candidate is unchanged"
	}
	if overlap := proseNgramOverlap(source, candidate, 4); overlap < 0.25 {
		return false, fmt.Sprintf("candidate four-rune overlap %.2f is too low", overlap)
	}
	for _, anchor := range uniqueProseAnchors(stableProseNumberAnchors(numericAnchorSource)) {
		if !strings.Contains(candidate, anchor) {
			return false, fmt.Sprintf("candidate removed numeric anchor %q", anchor)
		}
	}
	if anchor := mimoSegmentTailAnchor(source); requireLiteralTail && anchor != "" {
		sourceRunes := utf8.RuneCountInString(strings.TrimSpace(source))
		candidateRunes := utf8.RuneCountInString(candidate)
		if candidateRunes > sourceRunes {
			// An under-length segment is expanded around its existing facts. The
			// relay may place a supporting reaction after the old final sentence,
			// so requiring that sentence to remain the literal suffix rejects a
			// valid local expansion. Its exact lexical evidence must still remain.
			if !chapterEvidenceAppearsInContent(candidate, anchor) {
				return false, fmt.Sprintf("candidate removed or rewrote segment tail anchor %q", anchor)
			}
		} else if !strings.HasSuffix(candidate, anchor) {
			// Compression must not move an earlier state behind the segment's
			// latest action. Keep the final fact as the literal suffix.
			return false, fmt.Sprintf("candidate removed or rewrote segment tail anchor %q", anchor)
		}
	}
	return true, ""
}

func mimoSegmentMilestoneEventContract(contract string) string {
	for _, line := range strings.Split(contract, "\n") {
		if !strings.Contains(line, "当前唯一可执行事件") {
			continue
		}
		if separator := strings.Index(line, "："); separator >= 0 {
			return strings.TrimSpace(line[separator+len("："):])
		}
	}
	return ""
}

func mimoSegmentTailAnchor(content string) string {
	content = strings.TrimSpace(content)
	if content == "" {
		return ""
	}
	if !hasCompleteMimoNarrativeEnding(content) {
		trimmed, ok := trimIncompleteMimoNarrativeEnding(content)
		if !ok {
			return ""
		}
		content = trimmed
	}
	runes := []rune(content)
	if len(runes) < 16 {
		return ""
	}
	return string(runes[max(0, len(runes)-32):])
}
