package services

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/novelbuilder/backend/internal/gateway"
)

func requestChapterStateSettlement(
	ctx context.Context,
	request gateway.ChatRequest,
	chat chapterStateSettlementChat,
) (chapterStateSettlement, error) {
	if chat == nil {
		return chapterStateSettlement{}, fmt.Errorf("state settlement LLM is not configured")
	}
	request.SessionID = ""
	var lastErr error
	maxAttempts := ProjectGenerationSettingsFromContext(ctx).Recovery.StateSettlementAttempts
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return chapterStateSettlement{}, fmt.Errorf("state settlement canceled: %w", err)
		}
		attemptCtx, cancel := context.WithTimeout(gateway.WithoutSession(ctx), structuredLLMAttemptTimeout(ctx))
		resp, err := chat(attemptCtx, request)
		cancel()
		if err != nil {
			lastErr = fmt.Errorf("LLM attempt %d: %w", attempt, err)
			if stopStructuredRetry(err) {
				return chapterStateSettlement{}, fmt.Errorf("state settlement: %w", lastErr)
			}
			continue
		}
		if resp == nil || strings.TrimSpace(resp.Content) == "" {
			lastErr = fmt.Errorf("LLM attempt %d returned empty message content", attempt)
			continue
		}
		var settlement chapterStateSettlement
		if err := decodeChapterStateSettlement(resp.Content, &settlement); err != nil {
			lastErr = fmt.Errorf("parse attempt %d: %w", attempt, err)
			continue
		}
		return settlement, nil
	}
	return chapterStateSettlement{}, fmt.Errorf(
		"state settlement failed after %d independent attempts: %w",
		maxAttempts, lastErr,
	)
}

// An immediate structured-output retry cannot fix an exhausted provider
// sequence. It may even turn the real failure into a cooldown that refunds
// the durable task attempt. Leave provider pacing to the queue.
func stopStructuredRetry(err error) bool {
	return gateway.IsProviderFailoverExhausted(err) || taskErrorPreservesAttempt(err) ||
		taskErrorPausesTask(err) || taskErrorStopsAutomaticRetry(err)
}

func settlementCharacterCandidate(
	name string, profile json.RawMessage, chapterNum int, content string, allowReference bool,
) bool {
	name = strings.TrimSpace(name)
	if name == "" || (!allowReference && characterImportedFromReference(profile)) || !strings.Contains(content, name) {
		return false
	}
	var metadata struct {
		FirstAppearanceChapter int `json:"first_appearance_chapter"`
	}
	if len(profile) > 0 {
		_ = json.Unmarshal(profile, &metadata)
	}
	if metadata.FirstAppearanceChapter > 0 && chapterNum < metadata.FirstAppearanceChapter {
		return false
	}
	if utf8.RuneCountInString(name) != 1 {
		return true
	}
	nameRune := []rune(name)[0]
	contentRunes := []rune(content)
	for index, value := range contentRunes {
		if value != nameRune {
			continue
		}
		previousLetter := index > 0 && unicode.IsLetter(contentRunes[index-1])
		nextLetter := index+1 < len(contentRunes) && unicode.IsLetter(contentRunes[index+1])
		if !previousLetter && !nextLetter {
			return true
		}
	}
	return false
}

func decodeChapterStateSettlement(content string, settlement *chapterStateSettlement) error {
	if settlement == nil {
		return fmt.Errorf("settlement target is required")
	}
	raw := extractJSON(content)
	if err := decodeCompleteChapterStateSettlement(raw, settlement); err == nil {
		return nil
	}
	repaired := stripJSONIntertokenNoise(raw)
	if err := decodeCompleteChapterStateSettlement(repaired, settlement); err == nil {
		return nil
	}
	return decodeCompleteChapterStateSettlement(insertMissingJSONValueSeparators(repaired), settlement)
}

func decodeCompleteChapterStateSettlement(raw string, settlement *chapterStateSettlement) error {
	var decoded chapterStateSettlement
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		return err
	}
	if decoded.CharacterStates == nil || decoded.PlantedForeshadowings == nil || decoded.ResolvedForeshadowings == nil {
		return fmt.Errorf("state settlement response is missing required arrays")
	}
	*settlement = decoded
	return nil
}

type settlementJSONToken struct {
	start      int
	end        int
	valueStart bool
	valueEnd   bool
}

func insertMissingJSONValueSeparators(raw string) string {
	tokens := settlementJSONTokens(raw)
	if len(tokens) < 2 {
		return raw
	}
	var repaired strings.Builder
	repaired.Grow(len(raw) + len(tokens)/2)
	last := 0
	for index := 1; index < len(tokens); index++ {
		previous, current := tokens[index-1], tokens[index]
		if !previous.valueEnd || !current.valueStart || strings.TrimSpace(raw[previous.end:current.start]) != "" {
			continue
		}
		repaired.WriteString(raw[last:previous.end])
		repaired.WriteByte(',')
		last = previous.end
	}
	if last == 0 {
		return raw
	}
	repaired.WriteString(raw[last:])
	return repaired.String()
}

func settlementJSONTokens(raw string) []settlementJSONToken {
	tokens := make([]settlementJSONToken, 0, len(raw)/4)
	for index := 0; index < len(raw); {
		if strings.ContainsRune(" \t\r\n", rune(raw[index])) {
			index++
			continue
		}
		start := index
		switch raw[index] {
		case '"':
			index++
			escaped := false
			for index < len(raw) {
				current := raw[index]
				index++
				if escaped {
					escaped = false
					continue
				}
				if current == '\\' {
					escaped = true
				} else if current == '"' {
					break
				}
			}
			tokens = append(tokens, settlementJSONToken{start: start, end: index, valueStart: true, valueEnd: true})
		case '{', '[':
			index++
			tokens = append(tokens, settlementJSONToken{start: start, end: index, valueStart: true})
		case '}', ']':
			index++
			tokens = append(tokens, settlementJSONToken{start: start, end: index, valueEnd: true})
		case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
			index++
			for index < len(raw) && strings.ContainsRune("0123456789+-.eE", rune(raw[index])) {
				index++
			}
			tokens = append(tokens, settlementJSONToken{start: start, end: index, valueStart: true, valueEnd: true})
		default:
			matched := false
			for _, literal := range []string{"true", "false", "null"} {
				if strings.HasPrefix(raw[index:], literal) {
					index += len(literal)
					tokens = append(tokens, settlementJSONToken{start: start, end: index, valueStart: true, valueEnd: true})
					matched = true
					break
				}
			}
			if !matched {
				index++
				tokens = append(tokens, settlementJSONToken{start: start, end: index})
			}
		}
	}
	return tokens
}

func stripJSONIntertokenNoise(raw string) string {
	var repaired strings.Builder
	repaired.Grow(len(raw))
	inString, escaped := false, false
	for i := 0; i < len(raw); {
		if inString {
			current := raw[i]
			repaired.WriteByte(current)
			i++
			if escaped {
				escaped = false
				continue
			}
			if current == '\\' {
				escaped = true
			} else if current == '"' {
				inString = false
			}
			continue
		}
		if raw[i] == '"' {
			inString = true
			repaired.WriteByte(raw[i])
			i++
			continue
		}
		matchedLiteral := false
		for _, literal := range []string{"true", "false", "null"} {
			if strings.HasPrefix(raw[i:], literal) {
				repaired.WriteString(literal)
				i += len(literal)
				matchedLiteral = true
				break
			}
		}
		if matchedLiteral {
			continue
		}
		current := raw[i]
		if strings.ContainsRune("{}[]:,+-.0123456789eE \t\r\n", rune(current)) {
			repaired.WriteByte(current)
			i++
			continue
		}
		_, size := utf8.DecodeRuneInString(raw[i:])
		if size <= 0 {
			size = 1
		}
		i += size
	}
	return repaired.String()
}
