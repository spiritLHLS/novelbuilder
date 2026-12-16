package services

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
)

func positiveConfigInt(config map[string]interface{}, key string) int {
	value, ok := config[key]
	if !ok || value == nil {
		return 0
	}
	switch typed := value.(type) {
	case int:
		if typed > 0 {
			return typed
		}
	case int32:
		if typed > 0 {
			return int(typed)
		}
	case int64:
		if typed > 0 {
			return int(typed)
		}
	case float32:
		if typed > 0 {
			return int(typed)
		}
	case float64:
		if typed > 0 {
			return int(typed)
		}
	case json.Number:
		parsed, err := strconv.Atoi(typed.String())
		if err == nil && parsed > 0 {
			return parsed
		}
	case string:
		parsed, err := strconv.Atoi(strings.TrimSpace(typed))
		if err == nil && parsed > 0 {
			return parsed
		}
	}
	return 0
}

// chapterPromptContextBudget scales durable evidence with the selected model
// while reserving most of the context window for the fixed prompt and output.
func chapterPromptContextBudget(req models.GenerateChapterRequest) int {
	contextWindow := positiveConfigInt(req.LLMConfig, "context_window")
	if contextWindow <= 0 {
		return 14_000
	}
	available := contextWindow - positiveConfigInt(req.LLMConfig, "max_tokens") - 8_000
	budget := available / 4
	if budget < 14_000 {
		budget = 14_000
	}
	if budget > 180_000 {
		budget = 180_000
	}
	return budget
}

func truncatePromptRunes(value string, limit int) string {
	value = strings.TrimSpace(value)
	if limit <= 0 || value == "" {
		return ""
	}
	if utf8.RuneCountInString(value) <= limit {
		return value
	}
	runes := []rune(value)
	return strings.TrimSpace(string(runes[:limit])) + "\n……（证据已按上下文预算截断）"
}

func tailPromptRunes(value string, limit int) string {
	value = strings.TrimSpace(value)
	if limit <= 0 || value == "" {
		return ""
	}
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return strings.TrimSpace(string(runes[len(runes)-limit:]))
}

func corePromptRole(roleType string) bool {
	switch strings.ToLower(strings.TrimSpace(roleType)) {
	case "protagonist", "main", "main_character", "antagonist", "主角", "反派", "核心角色":
		return true
	default:
		return false
	}
}

// Hierarchical blueprints keep the entire character arc in one profile. Only
// the planner needs its ending. The chapter outline and settlement history
// determine which changes are due or have already happened.
func chapterCharacterProfile(profile json.RawMessage) json.RawMessage {
	var fields map[string]json.RawMessage
	if json.Unmarshal(profile, &fields) != nil || len(fields["initial_state"]) == 0 ||
		(len(fields["growth_cost"]) == 0 && len(fields["final_state"]) == 0) {
		return profile
	}
	delete(fields, "growth_cost")
	delete(fields, "final_state")
	projected, err := json.Marshal(fields)
	if err != nil {
		return profile
	}
	return projected
}

const chapterPromptSettlementHistoryLimit = 10_000

type chapterPromptCharacterStateHistory struct {
	beforeCurrent map[string]json.RawMessage
	latestChange  map[string]int
	latestPrior   map[string]int
}

// loadChapterPromptCharacterStateHistory reconstructs character state at the
// opening of chapter N from reversible settlement snapshots. One bounded query
// covers every selected character and avoids both N+1 reads and current/future
// chapter state leaking into a regeneration prompt.
func loadChapterPromptCharacterStateHistory(
	ctx context.Context,
	db *database.DB,
	projectID string,
	chapterNum int,
) (chapterPromptCharacterStateHistory, error) {
	history := chapterPromptCharacterStateHistory{
		beforeCurrent: make(map[string]json.RawMessage),
		latestChange:  make(map[string]int),
		latestPrior:   make(map[string]int),
	}
	rows, err := db.Query(ctx,
		`SELECT chapter.chapter_num, settlement.character_before
		 FROM chapter_state_settlements settlement
		 JOIN chapters chapter ON chapter.id=settlement.chapter_id
		 WHERE chapter.project_id=$1
		 ORDER BY chapter.chapter_num DESC
		 LIMIT $2`, projectID, chapterPromptSettlementHistoryLimit)
	if err != nil {
		return history, fmt.Errorf("load character settlement history for prompt: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var settledChapter int
		var raw json.RawMessage
		if err := rows.Scan(&settledChapter, rawJSONScanner{dst: &raw}); err != nil {
			return history, fmt.Errorf("scan character settlement history for prompt: %w", err)
		}
		before := map[string]json.RawMessage{}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &before); err != nil {
				return history, fmt.Errorf("decode character settlement history for chapter %d: %w", settledChapter, err)
			}
		}
		for characterID, state := range before {
			if _, exists := history.latestChange[characterID]; !exists {
				history.latestChange[characterID] = settledChapter
			}
			if settledChapter < chapterNum {
				if _, exists := history.latestPrior[characterID]; !exists {
					history.latestPrior[characterID] = settledChapter
				}
				continue
			}
			// Rows arrive newest first. Repeated assignment walks state backward
			// until this holds the snapshot immediately before chapter N.
			history.beforeCurrent[characterID] = append(json.RawMessage(nil), state...)
		}
	}
	if err := rows.Err(); err != nil {
		return history, fmt.Errorf("iterate character settlement history for prompt: %w", err)
	}
	return history, nil
}

func renderChapterPromptCharacterState(
	raw json.RawMessage,
	chapterNum int,
	latestChange int,
	latestPrior int,
	reconstructed bool,
) string {
	text := strings.TrimSpace(string(raw))
	if text == "" || text == "{}" || text == "null" || !json.Valid(raw) {
		return ""
	}
	var state map[string]interface{}
	if err := json.Unmarshal(raw, &state); err != nil || state == nil {
		return text
	}
	source, _ := state["_source"].(string)
	sourceChapter := 0
	if value, ok := state["_chapter_num"].(float64); ok {
		sourceChapter = int(value)
	}
	if source == "chapter_settlement" {
		if sourceChapter <= 0 || sourceChapter >= chapterNum {
			return ""
		}
	} else if source == "" && len(state) == 1 {
		// Older settlement code wrote only {"summary": ...}. Accept such a
		// state only when a reversible prior settlement proves its boundary.
		// An orphan summary is untrusted derived state, which is exactly the
		// shape left by interrupted/legacy failed-draft processing.
		if _, summaryOnly := state["summary"]; summaryOnly {
			provenPrior := latestPrior > 0 && latestPrior < chapterNum
			provenLatest := latestChange > 0 && latestChange < chapterNum
			if (!reconstructed && !provenLatest) || (reconstructed && !provenPrior) {
				return ""
			}
		}
	}
	delete(state, "_source")
	delete(state, "_chapter_id")
	delete(state, "_chapter_num")
	delete(state, "_chapter_version")
	if len(state) == 0 {
		return ""
	}
	clean, err := json.Marshal(state)
	if err != nil {
		return ""
	}
	return string(clean)
}

func chapterOpeningCharacterState(
	history chapterPromptCharacterStateHistory,
	characterID string,
	current json.RawMessage,
	chapterNum int,
) (json.RawMessage, bool) {
	state := current
	reconstructed := false
	if before, exists := history.beforeCurrent[characterID]; exists {
		state = before
		reconstructed = true
	}
	if renderChapterPromptCharacterState(
		state,
		chapterNum,
		history.latestChange[characterID],
		history.latestPrior[characterID],
		reconstructed,
	) == "" {
		return json.RawMessage(`{}`), reconstructed
	}
	return append(json.RawMessage(nil), state...), reconstructed
}

func (s *ChapterService) appendRelevantCharacterEvidence(
	ctx context.Context, sb *strings.Builder, projectID string, chapterNum, budget int,
	creationMode string, req models.GenerateChapterRequest, outline json.RawMessage,
) ([]string, error) {
	focus := strings.Join([]string{string(outline), req.POVCharacter, req.ContextHint}, "\n")
	stateHistory, err := loadChapterPromptCharacterStateHistory(ctx, s.db, projectID, chapterNum)
	if err != nil {
		return nil, err
	}

	rows, err := s.db.Query(ctx,
		`SELECT id, name, COALESCE(role_type, ''), COALESCE(profile, '{}'), COALESCE(current_state, '{}')
		 FROM characters
		 WHERE project_id=$1
		 ORDER BY CASE
		   WHEN LOWER(COALESCE(role_type, '')) IN ('protagonist','main','main_character','antagonist') THEN 0
		   ELSE 1 END, created_at, name
		 LIMIT 500`, projectID)
	if err != nil {
		return nil, fmt.Errorf("load characters for prompt: %w", err)
	}
	defer rows.Close()

	var section strings.Builder
	allowReferenceCharacters := creationModeAllowsReferenceCharactersInChapters(creationMode)
	selectedNames := make([]string, 0, 80)
	selectedNameSet := make(map[string]struct{}, 80)
	count := 0
	for rows.Next() && count < 80 {
		var id, name, roleType string
		var profile, state json.RawMessage
		if err := rows.Scan(&id, &name, &roleType, rawJSONScanner{dst: &profile}, rawJSONScanner{dst: &state}); err != nil {
			return nil, fmt.Errorf("scan character for prompt: %w", err)
		}
		referenceCharacter := characterImportedFromReference(profile)
		if referenceCharacter && !allowReferenceCharacters {
			continue
		}
		if !corePromptRole(roleType) && !strings.Contains(focus, name) {
			continue
		}
		label := roleType
		if referenceCharacter {
			label = "参考作品角色/" + label
		}
		section.WriteString(fmt.Sprintf("- %s（%s）: %s\n", name, label, strings.TrimSpace(string(chapterCharacterProfile(profile)))))
		promptState, reconstructed := chapterOpeningCharacterState(
			stateHistory, id, state, chapterNum,
		)
		stateText := renderChapterPromptCharacterState(
			promptState,
			chapterNum,
			stateHistory.latestChange[id],
			stateHistory.latestPrior[id],
			reconstructed,
		)
		if stateText != "" {
			section.WriteString("  当前状态：" + stateText + "\n")
		}
		selectedNames = append(selectedNames, name)
		selectedNameSet[name] = struct{}{}
		count++
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate characters for prompt: %w", err)
	}
	rows.Close()

	sb.WriteString("=== 角色状态（仅列本章相关与核心角色）===\n")
	if count == 0 {
		sb.WriteString("- 本章大纲未匹配到已登记角色；不得擅自创造有名角色。\n\n")
		return nil, nil
	}

	sb.WriteString("initial_state 是开篇背景。desire、flaw 只供理解动机与性格，不证明相关事件已经发生。当前进度以已审批正文、交接状态和本章大纲为准。\n")
	interactionRows, interactionErr := s.db.Query(ctx,
		`SELECT COALESCE(ca.name, ''), COALESCE(cb.name, ''), ci.relationship,
		        COALESCE(ci.info_known_by_a, '[]'), COALESCE(ci.info_known_by_b, '[]'),
		        COALESCE(ci.notes, ''), COALESCE(ca.profile, '{}'), COALESCE(cb.profile, '{}')
		 FROM character_interactions ci
		 JOIN characters ca ON ca.id=ci.char_a_id AND ca.project_id=ci.project_id
		 JOIN characters cb ON cb.id=ci.char_b_id AND cb.project_id=ci.project_id
		 WHERE ci.project_id=$1
		   AND (ci.first_meet_chapter IS NULL OR ci.first_meet_chapter<$2)
		   AND (ci.last_interact_chapter IS NULL OR ci.last_interact_chapter<$2)
		 ORDER BY ci.interaction_count DESC, ci.last_interact_chapter DESC, ci.updated_at DESC
		 LIMIT 500`, projectID, chapterNum)
	if interactionErr != nil {
		return nil, fmt.Errorf("load character interactions for prompt: %w", interactionErr)
	}
	wroteHeader := false
	written := 0
	for interactionRows.Next() && written < 80 {
		var fromName, toName, relation, notes string
		var knownByA, knownByB, fromProfile, toProfile json.RawMessage
		if err := interactionRows.Scan(&fromName, &toName, &relation,
			rawJSONScanner{dst: &knownByA}, rawJSONScanner{dst: &knownByB}, &notes,
			rawJSONScanner{dst: &fromProfile}, rawJSONScanner{dst: &toProfile}); err != nil {
			interactionRows.Close()
			return nil, fmt.Errorf("scan character interaction for prompt: %w", err)
		}
		if !allowReferenceCharacters && (strings.EqualFold(strings.TrimSpace(notes), "reference_analysis") ||
			characterImportedFromReference(fromProfile) || characterImportedFromReference(toProfile)) {
			continue
		}
		_, fromRelevant := selectedNameSet[fromName]
		_, toRelevant := selectedNameSet[toName]
		if !fromRelevant && !toRelevant {
			continue
		}
		if !wroteHeader {
			section.WriteString("【直接人物关系与信息边界】\n")
			wroteHeader = true
		}
		section.WriteString(fmt.Sprintf("- %s ↔ %s：%s", fromName, toName, relation))
		if strings.TrimSpace(notes) != "" {
			section.WriteString("；" + strings.TrimSpace(notes))
		}
		section.WriteString("\n")
		if text := strings.TrimSpace(string(knownByA)); text != "" && text != "[]" && text != "null" {
			section.WriteString("  " + fromName + "已知：" + text + "\n")
		}
		if text := strings.TrimSpace(string(knownByB)); text != "" && text != "[]" && text != "null" {
			section.WriteString("  " + toName + "已知：" + text + "\n")
		}
		written++
	}
	if err := interactionRows.Err(); err != nil {
		interactionRows.Close()
		return nil, fmt.Errorf("iterate character interactions for prompt: %w", err)
	}
	interactionRows.Close()
	sb.WriteString(truncatePromptRunes(section.String(), budget))
	sb.WriteString("\n\n")
	return selectedNames, nil
}

type chapterGraphContextResponse struct {
	Paths []struct {
		Names         []string `json:"names"`
		RelationTypes []string `json:"relation_types"`
		Descriptions  []string `json:"descriptions"`
		Hops          int      `json:"hops"`
	} `json:"paths"`
}

func (s *ChapterService) appendGraphRelationshipEvidence(
	ctx context.Context, sb *strings.Builder, projectID string, chapterNum int, characterNames []string, budget int,
) {
	if s.sidecarURL == "" || len(characterNames) == 0 || budget <= 0 {
		return
	}
	body, err := json.Marshal(map[string]interface{}{
		"project_id":      projectID,
		"character_names": characterNames,
		"chapter_before":  chapterNum,
		"limit":           40,
	})
	if err != nil {
		return
	}
	requestCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, s.sidecarURL+"/graph/context", bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return
	}
	var result chapterGraphContextResponse
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&result) != nil || len(result.Paths) == 0 {
		return
	}

	var section strings.Builder
	section.WriteString("=== 图谱增强：本章人物的一至二跳关系路径 ===\n")
	section.WriteString("以下结构化路径用于检查间接关系、知情链和冲突传播；不得据此虚构图中没有的事实。\n")
	for i, path := range result.Paths {
		if i >= 40 || len(path.Names) < 2 {
			break
		}
		parts := make([]string, 0, len(path.Names)*2-1)
		for index, name := range path.Names {
			parts = append(parts, name)
			if index < len(path.RelationTypes) {
				relation := path.RelationTypes[index]
				if index < len(path.Descriptions) && strings.TrimSpace(path.Descriptions[index]) != "" {
					relation += "（" + truncatePromptRunes(path.Descriptions[index], 300) + "）"
				}
				parts = append(parts, "--"+relation+"-->")
			}
		}
		section.WriteString("- " + strings.Join(parts, " ") + "\n")
	}
	sb.WriteString(truncatePromptRunes(section.String(), budget))
	sb.WriteString("\n\n")
}

type chapterPromptSummary struct {
	chapterNum int
	summary    string
	outline    json.RawMessage
}

func (s *ChapterService) loadRecentChapterSummaries(
	ctx context.Context, projectID string, chapterNum, limit int,
) ([]chapterPromptSummary, error) {
	if limit <= 0 {
		limit = 20
	}
	// The chapter row is authoritative for the current version. The summary
	// outbox can legitimately be partial after imports or interrupted optional
	// store synchronization, so a fallback-only second query would omit recent
	// chapters as soon as any older outbox row exists.
	rows, err := s.db.Query(ctx,
		`SELECT chapter.chapter_num,
		        COALESCE(NULLIF(chapter.summary,''), NULLIF(cache.summary,''), ''),
		        COALESCE(outline.content, '{}')
		 FROM chapters chapter
		 LEFT JOIN chapter_summaries cache
		   ON cache.chapter_id=chapter.id AND cache.project_id=chapter.project_id
		 LEFT JOIN outlines outline
		   ON outline.project_id=chapter.project_id
		  AND outline.level='chapter' AND outline.order_num=chapter.chapter_num
		  AND outline.source_ref_id IS NULL
		 WHERE chapter.project_id=$1 AND chapter.chapter_num<$2 AND chapter.status<>'rejected'
		   AND COALESCE(NULLIF(chapter.summary,''), NULLIF(cache.summary,''), '')<>''
		 ORDER BY chapter.chapter_num DESC LIMIT $3`,
		projectID, chapterNum, limit)
	if err != nil {
		return nil, fmt.Errorf("load recent chapter summaries: %w", err)
	}
	defer rows.Close()
	items := make([]chapterPromptSummary, 0, limit)
	for rows.Next() {
		var item chapterPromptSummary
		if err := rows.Scan(&item.chapterNum, &item.summary, rawJSONScanner{dst: &item.outline}); err != nil {
			return nil, fmt.Errorf("scan recent chapter summary: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate recent chapter summaries: %w", err)
	}
	for left, right := 0, len(items)-1; left < right; left, right = left+1, right-1 {
		items[left], items[right] = items[right], items[left]
	}
	return items, nil
}

func chapterOutlineEventsForPrompt(raw json.RawMessage) string {
	var payload struct {
		Events []string `json:"events"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &payload) != nil {
		return ""
	}
	events := make([]string, 0, min(3, len(payload.Events)))
	for _, event := range payload.Events {
		if event = boundedSummaryText(strings.TrimSpace(event), 160); event != "" {
			events = append(events, event)
		}
		if len(events) == 3 {
			break
		}
	}
	return strings.Join(events, "；")
}

func (s *ChapterService) appendRelationalContinuityEvidence(
	ctx context.Context, sb *strings.Builder, projectID string, chapterNum, budget int,
) error {
	var shortTerm, longTerm strings.Builder
	summaries, err := s.loadRecentChapterSummaries(ctx, projectID, chapterNum, chapterShortMemoryWindow)
	if err != nil {
		return err
	}
	if len(summaries) > 0 {
		shortTerm.WriteString("【近期章节摘要】\n")
		shortTerm.WriteString("前文事实以已写正文及当前摘要为准，章纲只作计划参考。发生冲突时以正文为准，不能将未完成的计划写成已经发生的事实。人物的判断不等于已经证实的事实。不得仿照摘要措辞写作。\n")
		rawSummaries := make([]string, 0, len(summaries))
		for _, item := range summaries {
			rawSummaries = append(rawSummaries, item.summary)
		}
		blockedTerms := overusedChapterMemoryTerms(rawSummaries)
		for _, item := range summaries {
			// A human correction may replace even the event itself. Never drop
			// the corrected event in favor of an earlier plan.
			facts := compactChapterSummaryForPrompt(item.summary, blockedTerms)
			plan := chapterOutlineEventsForPrompt(item.outline)
			if facts != "" || plan != "" {
				fmt.Fprintf(&shortTerm, "第%d章：%s\n", item.chapterNum, facts)
				if plan != "" && !strings.Contains(facts, plan) {
					shortTerm.WriteString("【原章纲计划，不能作为完成凭证】" + plan + "\n")
				}
			}
		}
	}

	rows, err := s.db.Query(ctx,
		`SELECT v.title, v.chapter_start, v.chapter_end,
		        COALESCE(a.summary, ''), COALESCE(a.key_events, ''),
		        COALESCE(a.unresolved_threads, ''), COALESCE(a.last_chapter_num, 0)
		 FROM volumes v
		 LEFT JOIN volume_arc_summaries a ON a.project_id=v.project_id AND a.volume_id=v.id
		 WHERE v.project_id=$1 AND v.chapter_start<=$2
		 ORDER BY v.chapter_start DESC
		 LIMIT 10`, projectID, chapterNum)
	if err != nil {
		return fmt.Errorf("load volume continuity memory: %w", err)
	}
	wroteHeader := false
	for rows.Next() {
		var title, summary, events, unresolved string
		var start, end, lastChapter int
		if err := rows.Scan(&title, &start, &end, &summary, &events, &unresolved, &lastChapter); err != nil {
			rows.Close()
			return fmt.Errorf("scan volume continuity memory: %w", err)
		}
		if summary == "" && events == "" && unresolved == "" {
			continue
		}
		if !wroteHeader {
			longTerm.WriteString("【当前卷及前卷长期记忆】\n")
			longTerm.WriteString("长期记忆是稀疏检查点和状态索引，只用于核对事实；不得模仿其中的简写措辞。\n")
			wroteHeader = true
		}
		summary, events, unresolved = compactVolumeMemoryPromptFields(summary, events, unresolved)
		longTerm.WriteString(fmt.Sprintf("- 《%s》（第%d-%d章，记忆更新至第%d章）\n", title, start, end, lastChapter))
		if summary != "" {
			longTerm.WriteString("  卷脉络：" + summary + "\n")
		}
		if events != "" {
			longTerm.WriteString("  关键事件：" + events + "\n")
		}
		if unresolved != "" {
			longTerm.WriteString("  未决线索：" + unresolved + "\n")
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate volume continuity memory: %w", err)
	}
	rows.Close()
	if shortTerm.Len() == 0 && longTerm.Len() == 0 {
		sb.WriteString("- 暂无已沉淀的前文摘要；只依据世界设定和本章大纲起笔。\n")
		return nil
	}
	shortTermBudget := budget * 62 / 100
	longTermBudget := budget - shortTermBudget
	if shortTerm.Len() > 0 {
		if longTerm.Len() == 0 {
			shortTermBudget = budget
		}
		sb.WriteString(truncatePromptRunesBalanced(shortTerm.String(), shortTermBudget))
		sb.WriteByte('\n')
	}
	if longTerm.Len() > 0 {
		if shortTerm.Len() == 0 {
			longTermBudget = budget
		}
		sb.WriteString(truncatePromptRunesBalanced(longTerm.String(), longTermBudget))
	}
	return nil
}

func (s *ChapterService) appendPreviousChapterTail(
	ctx context.Context, sb *strings.Builder, projectID string, chapterNum, budget int,
) error {
	if chapterNum <= 1 {
		return nil
	}
	var content string
	err := s.db.QueryRow(ctx,
		`SELECT COALESCE(content, '') FROM chapters WHERE project_id=$1 AND chapter_num=$2 LIMIT 1`,
		projectID, chapterNum-1).Scan(&content)
	if err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("load previous chapter tail: %w", err)
	}
	content = compactPreviousChapterTail(content, budget)
	if content == "" {
		return nil
	}
	sb.WriteString("\n=== 上一章结尾（数据库权威文本）===\n")
	sb.WriteString(content)
	sb.WriteString("\n请直接承接动作、对话和空间位置，不复述前文，不重写同一场景。\n")
	return nil
}

type promptReferenceSamples struct {
	Style   []string `json:"style"`
	Sensory []string `json:"sensory"`
}

type referenceProfileField struct {
	label string
	path  string
}

var referenceProfileFields = map[string][]referenceProfileField{
	"style": {
		{label: "句法", path: "sentence"},
		{label: "节奏", path: "rhythm.rhythm_type"},
		{label: "平均句长", path: "sentence.avg_length"},
		{label: "句长离散", path: "sentence.std_length"},
		{label: "比喻密度", path: "rhetoric.metaphor_density"},
		{label: "问句比例", path: "punctuation.question_ratio"},
		{label: "感叹比例", path: "punctuation.exclamation_ratio"},
		{label: "逗句比例", path: "punctuation.comma_period_ratio"},
		{label: "词汇多样度", path: "lexical.unique_ratio"},
	},
	"narrative": {
		{label: "视角", path: "pov.type"},
		{label: "视角范围", path: "pov.subtype"},
		{label: "时间组织", path: "timeline.type"},
		{label: "整体节奏", path: "pacing.overall"},
		{label: "平均段长", path: "pacing.avg_paragraph_length"},
		{label: "短段比例", path: "pacing.short_paragraph_ratio"},
		{label: "对白密度", path: "dialogue_ratio.density"},
		{label: "对白字符比例", path: "dialogue_ratio.dialogue_char_ratio"},
		{label: "平均对白长度", path: "dialogue_ratio.avg_dialogue_length"},
		{label: "主要叙事模式", path: "narrative_mode.dominant_mode"},
		{label: "叙述比例", path: "narrative_mode.narration_ratio"},
		{label: "描写比例", path: "narrative_mode.description_ratio"},
		{label: "议论比例", path: "narrative_mode.argumentation_ratio"},
		{label: "抒情比例", path: "narrative_mode.lyricism_ratio"},
	},
	"atmosphere": {
		{label: "主导基调", path: "tone.dominant"},
		{label: "基调强度", path: "tone.intensity"},
		{label: "紧张比例", path: "emotion_profile.tense_ratio"},
		{label: "主导情绪", path: "emotion_profile.dominant_emotion"},
		{label: "主导感官", path: "sensory_profile.dominant_sense"},
		{label: "视觉比例", path: "sensory_profile.visual.ratio"},
		{label: "听觉比例", path: "sensory_profile.auditory.ratio"},
		{label: "触觉比例", path: "sensory_profile.tactile.ratio"},
		{label: "嗅觉比例", path: "sensory_profile.olfactory.ratio"},
	},
}

func compactReferenceProfileLayer(raw json.RawMessage, layer string) string {
	if len(raw) == 0 || string(raw) == "null" || string(raw) == "{}" {
		return ""
	}
	var document map[string]interface{}
	if err := json.Unmarshal(raw, &document); err != nil {
		return ""
	}
	parts := make([]string, 0, len(referenceProfileFields[layer]))
	seen := make(map[string]struct{}, len(referenceProfileFields[layer]))
	for _, field := range referenceProfileFields[layer] {
		value, ok := referenceProfileScalar(document, field.path)
		if !ok {
			continue
		}
		formatted := formatReferenceProfileScalar(value)
		if formatted == "" {
			continue
		}
		key := field.label + "=" + formatted
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		parts = append(parts, key)
	}
	if len(parts) > 0 {
		return strings.Join(parts, "；")
	}
	// Imported bundles may contain a small custom profile instead of the built-in
	// analyzer schema. Preserve that evidence, but never let an unknown document
	// consume the chapter context budget.
	return truncatePromptRunes(strings.TrimSpace(string(raw)), 1_200)
}

func referenceProfileScalar(document map[string]interface{}, path string) (interface{}, bool) {
	var current interface{} = document
	for _, segment := range strings.Split(path, ".") {
		object, ok := current.(map[string]interface{})
		if !ok {
			return nil, false
		}
		current, ok = object[segment]
		if !ok {
			return nil, false
		}
	}
	switch current.(type) {
	case string, float64, bool, json.Number:
		return current, true
	default:
		return nil, false
	}
}

func formatReferenceProfileScalar(value interface{}) string {
	switch typed := value.(type) {
	case string:
		return truncatePromptRunes(strings.TrimSpace(typed), 120)
	case float64:
		return strconv.FormatFloat(typed, 'f', -1, 64)
	case json.Number:
		return typed.String()
	case bool:
		return strconv.FormatBool(typed)
	default:
		return ""
	}
}

func decodePromptReferenceSamples(raw json.RawMessage) []string {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var cache promptReferenceSamples
	if json.Unmarshal(raw, &cache) == nil && (len(cache.Style) > 0 || len(cache.Sensory) > 0) {
		return append(cache.Style, cache.Sensory...)
	}
	var samples []string
	if json.Unmarshal(raw, &samples) == nil {
		return samples
	}
	return nil
}

func (s *ChapterService) appendRelationalReferenceStyleEvidence(
	ctx context.Context, sb *strings.Builder, projectID string, budget int,
) error {
	rows, err := s.db.Query(ctx,
		`SELECT title, COALESCE(style_layer, '{}'), COALESCE(narrative_layer, '{}'),
		        COALESCE(atmosphere_layer, '{}'), COALESCE(sample_texts, '{}')
		 FROM reference_materials r
		 WHERE r.project_id=$1 AND r.status='completed'
		   AND `+completedReferenceSourcePredicate+`
		 ORDER BY r.created_at DESC
		 LIMIT 5`, projectID)
	if err != nil {
		return fmt.Errorf("load reference style evidence: %w", err)
	}

	var profiles strings.Builder
	samples := make([]string, 0, 8)
	for rows.Next() {
		var title string
		var style, narrative, atmosphere, sampleRaw json.RawMessage
		if err := rows.Scan(&title, rawJSONScanner{dst: &style}, rawJSONScanner{dst: &narrative},
			rawJSONScanner{dst: &atmosphere}, rawJSONScanner{dst: &sampleRaw}); err != nil {
			rows.Close()
			return fmt.Errorf("scan reference style evidence: %w", err)
		}
		profiles.WriteString("- 《" + title + "》分析画像\n")
		if text := compactReferenceProfileLayer(style, "style"); text != "" {
			profiles.WriteString("  句法与用词：" + text + "\n")
		}
		if text := compactReferenceProfileLayer(narrative, "narrative"); text != "" {
			profiles.WriteString("  叙事组织：" + text + "\n")
		}
		if text := compactReferenceProfileLayer(atmosphere, "atmosphere"); text != "" {
			profiles.WriteString("  氛围策略：" + text + "\n")
		}
		for _, sample := range decodePromptReferenceSamples(sampleRaw) {
			if strings.TrimSpace(sample) != "" && len(samples) < 8 {
				samples = append(samples, truncatePromptRunes(sample, 1_200))
			}
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate reference style evidence: %w", err)
	}
	rows.Close()

	if len(samples) == 0 {
		fallbackRows, fallbackErr := s.db.Query(ctx,
			`SELECT c.title, c.content
			 FROM reference_book_chapters c
			 JOIN reference_materials r ON r.id=c.ref_id
			 WHERE r.project_id=$1 AND r.status='completed'
			   AND `+completedReferenceSourcePredicate+`
			   AND NOT c.is_deleted AND c.content<>''
			 ORDER BY c.ref_id, c.chapter_no
			 LIMIT 64`, projectID)
		if fallbackErr != nil {
			return fmt.Errorf("load fallback reference style evidence: %w", fallbackErr)
		}
		for fallbackRows.Next() {
			var title, content string
			if err := fallbackRows.Scan(&title, &content); err != nil {
				fallbackRows.Close()
				return fmt.Errorf("scan fallback reference style evidence: %w", err)
			}
			if referenceChapterEligibleForStyle(title, content) && len(samples) < 8 {
				samples = append(samples, "《"+title+"》片段："+truncatePromptRunes(content, 1_200))
			}
		}
		if err := fallbackRows.Err(); err != nil {
			fallbackRows.Close()
			return fmt.Errorf("iterate fallback reference style evidence: %w", err)
		}
		fallbackRows.Close()
	}

	if profiles.Len() == 0 && len(samples) == 0 {
		return nil
	}
	var section strings.Builder
	section.WriteString("\n=== 参考书风格画像（只学习技法，必须原创）===\n")
	section.WriteString("参考材料只用于抽象学习句长、节奏、视角、信息释放和感官比例。严禁复用其专名、人物关系、世界规则、事件链、独特意象、连续句式或原句；存在冲突时始终以本项目世界宪法和大纲为准。\n")
	section.WriteString(profiles.String())
	if len(samples) > 0 {
		section.WriteString("【技法样本】\n")
		for i, sample := range samples {
			section.WriteString(fmt.Sprintf("样本%d：%s\n", i+1, sample))
		}
	}
	sb.WriteString(truncatePromptRunes(section.String(), budget))
	sb.WriteString("\n")
	return nil
}

func promptMemoryBudgets(req models.GenerateChapterRequest) (characters, continuity, previousTail, references int) {
	total := chapterPromptContextBudget(req)
	characters = min(30_000, max(4_000, total*18/100))
	continuity = min(45_000, max(5_000, total*28/100))
	previousTail = min(3_000, max(1_200, total*3/100))
	references = min(45_000, max(5_000, total*28/100))
	return
}
