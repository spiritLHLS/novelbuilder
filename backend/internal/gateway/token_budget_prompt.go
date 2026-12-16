package gateway

import (
	"fmt"
	"strings"
)

const runtimeTokenBudgetMarker = "【本次调用 Token 预算】"

type tokenBudgetOutputKind int

const (
	tokenBudgetOutputGeneral tokenBudgetOutputKind = iota
	tokenBudgetOutputProse
	tokenBudgetOutputStructured
)

// withRuntimeTokenBudget adds an ephemeral transport contract after the model
// and task policy have resolved the actual max_tokens value. Callers persist
// their original messages, so this instruction never accumulates in session
// memory or leaks into a later chapter.
func withRuntimeTokenBudget(messages []ChatMessage, resolved resolvedModel) []ChatMessage {
	if resolved.OmitMaxTokens || resolved.MaxTokens < 256 || strings.TrimSpace(resolved.Task) == "" {
		return messages
	}
	// Prose calls already have server-owned word, scene, and ending contracts.
	// Token arithmetic adds a competing length signal without improving those
	// contracts. Provider-default reasoning also has no defensible hidden-token
	// ratio to put in a prompt. Keep the wire limit as a guardrail in both cases.
	if tokenBudgetKindForTask(resolved.Task) == tokenBudgetOutputProse ||
		(!resolved.ReasoningDisabled && strings.TrimSpace(resolved.ReasoningEffort) == "") {
		return messages
	}
	for _, message := range messages {
		if strings.Contains(message.Content, runtimeTokenBudgetMarker) {
			return messages
		}
	}

	contract := runtimeTokenBudgetContract(resolved)
	prepared := append([]ChatMessage(nil), messages...)
	for index := range prepared {
		if prepared[index].Role != "system" {
			continue
		}
		prepared[index].Content = strings.TrimSpace(prepared[index].Content) + "\n\n" + contract
		return prepared
	}
	return append([]ChatMessage{{Role: "system", Content: contract}}, prepared...)
}

func runtimeTokenBudgetContract(resolved resolvedModel) string {
	effort := resolved.ReasoningEffort
	if resolved.ReasoningDisabled {
		effort = "none"
	}
	reasoningTokens := runtimeReasoningTokenBudget(resolved.MaxTokens, effort)
	visibleTokens := resolved.MaxTokens - reasoningTokens

	var formatRule string
	switch tokenBudgetKindForTask(resolved.Task) {
	case tokenBudgetOutputProse:
		formatRule = "正文长度以业务提示中的字数范围为准；可见 token 只是容量预留，不能据此扩写、注水或越过分段边界。临近上限时必须在完整句和当前场景边界收束，不能留下半句。"
	case tokenBudgetOutputStructured:
		formatRule = "可见 token 只是完整结构的容量预留，不是篇幅目标。临近上限时停止次要展开，优先提交满足字段合同、闭合且可解析的 JSON/NBMD；不得留下未闭合字符串、数组、对象或半条记录。"
	default:
		formatRule = "可见 token 只是容量预留，不是篇幅目标。临近上限时停止次要展开，优先提交完整、可直接使用的最终结果，不能留下半句或未闭合结构。"
	}

	return fmt.Sprintf(`%s
- API completion 硬上限：%d tokens；若模型把隐藏推理计入 completion，则隐藏推理与可见结果共同占用此上限。
- 耗时规划：隐藏推理最多按约 %d tokens 安排，并至少为可见最终结果预留约 %d tokens。无法精确计数时，在形成可执行结论后立即转入最终结果。
- 此预算是上限而不是必须用满的目标；完成当前业务合同后立即停止，不得为消耗预算而增加解释、描写、字段或重复内容。
- 不输出思考过程、token 统计或预算说明。%s`,
		runtimeTokenBudgetMarker, resolved.MaxTokens, reasoningTokens, visibleTokens, formatRule)
}

func runtimeReasoningTokenBudget(maxTokens int, effort string) int {
	if maxTokens <= 1 {
		return 0
	}
	percent := 40
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "none":
		return 0
	case "low":
		percent = 25
	case "high":
		percent = 50
	case "xhigh":
		percent = 60
	case "max":
		percent = 70
	case "medium":
		percent = 40
	}
	reasoning := maxTokens * percent / 100
	return min(maxTokens-1, max(1, reasoning))
}

func tokenBudgetKindForTask(task string) tokenBudgetOutputKind {
	task = strings.ToLower(strings.TrimSpace(task))
	if strings.HasPrefix(task, "chapter_generation") ||
		strings.HasPrefix(task, "chapter_regeneration") ||
		strings.HasPrefix(task, "chapter_segment_") ||
		task == "chapter_style_revision" ||
		task == "chapter_length_adjustment" ||
		task == "chapter_fingerprint_revision" {
		return tokenBudgetOutputProse
	}
	if strings.HasPrefix(task, "blueprint_") ||
		strings.Contains(task, "review") ||
		task == "chapter_outline_generation" ||
		task == "foreshadowing_assignment" ||
		task == "foreshadowing_extraction" ||
		task == "state_settlement" ||
		task == "volume_ai_cleanup" ||
		task == "impact_analysis" ||
		task == "propagation_patch" ||
		task == "radar_scan" {
		return tokenBudgetOutputStructured
	}
	return tokenBudgetOutputGeneral
}
