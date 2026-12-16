package services

import "strings"

func creationModeRequiresReference(mode string) bool {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "reference_style", "rewrite_original", "same_style_new_world", "same_world_new_story", "continuation":
		return true
	default:
		return false
	}
}

// Only these modes may promote reference-world evidence into the new book's
// canonical world, character, relationship, and glossary tables. Style-only
// modes keep analysis in the reference evidence store.
func creationModeUsesReferenceStoryCanon(mode string) bool {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "rewrite_original", "same_world_new_story", "continuation":
		return true
	default:
		return false
	}
}

func creationModeImportsReferenceCharacters(mode string) bool {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "rewrite_original", "continuation":
		return true
	default:
		return false
	}
}

func creationModeAllowsReferenceCharactersInChapters(mode string) bool {
	return creationModeImportsReferenceCharacters(mode)
}

func creationModePromptPolicy(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "scratch":
		return "从零共创：只把用户明确提供的要求视为硬约束，其余世界、角色和主线应原创构建；不得擅自套用参考作品。"
	case "own_outline":
		return "自有大纲：用户的大纲、时间线和关键场景是最高优先级剧情合同；只能补全缺口，不得改写、合并或跳过已给定节点。"
	case "reference_style":
		return "参考书拆解：只学习节奏、叙事距离、句式分布和结构方法；人物、专名、世界设定、事件链与标志性表达必须原创，禁止复刻原作情节。"
	case "rewrite_original":
		return "基于原作改写：按用户说明明确区分保留项与替换项，维持被要求保留的事件因果和角色功能；所有替换必须同步更新世界规则、时间线、伏笔和后续依赖。"
	case "same_world_new_story":
		return "同世界新故事：保留参考作品的世界规则、时代背景和用户指定的既有事实，创建新的主角、核心冲突和事件链；不得让新故事推翻原世界宪法。"
	case "same_style_new_world":
		return "同风格异世界：仅复用抽象文风、节奏与叙事技法，世界、角色、专名、势力、能力体系和主线必须全部重新设计。"
	case "continuation":
		return "原作续写：以指定参考书尾章状态为不可越过的起点，严格延续角色位置、关系、资源归属、未解伏笔和时间顺序，不得重置设定或从第一章重新开始。"
	default:
		return "Prompt 开书：项目简介和人工规则是创作合同；围绕明确卖点生成原创世界、角色与主线，不得补入未获支持的参考作品内容。"
	}
}
