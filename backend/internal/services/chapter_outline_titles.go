package services

import (
	"fmt"
	"sort"
	"strings"

	"github.com/novelbuilder/backend/internal/models"
)

const maxCanonicalChapterTitleRunes = 300

// canonicalizeChapterOutlineTitles applies the shared chapter-title contract
// and gives repeated titles a stable occurrence suffix within the same volume.
// It works entirely in memory after callers load all volume ranges once.
func canonicalizeChapterOutlineTitles(outlines []models.Outline, volumes []models.Volume) {
	indices := make([]int, 0, len(outlines))
	for index := range outlines {
		if outlines[index].Level == "chapter" {
			indices = append(indices, index)
		}
	}
	sort.SliceStable(indices, func(left, right int) bool {
		leftOutline, rightOutline := outlines[indices[left]], outlines[indices[right]]
		if leftOutline.OrderNum != rightOutline.OrderNum {
			return leftOutline.OrderNum < rightOutline.OrderNum
		}
		return indices[left] < indices[right]
	})

	usedByVolume := make(map[int]map[string]struct{})
	for _, index := range indices {
		outline := &outlines[index]
		base := CanonicalChapterOutlineTitle(outline.Title, outline.OrderNum)
		if base == "" {
			base = untitledChapterTitle("")
		}
		volumeNum := chapterOutlineVolumeNum(outline.OrderNum, volumes)
		used := usedByVolume[volumeNum]
		if used == nil {
			used = make(map[string]struct{})
			usedByVolume[volumeNum] = used
		}
		candidate := base
		for occurrence := 2; ; occurrence++ {
			key := normalizeChapterOutlineTitle(candidate)
			if _, exists := used[key]; !exists {
				used[key] = struct{}{}
				outline.Title = candidate
				break
			}
			candidate = chapterTitleWithOccurrence(base, occurrence)
		}
	}
}

func chapterOutlineVolumeNum(chapterNum int, volumes []models.Volume) int {
	for _, volume := range volumes {
		if chapterNum >= volume.ChapterStart && chapterNum <= volume.ChapterEnd {
			return volume.VolumeNum
		}
	}
	return 0
}

func chapterTitleWithOccurrence(title string, occurrence int) string {
	if occurrence < 2 {
		return title
	}
	suffix := fmt.Sprintf("（%d）", occurrence)
	baseRunes := []rune(strings.TrimSpace(title))
	maxBase := maxCanonicalChapterTitleRunes - len([]rune(suffix))
	if len(baseRunes) > maxBase {
		baseRunes = baseRunes[:maxBase]
	}
	return string(baseRunes) + suffix
}

func validateGeneratedChapterOutlineTitleVariety(outlines []generatedChapterOutline) error {
	if len(outlines) < 4 {
		return nil
	}
	connectorTitles := 0
	for _, outline := range outlines {
		if chapterOutlineTitleUsesPossessiveTemplate(outline.Title) {
			connectorTitles++
		}
	}
	if connectorTitles > len(outlines)/2 {
		return fmt.Errorf(
			"chapter outline batch uses possessive connector templates in %d/%d titles; at least half must use distinct action, object, place, dialogue, or decision structures",
			connectorTitles, len(outlines),
		)
	}
	return nil
}

func chapterOutlineTitleUsesPossessiveTemplate(title string) bool {
	normalized := strings.ToLower(strings.Join(strings.Fields(strings.TrimSpace(title)), " "))
	return strings.Contains(normalized, "的") || strings.Contains(normalized, "之") ||
		strings.Contains(normalized, "の") || strings.Contains(normalized, " of ")
}
