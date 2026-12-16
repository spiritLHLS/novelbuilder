package services

import (
	"strings"
	"unicode"

	"github.com/novelbuilder/backend/internal/models"
)

const chapterOutlinePromptMarker = "=== 当前章节大纲 ==="

func estimatePromptTokens(value string) int {
	cjk, other := 0, 0
	for _, r := range value {
		if unicode.IsSpace(r) {
			continue
		}
		switch {
		case r >= 0x4E00 && r <= 0x9FFF,
			r >= 0x3400 && r <= 0x4DBF,
			r >= 0x3040 && r <= 0x30FF,
			r >= 0xAC00 && r <= 0xD7AF:
			cjk++
		default:
			other++
		}
	}
	return cjk + (other+3)/4
}

// chapterPromptInputTokenLimit reserves the configured model output plus a
// provider/tokenizer safety margin. A zero return means the profile did not
// declare a usable context window, so legacy behavior is retained.
func chapterPromptInputTokenLimit(req models.GenerateChapterRequest) int {
	config := req.LLMConfig
	contextWindow := positiveConfigInt(config, "context_window")
	if contextWindow <= 0 {
		return 0
	}
	outputReserve := positiveConfigInt(config, "max_tokens")
	if outputReserve <= 0 {
		outputReserve = 4096
	}
	safety := contextWindow / 20
	if safety < 2048 {
		safety = 2048
	}
	if safety > 8192 {
		safety = 8192
	}
	limit := contextWindow - outputReserve - safety
	if limit < 1024 {
		return 1024
	}
	return limit
}

// enforceChapterPromptTokenBudget preserves both sides of the evidence pack:
// early canon and system priority at the head, retrieved recent state before
// the chapter contract, the current outline, and the final writing constraints.
func enforceChapterPromptTokenBudget(prompt string, inputLimit int) string {
	prompt = strings.TrimSpace(prompt)
	if inputLimit <= 0 || estimatePromptTokens(prompt) <= inputLimit {
		return prompt
	}

	const omitted = "\n\n……（中间证据已按模型上下文硬预算压缩；不得据此改写已保留的世界规则、角色状态或章节大纲）……\n\n"
	omittedTokens := estimatePromptTokens(omitted)
	contentLimit := inputLimit - omittedTokens
	if contentLimit < 512 {
		return trimPromptToTokens(prompt, inputLimit, false)
	}

	markerIndex := strings.Index(prompt, chapterOutlinePromptMarker)
	if markerIndex < 0 {
		head := trimPromptToTokens(prompt, contentLimit*40/100, false)
		tail := trimPromptToTokens(prompt, contentLimit-estimatePromptTokens(head), true)
		return strings.TrimSpace(head + omitted + tail)
	}

	prefix := strings.TrimSpace(prompt[:markerIndex])
	contract := strings.TrimSpace(prompt[markerIndex:])
	contentLimit -= omittedTokens // the structured path emits two omission markers
	if contentLimit < 512 {
		return trimPromptToTokens(prompt, inputLimit, false)
	}
	prefixBudget := contentLimit * 38 / 100
	contractBudget := contentLimit - prefixBudget

	prefixHead := trimPromptToTokens(prefix, prefixBudget*55/100, false)
	prefixTail := trimPromptToTokens(prefix, prefixBudget-estimatePromptTokens(prefixHead), true)
	contractHead := trimPromptToTokens(contract, contractBudget*60/100, false)
	contractTail := trimPromptToTokens(contract, contractBudget-estimatePromptTokens(contractHead), true)

	result := strings.TrimSpace(prefixHead + omitted + prefixTail + "\n\n" + contractHead + omitted + contractTail)
	if estimatePromptTokens(result) > inputLimit {
		result = trimPromptToTokens(result, inputLimit, false)
	}
	return result
}

func trimPromptToTokens(value string, limit int, keepTail bool) string {
	value = strings.TrimSpace(value)
	if limit <= 0 || value == "" {
		return ""
	}
	if estimatePromptTokens(value) <= limit {
		return value
	}
	runes := []rune(value)
	low, high := 0, len(runes)
	for low < high {
		mid := (low + high + 1) / 2
		candidate := runes[:mid]
		if keepTail {
			candidate = runes[len(runes)-mid:]
		}
		if estimatePromptTokens(string(candidate)) <= limit {
			low = mid
		} else {
			high = mid - 1
		}
	}
	if keepTail {
		return strings.TrimSpace(string(runes[len(runes)-low:]))
	}
	return strings.TrimSpace(string(runes[:low]))
}
