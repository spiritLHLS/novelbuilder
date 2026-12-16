package services

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/novelbuilder/backend/internal/models"
)

var ErrInvalidGeneratedBlueprint = errors.New("generated blueprint is invalid")

var ErrInvalidBlueprintRequest = errors.New("invalid blueprint generation request")

const (
	maxBlueprintVolumeCount = 10
	autoVolumeTargetWords   = 750_000
)

func suggestedBlueprintVolumeCount(targetWords int) int {
	count := 1
	if targetWords > 0 {
		count = (targetWords + autoVolumeTargetWords - 1) / autoVolumeTargetWords
	}
	if count > maxBlueprintVolumeCount {
		return maxBlueprintVolumeCount
	}
	return count
}

type blueprintSize struct {
	targetWords, wordsMin, wordsMax int
	chapters, volumes               int
}

// Resolve the same bounds before queueing, in the worker and in the downloadable
// template. An impossible split must not replace an existing blueprint with a
// generating placeholder or consume model calls.
func resolveBlueprintSize(project models.Project, req models.GenerateBlueprintRequest) (blueprintSize, error) {
	if err := validateBlueprintGenerationRequest(req); err != nil {
		return blueprintSize{}, err
	}
	target := project.TargetWords
	if target <= 0 {
		target = models.DefaultProjectTargetWords
	}
	low, high := ResolveProjectChapterWordRange(project.ChapterWords, req.ChapterWordsMin, req.ChapterWordsMax)
	average := (low + high) / 2
	chapters := (target + average - 1) / average
	volumes := req.VolumeCount
	if volumes == 0 {
		volumes = suggestedBlueprintVolumeCount(target)
	}
	if chapters < volumes {
		return blueprintSize{}, fmt.Errorf("%w: 按当前字数预计只有%d章，无法分成%d个非空卷，请减少卷数或缩短每章字数", ErrInvalidBlueprintRequest, chapters, volumes)
	}
	return blueprintSize{targetWords: target, wordsMin: low, wordsMax: high, chapters: chapters, volumes: volumes}, nil
}

func blueprintForeshadowingPrompt(first, last int) (example, rule string) {
	scope := blueprintHierarchyRequest{FirstChapter: first, LastChapter: last}
	if blueprintHasShortTimelineRange(scope) {
		return "[]", "全篇少于六章，foreshadowings 必须为空数组。局部线索只在大纲和时间线内铺垫并收束。"
	}
	embed, resolve := fallbackForeshadowingChapters(0, 2, scope)
	example = fmt.Sprintf(`[{"content":"伏笔内容","embed_method":"implicit","planned_embed_chapter":%d,"planned_resolve_chapter":%d,"priority":8}]`, embed, resolve)
	rule = fmt.Sprintf("foreshadowings 每项须含非空 content、合法 embed_method、priority，planned_embed_chapter 与 planned_resolve_chapter 均须在第%d至%d章内，回收至少晚于植入5章。能在前卷回收时分散安排，否则在终卷内错开回收。短线索在卷内叙事中兑现，无需凑足固定数量。", first, last)
	return example, rule
}

func validateBlueprintGenerationRequest(req models.GenerateBlueprintRequest) error {
	if len([]rune(strings.TrimSpace(req.Idea))) > 20_000 {
		return fmt.Errorf("%w: idea exceeds 20000 characters", ErrInvalidBlueprintRequest)
	}
	if len([]rune(strings.TrimSpace(req.Genre))) > 50 {
		return fmt.Errorf("%w: genre exceeds 50 characters", ErrInvalidBlueprintRequest)
	}
	if req.VolumeCount < 0 || req.VolumeCount > maxBlueprintVolumeCount {
		return fmt.Errorf("%w: volume_count must be between 1 and 10 when provided", ErrInvalidBlueprintRequest)
	}
	if req.ChapterWordsMin != 0 && (req.ChapterWordsMin < 500 || req.ChapterWordsMin > 20_000) {
		return fmt.Errorf("%w: chapter_words_min must be between 500 and 20000", ErrInvalidBlueprintRequest)
	}
	if req.ChapterWordsMax != 0 && (req.ChapterWordsMax < 500 || req.ChapterWordsMax > 20_000) {
		return fmt.Errorf("%w: chapter_words_max must be between 500 and 20000", ErrInvalidBlueprintRequest)
	}
	if req.ChapterWordsMin > 0 && req.ChapterWordsMax > 0 && req.ChapterWordsMin > req.ChapterWordsMax {
		return fmt.Errorf("%w: chapter_words_min cannot exceed chapter_words_max", ErrInvalidBlueprintRequest)
	}
	return nil
}

type generatedBlueprintPayload struct {
	WorldBible      json.RawMessage               `json:"world_bible"`
	Characters      []generatedBlueprintCharacter `json:"characters"`
	MasterOutline   json.RawMessage               `json:"master_outline"`
	RelationGraph   json.RawMessage               `json:"relation_graph"`
	GlobalTimeline  json.RawMessage               `json:"global_timeline"`
	Foreshadowings  []generatedForeshadowing      `json:"foreshadowings"`
	Volumes         []generatedVolume             `json:"volumes"`
	ChapterOutlines []struct {
		ChapterNum int      `json:"chapter_num"`
		Title      string   `json:"title"`
		Events     []string `json:"events"`
	} `json:"chapter_outlines"`
}

type generatedBlueprintCharacter struct {
	Name     string          `json:"name"`
	RoleType string          `json:"role_type"`
	Profile  json.RawMessage `json:"profile"`
}

type generatedForeshadowing struct {
	Content               string `json:"content"`
	Title                 string `json:"title"`
	Name                  string `json:"name"`
	Description           string `json:"description"`
	Clue                  string `json:"clue"`
	Setup                 string `json:"setup"`
	Payoff                string `json:"payoff"`
	Plan                  string `json:"plan"`
	EmbedMethod           string `json:"embed_method"`
	Priority              int    `json:"priority"`
	PlannedEmbedChapter   int    `json:"planned_embed_chapter"`
	PlannedResolveChapter int    `json:"planned_resolve_chapter"`
}

type generatedVolume struct {
	Title        string `json:"title"`
	ChapterStart int    `json:"chapter_start"`
	ChapterEnd   int    `json:"chapter_end"`
	OpeningState string `json:"opening_state,omitempty"`
	CorePromise  string `json:"core_promise"`
	Climax       string `json:"climax"`
	EndState     string `json:"end_state"`
	Handoff      string `json:"continuity_handoff,omitempty"`
}

var narrativeVolumeWeights = [...]float64{0.82, 1.18, 0.94, 1.32, 0.76, 1.24, 1.06, 0.68, 1.12, 0.88}

func normalizeVolumeChapterRanges(volumes []generatedVolume, firstChapter, lastChapter int) error {
	if len(volumes) == 0 || firstChapter <= 0 || lastChapter < firstChapter || lastChapter > maxImportChapterNum {
		return fmt.Errorf("volume range bounds are invalid")
	}
	totalChapters := lastChapter - firstChapter + 1
	if totalChapters < len(volumes) {
		return fmt.Errorf("%d chapters cannot fill %d non-empty volumes", totalChapters, len(volumes))
	}

	proposed := make([]int, len(volumes))
	proposedTotal := 0
	proposedValid := true
	proposedEqual := true
	for i, volume := range volumes {
		size := volume.ChapterEnd - volume.ChapterStart + 1
		if size <= 0 || size > maxImportChapterNum {
			proposedValid = false
			break
		}
		proposed[i] = size
		proposedTotal += size
		if i > 0 && size != proposed[0] {
			proposedEqual = false
		}
	}

	counts := make([]int, len(volumes))
	if proposedValid && !proposedEqual && proposedTotal == totalChapters {
		copy(counts, proposed)
	} else {
		weights := make([]float64, len(volumes))
		if proposedValid && !proposedEqual {
			for i, size := range proposed {
				weights[i] = float64(size)
			}
		} else {
			for i := range weights {
				weights[i] = narrativeVolumeWeights[i]
			}
		}
		weightTotal := 0.0
		for _, weight := range weights {
			weightTotal += weight
		}
		remaining := totalChapters - len(volumes)
		fractions := make([]float64, len(volumes))
		assigned := 0
		for i, weight := range weights {
			exact := float64(remaining) * weight / weightTotal
			whole := int(exact)
			counts[i] = whole + 1
			fractions[i] = exact - float64(whole)
			assigned += whole
		}
		for left := remaining - assigned; left > 0; left-- {
			best := 0
			for i := 1; i < len(fractions); i++ {
				if fractions[i] > fractions[best] {
					best = i
				}
			}
			counts[best]++
			fractions[best] = -1
		}
	}

	if len(counts) > 1 && totalChapters > len(counts) {
		allEqual := true
		for i := 1; i < len(counts); i++ {
			if counts[i] != counts[0] {
				allEqual = false
				break
			}
		}
		if allEqual && counts[0] > 1 {
			counts[0]--
			counts[len(counts)-1]++
		}
	}

	nextChapter := firstChapter
	for i := range volumes {
		volumes[i].ChapterStart = nextChapter
		volumes[i].ChapterEnd = nextChapter + counts[i] - 1
		nextChapter = volumes[i].ChapterEnd + 1
	}
	if nextChapter-1 != lastChapter {
		return fmt.Errorf("normalized volumes end at chapter %d instead of %d", nextChapter-1, lastChapter)
	}
	return nil
}

func normalizeGeneratedForeshadowingRange(embed, resolve, firstChapter, lastChapter int) (int, int, bool) {
	if firstChapter <= 0 || lastChapter-firstChapter < 5 {
		return 0, 0, false
	}
	maxEmbed := lastChapter - 5
	if embed < firstChapter {
		embed = firstChapter
	}
	if embed > maxEmbed {
		embed = maxEmbed
	}
	if resolve < embed+5 {
		resolve = embed + 5
	}
	if resolve > lastChapter {
		resolve = lastChapter
	}
	return embed, resolve, true
}

func generatedForeshadowingContent(item generatedForeshadowing) string {
	if content := strings.TrimSpace(item.Content); content != "" {
		return content
	}
	title := strings.TrimSpace(firstNonEmpty(item.Title, item.Name))
	description := strings.TrimSpace(firstNonEmpty(item.Description, item.Clue, item.Plan))
	setup := strings.TrimSpace(item.Setup)
	payoff := strings.TrimSpace(item.Payoff)
	parts := make([]string, 0, 3)
	if title != "" {
		parts = append(parts, title)
	}
	if description != "" && description != title {
		parts = append(parts, description)
	}
	if setup != "" {
		parts = append(parts, "铺垫："+setup)
	}
	if payoff != "" {
		parts = append(parts, "回收："+payoff)
	}
	return strings.Join(parts, "；")
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func normalizeGeneratedBlueprint(payload *generatedBlueprintPayload, volumeCount, firstChapter, expectedLastChapter int) error {
	invalid := func(format string, args ...interface{}) error {
		return fmt.Errorf("%w: %s", ErrInvalidGeneratedBlueprint, fmt.Sprintf(format, args...))
	}
	if payload == nil {
		return invalid("empty payload")
	}
	if volumeCount <= 0 || volumeCount > maxBlueprintVolumeCount {
		return invalid("requested volume count is out of range")
	}
	if firstChapter <= 0 || firstChapter > maxImportChapterNum {
		return invalid("first chapter is out of range")
	}

	for _, field := range []struct {
		name  string
		value *json.RawMessage
	}{
		{"master_outline", &payload.MasterOutline},
		{"relation_graph", &payload.RelationGraph},
		{"global_timeline", &payload.GlobalTimeline},
	} {
		*field.value = json.RawMessage(strings.TrimSpace(string(*field.value)))
		if len(*field.value) == 0 || len(*field.value) > maxBlueprintJSONBytes ||
			!json.Valid(*field.value) || string(*field.value) == "null" {
			return invalid("%s must be non-null valid JSON up to %d bytes", field.name, maxBlueprintJSONBytes)
		}
	}
	worldBible, err := normalizeWorldJSONObject(payload.WorldBible, "generated world_bible")
	if err != nil {
		return invalid("%v", err)
	}
	payload.WorldBible = worldBible

	if len(payload.Characters) > 5_000 {
		return invalid("characters exceeds 5000 entries")
	}
	seenCharacters := make(map[string]struct{}, len(payload.Characters))
	for i := range payload.Characters {
		character := &payload.Characters[i]
		if len(character.Profile) != 0 && character.Profile[0] == '"' {
			var description string
			if err := json.Unmarshal(character.Profile, &description); err != nil {
				return invalid("characters[%d].profile is invalid", i)
			}
			character.Profile, err = json.Marshal(map[string]string{"description": description})
			if err != nil {
				return invalid("characters[%d].profile cannot be normalized: %v", i, err)
			}
		}
		name, roleType, profile, err := normalizeCharacterInput(character.Name, character.RoleType, character.Profile)
		if err != nil {
			return invalid("characters[%d]: %v", i, err)
		}
		key := strings.ToLower(name)
		if _, exists := seenCharacters[key]; exists {
			return invalid("duplicate character %q", name)
		}
		seenCharacters[key] = struct{}{}
		character.Name, character.RoleType, character.Profile = name, roleType, profile
	}

	if len(payload.Volumes) != volumeCount {
		return invalid("expected %d volumes, got %d", volumeCount, len(payload.Volumes))
	}
	for i := range payload.Volumes {
		volume := &payload.Volumes[i]
		volume.Title = canonicalVolumeTitle(volume.Title, i+1)
		if volume.Title == "" {
			volume.Title = fmt.Sprintf("第%d卷", i+1)
		}
		if len([]rune(volume.Title)) > 200 {
			return invalid("volumes[%d].title exceeds 200 characters", i)
		}
	}
	if err := normalizeVolumeChapterRanges(payload.Volumes, firstChapter, expectedLastChapter); err != nil {
		return invalid("volumes: %v", err)
	}
	lastChapter := expectedLastChapter

	if len(payload.Foreshadowings) > 10_000 {
		return invalid("foreshadowings exceeds 10000 entries")
	}
	if lastChapter-firstChapter < 5 {
		payload.Foreshadowings = nil
	}
	seenForeshadowings := make(map[string]struct{}, len(payload.Foreshadowings))
	normalizedForeshadowings := payload.Foreshadowings[:0]
	for i := range payload.Foreshadowings {
		item := &payload.Foreshadowings[i]
		item.Content = generatedForeshadowingContent(*item)
		embed, resolve, ok := normalizeGeneratedForeshadowingRange(
			item.PlannedEmbedChapter, item.PlannedResolveChapter, firstChapter, lastChapter,
		)
		if !ok {
			continue
		}
		item.PlannedEmbedChapter = embed
		item.PlannedResolveChapter = resolve
		content, method, _, priority, err := normalizeForeshadowingInput(
			item.Content, item.EmbedMethod, nil, item.Priority,
			item.PlannedEmbedChapter, item.PlannedResolveChapter,
		)
		if err != nil {
			return invalid("foreshadowings[%d]: %v", i, err)
		}
		if item.PlannedEmbedChapter < firstChapter || item.PlannedResolveChapter < firstChapter ||
			item.PlannedEmbedChapter > lastChapter || item.PlannedResolveChapter > lastChapter {
			return invalid("foreshadowings[%d] is outside the generated volume range", i)
		}
		key := strings.ToLower(content)
		if _, exists := seenForeshadowings[key]; exists {
			continue
		}
		seenForeshadowings[key] = struct{}{}
		item.Content, item.EmbedMethod, item.Priority = content, method, priority
		normalizedForeshadowings = append(normalizedForeshadowings, *item)
	}
	payload.Foreshadowings = normalizedForeshadowings

	if len(payload.ChapterOutlines) > 10_000 {
		return invalid("chapter_outlines exceeds 10000 entries")
	}
	seenOutlines := make(map[int]struct{}, len(payload.ChapterOutlines))
	for i := range payload.ChapterOutlines {
		outline := &payload.ChapterOutlines[i]
		if outline.ChapterNum < firstChapter || outline.ChapterNum > lastChapter {
			return invalid("chapter_outlines[%d] is outside the generated volume range", i)
		}
		if _, exists := seenOutlines[outline.ChapterNum]; exists {
			return invalid("duplicate chapter outline %d", outline.ChapterNum)
		}
		seenOutlines[outline.ChapterNum] = struct{}{}
		outline.Title = CanonicalChapterOutlineTitle(outline.Title, outline.ChapterNum)
		if outline.Title == "" {
			outline.Title = untitledChapterTitle("")
		}
		if len([]rune(outline.Title)) > 300 || len(outline.Events) > 100 {
			return invalid("chapter_outlines[%d] title or events exceeds limits", i)
		}
		for eventIndex := range outline.Events {
			outline.Events[eventIndex] = strings.TrimSpace(outline.Events[eventIndex])
			if len([]rune(outline.Events[eventIndex])) > 2_000 {
				return invalid("chapter_outlines[%d].events[%d] exceeds 2000 characters", i, eventIndex)
			}
		}
	}
	return nil
}

func normalizeGeneratedVolumeNarratives(payload *generatedBlueprintPayload) error {
	if payload == nil || len(payload.Volumes) == 0 {
		return fmt.Errorf("%w: volume narratives require at least one volume", ErrInvalidGeneratedBlueprint)
	}
	parts := make([]string, 0, len(payload.Volumes))
	for i := range payload.Volumes {
		volume := &payload.Volumes[i]
		volume.CorePromise = strings.TrimSpace(volume.CorePromise)
		volume.Climax = strings.TrimSpace(volume.Climax)
		volume.EndState = strings.TrimSpace(volume.EndState)
		volume.OpeningState = strings.TrimSpace(volume.OpeningState)
		volume.Handoff = strings.TrimSpace(volume.Handoff)
		for _, field := range []struct {
			name  string
			value string
		}{
			{"core_promise", volume.CorePromise},
			{"climax", volume.Climax},
			{"end_state", volume.EndState},
		} {
			length := len([]rune(field.value))
			if length == 0 || length > 800 {
				return fmt.Errorf("%w: volumes[%d].%s must contain 1-800 characters",
					ErrInvalidGeneratedBlueprint, i, field.name)
			}
		}
		if volume.OpeningState != "" || volume.Handoff != "" {
			parts = append(parts, fmt.Sprintf(
				"第%d卷《%s》（第%d-%d章）：卷首状态：%s；本卷承诺：%s；卷内高潮：%s；卷末状态：%s；交接状态：%s",
				i+1, volume.Title, volume.ChapterStart, volume.ChapterEnd, volume.OpeningState,
				volume.CorePromise, volume.Climax, volume.EndState, volume.Handoff,
			))
		} else {
			parts = append(parts, fmt.Sprintf(
				"第%d卷《%s》（第%d-%d章）：本卷承诺：%s；卷内高潮：%s；卷末状态：%s",
				i+1, volume.Title, volume.ChapterStart, volume.ChapterEnd,
				volume.CorePromise, volume.Climax, volume.EndState,
			))
		}
	}
	masterOutline, err := json.Marshal(strings.Join(parts, "\n"))
	if err != nil {
		return fmt.Errorf("%w: encode normalized master outline: %v", ErrInvalidGeneratedBlueprint, err)
	}
	payload.MasterOutline = masterOutline
	return nil
}

func normalizeGeneratedBlueprintForGeneration(
	payload *generatedBlueprintPayload,
	volumeCount, firstChapter, expectedLastChapter int,
) error {
	if err := normalizeGeneratedBlueprint(payload, volumeCount, firstChapter, expectedLastChapter); err != nil {
		return err
	}
	if err := normalizeGeneratedVolumeNarratives(payload); err != nil {
		return err
	}
	return validateGeneratedBlueprintVolumeNarratives(payload.Volumes)
}
