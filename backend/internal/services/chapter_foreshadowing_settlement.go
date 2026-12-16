package services

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// The ledger serializes setup, dependencies and payoff in one field. Future
// dependencies can reveal the answer even when the payoff itself is hidden.
var plannedPayoffLabel = regexp.MustCompile(`(?i)(?:^|[；;。\n])\s*(?:回收|揭晓|兑现|payoff)\s*[:：]`)
var plannedDependencyLabel = regexp.MustCompile(`(?i)[；;。\n]\s*(?:前置|dependency)\s*[:：]`)

func chapterForeshadowingText(content string, chapter, resolve int) string {
	if resolve > chapter {
		if payoff := plannedPayoffLabel.FindStringIndex(content); payoff != nil {
			content = content[:payoff[0]]
		}
		if dependency := plannedDependencyLabel.FindStringIndex(content); dependency != nil && strings.TrimSpace(content[:dependency[0]]) != "" {
			content = content[:dependency[0]]
		}
	}
	return strings.TrimSpace(content)
}

type settlementClue struct {
	id, label, content, status, updated, origin string
	embed, resolve                              int
}

// Do not let unrelated future plans occupy the bounded candidate set. A
// scheduled payoff can be made earlier by an explicit edit, never by a model
// noticing an object or a person for the second time. An automatic horizon
// is only an estimate until an editor adopts the clue.
func (s *ChapterService) settlementClues(ctx context.Context, projectID string, chapterNum int) ([]settlementClue, error) {
	rows, err := s.db.Query(ctx,
		`SELECT f.id, f.content, f.status, COALESCE(CAST(f.updated_at AS TEXT),''),
		        COALESCE(f.planned_embed_chapter,0), COALESCE(f.planned_resolve_chapter,0), COALESCE(f.origin,'manual')
		 FROM foreshadowings f
		 LEFT JOIN chapters ec ON ec.id=f.embed_chapter_id AND ec.project_id=f.project_id
		 WHERE f.project_id=$1 AND COALESCE(f.origin,'manual')<>'reference_analysis'
		   AND ((f.status='planned' AND COALESCE(f.planned_embed_chapter,0)<=$2)
		        OR (f.status IN ('planted','triggered','active')
		            AND (f.embed_chapter_id IS NULL OR ec.chapter_num<$2)
		            AND COALESCE(f.planned_embed_chapter,0)<$2
		            AND (COALESCE(f.planned_resolve_chapter,0)<=$2 OR f.origin='auto_extracted')))
		   AND (COALESCE(f.origin,'manual')<>'auto_extracted'
		        OR (ec.chapter_num<$2 AND EXISTS (
		            SELECT 1 FROM chapter_state_settlements settlement
		            WHERE settlement.chapter_id=f.embed_chapter_id)))
		 ORDER BY CASE WHEN COALESCE(f.origin,'manual')='auto_extracted' THEN 2
		               WHEN f.planned_embed_chapter=$2 OR f.planned_resolve_chapter=$2 THEN 0 ELSE 1 END,
		          f.priority DESC, f.planned_resolve_chapter, f.created_at, f.id
		 LIMIT 80`, projectID, chapterNum)
	if err != nil {
		return nil, fmt.Errorf("load foreshadowings: %w", err)
	}
	defer rows.Close()
	var clues []settlementClue
	for rows.Next() {
		var clue settlementClue
		if err := rows.Scan(&clue.id, &clue.content, &clue.status, &clue.updated, &clue.embed, &clue.resolve, &clue.origin); err != nil {
			return nil, fmt.Errorf("scan foreshadowing: %w", err)
		}
		clue.label = fmt.Sprintf("F%d", len(clues)+1)
		clues = append(clues, clue)
	}
	return clues, rows.Err()
}

func (clue settlementClue) prompt(chapter int) string {
	text := chapterForeshadowingText(clue.content, chapter, clue.resolve)
	return fmt.Sprintf("[%s/%s] %s", clue.label, clue.status, truncatePromptRunes(text, 650))
}

func (clue settlementClue) matchesSnapshot(status, content, updated, origin string, embed, resolve int) bool {
	return clue.origin == origin && clue.status == status && clue.content == content && updated == clue.updated &&
		embed == clue.embed && resolve == clue.resolve
}

// Only references from this call's candidate set may mutate the ledger.
// A quote must be one contiguous passage from this manuscript. A missing
// or unsubstantiated label leaves the existing, reversible state untouched.
func verifiedSettlementClues(clues []settlementClue, report chapterStateSettlement, body string) map[string]settlementClue {
	byLabel := make(map[string]settlementClue, len(clues))
	for _, clue := range clues {
		byLabel[clue.label] = clue
	}
	selected := make(map[string]settlementClue)
	collect := func(labels []string, plant bool) {
		for _, label := range labels {
			label = strings.TrimSpace(label)
			clue, ok := byLabel[label]
			if !ok || (clue.status == "planned") != plant {
				continue
			}
			quote := strings.TrimSpace(report.ForeshadowingEvidence[label])
			if n := utf8.RuneCountInString(quote); n < 6 || n > 160 || !strings.Contains(body, quote) {
				continue
			}
			selected[clue.id] = clue
		}
	}
	collect(report.PlantedForeshadowings, true)
	collect(report.ResolvedForeshadowings, false)
	return selected
}

func verifiedAutoForeshadowings(hooks []extractedForeshadowing, content string) []extractedForeshadowing {
	validated := make([]extractedForeshadowing, 0, min(3, len(hooks)))
	seen := map[string]bool{}
	for _, h := range hooks {
		if len(validated) >= 3 {
			break
		}
		h.Content = strings.TrimSpace(h.Content)
		// The automatic ledger is reused as a source of truth. Keep the
		// actual passage, never an inference about who it might concern.
		n := utf8.RuneCountInString(h.Content)
		if n < 8 || n > 160 || seen[h.Content] || !strings.Contains(content, h.Content) {
			continue
		}
		seen[h.Content] = true
		if h.Priority < 1 {
			h.Priority = 3
		} else if h.Priority > 10 {
			h.Priority = 10
		}
		if h.EmbedMethod != "explicit" && h.EmbedMethod != "implicit" {
			h.EmbedMethod = "implicit"
		}
		validated = append(validated, h)
	}
	return validated
}

// Suppress only automatic duplicates of a clue actually applied in this
// transaction. A plan edited during inference must not swallow new evidence.
func settlementAlreadyCoversHook(
	hook string, selected map[string]settlementClue, applied map[string]foreshadowingBeforeState,
	quotes map[string]string,
) bool {
	for id := range applied {
		evidence := strings.TrimSpace(quotes[selected[id].label])
		if utf8.RuneCountInString(evidence) >= 6 &&
			(strings.Contains(hook, evidence) || strings.Contains(evidence, hook)) {
			return true
		}
	}
	return false
}
