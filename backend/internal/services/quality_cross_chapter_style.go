package services

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/novelbuilder/backend/internal/models"
)

const crossChapterStyleWindow = 64

type repeatedNarrativeSentence struct {
	text     string
	norm     string
	chapters []int
}

// detectCrossChapterStyleRepetition uses one bounded query per review. It does
// not load entities one-by-one and its cost stays constant as the book grows.
func (s *QualityService) detectCrossChapterStyleRepetition(
	ctx context.Context,
	projectID string,
	chapterNum int,
	content string,
) ([]models.QualityIssue, error) {
	if s == nil || s.db == nil || chapterNum <= 1 || strings.TrimSpace(content) == "" {
		return nil, nil
	}
	rows, err := s.db.Query(ctx,
		`SELECT chapter_num, content
		 FROM chapters
		 WHERE project_id=$1 AND chapter_num<$2 AND status<>'rejected'
		   AND TRIM(COALESCE(content,''))<>''
		 ORDER BY chapter_num DESC LIMIT $3`,
		projectID, chapterNum, crossChapterStyleWindow,
	)
	if err != nil {
		return nil, fmt.Errorf("load cross-chapter style window: %w", err)
	}
	defer rows.Close()

	owners := make(map[string][]int)
	for rows.Next() {
		var number int
		var previous string
		if err := rows.Scan(&number, &previous); err != nil {
			return nil, fmt.Errorf("scan cross-chapter style window: %w", err)
		}
		seen := make(map[string]struct{})
		for _, sentence := range narrativeSentencesForReuse(previous) {
			if _, exists := seen[sentence.norm]; exists {
				continue
			}
			seen[sentence.norm] = struct{}{}
			owners[sentence.norm] = append(owners[sentence.norm], number)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate cross-chapter style window: %w", err)
	}

	repeated := make([]repeatedNarrativeSentence, 0)
	seenCurrent := make(map[string]struct{})
	for _, sentence := range narrativeSentencesForReuse(content) {
		if _, exists := seenCurrent[sentence.norm]; exists {
			continue
		}
		seenCurrent[sentence.norm] = struct{}{}
		chapters := owners[sentence.norm]
		if len(chapters) < 2 {
			continue
		}
		sort.Ints(chapters)
		sentence.chapters = chapters
		repeated = append(repeated, sentence)
	}
	sort.Slice(repeated, func(i, j int) bool {
		if len(repeated[i].chapters) == len(repeated[j].chapters) {
			return repeated[i].norm < repeated[j].norm
		}
		return len(repeated[i].chapters) > len(repeated[j].chapters)
	})

	issues := make([]models.QualityIssue, 0, min(3, len(repeated)))
	for _, sentence := range repeated {
		severity := "warning"
		if len(sentence.chapters) >= 3 {
			severity = "critical"
		}
		issues = append(issues, models.QualityIssue{
			Reviewer: "deterministic", Type: "cross_chapter_repetition", Severity: severity,
			Location: "全文",
			Message: fmt.Sprintf(
				"叙述句“%s”已在前章 %v 中原样出现",
				truncatePromptRunes(sentence.text, 80), sentence.chapters,
			),
			Suggestion: "保留事实承接，但重写观察角度、动作证据和句法，不得复用前章叙述句。",
		})
		if len(issues) == 3 {
			break
		}
	}
	return issues, nil
}

func narrativeSentencesForReuse(content string) []repeatedNarrativeSentence {
	parts := splitSentences(content)
	out := make([]repeatedNarrativeSentence, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		part = strings.TrimLeft(part, "”’")
		if part == "" || strings.HasPrefix(part, "“") || strings.HasPrefix(part, "‘") ||
			strings.HasPrefix(part, `"`) {
			continue
		}
		norm := normalizeText(part)
		if utf8.RuneCountInString(norm) < 18 {
			continue
		}
		out = append(out, repeatedNarrativeSentence{text: part, norm: norm})
	}
	return out
}
