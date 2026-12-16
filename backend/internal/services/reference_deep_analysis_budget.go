package services

import (
	"strings"
	"unicode/utf8"
)

// splitIntoChunks splits a large string into chunks of at most maxRunes runes,
// cutting only at paragraph boundaries when possible.
func splitIntoChunks(text string, maxRunes int) []string {
	if utf8.RuneCountInString(text) <= maxRunes {
		return []string{text}
	}

	var chunks []string
	runes := []rune(text)
	start := 0
	for start < len(runes) {
		end := start + maxRunes
		if end >= len(runes) {
			chunks = append(chunks, string(runes[start:]))
			break
		}
		cut := end
		for cut > start+maxRunes/2 {
			if runes[cut] == '\n' {
				break
			}
			cut--
		}
		if cut == start+maxRunes/2 {
			cut = end
		}
		chunks = append(chunks, string(runes[start:cut]))
		start = cut
	}
	return chunks
}

func modelContextTokens(model string) int {
	model = strings.ToLower(model)
	switch {
	case strings.Contains(model, "gpt-4o"), strings.Contains(model, "gpt-4-turbo"):
		return 128_000
	case strings.Contains(model, "gpt-4"):
		return 8_192
	case strings.Contains(model, "gpt-3.5"):
		return 16_385
	case strings.Contains(model, "deepseek-reasoner"):
		return 128_000
	case strings.Contains(model, "deepseek-r1"):
		return 65_536
	case strings.Contains(model, "deepseek-chat"):
		return 128_000
	case strings.Contains(model, "deepseek"):
		return 65_536
	case strings.Contains(model, "claude"):
		return 200_000
	case strings.Contains(model, "qwen"), strings.Contains(model, "doubao"):
		return 131_072
	default:
		return 32_768
	}
}

// modelOutputReserveTokens estimates output space only for local input sizing.
// It is never sent to the provider when max_tokens is automatic.
func modelOutputReserveTokens(model string) int {
	model = strings.ToLower(model)
	switch {
	case strings.Contains(model, "deepseek-reasoner"):
		return 64_000
	case strings.Contains(model, "deepseek-chat"):
		return 8_000
	case strings.Contains(model, "deepseek-r1"):
		return 32_000
	default:
		return 8_192
	}
}

func referenceAnalysisOutputReserveTokens(model string, config map[string]interface{}) int {
	if omitted, _ := config["omit_max_tokens"].(bool); !omitted {
		if configured := positiveConfigInt(config, "max_tokens"); configured > 0 {
			return configured
		}
	}
	return modelOutputReserveTokens(model)
}

// computeChunkChars fits input inside the context window after output and
// prompt reserves. Chinese prose is conservatively estimated at 1.5 chars/token.
func computeChunkChars(modelName string, maxOutputTokens, configuredContextTokens int) int {
	ctxTokens := configuredContextTokens
	if ctxTokens <= 0 {
		ctxTokens = modelContextTokens(modelName)
	}
	const promptOverhead = 1400
	available := ctxTokens - maxOutputTokens - promptOverhead
	if available < 2000 {
		available = 2000
	}
	chars := available * 3 / 2
	if chars > maxReferenceAnalysisChunkRunes {
		chars = maxReferenceAnalysisChunkRunes
	}
	return chars
}
