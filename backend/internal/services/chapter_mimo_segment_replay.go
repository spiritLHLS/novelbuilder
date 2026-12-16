package services

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

func headMimoContinuityRunes(content string, limit int) string {
	runes := []rune(strings.TrimSpace(content))
	if limit <= 0 || len(runes) <= limit {
		return string(runes)
	}
	return string(runes[:limit])
}

func hasMimoSegmentBoundaryTimeRegression(priorContent, candidate string) bool {
	candidateParagraphs := splitNarrativeParagraphs(candidate)
	for _, paragraph := range candidateParagraphs {
		paragraph = narrativeClockProse(paragraph)
		if paragraph == "" {
			continue
		}
		if forwardDayPattern.MatchString(paragraph) || retrospectPattern.MatchString(paragraph) {
			return false
		}
		candidatePhase := narrativeDayPhase(paragraph)
		if candidatePhase < 0 {
			return false
		}
		priorParagraphs := splitNarrativeParagraphs(priorContent)
		for priorIndex := len(priorParagraphs) - 1; priorIndex >= 0; priorIndex-- {
			prior := narrativeClockProse(priorParagraphs[priorIndex])
			if prior == "" {
				continue
			}
			// Only the accepted boundary itself establishes the current clock.
			// Earlier phase words may belong to an embedded memory, vision or
			// parallel scene whose marker is not repeated in every paragraph.
			if retrospectPattern.MatchString(prior) {
				return false
			}
			priorPhase := narrativeDayPhase(prior)
			return priorPhase >= 0 && priorPhase-candidatePhase >= 2
		}
		return false
	}
	return false
}

func longestMimoSegmentReplay(priorContent, candidate string, minimumRunes int) string {
	if minimumRunes <= 0 {
		minimumRunes = mimoSegmentReplayRunes
	}
	priorRunes := compactMimoContinuityRunes(priorContent)
	candidateRunes := compactMimoContinuityRunes(candidate)
	if len(priorRunes) < minimumRunes || len(candidateRunes) < minimumRunes {
		return ""
	}
	priorWindows := make(map[string]struct{}, len(priorRunes)-minimumRunes+1)
	for start := 0; start+minimumRunes <= len(priorRunes); start++ {
		priorWindows[string(priorRunes[start:start+minimumRunes])] = struct{}{}
	}
	for start := 0; start+minimumRunes <= len(candidateRunes); start++ {
		window := string(candidateRunes[start : start+minimumRunes])
		if _, exists := priorWindows[window]; exists {
			return window
		}
	}
	return ""
}

func buildMimoContinuityNgramSet(content string, n int) map[string]struct{} {
	runes := compactMimoContinuityRunes(content)
	if n <= 0 || len(runes) < n {
		return nil
	}
	grams := make(map[string]struct{}, len(runes)-n+1)
	for start := 0; start+n <= len(runes); start++ {
		grams[string(runes[start:start+n])] = struct{}{}
	}
	return grams
}

func compactMimoContinuityRunes(content string) []rune {
	runes := make([]rune, 0, utf8.RuneCountInString(content))
	for _, r := range content {
		if unicode.IsSpace(r) || unicode.IsPunct(r) {
			continue
		}
		runes = append(runes, unicode.ToLower(r))
	}
	return runes
}

func compactMimoSemanticRunes(content string) []rune {
	runes := make([]rune, 0, utf8.RuneCountInString(content))
	for _, r := range content {
		if unicode.IsSpace(r) || unicode.IsPunct(r) || r == '的' {
			continue
		}
		runes = append(runes, unicode.ToLower(r))
	}
	return runes
}
