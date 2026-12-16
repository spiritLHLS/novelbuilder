package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/gateway"
	"github.com/novelbuilder/backend/internal/models"
	"go.uber.org/zap"
)

// buildChapterUserPrompt constructs the user-facing generation prompt shared by
// generateChapter and regenerateChapter.  outlineEvents should be the pre-formatted
// list of outline events (e.g. "  1. 事件A\n  2. 事件B").
func buildChapterUserPrompt(
	language string,
	chapterNum int,
	req models.GenerateChapterRequest,
	outlineEvents string,
	wordsMin, wordsMax int,
) string {
	outlineContract := strings.TrimSpace(outlineEvents)
	outlineRule := "以上事件是本章的全部剧情内容，正文必须逐一展开每个事件对应的场景，禁止自行发明大纲以外的新事件、新冲突或新角色登场。"
	if outlineContract == "" {
		outlineContract = "（本章未配置结构化大纲）"
		outlineRule = "以项目简介、人工规则和“本章特别方向”为剧情合同；围绕一个清晰目标推进1～3个场景，不得无依据引入改变全书走向的新设定、新冲突或有名角色。"
	}
	priorityContract := buildChapterPriorityContract(req)
	prompt := fmt.Sprintf(`%s

请生成第 %d 章的完整内容。

%s%s

⚠️ 【本章剧情合同】
%s
%s

硬性要求：
1. ⚠️ 字数硬上限：正文不得超过 %d 字。当写作接近 %d 字时立即执行断章收尾；字数不足 %d 字时通过冲突步骤、人物反应、选择和后果充实，不得用重复对白、空泛心理或景物填字。超出上限是严重错误。
2. 内部先把本章拆成1～3个场景卡（目标/障碍/信息增量/关系变化/承接证据/断章点），但不要输出场景卡；正文按顺序完整覆盖大纲事件，相关条目合并在同一场景内展开，不增删事件，以行动、心理因果、关系变化、必要对白和有功能的环境细节共同推进，不要把情节写成流水账或连续问答，也不要为了满足形式强塞对白
3. 从上一章结尾处自然承接，禁止复述前文。只承接人物位置、动作阶段、物品归属、知情范围和关系后果；前文章节与摘要仅是事实证据，不是文风样本，不得模仿其措辞、句架、段落节奏或反复出现的抽象词
4. %s
5. **断章要求**：章节应停在选择变难、关系改变、后果抵达或关键信息改变读者判断的位置
   - 禁止任何收尾：不写总结段、展望段、升华段、情绪收束段
   - 禁止预告句式：【他知道XXX】【未来XXX】【更大的XXX即将到来】
   - 不规定最后一段句数；动作中断、信息揭露、未回答选择、关系反转和后果落地应跨章轮换，避免连续使用同一种问句或半句话
6. 遵守系统提示中的全部反AI文风和AI指纹规避规则：不要套用“看了一眼/心跳漏了一拍/眼眶红了”“空气中弥漫着XX气味”“只剩XX嗡鸣”“不是……是……”等固定模板
7. **情绪和留白**：识别本章真正会触碰人物欲望、偏见或利害的关键刺激，不得把它压成平静的事件摘要；让内在阻力、自我辩解、误判或拒绝改变自然落到注意偏移、不合算的选择、关系或动作后果。若人物态度发生位移，要能从前后选择看出；若人物拒绝改变，则让这种固执造成的压力或代价可见，不为达成配额强造心理转折。心理深度不等于增加内心独白，可通过人物选择性注意、避开的念头、错误反应和后续选择显现；心理不是替读者作诊断报告，不写“困惑37%%、恐惧18%%”式情绪成分表，可以偏斜、中断、自欺或暂时无解。即使世界观存在监测装置，也只保留会改变人物判断或行动的必要读数。关键线索只露出角色此刻能看见且会在意的一半，让读者从矛盾行为、异常细节和未说完的话中推断；留白必须保留公平线索，不能让视角人物无故忽略其必然知道且会采取行动的事实。
8. **段落和对白**：不要让每个短句单独占一段，连续同一动作或同一视角的句子应自然合并；短段只用于强调、打断或断章。对白没有轮数或密度指标，只在人物确有交流、试探、回避或冲突需要时出现；每个人只说符合自身目的和知情边界的话，不让双方轮流复述共同已知信息。避免连续的提问—回答—解释，对话换人时用称谓、动作、视线、句法习惯或独特语气保持可辨识，但不要为了标记说话者给每句对白都附加动作标签。
9. **删去冗余**：写完后逐句检查，已经被具体动作或可见异常证明的信息不要再解释；描写停在角色真正感知到的证据上，不随后穷举它“没有什么、也不是什么”。尤其避免“没有X，也没有Y”“不是X，也不是Y”这类整齐的成对否定，以及“像X，像Y”连续比喻和“这意味着/这说明/这很关键/他终于意识到”式结论尾句。一个感受只留最准确、最有作用的意象；不要让“像是/仿佛/犹如”散布全章、每个动作都配意象。规避俗套时优先删除、合并或换成会改变行动的具体证据，不要把普通句替换成更华丽、更长的比喻。
10. **角色能力严格遵循时间线**：
   - 角色只能使用系统提示【角色状态】中已明确记载的能力/装备/身份
   - 禁止给角色突然出现未记录的新能力、新武器、新师承、新身份
   - 如本章大纲要求角色获得某项资源，必须写清触发、选择、代价和结果，不用固定字数填充过程
   - 一章最多1次实力提升，禁止连续突破或批量获得资源
11. **角色和道具出场约束**：
   - 正文中出现的有名有姓的角色必须来自系统提示中的【角色状态】列表或本章大纲事件
   - 任何武器/法宝/道具首次出场必须有明确来源（大纲事件获得/战利品/NPC赠予/购买/祖传）
   - 禁止凭空出现没有来源的角色或道具
12. **进展与余波**：本章应按大纲功能产生真实进展，但不得按字数、场景数或统计目标拆分和凑“回报节拍”
   - 进展可以是处境、信息、关系、选择、风险或代价的变化，不必都是获益、反转或局部胜利
   - 关键结果落地后给人物反应和关系余波留下必要空间；不要立刻用下一个事件覆盖，也不要用旁白把意义讲完
   - 同一因果结果只写一次；禁止靠重复能力展示、无代价巧合、连续升级、口头宣布或事项清单制造虚假密度`,
		writingLanguageInstruction(language),
		chapterNum,
		chapterNarrativeParameters(req), priorityContract,
		outlineContract, outlineRule,
		wordsMax, wordsMax, wordsMin, chapterViewpointRule(req))
	prompt += "\n\n请直接输出章节正文，不要包含章节号、标题、元数据或任何标记。"
	return prompt
}

// Zero numeric options are the request defaults. A missing target must not
// override an actual chapter outline (including an intentional zero target).
func chapterNarrativeParameters(req models.GenerateChapterRequest) string {
	var lines []string
	add := func(label, value string) {
		if v := strings.TrimSpace(value); v != "" {
			lines = append(lines, label+"："+v)
		}
	}
	add("叙事顺序", req.NarrativeOrder)
	add("主视角角色", req.POVCharacter)
	add("目标节奏", req.TargetPace)
	add("结尾钩子类型", req.EndHookType)
	if req.EndHookStrength > 0 {
		add("结尾钩子强度", fmt.Sprint(req.EndHookStrength))
	}
	if req.TensionLevel > 0 {
		add("目标张力值", fmt.Sprintf("%.1f", req.TensionLevel))
	}
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, "  ") + "\n\n"
}

func chapterViewpointRule(req models.GenerateChapterRequest) string {
	const boundary = "同一段不能从甲的观察直接跳到远处乙的身体感受、内心或私下行动，切换感知中心必须先完成可见转场并分段。"
	if req.AllowPOVDrift {
		return "允许在不同场景之间切换视角，每个场景只写当前视角人物能感知的信息。" + boundary
	}
	if strings.TrimSpace(req.POVCharacter) != "" {
		return "严格锁定指定主视角角色，全章只写该角色能感知到的信息。"
	}
	return "保持叙事视角连贯。" + boundary
}

func buildChapterPriorityContract(req models.GenerateChapterRequest) string {
	sections := make([]string, 0, 2)
	if hint := strings.TrimSpace(req.ContextHint); hint != "" {
		sections = append(sections, "⚠️ 【本次人工/任务特别方向（本版本验收合同）】\n"+hint+
			"\n必须落实这份方向中的事件边界、人物位置、物品归属和断章要求。它不得删除下方章纲的核心事件；若只是在表述、实现动作或断点上比章纲更具体，以这份方向为准。")
	}
	if constraints := formatChapterManuscriptConstraints(req.ManuscriptConstraints); constraints != "" {
		sections = append(sections, "⚠️ 【机器可核验正文边界（最高优先级）】\n"+constraints+
			"\n这些边界会在保存后逐项硬校验。章纲若包含被禁用的表面词语，只保留其核心事件并换一种自然表述，不得输出禁词。")
	}
	if len(sections) == 0 {
		return "（本次没有额外人工方向或机器可核验边界）"
	}
	return strings.Join(sections, "\n\n")
}

func formatChapterManuscriptConstraints(constraints *models.ChapterManuscriptConstraints) string {
	if constraints == nil {
		return ""
	}
	lines := make([]string, 0, 9)
	if constraints.RequireMinimumLength {
		lines = append(lines, "- 正文必须实际达到本次任务的最低字数；不得使用接近下限或完整短稿兜底。")
	}
	if constraints.ParagraphsMin > 0 || constraints.ParagraphsMax > 0 {
		switch {
		case constraints.ParagraphsMin > 0 && constraints.ParagraphsMax > 0:
			lines = append(lines, fmt.Sprintf("- 正文必须有 %d～%d 个自然段。", constraints.ParagraphsMin, constraints.ParagraphsMax))
		case constraints.ParagraphsMin > 0:
			lines = append(lines, fmt.Sprintf("- 正文不得少于 %d 个自然段。", constraints.ParagraphsMin))
		default:
			lines = append(lines, fmt.Sprintf("- 正文不得多于 %d 个自然段。", constraints.ParagraphsMax))
		}
	}
	if final := strings.TrimSpace(constraints.RequiredFinalParagraph); final != "" {
		lines = append(lines, fmt.Sprintf("- 最后一个自然段必须与以下文本逐字一致，前后不得增加叙述或标记：%s", final))
	}
	if terms := normalizedManuscriptTerms(constraints.RequiredTerms); len(terms) > 0 {
		lines = append(lines, "- 正文必须原样包含这些词语："+strings.Join(terms, "、"))
	}
	if terms := normalizedManuscriptTerms(constraints.ForbiddenTerms); len(terms) > 0 {
		lines = append(lines, "- 正文任何位置都不得出现这些词语："+strings.Join(terms, "、"))
	}
	if terms := normalizedManuscriptTerms(constraints.RequiredFirstParagraphTerms); len(terms) > 0 {
		lines = append(lines, "- 正文第一个自然段必须同时原样包含这些词语："+strings.Join(terms, "、"))
	}
	if speakers := normalizedManuscriptTerms(constraints.ForbiddenDialogueSpeakers); len(speakers) > 0 {
		lines = append(lines, "- 以下人物全章不得有任何直接台词，只能用动作、神态或未出口的话表现："+strings.Join(speakers, "、"))
	}
	if terms := normalizedManuscriptTerms(constraints.RequiredPenultimateTerms); len(terms) > 0 {
		lines = append(lines, "- 倒数第二个自然段必须包含这些词语："+strings.Join(terms, "、"))
	}
	if terms := normalizedManuscriptTerms(constraints.ForbiddenPenultimateTerms); len(terms) > 0 {
		lines = append(lines, "- 倒数第二个自然段不得出现这些词语："+strings.Join(terms, "、"))
	}
	return strings.Join(lines, "\n")
}

func normalizedManuscriptTerms(terms []string) []string {
	out := make([]string, 0, len(terms))
	seen := make(map[string]struct{}, len(terms))
	for _, term := range terms {
		term = strings.TrimSpace(term)
		if term == "" {
			continue
		}
		if _, duplicate := seen[term]; duplicate {
			continue
		}
		seen[term] = struct{}{}
		out = append(out, term)
	}
	return out
}

func chapterProseChatRequest(task string, wordsMax int, systemPrompt, userPrompt string) gateway.ChatRequest {
	return gateway.ChatRequest{
		Task:      task,
		MaxTokens: chapterGenerationTokenBudget(wordsMax),
		Messages: []gateway.ChatMessage{
			{Role: "system", Content: systemPrompt},
			{Role: "user", Content: userPrompt},
		},
	}
}

func buildChapterRegenerationPrompt(generationContract, currentContent string) string {
	return strings.TrimSpace(generationContract) +
		"\n\n【待重写的当前版本正文】\n" + strings.TrimSpace(currentContent) +
		"\n\n请依据上方大纲、当前角色/世界状态和质量反馈，对待重写正文做完整修订。必须保留已经符合合同的因果与人物状态，逐项修复指出的问题；不得把正文当作前文续写，不得只输出补丁或说明。整章只能有一个时间终点：如果新版本已经把人物推进到更新的位置、动作阶段或信息状态，不得在新结尾后附回旧稿结尾，也不得让末段无因退回较早状态。只输出重写后的完整章节正文。"
}

func (s *ChapterService) loadOutlineEvents(ctx context.Context, projectID string, chapterNum int) (string, error) {
	outline, err := s.loadChapterOutline(ctx, projectID, chapterNum)
	return outline.events, err
}

type chapterPromptOutline struct {
	content json.RawMessage
	events  string
	title   string
	tension float64
}

// Read all inputs from the same original outline revision. The logic
// reviewer checks every event, including the final boundary of edited plans.
func (s *ChapterService) loadChapterOutline(ctx context.Context, projectID string, chapterNum int) (chapterPromptOutline, error) {
	var outline chapterPromptOutline
	var title string
	err := s.db.QueryRow(ctx,
		`SELECT content, COALESCE(title,''), COALESCE(tension_target,0) FROM outlines
		 WHERE project_id = $1 AND level = 'chapter' AND order_num = $2
		   AND source_ref_id IS NULL
		 ORDER BY updated_at DESC, id DESC LIMIT 1`,
		projectID, chapterNum).Scan(rawJSONScanner{dst: &outline.content}, &title, &outline.tension)
	if errors.Is(err, database.ErrNoRows) {
		return chapterPromptOutline{}, nil
	}
	if err != nil {
		return chapterPromptOutline{}, fmt.Errorf("load chapter outline: %w", err)
	}
	title = CanonicalChapterOutlineTitle(title, chapterNum)
	if title == untitledChapterTitle("") || title == untitledChapterTitle("ja-JP") || strings.EqualFold(title, untitledChapterTitle("en-US")) {
		title = ""
	}
	var outlineData map[string]interface{}
	if err := json.Unmarshal(outline.content, &outlineData); err != nil {
		return chapterPromptOutline{}, fmt.Errorf("decode chapter outline: %w", err)
	}
	events, _ := outlineData["events"].([]interface{})
	var eventLines []string
	for _, event := range events {
		if es, ok := event.(string); ok && strings.TrimSpace(es) != "" {
			eventLines = append(eventLines, fmt.Sprintf("  %d. %s", len(eventLines)+1, strings.TrimSpace(es)))
		}
	}
	outline.events = strings.Join(eventLines, "\n")
	outline.title = title
	return outline, nil
}

type ChapterPromptPreview struct {
	ChapterNum                 int       `json:"chapter_num"`
	WordsMin                   int       `json:"words_min"`
	WordsMax                   int       `json:"words_max"`
	GenerationSettingsRevision int64     `json:"generation_settings_revision,omitempty"`
	OutlineEvents              string    `json:"outline_events"`
	SystemPrompt               string    `json:"system_prompt"`
	UserPrompt                 string    `json:"user_prompt"`
	GeneratedAt                time.Time `json:"generated_at"`
}

func (s *ChapterService) resolveChapterWordRange(
	ctx context.Context, projectID string, req models.GenerateChapterRequest,
) (int, int, error) {
	projectTarget := models.DefaultProjectChapterWords
	if req.ChapterWordsMin <= 0 || req.ChapterWordsMax <= 0 {
		if err := s.db.QueryRow(ctx,
			`SELECT chapter_words FROM projects WHERE id = $1`, projectID,
		).Scan(&projectTarget); err != nil {
			return 0, 0, fmt.Errorf("load project chapter word target: %w", err)
		}
	}
	wordsMin, wordsMax := ResolveProjectChapterWordRange(
		projectTarget, req.ChapterWordsMin, req.ChapterWordsMax,
	)
	return wordsMin, wordsMax, nil
}

func (s *ChapterService) loadProjectLanguage(ctx context.Context, projectID string) (string, error) {
	return loadProjectWritingLanguage(ctx, s.db, projectID)
}

func (s *ChapterService) BuildChapterPromptPreview(ctx context.Context, projectID string, chapterNum int, req models.GenerateChapterRequest) (*ChapterPromptPreview, error) {
	if projectID == "" {
		return nil, fmt.Errorf("project_id is required")
	}
	if chapterNum <= 0 {
		return nil, fmt.Errorf("chapter_num is required")
	}
	req.ChapterNum = chapterNum
	if err := ValidateGenerateChapterRequest(req); err != nil {
		return nil, err
	}
	// Direct previews have no task context. A queued task already carries its
	// frozen revision, which must win over subsequent project edits.
	ctx, settings, err := EnsureProjectGenerationSettings(ctx, s.db, projectID)
	if err != nil {
		return nil, fmt.Errorf("load prompt preview settings: %w", err)
	}
	wordsMin, wordsMax, err := s.resolveChapterWordRange(ctx, projectID, req)
	if err != nil {
		return nil, err
	}
	req.ChapterWordsMin = wordsMin
	req.ChapterWordsMax = wordsMax

	prompt, err := s.buildChapterPrompt(ctx, projectID, chapterNum, req)
	if err != nil {
		return nil, err
	}
	systemPrompt, projectLanguage := prompt.system, prompt.language
	outlineEvents := prompt.outline.events
	userPrompt := buildChapterUserPrompt(
		projectLanguage, chapterNum, req, outlineEvents, wordsMin, wordsMax,
	)

	return &ChapterPromptPreview{
		ChapterNum:                 chapterNum,
		WordsMin:                   wordsMin,
		WordsMax:                   wordsMax,
		GenerationSettingsRevision: settings.Revision,
		OutlineEvents:              outlineEvents,
		SystemPrompt:               systemPrompt,
		UserPrompt:                 userPrompt,
		GeneratedAt:                time.Now().UTC(),
	}, nil
}

func buildChapterGenerationMetadata(
	req models.GenerateChapterRequest,
	systemPrompt string,
	userPrompt string,
	effectiveReasoningEffort string,
	segmentCounts ...int,
) (json.RawMessage, error) {
	llm := map[string]interface{}{}
	for _, key := range []string{
		"profile_id", "model", "provider", "api_style", "rate_limit_key",
		"quality_route_sequence", "quality_route_attempt", "quality_route_attempt_scope",
	} {
		if value, ok := req.LLMConfig[key]; ok && strings.TrimSpace(fmt.Sprint(value)) != "" {
			llm[key] = value
		}
	}
	if strings.TrimSpace(effectiveReasoningEffort) != "" {
		llm["effective_reasoning_effort"] = effectiveReasoningEffort
	}
	if len(segmentCounts) > 0 && segmentCounts[0] > 1 {
		llm["generation_transport"] = "segmented"
		llm["segment_count"] = segmentCounts[0]
	} else {
		llm["generation_transport"] = "single"
	}
	req.LLMConfig = nil
	return json.Marshal(map[string]interface{}{
		"request": req,
		"prompt": map[string]string{
			"system": systemPrompt,
			"user":   userPrompt,
		},
		"llm":          llm,
		"generated_at": time.Now().UTC(),
	})
}

func (s *ChapterService) generateChapter(ctx context.Context, projectID string, chapterNum int, req models.GenerateChapterRequest) (*models.Chapter, error) {
	// The runtime evidence pack is complete. Persisted chat history can contain
	// discarded chapter versions and must never leak into a fresh generation.
	ctx = gateway.WithoutSession(ctx)
	if err := checkOperationTaskLease(ctx, s.db, projectID); err != nil {
		return nil, err
	}

	// Idempotency guard: if this chapter already exists (e.g. due to a previous task
	// attempt that succeeded at the DB step but failed to mark the task as done),
	// return the existing chapter without re-generating or calling the AI again.
	existing, err := s.GetByProjectAndNum(ctx, projectID, chapterNum)
	if err != nil {
		return nil, fmt.Errorf("check existing chapter: %w", err)
	}
	if existing != nil {
		if err := s.ensureOriginalityAudit(ctx, existing); err != nil {
			return nil, err
		}
		if err := s.trackGeneratedChapterWorkflow(ctx, existing); err != nil {
			return nil, err
		}
		s.logger.Info("chapter already exists, skipping generation (idempotent)",
			zap.String("project_id", projectID),
			zap.Int("chapter_num", chapterNum),
			zap.String("chapter_id", existing.ID))
		return existing, nil
	}

	// Enforce workflow gates
	if err := s.wf.CanGenerateThroughChapter(ctx, projectID, chapterNum); err != nil {
		return nil, err
	}

	wordsMin, wordsMax, err := s.resolveChapterWordRange(ctx, projectID, req)
	if err != nil {
		return nil, err
	}

	// Pass resolved word-count limits into req so buildSystemPrompt can embed them as anchor constraints
	req.ChapterWordsMin = wordsMin
	req.ChapterWordsMax = wordsMax

	// Build system prompt as a runtime evidence pack.
	prompt, err := s.buildChapterPrompt(ctx, projectID, chapterNum, req)
	if err != nil {
		return nil, err
	}
	systemPrompt, projectLanguage := prompt.system, prompt.language
	outlineEvents, outlineTitle := prompt.outline.events, prompt.outline.title
	userPrompt := buildChapterUserPrompt(
		projectLanguage, chapterNum, req, outlineEvents, wordsMin, wordsMax,
	)

	draft, err := s.generateChapterProse(ctx, "chapter_generation", systemPrompt, userPrompt, "",
		wordsMin, wordsMax, req.LLMConfig, outlineEvents)
	if err != nil {
		return nil, fmt.Errorf("AI generation failed: %w", err)
	}

	chapterContent := draft.Content
	totalInputTokens := draft.InputTokens
	totalOutputTokens := draft.OutputTokens

	if humanized, hErr := s.humanizeContent(ctx, chapterContent, 0.7); hErr == nil {
		chapterContent = humanized
	} else {
		s.logger.Warn("humanizer skipped", zap.Error(hErr))
	}

	chapterContent, extraIn, extraOut, err := s.ensureChapterWordCount(
		ctx, systemPrompt, chapterContent, wordsMin, wordsMax, req.ManuscriptConstraints, req.LLMConfig,
	)
	if err != nil {
		return nil, err
	}
	chapterContent = normalizeGeneratedManuscriptForConstraints(chapterContent, req.ManuscriptConstraints)
	if strings.TrimSpace(chapterContent) == "" {
		return nil, errors.New("normalized generated chapter content is empty")
	}
	totalInputTokens += extraIn
	totalOutputTokens += extraOut
	// This draft consumes one slot in the quality state machine's bounded budget.
	// Do not add another whole-chapter style call here: hard story failures use
	// the next bounded attempt, while lexical AI residue is edited sentence by
	// sentence once the volume is complete.

	wordCount := utf8.RuneCountInString(chapterContent)
	summary, err := s.generateSummaryWithOutline(ctx, projectID, chapterContent, outlineEvents, projectLanguage)
	if err != nil {
		return nil, fmt.Errorf("generate chapter summary: %w", err)
	}
	title, err := s.generateTitle(ctx, projectID, chapterContent, chapterNum, outlineTitle, projectLanguage)
	if err != nil {
		return nil, fmt.Errorf("generate chapter title: %w", err)
	}

	chID := uuid.New().String()
	genParams, err := buildChapterGenerationMetadata(req, systemPrompt, userPrompt, draft.ReasoningEffort, draft.SegmentCount)
	if err != nil {
		return nil, fmt.Errorf("build generation metadata: %w", err)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin chapter insert: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockOperationTaskLease(ctx, tx, projectID); err != nil {
		return nil, err
	}
	if err := prepareChapterInsertionReviewState(ctx, tx, projectID, chapterNum); err != nil {
		return nil, err
	}
	var ch models.Chapter
	err = tx.QueryRow(ctx,
		`INSERT INTO chapters (id, project_id, volume_id, chapter_num, title, content, word_count, summary,
		 gen_params, input_tokens, output_tokens, status, version, post_process_status, created_at, updated_at)
		 VALUES ($1, $2,
		         (SELECT id FROM volumes
		          WHERE project_id=$2 AND chapter_start<=$3 AND chapter_end>=$3
		          ORDER BY volume_num, id LIMIT 1),
		         $3, $4, $5, $6, $7, $8, $9, $10, 'draft', 1, 'pending', NOW(), NOW())
		 ON CONFLICT (project_id, chapter_num) DO NOTHING
		 RETURNING id, project_id, volume_id, chapter_num, title, content, word_count, COALESCE(summary, ''),
		 COALESCE(gen_params, '{}'), COALESCE(quality_report, '{}'), COALESCE(originality_score, 0),
		 COALESCE(genre_compliance_score, 1.0), COALESCE(genre_violations, '[]'),
		 status, version, COALESCE(review_comment, ''),
		 COALESCE(post_process_status, 'not_required'), post_process_started_at, post_processed_at,
		 created_at, updated_at`,
		chID, projectID, chapterNum, title, chapterContent, wordCount, summary, genParams,
		totalInputTokens, totalOutputTokens).Scan(
		&ch.ID, &ch.ProjectID, &ch.VolumeID, &ch.ChapterNum, &ch.Title, &ch.Content,
		&ch.WordCount, &ch.Summary,
		rawJSONScanner{dst: &ch.GenParams},
		rawJSONScanner{dst: &ch.QualityReport},
		&ch.OriginalityScore,
		&ch.GenreComplianceScore,
		rawJSONScanner{dst: &ch.GenreViolations},
		&ch.Status, &ch.Version, &ch.ReviewComment, &ch.PostProcessStatus,
		&ch.PostProcessStartedAt, &ch.PostProcessedAt, &ch.CreatedAt, &ch.UpdatedAt)
	if errors.Is(err, database.ErrNoRows) {
		_ = tx.Rollback(ctx)
		existing, qErr := s.GetByProjectAndNum(ctx, projectID, chapterNum)
		if qErr != nil || existing == nil {
			return nil, fmt.Errorf("save chapter: conflict but fetch also failed: %w", qErr)
		}
		s.logger.Info("chapter insert skipped due to concurrent insert, returning existing",
			zap.String("project_id", projectID),
			zap.Int("chapter_num", chapterNum))
		if err := s.ensureOriginalityAudit(ctx, existing); err != nil {
			return nil, err
		}
		if err := s.trackGeneratedChapterWorkflow(ctx, existing); err != nil {
			return nil, err
		}
		return existing, nil
	}
	if err != nil {
		return nil, fmt.Errorf("save chapter: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO chapter_snapshots
		    (id, chapter_id, version, title, content, word_count, summary,
		     gen_params, quality_report, originality_score, source, note, created_at)
		 VALUES ($1,$2,1,$3,$4,$5,$6,$7,$8,0,'generated','initial generated snapshot',NOW())
		 ON CONFLICT (chapter_id, version, source) DO NOTHING`,
		uuid.New().String(), ch.ID, ch.Title, ch.Content, ch.WordCount, ch.Summary, ch.GenParams, ch.QualityReport,
	); err != nil {
		return nil, fmt.Errorf("create generated chapter snapshot: %w", err)
	}
	if err := advanceProjectRAGSourceRevisionForDirectWrite(ctx, tx, projectID); err != nil {
		return nil, fmt.Errorf("advance RAG source revision after generated chapter: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit generated chapter: %w", err)
	}
	if err := s.ensureOriginalityAudit(ctx, &ch); err != nil {
		return nil, err
	}
	if err := s.trackGeneratedChapterWorkflow(ctx, &ch); err != nil {
		return nil, err
	}

	s.logger.Info("chapter generated",
		zap.String("project_id", projectID),
		zap.Int("chapter_num", chapterNum),
		zap.Int("word_count", wordCount))

	return &ch, nil
}

func (s *ChapterService) ensureOriginalityAudit(ctx context.Context, chapter *models.Chapter) error {
	if s.originality == nil || chapter == nil || chapter.OriginalityScore > 0 {
		return nil
	}
	result, err := s.originality.AuditChapter(ctx, chapter.ID, chapter.ProjectID, chapter.Content)
	if err != nil {
		return fmt.Errorf("originality audit: %w", err)
	}
	chapter.OriginalityScore = result.OriginalityScore
	return nil
}

func (s *ChapterService) regenerateChapter(ctx context.Context, id string, req models.GenerateChapterRequest) (*models.Chapter, error) {
	if err := s.CheckChapterMutable(ctx, id); err != nil {
		return nil, err
	}
	var projectID, currentContent string
	var chapterNum, expectedVersion int
	err := s.db.QueryRow(ctx,
		`SELECT project_id, chapter_num, version, content FROM chapters WHERE id = $1`, id).
		Scan(&projectID, &chapterNum, &expectedVersion, &currentContent)
	if err != nil {
		return nil, fmt.Errorf("chapter not found: %w", err)
	}
	// A quality retry is a revision of the explicit current version below. Do
	// not let Redis session history reintroduce any earlier rejected version.
	ctx = gateway.WithoutSession(ctx)
	if err := checkOperationTaskLease(ctx, s.db, projectID); err != nil {
		return nil, err
	}
	if err := s.CreateSnapshot(ctx, id, "before_regenerate", "before chapter regenerate"); err != nil {
		return nil, fmt.Errorf("create pre-regeneration snapshot: %w", err)
	}

	wordsMin, wordsMax, err := s.resolveChapterWordRange(ctx, projectID, req)
	if err != nil {
		return nil, err
	}

	req.ChapterWordsMin = wordsMin
	req.ChapterWordsMax = wordsMax

	prompt, err := s.buildChapterPrompt(ctx, projectID, chapterNum, req)
	if err != nil {
		return nil, err
	}
	systemPrompt, projectLanguage := prompt.system, prompt.language
	outlineEvents, outlineTitle := prompt.outline.events, prompt.outline.title
	longTermRewriteGuidance, err := s.currentLongTermRewriteGuidance(
		ctx, projectID, chapterNum, 8_000,
	)
	if err != nil {
		return nil, err
	}
	if persisted := extractPersistedLongTermRewriteGuidance(req.ContextHint); persisted != "" {
		longTermRewriteGuidance = persisted
	}
	if longTermRewriteGuidance != "" && !strings.Contains(req.ContextHint, longTermRewriteGuidance) {
		if strings.TrimSpace(req.ContextHint) != "" {
			req.ContextHint = longTermRewriteGuidance +
				"\n\n【原始创作约束】\n" + strings.TrimSpace(req.ContextHint)
		} else {
			req.ContextHint = longTermRewriteGuidance
		}
		if runes := []rune(req.ContextHint); len(runes) > 10_000 {
			req.ContextHint = string(runes[:10_000])
		}
	}
	generationContract := buildChapterUserPrompt(
		projectLanguage, chapterNum, req, outlineEvents, wordsMin, wordsMax,
	)
	rewriteSource := currentContent
	if rejectedDraftIsIsolated(ctx) {
		rewriteSource = ""
		generationContract += "\n\n【被驳回正文隔离】这是一次质量修复的干净重写。服务端不会提供上一版正文；只依据正式证据、本章章纲和上方质量问题重新组织当前章节，不得补回被驳回稿的段落、结尾或重复动作。"
	}
	userPrompt := generationContract
	if strings.TrimSpace(rewriteSource) != "" {
		userPrompt = buildChapterRegenerationPrompt(generationContract, rewriteSource)
	}

	draft, err := s.generateChapterProse(ctx, "chapter_regeneration", systemPrompt, generationContract, rewriteSource,
		wordsMin, wordsMax, req.LLMConfig, outlineEvents)
	if err != nil {
		return nil, fmt.Errorf("AI regeneration failed: %w", err)
	}

	chapterContent := draft.Content
	totalInputTokens := draft.InputTokens
	totalOutputTokens := draft.OutputTokens
	if humanized, hErr := s.humanizeContent(ctx, chapterContent, 0.7); hErr == nil {
		chapterContent = humanized
	}
	chapterContent, extraIn, extraOut, err := s.ensureChapterWordCount(
		ctx, systemPrompt, chapterContent, wordsMin, wordsMax, req.ManuscriptConstraints, req.LLMConfig,
	)
	if err != nil {
		return nil, err
	}
	chapterContent = normalizeGeneratedManuscriptForConstraints(chapterContent, req.ManuscriptConstraints)
	if strings.TrimSpace(chapterContent) == "" {
		return nil, errors.New("normalized regenerated chapter content is empty")
	}
	totalInputTokens += extraIn
	totalOutputTokens += extraOut
	// Regeneration already consumes the next final-attempt slot. Any additional
	// whole-chapter polishing here would silently multiply the configured
	// budget and reduce continuity across retries.

	genParams, err := buildChapterGenerationMetadata(req, systemPrompt, userPrompt, draft.ReasoningEffort, draft.SegmentCount)
	if err != nil {
		return nil, fmt.Errorf("build regeneration metadata: %w", err)
	}
	var committedTitle *string
	if outlineTitle != "" {
		committedTitle = &outlineTitle
	}
	updated, err := s.updateContentWithUsage(
		ctx, id, chapterContent, "draft", totalInputTokens, totalOutputTokens, genParams, expectedVersion,
		committedTitle, outlineEvents,
	)
	if err != nil {
		return nil, fmt.Errorf("update regenerated chapter: %w", err)
	}
	if err := s.createSnapshotForVersion(ctx, id, updated.Version, "regenerated", "after chapter regenerate"); err != nil {
		return nil, fmt.Errorf("create regenerated chapter snapshot: %w", err)
	}
	if err := s.ensureOriginalityAudit(ctx, updated); err != nil {
		return nil, err
	}
	if err := s.trackGeneratedChapterWorkflow(ctx, updated); err != nil {
		return nil, err
	}

	return updated, nil
}

const PersistedLongTermRewriteMarker = "【持久化长期检查点修订合同】"

func extractPersistedLongTermRewriteGuidance(contextHint string) string {
	start := strings.Index(contextHint, PersistedLongTermRewriteMarker)
	if start < 0 {
		return ""
	}
	value := strings.TrimSpace(contextHint[start+len(PersistedLongTermRewriteMarker):])
	if split := strings.Index(value, "\n\n【原始创作约束】"); split >= 0 {
		value = strings.TrimSpace(value[:split])
	}
	return truncatePromptRunesBalanced(value, 8_000)
}

func (s *ChapterService) trackGeneratedChapterWorkflow(ctx context.Context, chapter *models.Chapter) error {
	if s.wf == nil || chapter == nil {
		return nil
	}
	content := chapter.Content
	truncated := false
	const maxWorkflowChapterRunes = 200_000
	if runes := []rune(content); len(runes) > maxWorkflowChapterRunes {
		content = string(runes[:maxWorkflowChapterRunes])
		truncated = true
	}
	outputPayload, err := json.Marshal(map[string]interface{}{
		"chapter_id": chapter.ID, "chapter_num": chapter.ChapterNum,
		"title": chapter.Title, "content": content, "content_truncated": truncated,
		"word_count": chapter.WordCount, "version": chapter.Version,
	})
	if err != nil {
		return fmt.Errorf("build chapter workflow output: %w", err)
	}
	params := chapter.GenParams
	if len(params) == 0 || !json.Valid(params) {
		params = json.RawMessage(`{}`)
	}
	quality := chapter.QualityReport
	if len(quality) == 0 || !json.Valid(quality) {
		quality = json.RawMessage(`{}`)
	}
	if err := s.wf.TrackGeneratedChapter(
		ctx, chapter.ProjectID, chapter.ID, chapter.ChapterNum, params, outputPayload, quality,
	); err != nil {
		return fmt.Errorf("track chapter workflow: %w", err)
	}
	return nil
}
