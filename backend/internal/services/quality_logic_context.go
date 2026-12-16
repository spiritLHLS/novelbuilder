package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/novelbuilder/backend/internal/database"
)

func (s *QualityService) buildLogicReviewContext(
	ctx context.Context, projectID, chapterID, content, contract string,
) (string, []string, error) {
	var approved []string
	var sb strings.Builder
	appendSection := func(title, body string, limit int) {
		body = strings.TrimSpace(body)
		if body == "" {
			return
		}
		if limit > 0 {
			body = truncateRunes(body, limit)
		}
		if sb.Len() > 0 {
			sb.WriteString("\n\n")
		}
		sb.WriteString("【")
		sb.WriteString(title)
		sb.WriteString("】\n")
		sb.WriteString(body)
	}
	jsonText := func(raw json.RawMessage) string {
		if len(raw) == 0 {
			return ""
		}
		return string(raw)
	}
	appendSection("本章审查合同", contract, 14_000)

	var chapterNum int
	var chapterTitle, chapterSummary string
	if err := s.db.QueryRow(ctx,
		`SELECT chapter_num, COALESCE(title, ''), COALESCE(summary, '')
		 FROM chapters WHERE id = $1 AND project_id=$2`,
		chapterID, projectID).Scan(&chapterNum, &chapterTitle, &chapterSummary); err == nil {
		appendSection("当前章节", fmt.Sprintf("第%d章 %s\n摘要：%s", chapterNum, chapterTitle, chapterSummary), 1200)
	} else {
		return "", nil, fmt.Errorf("load logic review chapter: %w", err)
	}

	var title, genre, description, creationMode, language string
	if err := s.db.QueryRow(ctx,
		`SELECT title, COALESCE(genre, ''), COALESCE(description, ''),
		        COALESCE(creation_mode, 'prompt_only'), COALESCE(language, 'zh-CN')
		 FROM projects WHERE id = $1`,
		projectID).Scan(&title, &genre, &description, &creationMode, &language); err == nil {
		appendSection("项目信息", fmt.Sprintf("标题：%s\n题材：%s\n语言：%s\n创作模式：%s\n简介：%s", title, genre, language, creationMode, description), 1200)
	} else {
		return "", nil, fmt.Errorf("load logic review project: %w", err)
	}

	var worldContent json.RawMessage
	if err := s.db.QueryRow(ctx,
		`SELECT content FROM world_bibles WHERE project_id = $1 ORDER BY created_at DESC LIMIT 1`,
		projectID).Scan(rawJSONScanner{dst: &worldContent}); err == nil {
		appendSection("世界观设定", jsonText(worldContent), 3200)
	} else if !errors.Is(err, database.ErrNoRows) {
		return "", nil, fmt.Errorf("load logic review world bible: %w", err)
	}

	var immutableRules, mutableRules, forbiddenAnchors json.RawMessage
	if err := s.db.QueryRow(ctx,
		`SELECT immutable_rules, mutable_rules, forbidden_anchors
		 FROM world_bible_constitutions WHERE project_id = $1 ORDER BY updated_at DESC LIMIT 1`,
		projectID).Scan(
		rawJSONScanner{dst: &immutableRules},
		rawJSONScanner{dst: &mutableRules},
		rawJSONScanner{dst: &forbiddenAnchors},
	); err == nil {
		appendSection("世界宪法", fmt.Sprintf("不可变规则：%s\n可变规则：%s\n禁用锚点：%s",
			jsonText(immutableRules), jsonText(mutableRules), jsonText(forbiddenAnchors)), 2600)
	} else if !errors.Is(err, database.ErrNoRows) {
		return "", nil, fmt.Errorf("load logic review world constitution: %w", err)
	}

	var masterOutline, relationGraph, globalTimeline json.RawMessage
	if err := s.db.QueryRow(ctx,
		`SELECT master_outline, relation_graph, global_timeline
		 FROM book_blueprints WHERE project_id = $1 ORDER BY updated_at DESC LIMIT 1`,
		projectID).Scan(
		rawJSONScanner{dst: &masterOutline},
		rawJSONScanner{dst: &relationGraph},
		rawJSONScanner{dst: &globalTimeline},
	); err == nil {
		appendSection("全书蓝图", fmt.Sprintf("主线大纲：%s\n关系图：%s\n全局时间线：%s",
			jsonText(masterOutline), jsonText(relationGraph), jsonText(globalTimeline)), 3800)
	} else if !errors.Is(err, database.ErrNoRows) {
		return "", nil, fmt.Errorf("load logic review blueprint: %w", err)
	}
	resourceEvidence, err := loadStoryResourceEvidence(ctx, s.db, projectID, chapterNum)
	if err != nil {
		return "", nil, err
	}
	appendSection("资源账本与变动", resourceEvidence, 4_000)

	if chapterNum > 0 {
		var outlineTitle string
		var outlineContent json.RawMessage
		var tensionTarget float64
		if err := s.db.QueryRow(ctx,
			`SELECT COALESCE(title, ''), content, COALESCE(tension_target, 0)
			 FROM outlines
			 WHERE project_id = $1 AND level = 'chapter' AND order_num = $2
			   AND source_ref_id IS NULL
			 ORDER BY updated_at DESC, id DESC LIMIT 1`,
			projectID, chapterNum).Scan(&outlineTitle, rawJSONScanner{dst: &outlineContent}, &tensionTarget); err == nil {
			outlineTitle = CanonicalChapterTitle(outlineTitle, chapterNum)
			appendSection("本章大纲", fmt.Sprintf("标题：%s\n张力目标：%.2f\n内容：%s", outlineTitle, tensionTarget, jsonText(outlineContent)), 2400)
		} else if !errors.Is(err, database.ErrNoRows) {
			return "", nil, fmt.Errorf("load logic review outline: %w", err)
		}

		// Do not use a summary, a reference novel or an unpublished draft
		// as a verbatim continuity witness. Bound excerpts at the database
		// and fetch them in the same query as the five recent summaries.
		if rows, err := s.db.Query(ctx,
			`SELECT chapter_num, SUBSTR(COALESCE(title, ''),1,200), SUBSTR(COALESCE(summary, ''),1,900),
			        CASE WHEN chapter_num >= $3 THEN
			          SUBSTR(COALESCE(content,''), CASE WHEN LENGTH(content)>2000 THEN LENGTH(content)-1999 ELSE 1 END, 2000)
			        ELSE '' END
			 FROM chapters
			 WHERE project_id = $1 AND chapter_num < $2
			   AND status='approved' AND post_process_status='completed'
			 ORDER BY chapter_num DESC LIMIT 5`,
			projectID, chapterNum, chapterNum-2); err != nil {
			return "", nil, fmt.Errorf("load logic review previous summaries: %w", err)
		} else {
			var lines, excerpts []string
			for rows.Next() {
				var num int
				var prevTitle, summary, excerpt string
				if err := rows.Scan(&num, &prevTitle, &summary, &excerpt); err != nil {
					rows.Close()
					return "", nil, fmt.Errorf("scan logic review previous summary: %w", err)
				}
				if strings.TrimSpace(summary) != "" {
					lines = append(lines, fmt.Sprintf("第%d章 %s：%s", num, prevTitle, summary))
				}
				if strings.TrimSpace(excerpt) != "" {
					approved = append(approved, excerpt)
					excerpts = append(excerpts, fmt.Sprintf("第%d章末段原文\n%s", num, excerpt))
				}
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return "", nil, fmt.Errorf("iterate logic review previous summaries: %w", err)
			}
			rows.Close()
			// Newest first so a long older summary cannot crowd out the handoff.
			appendSection("前序章节摘要", strings.Join(lines, "\n"), 2600)
			appendSection("已审批前序正文节选（仅作事实证据，按由近到远排列）", strings.Join(excerpts, "\n\n"), 0)
		}
	}

	allowReferenceCharacters := creationModeImportsReferenceCharacters(creationMode)
	characters, err := s.loadNarrativeCharacterStateAt(
		ctx, projectID, chapterNum, allowReferenceCharacters,
	)
	if err != nil {
		return "", nil, err
	}
	relevantCharacterLines := make([]string, 0, len(characters))
	coreCharacterLines := make([]string, 0, len(characters))
	for _, character := range characters {
		mentioned := strings.Contains(content, character.name)
		if !corePromptRole(character.role) && !mentioned {
			continue
		}
		line := fmt.Sprintf(
			"%s（%s）\n档案：%s\n截至第%d章状态：%s",
			character.name, character.role, jsonText(chapterCharacterProfile(character.profile)), chapterNum,
			jsonText(character.state))
		if mentioned {
			relevantCharacterLines = append(relevantCharacterLines, line)
		} else {
			coreCharacterLines = append(coreCharacterLines, line)
		}
	}
	characterLines := append(relevantCharacterLines, coreCharacterLines...)
	appendSection("角色档案与检查点状态", strings.Join(characterLines, "\n"), 4_000)

	interactionEvidence, err := s.loadNarrativeInteractionEvidence(
		ctx, projectID, chapterNum, allowReferenceCharacters,
	)
	if err != nil {
		return "", nil, err
	}
	appendSection("人物关系与知情边界", interactionEvidence, 3_000)

	foreshadowEvidence, err := s.loadNarrativeForeshadowingEvidence(ctx, projectID, chapterNum)
	if err != nil {
		return "", nil, err
	}
	appendSection("伏笔计划与检查点状态", foreshadowEvidence, 3_000)

	if rows, err := s.db.Query(ctx,
		`SELECT term, COALESCE(definition, ''), aliases, COALESCE(category, 'general')
		 FROM glossary_terms WHERE project_id = $1 ORDER BY category, term LIMIT 80`,
		projectID); err != nil {
		return "", nil, fmt.Errorf("load logic review glossary: %w", err)
	} else {
		var lines []string
		for rows.Next() {
			var term, definition, category string
			var aliases json.RawMessage
			if err := rows.Scan(&term, &definition, rawJSONScanner{dst: &aliases}, &category); err != nil {
				rows.Close()
				return "", nil, fmt.Errorf("scan logic review glossary: %w", err)
			}
			lines = append(lines, fmt.Sprintf("%s/%s：%s；别名：%s", category, term, definition, jsonText(aliases)))
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return "", nil, fmt.Errorf("iterate logic review glossary: %w", err)
		}
		rows.Close()
		appendSection("术语表", strings.Join(lines, "\n"), 2200)
	}

	if strings.TrimSpace(sb.String()) == "" {
		return "未能读取到结构化上下文，请仅根据章节正文检查逻辑连续性，并在问题中说明上下文缺失。", nil, nil
	}
	return sb.String(), approved, nil
}
