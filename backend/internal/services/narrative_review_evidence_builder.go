package services

import "strings"

func appendNarrativeEvidenceSection(
	evidence *strings.Builder,
	usedRunes *int,
	title, value string,
	sectionLimit int,
) {
	value = strings.TrimSpace(value)
	if value == "" || sectionLimit <= 0 || *usedRunes >= longTermReviewEvidenceMaxRunes {
		return
	}
	separator := ""
	if evidence.Len() > 0 {
		separator = "\n\n"
	}
	prefix := separator + "【" + title + "】\n"
	prefixRunes := len([]rune(prefix))
	available := longTermReviewEvidenceMaxRunes - *usedRunes - prefixRunes
	if available <= 0 {
		return
	}
	valueLimit := min(sectionLimit, available)
	valueRunes := []rune(value)
	if len(valueRunes) > valueLimit {
		marker := []rune("\n……（本节证据已按上下文预算截断，中段省略）……\n")
		if valueLimit > len(marker) {
			payload := valueLimit - len(marker)
			head := payload * 3 / 5
			tail := payload - head
			value = strings.TrimSpace(string(valueRunes[:head])) + string(marker) +
				strings.TrimSpace(string(valueRunes[len(valueRunes)-tail:]))
		} else {
			value = string(valueRunes[:valueLimit])
		}
	}
	evidence.WriteString(prefix)
	evidence.WriteString(value)
	*usedRunes += prefixRunes + len([]rune(value))
}

func truncatePromptRunesBalanced(value string, limit int) string {
	value = strings.TrimSpace(value)
	if value == "" || limit <= 0 {
		return ""
	}
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	marker := []rune("\n……（证据已按上下文预算截断，中段省略）……\n")
	if limit <= len(marker) {
		return string(runes[:limit])
	}
	payload := limit - len(marker)
	head := payload * 3 / 5
	tail := payload - head
	return strings.TrimSpace(string(runes[:head])) + string(marker) +
		strings.TrimSpace(string(runes[len(runes)-tail:]))
}
