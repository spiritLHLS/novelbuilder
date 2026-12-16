package services

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/novelbuilder/backend/internal/models"
)

// VocabFatigueReport analyzes word frequency across all chapters for vocabulary fatigue detection.
// Inspired by InkOS vocab fatigue detection.
func (s *QualityService) VocabFatigueReport(ctx context.Context, projectID string, topN int) (*models.VocabFatigueReport, error) {
	rows, err := s.db.Query(ctx,
		`SELECT content, chapter_num FROM chapters WHERE project_id = $1 AND status != 'rejected'
		 ORDER BY chapter_num`, projectID)
	if err != nil {
		return nil, fmt.Errorf("vocab fatigue: %w", err)
	}
	defer rows.Close()

	wordChapters := make(map[string]map[int]bool)
	wordTotal := make(map[string]int)
	totalChapters := 0
	chapterRe := regexp.MustCompile(`[\p{Han}]+|[a-zA-Z]+`)

	for rows.Next() {
		var content string
		var chapterNum int
		if err := rows.Scan(&content, &chapterNum); err != nil {
			return nil, fmt.Errorf("scan vocabulary fatigue chapter: %w", err)
		}
		totalChapters++
		words := chapterRe.FindAllString(content, -1)
		seen := make(map[string]bool)
		for _, word := range words {
			if len([]rune(word)) < 2 && !isChinese(word) {
				continue
			}
			word = strings.ToLower(word)
			wordTotal[word]++
			if !seen[word] {
				seen[word] = true
				if wordChapters[word] == nil {
					wordChapters[word] = make(map[int]bool)
				}
				wordChapters[word][chapterNum] = true
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate vocabulary fatigue chapters: %w", err)
	}

	type stat struct {
		word  string
		total int
		chaps int
	}
	stats := make([]stat, 0, len(wordTotal))
	for word, total := range wordTotal {
		if total < 3 {
			continue
		}
		stats = append(stats, stat{word: word, total: total, chaps: len(wordChapters[word])})
	}
	sort.Slice(stats, func(i, j int) bool {
		return stats[i].total > stats[j].total
	})
	if topN < 0 {
		topN = 0
	}
	if len(stats) > topN {
		stats = stats[:topN]
	}

	result := make([]models.VocabFatigueStat, 0, len(stats))
	for _, item := range stats {
		frequency := 0.0
		if totalChapters > 0 {
			frequency = float64(item.total) / float64(totalChapters)
		}
		result = append(result, models.VocabFatigueStat{
			Word:                item.word,
			TotalCount:          item.total,
			ChaptersAppeared:    item.chaps,
			FrequencyPerChapter: frequency,
		})
	}

	return &models.VocabFatigueReport{
		ProjectID:     projectID,
		TopWords:      result,
		TotalChapters: totalChapters,
		AnalyzedAt:    time.Now(),
	}, nil
}
