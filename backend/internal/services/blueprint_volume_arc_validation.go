package services

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

const (
	blueprintVolumeNarrativeMinRunes           = 24
	blueprintVolumeNarrativeDuplicateThreshold = 0.82
	blueprintVolumeNarrativeAverageThreshold   = 0.80
)

var (
	blueprintChapterReferencePattern = regexp.MustCompile(
		`(?i)(?:第\s*([0-9]{1,8}|[零〇一二两三四五六七八九十百千万]{1,16})\s*(?:章节|章|話)|\bchapters?\s+([0-9]{1,8})\b)`,
	)
	blueprintEnglishChapterRangePattern = regexp.MustCompile(
		`(?i)\bchapters?\s+[0-9]{1,8}\s*(?:-|–|—|~|to|through)\s*([0-9]{1,8})\b`,
	)
	blueprintCompactChapterRangePattern = regexp.MustCompile(
		`第\s*(?:[0-9]{1,8}|[零〇一二两三四五六七八九十百千万]{1,16})\s*(?:至|到|-|–|—|~|～)\s*([0-9]{1,8}|[零〇一二两三四五六七八九十百千万]{1,16})\s*(?:章节|章|話)`,
	)
)

// validateBlueprintVolumeArcNarratives protects the durable architecture from
// two failures that ordinary JSON/range validation cannot see: a provider
// replaying an earlier volume under a new number, and a climax scheduled
// outside the volume that owns it.
func validateBlueprintVolumeArcNarratives(arcs []blueprintVolumeArcContinuity) error {
	for _, arc := range arcs {
		for _, chapter := range explicitBlueprintChapterReferences(arc.Climax) {
			if chapter < arc.ChapterStart || chapter > arc.ChapterEnd {
				return fmt.Errorf(
					"volume %d climax references chapter %d outside volume range %d-%d",
					arc.VolumeNum, chapter, arc.ChapterStart, arc.ChapterEnd,
				)
			}
		}
	}

	for current := 1; current < len(arcs); current++ {
		for previous := 0; previous < current; previous++ {
			matched, comparable, average := duplicatedBlueprintVolumeNarrativeFields(arcs[previous], arcs[current])
			if comparable >= 2 && matched >= 2 && average >= blueprintVolumeNarrativeAverageThreshold {
				return fmt.Errorf(
					"volume %d narrative duplicates volume %d (%d/%d core fields, similarity %.2f)",
					arcs[current].VolumeNum, arcs[previous].VolumeNum, matched, comparable, average,
				)
			}
		}
	}
	return nil
}

func duplicatedBlueprintVolumeNarrativeFields(a, b blueprintVolumeArcContinuity) (matched, comparable int, average float64) {
	fieldsA := []string{a.Mission, blueprintTurningPointText(a.Turning), a.Climax, a.EndState}
	fieldsB := []string{b.Mission, blueprintTurningPointText(b.Turning), b.Climax, b.EndState}
	total := 0.0
	for i := range fieldsA {
		similarity, ok := blueprintVolumeNarrativeSimilarity(fieldsA[i], fieldsB[i])
		if !ok {
			continue
		}
		comparable++
		total += similarity
		if similarity >= blueprintVolumeNarrativeDuplicateThreshold {
			matched++
		}
	}
	if comparable > 0 {
		average = total / float64(comparable)
	}
	return matched, comparable, average
}

func blueprintTurningPointText(raw json.RawMessage) string {
	var items []string
	if json.Unmarshal(raw, &items) != nil {
		return ""
	}
	return strings.Join(items, "\n")
}

func blueprintVolumeNarrativeSimilarity(a, b string) (float64, bool) {
	a = normalizeBlueprintVolumeNarrative(a)
	b = normalizeBlueprintVolumeNarrative(b)
	if len([]rune(a)) < blueprintVolumeNarrativeMinRunes || len([]rune(b)) < blueprintVolumeNarrativeMinRunes {
		return 0, false
	}
	gramsA := blueprintVolumeNarrativeGrams(a, 3)
	gramsB := blueprintVolumeNarrativeGrams(b, 3)
	intersection := 0
	for gram := range gramsA {
		if _, exists := gramsB[gram]; exists {
			intersection++
		}
	}
	union := len(gramsA) + len(gramsB) - intersection
	if union == 0 {
		return 0, false
	}
	return float64(intersection) / float64(union), true
}

func normalizeBlueprintVolumeNarrative(value string) string {
	var normalized strings.Builder
	for _, char := range strings.ToLower(value) {
		if unicode.IsLetter(char) || unicode.IsNumber(char) {
			normalized.WriteRune(char)
		}
	}
	return normalized.String()
}

func blueprintVolumeNarrativeGrams(value string, size int) map[string]struct{} {
	runes := []rune(value)
	grams := make(map[string]struct{}, len(runes)-size+1)
	for i := 0; i+size <= len(runes); i++ {
		grams[string(runes[i:i+size])] = struct{}{}
	}
	return grams
}

func explicitBlueprintChapterReferences(value string) []int {
	seen := make(map[int]struct{})
	for _, match := range blueprintChapterReferencePattern.FindAllStringSubmatch(value, -1) {
		for _, candidate := range match[1:] {
			if chapter, err := parseBlueprintChapterReference(candidate); err == nil {
				seen[chapter] = struct{}{}
			}
		}
	}
	for _, pattern := range []*regexp.Regexp{blueprintEnglishChapterRangePattern, blueprintCompactChapterRangePattern} {
		for _, match := range pattern.FindAllStringSubmatch(value, -1) {
			if chapter, err := parseBlueprintChapterReference(match[1]); err == nil {
				seen[chapter] = struct{}{}
			}
		}
	}
	chapters := make([]int, 0, len(seen))
	for chapter := range seen {
		chapters = append(chapters, chapter)
	}
	return chapters
}

func parseBlueprintChapterReference(value string) (int, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, strconv.ErrSyntax
	}
	if number, err := strconv.Atoi(value); err == nil {
		if number <= 0 {
			return 0, strconv.ErrSyntax
		}
		return number, nil
	}
	return parseChineseChapterNumber(value)
}

func validateGeneratedBlueprintVolumeNarratives(volumes []generatedVolume) error {
	arcs := make([]blueprintVolumeArcContinuity, 0, len(volumes))
	for i, volume := range volumes {
		arcs = append(arcs, blueprintVolumeArcContinuity{
			VolumeNum: i + 1, ChapterStart: volume.ChapterStart, ChapterEnd: volume.ChapterEnd,
			Mission: volume.CorePromise, Turning: json.RawMessage(`[]`),
			Climax: volume.Climax, EndState: volume.EndState,
		})
	}
	if err := validateBlueprintVolumeArcNarratives(arcs); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidGeneratedBlueprint, err)
	}
	return nil
}
