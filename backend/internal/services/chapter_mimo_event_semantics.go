package services

import (
	"strings"
	"unicode/utf8"
)

func mimoCompletedGroupUnawarenessEvidence(window string) bool {
	if containsAny(window,
		"可能", "也许", "或许", "大概", "似乎", "仿佛", "猜测", "猜想", "觉得", "以为",
		"是否", "能否", "如果", "若是", "准备", "打算", "计划", "将要", "将会", "即将", "正要", "就要",
		"尚未开始", "还未开始", "仍未开始", "仪式未开始", "仪式尚未", "祭礼未开始", "家祭未开始",
	) {
		return false
	}
	groupVisible := containsAny(window,
		"众人", "族人", "亲族", "亲属", "在场人", "旁人", "其他人", "宾客", "席间", "厅里",
		"无人", "没人", "没有人", "个个", "所有人", "他们",
	)
	if !groupVisible {
		return false
	}
	directUnawareness := containsAny(window,
		"未觉异常", "未觉异样", "未察觉", "没察觉", "没有察觉", "未发现", "没发现", "没有发现",
		"未注意", "没注意", "没有注意", "无人察觉", "无人发现", "无人注意", "没人察觉", "没人发现",
		"没有人察觉", "没有人发现", "不以为意", "浑然未觉", "毫无所觉",
	)
	normalContinuation := containsAny(window,
		"照常", "照旧", "照例", "依旧", "仍旧", "继续", "接着", "如常", "若无其事", "按顺序",
	) && containsAny(window,
		"俯首", "跪着", "跪下", "应和", "跟诵", "诵读", "唱名", "行礼", "祷词", "祷文", "仪式", "祭礼", "家祭",
	)
	noObservableReaction := containsAny(window,
		"无人抬头", "没人抬头", "没有人抬头", "无人停下", "没人停下", "没有人停下",
		"无人打断", "没人打断", "没有人打断", "无人追问", "没人追问", "没有人追问",
	)
	return directUnawareness || normalContinuation || noObservableReaction
}

func mimoCompletedFamilyVisibleFear(window string) bool {
	if containsMimoThoughtAttribution(window) || containsAny(window,
		"也许", "或许", "可能", "大概会", "恐怕会", "猜测", "猜想", "是否",
		"如果", "若是", "准备", "打算", "计划", "将要", "将会", "以后",
		"并不惶恐", "并未惶恐", "没有惶恐", "毫不惶恐", "不再惶恐",
		"并不害怕", "并未害怕", "没有害怕", "毫不害怕", "并不恐惧", "毫不恐惧",
		"神色如常", "神情如常", "面色如常", "镇定自若", "恢复镇定", "恢复平静",
	) {
		return false
	}
	family := containsAny(window,
		"家人", "家里人", "亲族", "亲属", "父亲", "母亲", "双亲", "长辈",
		"兄弟", "姐妹", "弟弟", "妹妹", "众人", "他们", "两人",
	)
	pressureTrigger := containsAny(window,
		"誓言", "誓词", "誓书", "手书", "手写", "亲笔", "落笔", "签写",
		"密使", "审查官", "问询", "盘问", "审查", "要求", "命令",
	)
	if !family || !pressureTrigger {
		return false
	}
	directFear := containsAny(window,
		"惶恐", "惊恐", "恐惧", "畏惧", "害怕", "慌乱", "慌了神", "发慌", "不安",
		"面露惧色", "眼含惧色", "眼里有惧", "神色发紧", "神情发紧",
	)
	visibleReaction := containsAny(window,
		"脸色发白", "面色发白", "脸色煞白", "面色煞白", "嘴唇发白",
		"手指发抖", "双手发抖", "手在发抖", "手腕发颤", "指尖发颤", "肩膀发颤", "身体发颤",
		"攥紧衣角", "捏紧衣角", "不敢抬头", "避开密使", "往后退", "缩到一起", "屏住呼吸",
	)
	return directFear || visibleReaction
}

func mimoCompletedGroupIgnoringAppealEvidence(window string) bool {
	if containsAny(window,
		"可能", "也许", "或许", "大概", "似乎", "仿佛", "猜测", "猜想", "觉得", "以为",
		"是否", "能否", "如果", "若是", "准备", "打算", "计划", "将要", "将会", "即将", "正要", "就要",
	) {
		return false
	}
	groupVisible := containsAny(window,
		"无人", "没人", "没有人", "众人", "旁人", "行人", "人群", "路人", "他们",
	)
	appealVisible := containsAny(window,
		"老人", "老者", "老妇", "老汉", "问", "询问", "追问", "发问", "念叨", "呼喊", "求助",
	)
	if !groupVisible || !appealVisible {
		return false
	}
	directIgnoring := containsAny(window,
		"无人理会", "没人理会", "没有人理会", "无人回应", "没人回应", "没有人回应",
		"无人回答", "没人回答", "没有人回答", "无人搭理", "没人搭理", "没有人搭理",
		"无人停步", "没人停步", "没有人停步", "无人停下", "没人停下", "没有人停下",
	)
	visibleBypass := containsAny(window,
		"绕开", "避开", "从旁走过", "继续赶路", "脚步不停", "各自走开", "径直走过", "擦身而过",
	)
	return directIgnoring || visibleBypass
}

func mimoCompletedMutualProbeEvidence(window string) bool {
	if containsMimoThoughtAttribution(window) || containsAny(window,
		"单方面", "独自猜测", "没有试探", "并未试探", "未曾试探", "只是告知", "只是说明",
	) {
		return false
	}
	mutual := containsAny(window,
		"彼此", "互相", "双方", "两人", "二人", "你来我往", "来回",
	)
	speech := containsAny(window,
		"话", "交谈", "谈话", "问", "答", "口风", "措辞", "言辞", "对话",
	)
	if !mutual || !speech {
		return false
	}
	return mimoAnySemanticResultCompleted(window,
		"试探", "探问", "打探", "套话", "旁敲侧击", "绕着", "兜圈", "打转", "话里探",
	)
}

func mimoCompletedWithheldSuspicion(window string) bool {
	if mimoCatalogAttributionPattern.MatchString(window) || containsAny(window,
		"准备", "打算", "计划", "将要", "将会", "以后再", "稍后再", "届时再",
		"并不怀疑", "不再怀疑", "未产生疑心", "没有产生疑心", "没产生疑心",
		"没有疑心", "毫无疑心", "打消疑心", "打消疑虑", "不觉有异",
		"当众说出", "当场说出", "公开说出", "说出了疑心", "说出疑问", "高声质问", "立刻声张", "已经声张",
	) {
		return false
	}
	suspicion := containsAny(window,
		"疑心", "怀疑", "起疑", "起了疑", "生疑", "生了疑", "疑虑", "狐疑", "觉得不对", "觉出不对", "感到不对劲",
	)
	withheld := containsAny(window,
		"未敢张扬", "没敢张扬", "不敢张扬", "未敢声张", "没敢声张", "不敢声张",
		"未声张", "没声张", "没有声张", "压下疑问", "压住疑问", "压下疑虑", "压住疑虑",
		"把话咽回", "将话咽回", "把问题咽回", "将问题咽回", "咽回了话", "吞回了话", "咽了回去", "吞了回去", "没有说出口", "没说出口",
		"不作声", "没有开口", "没开口", "一声未提", "只字未提", "闭口不提",
		"藏住疑心", "藏住疑虑", "掩住疑心", "掩住疑虑", "装作无事", "若无其事",
	)
	return suspicion && withheld
}

func mimoSemanticResultCompleted(window string, resultTerms ...string) bool {
	for _, term := range resultTerms {
		for searchStart := 0; searchStart < len(window); {
			offset := strings.Index(window[searchStart:], term)
			if offset < 0 {
				break
			}
			resultIndex := searchStart + offset
			if mimoSemanticResultAtLocalClauseCompleted(window, resultIndex) {
				return true
			}
			searchStart = resultIndex + len(term)
		}
	}
	return false
}

func mimoAnySemanticResultCompleted(window string, resultTerms ...string) bool {
	return mimoSemanticResultCompleted(window, resultTerms...)
}

func mimoSemanticResultAtLocalClauseCompleted(window string, resultIndex int) bool {
	if resultIndex < 0 || resultIndex >= len(window) {
		return false
	}
	start := 0
	if delimiterIndex := strings.LastIndexAny(window[:resultIndex], "，,。！？!?；;\n"); delimiterIndex >= 0 {
		_, delimiterSize := utf8.DecodeRuneInString(window[delimiterIndex:])
		start = delimiterIndex + delimiterSize
	}
	end := len(window)
	if delimiterOffset := strings.IndexAny(window[resultIndex:], "，,。！？!?；;\n"); delimiterOffset >= 0 {
		end = resultIndex + delimiterOffset
	}
	clause := strings.TrimSpace(window[start:end])
	return clause != "" && mimoIncompleteMarkersAllowCompletedResult(clause, resultIndex-start)
}

func distinctiveMimoClauseFallbackAnchors(
	events []string,
	eventIndex int,
	clause, compactContent string,
) []string {
	if eventIndex < 0 || eventIndex >= len(events) || compactContent == "" {
		return nil
	}
	clauseRunes := compactMimoSemanticRunes(clause)
	if len(clauseRunes) < 2 {
		return nil
	}
	otherEvents := make([]string, 0, len(events)-1)
	for index, event := range events {
		if index != eventIndex {
			otherEvents = append(otherEvents, string(compactMimoSemanticRunes(event)))
		}
	}

	anchors := make([]string, 0, 8)
	for start := 0; start+2 <= len(clauseRunes); {
		best := ""
		for length := min(6, len(clauseRunes)-start); length >= 2; length-- {
			anchor := string(clauseRunes[start : start+length])
			if !strings.Contains(compactContent, anchor) {
				continue
			}
			distinctive := true
			for _, other := range otherEvents {
				if strings.Contains(other, anchor) {
					distinctive = false
					break
				}
			}
			if distinctive {
				best = anchor
				break
			}
		}
		if best == "" {
			start++
			continue
		}
		anchors = append(anchors, best)
		start += utf8.RuneCountInString(best)
	}
	return anchors
}

func strongMimoClauseFallback(anchors []string, coveredRunes int) bool {
	if coveredRunes < 4 || len(anchors) == 0 {
		return false
	}
	if len(anchors) >= 2 {
		return true
	}
	return utf8.RuneCountInString(anchors[0]) >= 6
}

func uniqueMimoStrings(values []string) []string {
	result := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	return result
}

func positiveMimoClauseEvidence(content string, anchors []string) (int, string, bool) {
	if strings.TrimSpace(content) == "" || len(anchors) == 0 {
		return 0, "", false
	}
	units, catalogAttributed := mimoClauseEvidenceUnits(content)
	bestRunes := 0
	bestEvidence := ""
	bestAffirmative := false
	bestAttributedSpeech := false
	for start := range units {
		// A natural prose sentence may establish the source object first and put
		// the resulting discovery a few beats later. Keep the window to four
		// adjacent units: enough for one compact scene, but too small to borrow
		// setup from a remote paragraph or another event.
		for width := 1; width <= 4 && start+width <= len(units); width++ {
			attributed := false
			for _, value := range catalogAttributed[start : start+width] {
				if value {
					attributed = true
					break
				}
			}
			if attributed {
				continue
			}
			window := make([]string, 0, width)
			for _, unit := range units[start : start+width] {
				if unit = strings.TrimSpace(unit); unit != "" {
					window = append(window, unit)
				}
			}
			evidence := strings.Join(window, "；")
			if evidence == "" {
				continue
			}
			compactEvidence := string(compactMimoSemanticRunes(evidence))
			coveredRunes := 0
			for _, anchor := range anchors {
				if strings.Contains(compactEvidence, anchor) {
					coveredRunes += utf8.RuneCountInString(anchor)
				}
			}
			affirmative := false
			unitAnchorRunes := make([]int, len(window))
			for unitIndex, unit := range window {
				compactUnit := string(compactMimoSemanticRunes(unit))
				unitCoveredRunes := 0
				for _, anchor := range anchors {
					if strings.Contains(compactUnit, anchor) {
						unitCoveredRunes += utf8.RuneCountInString(anchor)
					}
				}
				unitAnchorRunes[unitIndex] = unitCoveredRunes
				if unitCoveredRunes >= 2 &&
					hasMimoAffirmativeCompletion(unit) &&
					!mimoSegmentIncompletePattern.MatchString(unit) {
					affirmative = true
					break
				}
			}
			if !affirmative {
				for unitIndex, unitCoveredRunes := range unitAnchorRunes {
					if unitCoveredRunes < 2 {
						continue
					}
					for _, neighbor := range []int{unitIndex - 1, unitIndex + 1} {
						if neighbor < 0 || neighbor >= len(window) || unitAnchorRunes[neighbor] > 0 {
							continue
						}
						continuation := window[neighbor]
						if utf8.RuneCountInString(continuation) <= 32 &&
							mimoSegmentPronounCompletionPattern.MatchString(continuation) &&
							hasMimoAffirmativeCompletion(continuation) &&
							!mimoSegmentIncompletePattern.MatchString(continuation) {
							affirmative = true
							break
						}
					}
					if affirmative {
						break
					}
				}
			}
			attributedSpeech := hasMimoCompletedReminderDirectSpeech(evidence)
			if affirmative && !bestAffirmative ||
				affirmative == bestAffirmative && coveredRunes > bestRunes ||
				affirmative == bestAffirmative && coveredRunes == bestRunes &&
					attributedSpeech && !bestAttributedSpeech {
				bestRunes = coveredRunes
				bestEvidence = evidence
				bestAffirmative = affirmative
				bestAttributedSpeech = attributedSpeech
			}
		}
	}
	return bestRunes, bestEvidence, bestAffirmative
}

func mimoClauseEvidenceUnits(content string) ([]string, []bool) {
	units := make([]string, 0, 16)
	catalogAttributed := make([]bool, 0, 16)
	for _, sentence := range strings.FieldsFunc(content, func(r rune) bool {
		return strings.ContainsRune("。！？!?；;\n", r)
	}) {
		attributed := mimoCatalogAttributionPattern.MatchString(sentence)
		for _, unit := range strings.FieldsFunc(sentence, func(r rune) bool {
			return strings.ContainsRune("，,：:", r)
		}) {
			if unit = strings.TrimSpace(unit); unit != "" {
				units = append(units, unit)
				catalogAttributed = append(catalogAttributed, attributed)
			}
		}
	}
	return units, catalogAttributed
}

func sharedDistinctiveMimoEventAnchors(
	events []string,
	eventIndex int,
	compactPrior, compactCandidate string,
) []string {
	return distinctiveMimoEventAnchors(events, eventIndex, compactPrior, compactCandidate)
}

func distinctiveMimoEventAnchors(
	events []string,
	eventIndex int,
	compactContents ...string,
) []string {
	if eventIndex < 0 || eventIndex >= len(events) || len(compactContents) == 0 {
		return nil
	}
	for _, content := range compactContents {
		if content == "" {
			return nil
		}
	}
	eventRunes := compactMimoSemanticRunes(events[eventIndex])
	if len(eventRunes) < 2 {
		return nil
	}
	otherEvents := make([]string, 0, len(events)-1)
	for index, event := range events {
		if index != eventIndex {
			otherEvents = append(otherEvents, string(compactMimoSemanticRunes(event)))
		}
	}

	anchors := make([]string, 0, 8)
	for start := 0; start+mimoSegmentSemanticMinimumAnchorLength <= len(eventRunes); {
		best := ""
		maxLength := min(8, len(eventRunes)-start)
		for length := maxLength; length >= mimoSegmentSemanticMinimumAnchorLength; length-- {
			anchor := string(eventRunes[start : start+length])
			appearsEverywhere := true
			for _, content := range compactContents {
				if !strings.Contains(content, anchor) {
					appearsEverywhere = false
					break
				}
			}
			if !appearsEverywhere {
				continue
			}
			distinctive := true
			for _, other := range otherEvents {
				if strings.Contains(other, anchor) {
					distinctive = false
					break
				}
			}
			if distinctive {
				best = anchor
				break
			}
		}
		if best == "" {
			start++
			continue
		}
		anchors = append(anchors, best)
		start += utf8.RuneCountInString(best)
	}
	return anchors
}

// For prose without a structured outline, non-final overgeneration is an
// untrusted continuation. Keep the longest complete narrative prefix inside the
// target and discard the remainder so it cannot introduce a premature event or
// alternate ending. Event-isolated generation does not call this helper: its
// whole current-event scene is compressed with the server milestone preserved.
// The final segment is handled elsewhere because its ending must not be dropped.
