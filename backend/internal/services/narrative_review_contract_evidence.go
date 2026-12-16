package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/novelbuilder/backend/internal/database"
)

type narrativeReviewContractSection struct {
	title string
	value string
	limit int
}

// loadNarrativeReviewContractEvidence uses a fixed number of bounded queries.
// Canonical settings belong in the long-term evidence digest so changing them
// cannot silently reuse a report produced under an older story contract.
func (s *QualityService) loadNarrativeReviewContractEvidence(
	ctx context.Context,
	projectID string,
) ([]narrativeReviewContractSection, error) {
	sections := make([]narrativeReviewContractSection, 0, 6)

	var title, genre, description, projectStyle, language, mode, projectType, fanficMode, fanficSource string
	var targetWords int
	if err := s.db.QueryRow(ctx,
		`SELECT title, COALESCE(genre,''), COALESCE(description,''), COALESCE(style_description,''),
		        COALESCE(language,'zh-CN'),
		        COALESCE(creation_mode,'prompt_only'), COALESCE(project_type,'original'),
		        COALESCE(target_words,0), COALESCE(fanfic_mode,''),
		        SUBSTR(COALESCE(fanfic_source_text,''),1,4001)
		 FROM projects WHERE id=$1`, projectID,
	).Scan(&title, &genre, &description, &projectStyle, &language, &mode, &projectType,
		&targetWords, &fanficMode, &fanficSource); err != nil {
		return nil, fmt.Errorf("load long-term review project: %w", err)
	}
	projectContract := fmt.Sprintf(
		"标题：%s\n题材：%s\n写作语言：%s\n模式：%s/%s\n目标字数：%d\n简介：%s\n人工风格要求：%s",
		title, genre, normalizeQualityLanguage(language), mode, projectType, targetWords,
		truncatePromptRunes(description, 1_200), truncatePromptRunes(projectStyle, 1_200))
	if fanficMode != "" || fanficSource != "" {
		projectContract += fmt.Sprintf("\n同人/改写模式：%s\n来源约束（有界节选）：%s",
			fanficMode, truncatePromptRunes(fanficSource, 2_500))
	}
	sections = append(sections, narrativeReviewContractSection{
		title: "项目合同", value: projectContract, limit: 5_000,
	})

	var templateRules, languageRules, rhythmRules string
	var extraDimensions json.RawMessage
	err := s.db.QueryRow(ctx,
		`SELECT COALESCE(rules_content,''), COALESCE(language_constraints,''),
		        COALESCE(rhythm_rules,''), COALESCE(audit_dimensions_extra,'{}')
		 FROM genre_templates WHERE genre=$1 LIMIT 1`, genre,
	).Scan(&templateRules, &languageRules, &rhythmRules, rawJSONScanner{dst: &extraDimensions})
	if err == nil {
		sections = append(sections, narrativeReviewContractSection{
			title: "题材模板约束",
			value: fmt.Sprintf("题材规则：%s\n语言约束：%s\n节奏规则：%s\n附加审查维度：%s",
				truncatePromptRunes(templateRules, 1_600), truncatePromptRunes(languageRules, 1_000),
				truncatePromptRunes(rhythmRules, 1_000), truncatePromptRunes(string(extraDimensions), 800)),
			limit: 4_500,
		})
	} else if !errors.Is(err, database.ErrNoRows) {
		return nil, fmt.Errorf("load long-term review genre template: %w", err)
	}

	var world json.RawMessage
	err = s.db.QueryRow(ctx,
		`SELECT content FROM world_bibles
		 WHERE project_id=$1 ORDER BY updated_at DESC, id DESC LIMIT 1`,
		projectID,
	).Scan(rawJSONScanner{dst: &world})
	if err == nil {
		sections = append(sections, narrativeReviewContractSection{
			title: "世界观设定", value: truncatePromptRunes(string(world), 7_000), limit: 7_000,
		})
	} else if !errors.Is(err, database.ErrNoRows) {
		return nil, fmt.Errorf("load long-term review world bible: %w", err)
	}

	var immutable, mutable, forbidden json.RawMessage
	err = s.db.QueryRow(ctx,
		`SELECT immutable_rules, mutable_rules, forbidden_anchors
		 FROM world_bible_constitutions
		 WHERE project_id=$1 ORDER BY updated_at DESC, id DESC LIMIT 1`,
		projectID,
	).Scan(
		rawJSONScanner{dst: &immutable},
		rawJSONScanner{dst: &mutable},
		rawJSONScanner{dst: &forbidden},
	)
	if err == nil {
		sections = append(sections, narrativeReviewContractSection{
			title: "世界宪法",
			value: fmt.Sprintf("不可变规则：%s\n可变规则：%s\n禁用锚点：%s",
				truncatePromptRunes(string(immutable), 1_800),
				truncatePromptRunes(string(mutable), 1_400),
				truncatePromptRunes(string(forbidden), 800)),
			limit: 4_000,
		})
	} else if !errors.Is(err, database.ErrNoRows) {
		return nil, fmt.Errorf("load long-term review world constitution: %w", err)
	}

	var rules, style string
	var antiAI, banned json.RawMessage
	err = s.db.QueryRow(ctx,
		`SELECT COALESCE(rules_content,''), COALESCE(style_guide,''),
		        COALESCE(anti_ai_wordlist,'[]'), COALESCE(banned_patterns,'[]')
		 FROM book_rules WHERE project_id=$1 LIMIT 1`,
		projectID,
	).Scan(&rules, &style, rawJSONScanner{dst: &antiAI}, rawJSONScanner{dst: &banned})
	if err == nil {
		sections = append(sections, narrativeReviewContractSection{
			title: "全书规则与反AI约束",
			value: fmt.Sprintf("写作规则：%s\n文风指南：%s\n反AI词表：%s\n禁用模式：%s",
				truncatePromptRunes(rules, 2_200), truncatePromptRunes(style, 1_500),
				truncatePromptRunes(string(antiAI), 600), truncatePromptRunes(string(banned), 700)),
			limit: 5_000,
		})
	} else if !errors.Is(err, database.ErrNoRows) {
		return nil, fmt.Errorf("load long-term review book rules: %w", err)
	}

	const glossaryLimit = 120
	rows, err := s.db.Query(ctx,
		`SELECT term, definition, aliases, category
		 FROM glossary_terms WHERE project_id=$1
		 ORDER BY category, term, id LIMIT $2`,
		projectID, glossaryLimit+1,
	)
	if err != nil {
		return nil, fmt.Errorf("load long-term review glossary: %w", err)
	}
	defer rows.Close()
	var glossary strings.Builder
	count := 0
	for rows.Next() {
		var term, definition, category string
		var aliases json.RawMessage
		if err := rows.Scan(&term, &definition, rawJSONScanner{dst: &aliases}, &category); err != nil {
			return nil, fmt.Errorf("scan long-term review glossary: %w", err)
		}
		if count == glossaryLimit {
			glossary.WriteString("……（术语表已按稳定顺序截断）\n")
			break
		}
		glossary.WriteString(fmt.Sprintf("[%s] %s：%s；别名：%s\n",
			category, term, truncatePromptRunes(definition, 400), truncatePromptRunes(string(aliases), 180)))
		count++
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate long-term review glossary: %w", err)
	}
	if glossary.Len() > 0 {
		sections = append(sections, narrativeReviewContractSection{
			title: "术语与专名约束", value: glossary.String(), limit: 4_000,
		})
	}
	return sections, nil
}
