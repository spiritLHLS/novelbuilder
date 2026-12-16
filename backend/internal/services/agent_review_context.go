package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
)

const (
	agentReviewBriefingMaxRunes = 64_000
	agentReviewMaxRounds        = 3
)

// NormalizeAgentReviewRequest is shared by the JSON and SSE entrypoints. The
// service repeats this validation so internal callers cannot bypass the cost
// and target-scope limits.
func NormalizeAgentReviewRequest(req models.AgentReviewRequest) (models.AgentReviewRequest, error) {
	req.Scope = strings.ToLower(strings.TrimSpace(req.Scope))
	req.TargetID = strings.TrimSpace(req.TargetID)
	if req.Scope == "" {
		req.Scope = "full"
	}
	if req.Rounds == 0 {
		req.Rounds = 3
	}
	if req.Rounds < 1 || req.Rounds > agentReviewMaxRounds {
		return req, fmt.Errorf("%w: rounds must be between 1 and %d",
			ErrInvalidAgentReviewRequest, agentReviewMaxRounds)
	}

	switch req.Scope {
	case "full":
		// A stale selection in the UI must not silently narrow a full review.
		req.TargetID = ""
	case "blueprint":
		if req.TargetID != "" {
			if _, err := uuid.Parse(req.TargetID); err != nil {
				return req, fmt.Errorf("%w: target_id must be a UUID", ErrInvalidAgentReviewRequest)
			}
		}
	case "chapter":
		if req.TargetID == "" {
			return req, fmt.Errorf("%w: target_id is required for chapter scope", ErrInvalidAgentReviewRequest)
		}
		if _, err := uuid.Parse(req.TargetID); err != nil {
			return req, fmt.Errorf("%w: target_id must be a UUID", ErrInvalidAgentReviewRequest)
		}
	default:
		return req, fmt.Errorf("%w: scope must be full, blueprint, or chapter", ErrInvalidAgentReviewRequest)
	}
	return req, nil
}

type agentReviewEvidenceBuilder struct {
	b         strings.Builder
	remaining int
}

func newAgentReviewEvidenceBuilder() *agentReviewEvidenceBuilder {
	b := &agentReviewEvidenceBuilder{remaining: agentReviewBriefingMaxRunes}
	b.write("# 分层审查证据包\n\n")
	b.write("证据按全书结构、长期记忆、局部章节三个层级组织。不得用抽样缺失推断事实不存在；必须区分已写正文、规划大纲和历史审查结论。\n\n")
	return b
}

func (b *agentReviewEvidenceBuilder) write(value string) {
	if b.remaining <= 0 || value == "" {
		return
	}
	runes := []rune(value)
	if len(runes) > b.remaining {
		runes = runes[:b.remaining]
	}
	b.b.WriteString(string(runes))
	b.remaining -= len(runes)
}

func (b *agentReviewEvidenceBuilder) appendSection(title, value string, sectionLimit int) {
	value = strings.TrimSpace(value)
	if value == "" || b.remaining <= 0 {
		return
	}
	header := "## " + title + "\n"
	headerRunes := utf8.RuneCountInString(header)
	if b.remaining <= headerRunes+32 {
		return
	}
	limit := min(sectionLimit, b.remaining-headerRunes-2)
	value = truncateAgentReviewEvidence(value, limit)
	b.write(header)
	b.write(value)
	b.write("\n\n")
}

func (b *agentReviewEvidenceBuilder) String() string { return b.b.String() }

func truncateAgentReviewEvidence(value string, limit int) string {
	value = strings.TrimSpace(value)
	if limit <= 0 || utf8.RuneCountInString(value) <= limit {
		return value
	}
	const marker = "\n……（本节证据已按上下文预算截断）"
	markerLen := utf8.RuneCountInString(marker)
	if limit <= markerLen {
		return string([]rune(value)[:limit])
	}
	return strings.TrimSpace(string([]rune(value)[:limit-markerLen])) + marker
}

type agentReviewChapterTarget struct {
	number  int
	title   string
	content string
	summary string
}

// buildBriefing gathers a bounded macro/meso/micro evidence pack. Every query
// is set based and checked; a database failure must never become an apparently
// valid but incomplete literary review.
func (s *AgentReviewService) buildBriefing(
	ctx context.Context, projectID string, req models.AgentReviewRequest,
) (string, error) {
	var title, genre, description, style, language, creationMode string
	var targetWords, chapterWords int
	if err := s.db.QueryRow(ctx,
		`SELECT title, COALESCE(genre,''), COALESCE(description,''),
		        COALESCE(style_description,''), COALESCE(language,''),
		        target_words, chapter_words, COALESCE(creation_mode,'prompt_only')
		 FROM projects WHERE id=$1`, projectID,
	).Scan(&title, &genre, &description, &style, &language, &targetWords, &chapterWords, &creationMode); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return "", fmt.Errorf("%w: project", ErrAgentReviewTargetNotFound)
		}
		return "", fmt.Errorf("load agent review project: %w", err)
	}

	var chapterTarget *agentReviewChapterTarget
	if req.Scope == "chapter" {
		chapterTarget = &agentReviewChapterTarget{}
		if err := s.db.QueryRow(ctx,
			`SELECT chapter_num, COALESCE(title,''), COALESCE(content,''), COALESCE(summary,'')
			 FROM chapters WHERE id=$1 AND project_id=$2`, req.TargetID, projectID,
		).Scan(&chapterTarget.number, &chapterTarget.title, &chapterTarget.content, &chapterTarget.summary); err != nil {
			if errors.Is(err, database.ErrNoRows) {
				return "", fmt.Errorf("%w: chapter", ErrAgentReviewTargetNotFound)
			}
			return "", fmt.Errorf("load agent review chapter: %w", err)
		}
	}

	b := newAgentReviewEvidenceBuilder()
	projectBudget, worldBudget, blueprintBudget := 3_500, 6_000, 9_000
	volumeBudget, characterBudget, outlineBudget := 2_500, 8_000, 12_000
	foreshadowBudget, memoryBudget, chapterFlowBudget := 7_000, 6_000, 8_000
	if chapterTarget != nil {
		projectBudget, worldBudget, blueprintBudget = 3_000, 5_000, 6_000
		volumeBudget, characterBudget, outlineBudget = 2_000, 7_000, 9_000
		foreshadowBudget, memoryBudget, chapterFlowBudget = 6_000, 5_000, 6_000
	}
	b.appendSection("项目审查合同", fmt.Sprintf(
		"标题：%s\n类型：%s\n语言：%s\n目标字数：%d\n目标章均字数：%d\n简介：%s\n文风：%s\n审查范围：%s",
		title, genre, language, targetWords, chapterWords,
		truncatePromptRunes(description, 1_500), truncatePromptRunes(style, 1_500), req.Scope,
	), projectBudget)

	world, err := s.loadAgentReviewWorld(ctx, projectID)
	if err != nil {
		return "", err
	}
	b.appendSection("世界观与硬约束（宏观）", world, worldBudget)

	blueprint, err := s.loadAgentReviewBlueprint(ctx, projectID, req)
	if err != nil {
		return "", err
	}
	b.appendSection("总纲、关系与全局时间线（宏观）", blueprint, blueprintBudget)

	volumes, err := s.loadAgentReviewVolumes(ctx, projectID)
	if err != nil {
		return "", err
	}
	b.appendSection("分卷边界（中观）", volumes, volumeBudget)

	if chapterTarget != nil {
		b.appendSection(fmt.Sprintf("本次局部审查目标：第%d章《%s》", chapterTarget.number, chapterTarget.title),
			fmt.Sprintf("既有摘要：%s\n\n正文：\n%s",
				truncatePromptRunes(chapterTarget.summary, 1_500), chapterTarget.content), 12_000)
	}

	characters, err := s.loadAgentReviewCharacters(
		ctx, projectID, creationModeImportsReferenceCharacters(creationMode),
	)
	if err != nil {
		return "", err
	}
	b.appendSection("角色设定与当前状态（宏观/中观）", characters, characterBudget)

	targetChapter := 0
	if chapterTarget != nil {
		targetChapter = chapterTarget.number
	}
	outlines, err := s.loadAgentReviewOutlines(ctx, projectID, req.Scope, targetChapter)
	if err != nil {
		return "", err
	}
	b.appendSection("结构与章节大纲（中观/局部）", outlines, outlineBudget)

	foreshadowings, err := s.loadAgentReviewForeshadowings(ctx, projectID, req.Scope, targetChapter)
	if err != nil {
		return "", err
	}
	b.appendSection("伏笔生命周期（跨章/跨卷）", foreshadowings, foreshadowBudget)

	reviewMemory, err := s.loadAgentReviewLongMemory(ctx, projectID)
	if err != nil {
		return "", err
	}
	b.appendSection("既有长期审查记忆", reviewMemory, memoryBudget)

	chapterFlow, err := s.loadAgentReviewChapterFlow(ctx, projectID, req.Scope, targetChapter)
	if err != nil {
		return "", err
	}
	b.appendSection("已写章节脉络（短期事实抽样）", chapterFlow, chapterFlowBudget)
	return b.String(), nil
}

func (s *AgentReviewService) loadAgentReviewWorld(ctx context.Context, projectID string) (string, error) {
	var world, immutable, mutable, forbidden json.RawMessage
	worldErr := s.db.QueryRow(ctx,
		`SELECT content FROM world_bibles WHERE project_id=$1 ORDER BY created_at DESC LIMIT 1`, projectID,
	).Scan(rawJSONScanner{dst: &world})
	if worldErr != nil && !errors.Is(worldErr, database.ErrNoRows) {
		return "", fmt.Errorf("load agent review world bible: %w", worldErr)
	}
	constitutionErr := s.db.QueryRow(ctx,
		`SELECT immutable_rules, mutable_rules, forbidden_anchors
		 FROM world_bible_constitutions WHERE project_id=$1`, projectID,
	).Scan(rawJSONScanner{dst: &immutable}, rawJSONScanner{dst: &mutable}, rawJSONScanner{dst: &forbidden})
	if constitutionErr != nil && !errors.Is(constitutionErr, database.ErrNoRows) {
		return "", fmt.Errorf("load agent review world constitution: %w", constitutionErr)
	}
	if errors.Is(worldErr, database.ErrNoRows) && errors.Is(constitutionErr, database.ErrNoRows) {
		return "", nil
	}
	return fmt.Sprintf("世界圣经：%s\n不可变规则：%s\n可变规则：%s\n禁区：%s",
		string(world), string(immutable), string(mutable), string(forbidden)), nil
}

func (s *AgentReviewService) loadAgentReviewBlueprint(
	ctx context.Context, projectID string, req models.AgentReviewRequest,
) (string, error) {
	var master, relations, timeline json.RawMessage
	query := `SELECT master_outline, relation_graph, global_timeline
	          FROM book_blueprints WHERE project_id=$1 ORDER BY created_at DESC LIMIT 1`
	args := []interface{}{projectID}
	if req.Scope == "blueprint" && req.TargetID != "" {
		query = `SELECT master_outline, relation_graph, global_timeline
		         FROM book_blueprints WHERE project_id=$1 AND id=$2`
		args = append(args, req.TargetID)
	}
	err := s.db.QueryRow(ctx, query, args...).Scan(
		rawJSONScanner{dst: &master}, rawJSONScanner{dst: &relations}, rawJSONScanner{dst: &timeline})
	if errors.Is(err, database.ErrNoRows) {
		if req.Scope == "blueprint" {
			return "", fmt.Errorf("%w: blueprint", ErrAgentReviewTargetNotFound)
		}
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("load agent review blueprint: %w", err)
	}
	return fmt.Sprintf("主线总纲：%s\n角色关系：%s\n全局时间线：%s",
		string(master), string(relations), string(timeline)), nil
}

func (s *AgentReviewService) loadAgentReviewVolumes(ctx context.Context, projectID string) (string, error) {
	rows, err := s.db.Query(ctx,
		`SELECT volume_num, COALESCE(title,''), chapter_start, chapter_end, status
		 FROM volumes WHERE project_id=$1 ORDER BY volume_num`, projectID)
	if err != nil {
		return "", fmt.Errorf("load agent review volumes: %w", err)
	}
	defer rows.Close()
	var out strings.Builder
	for rows.Next() {
		var number, start, end int
		var title, status string
		if err := rows.Scan(&number, &title, &start, &end, &status); err != nil {
			return "", fmt.Errorf("scan agent review volume: %w", err)
		}
		fmt.Fprintf(&out, "- 第%d卷《%s》：第%d-%d章，状态=%s\n", number, title, start, end, status)
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("iterate agent review volumes: %w", err)
	}
	return out.String(), nil
}

type agentReviewCharacter struct {
	name, role     string
	profile, state json.RawMessage
}

func (s *AgentReviewService) loadAgentReviewCharacters(
	ctx context.Context, projectID string, allowReferenceCharacters bool,
) (string, error) {
	rows, err := s.db.Query(ctx,
		`SELECT name, COALESCE(role_type,''), profile, COALESCE(current_state,'{}')
		 FROM characters WHERE project_id=$1
		 ORDER BY CASE WHEN LOWER(COALESCE(role_type,'')) IN
		 ('protagonist','main','main_character','antagonist') THEN 0 ELSE 1 END, created_at, name`, projectID)
	if err != nil {
		return "", fmt.Errorf("load agent review characters: %w", err)
	}
	defer rows.Close()
	items := make([]agentReviewCharacter, 0, 80)
	for rows.Next() {
		var item agentReviewCharacter
		if err := rows.Scan(&item.name, &item.role, rawJSONScanner{dst: &item.profile}, rawJSONScanner{dst: &item.state}); err != nil {
			return "", fmt.Errorf("scan agent review character: %w", err)
		}
		if allowReferenceCharacters || !characterImportedFromReference(item.profile) {
			items = append(items, item)
		}
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("iterate agent review characters: %w", err)
	}
	selected := evenlySampleAgentReview(items, 80)
	var out strings.Builder
	fmt.Fprintf(&out, "角色总数=%d，本次提供=%d。\n", len(items), len(selected))
	for _, item := range selected {
		fmt.Fprintf(&out, "- %s（%s）设定=%s；当前状态=%s\n", item.name, item.role,
			truncatePromptRunes(string(item.profile), 700), truncatePromptRunes(string(item.state), 500))
	}
	return out.String(), nil
}

type agentReviewOutline struct {
	level, title string
	order        int
	content      json.RawMessage
	tension      float64
}

func (s *AgentReviewService) loadAgentReviewOutlines(
	ctx context.Context, projectID, scope string, targetChapter int,
) (string, error) {
	rows, err := s.db.Query(ctx,
		`SELECT level, order_num, COALESCE(title,''), content, tension_target
		 FROM outlines WHERE project_id=$1 AND source_ref_id IS NULL
		 ORDER BY CASE level WHEN 'macro' THEN 1 WHEN 'meso' THEN 2 WHEN 'micro' THEN 3 WHEN 'chapter' THEN 4 ELSE 5 END,
		          order_num, id`, projectID)
	if err != nil {
		return "", fmt.Errorf("load agent review outlines: %w", err)
	}
	defer rows.Close()
	var structural, chapters []agentReviewOutline
	for rows.Next() {
		var item agentReviewOutline
		if err := rows.Scan(&item.level, &item.order, &item.title,
			rawJSONScanner{dst: &item.content}, &item.tension); err != nil {
			return "", fmt.Errorf("scan agent review outline: %w", err)
		}
		if item.level == "chapter" {
			item.title = CanonicalChapterTitle(item.title, item.order)
			chapters = append(chapters, item)
		} else {
			structural = append(structural, item)
		}
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("iterate agent review outlines: %w", err)
	}

	selectedStructural := evenlySampleAgentReview(structural, 60)
	selectedChapters := evenlySampleAgentReview(chapters, 140)
	if scope == "chapter" {
		selectedStructural = evenlySampleAgentReview(structural, 40)
		selectedChapters = selectedChapters[:0]
		for _, item := range chapters {
			if item.order >= targetChapter-6 && item.order <= targetChapter+6 {
				selectedChapters = append(selectedChapters, item)
			}
		}
	}

	var out strings.Builder
	fmt.Fprintf(&out, "结构大纲=%d（提供%d），章节大纲=%d（提供%d）。章节大纲为均匀抽样或目标邻域，不代表其余章节不存在。\n",
		len(structural), len(selectedStructural), len(chapters), len(selectedChapters))
	for _, item := range append(selectedStructural, selectedChapters...) {
		fmt.Fprintf(&out, "- [%s #%d] %s（张力 %.2f）：%s\n", item.level, item.order, item.title,
			item.tension, truncatePromptRunes(string(item.content), 800))
	}
	return out.String(), nil
}

type agentReviewForeshadowing struct {
	content, embedMethod, resolveMethod, status string
	priority, embedChapter, resolveChapter      int
}

func (s *AgentReviewService) loadAgentReviewForeshadowings(
	ctx context.Context, projectID, scope string, targetChapter int,
) (string, error) {
	rows, err := s.db.Query(ctx,
		`SELECT content, COALESCE(embed_method,''), COALESCE(resolve_method,''),
		        COALESCE(status,''), priority, planned_embed_chapter, planned_resolve_chapter
			 FROM foreshadowings WHERE project_id=$1
			   AND COALESCE(origin, 'manual') <> 'reference_analysis'
			   AND (COALESCE(origin, 'manual') <> 'auto_extracted'
			        OR (embed_chapter_id IS NOT NULL AND EXISTS (
			              SELECT 1 FROM chapter_state_settlements settlement
			              WHERE settlement.chapter_id=foreshadowings.embed_chapter_id)))
		 ORDER BY CASE WHEN status IN ('planted','active') THEN 0 ELSE 1 END, priority DESC, created_at, id`, projectID)
	if err != nil {
		return "", fmt.Errorf("load agent review foreshadowings: %w", err)
	}
	defer rows.Close()
	items := make([]agentReviewForeshadowing, 0, 120)
	for rows.Next() {
		var item agentReviewForeshadowing
		if err := rows.Scan(&item.content, &item.embedMethod, &item.resolveMethod, &item.status,
			&item.priority, &item.embedChapter, &item.resolveChapter); err != nil {
			return "", fmt.Errorf("scan agent review foreshadowing: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("iterate agent review foreshadowings: %w", err)
	}
	selected := evenlySampleAgentReview(items, 120)
	if scope == "chapter" {
		selected = selected[:0]
		for _, item := range items {
			nearTarget := (item.embedChapter >= targetChapter-10 && item.embedChapter <= targetChapter+10) ||
				(item.resolveChapter >= targetChapter-10 && item.resolveChapter <= targetChapter+10)
			if nearTarget || item.status == "planted" || item.status == "active" {
				selected = append(selected, item)
				if len(selected) == 100 {
					break
				}
			}
		}
	}
	var out strings.Builder
	fmt.Fprintf(&out, "伏笔总数=%d，本次提供=%d。\n", len(items), len(selected))
	for _, item := range selected {
		fmt.Fprintf(&out, "- [%s/P%d/计划%d→%d] %s；埋设=%s；回收=%s\n",
			item.status, item.priority, item.embedChapter, item.resolveChapter,
			truncatePromptRunes(item.content, 500), item.embedMethod, item.resolveMethod)
	}
	return out.String(), nil
}

func (s *AgentReviewService) loadAgentReviewLongMemory(ctx context.Context, projectID string) (string, error) {
	rows, err := s.db.Query(ctx,
		`SELECT scope, chapter_start, chapter_end, overall_score, passed,
		        COALESCE(summary,''), issues, carry_forward
		 FROM narrative_reviews
		 WHERE project_id=$1
	   AND `+narrativeReviewEvidenceCurrentSQL("narrative_reviews")+`
		 ORDER BY chapter_end DESC, updated_at DESC, scope_key, id LIMIT 8`, projectID)
	if err != nil {
		return "", fmt.Errorf("load agent review long memory: %w", err)
	}
	defer rows.Close()
	var out strings.Builder
	for rows.Next() {
		var scope, summary string
		var start, end int
		var score float64
		var passed bool
		var issues, carry json.RawMessage
		if err := rows.Scan(&scope, &start, &end, &score, &passed, &summary,
			rawJSONScanner{dst: &issues}, rawJSONScanner{dst: &carry}); err != nil {
			return "", fmt.Errorf("scan agent review long memory: %w", err)
		}
		fmt.Fprintf(&out, "- [%s %d-%d/%.1f/通过=%t] %s；问题=%s；后续约束=%s\n",
			scope, start, end, score, passed, truncatePromptRunes(summary, 700),
			truncatePromptRunes(string(issues), 1_000), truncatePromptRunes(string(carry), 700))
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("iterate agent review long memory: %w", err)
	}
	return out.String(), nil
}

type agentReviewChapterSummary struct {
	number                 int
	title, summary, status string
}

func (s *AgentReviewService) loadAgentReviewChapterFlow(
	ctx context.Context, projectID, scope string, targetChapter int,
) (string, error) {
	query := `SELECT chapter_num, COALESCE(title,''), SUBSTR(COALESCE(summary,''),1,1200), status
	          FROM chapters WHERE project_id=$1 AND TRIM(COALESCE(content,''))<>''
	          ORDER BY chapter_num`
	args := []interface{}{projectID}
	if scope == "chapter" {
		query = `SELECT chapter_num, COALESCE(title,''), SUBSTR(COALESCE(summary,''),1,1200), status
		         FROM chapters
		         WHERE project_id=$1 AND TRIM(COALESCE(content,''))<>''
		           AND chapter_num BETWEEN $2 AND $3
		         ORDER BY chapter_num`
		args = append(args, max(1, targetChapter-8), targetChapter+8)
	}
	rows, err := s.db.Query(ctx, query, args...)
	if err != nil {
		return "", fmt.Errorf("load agent review chapter flow: %w", err)
	}
	defer rows.Close()
	items := make([]agentReviewChapterSummary, 0, 120)
	for rows.Next() {
		var item agentReviewChapterSummary
		if err := rows.Scan(&item.number, &item.title, &item.summary, &item.status); err != nil {
			return "", fmt.Errorf("scan agent review chapter flow: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("iterate agent review chapter flow: %w", err)
	}
	selected := items
	if scope != "chapter" {
		selected = evenlySampleAgentReview(items, 120)
	}
	var out strings.Builder
	fmt.Fprintf(&out, "已有正文=%d章，本次提供摘要=%d章。全书范围使用首尾覆盖的均匀抽样。\n", len(items), len(selected))
	for _, item := range selected {
		fmt.Fprintf(&out, "- 第%d章《%s》[%s]：%s\n", item.number, item.title, item.status,
			truncatePromptRunes(item.summary, 700))
	}
	return out.String(), nil
}

func evenlySampleAgentReview[T any](items []T, limit int) []T {
	if limit <= 0 || len(items) == 0 {
		return nil
	}
	if len(items) <= limit {
		return append([]T(nil), items...)
	}
	if limit == 1 {
		return []T{items[0]}
	}
	selected := make([]T, 0, limit)
	for index := 0; index < limit; index++ {
		position := index * (len(items) - 1) / (limit - 1)
		selected = append(selected, items[position])
	}
	return selected
}
