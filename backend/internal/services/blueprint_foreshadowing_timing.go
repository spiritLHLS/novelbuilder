package services

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/novelbuilder/backend/internal/gateway"
	"go.uber.org/zap"
)

type timingSource struct {
	ID, Content, EmbedMethod string
	Priority, Embed, Resolve int
}

type foreshadowingTimingUpdate struct {
	source  timingSource
	id      string
	embed   int
	resolve int
}

func foreshadowingTimingWriteMode(onlyUnassigned bool) string {
	if onlyUnassigned {
		return ` AND (COALESCE(planned_embed_chapter,0)=0 OR COALESCE(planned_resolve_chapter,0)=0)
 AND COALESCE(origin,'manual') <> 'reference_analysis' AND status IN ('planned','planted')
 AND embed_chapter_id IS NULL AND resolve_chapter_id IS NULL`
	}
	return ""
}

func updateForeshadowingTimings(
	ctx context.Context,
	executor bulkWriteExecutor,
	projectID string,
	updates []foreshadowingTimingUpdate,
) (int64, error) {
	return writeForeshadowingTimings(ctx, executor, projectID, updates, true)
}

func replaceForeshadowingTimings(
	ctx context.Context,
	executor bulkWriteExecutor,
	projectID string,
	updates []foreshadowingTimingUpdate,
) (int64, error) {
	return writeForeshadowingTimings(ctx, executor, projectID, updates, false)
}

func writeForeshadowingTimings(
	ctx context.Context,
	executor bulkWriteExecutor,
	projectID string,
	updates []foreshadowingTimingUpdate,
	onlyUnassigned bool,
) (int64, error) {
	// SQLite expands each occurrence, including reused ids in CASE and IN.
	parametersPerUpdate := 5
	if onlyUnassigned {
		parametersPerUpdate += 6
	}
	rowsPerChunk := max(1, (bulkWriteParameterLimit-1)/parametersPerUpdate)
	var total int64
	for offset := 0; offset < len(updates); offset += rowsPerChunk {
		end := min(len(updates), offset+rowsPerChunk)
		var embedCase, resolveCase, ids, guard strings.Builder
		args := make([]interface{}, 0, (end-offset)*parametersPerUpdate+1)
		for index, update := range updates[offset:end] {
			base := len(args) + 1
			fmt.Fprintf(&embedCase, " WHEN $%d THEN $%d", base, base+1)
			fmt.Fprintf(&resolveCase, " WHEN $%d THEN $%d", base, base+2)
			if index > 0 {
				ids.WriteByte(',')
			}
			fmt.Fprintf(&ids, "$%d", base)
			args = append(args, update.id, update.embed, update.resolve)
			if onlyUnassigned {
				// Compare exactly the inputs used to plan this row before the model call.
				fmt.Fprintf(&guard, " WHEN $%d THEN content=$%d AND priority=$%d AND COALESCE(embed_method,'')=$%d AND COALESCE(planned_embed_chapter,0)=$%d AND COALESCE(planned_resolve_chapter,0)=$%d", base, base+3, base+4, base+5, base+6, base+7)
				v := update.source
				args = append(args, v.Content, v.Priority, v.EmbedMethod, v.Embed, v.Resolve)
			}
		}
		projectParameter := len(args) + 1
		args = append(args, projectID)
		query := fmt.Sprintf(
			`UPDATE foreshadowings
			 SET planned_embed_chapter=CASE id%s ELSE planned_embed_chapter END,
			     planned_resolve_chapter=CASE id%s ELSE planned_resolve_chapter END,
			     updated_at=NOW()
			 WHERE project_id=$%d AND id IN (%s)%s`,
			embedCase.String(), resolveCase.String(), projectParameter, ids.String(),
			foreshadowingTimingWriteMode(onlyUnassigned),
		)
		if onlyUnassigned {
			query += " AND CASE id" + guard.String() + " ELSE FALSE END"
		}
		tag, err := executor.Exec(ctx, query, args...)
		if err != nil {
			return total, fmt.Errorf("update foreshadowing timing rows %d-%d: %w", offset+1, end, err)
		}
		total += tag.RowsAffected()
	}
	return total, nil
}

// autoAssignForeshadowingTimings calibrates the complete planned foreshadowing
// ledger once all chapter outlines exist. It uses bounded reads and one short
// batch write, with no N+1 queries or long transaction.
func (s *BlueprintService) autoAssignForeshadowingTimings(ctx context.Context, projectID string, logger *zap.Logger) {
	var generatedCount, generatedStart, generatedEnd, plannedStart, plannedEnd int
	if err := s.db.QueryRow(ctx,
		`SELECT
		   (SELECT COUNT(DISTINCT order_num) FROM outlines
		     WHERE project_id=$1 AND level='chapter' AND source_ref_id IS NULL),
		   COALESCE((SELECT MIN(order_num) FROM outlines
		     WHERE project_id=$1 AND level='chapter' AND source_ref_id IS NULL), 0),
		   COALESCE((SELECT MAX(order_num) FROM outlines
		     WHERE project_id=$1 AND level='chapter' AND source_ref_id IS NULL), 0),
		   COALESCE((SELECT MIN(chapter_start) FROM volumes WHERE project_id=$1), 0),
		   COALESCE((SELECT MAX(chapter_end) FROM volumes WHERE project_id=$1), 0)`,
		projectID,
	).Scan(&generatedCount, &generatedStart, &generatedEnd, &plannedStart, &plannedEnd); err != nil {
		logger.Warn("auto-assign foreshadowing timings: load outline plan progress failed", zap.Error(err))
		return
	}
	if !foreshadowingTimingPlanCoversRange(
		generatedCount, generatedStart, generatedEnd, plannedStart, plannedEnd,
	) {
		logger.Info("auto-assign foreshadowing timings deferred until all chapter outlines exist",
			zap.Int("generated", generatedCount),
			zap.Int("generated_start", generatedStart),
			zap.Int("generated_end", generatedEnd),
			zap.Int("planned_start", plannedStart),
			zap.Int("planned_end", plannedEnd))
		return
	}

	var unassigned []timingSource
	fsRows, err := s.db.Query(ctx,
		`SELECT id, content, priority, COALESCE(embed_method, ''), COALESCE(planned_embed_chapter,0), COALESCE(planned_resolve_chapter,0)
		 FROM foreshadowings
			 WHERE project_id = $1
			   AND COALESCE(origin, 'manual') <> 'reference_analysis'
		   AND status IN ('planned','planted') AND embed_chapter_id IS NULL AND resolve_chapter_id IS NULL
		   AND (COALESCE(planned_embed_chapter,0)=0 OR COALESCE(planned_resolve_chapter,0)=0)
		 ORDER BY priority DESC, id`,
		projectID)
	if err != nil {
		logger.Warn("auto-assign foreshadowing timings: load foreshadowings failed", zap.Error(err))
		return
	}
	for fsRows.Next() {
		var f timingSource
		if err := fsRows.Scan(&f.ID, &f.Content, &f.Priority, &f.EmbedMethod, &f.Embed, &f.Resolve); err != nil {
			logger.Warn("auto-assign foreshadowing timings: scan foreshadowing failed", zap.Error(err))
			fsRows.Close()
			return
		}
		unassigned = append(unassigned, f)
	}
	if err := fsRows.Err(); err != nil {
		logger.Warn("auto-assign foreshadowing timings: iterate foreshadowings failed", zap.Error(err))
		fsRows.Close()
		return
	}
	fsRows.Close()
	if len(unassigned) == 0 {
		return
	}

	type chapterSummary struct {
		Num        int
		Title      string
		FirstEvent string
	}
	var chapters []chapterSummary
	outlineRows, err := s.db.Query(ctx,
		`SELECT order_num, title, content FROM outlines
		 WHERE project_id = $1 AND level = 'chapter' AND source_ref_id IS NULL
		 ORDER BY order_num`,
		projectID)
	if err != nil {
		logger.Warn("auto-assign foreshadowing timings: load outlines failed", zap.Error(err))
		return
	}
	for outlineRows.Next() {
		var number int
		var title string
		var content json.RawMessage
		if err := outlineRows.Scan(&number, &title, rawJSONScanner{dst: &content}); err != nil {
			logger.Warn("auto-assign foreshadowing timings: scan outline failed", zap.Error(err))
			outlineRows.Close()
			return
		}
		title = CanonicalChapterTitle(title, number)
		firstEvent := ""
		var data map[string]interface{}
		if json.Unmarshal(content, &data) == nil {
			if events, ok := data["events"].([]interface{}); ok && len(events) > 0 {
				firstEvent, _ = events[0].(string)
			}
		}
		chapters = append(chapters, chapterSummary{Num: number, Title: title, FirstEvent: firstEvent})
	}
	if err := outlineRows.Err(); err != nil {
		logger.Warn("auto-assign foreshadowing timings: iterate outlines failed", zap.Error(err))
		outlineRows.Close()
		return
	}
	outlineRows.Close()
	if len(chapters) == 0 {
		return
	}

	lastChapterNum := chapters[len(chapters)-1].Num
	firstChapterNum := chapters[0].Num
	if lastChapterNum-firstChapterNum < 5 {
		logger.Info("auto-assign foreshadowing timings skipped: chapter range is too short",
			zap.Int("last_chapter", lastChapterNum))
		return
	}
	projectLanguage, languageErr := loadProjectWritingLanguage(ctx, s.db, projectID)
	if languageErr != nil {
		logger.Warn("auto-assign foreshadowing timings: load project language failed", zap.Error(languageErr))
		projectLanguage = "zh-CN"
	}
	var prompt strings.Builder
	prompt.WriteString(writingLanguageInstruction(projectLanguage))
	prompt.WriteString("\n\n")
	prompt.WriteString("你是小说策划助手。根据以下章节大纲列表，为每条尚未分配时间点的伏笔指定【植入章节号】和【回收章节号】。\n\n")
	prompt.WriteString("## 章节大纲摘要\n")
	for _, chapter := range chapters {
		fmt.Fprintf(&prompt, "第%d章《%s》: %s\n", chapter.Num, chapter.Title, chapter.FirstEvent)
	}
	fmt.Fprintf(&prompt, "\n（已生成至第%d章）\n\n", lastChapterNum)
	prompt.WriteString("## 待统一校准的伏笔列表（序号从0开始）\n")
	for index, item := range unassigned {
		fmt.Fprintf(&prompt, "%d. [P%d] %s（埋设方式：%s，固定植入章 %d，固定回收章 %d，0 表示待补）\n", index, item.Priority, item.Content, item.EmbedMethod, item.Embed, item.Resolve)
	}
	prompt.WriteString(`
请输出JSON，为每条伏笔分配植入和回收章节号：
{
  "assignments": [
    {"idx": 0, "embed": 植入章节号, "resolve": 回收章节号},
    ...
  ]
}

约束：
- embed必须严格小于resolve，且两者至少相差5章
- 高优先级（P>=4）伏笔的resolve优先安排在高潮/转折章节
- 植入/回收章节必须在已生成的章节范围内
- 只输出JSON，无其他文字`)

	var result struct {
		Assignments []struct {
			Idx     int `json:"idx"`
			Embed   int `json:"embed"`
			Resolve int `json:"resolve"`
		} `json:"assignments"`
	}
	if err := checkOperationTaskLease(ctx, s.db, projectID); err != nil {
		logger.Warn("auto-assign foreshadowing timings: task lease lost", zap.Error(err))
		return
	}
	resp, aiErr := s.ai.Chat(ctx, gateway.ChatRequest{
		Task:      "foreshadowing_assignment",
		ProjectID: projectID,
		AgentType: "planner",
		MaxTokens: 4096,
		Messages:  []gateway.ChatMessage{{Role: "user", Content: prompt.String()}},
	})
	if aiErr != nil {
		logger.Warn("auto-assign foreshadowing timings: LLM call failed; using deterministic fallback", zap.Error(aiErr))
	} else {
		raw := extractBlueprintJSON(resp.Content)
		jsonErr := json.Unmarshal([]byte(raw), &result)
		if jsonErr != nil {
			repaired := repairBlueprintJSONSyntax(raw)
			if repaired != raw {
				jsonErr = json.Unmarshal([]byte(repaired), &result)
			}
		}
		if jsonErr != nil {
			logger.Warn("auto-assign foreshadowing timings: parse failed; using deterministic fallback",
				zap.Error(jsonErr), zap.Int("response_bytes", len(raw)))
		}
	}

	assignments := make(map[int]struct{ Embed, Resolve int }, len(result.Assignments))
	for _, assignment := range result.Assignments {
		if assignment.Idx < 0 || assignment.Idx >= len(unassigned) ||
			assignment.Embed < firstChapterNum || assignment.Resolve-assignment.Embed < 5 ||
			assignment.Resolve > lastChapterNum {
			continue
		}
		assignments[assignment.Idx] = struct{ Embed, Resolve int }{assignment.Embed, assignment.Resolve}
	}
	updates := make([]foreshadowingTimingUpdate, 0, len(unassigned))
	fallbackCount := 0
	for index, item := range unassigned {
		assignment, ok := assignments[index]
		if !ok {
			assignment.Embed, assignment.Resolve = fallbackForeshadowingTiming(
				index, len(unassigned), lastChapterNum-firstChapterNum+1,
			)
			assignment.Embed += firstChapterNum - 1
			assignment.Resolve += firstChapterNum - 1
			fallbackCount++
		}
		update, valid := planMissingTiming(item, assignment.Embed, assignment.Resolve, firstChapterNum, lastChapterNum)
		if valid {
			updates = append(updates, update)
		}
	}
	if fallbackCount > 0 {
		logger.Warn("auto-assign foreshadowing timings used deterministic fallback",
			zap.Int("count", fallbackCount), zap.Int("last_chapter", lastChapterNum))
	}
	if len(updates) == 0 {
		return
	}
	tx, updateErr := s.db.Begin(ctx)
	if updateErr != nil {
		logger.Warn("auto-assign foreshadowing timings: begin update failed", zap.Error(updateErr))
		return
	}
	defer tx.Rollback(ctx)
	if updateErr = lockOperationTaskLease(ctx, tx, projectID); updateErr != nil {
		logger.Warn("auto-assign foreshadowing timings: task lease lost before update", zap.Error(updateErr))
		return
	}
	updated, updateErr := updateForeshadowingTimings(ctx, tx, projectID, updates)
	if updateErr != nil {
		logger.Warn("auto-assign foreshadowing timings: update failed", zap.Error(updateErr))
		return
	}
	if updateErr = tx.Commit(ctx); updateErr != nil {
		logger.Warn("auto-assign foreshadowing timings: commit failed", zap.Error(updateErr))
		return
	}
	logger.Info("auto-assigned foreshadowing timings", zap.Int64("updated", updated))
}

// A manual endpoint is authoritative. When a five-chapter separation cannot
// fit the outline, leave the missing endpoint open for editorial resolution.
func planMissingTiming(src timingSource, embed, resolve, first, last int) (foreshadowingTimingUpdate, bool) {
	if src.Embed != 0 && src.Resolve != 0 {
		return foreshadowingTimingUpdate{}, false
	}
	if src.Embed != 0 {
		embed = src.Embed
		resolve = max(resolve, embed+5)
	}
	if src.Resolve != 0 {
		resolve = src.Resolve
		embed = min(embed, resolve-5)
	}
	if embed < first || resolve > last || resolve-embed < 5 {
		return foreshadowingTimingUpdate{}, false
	}
	return foreshadowingTimingUpdate{id: src.ID, source: src, embed: embed, resolve: resolve}, true
}
