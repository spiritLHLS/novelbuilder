package services

import "strings"

func extractJSON(text string) string {
	return extractJSONDelimited(text, '{', '}')
}

func extractJSONArray(text string) string {
	return extractJSONDelimited(text, '[', ']')
}

func extractJSONDelimited(text string, opening, closing byte) string {
	text = strings.TrimSpace(text)
	start := strings.IndexByte(text, opening)
	if start < 0 {
		return text
	}
	depth := 0
	inString := false
	escaped := false
	for i := start; i < len(text); i++ {
		ch := text[i]
		if escaped {
			escaped = false
			continue
		}
		if inString && ch == '\\' {
			escaped = true
			continue
		}
		if ch == '"' {
			inString = !inString
			continue
		}
		if inString {
			continue
		}
		switch ch {
		case opening:
			depth++
		case closing:
			depth--
			if depth == 0 {
				return text[start : i+1]
			}
		}
	}
	return text[start:]
}
