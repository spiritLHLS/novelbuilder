package services

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/novelbuilder/backend/internal/models"
)

func characterImportedFromReference(profile json.RawMessage) bool {
	importedFrom, sourceRefID := referenceCharacterProvenance(profile)
	return strings.EqualFold(importedFrom, "reference_analysis") || sourceRefID != ""
}

func referenceCharacterSourceID(profile json.RawMessage) string {
	_, sourceRefID := referenceCharacterProvenance(profile)
	return sourceRefID
}

func referenceCharacterProvenance(profile json.RawMessage) (string, string) {
	if len(profile) == 0 {
		return "", ""
	}
	var metadata struct {
		ImportedFrom string `json:"imported_from"`
		SourceRefID  string `json:"source_ref_id"`
	}
	if json.Unmarshal(profile, &metadata) != nil {
		return "", ""
	}
	return strings.TrimSpace(metadata.ImportedFrom), strings.TrimSpace(metadata.SourceRefID)
}

func splitReferenceCharacters(characters []models.Character) (canonical, reference []models.Character) {
	canonical = make([]models.Character, 0, len(characters))
	reference = make([]models.Character, 0, len(characters))
	for _, character := range characters {
		if characterImportedFromReference(character.Profile) {
			reference = append(reference, character)
			continue
		}
		canonical = append(canonical, character)
	}
	return canonical, reference
}

func protagonistRole(roleType string) bool {
	switch strings.ToLower(strings.TrimSpace(roleType)) {
	case "protagonist", "main", "main_character", "主角":
		return true
	default:
		return false
	}
}

func validateCreationModeGeneratedBlueprint(
	creationMode string,
	parsed generatedBlueprintPayload,
	existingCharacters []models.Character,
	referenceCharacterNames []string,
) error {
	if creationMode != "same_world_new_story" {
		protagonists := 0
		for _, character := range parsed.Characters {
			if protagonistRole(character.RoleType) {
				protagonists++
			}
		}
		if protagonists > 1 {
			return fmt.Errorf("%w: generated blueprint contains %d protagonist characters; exactly one is allowed",
				ErrInvalidGeneratedBlueprint, protagonists)
		}
		return nil
	}

	referenceNames := make(map[string]struct{}, len(referenceCharacterNames))
	for _, name := range referenceCharacterNames {
		if name = strings.TrimSpace(name); name != "" {
			referenceNames[strings.ToLower(name)] = struct{}{}
		}
	}
	originalProtagonists := make([]string, 0, 4)
	originalProtagonistKeys := make(map[string]struct{})
	for _, character := range existingCharacters {
		name := strings.TrimSpace(character.Name)
		if name == "" {
			continue
		}
		_, explicitlyReference := referenceNames[strings.ToLower(name)]
		if characterImportedFromReference(character.Profile) || explicitlyReference {
			referenceNames[strings.ToLower(name)] = struct{}{}
			continue
		}
		if protagonistRole(character.RoleType) {
			key := strings.ToLower(name)
			if _, exists := originalProtagonistKeys[key]; !exists {
				originalProtagonists = append(originalProtagonists, name)
				originalProtagonistKeys[key] = struct{}{}
			}
		}
	}
	for _, character := range parsed.Characters {
		name := strings.TrimSpace(character.Name)
		if name == "" || !protagonistRole(character.RoleType) {
			continue
		}
		if _, copied := referenceNames[strings.ToLower(name)]; copied {
			return fmt.Errorf("%w: reference character %q cannot be a protagonist of a same-world new story",
				ErrInvalidGeneratedBlueprint, name)
		}
		key := strings.ToLower(name)
		if _, exists := originalProtagonistKeys[key]; !exists {
			originalProtagonists = append(originalProtagonists, name)
			originalProtagonistKeys[key] = struct{}{}
		}
	}
	if len(originalProtagonists) == 0 {
		return fmt.Errorf("%w: same-world new story must introduce a protagonist not imported from the reference book",
			ErrInvalidGeneratedBlueprint)
	}
	if len(originalProtagonists) != 1 {
		return fmt.Errorf("%w: same-world new story must have exactly one original protagonist, got %d",
			ErrInvalidGeneratedBlueprint, len(originalProtagonists))
	}

	var narrative strings.Builder
	narrative.Write(parsed.MasterOutline)
	narrative.WriteByte('\n')
	narrative.Write(parsed.RelationGraph)
	narrative.WriteByte('\n')
	narrative.Write(parsed.GlobalTimeline)
	for _, volume := range parsed.Volumes {
		narrative.WriteString(volume.CorePromise)
		narrative.WriteString(volume.Climax)
		narrative.WriteString(volume.EndState)
	}
	for _, outline := range parsed.ChapterOutlines {
		narrative.WriteString(outline.Title)
		for _, event := range outline.Events {
			narrative.WriteString(event)
		}
	}
	text := narrative.String()
	for _, name := range originalProtagonists {
		if strings.Contains(text, name) {
			return nil
		}
	}
	return fmt.Errorf("%w: same-world new story does not place its original protagonist in the main outline",
		ErrInvalidGeneratedBlueprint)
}
