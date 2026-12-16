package services

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

const (
	chapterShortMemoryWindow       = 8
	volumeMemoryCheckpointInterval = 10
	volumeMemoryRecentWindow       = 8
	previousChapterTailParagraphs  = 2
	previousChapterTailScanWindow  = 6
	previousChapterTailMaxRunes    = 700
)

type chapterMemoryFacts struct {
	Events         string
	CharacterState string
	Unresolved     string
	TerminalState  string
}

type chapterMemoryCheckpoint struct {
	ChapterNum int
	Summary    string
}

var (
	legacyVolumeChapterMarkerPattern  = regexp.MustCompile(`(?m)(?:^|[；;\n])\s*第(\d+)章[：:]`)
	derivedMemoryAbstractStatePattern = regexp.MustCompile(
		`(?:动作|情绪|关系)[^。！？；;\n]{0,20}(?:收紧|收缩|收敛|克制|紧张|紧绷|谨慎|压抑|默契|防守)`,
	)
)

var chapterMemoryTemplateTerms = []string{
	"个人档案", "个人记录", "个人底线", "动作收紧", "动作收缩", "动作收敛",
	"归录", "归档", "流程", "端口", "底色", "斑印", "斑圈",
	"节点", "链路", "压缩", "收束", "结构", "接口", "闭环",
	"防线", "模板句", "技术性回避",
}

var chapterMemoryMetaPhrases = []string{
	"断章", "下一章", "下章", "后续承接", "语言承接", "文风承接",
	"铺垫", "等待下一次", "未来推动", "后续剧情", "后续展开",
}

var previousChapterTailMetaPhrases = []string{
	"完成伏笔回收", "伏笔已经回收", "本章回收", "为下一章", "引出下一章",
	"故事还在继续", "新的篇章", "命运的齿轮", "这只是开始",
}

func parseChapterMemoryFacts(summary string) chapterMemoryFacts {
	var facts chapterMemoryFacts
	current := ""
	recognized := false
	for _, rawLine := range strings.Split(strings.TrimSpace(summary), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		plain := strings.Trim(strings.TrimSpace(line), "#*_` ")
		plain = trimChapterMemoryListPrefix(plain)
		field, value, ok := chapterMemoryHeading(plain)
		if ok {
			recognized = true
			current = field
			appendChapterMemoryFact(&facts, current, value)
			continue
		}
		if current != "" {
			appendChapterMemoryFact(&facts, current, plain)
		}
	}
	if recognized {
		return facts
	}
	facts.Events = strings.TrimSpace(summary)
	return facts
}

func trimChapterMemoryListPrefix(value string) string {
	value = strings.TrimSpace(value)
	for index, r := range value {
		if r < '0' || r > '9' {
			if index > 0 {
				rest := strings.TrimLeft(value[index:], ".、．):： ")
				if rest != value[index:] {
					return rest
				}
			}
			break
		}
	}
	return value
}

func chapterMemoryHeading(value string) (field, content string, ok bool) {
	value = strings.TrimSpace(value)
	for _, candidate := range []struct {
		field  string
		labels []string
	}{
		{field: "events", labels: []string{"核心剧情", "关键事件", "剧情事件", "事件"}},
		{field: "character", labels: []string{"角色状态", "人物状态", "状态变化"}},
		{field: "unresolved", labels: []string{"悬念/伏笔", "悬念与伏笔", "未决线索", "未解线索", "伏笔"}},
		{field: "terminal", labels: []string{"章末状态", "结尾状态", "结尾方式", "终局状态"}},
		{field: "ignore", labels: []string{"语言承接", "文风承接", "写法承接", "叙事承接"}},
	} {
		for _, label := range candidate.labels {
			if value == label {
				return candidate.field, "", true
			}
			bracketed := "【" + label + "】"
			if strings.HasPrefix(value, bracketed) {
				return candidate.field, strings.TrimSpace(strings.TrimPrefix(value, bracketed)), true
			}
			for _, separator := range []string{"：", ":"} {
				prefix := label + separator
				if strings.HasPrefix(value, prefix) {
					return candidate.field, strings.TrimSpace(strings.TrimPrefix(value, prefix)), true
				}
			}
		}
	}
	return "", "", false
}

func appendChapterMemoryFact(facts *chapterMemoryFacts, field, value string) {
	value = strings.TrimSpace(value)
	if value == "" || field == "ignore" {
		return
	}
	appendValue := func(dst *string) {
		if *dst == "" {
			*dst = value
			return
		}
		*dst += " " + value
	}
	switch field {
	case "events":
		appendValue(&facts.Events)
	case "character":
		appendValue(&facts.CharacterState)
	case "unresolved":
		appendValue(&facts.Unresolved)
	case "terminal":
		appendValue(&facts.TerminalState)
	}
}

func canonicalChapterMemorySummary(summary string) string {
	if !hasChapterMemoryHeadings(summary) {
		return boundedSummaryText(strings.TrimSpace(summary), 780)
	}
	facts := parseChapterMemoryFacts(summary)
	parts := make([]string, 0, 4)
	appendPart := func(label, value string, limit int) {
		if value = boundedSummaryText(strings.TrimSpace(value), limit); value != "" {
			parts = append(parts, label+value)
		}
	}
	appendPart("【事件】", facts.Events, 300)
	appendPart("【角色状态】", facts.CharacterState, 220)
	appendPart("【未决线索】", facts.Unresolved, 220)
	appendPart("【章末状态】", facts.TerminalState, 180)
	return strings.Join(parts, "\n")
}

func hasChapterMemoryHeadings(summary string) bool {
	for _, rawLine := range strings.Split(strings.TrimSpace(summary), "\n") {
		plain := strings.Trim(strings.TrimSpace(rawLine), "#*_` ")
		plain = trimChapterMemoryListPrefix(plain)
		if _, _, ok := chapterMemoryHeading(plain); ok {
			return true
		}
	}
	return false
}

func compactChapterSummaryForPrompt(summary string, blockedTermSets ...[]string) string {
	blockedTerms := firstChapterMemoryBlockedTermSet(blockedTermSets)
	if !hasChapterMemoryHeadings(summary) {
		return boundedSummaryText(sanitizeChapterMemoryFactForPrompt(summary, blockedTerms), 340)
	}
	facts := parseChapterMemoryFacts(summary)
	parts := make([]string, 0, 4)
	appendPart := func(label, value string, limit int) {
		value = sanitizeChapterMemoryFactForPrompt(value, blockedTerms)
		if value = boundedSummaryText(strings.TrimSpace(value), limit); value != "" {
			parts = append(parts, label+value)
		}
	}
	appendPart("【事件】", facts.Events, 120)
	appendPart("【角色状态】", facts.CharacterState, 90)
	appendPart("【未决线索】", facts.Unresolved, 90)
	appendPart("【章末状态】", facts.TerminalState, 60)
	return strings.Join(parts, "\n")
}

func compactChapterStateForPrompt(summary string, blockedTermSets ...[]string) string {
	if !hasChapterMemoryHeadings(summary) {
		return ""
	}
	blockedTerms := firstChapterMemoryBlockedTermSet(blockedTermSets)
	facts := parseChapterMemoryFacts(summary)
	parts := make([]string, 0, 3)
	appendPart := func(label, value string, limit int) {
		value = sanitizeChapterMemoryFactForPrompt(value, blockedTerms)
		if value == "" {
			return
		}
		parts = append(parts, label+boundedSummaryText(value, limit))
	}
	appendPart("【角色状态】", facts.CharacterState, 90)
	appendPart("【未决线索】", facts.Unresolved, 90)
	appendPart("【章末状态】", facts.TerminalState, 70)
	return strings.Join(parts, "\n")
}

func firstChapterMemoryBlockedTermSet(termSets [][]string) []string {
	if len(termSets) == 0 {
		return nil
	}
	return termSets[0]
}

func sanitizeChapterMemoryFactForPrompt(value string, blockedTerms []string) string {
	clean := make([]string, 0, 4)
	for _, unit := range strings.FieldsFunc(strings.TrimSpace(value), func(r rune) bool {
		return strings.ContainsRune("。！？!?；;\n", r)
	}) {
		unit = strings.TrimSpace(unit)
		if unit == "" || chapterMemoryFactTemplatePolluted(unit) ||
			len(blockedTerms) > 0 && containsAny(unit, blockedTerms...) {
			continue
		}
		clean = append(clean, unit)
	}
	return strings.Join(clean, "；")
}

func chapterMemoryFactTemplatePolluted(value string) bool {
	if containsAny(value, chapterMemoryMetaPhrases...) || strings.Contains(value, "……") {
		return true
	}
	// This guard is used only for model-derived summaries and prose tails. A
	// single leaked template term is enough to prime the next draft, even when
	// the surrounding sentence still describes a valid fact. Canonical outlines,
	// world bibles and manual memory never pass through this filter.
	return containsAny(value, chapterMemoryTemplateTerms...) || derivedMemoryAbstractStatePattern.MatchString(value)
}

func compactPreviousChapterTail(content string, budget int) string {
	limit := min(budget, previousChapterTailMaxRunes)
	if limit <= 0 {
		return ""
	}
	paragraphs := splitNarrativeParagraphs(strings.TrimSpace(content))
	if len(paragraphs) == 0 {
		return ""
	}
	start := max(0, len(paragraphs)-previousChapterTailScanWindow)
	selected := make([]string, 0, previousChapterTailParagraphs)
	for index := len(paragraphs) - 1; index >= start && len(selected) < previousChapterTailParagraphs; index-- {
		paragraph := strings.TrimSpace(paragraphs[index])
		if paragraph == "" || chapterMemoryFactTemplatePolluted(paragraph) ||
			containsAny(paragraph, previousChapterTailMetaPhrases...) {
			continue
		}
		selected = append([]string{paragraph}, selected...)
	}
	if len(selected) == 0 {
		return ""
	}
	return tailPromptRunes(strings.Join(selected, "\n\n"), limit)
}

func overusedChapterMemoryTerms(summaries []string) []string {
	overused := make([]string, 0, len(chapterMemoryTemplateTerms))
	for _, term := range chapterMemoryTemplateTerms {
		total := 0
		documents := 0
		for _, summary := range summaries {
			count := strings.Count(summary, term)
			if count > 0 {
				documents++
				total += count
			}
		}
		if documents >= 3 && total >= 3 {
			overused = append(overused, term)
		}
	}
	return overused
}

func splitLegacyVolumeMemory(summary string) []chapterMemoryCheckpoint {
	matches := legacyVolumeChapterMarkerPattern.FindAllStringSubmatchIndex(summary, -1)
	if len(matches) == 0 {
		return nil
	}
	checkpoints := make([]chapterMemoryCheckpoint, 0, len(matches))
	for index, match := range matches {
		chapterNum, err := strconv.Atoi(summary[match[2]:match[3]])
		if err != nil {
			continue
		}
		end := len(summary)
		if index+1 < len(matches) {
			end = matches[index+1][0]
		}
		checkpoints = append(checkpoints, chapterMemoryCheckpoint{
			ChapterNum: chapterNum,
			Summary:    strings.TrimSpace(summary[match[1]:end]),
		})
	}
	return checkpoints
}

func selectVolumeMemoryCheckpoints(items []chapterMemoryCheckpoint) []chapterMemoryCheckpoint {
	if len(items) == 0 {
		return nil
	}
	// Recent chapters already live in short-term memory. Repeating them here
	// reinforces generated wording rather than adding durable story evidence.
	latestChapter := items[len(items)-1].ChapterNum
	recentStart := max(1, latestChapter-volumeMemoryRecentWindow)
	selected := make([]chapterMemoryCheckpoint, 0, len(items)/volumeMemoryCheckpointInterval+1)
	for index, item := range items {
		if index == 0 || item.ChapterNum%volumeMemoryCheckpointInterval == 0 && item.ChapterNum < recentStart {
			selected = append(selected, item)
		}
	}
	return selected
}

func compactLegacyVolumePromptField(value string, perCheckpointLimit int) (string, bool) {
	items := splitLegacyVolumeMemory(value)
	if len(items) == 0 {
		return "", false
	}
	var compacted strings.Builder
	for _, item := range selectVolumeMemoryCheckpoints(items) {
		fact := sanitizeChapterMemoryFactForPrompt(item.Summary, chapterMemoryTemplateTerms)
		if fact = boundedSummaryText(fact, perCheckpointLimit); fact != "" {
			fmt.Fprintf(&compacted, "第%d章：%s\n", item.ChapterNum, fact)
		}
	}
	return strings.TrimSpace(compacted.String()), true
}

func compactLegacyVolumeMemory(summary string) (states, events, unresolved string, ok bool) {
	items := splitLegacyVolumeMemory(summary)
	if len(items) == 0 {
		return "", "", "", false
	}
	for _, item := range selectVolumeMemoryCheckpoints(items) {
		facts := parseChapterMemoryFacts(item.Summary)
		state := strings.TrimSpace(strings.Join([]string{facts.CharacterState, facts.TerminalState}, " "))
		if state == "" {
			state = facts.Events
		}
		state = boundedSummaryText(sanitizeChapterMemoryFactForPrompt(state, chapterMemoryTemplateTerms), 220)
		if state != "" {
			states += fmt.Sprintf("第%d章状态：%s\n", item.ChapterNum, state)
		}
		if event := boundedSummaryText(
			sanitizeChapterMemoryFactForPrompt(facts.Events, chapterMemoryTemplateTerms), 260,
		); event != "" {
			events += fmt.Sprintf("第%d章：%s\n", item.ChapterNum, event)
		}
		if thread := boundedSummaryText(
			sanitizeChapterMemoryFactForPrompt(facts.Unresolved, chapterMemoryTemplateTerms), 220,
		); thread != "" {
			unresolved += fmt.Sprintf("第%d章：%s\n", item.ChapterNum, thread)
		}
	}
	return strings.TrimSpace(states), strings.TrimSpace(events), strings.TrimSpace(unresolved), true
}

func compactVolumeMemoryPromptFields(summary, events, unresolved string) (string, string, string) {
	if legacyState, legacyEvents, legacyUnresolved, ok := compactLegacyVolumeMemory(summary); ok {
		summary = legacyState
		if strings.TrimSpace(events) == "" {
			events = legacyEvents
		}
		if strings.TrimSpace(unresolved) == "" {
			unresolved = legacyUnresolved
		}
	}
	if compacted, ok := compactLegacyVolumePromptField(summary, 220); ok {
		summary = compacted
	}
	if compacted, ok := compactLegacyVolumePromptField(events, 260); ok {
		events = compacted
	}
	if compacted, ok := compactLegacyVolumePromptField(unresolved, 220); ok {
		unresolved = compacted
	}
	documents := strings.FieldsFunc(strings.Join([]string{summary, events, unresolved}, "\n"), func(r rune) bool {
		return r == '\n' || r == '。' || r == '；' || r == ';'
	})
	blockedTerms := append([]string(nil), chapterMemoryTemplateTerms...)
	blockedTerms = append(blockedTerms, overusedChapterMemoryTerms(documents)...)
	return boundedSummaryText(sanitizeChapterMemoryFactForPrompt(summary, blockedTerms), 2_000),
		boundedSummaryText(sanitizeChapterMemoryFactForPrompt(events, blockedTerms), 2_000),
		boundedSummaryText(sanitizeChapterMemoryFactForPrompt(unresolved, blockedTerms), 2_000)
}
