package services

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

type constitutionRuleEntry struct {
	Rule   string `json:"rule"`
	Reason string `json:"reason"`
}

func rawJSONToStringSlice(raw json.RawMessage) ([]string, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil, fmt.Errorf("decode string list: %w", err)
	}
	items := make([]string, 0)
	appendValue := func(value string) {
		text := strings.TrimSpace(value)
		if text != "" {
			items = append(items, text)
		}
	}
	switch v := decoded.(type) {
	case []interface{}:
		for index, item := range v {
			text, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("string list item %d must be a string", index)
			}
			appendValue(text)
		}
	case string:
		normalized := strings.NewReplacer("；", ";", "，", ",", "、", ",").Replace(v)
		for _, part := range strings.FieldsFunc(normalized, func(r rune) bool { return r == ';' || r == ',' || r == '\n' }) {
			appendValue(part)
		}
	case nil:
		return nil, nil
	default:
		return nil, fmt.Errorf("string list must be an array or string, got %T", decoded)
	}
	return items, nil
}

func mergeConstitutionRuleJSON(existingRaw, incomingRaw json.RawMessage) (json.RawMessage, error) {
	merged := make([]constitutionRuleEntry, 0)
	indexByRule := map[string]int{}
	appendRule := func(rule, reason string) {
		normalizedRule := strings.TrimSpace(rule)
		if normalizedRule == "" {
			return
		}
		normalizedReason := strings.TrimSpace(reason)
		key := strings.ToLower(normalizedRule)
		if idx, ok := indexByRule[key]; ok {
			if merged[idx].Reason == "" && normalizedReason != "" {
				merged[idx].Reason = normalizedReason
			}
			return
		}
		indexByRule[key] = len(merged)
		merged = append(merged, constitutionRuleEntry{Rule: normalizedRule, Reason: normalizedReason})
	}
	mergeRaw := func(source string, raw json.RawMessage) error {
		trimmedRaw := bytes.TrimSpace(raw)
		if len(trimmedRaw) == 0 || bytes.Equal(trimmedRaw, []byte("null")) {
			return nil
		}
		var decoded []json.RawMessage
		if err := json.Unmarshal(raw, &decoded); err != nil {
			return fmt.Errorf("decode %s constitution rules: %w", source, err)
		}
		for index, item := range decoded {
			trimmed := bytes.TrimSpace(item)
			if len(trimmed) == 0 {
				return fmt.Errorf("%s constitution rule %d is empty", source, index)
			}
			if trimmed[0] == '"' {
				var rule string
				if err := json.Unmarshal(trimmed, &rule); err != nil {
					return fmt.Errorf("decode %s constitution rule %d: %w", source, index, err)
				}
				appendRule(rule, "")
				continue
			}
			var entry constitutionRuleEntry
			if err := json.Unmarshal(trimmed, &entry); err != nil {
				return fmt.Errorf("decode %s constitution rule %d: %w", source, index, err)
			}
			if strings.TrimSpace(entry.Rule) == "" {
				return fmt.Errorf("%s constitution rule %d has an empty rule", source, index)
			}
			appendRule(entry.Rule, entry.Reason)
		}
		return nil
	}
	if err := mergeRaw("existing", existingRaw); err != nil {
		return nil, err
	}
	if err := mergeRaw("incoming", incomingRaw); err != nil {
		return nil, err
	}
	if len(merged) == 0 {
		return json.RawMessage(`[]`), nil
	}
	out, err := json.Marshal(merged)
	if err != nil {
		return nil, fmt.Errorf("encode merged constitution rules: %w", err)
	}
	return out, nil
}

func mergeStringListJSON(existingRaw, incomingRaw json.RawMessage) (json.RawMessage, error) {
	merged := make([]string, 0)
	seen := map[string]bool{}
	appendList := func(items []string) {
		for _, item := range items {
			text := strings.TrimSpace(item)
			if text == "" {
				continue
			}
			key := strings.ToLower(text)
			if seen[key] {
				continue
			}
			seen[key] = true
			merged = append(merged, text)
		}
	}
	existing, err := rawJSONToStringSlice(existingRaw)
	if err != nil {
		return nil, fmt.Errorf("decode existing string list: %w", err)
	}
	incoming, err := rawJSONToStringSlice(incomingRaw)
	if err != nil {
		return nil, fmt.Errorf("decode incoming string list: %w", err)
	}
	appendList(existing)
	appendList(incoming)
	if len(merged) == 0 {
		return json.RawMessage(`[]`), nil
	}
	out, err := json.Marshal(merged)
	if err != nil {
		return nil, fmt.Errorf("encode merged string list: %w", err)
	}
	return out, nil
}
