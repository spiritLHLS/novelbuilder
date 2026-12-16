package services

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

func (s *BlueprintService) reduceBlueprintVolumeBatches(ctx context.Context, projectID string, batches []string) (string, error) {
	current := append([]string(nil), batches...)
	for round := 0; round < 4; round++ {
		rawItems := make([]json.RawMessage, 0, len(current))
		allValid := true
		for _, item := range current {
			if !json.Valid([]byte(item)) {
				allValid = false
				break
			}
			rawItems = append(rawItems, json.RawMessage(item))
		}
		if encoded, err := json.Marshal(rawItems); allValid && err == nil && utf8.RuneCount(encoded) <= 50_000 {
			return string(encoded), nil
		}
		groups := groupBlueprintStringsByRunes(current, 36_000)
		next := make([]string, 0, len(groups))
		for i, group := range groups {
			prompt := fmt.Sprintf(`你是长篇小说分卷连续性编辑。完整校验并压缩第 %d/%d 组分卷批次，优先交付可解析、可执行的 JSON；不要输出思考过程。
只返回 JSON：{"volumes":[{"volume_num":1,"title":"","chapter_start":1,"chapter_end":10,"opening_state":"","core_promise":"","climax":"","end_state":"","major_turning_points":[],"character_progressions":[],"foreshadowing_actions":[],"continuity_handoff":""}],"cross_volume_checks":[]}
必须原样保留每卷编号和章节边界，保留不可替换的因果转折、人物代价、伏笔操作和卷末交接状态；只删除重复修辞。

分卷批次：
%s`, i+1, len(groups), group)
			reduced, err := s.callBlueprintHierarchyJSON(
				ctx, projectID, "blueprint_volume_reduce", prompt,
				blueprintHierarchyPostPlanTokens,
			)
			if err != nil {
				return "", fmt.Errorf("reduce blueprint volume batches round %d group %d/%d: %w", round+1, i+1, len(groups), err)
			}
			next = append(next, reduced)
		}
		if len(next) >= len(current) && totalBlueprintRunes(next) >= totalBlueprintRunes(current) {
			return "", fmt.Errorf("blueprint volume reduction did not converge")
		}
		current = next
	}
	return "", fmt.Errorf("blueprint volume reduction exceeded maximum rounds")
}

type deterministicBlueprintVolume struct {
	VolumeNum    int
	Title        string
	ChapterStart int
	ChapterEnd   int
	OpeningState string
	CorePromise  string
	Climax       string
	EndState     string
	Handoff      string
}

type deterministicBlueprintCharacter struct {
	Name     string          `json:"name"`
	RoleType string          `json:"role_type"`
	Profile  json.RawMessage `json:"profile"`
}

type deterministicBlueprintForeshadowing struct {
	Content               string `json:"content"`
	EmbedMethod           string `json:"embed_method"`
	PlannedEmbedChapter   int    `json:"planned_embed_chapter"`
	PlannedResolveChapter int    `json:"planned_resolve_chapter"`
	Priority              int    `json:"priority"`
}

type deterministicBlueprintVolumeBatchItem struct {
	VolumeNum             int             `json:"volume_num"`
	Title                 string          `json:"title"`
	ChapterStart          int             `json:"chapter_start"`
	ChapterEnd            int             `json:"chapter_end"`
	OpeningState          string          `json:"opening_state"`
	CorePromise           string          `json:"core_promise"`
	Climax                string          `json:"climax"`
	EndState              string          `json:"end_state"`
	MajorTurningPoints    json.RawMessage `json:"major_turning_points"`
	CharacterProgressions json.RawMessage `json:"character_progressions"`
	ForeshadowingActions  json.RawMessage `json:"foreshadowing_actions"`
	ContinuityHandoff     string          `json:"continuity_handoff"`
}

func deterministicBlueprintVolumeBatchFromArchitecture(architecture string, expected []map[string]int) (string, error) {
	var envelope struct {
		VolumeArcs []map[string]json.RawMessage `json:"volume_arcs"`
	}
	if err := json.Unmarshal([]byte(architecture), &envelope); err != nil {
		return "", fmt.Errorf("decode architecture volume batch fallback: %w", err)
	}
	byVolume := make(map[int]map[string]json.RawMessage, len(envelope.VolumeArcs))
	for _, arc := range envelope.VolumeArcs {
		volumeNum, ok := blueprintRawInt(arc, "volume_num")
		if !ok || volumeNum <= 0 || byVolume[volumeNum] != nil {
			continue
		}
		byVolume[volumeNum] = arc
	}
	items := make([]deterministicBlueprintVolumeBatchItem, 0, len(expected))
	for _, want := range expected {
		volumeNum := want["volume_num"]
		arc := byVolume[volumeNum]
		if arc == nil {
			return "", fmt.Errorf("architecture is missing volume arc %d", volumeNum)
		}
		item := deterministicBlueprintVolumeBatchItem{
			VolumeNum:             volumeNum,
			Title:                 blueprintRawString(arc, "title"),
			ChapterStart:          want["chapter_start"],
			ChapterEnd:            want["chapter_end"],
			OpeningState:          blueprintRawString(arc, "opening_state"),
			CorePromise:           blueprintRawString(arc, "core_promise", "mission"),
			Climax:                blueprintRawString(arc, "climax"),
			EndState:              blueprintRawString(arc, "end_state"),
			MajorTurningPoints:    blueprintJSONArrayOrEmpty(arc["turning_points"]),
			CharacterProgressions: json.RawMessage(`[]`),
			ForeshadowingActions:  json.RawMessage(`[]`),
			ContinuityHandoff:     blueprintRawString(arc, "continuity_handoff", "handoff_to_next"),
		}
		items = append(items, item)
	}
	encoded, err := json.Marshal(map[string]interface{}{
		"volumes": items, "batch_continuity_checks": []string{},
	})
	if err != nil {
		return "", fmt.Errorf("encode deterministic volume batch fallback: %w", err)
	}
	return string(encoded), nil
}

func blueprintJSONArrayOrEmpty(raw json.RawMessage) json.RawMessage {
	var items []interface{}
	if len(raw) > 0 && json.Unmarshal(raw, &items) == nil && items != nil {
		return raw
	}
	var text string
	if len(raw) > 0 && json.Unmarshal(raw, &text) == nil && strings.TrimSpace(text) != "" {
		encoded, err := json.Marshal([]string{strings.TrimSpace(text)})
		if err == nil {
			return encoded
		}
	}
	return json.RawMessage(`[]`)
}

func synthesizeBlueprintFinalPayloadDeterministically(req blueprintHierarchyRequest, architecture string, volumeBatches []string) (string, error) {
	var arch map[string]json.RawMessage
	if err := json.Unmarshal([]byte(architecture), &arch); err != nil || arch == nil {
		return "", fmt.Errorf("decode architecture for deterministic final synthesis: %w", err)
	}
	if req.RequireCanonicalEntities {
		if err := validateCanonicalEntityArchitecture(architecture, req); err != nil {
			return "", fmt.Errorf("validate canonical blueprint entities: %w", err)
		}
	}
	volumes, err := deterministicBlueprintVolumesFromBatches(volumeBatches)
	if err != nil || len(volumes) == 0 {
		fallbackVolumes, fallbackErr := deterministicBlueprintVolumesFromArchitecture(arch["volume_arcs"])
		if fallbackErr != nil {
			if err != nil {
				return "", fmt.Errorf("decode volume batches: %w; architecture fallback failed: %v", err, fallbackErr)
			}
			return "", fmt.Errorf("decode architecture volume arcs: %w", fallbackErr)
		}
		volumes = fallbackVolumes
	}
	normalizeDeterministicBlueprintVolumeNarratives(volumes)
	if err := validateDeterministicBlueprintVolumes(req, volumes); err != nil {
		return "", err
	}
	characters, err := deterministicBlueprintCharacters(arch["characters"])
	if err != nil {
		return "", err
	}

	payload := map[string]interface{}{
		"master_outline":  deterministicBlueprintMasterOutline(arch, volumes),
		"volumes":         deterministicGeneratedVolumes(volumes),
		"relation_graph":  blueprintJSONOr(arch["relation_graph"], `[]`),
		"global_timeline": deterministicBlueprintGlobalTimeline(arch["global_timeline"], volumes),
		"foreshadowings":  deterministicBlueprintForeshadowings(arch, volumes, req),
		"characters":      characters,
		"world_bible":     blueprintJSONObjectOr(arch["world_bible"]),
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("encode deterministic final blueprint: %w", err)
	}
	var parsed generatedBlueprintPayload
	if err := json.Unmarshal(encoded, &parsed); err != nil {
		return "", fmt.Errorf("parse deterministic final blueprint: %w", err)
	}
	if err := normalizeGeneratedBlueprintForGeneration(&parsed, req.VolumeCount, req.FirstChapter, req.LastChapter); err != nil {
		return "", fmt.Errorf("validate deterministic final blueprint: %w", err)
	}
	normalized, err := json.Marshal(parsed)
	if err != nil {
		return "", fmt.Errorf("encode normalized deterministic final blueprint: %w", err)
	}
	return string(normalized), nil
}

func validateHierarchicalBlueprintFinalPayload(content string, req blueprintHierarchyRequest) error {
	parsed, _, _, err := parseGeneratedBlueprintContent(content)
	if err != nil {
		return err
	}
	return normalizeGeneratedBlueprintForGeneration(&parsed, req.VolumeCount, req.FirstChapter, req.LastChapter)
}

func deterministicBlueprintVolumesFromBatches(batches []string) ([]deterministicBlueprintVolume, error) {
	volumes := make([]deterministicBlueprintVolume, 0)
	for batchIndex, batch := range batches {
		var envelope struct {
			Volumes []struct {
				VolumeNum    int    `json:"volume_num"`
				Title        string `json:"title"`
				ChapterStart int    `json:"chapter_start"`
				ChapterEnd   int    `json:"chapter_end"`
				OpeningState string `json:"opening_state"`
				CorePromise  string `json:"core_promise"`
				Mission      string `json:"mission"`
				Climax       string `json:"climax"`
				EndState     string `json:"end_state"`
				Handoff      string `json:"continuity_handoff"`
				HandoffAlt   string `json:"handoff_to_next"`
			} `json:"volumes"`
		}
		if err := json.Unmarshal([]byte(batch), &envelope); err != nil {
			return nil, fmt.Errorf("batch %d: %w", batchIndex+1, err)
		}
		for _, item := range envelope.Volumes {
			volumes = append(volumes, deterministicBlueprintVolume{
				VolumeNum:    item.VolumeNum,
				Title:        strings.TrimSpace(item.Title),
				ChapterStart: item.ChapterStart,
				ChapterEnd:   item.ChapterEnd,
				OpeningState: strings.TrimSpace(item.OpeningState),
				CorePromise:  strings.TrimSpace(firstNonEmpty(item.CorePromise, item.Mission)),
				Climax:       strings.TrimSpace(item.Climax),
				EndState:     strings.TrimSpace(item.EndState),
				Handoff:      strings.TrimSpace(firstNonEmpty(item.Handoff, item.HandoffAlt)),
			})
		}
	}
	sort.Slice(volumes, func(i, j int) bool { return volumes[i].VolumeNum < volumes[j].VolumeNum })
	return volumes, nil
}

func deterministicBlueprintVolumesFromArchitecture(raw json.RawMessage) ([]deterministicBlueprintVolume, error) {
	var arcs []struct {
		VolumeNum    int    `json:"volume_num"`
		Title        string `json:"title"`
		ChapterStart int    `json:"chapter_start"`
		ChapterEnd   int    `json:"chapter_end"`
		OpeningState string `json:"opening_state"`
		Mission      string `json:"mission"`
		CorePromise  string `json:"core_promise"`
		Climax       string `json:"climax"`
		EndState     string `json:"end_state"`
		Handoff      string `json:"handoff_to_next"`
	}
	if err := json.Unmarshal(raw, &arcs); err != nil {
		return nil, err
	}
	volumes := make([]deterministicBlueprintVolume, 0, len(arcs))
	for _, arc := range arcs {
		volumes = append(volumes, deterministicBlueprintVolume{
			VolumeNum:    arc.VolumeNum,
			Title:        strings.TrimSpace(arc.Title),
			ChapterStart: arc.ChapterStart,
			ChapterEnd:   arc.ChapterEnd,
			OpeningState: strings.TrimSpace(arc.OpeningState),
			CorePromise:  strings.TrimSpace(firstNonEmpty(arc.CorePromise, arc.Mission)),
			Climax:       strings.TrimSpace(arc.Climax),
			EndState:     strings.TrimSpace(arc.EndState),
			Handoff:      strings.TrimSpace(arc.Handoff),
		})
	}
	sort.Slice(volumes, func(i, j int) bool { return volumes[i].VolumeNum < volumes[j].VolumeNum })
	return volumes, nil
}

func normalizeDeterministicBlueprintVolumeNarratives(volumes []deterministicBlueprintVolume) {
	for i := range volumes {
		volumes[i].Title = truncateBlueprintFinalNarrative(canonicalVolumeTitle(volumes[i].Title, i+1), 200)
		volumes[i].CorePromise = truncateBlueprintFinalNarrative(volumes[i].CorePromise, 800)
		volumes[i].Climax = truncateBlueprintFinalNarrative(volumes[i].Climax, 800)
		volumes[i].EndState = truncateBlueprintFinalNarrative(volumes[i].EndState, 800)
	}
}

func truncateBlueprintFinalNarrative(value string, limit int) string {
	value = strings.TrimSpace(value)
	if value == "" || limit <= 0 {
		return ""
	}
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	marker := []rune("……")
	if limit <= len(marker) {
		return string(runes[:limit])
	}
	payload := limit - len(marker)
	head := payload * 2 / 3
	tail := payload - head
	return strings.TrimSpace(string(runes[:head])) + string(marker) +
		strings.TrimSpace(string(runes[len(runes)-tail:]))
}

func validateDeterministicBlueprintVolumes(req blueprintHierarchyRequest, volumes []deterministicBlueprintVolume) error {
	if len(volumes) != req.VolumeCount {
		return fmt.Errorf("deterministic final blueprint has %d volumes, want %d", len(volumes), req.VolumeCount)
	}
	seen := make(map[int]bool, len(volumes))
	for i, volume := range volumes {
		wantNum := i + 1
		if volume.VolumeNum == 0 {
			volume.VolumeNum = wantNum
			volumes[i].VolumeNum = wantNum
		}
		if volume.VolumeNum != wantNum || seen[volume.VolumeNum] {
			return fmt.Errorf("deterministic final volume %d has volume_num=%d, want unique %d", i, volume.VolumeNum, wantNum)
		}
		seen[volume.VolumeNum] = true
		if volume.ChapterStart <= 0 || volume.ChapterEnd < volume.ChapterStart {
			return fmt.Errorf("deterministic final volume %d has invalid chapter range %d-%d", volume.VolumeNum, volume.ChapterStart, volume.ChapterEnd)
		}
		if i == 0 && volume.ChapterStart != req.FirstChapter {
			return fmt.Errorf("deterministic final first volume starts at %d, want %d", volume.ChapterStart, req.FirstChapter)
		}
		if i > 0 && volume.ChapterStart != volumes[i-1].ChapterEnd+1 {
			return fmt.Errorf("deterministic final volume %d is not contiguous", volume.VolumeNum)
		}
		if i == len(volumes)-1 && volume.ChapterEnd != req.LastChapter {
			return fmt.Errorf("deterministic final last volume ends at %d, want %d", volume.ChapterEnd, req.LastChapter)
		}
		for name, value := range map[string]string{
			"title": volume.Title, "opening_state": volume.OpeningState, "core_promise": volume.CorePromise,
			"climax": volume.Climax, "end_state": volume.EndState, "continuity_handoff": volume.Handoff,
		} {
			if strings.TrimSpace(value) == "" {
				return fmt.Errorf("deterministic final volume %d missing %s", volume.VolumeNum, name)
			}
		}
		if i > 0 && strings.TrimSpace(volume.OpeningState) != strings.TrimSpace(volumes[i-1].Handoff) {
			return fmt.Errorf("deterministic final volume %d opening_state does not match volume %d continuity_handoff", volume.VolumeNum, volume.VolumeNum-1)
		}
	}
	return nil
}

func deterministicGeneratedVolumes(volumes []deterministicBlueprintVolume) []generatedVolume {
	result := make([]generatedVolume, 0, len(volumes))
	for _, volume := range volumes {
		result = append(result, generatedVolume{
			Title:        volume.Title,
			ChapterStart: volume.ChapterStart,
			ChapterEnd:   volume.ChapterEnd,
			OpeningState: volume.OpeningState,
			CorePromise:  volume.CorePromise,
			Climax:       volume.Climax,
			EndState:     volume.EndState,
			Handoff:      volume.Handoff,
		})
	}
	return result
}

func deterministicBlueprintGlobalTimeline(raw json.RawMessage, volumes []deterministicBlueprintVolume) json.RawMessage {
	var entries []blueprintTimelineContinuity
	if json.Unmarshal(raw, &entries) != nil || len(entries) != len(volumes) {
		return json.RawMessage(`""`)
	}
	lines := make([]string, 0, len(volumes))
	for i, volume := range volumes {
		entry := entries[i]
		lines = append(lines, fmt.Sprintf(
			"第%d卷（第%d-%d章）：卷首状态：%s；因果推进：%s；卷末状态：%s",
			volume.VolumeNum, volume.ChapterStart, volume.ChapterEnd,
			volume.OpeningState, strings.TrimSpace(entry.CausalProgression), volume.EndState,
		))
	}
	encoded, err := json.Marshal(strings.Join(lines, "；"))
	if err != nil {
		return json.RawMessage(`""`)
	}
	return encoded
}

func deterministicBlueprintMasterOutline(arch map[string]json.RawMessage, volumes []deterministicBlueprintVolume) string {
	parts := make([]string, 0, len(volumes)+4)
	if packet, err := decodeBlueprintCanonicalEntityPacket(arch["canonical_entities"]); err == nil {
		parts = append(parts, fmt.Sprintf("实体锚点：唯一主角%s；主要舞台%s；当前欲望%s；核心限制%s。",
			packet.ProtagonistName, packet.PrimaryLocation, packet.ProtagonistWant, packet.ProtagonistConstraint))
	}
	for _, key := range []string{"story_spine", "ending_logic"} {
		if text := blueprintRawSummaryText(arch[key]); text != "" {
			parts = append(parts, text)
		}
	}
	if themes := blueprintRawSummaryText(arch["themes"]); themes != "" {
		parts = append(parts, "主题："+themes)
	}
	for _, volume := range volumes {
		parts = append(parts, fmt.Sprintf("第%d卷《%s》（第%d-%d章）：卷首状态：%s；本卷承诺：%s；高潮：%s；卷末状态：%s；交接状态：%s。",
			volume.VolumeNum, volume.Title, volume.ChapterStart, volume.ChapterEnd, volume.OpeningState,
			volume.CorePromise, volume.Climax, volume.EndState, volume.Handoff))
	}
	return strings.Join(parts, "\n")
}

func deterministicBlueprintCharacters(raw json.RawMessage) ([]deterministicBlueprintCharacter, error) {
	var items []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("decode deterministic blueprint characters: %w", err)
	}
	result := make([]deterministicBlueprintCharacter, 0, len(items))
	seen := make(map[string]bool, len(items))
	for _, item := range items {
		name := blueprintRawString(item, "name")
		if name == "" || seen[strings.ToLower(name)] {
			continue
		}
		seen[strings.ToLower(name)] = true
		roleType := firstNonEmpty(blueprintRawString(item, "role_type"), "supporting")
		profile := blueprintJSONObjectOr(item["profile"])
		if string(profile) == "{}" {
			profileMap := make(map[string]json.RawMessage)
			for key, value := range item {
				if key == "name" || key == "role_type" || key == "profile" {
					continue
				}
				if len(value) > 0 && json.Valid(value) && string(value) != "null" {
					profileMap[key] = value
				}
			}
			if len(profileMap) == 0 {
				encoded, err := json.Marshal(map[string]string{"description": name})
				if err != nil {
					return nil, fmt.Errorf("encode fallback profile for character %q: %w", name, err)
				}
				profile = encoded
			} else {
				encoded, err := json.Marshal(profileMap)
				if err != nil {
					return nil, fmt.Errorf("encode profile for character %q: %w", name, err)
				}
				profile = encoded
			}
		}
		result = append(result, deterministicBlueprintCharacter{Name: name, RoleType: roleType, Profile: profile})
	}
	return result, nil
}

func deterministicBlueprintForeshadowings(arch map[string]json.RawMessage, volumes []deterministicBlueprintVolume, req blueprintHierarchyRequest) []deterministicBlueprintForeshadowing {
	if req.LastChapter-req.FirstChapter < 5 {
		return nil
	}
	raw := arch["foreshadowing_ledger"]
	if len(raw) == 0 {
		raw = arch["foreshadowings"]
	}
	var items []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil
	}
	result := make([]deterministicBlueprintForeshadowing, 0, len(items))
	seen := make(map[string]bool, len(items))
	for i, item := range items {
		content := deterministicBlueprintForeshadowingContent(item)
		if content == "" || seen[strings.ToLower(content)] {
			continue
		}
		seen[strings.ToLower(content)] = true
		embed, resolve := deterministicForeshadowingChapters(item, volumes, req, i, len(items))
		embed, resolve, ok := normalizeDeterministicForeshadowingChapters(embed, resolve, req)
		if !ok {
			continue
		}
		result = append(result, deterministicBlueprintForeshadowing{
			Content:               content,
			EmbedMethod:           firstNonEmpty(blueprintRawString(item, "embed_method"), "implicit"),
			PlannedEmbedChapter:   embed,
			PlannedResolveChapter: resolve,
			Priority:              deterministicForeshadowingPriority(item),
		})
	}
	return result
}

func deterministicForeshadowingChapters(item map[string]json.RawMessage, volumes []deterministicBlueprintVolume, req blueprintHierarchyRequest, index, total int) (int, int) {
	embed := deterministicPlannedChapter(item, []string{"planned_embed_chapter", "embed_chapter"}, []string{"embed_window"}, volumes, req, false)
	resolve := deterministicPlannedChapter(item, []string{"planned_resolve_chapter", "resolve_chapter"}, []string{"resolve_window"}, volumes, req, true)
	if embed == 0 || resolve == 0 || resolve < embed+5 {
		fallbackEmbed, fallbackResolve := fallbackForeshadowingChapters(index, total, req)
		if embed == 0 {
			embed = fallbackEmbed
		}
		if resolve == 0 || resolve < embed+5 {
			resolve = fallbackResolve
		}
	}
	return embed, resolve
}

func deterministicPlannedChapter(item map[string]json.RawMessage, plannedKeys, windowKeys []string, volumes []deterministicBlueprintVolume, req blueprintHierarchyRequest, resolve bool) int {
	if value, ok := blueprintRawInt(item, plannedKeys...); ok && value >= req.FirstChapter && value <= req.LastChapter {
		return value
	}
	for _, key := range windowKeys {
		if value, ok := blueprintPlanningWindowChapter(item[key], volumes, req, resolve); ok {
			return value
		}
	}
	return 0
}

func deterministicBlueprintForeshadowingContent(item map[string]json.RawMessage) string {
	content := blueprintRawString(item, "content", "setup")
	payoff := blueprintRawString(item, "payoff")
	dependency := blueprintRawString(item, "dependency")
	parts := make([]string, 0, 3)
	if content != "" {
		parts = append(parts, content)
	}
	if dependency != "" && !strings.Contains(content, dependency) {
		parts = append(parts, "前置："+dependency)
	}
	joined := strings.Join(parts, "；")
	if payoff != "" && !strings.Contains(joined, payoff) {
		parts = append(parts, "回收："+payoff)
	}
	return strings.Join(parts, "；")
}

func fallbackForeshadowingChapters(index, total int, req blueprintHierarchyRequest) (int, int) {
	maxEmbed := req.LastChapter - 5
	if maxEmbed < req.FirstChapter {
		return 0, 0
	}
	if total <= 1 {
		return req.FirstChapter, req.LastChapter
	}
	span := maxEmbed - req.FirstChapter
	if span < 0 {
		span = 0
	}
	embed := req.FirstChapter + index*span/(total-1)
	resolve := embed + 5
	if later := embed + (req.LastChapter-embed)/2; later > resolve {
		resolve = later
	}
	if resolve > req.LastChapter {
		resolve = req.LastChapter
	}
	return embed, resolve
}

func normalizeDeterministicForeshadowingChapters(embed, resolve int, req blueprintHierarchyRequest) (int, int, bool) {
	if req.LastChapter-req.FirstChapter < 5 {
		return 0, 0, false
	}
	maxEmbed := req.LastChapter - 5
	if embed < req.FirstChapter {
		embed = req.FirstChapter
	}
	if embed > maxEmbed {
		embed = maxEmbed
	}
	if resolve < embed+5 {
		resolve = embed + 5
	}
	if resolve > req.LastChapter {
		resolve = req.LastChapter
	}
	return embed, resolve, resolve >= embed+5
}

func deterministicForeshadowingPriority(item map[string]json.RawMessage) int {
	value, ok := blueprintRawInt(item, "semantic_priority", "priority", "rank")
	if !ok || value <= 0 {
		return 3
	}
	if value > 10 {
		value = (value + 9) / 10
	}
	if value < 1 {
		return 1
	}
	if value > 10 {
		return 10
	}
	return value
}

func blueprintJSONOr(raw json.RawMessage, fallback string) json.RawMessage {
	raw = json.RawMessage(strings.TrimSpace(string(raw)))
	if len(raw) == 0 || !json.Valid(raw) || string(raw) == "null" {
		return json.RawMessage(fallback)
	}
	return raw
}

func blueprintJSONObjectOr(raw json.RawMessage) json.RawMessage {
	raw = blueprintJSONOr(raw, `{}`)
	var object map[string]interface{}
	if err := json.Unmarshal(raw, &object); err != nil || object == nil {
		return json.RawMessage(`{}`)
	}
	return raw
}

func blueprintRawString(item map[string]json.RawMessage, keys ...string) string {
	for _, key := range keys {
		raw := item[key]
		if len(raw) == 0 || string(raw) == "null" {
			continue
		}
		var text string
		if err := json.Unmarshal(raw, &text); err == nil {
			if strings.TrimSpace(text) != "" {
				return strings.TrimSpace(text)
			}
			continue
		}
		if json.Valid(raw) {
			return strings.TrimSpace(string(raw))
		}
	}
	return ""
}

func blueprintRawInt(item map[string]json.RawMessage, keys ...string) (int, bool) {
	for _, key := range keys {
		raw := item[key]
		if len(raw) == 0 || string(raw) == "null" {
			continue
		}
		var number int
		if err := json.Unmarshal(raw, &number); err == nil {
			return number, true
		}
		var asFloat float64
		if err := json.Unmarshal(raw, &asFloat); err == nil {
			return int(asFloat), true
		}
		var text string
		if err := json.Unmarshal(raw, &text); err == nil {
			if parsed, ok := firstIntInString(text); ok {
				return parsed, true
			}
		}
	}
	return 0, false
}

func firstIntInString(text string) (int, bool) {
	start := -1
	for i, r := range text {
		if r >= '0' && r <= '9' {
			if start == -1 {
				start = i
			}
			continue
		}
		if start >= 0 {
			parsed, err := strconv.Atoi(text[start:i])
			return parsed, err == nil
		}
	}
	if start >= 0 {
		parsed, err := strconv.Atoi(text[start:])
		return parsed, err == nil
	}
	return 0, false
}

func blueprintRawSummaryText(raw json.RawMessage) string {
	raw = blueprintJSONOr(raw, `null`)
	if string(raw) == "null" {
		return ""
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return strings.TrimSpace(text)
	}
	var list []string
	if err := json.Unmarshal(raw, &list); err == nil {
		return strings.Join(list, "；")
	}
	return strings.TrimSpace(string(raw))
}
