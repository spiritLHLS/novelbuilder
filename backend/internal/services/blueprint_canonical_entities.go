package services

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// blueprintCanonicalEntityPacket is deliberately small. It is the identity
// contract shared by the prose planner, outline planner, and chapter writer;
// it is not a second copy of the world bible.
type blueprintCanonicalEntityPacket struct {
	ProtagonistName       string   `json:"protagonist_name"`
	PrimaryLocation       string   `json:"primary_location"`
	CoreCharacterNames    []string `json:"core_character_names"`
	ProtagonistWant       string   `json:"protagonist_want"`
	ProtagonistConstraint string   `json:"protagonist_constraint"`
}

func decodeBlueprintCanonicalEntityPacket(raw json.RawMessage) (blueprintCanonicalEntityPacket, error) {
	var packet blueprintCanonicalEntityPacket
	if err := json.Unmarshal(raw, &packet); err != nil {
		return packet, fmt.Errorf("canonical_entities must be an object: %w", err)
	}
	packet.ProtagonistName = strings.TrimSpace(packet.ProtagonistName)
	packet.PrimaryLocation = strings.TrimSpace(packet.PrimaryLocation)
	packet.ProtagonistWant = strings.TrimSpace(packet.ProtagonistWant)
	packet.ProtagonistConstraint = strings.TrimSpace(packet.ProtagonistConstraint)
	clean := make([]string, 0, len(packet.CoreCharacterNames))
	seen := make(map[string]struct{}, len(packet.CoreCharacterNames))
	for _, name := range packet.CoreCharacterNames {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		key := strings.ToLower(name)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		clean = append(clean, name)
	}
	packet.CoreCharacterNames = clean
	return packet, nil
}

func validateBlueprintCanonicalEntityPacket(packet blueprintCanonicalEntityPacket, req blueprintHierarchyRequest) error {
	switch {
	case packet.ProtagonistName == "":
		return fmt.Errorf("canonical_entities.protagonist_name is required")
	case packet.PrimaryLocation == "":
		return fmt.Errorf("canonical_entities.primary_location is required")
	case packet.ProtagonistWant == "":
		return fmt.Errorf("canonical_entities.protagonist_want is required")
	case packet.ProtagonistConstraint == "":
		return fmt.Errorf("canonical_entities.protagonist_constraint is required")
	case len(packet.CoreCharacterNames) < 4 || len(packet.CoreCharacterNames) > 12:
		return fmt.Errorf("canonical_entities.core_character_names must contain 4..12 unique names")
	}
	foundProtagonist := false
	for _, name := range packet.CoreCharacterNames {
		if strings.EqualFold(name, packet.ProtagonistName) {
			foundProtagonist = true
		}
		if req.CreationMode == "same_world_new_story" && blueprintNameInList(name, req.ReferenceCharacterNames) {
			return fmt.Errorf("canonical entity %q is imported from the reference book", name)
		}
	}
	if !foundProtagonist {
		return fmt.Errorf("canonical_entities.core_character_names must include protagonist %q", packet.ProtagonistName)
	}
	return nil
}

func blueprintNameInList(name string, names []string) bool {
	name = strings.TrimSpace(name)
	for _, candidate := range names {
		if strings.EqualFold(name, strings.TrimSpace(candidate)) {
			return true
		}
	}
	return false
}

func canonicalEntityPacketFromArchitecture(architecture string) (blueprintCanonicalEntityPacket, error) {
	var object map[string]json.RawMessage
	if err := json.Unmarshal([]byte(architecture), &object); err != nil {
		return blueprintCanonicalEntityPacket{}, fmt.Errorf("decode architecture for canonical entities: %w", err)
	}
	raw, ok := object["canonical_entities"]
	if !ok || len(raw) == 0 || string(raw) == "null" {
		return blueprintCanonicalEntityPacket{}, fmt.Errorf("architecture is missing canonical_entities")
	}
	return decodeBlueprintCanonicalEntityPacket(raw)
}

func renderBlueprintCanonicalEntityPacket(packet blueprintCanonicalEntityPacket) string {
	encoded, err := json.Marshal(packet)
	if err != nil {
		return ""
	}
	return string(encoded)
}

func canonicalEntityMasterOutlineLine(masterOutline string) string {
	for _, line := range strings.Split(strings.ReplaceAll(masterOutline, "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "实体锚点：") {
			return line
		}
	}
	return ""
}

func canonicalEntityPromptBlock(packet blueprintCanonicalEntityPacket, ok bool, req blueprintHierarchyRequest) string {
	if !ok {
		return ""
	}
	refRule := ""
	if req.CreationMode == "same_world_new_story" {
		refRule = "参考书角色名单只用于识别和避让；不得把其中任何名字写入原创主角或核心角色名单。"
	}
	return fmt.Sprintf(`
【不可替换实体包】
以下实体已由前置阶段确定，后续阶段只能沿用，不得改名、同义替换、音译变体或另造第二套主角/主舞台：
- 唯一主角：%s
- 主要舞台：%s
- 核心角色白名单：%s
- 主角当前欲望：%s
- 主角核心限制/代价：%s
%s
后续关系、时间线、分卷、章节细纲和正文必须使用白名单中的原名；需要新角色时先说明其服务于白名单角色的关系和功能，不得新增 protagonist。
`, packet.ProtagonistName, packet.PrimaryLocation, strings.Join(packet.CoreCharacterNames, "、"),
		packet.ProtagonistWant, packet.ProtagonistConstraint, refRule)
}

func validateCanonicalEntityArchitecture(content string, req blueprintHierarchyRequest) error {
	packet, err := canonicalEntityPacketFromArchitecture(content)
	if err != nil {
		return err
	}
	if err := validateBlueprintCanonicalEntityPacket(packet, req); err != nil {
		return err
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal([]byte(content), &object); err != nil {
		return err
	}
	var characters []struct {
		Name     string `json:"name"`
		RoleType string `json:"role_type"`
	}
	if err := json.Unmarshal(object["characters"], &characters); err != nil || len(characters) == 0 {
		return fmt.Errorf("architecture characters cannot be decoded for canonical entity validation")
	}
	seenNames := make(map[string]struct{}, len(characters))
	protagonists := 0
	for _, character := range characters {
		name := strings.TrimSpace(character.Name)
		if name == "" {
			return fmt.Errorf("architecture contains a character with an empty name")
		}
		key := strings.ToLower(name)
		if _, duplicate := seenNames[key]; duplicate {
			return fmt.Errorf("architecture contains duplicate character %q", name)
		}
		seenNames[key] = struct{}{}
		if protagonistRole(character.RoleType) {
			protagonists++
			if !strings.EqualFold(name, packet.ProtagonistName) {
				return fmt.Errorf("competing protagonist %q conflicts with canonical protagonist %q", name, packet.ProtagonistName)
			}
		}
		if !blueprintNameInList(name, packet.CoreCharacterNames) {
			return fmt.Errorf("character %q is outside canonical core_character_names", name)
		}
		if req.CreationMode == "same_world_new_story" && blueprintNameInList(name, req.ReferenceCharacterNames) {
			return fmt.Errorf("reference character %q entered the new story character list", name)
		}
	}
	if protagonists != 1 || !blueprintNameInList(packet.ProtagonistName, namesFromCharacters(characters)) {
		return fmt.Errorf("architecture must contain exactly one canonical protagonist %q", packet.ProtagonistName)
	}
	for _, name := range packet.CoreCharacterNames {
		if !blueprintNameInList(name, namesFromCharacters(characters)) {
			return fmt.Errorf("canonical core character %q is missing from architecture characters", name)
		}
	}
	for _, key := range []string{"story_spine", "relation_graph", "global_timeline"} {
		if !strings.Contains(string(object[key]), packet.ProtagonistName) {
			return fmt.Errorf("architecture field %q does not name canonical protagonist %q", key, packet.ProtagonistName)
		}
	}
	if !strings.Contains(string(object["story_spine"]), packet.PrimaryLocation) {
		return fmt.Errorf("story_spine does not name canonical primary location %q", packet.PrimaryLocation)
	}
	return nil
}

func namesFromCharacters(characters []struct {
	Name     string `json:"name"`
	RoleType string `json:"role_type"`
}) []string {
	names := make([]string, 0, len(characters))
	for _, character := range characters {
		names = append(names, strings.TrimSpace(character.Name))
	}
	return names
}

func blueprintCharacterNamesFromArchitectureParts(parts []string) map[string]struct{} {
	names := make(map[string]struct{})
	for _, part := range parts {
		var object map[string]json.RawMessage
		if json.Unmarshal([]byte(part), &object) != nil {
			continue
		}
		var characters []struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(object["characters"], &characters) != nil {
			continue
		}
		for _, character := range characters {
			name := strings.ToLower(strings.TrimSpace(character.Name))
			if name != "" {
				names[name] = struct{}{}
			}
		}
	}
	return names
}

func remainingBlueprintCanonicalCharacterNames(
	packet blueprintCanonicalEntityPacket, partial string,
) []string {
	covered := blueprintCharacterNamesFromArchitectureParts([]string{partial})
	remaining := make([]string, 0, len(packet.CoreCharacterNames))
	for _, name := range packet.CoreCharacterNames {
		if _, exists := covered[strings.ToLower(strings.TrimSpace(name))]; !exists {
			remaining = append(remaining, strings.TrimSpace(name))
		}
	}
	return remaining
}

func blueprintCanonicalCharactersCovered(parts []string) bool {
	architecture, err := mergeBlueprintArchitectureParts(parts)
	if err != nil {
		return false
	}
	packet, err := canonicalEntityPacketFromArchitecture(architecture)
	if err != nil || len(packet.CoreCharacterNames) == 0 {
		return false
	}
	covered := blueprintCharacterNamesFromArchitectureParts(parts)
	for _, name := range packet.CoreCharacterNames {
		if _, exists := covered[strings.ToLower(strings.TrimSpace(name))]; !exists {
			return false
		}
	}
	return true
}

// Providers occasionally repeat one already committed character in a later
// batch. Removing only exact name duplicates is lossless: the canonical packet
// still defines the allowed set, while capacity and final completeness checks
// decide whether the reduced batch is sufficient.
func normalizeBlueprintCharacterBatchDuplicates(
	stage blueprintArchitectureMicrostage, content string, prefix []string,
) string {
	if stage.Target != "characters" {
		return content
	}
	var object map[string]json.RawMessage
	if json.Unmarshal([]byte(content), &object) != nil {
		return content
	}
	var characters []map[string]json.RawMessage
	if json.Unmarshal(object["characters"], &characters) != nil {
		return content
	}
	seen := blueprintCharacterNamesFromArchitectureParts(prefix)
	if merged, err := mergeBlueprintArchitectureParts(prefix); err == nil {
		if packet, packetErr := canonicalEntityPacketFromArchitecture(merged); packetErr == nil {
			allCovered := true
			for _, name := range packet.CoreCharacterNames {
				if _, exists := seen[strings.ToLower(strings.TrimSpace(name))]; !exists {
					allCovered = false
					break
				}
			}
			if allCovered {
				return `{"characters":[]}`
			}
		}
	}
	filtered := make([]map[string]json.RawMessage, 0, len(characters))
	changed := false
	for _, character := range characters {
		var name string
		if json.Unmarshal(character["name"], &name) != nil || strings.TrimSpace(name) == "" {
			changed = true
			continue
		}
		key := strings.ToLower(strings.TrimSpace(name))
		if key != "" {
			if _, duplicate := seen[key]; duplicate {
				changed = true
				continue
			}
			seen[key] = struct{}{}
		}
		filtered = append(filtered, character)
	}
	if !changed {
		return content
	}
	encodedCharacters, err := json.Marshal(filtered)
	if err != nil {
		return content
	}
	object["characters"] = encodedCharacters
	encoded, err := json.Marshal(object)
	if err != nil {
		return content
	}
	return string(encoded)
}

func validateCanonicalEntityPrefix(content string, stage blueprintArchitectureMicrostage, req blueprintHierarchyRequest, partial []string) error {
	if stage.Target == "canonical_entities" {
		var object map[string]json.RawMessage
		if err := json.Unmarshal([]byte(content), &object); err != nil {
			return err
		}
		packet, err := decodeBlueprintCanonicalEntityPacket(object["canonical_entities"])
		if err != nil {
			return err
		}
		return validateBlueprintCanonicalEntityPacket(packet, req)
	}
	merged, err := mergeBlueprintArchitectureParts(partial)
	if err != nil {
		return err
	}
	packet, err := canonicalEntityPacketFromArchitecture(merged)
	if err != nil {
		return nil
	}
	if stage.Target == "characters" {
		var object map[string]json.RawMessage
		if json.Unmarshal([]byte(content), &object) != nil {
			return nil
		}
		var characters []struct {
			Name     string `json:"name"`
			RoleType string `json:"role_type"`
		}
		if json.Unmarshal(object["characters"], &characters) != nil {
			return nil
		}
		priorNames := make(map[string]struct{})
		if len(partial) > 0 {
			if priorArchitecture, mergeErr := mergeBlueprintArchitectureParts(partial); mergeErr == nil {
				var priorObject map[string]json.RawMessage
				if json.Unmarshal([]byte(priorArchitecture), &priorObject) == nil {
					var priorCharacters []struct {
						Name string `json:"name"`
					}
					if json.Unmarshal(priorObject["characters"], &priorCharacters) == nil {
						for _, character := range priorCharacters {
							priorNames[strings.ToLower(strings.TrimSpace(character.Name))] = struct{}{}
						}
					}
				}
			}
		}
		for _, character := range characters {
			name := strings.TrimSpace(character.Name)
			if _, duplicate := priorNames[strings.ToLower(name)]; duplicate {
				return fmt.Errorf("character batch repeated canonical character %q", name)
			}
			if protagonistRole(character.RoleType) && !strings.EqualFold(strings.TrimSpace(character.Name), packet.ProtagonistName) {
				return fmt.Errorf("character batch introduced competing protagonist %q", character.Name)
			}
			if !blueprintNameInList(character.Name, packet.CoreCharacterNames) {
				return fmt.Errorf("character batch introduced non-canonical character %q", character.Name)
			}
			if req.CreationMode == "same_world_new_story" && blueprintNameInList(character.Name, req.ReferenceCharacterNames) {
				return fmt.Errorf("character batch imported reference character %q", character.Name)
			}
		}
		if err := validateCanonicalCharacterBatchCapacity(
			stage, packet, priorNames, namesFromCharacters(characters),
		); err != nil {
			return err
		}
		if stage.BatchIndex == 1 {
			found := false
			for _, character := range characters {
				if protagonistRole(character.RoleType) && strings.EqualFold(strings.TrimSpace(character.Name), packet.ProtagonistName) {
					found = true
				}
			}
			if !found {
				return fmt.Errorf("first character batch must contain canonical protagonist %q", packet.ProtagonistName)
			}
		}
		if stage.BatchIndex == stage.BatchCount {
			allParts := append(append([]string(nil), partial...), content)
			finalArchitecture, mergeErr := mergeBlueprintArchitectureParts(allParts)
			if mergeErr != nil {
				return mergeErr
			}
			var finalObject map[string]json.RawMessage
			if json.Unmarshal([]byte(finalArchitecture), &finalObject) != nil {
				return fmt.Errorf("final character batches cannot be decoded")
			}
			var finalCharacters []struct {
				Name     string `json:"name"`
				RoleType string `json:"role_type"`
			}
			if json.Unmarshal(finalObject["characters"], &finalCharacters) != nil {
				return fmt.Errorf("final character batches are invalid")
			}
			finalNames := namesFromCharacters(finalCharacters)
			if len(finalNames) != len(packet.CoreCharacterNames) {
				return fmt.Errorf("character batches cover %d names, want canonical whitelist size %d", len(finalNames), len(packet.CoreCharacterNames))
			}
			for _, name := range packet.CoreCharacterNames {
				if !blueprintNameInList(name, finalNames) {
					return fmt.Errorf("final character batches are missing canonical character %q", name)
				}
			}
		}
	}
	if stage.Target == "story_spine_origin" &&
		(!strings.Contains(string(content), packet.ProtagonistName) || !strings.Contains(string(content), packet.PrimaryLocation)) {
		return fmt.Errorf("story spine origin must use canonical protagonist and primary location")
	}
	if stage.Target == "relation_graph" || stage.Target == "global_timeline" {
		if !strings.Contains(string(content), packet.ProtagonistName) {
			return fmt.Errorf("%s must name canonical protagonist %q", stage.Target, packet.ProtagonistName)
		}
	}
	return nil
}

func validateCanonicalCharacterBatchCapacity(
	stage blueprintArchitectureMicrostage,
	packet blueprintCanonicalEntityPacket,
	priorNames map[string]struct{},
	currentNames []string,
) error {
	covered := make(map[string]struct{}, len(priorNames)+len(currentNames))
	for name := range priorNames {
		covered[strings.ToLower(strings.TrimSpace(name))] = struct{}{}
	}
	for _, name := range currentNames {
		name = strings.TrimSpace(name)
		if name != "" {
			covered[strings.ToLower(name)] = struct{}{}
		}
	}
	remaining := 0
	for _, name := range packet.CoreCharacterNames {
		if _, exists := covered[strings.ToLower(strings.TrimSpace(name))]; !exists {
			remaining++
		}
	}
	remainingBatches := max(0, stage.BatchCount-stage.BatchIndex)
	remainingCapacity := remainingBatches * stage.MaxRecords
	if remaining > remainingCapacity {
		return fmt.Errorf(
			"character batch %d/%d leaves %d canonical characters for %d remaining slots",
			stage.BatchIndex, stage.BatchCount, remaining, remainingCapacity,
		)
	}
	return nil
}

func canonicalNamesForHash(names []string) []string {
	result := make([]string, 0, len(names))
	seen := make(map[string]struct{}, len(names))
	for _, name := range names {
		name = strings.TrimSpace(name)
		key := strings.ToLower(name)
		if name == "" {
			continue
		}
		if _, duplicate := seen[key]; duplicate {
			continue
		}
		seen[key] = struct{}{}
		result = append(result, name)
	}
	sort.Slice(result, func(i, j int) bool {
		return strings.ToLower(result[i]) < strings.ToLower(result[j])
	})
	return result
}
