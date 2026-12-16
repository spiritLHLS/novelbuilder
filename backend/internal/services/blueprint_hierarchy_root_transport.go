package services

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

func blueprintRootJSONValueHint(stage blueprintArchitectureMicrostage, language string) string {
	languageName := qualityLanguageName(language)
	if stage.Target == "canonical_entities" {
		return "对象，必须含 protagonist_name、primary_location、core_character_names、protagonist_want、protagonist_constraint"
	}
	if isBlueprintRootStringTarget(stage.Target) {
		if strings.HasPrefix(stage.Target, "story_spine_") {
			return fmt.Sprintf("使用%s撰写的 40-120 字符字符串", languageName)
		}
		return fmt.Sprintf("使用%s撰写的 40-180 字符字符串", languageName)
	}
	if stage.Target == "global_timeline" {
		return fmt.Sprintf("使用%s撰写的逐卷对象数组；每项必须含 volume_num、chapter_start、chapter_end、opening_state、causal_progression、end_state", languageName)
	}
	if stage.Target == "foreshadowing_ledger" {
		return fmt.Sprintf("使用%s撰写的单对象数组；对象必须含 content、embed_window、resolve_window、payoff、dependency、semantic_priority", languageName)
	}
	maxItems := 8
	if stage.Target == "themes" || stage.Target == "central_conflicts" || stage.Target == "non_negotiable_payoffs" ||
		stage.Target == "continuity_invariants" || stage.Target == "power_and_resource_rules" || stage.Target == "forbidden_shortcuts" ||
		stage.Target == "character_arc_invariants" || stage.Target == "payoff_distribution_checks" {
		maxItems = 5
	}
	return fmt.Sprintf("使用%s撰写的非空字符串数组，最多 %d 条", languageName, maxItems)
}

func blueprintRootJSONExample(stage blueprintArchitectureMicrostage, req blueprintHierarchyRequest) string {
	first, last := max(1, req.FirstChapter), max(1, req.FirstChapter, req.LastChapter)
	if stage.Target == "foreshadowing_ledger" && !blueprintHasShortTimelineRange(req) && last-first >= 5 {
		first, last = fallbackForeshadowingChapters(max(0, stage.BatchIndex-1), stage.BatchCount, req)
	}
	if stage.Target == "global_timeline" && req.VolumeCount > 1 {
		if ranges, err := plannedBlueprintVolumeRanges(req.VolumeCount, first, last); err == nil {
			last = ranges[0]["chapter_end"]
		}
	}
	switch normalizeQualityLanguage(req.Language) {
	case "en-US":
		if stage.Target == "canonical_entities" {
			return `{"canonical_entities":{"protagonist_name":"protagonist full name","primary_location":"main setting","core_character_names":["protagonist full name","second character","third character","fourth character"],"protagonist_want":"concrete goal","protagonist_constraint":"personal cost of pursuing the goal"}}`
		}
		if isBlueprintRootStringTarget(stage.Target) {
			return fmt.Sprintf(`{%q:"A visible gap draws the protagonist into the inciting event, and its first consequence forces a later choice."}`, stage.Target)
		}
		if stage.Target == "global_timeline" {
			return fmt.Sprintf(`{"global_timeline":[{"volume_num":1,"chapter_start":%d,"chapter_end":%d,"opening_state":"starting situation and active goal","causal_progression":"action, consequence and resulting choice","end_state":"new situation and unresolved consequence"}]}`, first, last)
		}
		if stage.Target == "foreshadowing_ledger" {
			return fmt.Sprintf(`{"foreshadowing_ledger":[{"content":"observable clue","embed_window":"Chapter %d","resolve_window":"Chapter %d","payoff":"cause revealed and its consequences","dependency":"prior event needed to understand the clue","semantic_priority":90}]}`, first, last)
		}
		return fmt.Sprintf(`{%q:["The first claim must be testable through character choice","The second must support the final payoff"]}`, stage.Target)
	case "ja-JP":
		if stage.Target == "canonical_entities" {
			return `{"canonical_entities":{"protagonist_name":"主人公の氏名","primary_location":"主な舞台","core_character_names":["主人公の氏名","人物二の氏名","人物三の氏名","人物四の氏名"],"protagonist_want":"主人公の具体的な目標","protagonist_constraint":"行動に伴う制約や代償"}}`
		}
		if isBlueprintRootStringTarget(stage.Target) {
			return fmt.Sprintf(`{%q:"見過ごせない欠落が主人公を発端へ引き込み、最初の因果が後の選択を迫る。"}`, stage.Target)
		}
		if stage.Target == "global_timeline" {
			return fmt.Sprintf(`{"global_timeline":[{"volume_num":1,"chapter_start":%d,"chapter_end":%d,"opening_state":"巻頭の状況と目標","causal_progression":"行動から生じる結果と選択","end_state":"巻末の変化と残された課題"}]}`, first, last)
		}
		if stage.Target == "foreshadowing_ledger" {
			return fmt.Sprintf(`{"foreshadowing_ledger":[{"content":"作中で観察できる手掛かり","embed_window":"第%d章","resolve_window":"第%d章","payoff":"回収時に判明する原因と結果","dependency":"手掛かりの理解に必要な出来事","semantic_priority":90}]}`, first, last)
		}
		return fmt.Sprintf(`{%q:["第一の事実は人物の選択で検証できる","第二の事実は終局の回収に結びつく"]}`, stage.Target)
	}
	if stage.Target == "canonical_entities" {
		return `{"canonical_entities":{"protagonist_name":"主角全名","primary_location":"主要地点","core_character_names":["主角全名","第二位核心角色全名","第三位核心角色全名","第四位核心角色全名"],"protagonist_want":"主角当下要实现的具体目标","protagonist_constraint":"行动受到的限制或代价"}}`
	}
	if isBlueprintRootStringTarget(stage.Target) {
		return fmt.Sprintf(`{%q:"主角因一个不可忽视的缺口被卷入触发事件，第一条因果链必须指向后续选择压力。"}`, stage.Target)
	}
	if stage.Target == "global_timeline" {
		return fmt.Sprintf(`{"global_timeline":[{"volume_num":1,"chapter_start":%d,"chapter_end":%d,"opening_state":"本卷开局处境和目标","causal_progression":"人物行动引发的后果及选择","end_state":"卷末实际改变和未决问题"}]}`, first, last)
	}
	if stage.Target == "foreshadowing_ledger" {
		return fmt.Sprintf(`{"foreshadowing_ledger":[{"content":"可在正文中观察到的线索","embed_window":"第%d章","resolve_window":"第%d章","payoff":"回收时揭示的原因和后果","dependency":"理解线索所需的前置情节","semantic_priority":90}]}`, first, last)
	}
	return fmt.Sprintf(`{%q:["第一条必须能被剧情选择验证的事实","第二条必须服务终局闭环"]}`, stage.Target)
}

func isBlueprintRootStringTarget(target string) bool {
	return target == "ending_logic" || target == "story_spine" || strings.HasPrefix(target, "story_spine_")
}

func coerceBlueprintRootPlainText(stage blueprintArchitectureMicrostage, content string) string {
	if !isBlueprintRootStringTarget(stage.Target) {
		return ""
	}
	text := strings.TrimSpace(content)
	if text == "" || strings.Contains(text, "{") || strings.Contains(text, "}") ||
		strings.Contains(text, "```") || strings.Contains(text, "---") {
		return ""
	}
	lines := strings.FieldsFunc(text, func(r rune) bool {
		return r == '\n' || r == '\r'
	})
	if len(lines) == 0 || len(lines) > 3 {
		return ""
	}
	joined := strings.Join(lines, " ")
	if utf8.RuneCountInString(joined) > 180 {
		return ""
	}
	raw, err := json.Marshal(map[string]string{stage.Target: joined})
	if err != nil {
		return ""
	}
	return string(raw)
}

func coerceStorySpinePlainText(stage blueprintArchitectureMicrostage, content string) string {
	return coerceBlueprintRootPlainText(stage, content)
}
