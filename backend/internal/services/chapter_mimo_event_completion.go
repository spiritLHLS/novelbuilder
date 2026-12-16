package services

import (
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

var mimoNonAtomicAtmosphereClausePattern = regexp.MustCompile(
	`^(?:(?:现场|周围|四周|屋内|室内|厅内|席间|房中|房间里|空气中)的?)?` +
		`(?:氛围|气氛|场面|局面)` +
		`(?:(?:也|却|则|随之|顿时|一度|逐渐|愈发|越发|更加|明显|稍显|略显|显得|变得|开始|重新|仍然|依旧|有些|十分|格外|异常|颇为|慢慢|瞬间|骤然))*` +
		`(?:紧张|凝重|压抑|尴尬|缓和|僵硬|僵滞|沉闷|肃杀|剑拔弩张|沉寂|沉重)` +
		`(?:起来|下来|了|几分|片刻|许多)?$`,
)

var mimoCatalogAttributionPattern = regexp.MustCompile(
	`(?:(?:目录|卷宗|档案|条目|章纲|提纲|书页|纸上|记录|文档|人物小传|人物设定|角色设定|剧情简介|内容简介|梗概|摘要).{0,8}` +
		`(?:写着|记着|记载|列着|描述|提到|显示)|` +
		`(?:目录|章纲|提纲).{0,12}(?:读到|读着|看到|见到))`,
)

var mimoObservableStateActionPattern = regexp.MustCompile(`(?:隐含|关注|驱赶|试探|转让|留意)`)

var mimoConversationCessationPattern = regexp.MustCompile(
	`(?:不再|没再|未再|没有再).{0,8}(?:交谈|谈话|对话|说话|开口|说下去)`,
)

var mimoNonAtomicSceneLocatorPattern = regexp.MustCompile(
	`^(?:在|于)?(?:广场|大厅|厅堂|屋内|室内|房中|庭院|院中|街道|街口|巷口|门口|码头|车站|仓库|档案馆|议会大楼)` +
		`(?:的)?(?:角落|一角|边缘|墙边|墙根|门边|廊下|柱旁|旁边|附近|中央|中心|内|中|里|外|前|后|旁|下|上)?$`,
)

var mimoNonAtomicTemporalScenePattern = regexp.MustCompile(
	`^(?:在)?(?:夜祭|家祭|祭礼|祭仪|祭祀仪式)(?:之时|时|期间|之际|当中|中)$`,
)

// Outline generation occasionally appends a planning annotation such as
// "自生伏笔植入" after the actual scene. It is not a prose event and must not
// become a separate milestone which would pressure the model to write meta
// language into the chapter.
var mimoNonAtomicOutlineMetaClausePattern = regexp.MustCompile(
	`^(?:(?:自生|新增|新设|自动)?)?(?:伏笔|悬念)(?:植入|埋下|铺设|布置|安排)?$`,
)

func splitMimoEventClauses(event string) []string {
	parts := strings.FieldsFunc(event, func(r rune) bool {
		switch r {
		case '，', ',', '。', '；', ';', '！', '!', '？', '?':
			return true
		default:
			return false
		}
	})
	clauses := make([]string, 0, len(parts))
	for _, part := range parts {
		clause := strings.TrimSpace(part)
		if utf8.RuneCountInString(clause) < mimoSegmentSemanticMinimumAnchorLength {
			continue
		}
		if len(clauses) > 0 && mimoClauseRestatesInvoluntaryFocusFailure(clauses[len(clauses)-1], clause) {
			continue
		}
		if len(clauses) > 0 && mimoClauseIsNonAtomicAtmosphereModifier(clause) {
			continue
		}
		if mimoClauseIsNonAtomicSceneLocator(clause) {
			continue
		}
		if mimoNonAtomicTemporalScenePattern.MatchString(clause) {
			continue
		}
		if mimoNonAtomicOutlineMetaClausePattern.MatchString(clause) {
			continue
		}
		clauses = append(clauses, clause)
	}
	return clauses
}

func mimoClauseIsNonAtomicSceneLocator(clause string) bool {
	clause = strings.TrimSpace(clause)
	for _, prefix := range []string{"随后", "继而", "与此同时", "这时", "此时", "会后", "仪式后", "散场后"} {
		clause = strings.TrimSpace(strings.TrimPrefix(clause, prefix))
	}
	return mimoNonAtomicSceneLocatorPattern.MatchString(clause)
}

func mimoClauseIsNonAtomicAtmosphereModifier(clause string) bool {
	clause = strings.TrimSpace(clause)
	for _, prefix := range []string{"并且", "而且", "同时", "于是", "因而", "因此", "随后", "继而", "一时", "一时间"} {
		clause = strings.TrimSpace(strings.TrimPrefix(clause, prefix))
	}
	return mimoNonAtomicAtmosphereClausePattern.MatchString(clause)
}

func mimoClauseRestatesInvoluntaryFocusFailure(previous, clause string) bool {
	previous = string(compactMimoSemanticRunes(previous))
	clause = string(compactMimoSemanticRunes(clause))
	focusFailure := strings.Contains(clause, "无法聚焦") ||
		strings.Contains(clause, "不能聚焦") ||
		strings.Contains(clause, "难以聚焦") ||
		strings.Contains(clause, "无法对焦") ||
		strings.Contains(clause, "不能对焦")
	if !focusFailure ||
		(!strings.Contains(previous, "目光") && !strings.Contains(previous, "视线")) {
		return false
	}
	for _, involuntary := range []string{
		"自动滑开", "自行滑开", "不由滑开", "都会滑开", "总会滑开",
		"不断滑开", "反复滑开", "自动滑走", "自行滑走", "失焦",
	} {
		if strings.Contains(previous, involuntary) {
			return true
		}
	}
	return false
}

func containsMimoReminderAction(terms []string) bool {
	for _, term := range terms {
		if isMimoReminderAction(term) {
			return true
		}
	}
	return false
}

func isMimoReminderAction(term string) bool {
	switch strings.TrimSpace(term) {
	case "提醒", "叮嘱", "嘱咐", "叮咛", "告诫", "劝告", "劝诫", "警告", "告知", "通知", "告诉":
		return true
	default:
		return false
	}
}

func orderedMimoImplicitActionTerms(event string) []string {
	type actionMatch struct {
		start int
		end   int
	}
	matches := make([]actionMatch, 0, 8)
	for _, pattern := range []*regexp.Regexp{
		mimoSegmentCompletionPattern,
		mimoSegmentDestructionCompletionPattern,
		mimoSegmentImplicitActionPattern,
		mimoSegmentImplicitActionSupplementPattern,
		mimoSegmentImplicitActionStatePattern,
		mimoObservableStateActionPattern,
	} {
		for _, match := range pattern.FindAllStringIndex(event, -1) {
			matches = append(matches, actionMatch{start: match[0], end: match[1]})
		}
	}
	sort.SliceStable(matches, func(i, j int) bool {
		if matches[i].start == matches[j].start {
			return matches[i].end < matches[j].end
		}
		return matches[i].start < matches[j].start
	})
	terms := make([]string, 0, len(matches))
	for _, match := range matches {
		term := event[match.start:match.end]
		prefix := event[:match.start]
		if term == "察觉" &&
			(strings.HasSuffix(prefix, "不易") || strings.HasSuffix(prefix, "难以") ||
				strings.HasSuffix(prefix, "未被") || strings.HasSuffix(prefix, "没有被")) {
			continue
		}
		terms = append(terms, term)
	}
	return uniqueMimoStrings(terms)
}

func hasMimoImplicitActionCompletion(evidence string, actionTerms []string, event ...string) bool {
	evidence = strings.TrimSpace(evidence)
	if evidence == "" || len(actionTerms) == 0 {
		return false
	}

	// The final outline action carries the result boundary. Earlier actions may
	// already be complete while the actual result still remains planned.
	resultAction := actionTerms[len(actionTerms)-1]
	if isMimoReminderAction(resultAction) {
		speakerTerms := []string(nil)
		if len(event) > 0 {
			speakerTerms = mimoReminderSpeakerTerms(event[0])
		}
		if hasMimoCompletedReminderDirectSpeech(evidence, speakerTerms...) {
			return true
		}
		if hasMimoDirectSpeech(evidence) {
			return false
		}
	}
	evidenceTerms := mimoImplicitActionEvidenceTerms(resultAction)
	sentences := strings.FieldsFunc(evidence, func(r rune) bool {
		return strings.ContainsRune("。！？!?；;\n", r)
	})
	for _, sentence := range sentences {
		catalogAttributed := mimoCatalogAttributionPattern.MatchString(sentence)
		units := strings.FieldsFunc(sentence, func(r rune) bool {
			return strings.ContainsRune("，,：:", r)
		})
		for _, unit := range units {
			unit = strings.TrimSpace(unit)
			for _, action := range evidenceTerms {
				for searchStart := 0; searchStart < len(unit); {
					offset := strings.Index(unit[searchStart:], action)
					if offset < 0 {
						break
					}
					actionIndex := searchStart + offset
					searchStart = actionIndex + len(action)
					if resultAction == "记下" && mimoNoteActionCancelled(sentence, action) {
						continue
					}
					if catalogAttributed {
						continue
					}
					// A character imagining somebody else's action is evidence of a
					// belief, not evidence that the action happened in the scene.
					// Epistemic outline results are handled separately by
					// hasMimoCompletedEpistemicState.
					if containsMimoThoughtAttribution(unit) &&
						(resultAction != "记下" || containsAny(unit[:actionIndex],
							"心想", "想着", "想到", "想道", "思索", "默想", "猜想", "设想", "自问",
						)) {
						continue
					}
					incompleteUnit := unit
					if resultAction == "尝试" || resultAction == "试图" {
						prefix := incompleteUnit[:actionIndex]
						if mimoSegmentIncompletePattern.MatchString(prefix) {
							continue
						}
						incompleteUnit = prefix + strings.Replace(incompleteUnit[actionIndex:], resultAction, "", 1)
						actionIndex = len(prefix)
					}
					if mimoIncompleteMarkersAllowCompletedResult(incompleteUnit, actionIndex) {
						// Future language after a completed speech action describes its message,
						// not the completion state of the speech itself.
						return true
					}
				}
			}
		}
	}
	return false
}

func mimoNoteActionCancelled(sentence, action string) bool {
	actionIndex := strings.Index(sentence, action)
	if actionIndex < 0 {
		return false
	}
	tail := sentence[actionIndex+len(action):]
	return containsAny(tail,
		"忘了", "忘记", "没记住", "没有记住", "未记住", "不再记得", "抛在脑后",
	)
}

func hasMimoCompletedEpistemicState(evidence string) bool {
	evidence = strings.TrimSpace(evidence)
	if evidence == "" || mimoCatalogAttributionPattern.MatchString(evidence) {
		return false
	}
	for _, marker := range []string{
		"怀疑", "疑心", "猜想", "猜是", "认为", "觉得", "只当", "认定", "判断", "推断", "想到", "意识到", "心想",
	} {
		for searchStart := 0; searchStart < len(evidence); {
			offset := strings.Index(evidence[searchStart:], marker)
			if offset < 0 {
				break
			}
			index := searchStart + offset
			prefix := evidence[max(0, index-24):index]
			if !containsAny(prefix,
				"准备", "打算", "计划", "尚未", "还未", "仍未", "并未", "未曾", "以后", "将会", "将要",
				"未产生", "没有产生", "没产生", "未起", "没起", "不起", "不曾起",
				"也许会", "可能会", "或许会", "是否会", "正要", "就要", "差点", "险些",
				"并不", "并无", "不再", "从不", "从未", "没有", "没在", "未在", "无需", "不必",
			) {
				return true
			}
			searchStart = index + len(marker)
		}
	}
	actor := containsAny(evidence, "她", "他", "我", "心里", "心中", "脑中", "心想", "心头")
	currentInference := containsAny(evidence,
		"大概是", "多半是", "恐怕是", "应当是", "应该是", "应是", "像是", "可能是", "也许是", "或许是",
	)
	return actor && currentInference && !containsAny(evidence,
		"以后再", "将来再", "尚待", "还要等", "等到再", "准备判断", "打算判断",
		"并不是", "并非", "不可能是", "绝不是", "无须怀疑", "无需怀疑", "不必怀疑",
	)
}

func hasMimoCompletedEpistemicStateForClause(clause, evidence string) bool {
	if !hasMimoCompletedEpistemicState(evidence) {
		return false
	}
	// Resolve a named subject from the active outline, never from another book.
	subjects := mimoClauseActorAliasesBefore(clause,
		"心生", "心中", "心里", "开始", "产生", "感到", "察觉", "意识", "疑为", "怀疑", "疑心",
		"起疑", "生疑", "疑虑", "狐疑", "猜想", "猜是", "认为", "认定", "觉得", "推断", "判断",
	)
	return mimoNarrativeActorPresent(evidence, subjects)
}

func mimoCompletedEpistemicStateEvidence(clause, content string) (string, bool) {
	units, catalogAttributed := mimoClauseEvidenceUnits(content)
	for start := range units {
		for width := 1; width <= mimoSemanticEvidenceWindowMaxUnits && start+width <= len(units); width++ {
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
			window := strings.TrimSpace(strings.Join(units[start:start+width], "；"))
			if window != "" && hasMimoCompletedEpistemicStateForClause(clause, window) {
				return window, true
			}
		}
	}
	return "", false
}

func mimoIncompleteMarkersAllowCompletedResult(unit string, actionIndex int) bool {
	markers := mimoSegmentIncompletePattern.FindAllStringIndex(unit, -1)
	for _, marker := range markers {
		if marker[0] >= actionIndex {
			continue
		}
		trigger := unit[marker[0]:marker[1]]
		switch trigger {
		case "试图", "准备", "打算", "即将", "正要", "就要":
		case "尚未", "还未", "仍未", "并未", "未曾", "没有", "尚无", "仍无", "还没", "没能", "未能":
			// In natural Chinese prose the negative clause often describes what the
			// speaker avoided saying directly, before a contrastive phrase states the
			// observable result: "没有直说，却透着警惕". The contrast closes the
			// negative scope; without it the result must remain rejected.
			bridge := unit[marker[1]:actionIndex]
			if containsAny(bridge, "却", "但", "然而", "不过", "反而", "而是", "只是") {
				continue
			}
			return false
		default:
			return false
		}
		bridge := unit[marker[1]:actionIndex]
		if !strings.Contains(bridge, "时") &&
			!strings.Contains(bridge, "之际") &&
			!strings.Contains(bridge, "过程中") &&
			!strings.Contains(bridge, "却") &&
			!strings.Contains(bridge, "但") &&
			!strings.Contains(bridge, "反而") &&
			!strings.Contains(bridge, "突然") {
			return false
		}
	}
	return true
}

func hasMimoCompletedReminderDirectSpeech(evidence string, speakerTerms ...string) bool {
	for _, quotes := range [][2]string{{"“", "”"}, {"‘", "’"}, {"「", "」"}, {"『", "』"}, {"\"", "\""}} {
		for searchStart := 0; searchStart < len(evidence); {
			openOffset := strings.Index(evidence[searchStart:], quotes[0])
			if openOffset < 0 {
				break
			}
			open := searchStart + openOffset
			messageStart := open + len(quotes[0])
			closeOffset := strings.Index(evidence[messageStart:], quotes[1])
			if closeOffset < 0 {
				break
			}
			close := messageStart + closeOffset
			searchStart = close + len(quotes[1])

			message := strings.TrimSpace(evidence[messageStart:close])
			before := strings.TrimSpace(evidence[:open])
			after := strings.TrimSpace(evidence[searchStart:])
			if utf8.RuneCountInString(message) < mimoSegmentCompletionMinimumResultRunes ||
				(before == "" && after == "") {
				continue
			}
			nearBefore := mimoSubstringAfterLastDelimiter(
				strings.TrimRight(before, "；;\n "), []string{"；", ";", "\n"},
			)
			nearAfter := mimoSubstringBeforeFirstDelimiter(
				strings.TrimLeft(after, "；;\n "), []string{"；", ";", "\n"},
			)
			if mimoSegmentIncompletePattern.MatchString(nearBefore) ||
				mimoSegmentIncompletePattern.MatchString(nearAfter) ||
				containsMimoThoughtAttribution(nearBefore) ||
				containsMimoThoughtAttribution(nearAfter) {
				continue
			}
			if len(speakerTerms) > 0 && !mimoDirectSpeechMatchesSpeaker(before, after, speakerTerms) {
				continue
			}
			return true
		}
	}
	return false
}

func hasMimoDirectSpeech(content string) bool {
	for _, quotes := range [][2]string{{"“", "”"}, {"「", "」"}, {"『", "』"}, {"\"", "\""}} {
		open := strings.Index(content, quotes[0])
		if open >= 0 && strings.Contains(content[open+len(quotes[0]):], quotes[1]) {
			return true
		}
	}
	return false
}

func mimoDirectSpeechMatchesSpeaker(before, after string, speakerTerms []string) bool {
	before = strings.TrimSpace(strings.TrimRight(before, "；;\n "))
	after = strings.TrimSpace(strings.TrimLeft(after, "；;\n "))
	nearestBefore := mimoSubstringAfterLastDelimiter(before, []string{"；", ";", "\n"})
	nearestAfter := mimoSubstringBeforeFirstDelimiter(after, []string{"；", ";", "\n"})
	nearest := strings.TrimSpace(nearestBefore + " " + nearestAfter)
	for _, term := range speakerTerms {
		if term != "" && strings.Contains(nearest, term) {
			return true
		}
	}
	if !hasMimoSpeechAttributionMarker(nearestBefore) {
		for _, term := range speakerTerms {
			if term != "" && strings.Contains(before, term) {
				return true
			}
		}
	}
	if strings.ContainsAny(nearestBefore, "他她") {
		for _, term := range speakerTerms {
			if term != "" && strings.Contains(before, term) {
				return true
			}
		}
	}
	return false
}

func hasMimoSpeechAttributionMarker(content string) bool {
	for _, marker := range []string{
		"提醒", "告知", "告诉", "通知", "警告", "叮嘱", "嘱咐", "叮咛", "告诫", "劝告", "劝诫",
		"开口", "说道", "说", "道",
	} {
		if strings.Contains(content, marker) {
			return true
		}
	}
	return false
}

func mimoReminderSpeakerTerms(event string) []string {
	reminder := -1
	for _, action := range []string{"提醒", "叮嘱", "嘱咐", "叮咛", "告诫", "劝告", "劝诫", "警告", "告知", "通知", "告诉"} {
		if index := strings.Index(event, action); index >= 0 && (reminder < 0 || index < reminder) {
			reminder = index
		}
	}
	if reminder < 0 {
		return nil
	}
	beforeReminder := strings.TrimSpace(strings.TrimRight(event[:reminder], "，,；;。.!！？? "))
	prefix := ""
	for cursor := beforeReminder; cursor != ""; {
		lastDelimiter := strings.LastIndexAny(cursor, "，,；;。.!！？?\n")
		candidate := cursor
		if lastDelimiter >= 0 {
			_, delimiterSize := utf8.DecodeRuneInString(cursor[lastDelimiter:])
			candidate = cursor[lastDelimiter+delimiterSize:]
		}
		candidate = strings.TrimSpace(candidate)
		for {
			previous := candidate
			for _, modifier := range []string{
				"与此同时", "此时", "这时", "随后", "然后", "同时", "于是", "忽然", "突然",
				"仅仅", "仅", "只是", "只得", "只", "却", "便", "仍", "还", "又", "并", "再", "遂",
			} {
				candidate = strings.TrimSpace(strings.TrimPrefix(candidate, modifier))
			}
			if candidate == previous {
				break
			}
		}
		if candidate != "" {
			prefix = candidate
			break
		}
		if lastDelimiter < 0 {
			break
		}
		cursor = strings.TrimSpace(strings.TrimRight(cursor[:lastDelimiter], "，,；;。.!！？? "))
	}
	for _, temporal := range []string{"与此同时", "此时", "这时", "随后", "然后", "同时", "于是", "忽然", "突然"} {
		prefix = strings.TrimPrefix(prefix, temporal)
	}
	cut := len(prefix)
	for _, boundary := range []string{
		"从", "在", "向", "对", "给", "现身", "出现", "走出", "出来", "开口", "低声", "轻声",
		"避而不谈", "避谈", "回避", "不谈", "未谈", "没有谈",
	} {
		if index := strings.Index(prefix, boundary); index > 0 && index < cut {
			cut = index
		}
	}
	speaker := strings.TrimSpace(strings.TrimSuffix(prefix[:cut], "并"))
	if speaker == "" {
		return nil
	}
	terms := []string{speaker}
	if index := strings.Index(speaker, "·"); index > 0 {
		terms = append(terms, speaker[:index])
	}
	return terms
}

func mimoSubstringAfterLastDelimiter(content string, delimiters []string) string {
	start := 0
	for _, delimiter := range delimiters {
		if index := strings.LastIndex(content, delimiter); index >= 0 {
			start = max(start, index+len(delimiter))
		}
	}
	return content[start:]
}

func mimoSubstringBeforeFirstDelimiter(content string, delimiters []string) string {
	end := len(content)
	for _, delimiter := range delimiters {
		if index := strings.Index(content, delimiter); index >= 0 {
			end = min(end, index)
		}
	}
	return content[:end]
}

func containsMimoThoughtAttribution(content string) bool {
	for _, marker := range []string{
		"心想", "想着", "想到", "想道", "思索", "默想", "猜想", "设想", "脑中", "心里", "心中", "自问",
	} {
		if strings.Contains(content, marker) {
			return true
		}
	}
	return false
}

func mimoImplicitActionEvidenceTerms(action string) []string {
	if isMimoReminderAction(action) {
		// A bare "道" also appears in ordinary nouns such as "矿道" and cannot be
		// treated as a completed speech action without quotation attribution.
		return []string{"提醒", "告知", "告诉", "通知", "警告", "叮嘱", "嘱咐", "叮咛", "告诫", "劝告", "劝诫", "开口", "说道", "说"}
	}
	aliases := map[string][]string{
		"藏入": {"藏入", "藏进", "藏到", "藏好", "收进", "塞进"},
		"现身": {"现身", "出现", "走出", "出来"},
		"邀请": {"邀请", "邀约", "约见", "约来", "约上", "约到", "约他们", "约几人", "请来", "叫来", "唤来", "召来", "传信", "递信", "送信", "通知", "告知"},
		"邀约": {"邀约", "邀请", "约见", "约来", "约上", "约到", "约他们", "约几人", "请来", "叫来", "唤来", "召来", "传信", "递信", "送信", "通知", "告知"},
		"约见": {"约见", "邀请", "邀约", "约来", "约上", "约到", "约他们", "约几人", "请来", "叫来", "唤来", "召来", "传信", "递信", "送信", "通知", "告知"},
		"约集": {"约集", "邀请", "邀约", "约见", "约来", "约上", "约到", "约他们", "约几人", "请来", "叫来", "唤来", "召来", "传信", "递信", "送信", "通知", "告知"},
		"召集": {"召集", "邀请", "邀约", "约来", "约上", "约到", "叫来", "唤来", "召来", "传信", "递信", "送信", "通知", "告知"},
		"记下": {"记下", "记住", "默记", "记牢", "记在心里", "留在心里", "放在心上", "收进记忆"},
		"交谈": {"交谈", "谈话", "聊了", "说了", "说上", "对话"},
		"结束": {"结束", "中断", "停止", "截断", "打住", "收住", "止住", "住口", "闭口", "戛然而止", "不再交谈", "不再说"},
		"施展": {"施展", "施放", "发动", "展开", "举行", "主持", "执行", "完成"},
		"驱赶": {"驱赶", "赶走", "赶开", "斥退", "喝退", "轰走", "撵走", "拦开"},
		"试探": {"试探", "探问", "打探", "套话", "旁敲侧击", "绕着问", "话里探"},
		"转让": {"转让", "递给", "交给", "让给", "塞给", "推给", "送给", "递出", "放进"},
		"留意": {"留意", "记住", "记下", "提醒", "叮嘱", "只限", "仅限", "天亮前", "今夜归还"},
		"提及": {"提及", "提到", "提了", "说起", "谈起", "说漏", "透露", "带出"},
		"隐含": {"隐含", "暗含", "带着", "藏着", "透着", "透出", "流露", "显露"},
		"关注": {"关注", "在意", "留意", "警惕", "顾忌", "忌惮", "重视", "提到", "提及", "问起", "追问"},
		"脱身": {"脱身", "离开", "放行", "让她过去", "让其过去", "准她离开", "放她走", "不再拦"},
		"放行": {"放行", "让她过去", "让其过去", "准她离开", "放她走", "不再拦"},
	}
	if values := aliases[action]; len(values) > 0 {
		return values
	}
	return []string{action}
}

func mimoCompletedConversationEndingEvidence(evidence string) bool {
	evidence = strings.TrimSpace(evidence)
	if evidence == "" || mimoCatalogAttributionPattern.MatchString(evidence) ||
		containsMimoThoughtAttribution(evidence) ||
		!containsAny(evidence,
			"对话", "交谈", "谈话", "话头", "话音", "话锋", "那句话", "半句话",
			"话说", "说到", "谈到", "说下去", "再说", "开口", "住口", "闭口",
		) {
		return false
	}
	if match := mimoConversationCessationPattern.FindStringIndex(evidence); match != nil {
		prefix := evidence[max(0, match[0]-24):match[0]]
		result := evidence[match[0]:match[1]]
		if !containsAny(prefix,
			"准备", "打算", "计划", "想着", "想到", "心想", "希望", "决定以后", "稍后", "等会", "待会",
		) && !containsAny(result, "准备", "打算", "计划") {
			return true
		}
	}
	return mimoAnySemanticResultCompleted(evidence,
		"结束", "中断", "停止", "截断", "打住", "收住", "止住", "住口", "闭口",
		"戛然而止", "咽回", "不再交谈", "不再说", "停下",
	)
}
