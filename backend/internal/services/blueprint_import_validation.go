package services

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/novelbuilder/backend/internal/models"
)

var ErrInvalidBlueprintImport = errors.New("invalid blueprint import")

const (
	maxBlueprintJSONBytes   = 10 << 20
	maxVoiceCollectionBytes = 1 << 20
	maxImportChapterNum     = 10_000_000
	maxBlueprintImportBytes = 64 << 20
)

// BlueprintImportMaxBytes is shared by the HTTP boundary and the service
// validator so an exported bundle that passes one layer cannot bypass or be
// rejected by a different transport limit.
func BlueprintImportMaxBytes() int64 {
	return maxBlueprintImportBytes
}

func validateBlueprintImport(data *BlueprintExport) error {
	invalid := func(format string, args ...interface{}) error {
		return fmt.Errorf("%w: %s", ErrInvalidBlueprintImport, fmt.Sprintf(format, args...))
	}
	if data == nil {
		return invalid("payload is required")
	}
	encoded, err := json.Marshal(data)
	if err != nil {
		return invalid("payload cannot be encoded: %v", err)
	}
	if int64(len(encoded)) > BlueprintImportMaxBytes() {
		return invalid("payload exceeds %d bytes", BlueprintImportMaxBytes())
	}
	data.Version = strings.TrimSpace(data.Version)
	if data.Version == "" {
		data.Version = "1.0"
	}
	if data.Version != "1.0" {
		return invalid("unsupported format version %q", data.Version)
	}

	jsonFields := []struct {
		name       string
		value      *json.RawMessage
		defaultRaw string
		objectOnly bool
	}{
		{"blueprint.master_outline", &data.Blueprint.MasterOutline, `{}`, false},
		{"blueprint.relation_graph", &data.Blueprint.RelationGraph, `{}`, false},
		{"blueprint.global_timeline", &data.Blueprint.GlobalTimeline, `[]`, false},
	}
	if data.WorldBible != nil {
		jsonFields = append(jsonFields, struct {
			name       string
			value      *json.RawMessage
			defaultRaw string
			objectOnly bool
		}{"world_bible.content", &data.WorldBible.Content, `{}`, true})
	}
	for _, field := range jsonFields {
		if len(*field.value) == 0 {
			*field.value = json.RawMessage(field.defaultRaw)
		}
		if len(*field.value) > maxBlueprintJSONBytes || !json.Valid(*field.value) || isJSONNull(*field.value) {
			return invalid("%s must be non-null valid JSON up to %d bytes", field.name, maxBlueprintJSONBytes)
		}
		if field.objectOnly && !isJSONObject(*field.value) {
			return invalid("%s must be a JSON object", field.name)
		}
	}

	if len(data.Characters) > 5_000 {
		return invalid("characters exceeds 5000 entries")
	}
	characterNames := make(map[string]struct{}, len(data.Characters))
	for i := range data.Characters {
		character := &data.Characters[i]
		character.Name = strings.TrimSpace(character.Name)
		if character.Name == "" || len([]rune(character.Name)) > 100 {
			return invalid("characters[%d].name must contain 1 to 100 characters", i)
		}
		nameKey := strings.ToLower(character.Name)
		if _, exists := characterNames[nameKey]; exists {
			return invalid("duplicate character name %q", character.Name)
		}
		characterNames[nameKey] = struct{}{}
		character.RoleType = strings.TrimSpace(character.RoleType)
		if character.RoleType == "" {
			character.RoleType = "supporting"
		}
		if len([]rune(character.RoleType)) > 30 {
			return invalid("characters[%d].role_type exceeds 30 characters", i)
		}
		if err := normalizeImportObjectJSON(&character.Profile); err != nil {
			return invalid("characters[%d].profile %v", i, err)
		}
		if err := normalizeImportObjectJSON(&character.CurrentState); err != nil {
			return invalid("characters[%d].current_state %v", i, err)
		}
		if len(character.VoiceCollection) > maxVoiceCollectionBytes {
			return invalid("characters[%d].voice_collection exceeds %d bytes", i, maxVoiceCollectionBytes)
		}
	}

	volumeLimit := maxBlueprintVolumeCount
	switch data.Blueprint.PlanMode {
	case "":
	case models.PlanSerial, models.PlanSerialFinal:
		volumeLimit = models.MaxSerialVolumes
	default:
		return invalid("unknown blueprint plan_mode")
	}
	if len(data.Volumes) == 0 || len(data.Volumes) > volumeLimit {
		return invalid("volumes must contain between 1 and %d entries", volumeLimit)
	}
	volumes := make([]int, len(data.Volumes))
	for i := range data.Volumes {
		volume := &data.Volumes[i]
		if volume.VolumeNum <= 0 || volume.VolumeNum > volumeLimit {
			return invalid("volumes[%d].volume_num must be between 1 and %d", i, volumeLimit)
		}
		volumes[i] = i
		volume.Title = strings.TrimSpace(volume.Title)
		if volume.Title == "" {
			volume.Title = fmt.Sprintf("第%d卷", volume.VolumeNum)
		}
		if len([]rune(volume.Title)) > 200 {
			return invalid("volumes[%d].title exceeds 200 characters", i)
		}
		if volume.ChapterStart <= 0 || volume.ChapterEnd < volume.ChapterStart || volume.ChapterEnd > maxImportChapterNum {
			return invalid("volumes[%d] has an invalid chapter range", i)
		}
	}
	sort.Slice(volumes, func(i, j int) bool {
		left, right := data.Volumes[volumes[i]], data.Volumes[volumes[j]]
		if left.VolumeNum != right.VolumeNum {
			return left.VolumeNum < right.VolumeNum
		}
		return left.ChapterStart < right.ChapterStart
	})
	lastChapter := 0
	firstChapter := 0
	for position, index := range volumes {
		volume := data.Volumes[index]
		wantNum := position + 1
		if volume.VolumeNum != wantNum {
			return invalid("volume numbers must be unique and contiguous from 1")
		}
		if position == 0 {
			firstChapter = volume.ChapterStart
		} else if volume.ChapterStart != lastChapter+1 {
			return invalid("volume chapter ranges must be contiguous")
		}
		lastChapter = volume.ChapterEnd
	}

	if len(data.ChapterOutlines) > 10_000 {
		return invalid("chapter_outlines exceeds 10000 entries")
	}
	outlineOrders := make(map[int]struct{}, len(data.ChapterOutlines))
	for i := range data.ChapterOutlines {
		outline := &data.ChapterOutlines[i]
		if outline.OrderNum <= 0 || outline.OrderNum > maxImportChapterNum {
			return invalid("chapter_outlines[%d].order_num is out of range", i)
		}
		if len(data.Volumes) == 0 || outline.OrderNum < firstChapter || outline.OrderNum > lastChapter {
			return invalid("chapter_outlines[%d] does not belong to an imported volume", i)
		}
		if _, exists := outlineOrders[outline.OrderNum]; exists {
			return invalid("duplicate chapter outline order_num %d", outline.OrderNum)
		}
		outlineOrders[outline.OrderNum] = struct{}{}
		outline.Level = "chapter"
		outline.ParentID = nil
		outline.Title = CanonicalChapterOutlineTitle(outline.Title, outline.OrderNum)
		if outline.Title == "" {
			outline.Title = untitledChapterTitle("")
		}
		if len([]rune(outline.Title)) > 300 {
			return invalid("chapter_outlines[%d].title exceeds 300 characters", i)
		}
		if len(outline.Content) == 0 {
			outline.Content = json.RawMessage(`{}`)
		}
		if len(outline.Content) > maxBlueprintJSONBytes || !json.Valid(outline.Content) || isJSONNull(outline.Content) {
			return invalid("chapter_outlines[%d].content must be non-null valid JSON up to %d bytes", i, maxBlueprintJSONBytes)
		}
		if math.IsNaN(outline.TensionTarget) || math.IsInf(outline.TensionTarget, 0) || outline.TensionTarget < 0 || outline.TensionTarget > 10 {
			return invalid("chapter_outlines[%d].tension_target must be between 0 and 10", i)
		}
	}
	canonicalizeChapterOutlineTitles(data.ChapterOutlines, data.Volumes)

	if len(data.Foreshadowings) > 10_000 {
		return invalid("foreshadowings exceeds 10000 entries")
	}
	foreshadowingContent := make(map[string]struct{}, len(data.Foreshadowings))
	for i := range data.Foreshadowings {
		item := &data.Foreshadowings[i]
		item.Content = strings.TrimSpace(item.Content)
		if item.Content == "" || len([]rune(item.Content)) > 10_000 {
			return invalid("foreshadowings[%d].content must contain 1 to 10000 characters", i)
		}
		contentKey := strings.ToLower(item.Content)
		if _, exists := foreshadowingContent[contentKey]; exists {
			return invalid("duplicate foreshadowing content at index %d", i)
		}
		foreshadowingContent[contentKey] = struct{}{}
		item.EmbedMethod = strings.TrimSpace(item.EmbedMethod)
		if item.EmbedMethod == "" {
			item.EmbedMethod = "implicit"
		}
		item.ResolveMethod = strings.TrimSpace(item.ResolveMethod)
		if len([]rune(item.EmbedMethod)) > 100 || len([]rune(item.ResolveMethod)) > 100 {
			return invalid("foreshadowings[%d] method exceeds 100 characters", i)
		}
		if item.Priority == 0 {
			item.Priority = 3
		}
		if item.Priority < 1 || item.Priority > 10 {
			return invalid("foreshadowings[%d].priority must be between 1 and 10", i)
		}
		if item.PlannedEmbedChapter < 0 || item.PlannedResolveChapter < 0 ||
			item.PlannedEmbedChapter > maxImportChapterNum || item.PlannedResolveChapter > maxImportChapterNum {
			return invalid("foreshadowings[%d] planned chapter is out of range", i)
		}
		if item.PlannedEmbedChapter > 0 && item.PlannedResolveChapter > 0 &&
			item.PlannedResolveChapter <= item.PlannedEmbedChapter+4 {
			return invalid("foreshadowings[%d] resolve chapter must be at least 5 chapters after embed chapter", i)
		}
		if lastChapter > 0 && ((item.PlannedEmbedChapter > 0 && item.PlannedEmbedChapter < firstChapter) ||
			(item.PlannedResolveChapter > 0 && item.PlannedResolveChapter < firstChapter) ||
			item.PlannedEmbedChapter > lastChapter || item.PlannedResolveChapter > lastChapter) {
			return invalid("foreshadowings[%d] planned chapter exceeds imported volume range", i)
		}
		if len(item.Tags) > 50 {
			return invalid("foreshadowings[%d].tags exceeds 50 entries", i)
		}
		seenTags := make(map[string]struct{}, len(item.Tags))
		normalizedTags := make([]string, 0, len(item.Tags))
		for _, tag := range item.Tags {
			tag = strings.TrimSpace(tag)
			if tag == "" {
				continue
			}
			if len([]rune(tag)) > 100 {
				return invalid("foreshadowings[%d] tag exceeds 100 characters", i)
			}
			key := strings.ToLower(tag)
			if _, exists := seenTags[key]; !exists {
				seenTags[key] = struct{}{}
				normalizedTags = append(normalizedTags, tag)
			}
		}
		item.Tags = normalizedTags
		item.EmbedChapterID = nil
		item.ResolveChapterID = nil
		item.Status = "planned"
		item.Origin = strings.TrimSpace(item.Origin)
		if item.Origin == "" || len([]rune(item.Origin)) > 30 {
			item.Origin = "import"
		}
	}

	return nil
}

func normalizeImportObjectJSON(value *json.RawMessage) error {
	if len(*value) == 0 {
		*value = json.RawMessage(`{}`)
	}
	if len(*value) > maxBlueprintJSONBytes || !json.Valid(*value) || !isJSONObject(*value) {
		return fmt.Errorf("must be a JSON object up to %d bytes", maxBlueprintJSONBytes)
	}
	return nil
}

func isJSONObject(value json.RawMessage) bool {
	var object map[string]interface{}
	return json.Unmarshal(value, &object) == nil && object != nil
}

func isJSONNull(value json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(value), []byte("null"))
}
