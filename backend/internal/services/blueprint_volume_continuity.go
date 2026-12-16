package services

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

type blueprintVolumeArcContinuity struct {
	VolumeNum    int             `json:"volume_num"`
	Title        string          `json:"title"`
	ChapterStart int             `json:"chapter_start"`
	ChapterEnd   int             `json:"chapter_end"`
	OpeningState string          `json:"opening_state"`
	Mission      string          `json:"mission"`
	Turning      json.RawMessage `json:"turning_points"`
	Climax       string          `json:"climax"`
	EndState     string          `json:"end_state"`
	Handoff      string          `json:"handoff_to_next"`
}

type blueprintTimelineContinuity struct {
	VolumeNum         int    `json:"volume_num"`
	ChapterStart      int    `json:"chapter_start"`
	ChapterEnd        int    `json:"chapter_end"`
	OpeningState      string `json:"opening_state"`
	CausalProgression string `json:"causal_progression"`
	EndState          string `json:"end_state"`
}

// The ordinary architecture prefix is size-bounded and sorted by field name,
// so volume_arcs can fall out of it. This packet is assembled before that
// compaction and remains a separate hard contract in the provider prompt.
func blueprintArchitectureContinuityPromptPacket(
	stage blueprintArchitectureMicrostage,
	partial string,
	req blueprintHierarchyRequest,
) string {
	if stage.Target == "foreshadowing_ledger" {
		return blueprintClueContinuityPacket(stage, partial, req)
	}
	if stage.Target != "volume_arcs" && stage.Target != "global_timeline" {
		return "（当前阶段不涉及卷边界。）"
	}
	arcs, _ := decodeBlueprintVolumeArcs(partial)
	planned, err := plannedBlueprintVolumeRanges(req.VolumeCount, req.FirstChapter, req.LastChapter)
	if err != nil {
		return fmt.Sprintf(`{"error":%q}`, err.Error())
	}
	packet := map[string]interface{}{
		"exact_volume_ranges": planned,
	}
	if stage.Target == "global_timeline" {
		packet["committed_volume_arcs"] = arcs
	} else {
		packet["current_volume_num"] = stage.VolumeStart
		if stage.VolumeStart > 0 && stage.VolumeStart <= len(planned) {
			packet["current_exact_range"] = planned[stage.VolumeStart-1]
		}
		if stage.VolumeStart > 1 {
			for _, arc := range arcs {
				if arc.VolumeNum == stage.VolumeStart-1 {
					packet["previous_volume_arc_complete"] = arc
					break
				}
			}
		} else {
			packet["first_volume_rule"] = "opening_state describes the actual story opening and cannot be empty"
		}
	}
	encoded, err := json.Marshal(packet)
	if err != nil {
		return fmt.Sprintf(`{"error":%q}`, err.Error())
	}
	return string(encoded)
}

// The alphabetically compacted prefix often ends at "characters". Bind the
// clue to the actual setup and payoff arcs before that compaction. Sending
// only those two arcs keeps the cost independent of the number of volumes.
func blueprintClueContinuityPacket(stage blueprintArchitectureMicrostage, partial string, req blueprintHierarchyRequest) string {
	var history struct {
		Arcs  []blueprintVolumeArcContinuity `json:"volume_arcs"`
		Clues []map[string]json.RawMessage   `json:"foreshadowing_ledger"`
	}
	if json.Unmarshal([]byte(partial), &history) != nil || len(history.Arcs) == 0 {
		return "（尚未提交卷边界。）"
	}
	embed, resolve := fallbackForeshadowingChapters(max(0, stage.BatchIndex-1), stage.BatchCount, req)
	if blueprintHasShortTimelineRange(req) {
		embed, resolve = req.FirstChapter, req.LastChapter
	}
	arcs := make([]map[string]any, 0, 2)
	for _, arc := range history.Arcs {
		covers := func(ch int) bool { return arc.ChapterStart <= ch && ch <= arc.ChapterEnd }
		if !covers(embed) && !covers(resolve) {
			continue
		}
		arcs = append(arcs, map[string]any{
			"volume_num": arc.VolumeNum, "chapter_start": arc.ChapterStart, "chapter_end": arc.ChapterEnd,
			"opening_state":   truncatePromptRunesBalanced(arc.OpeningState, 360),
			"turning_points":  summariseJSON(arc.Turning, 700),
			"climax":          truncatePromptRunesBalanced(arc.Climax, 560),
			"end_state":       truncatePromptRunesBalanced(arc.EndState, 360),
			"handoff_to_next": truncatePromptRunesBalanced(arc.Handoff, 360),
		})
		if len(arcs) == 2 {
			break
		}
	}
	prior := make([]string, 0, min(len(history.Clues), 12))
	for _, item := range history.Clues[:min(len(history.Clues), 12)] {
		prior = append(prior, truncatePromptRunesBalanced(blueprintRawString(item, "content", "setup"), 100))
	}
	packet, _ := json.Marshal(map[string]any{"committed_clue_arcs": arcs, "prior_setups": prior})
	return string(packet)
}

func decodeBlueprintVolumeArcs(content string) ([]blueprintVolumeArcContinuity, error) {
	var object map[string]json.RawMessage
	if err := json.Unmarshal([]byte(content), &object); err != nil {
		return nil, err
	}
	var arcs []blueprintVolumeArcContinuity
	if err := json.Unmarshal(object["volume_arcs"], &arcs); err != nil {
		return nil, err
	}
	sort.Slice(arcs, func(i, j int) bool { return arcs[i].VolumeNum < arcs[j].VolumeNum })
	return arcs, nil
}

func normalizeBlueprintContinuityMicrostage(
	stage blueprintArchitectureMicrostage,
	content string,
	req blueprintHierarchyRequest,
	prefix []string,
) (string, error) {
	switch stage.Target {
	case "volume_arcs":
		return normalizeBlueprintVolumeOpeningStates(stage, content, prefix)
	case "global_timeline":
		return normalizeBlueprintGlobalTimeline(content, req, prefix)
	default:
		return content, nil
	}
}

func normalizeBlueprintVolumeOpeningStates(
	stage blueprintArchitectureMicrostage,
	content string,
	prefix []string,
) (string, error) {
	var object map[string]json.RawMessage
	if json.Unmarshal([]byte(content), &object) != nil {
		return content, nil
	}
	var arcs []map[string]json.RawMessage
	if json.Unmarshal(object["volume_arcs"], &arcs) != nil || len(arcs) == 0 {
		return content, nil
	}
	previousHandoff := ""
	if stage.VolumeStart > 1 {
		merged, err := mergeBlueprintArchitectureParts(prefix)
		if err != nil {
			return "", err
		}
		previous, err := decodeBlueprintVolumeArcs(merged)
		if err != nil {
			return "", fmt.Errorf("decode previous volume continuity: %w", err)
		}
		for _, arc := range previous {
			if arc.VolumeNum == stage.VolumeStart-1 {
				previousHandoff = strings.TrimSpace(arc.Handoff)
				break
			}
		}
		if previousHandoff == "" {
			return "", fmt.Errorf("volume %d has no committed previous handoff", stage.VolumeStart)
		}
	}
	for i, arc := range arcs {
		normalizedTurning, err := normalizeBlueprintNestedStringArray(arc["turning_points"])
		if err != nil {
			return "", fmt.Errorf("volume_arcs[%d] turning_points: %w", i, err)
		}
		arc["turning_points"] = normalizedTurning
		volumeNum, ok := blueprintRawInt(arc, "volume_num")
		if !ok {
			return content, nil
		}
		if volumeNum > 1 {
			if i > 0 {
				previousHandoff = blueprintRawString(arcs[i-1], "handoff_to_next")
			}
			if strings.TrimSpace(previousHandoff) == "" {
				return "", fmt.Errorf("volume %d has no previous handoff", volumeNum)
			}
			opening, _ := json.Marshal(strings.TrimSpace(previousHandoff))
			arc["opening_state"] = opening
		}
	}
	encodedArcs, err := json.Marshal(arcs)
	if err != nil {
		return "", err
	}
	object["volume_arcs"] = encodedArcs
	encoded, err := json.Marshal(object)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

// Some OpenAI-compatible relays serialize a requested string array twice,
// producing ["[\"first\",\"second\"]"]. Expand only an exact nested JSON
// string array; ordinary bracket-leading prose remains untouched.
func normalizeBlueprintNestedStringArray(raw json.RawMessage) (json.RawMessage, error) {
	var items []string
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("must be a string array: %w", err)
	}
	normalized := make([]string, 0, len(items))
	for _, item := range items {
		item = strings.TrimSpace(item)
		if item == "" {
			return nil, fmt.Errorf("contains an empty item")
		}
		var nested []string
		if strings.HasPrefix(item, "[") && json.Unmarshal([]byte(item), &nested) == nil {
			for _, entry := range nested {
				entry = strings.TrimSpace(entry)
				if entry == "" {
					return nil, fmt.Errorf("contains an empty nested item")
				}
				normalized = append(normalized, entry)
			}
			continue
		}
		normalized = append(normalized, item)
	}
	encoded, err := json.Marshal(normalized)
	if err != nil {
		return nil, err
	}
	return encoded, nil
}

func normalizeBlueprintGlobalTimeline(
	content string,
	req blueprintHierarchyRequest,
	prefix []string,
) (string, error) {
	var object map[string]json.RawMessage
	if json.Unmarshal([]byte(content), &object) != nil {
		return content, nil
	}
	var proposed []map[string]json.RawMessage
	if json.Unmarshal(object["global_timeline"], &proposed) != nil {
		return content, nil
	}
	merged, err := mergeBlueprintArchitectureParts(prefix)
	if err != nil {
		return "", err
	}
	arcs, err := decodeBlueprintVolumeArcs(merged)
	if err != nil || len(arcs) != req.VolumeCount || len(proposed) != len(arcs) {
		return content, nil
	}
	byVolume := make(map[int]map[string]json.RawMessage, len(proposed))
	for i, item := range proposed {
		volumeNum, ok := blueprintRawInt(item, "volume_num")
		if !ok && i < len(arcs) {
			volumeNum = arcs[i].VolumeNum
		}
		if volumeNum > 0 && byVolume[volumeNum] == nil {
			byVolume[volumeNum] = item
		}
	}
	normalized := make([]blueprintTimelineContinuity, 0, len(arcs))
	for _, arc := range arcs {
		item := byVolume[arc.VolumeNum]
		if item == nil {
			return content, nil
		}
		progression := blueprintRawString(item, "causal_progression", "event", "summary")
		normalized = append(normalized, blueprintTimelineContinuity{
			VolumeNum: arc.VolumeNum, ChapterStart: arc.ChapterStart, ChapterEnd: arc.ChapterEnd,
			OpeningState: arc.OpeningState, CausalProgression: progression, EndState: arc.EndState,
		})
	}
	raw, err := json.Marshal(map[string]interface{}{"global_timeline": normalized})
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// global_timeline is a compact index over the already committed volume arcs,
// not an independent source of story facts. If a provider spends both bounded
// attempts on hidden reasoning, derive the index from those arcs so the exact
// ranges and boundary states cannot drift or block the whole blueprint.
func deriveBlueprintGlobalTimelineFromCommittedArcs(
	req blueprintHierarchyRequest,
	prefix []string,
) (string, error) {
	merged, err := mergeBlueprintArchitectureParts(prefix)
	if err != nil {
		return "", fmt.Errorf("merge committed architecture: %w", err)
	}
	arcs, err := decodeBlueprintVolumeArcs(merged)
	if err != nil {
		return "", fmt.Errorf("decode committed volume arcs: %w", err)
	}
	if len(arcs) == 0 || (req.VolumeCount > 0 && len(arcs) != req.VolumeCount) {
		return "", fmt.Errorf("committed volume arcs have %d items, want %d", len(arcs), req.VolumeCount)
	}
	packet, err := canonicalEntityPacketFromArchitecture(merged)
	if err != nil {
		return "", fmt.Errorf("decode canonical protagonist for global timeline: %w", err)
	}
	if strings.TrimSpace(packet.ProtagonistName) == "" {
		return "", fmt.Errorf("canonical protagonist is empty")
	}

	timeline := make([]blueprintTimelineContinuity, 0, len(arcs))
	for _, arc := range arcs {
		mission := truncatePromptRunesBalanced(strings.TrimSpace(arc.Mission), 650)
		climax := truncatePromptRunesBalanced(strings.TrimSpace(arc.Climax), 450)
		if mission == "" || climax == "" {
			return "", fmt.Errorf("volume %d lacks mission or climax for causal progression", arc.VolumeNum)
		}
		progression := fmt.Sprintf("%s在《%s》中推进%s；关键冲突收束于%s",
			packet.ProtagonistName, strings.TrimSpace(arc.Title), mission, climax)
		timeline = append(timeline, blueprintTimelineContinuity{
			VolumeNum: arc.VolumeNum, ChapterStart: arc.ChapterStart, ChapterEnd: arc.ChapterEnd,
			OpeningState:      arc.OpeningState,
			CausalProgression: truncatePromptRunesBalanced(progression, 1_200),
			EndState:          arc.EndState,
		})
	}
	raw, err := json.Marshal(map[string]interface{}{"global_timeline": timeline})
	if err != nil {
		return "", fmt.Errorf("encode derived global timeline: %w", err)
	}
	result := string(raw)
	if err := validateBlueprintGlobalTimeline(result, req); err != nil {
		return "", err
	}
	var architecture map[string]json.RawMessage
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal([]byte(merged), &architecture); err != nil {
		return "", err
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return "", err
	}
	if err := validateBlueprintTimelineAgainstVolumeArcs(
		envelope["global_timeline"], architecture["volume_arcs"],
	); err != nil {
		return "", err
	}
	return result, nil
}

func validateBlueprintGlobalTimeline(content string, req blueprintHierarchyRequest) error {
	var object map[string]json.RawMessage
	if err := json.Unmarshal([]byte(content), &object); err != nil {
		return fmt.Errorf("global_timeline is invalid: %w", err)
	}
	var entries []blueprintTimelineContinuity
	if err := json.Unmarshal(object["global_timeline"], &entries); err != nil {
		return fmt.Errorf("global_timeline must be an array of volume boundary objects: %w", err)
	}
	if len(entries) == 0 || len(entries) > 10 {
		return fmt.Errorf("global_timeline has %d items, want 1..10", len(entries))
	}
	if req.VolumeCount > 0 && len(entries) != req.VolumeCount {
		return fmt.Errorf("global_timeline has %d items, want %d", len(entries), req.VolumeCount)
	}
	planned, err := plannedBlueprintVolumeRanges(req.VolumeCount, req.FirstChapter, req.LastChapter)
	if err != nil && req.VolumeCount > 0 {
		return err
	}
	for i, entry := range entries {
		if entry.VolumeNum != i+1 {
			return fmt.Errorf("global_timeline[%d] volume_num=%d, want %d", i, entry.VolumeNum, i+1)
		}
		if req.VolumeCount > 0 && (entry.ChapterStart != planned[i]["chapter_start"] || entry.ChapterEnd != planned[i]["chapter_end"]) {
			return fmt.Errorf("global_timeline[%d] range %d-%d does not match exact planned range %d-%d",
				i, entry.ChapterStart, entry.ChapterEnd, planned[i]["chapter_start"], planned[i]["chapter_end"])
		}
		for name, value := range map[string]string{
			"opening_state": entry.OpeningState, "causal_progression": entry.CausalProgression, "end_state": entry.EndState,
		} {
			if strings.TrimSpace(value) == "" {
				return fmt.Errorf("global_timeline[%d] missing %s", i, name)
			}
		}
	}
	return nil
}

func validateBlueprintTimelineAgainstVolumeArcs(timelineRaw, arcsRaw json.RawMessage) error {
	var timeline []blueprintTimelineContinuity
	var arcs []blueprintVolumeArcContinuity
	if err := json.Unmarshal(timelineRaw, &timeline); err != nil {
		return fmt.Errorf("decode global_timeline continuity: %w", err)
	}
	if err := json.Unmarshal(arcsRaw, &arcs); err != nil {
		return fmt.Errorf("decode volume_arcs continuity: %w", err)
	}
	if len(timeline) != len(arcs) {
		return fmt.Errorf("global_timeline has %d items, want one for each of %d volume arcs", len(timeline), len(arcs))
	}
	for i := range arcs {
		if timeline[i].VolumeNum != arcs[i].VolumeNum || timeline[i].ChapterStart != arcs[i].ChapterStart ||
			timeline[i].ChapterEnd != arcs[i].ChapterEnd || strings.TrimSpace(timeline[i].OpeningState) != strings.TrimSpace(arcs[i].OpeningState) ||
			strings.TrimSpace(timeline[i].EndState) != strings.TrimSpace(arcs[i].EndState) {
			return fmt.Errorf("global_timeline[%d] does not exactly match volume_arcs[%d] boundary state", i, i)
		}
	}
	return nil
}
