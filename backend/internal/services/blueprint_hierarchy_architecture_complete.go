package services

import (
	"encoding/json"
	"fmt"
	"strings"
)

func validateBlueprintArchitectureComplete(content string, volumeCount int) error {
	return validateBlueprintArchitectureCompleteForRequest(content, blueprintHierarchyRequest{VolumeCount: volumeCount})
}

func validateBlueprintArchitectureCompleteForRequest(content string, req blueprintHierarchyRequest) error {
	for _, macro := range []string{"core", "world", "characters", "timeline", "foreshadowing"} {
		if err := validateBlueprintArchitecturePart(macro, content, req.VolumeCount); err != nil {
			return err
		}
	}
	if req.FirstChapter > 0 {
		var envelope struct {
			VolumeArcs []struct {
				ChapterStart int `json:"chapter_start"`
				ChapterEnd   int `json:"chapter_end"`
			} `json:"volume_arcs"`
		}
		if err := json.Unmarshal([]byte(content), &envelope); err != nil || len(envelope.VolumeArcs) == 0 {
			return fmt.Errorf("volume_arcs cannot be decoded for range validation")
		}
		if envelope.VolumeArcs[0].ChapterStart != req.FirstChapter || envelope.VolumeArcs[len(envelope.VolumeArcs)-1].ChapterEnd != req.LastChapter {
			return fmt.Errorf("volume_arcs must cover exact range %d-%d", req.FirstChapter, req.LastChapter)
		}
	}
	if req.RequireCanonicalEntities {
		if err := validateCanonicalEntityArchitecture(content, req); err != nil {
			return err
		}
	}
	return nil
}

func validateBlueprintArchitecturePart(stage, content string, volumeCount int) error {
	var object map[string]json.RawMessage
	if err := json.Unmarshal([]byte(content), &object); err != nil {
		return fmt.Errorf("invalid JSON: %w", err)
	}
	required := map[string][]string{
		"core":          {"story_spine", "themes", "central_conflicts", "ending_logic", "non_negotiable_payoffs"},
		"world":         {"world_bible", "continuity_invariants", "power_and_resource_rules", "forbidden_shortcuts"},
		"characters":    {"characters", "relation_graph", "character_arc_invariants"},
		"timeline":      {"global_timeline", "volume_arcs"},
		"foreshadowing": {"foreshadowing_ledger", "payoff_distribution_checks"},
	}[stage]
	for _, key := range required {
		value, ok := object[key]
		if !ok || len(value) == 0 || string(value) == "null" {
			return fmt.Errorf("missing required field %q", key)
		}
	}
	if stage == "timeline" {
		var arcs []blueprintVolumeArcContinuity
		if err := json.Unmarshal(object["volume_arcs"], &arcs); err != nil {
			return fmt.Errorf("volume_arcs must be an array: %w", err)
		}
		if len(arcs) != volumeCount {
			return fmt.Errorf("volume_arcs has %d items, want %d", len(arcs), volumeCount)
		}
		for i, arc := range arcs {
			if arc.VolumeNum != i+1 {
				return fmt.Errorf("volume_arcs[%d] volume_num=%d, want %d", i, arc.VolumeNum, i+1)
			}
			if arc.ChapterStart <= 0 || arc.ChapterEnd < arc.ChapterStart {
				return fmt.Errorf("volume_arcs[%d] has invalid chapter range", i)
			}
			if i > 0 && arc.ChapterStart != arcs[i-1].ChapterEnd+1 {
				return fmt.Errorf("volume_arcs[%d] is not contiguous", i)
			}
			if strings.TrimSpace(arc.Title) == "" || strings.TrimSpace(arc.OpeningState) == "" || strings.TrimSpace(arc.Mission) == "" || strings.TrimSpace(arc.Climax) == "" || strings.TrimSpace(arc.EndState) == "" || strings.TrimSpace(arc.Handoff) == "" {
				return fmt.Errorf("volume_arcs[%d] has empty required narrative field", i)
			}
			if i > 0 && strings.TrimSpace(arc.OpeningState) != strings.TrimSpace(arcs[i-1].Handoff) {
				return fmt.Errorf("volume_arcs[%d] opening_state does not match previous handoff_to_next", i)
			}
		}
		if err := validateBlueprintVolumeArcNarratives(arcs); err != nil {
			return err
		}
		if err := validateBlueprintTimelineAgainstVolumeArcs(object["global_timeline"], object["volume_arcs"]); err != nil {
			return err
		}
	}
	return nil
}
