package services

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

type outlinePromptCharacter struct {
	Name            string
	RoleType        string
	Profile         json.RawMessage
	CurrentState    string
	SourceReference bool
}

func (s *BlueprintService) loadOutlinePromptCharacters(
	ctx context.Context, projectID, creationMode string,
) ([]outlinePromptCharacter, error) {
	rows, err := s.db.Query(ctx,
		`SELECT name, COALESCE(role_type, ''), COALESCE(profile, '{}'), substr(COALESCE(CAST(current_state AS TEXT),''),1,300)
		 FROM characters
		 WHERE project_id=$1
		 ORDER BY CASE
		   WHEN LOWER(COALESCE(role_type, '')) IN ('protagonist','main','main_character','主角') THEN 0
		   WHEN role_type='antagonist' THEN 1 ELSE 2 END, created_at, name
		 LIMIT 500`, projectID)
	if err != nil {
		return nil, fmt.Errorf("load outline characters: %w", err)
	}
	defer rows.Close()
	all := make([]outlinePromptCharacter, 0, 80)
	for rows.Next() {
		var character outlinePromptCharacter
		if err := rows.Scan(&character.Name, &character.RoleType, rawJSONScanner{dst: &character.Profile}, &character.CurrentState); err != nil {
			return nil, fmt.Errorf("scan outline character: %w", err)
		}
		character.SourceReference = characterImportedFromReference(character.Profile)
		all = append(all, character)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read outline characters: %w", err)
	}
	characters := make([]outlinePromptCharacter, 0, 40)
	allowReferenceCharacters := creationModeImportsReferenceCharacters(creationMode)
	for _, character := range all {
		if (!allowReferenceCharacters && character.SourceReference) || len(characters) >= 30 {
			continue
		}
		characters = append(characters, character)
	}
	return characters, nil
}

func hasOriginalOutlineProtagonist(characters []outlinePromptCharacter) bool {
	for _, character := range characters {
		if !character.SourceReference && protagonistRole(strings.TrimSpace(character.RoleType)) {
			return true
		}
	}
	return false
}

type outlinePromptForeshadowing struct {
	Content               string
	EmbedMethod           string
	Status                string
	Priority              int
	PlannedEmbedChapter   int
	PlannedResolveChapter int
}

// A batch must know its payoffs, but a setup-only batch should never see
// another volume's solution. Avoid repeating full clues in the reference list.
func outlineForeshadowingBlock(items []outlinePromptForeshadowing, first, last int) string {
	var setups, payoffs, other strings.Builder
	for _, f := range items {
		embed, resolve := f.PlannedEmbedChapter, f.PlannedResolveChapter
		plantNow := embed >= first && embed <= last
		resolveNow := resolve >= first && resolve <= last
		if plantNow {
			detail := chapterForeshadowingText(f.Content, embed, resolve)
			if detail != "" {
				fmt.Fprintf(&setups, "- 第%d章植入：%s（方式：%s，优先级：%d）\n", embed, detail, f.EmbedMethod, f.Priority)
			}
		}
		if resolveNow {
			fmt.Fprintf(&payoffs, "- 第%d章回收：%s\n", resolve, f.Content)
		}
		if plantNow || resolveNow || embed > last {
			continue
		}
		detail := chapterForeshadowingText(f.Content, last, resolve)
		if detail == "" {
			continue
		}
		fmt.Fprintf(&other, "- [%s] %s（优先级%d", f.Status, detail, f.Priority)
		if embed > 0 {
			fmt.Fprintf(&other, "，计划第%d章植入", embed)
		}
		if resolve > 0 {
			fmt.Fprintf(&other, "，计划第%d章回收", resolve)
		}
		other.WriteString("）\n")
	}
	if setups.Len()+payoffs.Len()+other.Len() == 0 {
		return ""
	}
	var out strings.Builder
	out.WriteString("\n---\n## 【伏笔时间线】\n")
	if setups.Len() > 0 {
		out.WriteString("\n### 本批次需要【植入】的伏笔：\n")
		out.WriteString(setups.String())
	}
	if payoffs.Len() > 0 {
		out.WriteString("\n### 本批次需要【回收/揭示】的伏笔（仅在指定章揭示）：\n")
		out.WriteString(payoffs.String())
	}
	if other.Len() > 0 {
		out.WriteString("\n### 其他未完结伏笔（仅供参考）：\n")
		out.WriteString(other.String())
	}
	return out.String()
}

func (s *BlueprintService) loadOutlinePromptForeshadowings(
	ctx context.Context, projectID string, volumeStart, volumeEnd int,
) ([]outlinePromptForeshadowing, error) {
	rows, err := s.db.Query(ctx,
		`SELECT content, COALESCE(embed_method, ''), COALESCE(status, ''), priority,
		        COALESCE(planned_embed_chapter, 0), COALESCE(planned_resolve_chapter, 0)
			 FROM foreshadowings
			 WHERE project_id=$1
			   AND COALESCE(status, '') IN ('', 'planned', 'planted', 'active')
			   AND COALESCE(origin, 'manual') NOT IN ('reference_analysis','auto_extracted')
		   AND (
		     planned_embed_chapter BETWEEN $2 AND $3
		     OR planned_resolve_chapter BETWEEN $2 AND $3
		     OR status IN ('planted', 'active')
		     OR (COALESCE(planned_embed_chapter, 0)=0 AND COALESCE(planned_resolve_chapter, 0)=0)
		   )
		 ORDER BY CASE
		   WHEN planned_embed_chapter BETWEEN $2 AND $3 OR planned_resolve_chapter BETWEEN $2 AND $3 THEN 0
		   ELSE 1 END, priority DESC, created_at, id
		 LIMIT 160`, projectID, volumeStart, volumeEnd)
	if err != nil {
		return nil, fmt.Errorf("load outline foreshadowings: %w", err)
	}
	defer rows.Close()
	items := make([]outlinePromptForeshadowing, 0, 160)
	for rows.Next() {
		var item outlinePromptForeshadowing
		if err := rows.Scan(&item.Content, &item.EmbedMethod, &item.Status, &item.Priority,
			&item.PlannedEmbedChapter, &item.PlannedResolveChapter); err != nil {
			return nil, fmt.Errorf("scan outline foreshadowing: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read outline foreshadowings: %w", err)
	}
	return items, nil
}
