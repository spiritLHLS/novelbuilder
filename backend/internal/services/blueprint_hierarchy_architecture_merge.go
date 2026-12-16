package services

import (
	"encoding/json"
	"fmt"
	"strings"
)

var blueprintStorySpineBeatOrder = [...]string{
	"story_spine_origin",
	"story_spine_escalation",
	"story_spine_midpoint",
	"story_spine_cost",
	"story_spine_aftermath",
}

func blueprintStorySpineBeatLabel(key string) string {
	switch key {
	case "story_spine_origin":
		return "起因"
	case "story_spine_escalation":
		return "递进转折"
	case "story_spine_midpoint":
		return "不可逆中点"
	case "story_spine_cost":
		return "终局代价"
	case "story_spine_aftermath":
		return "余波"
	default:
		return ""
	}
}

func blueprintArchitectureArrayField(key string) bool {
	switch key {
	case "themes", "central_conflicts", "non_negotiable_payoffs", "continuity_invariants",
		"power_and_resource_rules", "forbidden_shortcuts", "characters", "relation_graph",
		"character_arc_invariants", "global_timeline", "volume_arcs", "range_checks",
		"foreshadowing_ledger", "payoff_distribution_checks":
		return true
	default:
		return false
	}
}

func mergeBlueprintJSONArray(a, b json.RawMessage) (json.RawMessage, error) {
	var left, right []json.RawMessage
	if err := json.Unmarshal(a, &left); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &right); err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(left)+len(right))
	result := make([]json.RawMessage, 0, len(left)+len(right))
	for _, item := range append(left, right...) {
		var canonical interface{}
		if err := json.Unmarshal(item, &canonical); err != nil {
			return nil, err
		}
		raw, err := json.Marshal(canonical)
		if err != nil {
			return nil, err
		}
		if !seen[string(raw)] {
			seen[string(raw)] = true
			result = append(result, raw)
		}
	}
	return json.Marshal(result)
}

func mergeBlueprintArchitectureParts(parts []string) (string, error) {
	merged := make(map[string]json.RawMessage)
	spineBeats := make(map[string]string, len(blueprintStorySpineBeatOrder))
	for i, part := range parts {
		var object map[string]json.RawMessage
		if err := json.Unmarshal([]byte(part), &object); err != nil {
			return "", fmt.Errorf("part %d: %w", i+1, err)
		}
		for key, value := range object {
			if blueprintStorySpineBeatLabel(key) != "" {
				var beat string
				if err := json.Unmarshal(value, &beat); err != nil || strings.TrimSpace(beat) == "" {
					return "", fmt.Errorf("part %d: invalid story-spine beat %q", i+1, key)
				}
				if _, exists := spineBeats[key]; exists {
					return "", fmt.Errorf("story-spine beat %q appears in multiple parts", key)
				}
				spineBeats[key] = strings.TrimSpace(beat)
				continue
			}
			if previous, exists := merged[key]; exists {
				if !blueprintArchitectureArrayField(key) {
					return "", fmt.Errorf("architecture field %q appears in multiple parts", key)
				}
				combined, err := mergeBlueprintJSONArray(previous, value)
				if err != nil {
					return "", fmt.Errorf("merge architecture array %q: %w", key, err)
				}
				merged[key] = combined
				continue
			}
			merged[key] = value
		}
	}
	if len(spineBeats) > 0 {
		if _, exists := merged["story_spine"]; exists {
			return "", fmt.Errorf("story_spine cannot coexist with story-spine microbeats")
		}
		lines := make([]string, 0, len(spineBeats))
		for _, key := range blueprintStorySpineBeatOrder {
			if beat, ok := spineBeats[key]; ok {
				lines = append(lines, blueprintStorySpineBeatLabel(key)+"："+beat)
			}
		}
		raw, err := json.Marshal(strings.Join(lines, "\n"))
		if err != nil {
			return "", err
		}
		merged["story_spine"] = raw
	}
	raw, err := json.Marshal(merged)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}
