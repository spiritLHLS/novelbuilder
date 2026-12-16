package services

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

type mimoOutlineCompletionDiagnostic struct {
	Complete               bool
	MissingClauses         []string
	NeedsAffirmativeResult bool
	AffirmativeTerms       []string
}

type mimoScheduledOutlineError struct {
	Completed              int
	Required               int
	SegmentIndex           int
	SegmentCount           int
	EventNumber            int
	RequiredClauses        []string
	MissingClauses         []string
	NeedsAffirmativeResult bool
	AffirmativeTerms       []string
}

type mimoSegmentContinuityRepairState struct {
	candidate        string
	deficit          int
	targetDistance   int
	missingHistory   []string
	affirmativeTerms []string
}

func (e *mimoScheduledOutlineError) Error() string {
	message := fmt.Sprintf(
		"segment candidate leaves scheduled outline milestone incomplete: completed %d events, require %d by segment %d of %d",
		e.Completed, e.Required, e.SegmentIndex+1, e.SegmentCount,
	)
	if len(e.MissingClauses) > 0 {
		message += fmt.Sprintf("; event %d lacks direct evidence for: %s",
			e.EventNumber, strings.Join(e.MissingClauses, " / "))
	}
	if e.NeedsAffirmativeResult {
		message += fmt.Sprintf("; event %d lacks an affirmative completed result", e.EventNumber)
	}
	return message
}

func mimoSegmentContinuityRetryFeedback(err error) string {
	if err == nil {
		return ""
	}
	var milestoneErr *mimoScheduledOutlineError
	if errors.As(err, &milestoneErr) {
		feedback := "本段已到当前事件的最迟完成边界，但服务端仍没有在接纳正文中同时找到必要动作、直接结果与代价证据。"
		if len(milestoneErr.RequiredClauses) > 0 {
			feedback += " 当前事件的完整原子清单如下，每一项都必须在修订稿中保留独立的现场证据，不能为了补一项删掉另一项："
			for index, clause := range milestoneErr.RequiredClauses {
				feedback += fmt.Sprintf(" %d.%s；", index+1, clause)
			}
			if len(milestoneErr.RequiredClauses) > 1 {
				feedback += " 请按章纲中人物实际经历的顺序呈现同一事件的动作、反应与结果，保留时空关联，不用他人转述代替现场。"
			}
		}
		if len(milestoneErr.MissingClauses) > 0 {
			feedback += " 当前事件尚缺少直接发生的正文证据：" + strings.Join(milestoneErr.MissingClauses, "；") +
				"。这些是事实核对项，不是可粘贴的正文句；请在现场中自然保留关键人物、物件、动作和已发生结果，可拆分句法，但不得用近义氛围、准备或猜测掩盖结果。"
		}
		if milestoneErr.NeedsAffirmativeResult {
			feedback += " 现有文字仍停在发现前、准备、猜测、询问或否定状态，必须把当前事件落实为已经在现场发生的肯定结果。"
			if len(milestoneErr.AffirmativeTerms) > 0 {
				if containsMimoReminderAction(milestoneErr.AffirmativeTerms) {
					feedback += " 提醒动作必须现在实际说出口：可用明确归属于提醒者的直接引语，或自然使用“提醒、告诉、告知、说、道”等说话标记。提醒内容可以指向未来，提醒动作本身需要在本段完成。"
				} else {
					feedback += " 在对应现场句中自然保留章纲完成动词“" +
						strings.Join(milestoneErr.AffirmativeTerms, "、") + "”，不得全部改成模糊名词或近义氛围描写。"
				}
			} else {
				feedback += " 对应现场句可用动作、视线、停顿、回避、身体反应、明确对话或物件变化证明结果落地；无需机械加入‘已经’或‘完成’，但不得只写计划、猜测或目录式复述。"
			}
		}
		return feedback + " 重写本段时删掉额外铺垫、气氛、背景解释和重复准备，不得把关键结果推到下一段。"
	}
	message := strings.ToLower(err.Error())
	switch {
	case strings.Contains(message, "scheduled outline milestone incomplete"):
		return "本段已到当前事件的最迟完成边界，但服务端仍没有在接纳正文中同时找到必要动作、直接结果与代价证据。重写本段时必须完成当前里程碑；删掉额外铺垫、气氛、背景解释和重复准备，不得把关键结果推到下一段。"
	case strings.Contains(message, "leaves outline incomplete"):
		return "服务端逐项核对后确认本章仍有章纲动作、直接结果或不可逆代价没有在正文中真正发生。末段必须依据当前事件里程碑补齐缺失结果并完成断章，不得只用意图、准备、猜测或摘要声称完成。"
	case strings.Contains(message, "semantically replays"):
		if match := mimoSemanticEventReplayNumberPattern.FindStringSubmatch(message); len(match) == 2 {
			return fmt.Sprintf("服务端确认章纲事件%s已在接纳正文中完成；候选换用不同措辞重演了该事件。直接推进下一项尚未完成的事件，若已无后续事件则只写当前后果与断章。", match[1])
		}
		return "候选换用不同措辞重演了已完成的章纲事件；直接推进下一项尚未完成的事件。"
	case strings.Contains(message, "repeats"):
		return "候选复述了已完成正文中的连续原句。"
	case strings.Contains(message, "overlap"):
		return "候选与已完成正文的措辞重合过高。"
	case strings.Contains(message, "earlier time"), strings.Contains(message, "time phase"):
		return "候选倒退到已完成正文之前的时间或动作阶段。"
	default:
		return "候选没有从已完成正文的最终动作与状态继续。"
	}
}

func (state *mimoSegmentContinuityRepairState) record(
	candidate string,
	err error,
	segment chapterProseSegment,
) string {
	feedback := mimoSegmentContinuityRetryFeedback(err)
	var milestoneErr *mimoScheduledOutlineError
	if !errors.As(err, &milestoneErr) {
		state.candidate = ""
		return feedback
	}

	state.missingHistory = appendUniqueMimoRepairTerms(
		state.missingHistory, milestoneErr.MissingClauses...,
	)
	state.affirmativeTerms = appendUniqueMimoRepairTerms(
		state.affirmativeTerms, milestoneErr.AffirmativeTerms...,
	)
	deficit := len(milestoneErr.MissingClauses)
	if milestoneErr.NeedsAffirmativeResult {
		deficit++
	}
	missingEntireEvent := len(milestoneErr.RequiredClauses) > 0 &&
		len(milestoneErr.MissingClauses) >= len(milestoneErr.RequiredClauses)
	// A draft that explicitly remains in preparation can accept a short bridge
	// for the missing event. A draft that has already moved to a later state
	// must be regenerated, because appending the skipped event would scramble
	// chronology and conceal the original omission.
	canBridgeWholeEvent := missingEntireEvent && mimoSegmentCandidateStopsBeforeCurrentEvent(candidate)
	if !missingEntireEvent || canBridgeWholeEvent {
		distance := mimoSegmentTargetDistance(candidate, segment)
		if state.candidate == "" || deficit < state.deficit ||
			(deficit == state.deficit && distance < state.targetDistance) {
			state.candidate = strings.TrimSpace(candidate)
			state.deficit = deficit
			state.targetDistance = distance
		}
	} else if state.candidate == "" {
		feedback += " 上一候选完全跳过了当前事件，不能在已经推进到后续时间或地点后追加补写；本次必须丢弃该候选，从已接纳正文的最后动作直接承接并完整重写当前段。"
	}

	if len(state.missingHistory) > 0 {
		feedback += " 为防止修复一项时删掉另一项，以下所有曾缺失的事件事实必须在本次完整修订稿中同时有可定位的现场证据；可以自然改写，但不得把章纲句原样粘贴进正文：" +
			strings.Join(state.missingHistory, "；") +
			"。服务端可能按整章字数裁掉候选尾部，因此新增桥段本身必须同时承载这些事实，不能假设候选末尾会被完整保留。"
	}
	if len(state.affirmativeTerms) > 0 {
		if containsMimoReminderAction(state.affirmativeTerms) {
			feedback += " 已成立的提醒必须保留为明确归属于提醒者的直接引语，或带“提醒、告诉、告知、说、道”等自然说话标记。"
		} else {
			feedback += " 已经成立的完成动词也必须保留至少一个：" +
				strings.Join(state.affirmativeTerms, "、") + "。"
		}
	}
	return feedback
}

func mimoSegmentCandidateStopsBeforeCurrentEvent(candidate string) bool {
	// The incomplete-state vocabulary is deliberately conservative. It accepts
	// an unfinished setup such as "准备查找", while completed or post-scene
	// narration remains on the full-regeneration path.
	return mimoSegmentIncompletePattern.MatchString(strings.TrimSpace(candidate))
}

func appendUniqueMimoRepairTerms(existing []string, values ...string) []string {
	seen := make(map[string]struct{}, len(existing)+len(values))
	for _, value := range existing {
		value = strings.TrimSpace(value)
		if value != "" {
			seen[value] = struct{}{}
		}
	}
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		existing = append(existing, value)
	}
	return existing
}

func mimoSegmentTargetDistance(candidate string, segment chapterProseSegment) int {
	length := utf8.RuneCountInString(strings.TrimSpace(candidate))
	switch {
	case length < segment.Min:
		return segment.Min - length
	case length > segment.Max:
		return length - segment.Max
	default:
		return 0
	}
}

func mimoSegmentContinuityCandidateCanBeRepaired(err error) bool {
	var milestoneErr *mimoScheduledOutlineError
	return errors.As(err, &milestoneErr)
}

func mimoSegmentContinuityFailureSignature(err error) string {
	if err == nil {
		return ""
	}
	var milestoneErr *mimoScheduledOutlineError
	if errors.As(err, &milestoneErr) {
		return fmt.Sprintf("event:%d|missing:%s|affirmative:%t",
			milestoneErr.EventNumber,
			strings.Join(milestoneErr.MissingClauses, "\x1f"),
			milestoneErr.NeedsAffirmativeResult,
		)
	}
	return strings.TrimSpace(err.Error())
}

func shouldRetryMimoSegmentContinuity(
	err error,
	previousSignature string,
	attempt int,
	configured ...int,
) (bool, string) {
	signature := mimoSegmentContinuityFailureSignature(err)
	// Relays may ignore one otherwise valid targeted edit while still returning a
	// different full completion. Spend the complete bounded repair allowance on
	// the best retained candidate; restarting the whole chapter is both slower and
	// more likely to lose already accepted continuity. The signature remains in
	// the API for diagnostics and cumulative feedback.
	_ = previousSignature
	maxAttempts := configuredGenerationAttempts(mimoSegmentContinuityAttempts, configured...)
	return attempt < maxAttempts, signature
}

func validateMimoSegmentCandidateContinuity(
	priorContent, candidate, outlineContract string,
	segmentIndex, segmentCount int,
) error {
	return validateMimoSegmentCandidateContinuityWithProgress(
		priorContent, candidate, outlineContract, segmentIndex, segmentCount,
		mimoCompletedOutlineEventCount(priorContent, outlineContract),
	)
}

func validateMimoSegmentCandidateContinuityWithProgress(
	priorContent, candidate, outlineContract string,
	segmentIndex, segmentCount, confirmedEvents int,
) error {
	if err := validateMimoSegmentContinuity(priorContent, candidate, outlineContract); err != nil {
		return err
	}
	combined := strings.TrimSpace(priorContent + "\n\n" + candidate)
	if err := validateMimoScheduledOutlineCompletionWithFloor(
		combined, outlineContract, segmentIndex, segmentCount, confirmedEvents,
	); err != nil {
		return err
	}
	if segmentIndex == segmentCount-1 {
		return validateMimoFinalOutlineCompletionWithFloor(combined, outlineContract, confirmedEvents)
	}
	return nil
}

func buildMimoSegmentContinuityBridgeSystemPrompt() string {
	return "你是长篇小说的局部连续性编辑。只补写承接现有段末的短现场桥段，不复述、重写或输出完整候选；只输出目标语言的连续小说正文。"
}

func buildMimoSegmentContinuityBridgePrompt(candidate, feedback string) string {
	return fmt.Sprintf(`【当前候选的末尾承接】
%s

【服务端检测到的唯一事件缺口】
%s

只新增一段 120-420 字的现场正文，紧接在上述候选之后，让缺失动作及其直接结果现在实际发生。服务端列出的事件事实必须有可定位证据，但不得逐字粘贴章纲叙述；已经成立的完成动词不得改回准备、猜测、询问或否定状态。

硬边界：
1. 不要复述或改写候选，不要从事件开头重来，只从候选最后动作继续。
2. 不新增人物、地点、能力、道具、后续章纲事件、背景解释、比喻、总结或断章。
3. 描写只保留完成动作所需的阻力、选择和可见后果；不要用连续问答、成对否定或逐句短段填充。
4. 只输出准备附加到候选末尾的新增桥段，不输出标题、说明、原候选或修改后的完整段落。`,
		tailPromptRunes(strings.TrimSpace(candidate), mimoSegmentEventBridgeContextRunes),
		strings.TrimSpace(feedback))
}

func requiredMimoOutlineCompletionBySegment(outlineContract string, segmentIndex, segmentCount int) int {
	events := parseMimoChapterOutlineEvents(outlineContract)
	if len(events) == 0 || segmentIndex < 0 || segmentIndex >= segmentCount {
		return 0
	}
	allocation := mimoSegmentEventAllocation(len(events), segmentCount)
	if len(allocation) != len(events) {
		return 0
	}
	required := 0
	lastSegment := -1
	for eventIndex, count := range allocation {
		lastSegment += count
		if segmentIndex < lastSegment {
			break
		}
		required = eventIndex + 1
	}
	return required
}

func validateMimoScheduledOutlineCompletion(
	content, outlineContract string,
	segmentIndex, segmentCount int,
) error {
	return validateMimoScheduledOutlineCompletionWithFloor(
		content, outlineContract, segmentIndex, segmentCount, 0,
	)
}

func validateMimoScheduledOutlineCompletionWithFloor(
	content, outlineContract string,
	segmentIndex, segmentCount, confirmedEvents int,
) error {
	required := requiredMimoOutlineCompletionBySegment(outlineContract, segmentIndex, segmentCount)
	if required == 0 {
		return nil
	}
	completed := mimoCompletedOutlineEventCountWithFloor(content, outlineContract, confirmedEvents)
	if completed < required {
		events := parseMimoChapterOutlineEvents(outlineContract)
		diagnostic := mimoOutlineCompletionDiagnostic{}
		if completed >= 0 && completed < len(events) {
			diagnostic = diagnoseMimoEventCompletion(events, completed, content)
		}
		return &mimoScheduledOutlineError{
			Completed:              completed,
			Required:               required,
			SegmentIndex:           segmentIndex,
			SegmentCount:           segmentCount,
			EventNumber:            completed + 1,
			RequiredClauses:        splitMimoEventClauses(events[completed]),
			MissingClauses:         diagnostic.MissingClauses,
			NeedsAffirmativeResult: diagnostic.NeedsAffirmativeResult,
			AffirmativeTerms:       diagnostic.AffirmativeTerms,
		}
	}
	return nil
}

func validateMimoFinalOutlineCompletion(content, outlineContract string) error {
	return validateMimoFinalOutlineCompletionWithFloor(content, outlineContract, 0)
}

func validateMimoFinalOutlineCompletionWithFloor(
	content, outlineContract string,
	confirmedEvents int,
) error {
	events := parseMimoChapterOutlineEvents(outlineContract)
	if len(events) == 0 {
		return nil
	}
	completed := mimoCompletedOutlineEventCountWithFloor(content, outlineContract, confirmedEvents)
	if completed < len(events) {
		return fmt.Errorf("combined candidate leaves outline incomplete: completed %d of %d ordered events", completed, len(events))
	}
	return nil
}

func validateMimoSegmentContinuity(priorContent, candidate string, outlineContracts ...string) error {
	priorContent = strings.TrimSpace(priorContent)
	candidate = strings.TrimSpace(candidate)
	if priorContent == "" || candidate == "" {
		return nil
	}
	if hasMimoSegmentBoundaryTimeRegression(priorContent, candidate) ||
		hasTailTimeRegression(splitNarrativeParagraphs(priorContent+"\n\n"+candidate)) {
		return errors.New("candidate returns to an earlier time phase after the accepted narrative already advanced")
	}
	if replay := longestMimoSegmentReplay(priorContent, candidate, mimoSegmentReplayRunes); replay != "" {
		return fmt.Errorf("candidate repeats %d-rune text already accepted in an earlier segment: %q",
			utf8.RuneCountInString(replay), tailPromptRunes(replay, 96))
	}
	if len(outlineContracts) > 0 {
		if eventNumber, anchorCount, anchorRunes := mimoSemanticEventReplay(
			priorContent, candidate, outlineContracts[0],
		); eventNumber > 0 {
			return fmt.Errorf(
				"candidate semantically replays completed outline event %d (%d distinctive anchors, %d runes)",
				eventNumber, anchorCount, anchorRunes,
			)
		}
	}
	priorGrams := buildMimoContinuityNgramSet(priorContent, 8)
	candidateGrams := buildMimoContinuityNgramSet(candidate, 8)
	if len(candidateGrams) > 0 {
		shared := 0
		for gram := range candidateGrams {
			if _, ok := priorGrams[gram]; ok {
				shared++
			}
		}
		coverage := float64(shared) / float64(len(candidateGrams))
		if coverage >= mimoSegmentReplayCoverage {
			return fmt.Errorf("candidate repeats %.0f%% of its lexical sequence from earlier accepted segments", coverage*100)
		}
	}
	return nil
}

func mimoSemanticEventReplay(priorContent, candidate, outlineContract string) (int, int, int) {
	candidateHead := headMimoContinuityRunes(strings.TrimSpace(candidate), mimoSegmentSemanticCandidateHeadRunes)
	if !mimoSegmentRestartPattern.MatchString(candidateHead) {
		return 0, 0, 0
	}
	completedEvents := mimoCompletedOutlineEventCount(priorContent, outlineContract)
	if completedEvents == 0 {
		return 0, 0, 0
	}
	return mimoConfirmedOutlineEventReplay(
		priorContent, candidate, outlineContract, completedEvents,
	)
}

func mimoConfirmedOutlineEventReplay(
	priorContent, candidate, outlineContract string,
	confirmedEvents int,
) (int, int, int) {
	events := parseMimoChapterOutlineEvents(outlineContract)
	confirmedEvents = min(max(0, confirmedEvents), len(events))
	if confirmedEvents == 0 {
		return 0, 0, 0
	}
	priorTail := tailPromptRunes(strings.TrimSpace(priorContent), mimoSegmentSemanticPriorTailRunes)
	candidateHead := headMimoContinuityRunes(strings.TrimSpace(candidate), mimoSegmentSemanticCandidateHeadRunes)

	compactPrior := string(compactMimoSemanticRunes(priorTail))
	compactCandidate := string(compactMimoSemanticRunes(candidateHead))
	matchedEvent := 0
	matchedAnchorCount := 0
	matchedAnchorRunes := 0
	for eventIndex := 0; eventIndex < confirmedEvents; eventIndex++ {
		anchors := sharedDistinctiveMimoEventAnchors(events, eventIndex, compactPrior, compactCandidate)
		anchorRunes := 0
		for _, anchor := range anchors {
			anchorRunes += utf8.RuneCountInString(anchor)
		}
		if len(anchors) >= mimoSegmentReplayMinimumAnchors &&
			anchorRunes >= mimoSegmentReplayMinimumAnchorRunes {
			matchedEvent = eventIndex + 1
			matchedAnchorCount = len(anchors)
			matchedAnchorRunes = anchorRunes
		}
	}
	return matchedEvent, matchedAnchorCount, matchedAnchorRunes
}

func mimoCompletedOutlineEventCount(priorContent, outlineContract string) int {
	return mimoCompletedOutlineEventCountWithFloor(priorContent, outlineContract, 0)
}

func mimoCompletedOutlineEventCountWithFloor(
	priorContent, outlineContract string,
	confirmedEvents int,
) int {
	events := parseMimoChapterOutlineEvents(outlineContract)
	priorContent = strings.TrimSpace(priorContent)
	if len(events) == 0 {
		return 0
	}
	completed := min(max(0, confirmedEvents), len(events))
	if priorContent == "" {
		return completed
	}
	compactPrior := string(compactMimoSemanticRunes(priorContent))
	for eventIndex := completed; eventIndex < len(events); eventIndex++ {
		if !mimoEventHasStrongCompletionEvidence(events, eventIndex, priorContent, compactPrior) {
			break
		}
		completed++
	}
	return completed
}

func mimoEventHasStrongCompletionEvidence(
	events []string,
	eventIndex int,
	priorContent, compactPrior string,
) bool {
	return diagnoseMimoEventCompletionWithCompact(events, eventIndex, priorContent, compactPrior).Complete
}

func diagnoseMimoEventCompletion(
	events []string,
	eventIndex int,
	content string,
) mimoOutlineCompletionDiagnostic {
	return diagnoseMimoEventCompletionWithCompact(
		events, eventIndex, content, string(compactMimoSemanticRunes(content)),
	)
}

func diagnoseMimoEventCompletionWithCompact(
	events []string,
	eventIndex int,
	priorContent, compactPrior string,
) mimoOutlineCompletionDiagnostic {
	diagnostic := mimoOutlineCompletionDiagnostic{}
	if eventIndex < 0 || eventIndex >= len(events) {
		return diagnostic
	}
	diagnostic.AffirmativeTerms = orderedMimoImplicitActionTerms(events[eventIndex])
	anchors := distinctiveMimoEventAnchors(events, eventIndex, compactPrior)
	anchorRunes := 0
	for _, anchor := range anchors {
		anchorRunes += utf8.RuneCountInString(anchor)
	}

	clauses := splitMimoEventClauses(events[eventIndex])
	if len(clauses) == 0 {
		return diagnostic
	}
	// A compound outline can contain an attempted action before its actual
	// outcome. Only the final atomic clause may supply the event's affirmative
	// result; otherwise "A tries, B changes" is incorrectly satisfied by A's
	// attempt even when B explicitly remains unchanged.
	finalClauseAffirmativeTerms := orderedMimoImplicitActionTerms(clauses[len(clauses)-1])
	coveredClauses := 0
	totalCoveredRunes := 0
	resultRunes := 0
	semanticResultAffirmative := false
	resultAffirmativeEvidence := false
	resultEvidence := ""
	for clauseIndex, clause := range clauses {
		compactClause := string(compactMimoSemanticRunes(clause))
		clauseAnchors := make([]string, 0, len(anchors))
		for _, anchor := range anchors {
			if strings.Contains(compactClause, anchor) {
				clauseAnchors = append(clauseAnchors, anchor)
			}
		}
		coveredRunes, evidence, affirmativeEvidence := positiveMimoClauseEvidence(priorContent, clauseAnchors)
		if coveredRunes < mimoSegmentSemanticMinimumAnchorLength || !affirmativeEvidence {
			fallbackAnchors := distinctiveMimoClauseFallbackAnchors(
				events, eventIndex, clause, compactPrior,
			)
			fallbackRunes, fallbackEvidence, fallbackAffirmative := positiveMimoClauseEvidence(priorContent, fallbackAnchors)
			if strongMimoClauseFallback(fallbackAnchors, fallbackRunes) &&
				(fallbackAffirmative || !affirmativeEvidence) {
				coveredRunes = fallbackRunes
				evidence = fallbackEvidence
				affirmativeEvidence = fallbackAffirmative
			}
		}
		semanticClauseMatch := false
		if coveredRunes < mimoSegmentSemanticMinimumAnchorLength || !affirmativeEvidence {
			semanticRunes, semanticEvidence, semanticAffirmative :=
				semanticMimoClauseParaphraseEvidence(clause, events[eventIndex], priorContent)
			if semanticRunes >= mimoSegmentSemanticMinimumAnchorLength && semanticAffirmative {
				coveredRunes = semanticRunes
				evidence = semanticEvidence
				affirmativeEvidence = true
				semanticClauseMatch = true
			}
		}
		if coveredRunes >= mimoSegmentSemanticMinimumAnchorLength &&
			hasMimoAffirmativeCompletion(clause) &&
			!affirmativeEvidence {
			coveredRunes = 0
			evidence = ""
		}
		if containsAny(clause, "碑文", "刻字", "字迹", "文字") &&
			containsAny(clause, "色彩", "颜色", "色泽", "色调") &&
			containsAny(evidence,
				"没有不同", "并无不同", "毫无不同", "毫无变化", "没有变化", "并无变化",
				"颜色未变", "颜色没变", "色泽未变", "色泽没变", "与白昼相同", "与白日相同",
			) {
			coveredRunes = 0
			evidence = ""
			affirmativeEvidence = false
			semanticClauseMatch = false
		}
		if containsAny(clause, "疑心", "怀疑", "起疑", "生疑", "疑虑", "狐疑") &&
			containsAny(clause, "张扬", "声张", "压下", "压住", "藏住", "掩住", "未说", "没说", "不作声") &&
			!mimoCompletedWithheldSuspicion(priorContent) {
			coveredRunes = 0
			evidence = ""
			affirmativeEvidence = false
			semanticClauseMatch = false
		}
		if coveredRunes >= mimoSegmentSemanticMinimumAnchorLength {
			coveredClauses++
			totalCoveredRunes += coveredRunes
		} else {
			diagnostic.MissingClauses = append(diagnostic.MissingClauses, clause)
		}
		if clauseIndex == len(clauses)-1 {
			resultRunes = coveredRunes
			resultEvidence = evidence
			semanticResultAffirmative = semanticClauseMatch
			resultAffirmativeEvidence = affirmativeEvidence
		}
	}
	// Each required clause needs evidence, including intermediate outcomes.
	requiredClauses := len(clauses)
	strongAnchorCoverage := len(anchors) >= mimoSegmentCompletionMinimumAnchors &&
		anchorRunes >= mimoSegmentCompletionMinimumAnchorRunes
	if !strongAnchorCoverage {
		strongAnchorCoverage = coveredClauses >= requiredClauses &&
			totalCoveredRunes >= max(8, requiredClauses*mimoSegmentSemanticMinimumAnchorLength)
	}
	affirmativeResult := semanticResultAffirmative || resultAffirmativeEvidence
	if !affirmativeResult && resultEvidence != "" &&
		containsAny(clauses[len(clauses)-1], "疑为", "怀疑", "疑心", "猜", "认为", "觉得", "推断", "判断") {
		affirmativeResult = hasMimoCompletedEpistemicStateForClause(
			clauses[len(clauses)-1], resultEvidence,
		)
	}
	if !affirmativeResult && len(finalClauseAffirmativeTerms) > 0 && resultEvidence != "" {
		// Chinese narrative actions do not require a past-tense marker. When an
		// outline uses a concrete final verb, strong direct coverage is affirmative
		// unless that final result evidence remains in preparation, uncertainty, or
		// negation. Earlier completed clauses cannot satisfy the event's result.
		affirmativeResult = hasMimoImplicitActionCompletion(
			resultEvidence, finalClauseAffirmativeTerms, events[eventIndex],
		)
	}
	diagnostic.NeedsAffirmativeResult = resultRunes < mimoSegmentCompletionMinimumResultRunes ||
		!affirmativeResult
	diagnostic.Complete = strongAnchorCoverage &&
		coveredClauses >= requiredClauses &&
		resultRunes >= mimoSegmentCompletionMinimumResultRunes &&
		affirmativeResult
	return diagnostic
}
