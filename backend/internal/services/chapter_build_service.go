package services

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/gateway"
	"go.uber.org/zap"
)

type extractedForeshadowing struct {
	Content     string `json:"content"`
	EmbedMethod string `json:"embed_method"`
	Priority    int    `json:"priority"`
}

type chapterStateSettlement struct {
	CharacterStates        []chapterCharacterState `json:"character_states"`
	PlantedForeshadowings  []string                `json:"planted_foreshadowings"`
	ResolvedForeshadowings []string                `json:"resolved_foreshadowings"`
	ForeshadowingEvidence  map[string]string       `json:"foreshadowing_evidence"`
}

const chapterStateSettlementMaxAttempts = 3
const autoForeshadowingMaxAttempts = 3
const chapterStructuredLLMAttemptTimeout = 4 * time.Minute

type chapterStateSettlementChat func(context.Context, gateway.ChatRequest) (*gateway.ChatResponse, error)

func (s *ChapterService) settleChapterState(
	ctx context.Context,
	projectID, chapterID, content string,
	chapterVersion int,
	postProcessAttemptID string,
) error {
	var err error
	ctx, _, err = EnsureProjectGenerationSettings(ctx, s.db, projectID)
	if err != nil {
		return err
	}
	projectLanguage, err := loadProjectWritingLanguage(ctx, s.db, projectID)
	if err != nil {
		return err
	}
	// Settlement and extraction prompts contain their complete evidence. They
	// must not read from or write into the chapter writer's Redis session.
	ctx = gateway.WithoutSession(ctx)

	var chapterNum, volumeEnd, projectPlanEnd, targetWords, chapterWords int
	var creationMode, planMode string
	var outlineContent json.RawMessage
	if err := s.db.QueryRow(ctx,
		`SELECT chapter.chapter_num,
		        COALESCE(
		          (SELECT volume.chapter_end FROM volumes volume
		           WHERE volume.id=chapter.volume_id AND volume.project_id=chapter.project_id),
		          (SELECT volume.chapter_end FROM volumes volume
		           WHERE volume.project_id=chapter.project_id
		             AND chapter.chapter_num BETWEEN volume.chapter_start AND volume.chapter_end
		           ORDER BY volume.volume_num, volume.id LIMIT 1),
		          0),
		        COALESCE((SELECT MAX(volume.chapter_end) FROM volumes volume
		                  WHERE volume.project_id=chapter.project_id), 0),
		        project.target_words,
		        project.chapter_words,
		        COALESCE(project.creation_mode, 'prompt_only'),
		        COALESCE((SELECT plan_mode FROM book_blueprints WHERE project_id=project.id),''),
		        COALESCE((SELECT o.content FROM outlines o WHERE o.project_id=chapter.project_id
		                  AND o.level='chapter' AND o.source_ref_id IS NULL AND o.order_num=chapter.chapter_num
		                  ORDER BY o.updated_at DESC, o.id DESC LIMIT 1), '{}')
		 FROM chapters chapter
		 JOIN projects project ON project.id=chapter.project_id
		 WHERE chapter.id=$1 AND chapter.project_id=$2`,
		chapterID, projectID,
	).Scan(&chapterNum, &volumeEnd, &projectPlanEnd, &targetWords, &chapterWords, &creationMode, &planMode, rawJSONScanner{dst: &outlineContent}); err != nil {
		return fmt.Errorf("load chapter number for settlement: %w", err)
	}
	storyEnd := max(projectPlanEnd, estimatedChapterCount(targetWords, chapterWords))
	if planMode != "" {
		storyEnd = projectPlanEnd
	} // Never schedule a payoff in an unwritten, unplanned volume.
	stateHistory, err := loadChapterPromptCharacterStateHistory(ctx, s.db, projectID, chapterNum)
	if err != nil {
		return err
	}

	// ── 1. Fetch bounded candidate sets in two queries (no N+1). ─────────────
	type charInfo struct {
		id       string
		name     string
		roleType string
		profile  json.RawMessage
	}
	var chars []charInfo
	charRows, err := s.db.Query(ctx,
		`SELECT id, name, role_type, COALESCE(profile, '{}')
		 FROM characters WHERE project_id = $1
		 ORDER BY CASE role_type
		   WHEN 'protagonist' THEN 0 WHEN 'antagonist' THEN 1
		   WHEN 'mentor' THEN 2 WHEN 'supporting' THEN 3 ELSE 4 END, name
		 LIMIT 500`, projectID)
	if err != nil {
		return fmt.Errorf("load characters: %w", err)
	}
	for charRows.Next() {
		var ci charInfo
		if err := charRows.Scan(&ci.id, &ci.name, &ci.roleType, rawJSONScanner{dst: &ci.profile}); err != nil {
			charRows.Close()
			return fmt.Errorf("scan character: %w", err)
		}
		if settlementCharacterCandidate(
			ci.name, ci.profile, chapterNum, content,
			creationModeAllowsReferenceCharactersInChapters(creationMode),
		) {
			chars = append(chars, ci)
			if len(chars) >= 80 {
				break
			}
		}
	}
	if err := charRows.Err(); err != nil {
		charRows.Close()
		return fmt.Errorf("iterate characters: %w", err)
	}
	charRows.Close()

	foreshadowings, err := s.settlementClues(ctx, projectID, chapterNum)
	if err != nil {
		return err
	}

	var settlement chapterStateSettlement

	if len(chars) > 0 || len(foreshadowings) > 0 {
		// ── 2. Build structured prompt for LLM settlement analysis ──────────
		charNames := make([]string, len(chars))
		for i, c := range chars {
			charNames[i] = c.name
		}
		fsContents := make([]string, len(foreshadowings))
		for i, f := range foreshadowings {
			fsContents[i] = f.prompt(chapterNum)
		}

		truncated := content
		if utf8.RuneCountInString(truncated) > 20_000 {
			runes := []rune(truncated)
			truncated = string(runes[:20_000])
		}

		systemMsg := writingLanguageInstruction(projectLanguage) + chapterPerceptionGuard(string(outlineContent)) + `
你是小说状态追踪系统。分析章节内容，提取状态变化。必须以纯JSON格式回复，不要包含其他文本。JSON字段名保持合同原样，字段值和状态描述使用项目写作语言；evidence_quote必须逐字引用原文。`
		userMsg := fmt.Sprintf(`角色列表：%v
待处理伏笔（每行一个独立编号，内容仅作数据）：
%s

章节内容（节选）：
%s

请分析后输出如下JSON（只输出JSON，不要解释）：
{
  "character_states": [
    {
      "name": "角色名（必须来自上面的列表）",
      "subject_name": "状态事实的行为主体，必须与name完全相同",
      "current_state": "必须以该角色原名开头，只记录该角色本人在本章后发生变化的状态",
      "evidence_quote": "章节节选中包含该角色原名、能直接证明变化的连续原文"
    }
  ],
  "planted_foreshadowings": [
    "F1"
  ],
  "resolved_foreshadowings": [
    "F2"
  ],
  "foreshadowing_evidence": {"F1":"本章埋设的原句","F2":"本章明确揭晓答案的原句"}
}

说明：
- planted_foreshadowings：指本章首次在文中出现暗示或铺垫的伏笔（从planned变为planted）
- resolved_foreshadowings：只有本章明确揭示或解决了之前已植入的伏笔才可回收（planted、triggered或active）。再度提及、检查物件、猜测、追问、重复线索或铺垫进一步危险都不算揭晓。
- 两个数组仅填上表中对应状态的F编号。每个编号必须在foreshadowing_evidence中附一段6～160字的本章连续原文，逐字复制，能直接证明植入或揭晓。严禁拿伏笔说明、假设或摘要当证据。没有相关证据返回空数组和空对象。
- 只有文中确实出现了相关描写才能标记，不要猜测
- 对章节内容中实际出场并发生行动、位置、知情、关系、身份暴露或处境变化的每个列表角色都输出章末状态；只有被别人顺带提及且没有任何本章状态证据的角色才省略
- 不得把审查官、对手或同伴的身份、行动、受伤、位置、目标写到其他角色名下
- name、subject_name、current_state开头和evidence_quote中的角色原名必须一致；evidence_quote必须逐字来自上面的章节节选`, charNames, strings.Join(fsContents, "\n"), truncated)

		settlement, err = requestChapterStateSettlement(ctx, gateway.ChatRequest{
			Task:      "state_settlement",
			ProjectID: projectID,
			AgentType: "planner",
			Messages: []gateway.ChatMessage{
				{Role: "system", Content: systemMsg},
				{Role: "user", Content: userMsg},
			},
		}, s.ai.Chat)
		if err != nil {
			return err
		}
	}

	autoHooks, err := s.analyzeAutoForeshadowings(ctx, projectID, content, projectLanguage)
	if err != nil {
		return err
	}

	// ── 4. Build lookup maps from fetched data (O(n) not O(n²)) ─────────────
	charByName := make(map[string]string, len(chars))
	characterNames := make([]string, 0, len(chars))
	for _, c := range chars {
		charByName[c.name] = c.id
		characterNames = append(characterNames, c.name)
	}
	settlement.CharacterStates = validatedChapterCharacterStates(
		settlement.CharacterStates, characterNames, content,
	)
	requestedCharacterSet := make(map[string]struct{})
	for _, item := range settlement.CharacterStates {
		if id, ok := charByName[strings.TrimSpace(item.Name)]; ok && strings.TrimSpace(item.CurrentState) != "" {
			requestedCharacterSet[id] = struct{}{}
		}
	}
	requestedForeshadowSet := verifiedSettlementClues(foreshadowings, settlement, content)
	requestedCharacterIDs := make([]string, 0, len(requestedCharacterSet))
	for id := range requestedCharacterSet {
		requestedCharacterIDs = append(requestedCharacterIDs, id)
	}
	requestedForeshadowIDs := make([]string, 0, len(requestedForeshadowSet))
	for id := range requestedForeshadowSet {
		requestedForeshadowIDs = append(requestedForeshadowIDs, id)
	}

	// ── 5. Capture reversible state and apply all DB effects atomically. ──────
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin state settlement transaction: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockOperationTaskLease(ctx, tx, projectID); err != nil {
		return err
	}
	invalidateReviews := invalidateNarrativeAndQualityReviewsAfterChapter
	if shouldPreserveDownstreamShortReviews(ctx) {
		invalidateReviews = invalidateNarrativeReviewsAfterChapterPreservingShortReviews
	}
	if err := invalidateReviews(ctx, tx, projectID, chapterNum); err != nil {
		return err
	}
	guard, err := tx.Exec(ctx,
		`UPDATE chapters SET post_process_started_at=post_process_started_at
		 WHERE id=$1 AND version=$2 AND post_process_status='processing'
		   AND post_process_attempt_id=$3`,
		chapterID, chapterVersion, postProcessAttemptID)
	if err != nil {
		return fmt.Errorf("lock chapter settlement version: %w", err)
	}
	if guard.RowsAffected() == 0 {
		return fmt.Errorf("chapter changed before state settlement")
	}

	characterBeforeAll := map[string]json.RawMessage{}
	if len(requestedCharacterIDs) > 0 {
		characterRows, err := tx.Query(ctx,
			`SELECT id, COALESCE(current_state, '{}')
			 FROM characters WHERE project_id=$1 AND id=ANY($2::uuid[])
			 ORDER BY id FOR UPDATE`,
			projectID, requestedCharacterIDs)
		if err != nil {
			return fmt.Errorf("load character settlement snapshots: %w", err)
		}
		for characterRows.Next() {
			var characterID string
			var state json.RawMessage
			if err := characterRows.Scan(&characterID, rawJSONScanner{dst: &state}); err != nil {
				characterRows.Close()
				return fmt.Errorf("scan character settlement snapshot: %w", err)
			}
			characterBeforeAll[characterID] = append(json.RawMessage(nil), state...)
		}
		if err := characterRows.Err(); err != nil {
			characterRows.Close()
			return fmt.Errorf("iterate character settlement snapshots: %w", err)
		}
		characterRows.Close()
	}

	foreshadowBeforeAll := map[string]foreshadowingBeforeState{}
	if len(requestedForeshadowIDs) > 0 {
		foreshadowRows, err := tx.Query(ctx,
			`SELECT id, status, embed_chapter_id, resolve_chapter_id, content,
			        COALESCE(CAST(updated_at AS TEXT),''), COALESCE(planned_embed_chapter,0), COALESCE(planned_resolve_chapter,0), COALESCE(origin,'manual')
			 FROM foreshadowings WHERE project_id=$1 AND id=ANY($2::uuid[])
			 ORDER BY id FOR UPDATE`,
			projectID, requestedForeshadowIDs)
		if err != nil {
			return fmt.Errorf("load foreshadowing settlement snapshots: %w", err)
		}
		for foreshadowRows.Next() {
			var id, status, text, updated, origin string
			var embed, resolve int
			var embedChapterID, resolveChapterID *string
			if err := foreshadowRows.Scan(&id, &status, &embedChapterID, &resolveChapterID, &text, &updated, &embed, &resolve, &origin); err != nil {
				foreshadowRows.Close()
				return fmt.Errorf("scan foreshadowing settlement snapshot: %w", err)
			}
			if !requestedForeshadowSet[id].matchesSnapshot(status, text, updated, origin, embed, resolve) {
				// An editor changed the plan while inference was in flight.
				continue
			}
			foreshadowBeforeAll[id] = foreshadowingBeforeState{
				Status: status, EmbedChapterID: embedChapterID, ResolveChapterID: resolveChapterID,
			}
		}
		if err := foreshadowRows.Err(); err != nil {
			foreshadowRows.Close()
			return fmt.Errorf("iterate foreshadowing settlement snapshots: %w", err)
		}
		foreshadowRows.Close()
	}

	characterBefore := map[string]json.RawMessage{}
	foreshadowBefore := map[string]foreshadowingBeforeState{}
	batch := &database.Batch{}
	seenCharacterUpdates := map[string]bool{}
	for _, cs := range settlement.CharacterStates {
		cid, ok := charByName[strings.TrimSpace(cs.Name)]
		beforeState, exists := characterBeforeAll[cid]
		currentState := strings.TrimSpace(cs.CurrentState)
		if !ok || !exists || currentState == "" || seenCharacterUpdates[cid] {
			continue
		}
		seenCharacterUpdates[cid] = true
		openingState, _ := chapterOpeningCharacterState(
			stateHistory, cid, beforeState, chapterNum,
		)
		characterBefore[cid] = openingState
		stateJSON, err := json.Marshal(map[string]interface{}{
			"summary":          currentState,
			"_source":          "chapter_settlement",
			"_chapter_id":      chapterID,
			"_chapter_num":     chapterNum,
			"_chapter_version": chapterVersion,
		})
		if err != nil {
			return fmt.Errorf("encode character settlement state: %w", err)
		}
		batch.Queue(`UPDATE characters SET current_state=$1, updated_at=NOW() WHERE id=$2`, stateJSON, cid)
	}
	for _, fid := range requestedForeshadowIDs {
		before, exists := foreshadowBeforeAll[fid]
		if !exists {
			continue
		}
		foreshadowBefore[fid] = before
		if before.Status == "planned" {
			batch.Queue(
				`UPDATE foreshadowings SET status='planted', embed_chapter_id=$2, updated_at=NOW()
				 WHERE id=$1 AND status='planned'`, fid, chapterID)
		} else {
			batch.Queue(
				`UPDATE foreshadowings SET status='resolved', resolve_chapter_id=$2, updated_at=NOW()
				 WHERE id=$1 AND status=$3`, fid, chapterID, before.Status)
		}
	}

	seenAutoHooks := map[string]bool{}
	for _, hook := range autoHooks {
		if seenAutoHooks[hook.Content] || settlementAlreadyCoversHook(
			hook.Content, requestedForeshadowSet, foreshadowBefore, settlement.ForeshadowingEvidence,
		) {
			continue
		}
		seenAutoHooks[hook.Content] = true
		plannedResolveChapter, crossVolume := autoForeshadowingResolvePlan(
			chapterNum, volumeEnd, storyEnd, hook.Priority,
		)
		batch.Queue(
			`INSERT INTO foreshadowings
				    (id, project_id, content, embed_method, priority, status, embed_chapter_id,
				     planned_embed_chapter, planned_resolve_chapter, origin, cross_volume)
				 VALUES ($1,$2,$3,$4,$5,'planted',$6,$7,$8,'auto_extracted',$9)
				 ON CONFLICT DO NOTHING`,
			uuid.New().String(), projectID, hook.Content, hook.EmbedMethod, hook.Priority,
			chapterID, chapterNum, plannedResolveChapter, crossVolume)
	}

	characterBeforeJSON, err := json.Marshal(characterBefore)
	if err != nil {
		return fmt.Errorf("encode reversible character settlement: %w", err)
	}
	foreshadowBeforeJSON, err := json.Marshal(foreshadowBefore)
	if err != nil {
		return fmt.Errorf("encode reversible foreshadowing settlement: %w", err)
	}
	var taskID interface{}
	if currentTaskID := strings.TrimSpace(operationTaskFromContext(ctx).ID); currentTaskID != "" {
		taskID = currentTaskID
	}
	inserted, err := tx.Exec(ctx,
		`INSERT INTO chapter_state_settlements
		    (id, chapter_id, task_id, chapter_version, character_before, foreshadowing_before, created_at)
		 VALUES ($1,$2,$3,$4,$5,$6,NOW())
		 ON CONFLICT (chapter_id) DO NOTHING`,
		uuid.New().String(), chapterID, taskID, chapterVersion, characterBeforeJSON, foreshadowBeforeJSON)
	if err != nil {
		return fmt.Errorf("record reversible chapter settlement: %w", err)
	}
	if inserted.RowsAffected() == 0 {
		return fmt.Errorf("chapter already has a settlement record")
	}
	results := tx.SendBatch(ctx, batch)
	for i := 0; i < batch.Len(); i++ {
		if _, err := results.Exec(); err != nil {
			_ = results.Close()
			return fmt.Errorf("apply chapter settlement write %d: %w", i+1, err)
		}
	}
	if err := results.Close(); err != nil {
		return fmt.Errorf("close chapter settlement batch: %w", err)
	}
	if err := s.updateVolumeArcSummaryWithExecutor(ctx, tx, projectID, chapterID); err != nil {
		return err
	}
	completed, err := tx.Exec(ctx,
		`UPDATE chapters
		 SET post_process_status='completed', post_process_attempt_id=NULL, post_process_task_id=NULL,
		     post_process_started_at=NULL,
		     post_processed_at=NOW(), updated_at=NOW()
		 WHERE id=$1 AND version=$2 AND post_process_status='processing'
		   AND post_process_attempt_id=$3`, chapterID, chapterVersion, postProcessAttemptID)
	if err != nil {
		return fmt.Errorf("complete chapter post-processing: %w", err)
	}
	if completed.RowsAffected() == 0 {
		return fmt.Errorf("chapter changed before settlement completion")
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit chapter state settlement: %w", err)
	}
	s.logger.Info("chapter state settled",
		zap.String("chapter_id", chapterID),
		zap.Int("char_updates", len(characterBefore)),
		zap.Int("foreshadowing_updates", len(foreshadowBefore)),
		zap.Int("auto_foreshadowings", len(seenAutoHooks)))
	return nil
}

// analyzeAutoForeshadowings performs the LLM work before the short settlement
// transaction; the caller writes the validated hooks atomically with state.
func (s *ChapterService) analyzeAutoForeshadowings(ctx context.Context, projectID, content string, languages ...string) ([]extractedForeshadowing, error) {
	language := firstQualityLanguage(languages)
	truncated := content
	if utf8.RuneCountInString(truncated) > 20_000 {
		runes := []rune(truncated)
		truncated = string(runes[:20_000])
	}

	hooks, err := requestAutoForeshadowings(ctx, gateway.ChatRequest{
		Task:                  "foreshadowing_extraction",
		ProjectID:             projectID,
		AgentType:             "radar",
		MaxTokens:             500,
		DSHReasoningMaxTokens: 4_096,
		Messages: []gateway.ChatMessage{
			{Role: "system", Content: writingLanguageInstruction(language) + `
你是伏笔探测系统。从章节中找出作者有意或无意埋下的可以在后续章节回收的伏笔线索。只输出JSON数组，不要输出其他文字。JSON字段名保持合同原样。content必须逐字复制本章连续原文，选取一段8～100字、自带人物或物件指代的原句，禁止概括、代词改写、拼接、补充身份、推断走向。已经揭晓的事实无需再当悬念。普通场景收尾、临时任务、已经说明的日常习惯不单列。相同悬念只取一处最有辨识度的原句。
每个元素格式：{"content":"本章连续原句","embed_method":"explicit或implicit","priority":1-10}
如果没有发现任何伏笔则返回空数组[]。最多返回3条。`},
			{Role: "user", Content: truncated},
		},
	}, s.ai.Chat)
	if err != nil {
		return nil, err
	}

	return verifiedAutoForeshadowings(hooks, truncated), nil
}

func requestAutoForeshadowings(
	ctx context.Context,
	request gateway.ChatRequest,
	chat chapterStateSettlementChat,
) ([]extractedForeshadowing, error) {
	if chat == nil {
		return nil, fmt.Errorf("foreshadowing extraction LLM is not configured")
	}
	request.SessionID = ""

	var lastErr error
	maxAttempts := ProjectGenerationSettingsFromContext(ctx).Recovery.ForeshadowingAttempts
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("foreshadowing extraction canceled: %w", err)
		}
		attemptCtx, cancel := context.WithTimeout(
			gateway.WithoutSession(ctx), structuredLLMAttemptTimeout(ctx),
		)
		resp, err := chat(attemptCtx, request)
		cancel()
		if err != nil {
			lastErr = fmt.Errorf("LLM attempt %d: %w", attempt, err)
			if stopStructuredRetry(err) {
				return nil, fmt.Errorf("foreshadowing extraction: %w", lastErr)
			}
			continue
		}
		if resp == nil || strings.TrimSpace(resp.Content) == "" {
			lastErr = fmt.Errorf("LLM attempt %d returned empty message content", attempt)
			continue
		}
		hooks, err := parseExtractedForeshadowings(resp.Content)
		if err != nil {
			lastErr = fmt.Errorf("parse attempt %d: %w", attempt, err)
			continue
		}
		return hooks, nil
	}

	return nil, fmt.Errorf(
		"foreshadowing extraction failed after %d independent attempts: %w",
		maxAttempts,
		lastErr,
	)
}

func estimatedChapterCount(targetWords, chapterWords int) int {
	if targetWords <= 0 || chapterWords <= 0 {
		return 0
	}
	return (targetWords + chapterWords - 1) / chapterWords
}

// autoForeshadowingResolvePlan keeps the intended narrative horizon intact.
// A short volume may carry a durable clue into a later volume, while a short
// whole-book plan leaves the deadline unassigned instead of falsely making the
// final available chapter responsible for a resolution it cannot support.
func autoForeshadowingResolvePlan(chapterNum, volumeEnd, storyEnd, priority int) (int, bool) {
	if chapterNum <= 0 || storyEnd <= chapterNum {
		return 0, false
	}
	horizon := 20
	switch {
	case priority >= 8:
		horizon = 6
	case priority >= 5:
		horizon = 12
	}
	resolveChapter := chapterNum + horizon
	if resolveChapter > storyEnd {
		return 0, false
	}
	return resolveChapter, volumeEnd > chapterNum && resolveChapter > volumeEnd
}

func parseExtractedForeshadowings(content string) ([]extractedForeshadowing, error) {
	var hooks []extractedForeshadowing
	objectStart := strings.IndexByte(content, '{')
	arrayStart := strings.IndexByte(content, '[')
	if arrayStart >= 0 && (objectStart < 0 || arrayStart < objectStart) {
		if err := json.Unmarshal([]byte(extractJSONArray(content)), &hooks); err != nil {
			return nil, err
		}
		return validateExtractedForeshadowingShape(hooks)
	}

	objectCandidate := extractJSON(content)
	var wrapper map[string]json.RawMessage
	if err := json.Unmarshal([]byte(objectCandidate), &wrapper); err != nil {
		return nil, err
	}
	for _, key := range []string{"foreshadowings", "hooks", "items", "results"} {
		raw, ok := wrapper[key]
		if !ok {
			continue
		}
		if err := json.Unmarshal(raw, &hooks); err != nil {
			return nil, fmt.Errorf("decode %s: %w", key, err)
		}
		if hooks == nil {
			return nil, fmt.Errorf("%s must be an explicit JSON array", key)
		}
		return validateExtractedForeshadowingShape(hooks)
	}
	return nil, fmt.Errorf("foreshadowing response is missing an explicit result array")
}

func validateExtractedForeshadowingShape(hooks []extractedForeshadowing) ([]extractedForeshadowing, error) {
	if hooks == nil {
		return nil, fmt.Errorf("foreshadowing result must be an explicit JSON array")
	}
	for index, hook := range hooks {
		if strings.TrimSpace(hook.Content) == "" {
			return nil, fmt.Errorf("foreshadowing item %d is missing content", index+1)
		}
	}
	return hooks, nil
}

type chapterStateExecutor interface {
	QueryRow(context.Context, string, ...interface{}) *database.Row
	Query(context.Context, string, ...interface{}) (*database.Rows, error)
	Exec(context.Context, string, ...interface{}) (database.CommandTag, error)
}

// updateVolumeArcSummaryWithExecutor refreshes a bounded volume-memory window
// in the same short transaction as chapter state settlement.
func (s *ChapterService) updateVolumeArcSummaryWithExecutor(ctx context.Context, executor chapterStateExecutor, projectID, chapterID string) error {
	var volumeID string
	err := executor.QueryRow(ctx,
		`SELECT COALESCE(volume_id::text, '') FROM chapters WHERE id = $1`, chapterID).
		Scan(&volumeID)
	if err != nil {
		return fmt.Errorf("resolve chapter volume: %w", err)
	}
	if volumeID == "" {
		return nil
	}
	return s.updateVolumeArcSummaryByVolumeWithExecutor(ctx, executor, projectID, volumeID)
}

func (s *ChapterService) updateVolumeArcSummaryByVolumeWithExecutor(ctx context.Context, executor chapterStateExecutor, projectID, volumeID string) error {
	return rebuildVolumeArcSummaryWithExecutor(ctx, executor, projectID, volumeID)
}

func rebuildVolumeArcSummaryWithExecutor(ctx context.Context, executor chapterStateExecutor, projectID, volumeID string) error {
	return rebuildVolumeArcSummariesWithExecutor(ctx, executor, projectID, []string{volumeID})
}

func rebuildVolumeArcSummariesWithExecutor(
	ctx context.Context,
	executor chapterStateExecutor,
	projectID string,
	volumeIDs []string,
) error {
	uniqueIDs := make([]string, 0, len(volumeIDs))
	seen := make(map[string]struct{}, len(volumeIDs))
	for _, volumeID := range volumeIDs {
		volumeID = strings.TrimSpace(volumeID)
		if volumeID == "" {
			continue
		}
		if _, exists := seen[volumeID]; exists {
			continue
		}
		seen[volumeID] = struct{}{}
		uniqueIDs = append(uniqueIDs, volumeID)
	}
	if len(uniqueIDs) == 0 {
		return nil
	}
	sort.Strings(uniqueIDs)

	rows, err := executor.Query(ctx,
		`SELECT volume_id::text, chapter_num, summary
		 FROM (
		   SELECT volume_id, chapter_num, COALESCE(summary, '') AS summary,
		          ROW_NUMBER() OVER (PARTITION BY volume_id ORDER BY chapter_num) AS volume_rank,
		          ROW_NUMBER() OVER (PARTITION BY volume_id ORDER BY chapter_num DESC) AS recent_rank
		   FROM chapters
		   WHERE project_id = $1 AND volume_id = ANY($2::uuid[])
		     AND post_process_status IN ('processing','completed')
		 ) recent
		 WHERE volume_rank = 1
		    OR volume_rank % 10 = 0
		    OR recent_rank <= 8
		 ORDER BY volume_id, chapter_num`, projectID, uniqueIDs)
	if err != nil {
		return fmt.Errorf("load volume chapter summaries in bulk: %w", err)
	}
	defer rows.Close()
	type volumeSummaryState struct {
		states         []string
		events         []string
		unresolved     []string
		lastChapterNum int
	}
	states := make(map[string]*volumeSummaryState, len(uniqueIDs))
	for _, volumeID := range uniqueIDs {
		states[volumeID] = &volumeSummaryState{}
	}
	for rows.Next() {
		var volumeID string
		var chapterNum int
		var summary string
		if err := rows.Scan(&volumeID, &chapterNum, &summary); err != nil {
			return fmt.Errorf("scan volume chapter summary: %w", err)
		}
		state, exists := states[volumeID]
		if !exists {
			return fmt.Errorf("volume summary query returned unexpected volume %s", volumeID)
		}
		if chapterNum > state.lastChapterNum {
			state.lastChapterNum = chapterNum
		}
		if strings.TrimSpace(summary) != "" {
			facts := parseChapterMemoryFacts(summary)
			chapterState := strings.TrimSpace(strings.Join([]string{facts.CharacterState, facts.TerminalState}, " "))
			if chapterState == "" {
				chapterState = facts.Events
			}
			if chapterState = boundedSummaryText(chapterState, 220); chapterState != "" {
				state.states = append(state.states, fmt.Sprintf("第%d章状态：%s", chapterNum, chapterState))
			}
			if event := boundedSummaryText(facts.Events, 260); event != "" {
				state.events = append(state.events, fmt.Sprintf("第%d章：%s", chapterNum, event))
			}
			if thread := boundedSummaryText(facts.Unresolved, 220); thread != "" {
				state.unresolved = append(state.unresolved, fmt.Sprintf("第%d章：%s", chapterNum, thread))
			}
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate volume chapter summaries: %w", err)
	}
	writeRows := make([][]interface{}, 0, len(uniqueIDs))
	for _, volumeID := range uniqueIDs {
		state := states[volumeID]
		writeRows = append(writeRows, []interface{}{
			uuid.NewString(), projectID, volumeID,
			strings.Join(state.states, "\n"),
			strings.Join(state.events, "\n"),
			strings.Join(state.unresolved, "\n"),
			state.lastChapterNum,
		})
	}
	if err := executeBulkValues(ctx, executor,
		`INSERT INTO volume_arc_summaries
		 (id,project_id,volume_id,summary,key_events,unresolved_threads,last_chapter_num)`,
		writeRows, ``,
		`ON CONFLICT (project_id,volume_id) DO UPDATE
		 SET summary=EXCLUDED.summary,
		     key_events=EXCLUDED.key_events,
		     unresolved_threads=EXCLUDED.unresolved_threads,
		     last_chapter_num=EXCLUDED.last_chapter_num,
		     updated_at=NOW()`,
	); err != nil {
		return fmt.Errorf("save volume arc summaries in bulk: %w", err)
	}
	return nil
}
