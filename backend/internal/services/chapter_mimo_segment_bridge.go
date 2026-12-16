package services

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

func prepareMimoSegmentContinuityBridgeBase(base string, mergedMax int) (string, error) {
	base = strings.TrimSpace(base)
	if base == "" {
		return "", errors.New("empty retained candidate")
	}
	if mergedMax <= 0 {
		return base, nil
	}
	// The bridge request has only an upper bound. Reserving that full bound
	// before seeing the response can discard an earlier repair even when the
	// actual bridge is short enough to fit unchanged. Keep the accepted base
	// intact here; appendMimoSegmentContinuityBridge performs the minimal trim
	// after the real bridge length is known.
	maxBaseRunes := mergedMax - 2
	if maxBaseRunes <= 0 {
		return "", fmt.Errorf(
			"event bridge budget %d leaves no room for retained candidate", mergedMax,
		)
	}
	if utf8.RuneCountInString(base) <= maxBaseRunes {
		return base, nil
	}
	fitted, ok := fitMimoRetainedCandidatePrefix(base, maxBaseRunes)
	if !ok {
		return "", fmt.Errorf(
			"retained candidate has no complete boundary within %d characters", maxBaseRunes,
		)
	}
	return fitted, nil
}

func appendMimoSegmentContinuityBridge(base, bridge string, mergedMaxOptions ...int) (string, error) {
	base = strings.TrimSpace(base)
	bridge = strings.TrimSpace(bridge)
	if base == "" {
		return "", errors.New("empty retained candidate")
	}
	if bridge == "" {
		return "", errors.New("empty event bridge")
	}
	if hasProseRevisionWrapper(bridge) {
		return "", errors.New("event bridge contains a title or revision wrapper")
	}
	if strings.Contains(base, bridge) {
		return "", errors.New("event bridge only repeats retained candidate text")
	}
	if utf8.RuneCountInString(bridge) > mimoSegmentEventBridgeMaxRunes {
		if fitted, ok := fitMimoEventBridgePrefix(bridge, mimoSegmentEventBridgeMaxRunes); ok {
			bridge = fitted
		} else {
			return "", fmt.Errorf("event bridge exceeds %d characters without a complete boundary", mimoSegmentEventBridgeMaxRunes)
		}
	}
	mergedMax := 0
	if len(mergedMaxOptions) > 0 {
		mergedMax = mergedMaxOptions[0]
	}
	if mergedMax > 0 {
		maxBaseRunes := mergedMax - utf8.RuneCountInString(bridge) - 2
		if maxBaseRunes <= 0 {
			return "", fmt.Errorf("event bridge does not fit merged limit %d", mergedMax)
		}
		if utf8.RuneCountInString(base) > maxBaseRunes {
			fitted, ok := fitMimoRetainedCandidatePrefix(base, maxBaseRunes)
			if !ok {
				return "", fmt.Errorf(
					"retained candidate has no complete boundary within %d characters", maxBaseRunes,
				)
			}
			base = fitted
		}
	}
	return base + "\n\n" + bridge, nil
}

func fitMimoRetainedCandidatePrefix(content string, maxRunes int) (string, bool) {
	content = strings.TrimSpace(content)
	runes := []rune(content)
	if maxRunes <= 0 || len(runes) == 0 {
		return "", false
	}
	if len(runes) <= maxRunes {
		return content, hasCompleteMimoNarrativeEnding(content)
	}

	paragraphCut := -1
	sentenceCut := -1
	for index := 0; index < maxRunes && index < len(runes); index++ {
		if runes[index] == '\n' {
			candidate := strings.TrimSpace(string(runes[:index]))
			if candidate != "" && hasCompleteMimoNarrativeEnding(candidate) {
				paragraphCut = index
			}
		}
		if !strings.ContainsRune("。！？!?….；;", runes[index]) {
			continue
		}
		if cut, ok := completeMimoBridgeSentenceCut(runes, index, maxRunes); ok {
			sentenceCut = cut
		}
	}
	cut := max(paragraphCut, sentenceCut)
	if cut <= 0 {
		return "", false
	}
	fitted := strings.TrimSpace(string(runes[:cut]))
	return fitted, fitted != "" && hasCompleteMimoNarrativeEnding(fitted)
}

func fitMimoEventBridgePrefix(content string, maxRunes int) (string, bool) {
	runes := []rune(strings.TrimSpace(content))
	if maxRunes <= 0 || len(runes) <= maxRunes {
		return strings.TrimSpace(content), hasCompleteMimoNarrativeEnding(content)
	}
	cut := -1
	for index := 0; index < maxRunes && index < len(runes); index++ {
		if strings.ContainsRune("。！？!?…", runes[index]) {
			if boundary, ok := completeMimoBridgeSentenceCut(runes, index, maxRunes); ok {
				cut = boundary
			}
		}
	}
	if cut < 1 {
		return "", false
	}
	fitted := strings.TrimSpace(string(runes[:cut]))
	return fitted, fitted != "" && hasCompleteMimoNarrativeEnding(fitted)
}

func completeMimoBridgeSentenceCut(runes []rune, punctuationIndex, maxRunes int) (int, bool) {
	cut := punctuationIndex + 1
	for cut < len(runes) && strings.ContainsRune("\"'”’」』）)]】》", runes[cut]) {
		if cut >= maxRunes {
			return 0, false
		}
		cut++
	}
	return cut, cut <= maxRunes
}
