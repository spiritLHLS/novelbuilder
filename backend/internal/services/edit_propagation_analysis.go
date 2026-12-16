package services

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/gateway"
	"github.com/novelbuilder/backend/internal/models"
)

func (s *EditPropagationService) findCandidates(
	ctx context.Context,
	projectID, entityType, entityID string,
) ([]impactCandidate, error) {
	rows, err := s.db.Query(ctx,
		`WITH matched AS (
		   SELECT dep.dependent_id FROM content_dependencies dep
		   JOIN chapters ch ON ch.id=dep.dependent_id AND ch.project_id=dep.project_id
		   WHERE dep.project_id=$1 AND dep.dependent_type='chapter'
		     AND dep.source_type=$2 AND dep.source_id=$3
		 )
		 SELECT ch.id, ch.chapter_num, ch.title, COALESCE(ch.summary,'')
		 FROM chapters ch WHERE ch.project_id=$1 AND (
		   ch.id IN (SELECT dependent_id FROM matched)
		   OR NOT EXISTS (SELECT 1 FROM content_dependencies dep
		     WHERE dep.project_id=ch.project_id AND dep.dependent_type='chapter' AND dep.dependent_id=ch.id)
		   OR NOT EXISTS (SELECT 1 FROM matched)
		 )
		 ORDER BY ch.chapter_num`, projectID, entityType, entityID)
	if err != nil {
		return nil, err
	}
	var out []impactCandidate
	for rows.Next() {
		var candidate impactCandidate
		if err := rows.Scan(&candidate.ID, &candidate.ChapterNum, &candidate.Title, &candidate.Summary); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, candidate)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	return out, nil
}

func (s *EditPropagationService) analyzeImpact(
	ctx context.Context,
	projectID string,
	req models.CreateChangeEventRequest,
	candidates []impactCandidate,
) ([]impactResult, string, error) {
	projectLanguage, err := loadProjectWritingLanguage(ctx, s.db, projectID)
	if err != nil {
		return nil, "", err
	}
	var list strings.Builder
	for index, candidate := range candidates {
		fmt.Fprintf(&list, "[%d] 第%d章《%s》\nID: %s\n摘要: %s\n\n",
			index+1, candidate.ChapterNum, candidate.Title, candidate.ID, candidate.Summary)
	}
	oldValue := "（无）"
	if len(req.OldSnapshot) > 0 && string(req.OldSnapshot) != "null" {
		oldValue = string(req.OldSnapshot)
	}
	newValue := "（无）"
	if len(req.NewSnapshot) > 0 && string(req.NewSnapshot) != "null" {
		newValue = string(req.NewSnapshot)
	}
	prompt := writingLanguageInstruction(projectLanguage) + "\n\n" + fmt.Sprintf(
		`你是小说连贯性分析专家。以下是一处修改，请分析哪些章节受到影响并需要更新。

## 修改信息
实体类型：%s
变更摘要：%s
旧内容：%s
新内容：%s

## 候选章节列表
%s

## 输出要求
仅返回JSON数组，格式如下，不包含任何其他文字：
[{"item_id":"<ID>","item_type":"chapter","affected":true,"impact_description":"<原因>","patch_instruction":"<具体修改指令>"}]

不受影响的章节设 "affected":false，impact_description和patch_instruction留空字符串。`,
		req.EntityType, req.ChangeSummary, oldValue, newValue, list.String())
	resp, err := s.ai.Chat(ctx, gateway.ChatRequest{
		Task: "impact_analysis", ProjectID: projectID, AgentType: "auditor",
		Messages: []gateway.ChatMessage{
			{Role: "system", Content: writingLanguageInstruction(projectLanguage) + "\n请严格按照JSON数组格式输出，不包含任何额外文字或markdown代码块；JSON字段名保持合同原样，说明和修改指令使用项目写作语言。"},
			{Role: "user", Content: prompt},
		},
	})
	if err != nil {
		return nil, "", err
	}
	raw := extractJSONArray(resp.Content)
	var results []impactResult
	if err := json.Unmarshal([]byte(raw), &results); err != nil {
		return nil, "", fmt.Errorf("parse impact JSON: %w (raw snippet: %.200s)", err, raw)
	}
	affected := 0
	for _, result := range results {
		if result.Affected {
			affected++
		}
	}
	summary := fmt.Sprintf("「%s」影响 %d/%d 个章节需要更新", req.ChangeSummary, affected, len(candidates))
	return results, summary, nil
}

func (s *EditPropagationService) createEmptyPlan(
	ctx context.Context,
	eventID, projectID, summary string,
) (*models.PatchPlan, error) {
	planID := uuid.NewString()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO patch_plans
		 (id,change_event_id,project_id,impact_summary,total_items,done_items,status,created_at,updated_at)
		 VALUES ($1,$2,$3,$4,0,0,'done',NOW(),NOW())`, planID, eventID, projectID, summary); err != nil {
		return nil, fmt.Errorf("insert empty plan: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`UPDATE change_events SET status='done',updated_at=NOW() WHERE id=$1`, eventID); err != nil {
		return nil, fmt.Errorf("complete empty change event: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.GetPlan(ctx, planID)
}

func filterAffected(items []impactResult) []impactResult {
	var out []impactResult
	for _, item := range items {
		if item.Affected {
			out = append(out, item)
		}
	}
	return out
}

func normalizeImpactResults(items []impactResult, candidates []impactCandidate, fallbackInstruction string) []impactResult {
	allowed := make(map[string]struct{}, len(candidates))
	for _, candidate := range candidates {
		allowed[candidate.ID] = struct{}{}
	}
	seen := make(map[string]struct{}, len(items))
	out := make([]impactResult, 0, len(items))
	for _, item := range items {
		item.ItemID = strings.TrimSpace(item.ItemID)
		if !item.Affected {
			continue
		}
		if _, ok := allowed[item.ItemID]; !ok {
			continue
		}
		if _, duplicate := seen[item.ItemID]; duplicate {
			continue
		}
		seen[item.ItemID] = struct{}{}
		item.ItemType = "chapter"
		item.ImpactDescription = strings.TrimSpace(item.ImpactDescription)
		if item.ImpactDescription == "" {
			item.ImpactDescription = "该章节可能受到本次变更影响"
		}
		item.PatchInstruction = strings.TrimSpace(item.PatchInstruction)
		if item.PatchInstruction == "" {
			item.PatchInstruction = strings.TrimSpace(fallbackInstruction)
		}
		out = append(out, item)
	}
	return out
}

func nullJSON(value json.RawMessage) interface{} {
	if len(value) == 0 || string(value) == "null" {
		return nil
	}
	return []byte(value)
}
