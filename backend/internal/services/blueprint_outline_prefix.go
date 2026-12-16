package services

import (
	"fmt"
	"math"
	"strings"
)

const maxEventsPerChapter = 3

// validGeneratedChapterOutlinePrefix keeps only the contiguous, fully valid
// prefix beginning at the first requested chapter. Forward outline chains can
// commit that prefix and ask the next task for the remaining gap instead of
// discarding several complete model records because the stream ended early.
func validGeneratedChapterOutlinePrefix(
	generated []generatedChapterOutline,
	startChapter, endChapter int,
	usedTitles map[string]int,
) ([]generatedChapterOutline, string, error) {
	if startChapter <= 0 || endChapter < startChapter {
		return nil, "", fmt.Errorf("invalid requested chapter range %d-%d", startChapter, endChapter)
	}
	if len(generated) == 0 {
		return nil, "", fmt.Errorf("chapter outline batch is empty")
	}

	byChapter := make(map[int]generatedChapterOutline, len(generated))
	for _, outline := range generated {
		if outline.ChapterNum < startChapter || outline.ChapterNum > endChapter {
			return nil, "", fmt.Errorf(
				"chapter outline %d is outside requested range %d-%d",
				outline.ChapterNum, startChapter, endChapter,
			)
		}
		if _, duplicate := byChapter[outline.ChapterNum]; duplicate {
			return nil, "", fmt.Errorf("chapter outline batch contains duplicate chapter %d", outline.ChapterNum)
		}
		byChapter[outline.ChapterNum] = outline
	}

	valid := make([]generatedChapterOutline, 0, endChapter-startChapter+1)
	stopReason := ""
	for chapterNum := startChapter; chapterNum <= endChapter; chapterNum++ {
		outline, exists := byChapter[chapterNum]
		if !exists {
			stopReason = fmt.Sprintf("response omitted chapter %d", chapterNum)
			break
		}
		outline.Title = CanonicalChapterOutlineTitle(outline.Title, outline.ChapterNum)
		if err := validateGeneratedChapterOutlineRecord(outline, usedTitles); err != nil {
			if len(valid) == 0 {
				return nil, "", err
			}
			stopReason = err.Error()
			break
		}
		normalizedTitle := normalizeChapterOutlineTitle(outline.Title)
		usedTitles[normalizedTitle] = outline.ChapterNum
		valid = append(valid, outline)
	}
	if len(valid) == 0 {
		return nil, "", fmt.Errorf("chapter outline response contains no valid prefix from chapter %d", startChapter)
	}
	if len(valid) < endChapter-startChapter+1 && stopReason == "" {
		stopReason = fmt.Sprintf("response ended after chapter %d", valid[len(valid)-1].ChapterNum)
	}
	return valid, stopReason, nil
}

func validateGeneratedChapterOutlineRecord(
	outline generatedChapterOutline,
	usedTitles map[string]int,
) error {
	if outline.Title == "" {
		return fmt.Errorf("chapter outline %d title is required", outline.ChapterNum)
	}
	if len([]rune(outline.Title)) > 300 {
		return fmt.Errorf("chapter outline %d title exceeds 300 characters", outline.ChapterNum)
	}
	if outline.TensionTarget == nil || math.IsNaN(*outline.TensionTarget) ||
		math.IsInf(*outline.TensionTarget, 0) || *outline.TensionTarget < 0 || *outline.TensionTarget > 10 {
		return fmt.Errorf("chapter outline %d tension_target must be between 0 and 10", outline.ChapterNum)
	}
	normalizedTitle := normalizeChapterOutlineTitle(outline.Title)
	if previousChapter, duplicate := usedTitles[normalizedTitle]; duplicate {
		return fmt.Errorf(
			"chapter outline %d repeats title %q from chapter %d in the same volume",
			outline.ChapterNum, outline.Title, previousChapter,
		)
	}
	if len(outline.Events) < minEventsPerChapter || len(outline.Events) > maxEventsPerChapter {
		return fmt.Errorf(
			"chapter outline %d must contain %d-%d events",
			outline.ChapterNum, minEventsPerChapter, maxEventsPerChapter,
		)
	}
	for eventIndex := range outline.Events {
		outline.Events[eventIndex] = strings.TrimSpace(outline.Events[eventIndex])
		if outline.Events[eventIndex] == "" || len([]rune(outline.Events[eventIndex])) > 500 {
			return fmt.Errorf(
				"chapter outline %d event %d must contain 1-500 characters",
				outline.ChapterNum, eventIndex+1,
			)
		}
	}
	return nil
}
