package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
)

const promptAvailableForeshadowingLimit = 3

type promptForeshadowing struct {
	Content               string
	EmbedMethod           string
	Origin                string
	Status                string
	Priority              int
	EmbedChapterNum       int
	ResolveChapterNum     int
	PlannedEmbedChapter   int
	PlannedResolveChapter int
}

var autoForeshadowingProjectionCutoffs = []string{
	"，这伏笔暗示", "，这暗示", "，暗示后续", "，预示后续", "，后续可能",
	"，未来可能", "，或将成为", "，从而推动", "，为后续", "；后续可能",
	"。这伏笔暗示", "。这暗示", "。暗示后续", "。预示后续", "。后续可能",
	"。未来可能", "。或将成为", "。从而推动", "。为后续",
}

var autoForeshadowingPhraseReplacer = strings.NewReplacer(
	"归录流程", "官方记载",
	"归档流程", "保管规矩",
	"流程归档", "收存",
	"未被官方归录", "未被官方记载",
	"未归录", "未被记载",
	"归入个人记录", "记入私人笔记",
	"归入个人档案", "记入私人笔记",
)

var autoForeshadowingTermReplacer = strings.NewReplacer(
	"个人档案", "私人档案", "个人记录", "私人笔记", "个人底线", "笔记",
	"动作收紧", "动作变得僵硬", "动作收缩", "动作变得迟疑", "动作收敛", "动作变得克制",
	"归录", "记载", "归档", "收存", "流程", "", "端口", "断点",
	"底色", "底纹", "斑印", "斑痕", "斑圈", "圈痕", "节点", "交点",
	"链路", "关联", "压缩", "", "收束", "", "结构", "",
	"接口", "交接处", "闭环", "兑现", "防线", "戒备", "模板句", "套话",
	"技术性回避", "刻意回避",
)

var autoForeshadowingInterpretivePrefixes = []string{
	"表明", "说明", "预示", "暗示", "这暗示", "这伏笔暗示", "意味着", "后续", "未来", "或将", "从而",
}

func autoForeshadowingTemplateTermCount(value string) int {
	count := 0
	for _, term := range chapterMemoryTemplateTerms {
		count += strings.Count(value, term)
	}
	return count
}

func sanitizeAutoExtractedForeshadowingText(value string, limit int) string {
	value = strings.TrimSpace(value)
	if value == "" || limit <= 0 {
		return ""
	}
	for _, cutoff := range autoForeshadowingProjectionCutoffs {
		if index := strings.Index(value, cutoff); index >= 0 {
			value = value[:index]
		}
	}
	value = autoForeshadowingPhraseReplacer.Replace(value)
	cleanUnits := make([]string, 0, 3)
	for _, unit := range strings.FieldsFunc(value, func(r rune) bool {
		return strings.ContainsRune("。！？!?；;\n", r)
	}) {
		cleanClauses := make([]string, 0, 4)
		for _, clause := range strings.FieldsFunc(unit, func(r rune) bool {
			return r == '，' || r == ','
		}) {
			clause = strings.TrimSpace(clause)
			if clause == "" || containsAnyPrefix(clause, autoForeshadowingInterpretivePrefixes) ||
				autoForeshadowingTemplateTermCount(clause) >= 2 ||
				derivedMemoryAbstractStatePattern.MatchString(clause) {
				continue
			}
			clause = autoForeshadowingTermReplacer.Replace(clause)
			clause = strings.Trim(clause, " ，,；;：:。\n\t")
			if len([]rune(clause)) >= 4 {
				cleanClauses = append(cleanClauses, clause)
			}
		}
		if len(cleanClauses) > 0 {
			cleanUnits = append(cleanUnits, strings.Join(cleanClauses, "，"))
		}
	}
	value = strings.Join(cleanUnits, "。")
	for _, replacement := range []struct{ old, new string }{
		{old: "，，", new: "，"}, {old: "；；", new: "；"}, {old: "、，", new: "，"},
		{old: "（）", new: ""}, {old: "( )", new: ""},
	} {
		for strings.Contains(value, replacement.old) {
			value = strings.ReplaceAll(value, replacement.old, replacement.new)
		}
	}
	value = strings.Trim(value, " ，,；;：:。\n\t")
	if len([]rune(value)) < 8 {
		return ""
	}
	return boundedSummaryText(value, limit)
}

func containsAnyPrefix(value string, prefixes []string) bool {
	for _, prefix := range prefixes {
		if strings.HasPrefix(value, prefix) {
			return true
		}
	}
	return false
}

func sanitizePromptForeshadowing(item promptForeshadowing, required ...bool) (promptForeshadowing, bool) {
	if !strings.EqualFold(strings.TrimSpace(item.Origin), "auto_extracted") {
		return item, strings.TrimSpace(item.Content) != ""
	}
	isRequired := len(required) > 0 && required[0]
	if !isRequired && autoForeshadowingTemplateTermCount(item.Content+" "+item.EmbedMethod) >= 3 {
		return promptForeshadowing{}, false
	}
	originalContent := item.Content
	item.Content = sanitizeAutoExtractedForeshadowingText(originalContent, 320)
	if item.Content == "" && isRequired {
		fallback := autoForeshadowingPhraseReplacer.Replace(strings.TrimSpace(originalContent))
		item.Content = boundedSummaryText(autoForeshadowingTermReplacer.Replace(fallback), 320)
	}
	if autoForeshadowingTemplateTermCount(item.EmbedMethod) > 0 {
		item.EmbedMethod = ""
	} else {
		item.EmbedMethod = sanitizeAutoExtractedForeshadowingText(item.EmbedMethod, 100)
	}
	return item, item.Content != ""
}

func selectAvailablePromptForeshadowings(
	items []promptForeshadowing, chapterNum, limit int,
) ([]promptForeshadowing, int) {
	if limit <= 0 {
		return nil, len(items)
	}
	type ranked struct {
		item     promptForeshadowing
		distance int
	}
	eligible := make([]ranked, 0, len(items))
	for _, item := range items {
		distance := 0
		switch item.Status {
		case "planted", "active", "triggered":
			if item.PlannedResolveChapter > 0 {
				distance = item.PlannedResolveChapter - chapterNum
				if distance < -2 || distance > 4 {
					continue
				}
			} else if item.Status != "active" || item.Priority < 8 {
				continue
			}
		case "", "planned":
			if item.PlannedEmbedChapter <= 0 {
				continue
			}
			distance = item.PlannedEmbedChapter - chapterNum
			if distance < -2 || distance > 0 {
				continue
			}
		default:
			continue
		}
		eligible = append(eligible, ranked{item: item, distance: distance})
	}
	sort.SliceStable(eligible, func(i, j int) bool {
		leftDistance := max(0, eligible[i].distance)
		rightDistance := max(0, eligible[j].distance)
		if leftDistance != rightDistance {
			return leftDistance < rightDistance
		}
		if eligible[i].item.Priority != eligible[j].item.Priority {
			return eligible[i].item.Priority > eligible[j].item.Priority
		}
		return eligible[i].item.Content < eligible[j].item.Content
	})
	selectedCount := min(limit, len(eligible))
	selected := make([]promptForeshadowing, 0, selectedCount)
	for _, candidate := range eligible[:selectedCount] {
		selected = append(selected, candidate.item)
	}
	return selected, len(items) - len(selected)
}

// Keep the parts of one model call together, including when an editor saves
// a newer outline while search or generation is in flight.
type chapterPromptBundle struct {
	system   string
	language string
	outline  chapterPromptOutline
}

// The generated master outline serializes the opening, promises and outcomes
// together. Keep the full contract for planning, finales and chapters without
// events. A writer with a concrete scene plan only needs the opening facts.
var volumeOutcomeField = regexp.MustCompile(`(?:^|[：:；;\n])\s*(?:本卷承诺|因果推进|卷内高潮|高潮|卷末状态|交接状态)\s*[：:]`)
var volumeOpeningField = regexp.MustCompile(`(?:^|[：:；;\n])\s*卷首状态\s*[：:]`)

func chapterVolumeContract(section, events string, final bool) string {
	if final || events == "" {
		return section
	}
	boundary := volumeOutcomeField.FindStringIndex(section)
	if boundary == nil {
		return section // Free-form outline.
	}
	opening := strings.TrimSpace(section[:boundary[0]])
	field := volumeOpeningField.FindStringIndex(opening)
	if field == nil {
		// A single label in a handwritten synopsis isn't a structured arc.
		if !strings.Contains(section[boundary[0]:boundary[1]], "本卷承诺") && !volumeOutcomeField.MatchString(section[boundary[1]:]) {
			return section
		}
		return "" // Older generated contracts start directly with the promise.
	}
	if strings.TrimSpace(opening[field[1]:]) == "" {
		return ""
	}
	return opening
}

// buildChapterPrompt constructs the chapter runtime prompt as an evidence pack:
// durable canon first, retrieved continuity next, and the current chapter
// contract plus craft constraints at the end.
func (s *ChapterService) buildChapterPrompt(
	ctx context.Context, projectID string, chapterNum int, req models.GenerateChapterRequest,
) (chapterPromptBundle, error) {
	var sb strings.Builder
	characterBudget, continuityBudget, previousTailBudget, referenceBudget := promptMemoryBudgets(req)

	// ===== ANCHOR: Word count hard limit (highest priority, placed first for maximum LLM attention) =====
	if req.ChapterWordsMin > 0 && req.ChapterWordsMax > 0 {
		sb.WriteString(fmt.Sprintf("⚠️【字数硬约束 — 最高优先级】本章正文须控制在 %d～%d 字以内。写作接近 %d 字时，应在当前选择、关系、后果、动作或信息变化形成完整落点后收束，不得靠总结、预告或无依据突断拖到超出 %d 字上限。超出字数上限是严重错误。⚠️\n\n", req.ChapterWordsMin, req.ChapterWordsMax, req.ChapterWordsMax, req.ChapterWordsMax))
	}

	var projectLanguage, creationMode, projectDescription, projectStyle, projectGenre string
	if err := s.db.QueryRow(ctx,
		`SELECT COALESCE(language, 'zh-CN'), COALESCE(creation_mode, 'prompt_only'),
		        COALESCE(description, ''), COALESCE(style_description, ''), COALESCE(genre, '')
		 FROM projects WHERE id=$1`, projectID).
		Scan(&projectLanguage, &creationMode, &projectDescription, &projectStyle, &projectGenre); err != nil {
		return chapterPromptBundle{}, fmt.Errorf("load chapter prompt project: %w", err)
	}
	outline, err := s.loadChapterOutline(ctx, projectID, chapterNum)
	if err != nil {
		return chapterPromptBundle{}, err
	}
	sb.WriteString("=== 写作语言 ===\n")
	sb.WriteString(writingLanguageInstruction(projectLanguage))
	sb.WriteString("\n\n")
	sb.WriteString("=== 创作模式合同 ===\n")
	sb.WriteString(creationModePromptPolicy(creationMode))
	if strings.TrimSpace(projectDescription) != "" {
		sb.WriteString("\n项目简介：")
		sb.WriteString(strings.TrimSpace(projectDescription))
	}
	if strings.TrimSpace(projectStyle) != "" {
		sb.WriteString("\n人工风格要求：")
		sb.WriteString(strings.TrimSpace(projectStyle))
	}
	sb.WriteString("\n\n")
	var masterOutline json.RawMessage
	var masterOutlineText, planMode string
	var planEnd int
	masterErr := s.db.QueryRow(ctx,
		`SELECT master_outline,plan_mode,
		        COALESCE((SELECT MAX(chapter_end) FROM volumes WHERE project_id=$1),0) FROM book_blueprints
		 WHERE project_id=$1 AND status IN ('draft','approved')
		 ORDER BY updated_at DESC LIMIT 1`, projectID).
		Scan(rawJSONScanner{dst: &masterOutline}, &planMode, &planEnd)
	if masterErr == nil {
		masterOutlineText = extractTextFromJSON(masterOutline)
		if anchor := canonicalEntityMasterOutlineLine(masterOutlineText); anchor != "" {
			sb.WriteString("=== 不可替换实体锚点 ===\n")
			sb.WriteString(anchor)
			sb.WriteString("\n正文必须使用该唯一主角、主要舞台和核心限制的原名；不得另造第二主角、地点变体或让参考书人物接管新书主线。\n\n")
		}
	} else if !errors.Is(masterErr, database.ErrNoRows) {
		return chapterPromptBundle{}, fmt.Errorf("load chapter prompt canonical entity anchor: %w", masterErr)
	}
	manualMemory, err := buildManualMemoryBlock(ctx, s.db, projectID, 20, chapterNum)
	if err != nil {
		return chapterPromptBundle{}, err
	}
	if manualMemory != "" {
		sb.WriteString(manualMemory)
	}

	sb.WriteString("=== 生成链路：证据包 → 场景卡 → 正文 ===\n")
	sb.WriteString("请在内部完成三步，不要把过程输出给读者：\n")
	sb.WriteString("1. 先读取本提示中的证据包：世界规则、角色状态、资源账本、卷脉络、近期摘要、伏笔、术语表和本章大纲。\n")
	sb.WriteString(chapterScenePlanningGuidance())
	sb.WriteString("3. 最后只输出章节正文。正文必须逐场景兑现大纲，不输出场景卡、分析、解释或任何元数据。\n")
	sb.WriteString("这些约束是后台核对边界，不是正文中需要逐项展示或解释的清单；人物可以只看见局部、作出误判、回避回答或暂时不理解线索。\n")
	sb.WriteString("如果大纲、世界规则、角色状态互相冲突，优先级为：世界宪法 > 角色当前状态 > 本章大纲 > 风格样本 > 即兴发挥。\n\n")

	// ===== HEAD: World Bible + Constitution + Character States =====
	sb.WriteString("=== 世界观设定 ===\n")
	var worldContent json.RawMessage
	err = s.db.QueryRow(ctx,
		`SELECT content FROM world_bibles WHERE project_id = $1 ORDER BY created_at DESC LIMIT 1`,
		projectID).Scan(rawJSONScanner{dst: &worldContent})
	if err == nil {
		sb.WriteString(string(worldContent))
		sb.WriteString("\n\n")
	} else if !errors.Is(err, database.ErrNoRows) {
		return chapterPromptBundle{}, fmt.Errorf("load chapter prompt world bible: %w", err)
	}

	// Constitution
	sb.WriteString("=== 世界宪法（不可违反的规则）===\n")
	var immutableRules, mutableRules json.RawMessage
	err = s.db.QueryRow(ctx,
		`SELECT immutable_rules, mutable_rules FROM world_bible_constitutions WHERE project_id = $1 ORDER BY created_at DESC LIMIT 1`,
		projectID).Scan(rawJSONScanner{dst: &immutableRules}, rawJSONScanner{dst: &mutableRules})
	if err == nil {
		sb.WriteString("不可变规则：")
		sb.WriteString(string(immutableRules))
		sb.WriteString("\n可变规则：")
		sb.WriteString(string(mutableRules))
		sb.WriteString("\n\n")
	} else if !errors.Is(err, database.ErrNoRows) {
		return chapterPromptBundle{}, fmt.Errorf("load chapter prompt world constitution: %w", err)
	}

	// ===== Genre-specific rules (injected after constitution) =====
	var genreRules, langConstraints, rhythmRules string
	err = s.db.QueryRow(ctx,
		`SELECT rules_content, language_constraints, rhythm_rules
		 FROM genre_templates WHERE genre=$1 LIMIT 1`, projectGenre).
		Scan(&genreRules, &langConstraints, &rhythmRules)
	if err != nil && !errors.Is(err, database.ErrNoRows) {
		return chapterPromptBundle{}, fmt.Errorf("load chapter prompt genre template: %w", err)
	}
	if genreRules != "" || langConstraints != "" || rhythmRules != "" {
		sb.WriteString("=== 题材专属规则 ===\n")
		if genreRules != "" {
			sb.WriteString(genreRules)
			sb.WriteString("\n")
		}
		if langConstraints != "" {
			sb.WriteString("【语言约束】")
			sb.WriteString(langConstraints)
			sb.WriteString("\n")
		}
		if rhythmRules != "" {
			sb.WriteString("【节奏规范】")
			sb.WriteString(rhythmRules)
			sb.WriteString("\n")
		}
		sb.WriteString("\n")
	}
	// Genre exclusion: explicitly ban elements that don't belong to this genre.
	if exclusionBlock := buildGenreExclusionBlock(projectGenre); exclusionBlock != "" {
		sb.WriteString(exclusionBlock)
		sb.WriteString("\n\n")
	}

	rulesBlock, err := s.buildBookRulesPromptBlock(ctx, projectID)
	if err != nil {
		return chapterPromptBundle{}, err
	}
	if rulesBlock != "" {
		sb.WriteString(rulesBlock)
	}
	presetBlock, err := buildPromptPresetPromptBlock(
		ctx, s.db, projectID, "system", "worldbuilding", "character", "chapter", "other",
	)
	if err != nil {
		return chapterPromptBundle{}, err
	}
	if presetBlock != "" {
		sb.WriteString(presetBlock)
	}

	// Load core and outline-relevant characters in one bounded query.
	relevantCharacterNames, err := s.appendRelevantCharacterEvidence(
		ctx, &sb, projectID, chapterNum, characterBudget, creationMode, req, outline.content,
	)
	if err != nil {
		return chapterPromptBundle{}, err
	}
	graphBudget := min(12_000, max(2_000, chapterPromptContextBudget(req)*8/100))
	s.appendGraphRelationshipEvidence(ctx, &sb, projectID, chapterNum, relevantCharacterNames, graphBudget)
	if err := s.appendStoryResourceEvidence(
		ctx, &sb, projectID, chapterNum, min(5_000, max(1_500, continuityBudget/4)),
	); err != nil {
		return chapterPromptBundle{}, err
	}

	// ===== CONTINUITY: Previous summaries and retrieved context =====
	sb.WriteString("=== 上下文证据包：前文承接 ===\n")
	windowSize := 5

	// For continuation projects, include the reference book tail for the first
	// generated chapters. This treats reference chapters as the real prior text
	// without copying them into chapters, so generated chapter numbers stay clean.
	continuation, continuationErr := loadContinuationContext(ctx, s.db, projectID)
	if continuationErr != nil {
		return chapterPromptBundle{}, fmt.Errorf("load chapter continuation context: %w", continuationErr)
	}
	if continuation.Enabled && continuation.ReferenceChapterCount > 0 &&
		chapterNum <= continuation.StartChapter+windowSize {
		tail, tailErr := loadContinuationTail(ctx, s.db, continuation.RefID, continuation.StartChapter, windowSize, 800)
		if tailErr != nil {
			return chapterPromptBundle{}, fmt.Errorf("load chapter continuation tail: %w", tailErr)
		}
		if len(tail) > 0 {
			sb.WriteString("【参考书前文摘要（续写参考）】\n")
			for _, ref := range tail {
				sb.WriteString(fmt.Sprintf("参考书第%d章《%s》：%s\n", ref.ChapterNo, ref.Title, ref.Snippet))
			}
			sb.WriteString("\n")
		}
	}

	if err := s.appendRelationalContinuityEvidence(ctx, &sb, projectID, chapterNum, continuityBudget); err != nil {
		return chapterPromptBundle{}, err
	}
	if err := s.appendLongTermReviewGuidance(
		ctx, &sb, projectID, chapterNum, min(6_000, max(2_000, continuityBudget/3)),
	); err != nil {
		return chapterPromptBundle{}, err
	}
	sb.WriteString("\n")

	// ===== Anti-Repetition Event Digest (prevents 10-30 chapter similar plots) =====
	// Recent outlines already appear in short-term memory. This query covers the
	// older edge of the 15-chapter window so facts are not injected twice.
	{
		antiRepUpper := max(1, chapterNum-chapterShortMemoryWindow)
		antiRepRows, antiRepErr := s.db.Query(ctx,
			`SELECT o.order_num, o.content
			 FROM outlines o
				 WHERE o.project_id = $1 AND o.level = 'chapter' AND o.source_ref_id IS NULL
			   AND o.order_num >= $2 AND o.order_num < $3
			 ORDER BY o.order_num DESC
			 LIMIT 15`,
			projectID, max(1, chapterNum-15), antiRepUpper)
		if antiRepErr != nil {
			return chapterPromptBundle{}, fmt.Errorf("load recent outline events: %w", antiRepErr)
		}
		var usedEvents []string
		for antiRepRows.Next() {
			var oNum int
			var oContent json.RawMessage
			if err := antiRepRows.Scan(&oNum, rawJSONScanner{dst: &oContent}); err != nil {
				antiRepRows.Close()
				return chapterPromptBundle{}, fmt.Errorf("scan recent outline event: %w", err)
			}
			var oData map[string]interface{}
			if err := json.Unmarshal(oContent, &oData); err != nil {
				antiRepRows.Close()
				return chapterPromptBundle{}, fmt.Errorf("decode recent outline event for chapter %d: %w", oNum, err)
			}
			if events, ok := oData["events"].([]interface{}); ok {
				for _, ev := range events {
					if es, ok := ev.(string); ok && es != "" {
						usedEvents = append(usedEvents, fmt.Sprintf("第%d章：%s", oNum, es))
					}
				}
			}
		}
		if err := antiRepRows.Err(); err != nil {
			antiRepRows.Close()
			return chapterPromptBundle{}, fmt.Errorf("iterate recent outline events: %w", err)
		}
		antiRepRows.Close()
		if len(usedEvents) > 0 {
			sb.WriteString("=== 近期已使用的剧情事件（禁止重复）===\n")
			sb.WriteString("以下是较早章节的章纲计划，仅供避免雷同，不代表事件已完成。实际经历以已写正文为准：\n")
			shown := usedEvents
			if len(shown) > 20 {
				shown = shown[:20]
			}
			for _, ue := range shown {
				sb.WriteString(fmt.Sprintf("  ✗ %s\n", ue))
			}
			sb.WriteString("如发现本章大纲事件与以上已有事件雷同（如相同的偶遇、相同的打斗模式、相同的交易场景），必须用不同的切入角度、不同的场景环境、不同的人物反应来处理，避免读者产生\"又来了\"的感觉。\n\n")
		}
	}

	// ===== Qdrant Narrative context retrieval (plot-relevant past content) =====
	if s.rag != nil {
		// Query for plot-relevant narrative context using the current chapter outline
		outlineQuery := string(outline.content)
		if outlineQuery == "" {
			outlineQuery = fmt.Sprintf("第%d章 %s", chapterNum, req.TargetPace)
		}
		narrativeHits, nErr := s.rag.SearchSensoryBeforeChapter(
			ctx, projectID, outlineQuery, "chapter_summaries", 3, chapterNum,
		)
		if nErr != nil {
			return chapterPromptBundle{}, fmt.Errorf("retrieve narrative RAG context: %w", nErr)
		}
		if len(narrativeHits) > 0 {
			sb.WriteString("=== 相关历史情节（语义检索）===\n")
			for i, hit := range narrativeHits {
				sb.WriteString(fmt.Sprintf("【关联片段%d】%s\n", i+1, hit))
			}
			sb.WriteString("请确保本章内容与以上历史情节保持连贯但不重复。\n\n")
		}
	}

	// Foreshadowing status
	sb.WriteString("=== 本章可用伏笔 ===\n")
	if fsRows, fsErr := s.db.Query(ctx,
		`SELECT f.content,
		        COALESCE(f.embed_method, ''),
		        f.status,
		        f.priority,
		        COALESCE(ec.chapter_num, 0) AS embed_chapter_num,
		        COALESCE(rc.chapter_num, 0) AS resolve_chapter_num,
			        COALESCE(f.planned_embed_chapter, 0),
			        COALESCE(f.planned_resolve_chapter, 0),
			        COALESCE(f.origin, 'manual')
		 FROM foreshadowings f
		 LEFT JOIN chapters ec ON ec.id = f.embed_chapter_id
		 LEFT JOIN chapters rc ON rc.id = f.resolve_chapter_id
			 WHERE f.project_id = $1
			   AND COALESCE(f.status, '') IN ('', 'planned', 'planted', 'active', 'triggered')
			   AND COALESCE(f.origin, 'manual') <> 'reference_analysis'
			   AND (
			     COALESCE(f.origin, 'manual') <> 'auto_extracted'
			     OR (
			       f.embed_chapter_id IS NOT NULL
			       AND ec.chapter_num < $2
			       AND EXISTS (SELECT 1 FROM chapter_state_settlements settlement
			                   WHERE settlement.chapter_id=f.embed_chapter_id)
			     )
			   )
			   AND (
		     COALESCE(f.status, '') IN ('', 'planned')
		     OR f.embed_chapter_id IS NULL
		     OR ec.chapter_num < $2
		   )
		   AND (
		     COALESCE(f.planned_embed_chapter, 0) <= $2 + 20
		     OR COALESCE(f.planned_resolve_chapter, 0) <= $2
		     OR f.status IN ('planted', 'active', 'triggered')
		   )
		 ORDER BY CASE
		   WHEN COALESCE(f.origin,'manual')<>'auto_extracted' AND (f.planned_embed_chapter=$2 OR f.planned_resolve_chapter=$2) THEN 0
		   WHEN f.status IN ('planted', 'active', 'triggered') THEN 1
		   ELSE 2 END,
		   f.priority DESC, f.created_at ASC, f.id ASC
		 LIMIT 80`,
		projectID, chapterNum); fsErr != nil {
		return chapterPromptBundle{}, fmt.Errorf("load foreshadowings for chapter prompt: %w", fsErr)
	} else {
		availableCandidates := make([]promptForeshadowing, 0)
		mustEmbed := make([]promptForeshadowing, 0)
		mustResolve := make([]promptForeshadowing, 0)
		futureCount := 0
		filteredCount := 0
		for fsRows.Next() {
			var item promptForeshadowing
			if err := fsRows.Scan(&item.Content, &item.EmbedMethod, &item.Status, &item.Priority,
				&item.EmbedChapterNum, &item.ResolveChapterNum,
				&item.PlannedEmbedChapter, &item.PlannedResolveChapter, &item.Origin); err != nil {
				fsRows.Close()
				return chapterPromptBundle{}, fmt.Errorf("scan foreshadowing for chapter prompt: %w", err)
			}
			mustEmbedNow := item.PlannedEmbedChapter == chapterNum &&
				(item.Status == "planned" || item.Status == "")
			mustResolveNow := item.Origin != "auto_extracted" && item.PlannedResolveChapter == chapterNum &&
				(item.Status == "planted" || item.Status == "active" || item.Status == "triggered")
			item.Content = chapterForeshadowingText(item.Content, chapterNum, item.PlannedResolveChapter)
			cleanItem, usable := sanitizePromptForeshadowing(item, mustEmbedNow || mustResolveNow)
			if !usable {
				filteredCount++
				continue
			}
			item = cleanItem
			if mustEmbedNow {
				mustEmbed = append(mustEmbed, item)
			}
			if mustResolveNow {
				mustResolve = append(mustResolve, item)
			}
			if mustEmbedNow || mustResolveNow {
				continue
			}
			if item.EmbedChapterNum > 0 && item.EmbedChapterNum > chapterNum {
				futureCount++
				continue
			}
			if item.PlannedEmbedChapter > chapterNum && item.Status == "planned" {
				futureCount++
				continue
			}
			availableCandidates = append(availableCandidates, item)
		}
		if err := fsRows.Err(); err != nil {
			fsRows.Close()
			return chapterPromptBundle{}, fmt.Errorf("iterate foreshadowings for chapter prompt: %w", err)
		}
		fsRows.Close()

		available, omittedCount := selectAvailablePromptForeshadowings(
			availableCandidates, chapterNum, promptAvailableForeshadowingLimit,
		)
		omittedCount += filteredCount

		// Show must-embed foreshadowings prominently
		if len(mustEmbed) > 0 {
			sb.WriteString("【本章必须植入的伏笔】（在场景/对话中自然埋入，不可遗漏）\n")
			for _, item := range mustEmbed {
				sb.WriteString(fmt.Sprintf("  ★ %s（方式：%s，优先级P%d）\n", item.Content, item.EmbedMethod, item.Priority))
			}
			sb.WriteString("\n")
		}
		// Show must-resolve foreshadowings prominently
		if len(mustResolve) > 0 {
			sb.WriteString("【本章必须回收/揭示的伏笔】（在剧情中安排呼应/揭露/确认）\n")
			for _, item := range mustResolve {
				sb.WriteString(fmt.Sprintf("  ★ %s（当前状态：%s）\n", item.Content, item.Status))
			}
			sb.WriteString("\n")
		}

		if len(available) == 0 && len(mustEmbed) == 0 && len(mustResolve) == 0 {
			sb.WriteString("- 本章无必须强行植入的既有伏笔，可优先稳住开场、人物关系与当前冲突。\n")
		} else if len(available) > 0 {
			sb.WriteString("【已植入可供参考的伏笔】\n")
			for _, item := range available {
				if item.Origin == "auto_extracted" {
					fmt.Fprintf(&sb, "- [自动摘录，仅作线索] %s（不要求在本章回收，已解释的细节不重复展开）\n", item.Content)
					continue
				}
				resolveNote := "未指定回收章"
				if item.PlannedResolveChapter > 0 {
					resolveNote = fmt.Sprintf("计划第%d章回收", item.PlannedResolveChapter)
				} else if item.ResolveChapterNum > 0 {
					resolveNote = fmt.Sprintf("预计第%d章后回收", item.ResolveChapterNum)
				}
				sb.WriteString(fmt.Sprintf("- [%s] P%d %s（植入方式：%s；%s）\n",
					item.Status, item.Priority, item.Content, item.EmbedMethod, resolveNote))
			}
		}
		if futureCount > 0 {
			sb.WriteString(fmt.Sprintf("- 近期计划中另有 %d 条伏笔尚未到登场时机，禁止提前明示、解释或兑现。\n", futureCount))
		}
		if omittedCount > 0 {
			sb.WriteString(fmt.Sprintf("- 另有 %d 条既有伏笔不在本章回收窗口，不注入正文上下文；由后续计划章或长期审查处理。\n", omittedCount))
		}
	}
	sb.WriteString("\n")

	// ===== TAIL: Current Outline + Tension Target =====
	sb.WriteString("=== 当前章节大纲 ===\n")
	hasCurrentOutline := len(outline.content) > 0
	if hasCurrentOutline {
		sb.Write(outline.content)
		sb.WriteByte('\n')
		if req.TensionLevel == 0 {
			fmt.Fprintf(&sb, "目标张力值：%.1f\n", outline.tension)
		}
	} else {
		sb.WriteString("- 未配置结构化章节大纲；以项目简介、人工长期记忆、项目规则和本章特别方向为剧情合同。\n")
	}

	// Next chapter outline preview (for transition setup)
	// Only show if the next chapter is within the same volume to prevent cross-volume leakage
	var nextOutlineContent json.RawMessage
	var nextChapterTitle string
	var volTitle string
	var volumeNum int
	var volChapterStart, volChapterEnd int
	hasCurrentVolume := false
	nextChapterInSameVolume := false
	volumeErr := s.db.QueryRow(ctx,
		`SELECT volume_num, title, chapter_start, chapter_end FROM volumes WHERE project_id = $1
		 AND chapter_start <= $2 AND chapter_end >= $2`,
		projectID, chapterNum).Scan(&volumeNum, &volTitle, &volChapterStart, &volChapterEnd)
	if volumeErr == nil {
		hasCurrentVolume = true
		nextChapterInSameVolume = (chapterNum + 1) <= volChapterEnd
	} else if !errors.Is(volumeErr, database.ErrNoRows) {
		return chapterPromptBundle{}, fmt.Errorf("load current chapter volume: %w", volumeErr)
	}
	if hasCurrentVolume {
		section := extractVolumeSection(masterOutlineText, volumeNum, volTitle)
		if volumeContract := chapterVolumeContract(section, outline.events, chapterNum == volChapterEnd); volumeContract != "" {
			sb.WriteString("\n=== 本卷总纲合同（定位依据，不得提前透支）===\n")
			sb.WriteString(volumeContract)
			sb.WriteByte('\n')
			if chapterNum < volChapterEnd {
				sb.WriteString("卷首状态只说明本卷起点。当前处境以已写正文为准，只推进本章事件，不得提前完成后段高潮或卷末结果。\n")
			}
			if chapterNum == volChapterStart {
				sb.WriteString("本章是本卷第一章：必须在完成当前章节大纲事件的同时，明确建立上述卷首状态；上一卷悬念只能作为承接，不得替代新卷起点。\n")
			}
			if chapterNum == volChapterEnd {
				sb.WriteString("本章是本卷最后一章：必须在完成当前章节大纲事件的同时，兑现上述卷内高潮结果、卷末状态和交接状态。停在追逐、准备、逼近或新悬念上，不能替代已经发生的高潮结果与状态交接。\n")
			}
		}
	}
	if nextChapterInSameVolume {
		// A title or opening event can give away the next scheduled reveal.
		// Check the complete plan, independent of the bounded prompt candidates.
		nextOutlineErr := s.db.QueryRow(ctx,
			`SELECT title, content FROM outlines
				 WHERE project_id = $1 AND level = 'chapter' AND order_num = $2
				   AND source_ref_id IS NULL
				   AND NOT EXISTS (
				     SELECT 1 FROM foreshadowings f
				     WHERE f.project_id = $1
				       AND COALESCE(f.origin, 'manual') NOT IN ('auto_extracted', 'reference_analysis')
				       AND (f.planned_embed_chapter = $2 OR f.planned_resolve_chapter = $2)
				   )
				 ORDER BY updated_at DESC, id DESC LIMIT 1`,
			projectID, chapterNum+1).Scan(&nextChapterTitle, rawJSONScanner{dst: &nextOutlineContent})
		if nextOutlineErr != nil && !errors.Is(nextOutlineErr, database.ErrNoRows) {
			return chapterPromptBundle{}, fmt.Errorf("load next chapter outline: %w", nextOutlineErr)
		}
		if nextOutlineErr == nil {
			nextChapterTitle = CanonicalChapterOutlineTitle(nextChapterTitle, chapterNum+1)
			sb.WriteString("\n=== 下一章概要（仅供过渡铺垫参考，不可提前展开）===\n")
			sb.WriteString(fmt.Sprintf("第%d章：%s\n", chapterNum+1, nextChapterTitle))
			var nextData map[string]interface{}
			if err := json.Unmarshal(nextOutlineContent, &nextData); err != nil {
				return chapterPromptBundle{}, fmt.Errorf("decode next chapter outline: %w", err)
			}
			if events, ok := nextData["events"].([]interface{}); ok && len(events) > 0 {
				if firstEvent, ok := events[0].(string); ok {
					sb.WriteString(fmt.Sprintf("开场事件提示：%s\n", firstEvent))
				}
			}
			sb.WriteString("注意：仅在末尾做轻微过渡暗示即可，不可在本章中实际展开下一章的内容。\n")
		}
	} else if hasCurrentVolume {
		sb.WriteString("\n=== 本章为本卷最后一章 ===\n")
		switch {
		case planMode == models.PlanSerialFinal && chapterNum == planEnd:
			sb.WriteString("作者指定本卷为终卷。兑现全书最关键的承诺，写出结果如何落到人物身上；不预告下一卷，不人为制造新悬念。\n")
		case planMode != "":
			sb.WriteString("本卷收束到可继续写的具体处境。让读者看见主角争取到了什么、付出了什么，仍未知的事保持未知。不要代写下卷剧情、全书终局或预告。\n")
		default:
			sb.WriteString("本章必须完成本卷冲突的结果与状态交接，不可只用悬念代替收束，也不可展开下一卷的具体剧情。\n")
		}
	}

	// Volume position pacing guidance
	if hasCurrentVolume {
		volTotal := volChapterEnd - volChapterStart + 1
		posInVol := chapterNum - volChapterStart + 1
		progress := float64(posInVol) / float64(volTotal)
		sb.WriteString("\n=== 卷内节奏定位 ===\n")
		sb.WriteString(fmt.Sprintf("当前卷：%s（第%d～%d章，共%d章），本章为本卷第%d章\n", volTitle, volChapterStart, volChapterEnd, volTotal, posInVol))
		sb.WriteString(chapterVolumePacingGuidance(progress, posInVol, volTotal))
	}
	sb.WriteString("\n=== 章节推进约束（硬规则）===\n")
	sb.WriteString("- 人工确认的规则和已写正文限定事实，章纲决定本章目标。若计划与实际经过有出入，从已经发生的结果继续，保留目标，不改写前史、不让人物重复做完的动作。\n")
	sb.WriteString("- 视角人物只能根据亲历、转述或能看见的迹象行动。把误判写成误判，让后果落在动作、处境或关系上，不追加解释结论的旁白。\n")
	if hasCurrentOutline {
		sb.WriteString("- 本章只推进【当前章节大纲】明确规定的事件和因果结果，禁止自行添加改变剧情方向的新冲突或新转折。\n")
		sb.WriteString("- 完整兑现本章大纲合同；同一因果链上的细分步骤可以合并进一个场景，不得为了凑事件数拆成流水账。\n")
	} else {
		sb.WriteString("- 本章没有结构化章节大纲：围绕项目简介、人工规则和本章特别方向确定一个局部目标，只推进1～3个场景。\n")
		sb.WriteString("- 不得借无大纲之名新增改变全书走向的设定、核心冲突、关系反转或有名角色；缺少依据时保持局部、可向后兼容。\n")
	}
	sb.WriteString("- 禁止提前展开后续章节的设定、底牌、关系反转或高潮信息。\n")
	sb.WriteString("- 未出现在【本章可用伏笔】里的后续设定，一律不能提前明示、解释、兑现。\n")
	sb.WriteString("- 若需要铺垫后续内容，只能做轻量暗示（一笔带过的细节、角色一闪而逝的念头），不能让角色在本章就把后续阶段的问题直接解决。\n")
	if hasCurrentOutline {
		sb.WriteString("- 【信息密度控制】围绕大纲合同形成清晰因果链：重要选择与后果写足，过场和重复信息压缩；不按固定事件数、对白轮数或描写字数机械配额。\n")
	} else {
		sb.WriteString("- 【信息密度控制】本章用1～3个场景按顺序完整承载章纲。若无章纲，推进1～3件局部事件，用行动、心理因果、关系变化、必要对白和有功能的环境细节共同展开，不为热闹强塞对话或描写。\n")
	}
	sb.WriteString("- 【卷内剧情边界】本章属于当前卷的范围，只处理本卷应有的剧情线。禁止在本章引入或解决属于后续卷的核心冲突、关键真相或角色重大转变。\n")
	sb.WriteString("- 【角色/道具出场约束】\n")
	sb.WriteString("  · 正文中出现的每个角色必须来自上方【角色状态】列表或在大纲事件中有明确提及\n")
	sb.WriteString("  · 禁止凭空出现【角色状态】和大纲中都未提及的新角色（路人/群众描写除外）\n")
	sb.WriteString("  · 武器、法宝和关键道具必须能从角色状态、前文或本章大纲追溯来源；来源是后台一致性约束，不等于首次出现时必须向读者讲解\n")
	sb.WriteString("  · 视角人物尚不知道来源或剧情需要留疑时，只呈现其能观察到的证据，把解释留到计划中的揭示节点\n")
	sb.WriteString("  · 如果大纲要求获得新道具，写清真正影响后续的触发、选择、代价和结果，不按固定字数灌水\n")
	if chapterNum == 1 {
		sb.WriteString("- 【第一章：主角姓名揭露】主角名字必须在第一章内通过他人称呼、自我介绍或心理活动等方式出现，读者读完第一章必须知道主角叫什么；全章不得仅用\"他\"/\"她\"/\"少年\"/\"年轻人\"等代称而不揭露名字。\n")
		sb.WriteString("- 【第一章：开篇节奏】尽快进入会改变主角处境的动作、交流或具体冲突；禁止用大段环境描写、倒叙身世或世界观说明拖延故事启动。\n")
		sb.WriteString("- 第一章重点在主角当前处境和核心矛盾引子，避免把中后期设定一次性打满。\n")
	}
	sb.WriteString("\n")

	// ===== Anti-AI Writing Craft Rules =====
	sb.WriteString("=== 写作手法硬规则（反AI痕迹）===\n")
	sb.WriteString("【章节结尾 - 连载推进点】\n")
	sb.WriteString("核心原则：单章可以完成一个局部动作或认知回合，但应停在局面已经改变、下一步仍有压力的位置；不要为了制造悬念把句子或场景机械切断。\n")
	sb.WriteString("\n严格禁止：\n")
	sb.WriteString("- 任何形式的总结段、展望段、心理独白升华段、情绪收束段\n")
	sb.WriteString("- 预告性句式：【他/她知道XXX】【未来XXX】【更大的XXX即将到来】【这只是开始】【命运的齿轮开始转动】【新的篇章即将展开】\n")
	sb.WriteString("- 场景完整收尾：【夜深了，XX回到房间】【一切归于平静】【故事还在继续】\n")
	sb.WriteString("- 为了显得有钩子而反复使用问句、半句话、拔剑前一刻或突然来人等固定断法\n")
	sb.WriteString("\n断章选择：\n")
	sb.WriteString("- 依据本章真实推进，停在动作产生后果、信息改变判断、选择变得困难、关系发生位移或风险正式落地之处\n")
	sb.WriteString("- 动作、信息、选择、关系和后果等落点应在相邻章节间自然变化，不规定末段句数，不套用固定悬念句式\n")
	sb.WriteString("- 结尾仍须符合视角人物当下能感知的事实，不用旁白替读者总结意义\n")
	sb.WriteString("\n【叙事视角与时间线】\n")
	sb.WriteString("- " + chapterViewpointRule(req) + "\n")
	sb.WriteString("- 视角切换需要明确的场景分隔（空行或 *** 分隔符），不可在同一段内跳切视角。\n")
	sb.WriteString("- 同一段必须有可辨识的感知中心；从甲的观察转到远处乙的身体感受、内心或私下行动前，必须先完成现场转场并分段，不能靠直接换人名跳过去。\n")
	sb.WriteString("- 时间过渡用场景切换、具体动作或环境变化暗示（如：走出酒楼时，街上已经亮起了灯笼），禁止使用【时间飞逝】【不知不觉间】【转眼就到了】等AI惯用过渡词。\n")
	sb.WriteString("\n【反AI文风规则】\n")
	sb.WriteString("- 禁止使用以下AI高频词与句式：\n")
	sb.WriteString("  · 【不禁】【微微】【缓缓】【淡淡】【默默】等弱化副词在相邻段落聚集或被当作统一语气；不按固定次数配额机械替换\n")
	sb.WriteString("  · 【一股XXX涌上心头】【心中暗道】【嘴角勾起一抹弧度】【眼中闪过一丝XXX】\n")
	sb.WriteString("  · 连续三句以上使用【他/她+动词+了】的相同句式\n")
	sb.WriteString("  · 【仿佛】【似乎】【好像】在同一段中出现超过1次\n")
	sb.WriteString("  · 排比式心理描写（如：他想到了A，想到了B，想到了C）\n")
	sb.WriteString("  · 段落开头堆叠环境描写超过3句再进入剧情\n")
	sb.WriteString("  · 复用前章或更早章节中的完整叙述句、环境句和动作句；事实可以承接，措辞必须重写\n")
	sb.WriteString("- 段落按完整叙事单元组织：同一动作链、同一视角判断或同一信息回合应自然留在一段，不要每写一句就空行；视角、说话者、行动目标或信息方向真正改变时再分段，同时避免大段文本墙。\n")
	sb.WriteString("- 优先使用：\n")
	sb.WriteString("  · 句法节奏服从人物当下的注意力和场景压力，不按长短句比例、固定轮换或统计指标制造所谓突发度\n")
	sb.WriteString("  · 对话只在人物确有交流、试探、回避或冲突需要时出现；对白换人时在读者产生歧义之前，用当下动作、称谓、视线、句法习惯或关系反应给出必要锚点，不让读者倒回去猜第二个说话者\n")
	sb.WriteString("  · 每个人只说符合自身目的和知情边界的话，不轮流复述双方共同已知的信息；公开说法与真实利害可以错位，问题可以被回避或只答一半，但不要把每轮对白写成问答测试，也不要随后由旁白补全双方真实意图\n")
	sb.WriteString("  · 省略主语只在指代不会混淆时使用，人物较多或对白换人时宁可明确称谓\n")
	sb.WriteString("  · 感官细节只写视角人物此刻会注意且会影响判断的部分；不强制凑齐五感，也不轮换感官模板\n")
	sb.WriteString("  · 数字、品牌和具体物件只有在人物会自然辨认且对剧情有用时才精确；不为显得真实把模糊感受强行量化\n")
	sb.WriteString("  · 不把人物感受写成【困惑37%、恐惧18%】式心理诊断或成分表；世界观中的仪器读数也只保留会改变人物判断或行动的必要部分\n")
	sb.WriteString("  · 行动、心理和必要叙述共同塑造人物；已经由行为表现清楚的性格与情绪不再旁白复述\n")
	sb.WriteString("\n【节奏与密度】\n")
	sb.WriteString("- 叙事时间跨度服从大纲。无关过程可以跳过或压缩，关键时刻再放慢；不要把一段时间内发生的事项逐条报账。\n")
	sb.WriteString("- 【网文叙事重心】每个场景应有当下的欲望、压力或信息差，但只呈现本场真正需要的部分，不把目标、阻力、心理、关系和结果逐项写齐。行动、心理因果、对白与环境细节按场景需要取舍，不设对白轮数或对白密度指标；无交流必要的场景可以没有对白。\n")
	sb.WriteString("- 【描写克制原则】心理和环境描写只保留会改变判断、选择、关系或风险的部分；既不堆形容词和空镜，也不把心理压扁成情绪标签。已经由动作或细节表达清楚的信息不再解释。\n")
	sb.WriteString("- 【情绪波形而非情绪标签】关键刺激到来时，至少让视角人物的注意、判断、话语、动作或关系反应发生一次可追踪变化；变化可以是冲动、压住冲动、自欺、误判、回避或拒绝改变，不必直接命名情绪，也不必增加长篇独白。心理必须带着人物自己的偏见和不愿承认之处，不写成旁白替人物完成的客观分析。场景可以以平静结束，但不能像旁观记录一样跳过刺激对人物的影响。\n")
	sb.WriteString("- 【留白纪律】线索先给可验证的痕迹，再按人物知情边界决定是否解释。人物没有理由说出口的动机不借对白交代，视角人物尚不能确认的结论不由旁白盖章；人物可以只说自己愿意承认的一半，让另一半在矛盾动作和后续选择中显出。保留信息差不等于藏掉会直接影响其当前行动的已知事实。\n")
	sb.WriteString("- 【反流水账】时间跨度可以压缩，但关键选择必须现场化。不要用【随后/接着/之后/几天里/与此同时】连续串起事项清单；过场一句带过，真正改变处境的一拍写清欲望、阻力、偏差反应与可见后果，且不机械凑齐固定步骤。\n")
	sb.WriteString("- 【意象与结论】一个感受通常只用一个准确意象，不写【像X，像Y】同义叠加；区分事实、角色猜测与真相，少用【这意味着/这说明/他终于意识到】替读者总结。心理可以偏斜、中断、自欺或暂时无解，但必须在后续判断、动作或关系中留下影响。\n")
	sb.WriteString("- 【修辞总量】单个准确比喻可以保留，但不要让【像是/仿佛/犹如】散布全章、每个动作都带一个意象。修辞密集时先删装饰性比喻和比喻后的解释，不把标记词换成另一种更华丽的比喻。\n")
	sb.WriteString("- 紧张场景可以收紧句法，但不要把每个动作拆成单独短段；日常场景也应持续存在欲望、阻力或信息差。\n")
	sb.WriteString(chapterAttitudeShiftGuidance())
	sb.WriteString("\n【角色成长与能力获得规则】\n")
	sb.WriteString("- 严格遵守时间线：角色只能使用【角色状态】中已明确拥有的能力、武器、装备、身份\n")
	sb.WriteString("- 禁止凭空给角色新能力：不得出现【角色状态】中未记载的技能、法宝、境界、身份、师承关系\n")
	sb.WriteString("- 能力获得必须有可追溯过程：\n")
	sb.WriteString("  · 如果大纲要求本章角色获得某项能力或装备，写清决定后续因果的触发、选择、代价和结果；读者暂时不应知道的来源可以保留证据后延迟解释\n")
	sb.WriteString("  · 禁止用【不知何时】【早已】【此前】等模糊时间词追溯角色已拥有未记录的资源\n")
	sb.WriteString("  · 篇幅服从该获得事件的真实重要性，不按固定场景数或字数扩写\n")
	sb.WriteString("- 实力提升必须有代价：\n")
	sb.WriteString("  · 境界突破需要明确的触发条件（生死战斗、顿悟契机、资源消耗）\n")
	sb.WriteString("  · 一章内最多1次实力提升事件，禁止【连续突破】【接连获得】\n")
	sb.WriteString("  · 获得强大资源需要付出代价（受伤、消耗寿命、承诺、失去某物）\n")
	sb.WriteString("- 新获得的能力/装备需要在本章后续剧情中有所体现（不能拿了就结束本章）\n")
	sb.WriteString("- 如本章无获得事件，严格禁止在描写中暗示角色拥有新能力/装备\n")
	sb.WriteString("\n")

	// The relational chapter body is canonical; Redis remains an optional cache.
	if err := s.appendPreviousChapterTail(ctx, &sb, projectID, chapterNum, previousTailBudget); err != nil {
		return chapterPromptBundle{}, err
	}
	if err := s.appendRelationalReferenceStyleEvidence(ctx, &sb, projectID, referenceBudget); err != nil {
		return chapterPromptBundle{}, err
	}

	// ===== TAIL (continued): RAG sensory / style samples =====
	if s.rag != nil {
		// Query for style samples that match the current chapter outline context
		queryContext := fmt.Sprintf("第%d章 %s %s", chapterNum, req.TargetPace, req.NarrativeOrder)
		samples, err := s.rag.SearchSensory(ctx, projectID, queryContext, "style_samples", 3)
		if err != nil {
			return chapterPromptBundle{}, fmt.Errorf("retrieve style RAG context: %w", err)
		}
		if len(samples) > 0 {
			sb.WriteString("\n=== 风格参考样本（来自参考书目）===\n")
			for i, sample := range samples {
				sb.WriteString(fmt.Sprintf("【样本%d】%s\n", i+1, sample))
			}
			sb.WriteString("\n只学习抽象技法。不得复用参考书专名、人物关系、事件链、独特意象、连续句式或原句。\n")
		}
		// Sensory samples for immersive injection
		sensorySamples, err := s.rag.SearchSensory(ctx, projectID, queryContext, "sensory_samples", 2)
		if err != nil {
			return chapterPromptBundle{}, fmt.Errorf("retrieve sensory RAG context: %w", err)
		}
		if len(sensorySamples) > 0 {
			sb.WriteString("\n=== 感官描写片段参考 ===\n")
			for _, s := range sensorySamples {
				sb.WriteString("- ")
				sb.WriteString(s)
				sb.WriteString("\n")
			}
			sb.WriteString("\n")
		}
	}

	// ===== Narrative generation params summary =====
	narrative := chapterNarrativeParameters(req)
	if req.ChapterWordsMin > 0 || req.ChapterWordsMax > 0 {
		narrative += fmt.Sprintf("目标字数：%d-%d 字\n\n", req.ChapterWordsMin, req.ChapterWordsMax)
	}
	if narrative != "" {
		sb.WriteString("=== 生成参数 ===\n")
		sb.WriteString(narrative)
	}

	sb.WriteString(antiAIFingerprintPromptBlock(projectLanguage))

	// ===== Glossary injection (InkOS-inspired) =====
	if s.glossary != nil {
		glossaryBlock, err := s.glossary.BuildPromptBlock(ctx, projectID)
		if err != nil {
			return chapterPromptBundle{}, err
		}
		if glossaryBlock != "" {
			sb.WriteString(glossaryBlock)
		}
	}

	sb.WriteString("\n你是一位专注网文创作的作者，文字干净利落，以行动、心理因果和有潜台词的对白共同驱动剧情，克制使用景物和形容词，不写流水账、连续问答或解释过满的说明文。请严格遵守世界观设定和宪法规则，保持角色性格一致性。【字数硬上限再次提醒：严格不超过上方规定字数上限，宁可断章偏早，绝不超出上限】。反AI规则用于删除模板和保护阅读感受，不得被写成正文可见的整齐套路、固定配额或逐项解释。交稿前只做一次无声删改：直接陈述真正成立的事实，删去成对辨析和读者已经能推断的结论，合并同一动作或判断中的碎短段，并确认最后数段的人物位置、动作阶段、知情范围与物品状态连续向前；不要输出检查过程。")

	return chapterPromptBundle{
		system:   enforceChapterPromptTokenBudget(sb.String(), chapterPromptInputTokenLimit(req)),
		language: projectLanguage,
		outline:  outline,
	}, nil
}
