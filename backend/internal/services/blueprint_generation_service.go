package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/gateway"
	"github.com/novelbuilder/backend/internal/models"
	"go.uber.org/zap"
)

func (s *BlueprintService) doGenerateBlueprintWork(ctx context.Context, projectID, bpID, runID string, project models.Project, req models.GenerateBlueprintRequest) error {
	logger := s.logger.With(
		zap.String("project_id", projectID),
		zap.String("blueprint_id", bpID),
	)
	logger.Info("blueprint generation: gathering existing project data")

	size, err := resolveBlueprintSize(project, req)
	if err != nil {
		return err
	}
	existingWB, err := s.worldBibles.Get(ctx, projectID)
	if err != nil {
		return fmt.Errorf("load existing world bible: %w", err)
	}
	existingChars, err := s.characters.List(ctx, projectID)
	if err != nil {
		return fmt.Errorf("load existing characters: %w", err)
	}
	existingForeshadowings, err := s.foreshadowings.List(ctx, projectID)
	if err != nil {
		return fmt.Errorf("load existing foreshadowings: %w", err)
	}
	canonicalForeshadowings := existingForeshadowings[:0]
	for _, foreshadowing := range existingForeshadowings {
		if !strings.EqualFold(strings.TrimSpace(foreshadowing.Origin), "reference_analysis") {
			canonicalForeshadowings = append(canonicalForeshadowings, foreshadowing)
		}
	}
	existingForeshadowings = canonicalForeshadowings
	existingOutlines, err := s.outlines.ListManual(ctx, projectID)
	if err != nil {
		return fmt.Errorf("load existing outlines: %w", err)
	}
	existingRefs, err := s.references.List(ctx, projectID)
	if err != nil {
		return fmt.Errorf("load existing references: %w", err)
	}
	completeReferenceIDs, err := s.references.CompletedReferenceSourceIDs(ctx, projectID)
	if err != nil {
		return fmt.Errorf("load complete reference sources: %w", err)
	}
	completeRefs := existingRefs[:0]
	for _, ref := range existingRefs {
		if _, ok := completeReferenceIDs[ref.ID]; ok {
			completeRefs = append(completeRefs, ref)
		}
	}
	existingRefs = completeRefs
	glossaryBlock, err := s.glossary.BuildPromptBlock(ctx, projectID)
	if err != nil {
		return err
	}
	promptPresetBlock, err := buildPromptPresetPromptBlock(
		ctx, s.db, projectID, "system", "worldbuilding", "character", "chapter", "other",
	)
	if err != nil {
		return err
	}
	genreTemplate, err := s.genreTemplates.Get(ctx, project.Genre)
	if err != nil {
		return fmt.Errorf("load genre template: %w", err)
	}
	canonicalChars, referenceChars := splitReferenceCharacters(existingChars)

	logger.Info("blueprint generation: existing data gathered",
		zap.Int("characters", len(existingChars)),
		zap.Int("foreshadowings", len(existingForeshadowings)),
		zap.Int("outlines", len(existingOutlines)),
		zap.Int("references", len(existingRefs)),
		zap.Bool("has_world_bible", existingWB != nil),
		zap.Bool("has_genre_template", genreTemplate != nil),
	)

	genre := req.Genre
	if genre == "" {
		genre = project.Genre
	}
	idea := req.Idea
	if idea == "" {
		idea = project.Description
	}
	if idea == "" {
		idea = project.Title
	}
	volumeCount := size.volumes

	var sb strings.Builder
	sb.WriteString("## 【创作模式合同】\n")
	sb.WriteString(creationModePromptPolicy(project.CreationMode))
	sb.WriteString("\n\n")
	if genreTemplate != nil {
		sb.WriteString(fmt.Sprintf("## 【流派创作规则 - %s】\n", genreTemplate.Genre))
		if genreTemplate.RulesContent != "" {
			sb.WriteString(genreTemplate.RulesContent)
			sb.WriteString("\n")
		}
		if genreTemplate.LanguageConstraints != "" {
			sb.WriteString(fmt.Sprintf("\n**语言约束：** %s\n", genreTemplate.LanguageConstraints))
		}
		if genreTemplate.RhythmRules != "" {
			sb.WriteString(fmt.Sprintf("\n**节奏规则：** %s\n", genreTemplate.RhythmRules))
		}
		sb.WriteString("\n")
	}

	if existingWB != nil && len(existingWB.Content) > 4 {
		sb.WriteString("## 【现有世界观设定（请在此基础上延伸扩展，禁止修改已有字段值）】\n")
		sb.WriteString(string(existingWB.Content))
		sb.WriteString("\n\n")
	}

	promptCharacters := existingChars
	if project.CreationMode == "same_world_new_story" {
		promptCharacters = canonicalChars
	}
	if len(promptCharacters) > 0 {
		sb.WriteString("## 【现有原创角色（这些角色已被用户确认，请保留并在大纲/关系图中合理使用，可补充新角色）】\n")
		const detailedCharacterLimit = 24
		compactCharacters := make([]string, 0, max(0, len(promptCharacters)-detailedCharacterLimit))
		for i, ch := range promptCharacters {
			if i >= detailedCharacterLimit {
				compactCharacters = append(compactCharacters, fmt.Sprintf("%s(%s)", ch.Name, ch.RoleType))
				continue
			}
			profileStr := strings.TrimSpace(summariseJSON(ch.Profile, 320))
			if profileStr == "" || profileStr == "{}" || profileStr == "null" {
				profileStr = "(暂无描述)"
			}
			sb.WriteString(fmt.Sprintf("- **%s**（%s）：%s\n", ch.Name, ch.RoleType, profileStr))
		}
		if len(compactCharacters) > 0 {
			sb.WriteString("- 其余既有背景角色（仅保留身份索引，按需使用）：")
			sb.WriteString(strings.Join(compactCharacters, "、"))
			sb.WriteString("\n")
		}
		sb.WriteString("\n")
	}
	if project.CreationMode == "same_world_new_story" && len(referenceChars) > 0 {
		sb.WriteString("## 【参考作品角色索引（仅作世界背景，不是新书既有主角）】\n")
		sb.WriteString("这些角色来自参考书分析。除非用户在创意中明确指定，只能作为受世界规则约束的远景或背景人物；不得担任新书主角、核心欲望承载者、核心谜团中心或终局解决者，也不得复刻其成长路线。必须另外创建原创主角和原创核心角色。\n")
		for i, ch := range referenceChars {
			if i >= 24 {
				sb.WriteString(fmt.Sprintf("- 其余参考背景角色共%d名，按需查证，不得提升为主线。\n", len(referenceChars)-i))
				break
			}
			profileStr := strings.TrimSpace(summariseJSON(ch.Profile, 180))
			if profileStr == "" || profileStr == "{}" || profileStr == "null" {
				profileStr = "(参考书角色)"
			}
			sb.WriteString(fmt.Sprintf("- %s（参考书%s）：%s\n", ch.Name, ch.RoleType, profileStr))
		}
		sb.WriteString("\n")
	}

	if len(existingForeshadowings) > 0 {
		sb.WriteString("## 【现有伏笔（请在大纲与时间线中安排这些伏笔的铺垫与揭露，并可新增伏笔）】\n")
		for i, fs := range existingForeshadowings {
			if i >= 20 {
				sb.WriteString(fmt.Sprintf("  ...（共%d条，仅列前20条）\n", len(existingForeshadowings)))
				break
			}
			sb.WriteString(fmt.Sprintf("%d. %s [状态: %s, 优先级: %d]\n", i+1, fs.Content, fs.Status, fs.Priority))
		}
		sb.WriteString("\n")
	}

	if len(existingOutlines) > 0 {
		sb.WriteString("## 【现有大纲节点（请参考这些节点规划全书结构，已有节点优先级更高）】\n")
		for i, o := range existingOutlines {
			if i >= 30 {
				sb.WriteString(fmt.Sprintf("  ...（共%d条大纲节点）\n", len(existingOutlines)))
				break
			}
			contentStr := ""
			var contentMap map[string]interface{}
			if err := json.Unmarshal(o.Content, &contentMap); err != nil {
				return fmt.Errorf("decode existing outline %s: %w", o.ID, err)
			}
			if c, ok := contentMap["content"].(string); ok && c != "" {
				contentStr = "：" + c
			} else if c, ok := contentMap["key_events"].(string); ok && c != "" {
				contentStr = "：" + c
			}
			sb.WriteString(fmt.Sprintf("- [%s] %s%s\n", o.Level, o.Title, contentStr))
		}
		sb.WriteString("\n")
	}

	refCount := 0
	for _, ref := range existingRefs {
		if ref.Status != "completed" {
			continue
		}
		if refCount == 0 {
			sb.WriteString("## 【参考素材风格分析（请吸收以下风格特征融入创作）】\n")
		}
		refCount++
		sb.WriteString(fmt.Sprintf("### 《%s》", ref.Title))
		if ref.Author != "" {
			sb.WriteString(fmt.Sprintf(" 作者：%s", ref.Author))
		}
		sb.WriteString("\n")
		if len(ref.NarrativeLayer) > 4 {
			sb.WriteString(fmt.Sprintf("  叙事特征：%s\n", summariseJSON(ref.NarrativeLayer, 200)))
		}
		if len(ref.AtmosphereLayer) > 4 {
			sb.WriteString(fmt.Sprintf("  氛围特征：%s\n", summariseJSON(ref.AtmosphereLayer, 200)))
		}
		if len(ref.StyleLayer) > 4 {
			sb.WriteString(fmt.Sprintf("  语言风格：%s\n", summariseJSON(ref.StyleLayer, 200)))
		}
	}
	if refCount > 0 {
		sb.WriteString("\n")
	}

	if glossaryBlock != "" {
		sb.WriteString(glossaryBlock)
		sb.WriteString("\n")
	}
	if promptPresetBlock != "" {
		sb.WriteString(promptPresetBlock)
	}

	contextSection := sb.String()
	manualMemory, err := buildManualMemoryBlock(ctx, s.db, projectID, 20)
	if err != nil {
		return err
	}
	if manualMemory != "" {
		contextSection += manualMemory
	}
	worldBibleFields := buildWorldBibleFieldsHint(genre)

	// ── Continuation mode: load reference book tail chapters as context ──────
	continuation, err := loadContinuationContext(ctx, s.db, projectID)
	if err != nil {
		return fmt.Errorf("load continuation context: %w", err)
	}
	isContinuation := continuation.Enabled && continuation.ReferenceChapterCount > 0
	continuationStartChapter := continuation.StartChapter
	if !isContinuation {
		continuationStartChapter = 1
	}
	if project.CreationMode == "continuation" && !isContinuation {
		return fmt.Errorf("continuation mode requires a selected reference with downloaded chapters")
	}
	if creationModeRequiresReference(project.CreationMode) && project.CreationMode != "continuation" && refCount == 0 {
		return fmt.Errorf("creation mode %s requires at least one completed reference analysis", project.CreationMode)
	}
	if project.CreationMode == "same_world_new_story" && (existingWB == nil || len(existingWB.Content) <= 4) {
		return fmt.Errorf("same-world creation requires importing the reference world bible first")
	}

	continuationContextSection := ""
	if isContinuation {
		refWindowSize := 10
		if tail, refErr := loadContinuationTail(ctx, s.db, continuation.RefID, continuationStartChapter, refWindowSize, 1200); refErr == nil && len(tail) > 0 {
			refWindowStart := tail[0].ChapterNo
			var refSB strings.Builder
			refSB.WriteString(fmt.Sprintf("## 【参考书末尾章节（续写衔接参考，第%d～%d章）】\n", refWindowStart, continuationStartChapter-1))
			refSB.WriteString("以下是被续写参考书的最后几章内容摘要，新书的前几章必须与此衔接，风格、人物状态、悬念和情绪必须自然延续：\n\n")
			for _, ref := range tail {
				refSB.WriteString(fmt.Sprintf("**第%d章《%s》**：%s\n\n", ref.ChapterNo, ref.Title, ref.Snippet))
			}
			continuationContextSection = refSB.String()
		}
	}

	hasExistingData := existingWB != nil || len(existingChars) > 0 || len(existingForeshadowings) > 0 || len(existingOutlines) > 0
	taskInstruction := "生成一套全新的完整整书资产包"
	if isContinuation {
		taskInstruction = fmt.Sprintf("为参考书的续集生成完整整书资产包，续集内容从第%d章开始，必须与参考书风格、角色设定和情节状态完全衔接", continuationStartChapter)
	} else if project.CreationMode == "same_world_new_story" {
		taskInstruction = "在既有世界规则上生成一套原创整书资产包；必须创建参考作品中不存在的新主角、新核心欲望、新谜团、新事件链和新终局，参考书角色只能作为背景"
	} else if hasExistingData {
		taskInstruction = "在现有素材基础上完成并扩展整书资产包（不要删改用户已有内容，只补全缺失部分并新增内容）"
	}

	estimatedTotalChapters := size.chapters
	firstVolumeChapterStart := continuationStartChapter
	lastVolumeChapterEnd := firstVolumeChapterStart + estimatedTotalChapters - 1
	volumeExamples := make([]generatedVolume, volumeCount)
	if err := normalizeVolumeChapterRanges(volumeExamples, firstVolumeChapterStart, lastVolumeChapterEnd); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidBlueprintRequest, err)
	}
	for i := range volumeExamples {
		volumeExamples[i].Title = fmt.Sprintf("第%d卷卷名", i+1)
		volumeExamples[i].CorePromise = "本卷区间内的核心任务"
		volumeExamples[i].Climax = "本卷高潮事件"
		volumeExamples[i].EndState = "卷末人物、资源、地点和悬念状态"
	}
	volumeJSON, err := json.Marshal(volumeExamples)
	if err != nil {
		return fmt.Errorf("encode volume examples: %w", err)
	}
	foreshadowingExample, foreshadowingRule := blueprintForeshadowingPrompt(firstVolumeChapterStart, lastVolumeChapterEnd)

	volumesConstraint := fmt.Sprintf("volumes 数组必须恰好 %d 个元素，所有卷的章节首尾相连（第一卷chapter_start=%d，最后一卷chapter_end必须等于%d），章节连续不重叠；中间卷边界由故事弧自由决定",
		volumeCount, firstVolumeChapterStart, lastVolumeChapterEnd)

	completedAnalyses, analysisErr := s.loadBlueprintReferenceAnalyses(ctx, projectID)
	if analysisErr != nil {
		return analysisErr
	}
	referenceCharacterNames := make([]string, 0, len(referenceChars)+32)
	for _, character := range referenceChars {
		referenceCharacterNames = append(referenceCharacterNames, character.Name)
	}
	referenceCharacterNames = append(referenceCharacterNames, referenceCharacterNamesFromAnalyses(completedAnalyses)...)
	referenceCharacterNames = canonicalNamesForHash(referenceCharacterNames)
	hierarchyEvidence := buildBlueprintHierarchyEvidence(
		contextSection, continuationContextSection, existingRefs, completedAnalyses)
	useHierarchy := shouldUseHierarchicalBlueprintGeneration(
		estimatedTotalChapters, size.targetWords, volumeCount, len([]rune(hierarchyEvidence)))
	promptContextSection := contextSection
	promptContinuationContextSection := continuationContextSection
	if useHierarchy {
		// The complete evidence is mapped separately.  Keeping only a marker in
		// the synthesis contract prevents the same large corpus from being sent
		// once more in a single request.
		promptContextSection = blueprintContextMarker
		if continuationContextSection != "" {
			promptContinuationContextSection = blueprintContinuationContextMarker
		}
		logger.Info("blueprint generation: hierarchical map/reduce enabled",
			zap.Int("estimated_chapters", estimatedTotalChapters),
			zap.Int("evidence_runes", len([]rune(hierarchyEvidence))),
			zap.Int("volume_count", volumeCount))
	}

	continuationNote := ""
	if isContinuation {
		continuationNote = fmt.Sprintf(`
---
## ⚠️ 【续写模式 — 最高优先级约束】
- 本书是已有参考书的续集，AI生成的章节从**第%d章**开始
- 第一卷必须从第%d章开始（chapter_start=%d）
- 所有卷的章节编号连续从第%d章往后排，不从第1章重新开始
- relation_graph、characters 必须包含参考书中的主要角色（可在其基础上新增角色）
- global_timeline 的前序事件必须反映参考书结尾的关键状态（角色所处位置、悬念状态、重要道具归属等）
- master_outline 第1卷的核心冲突必须是对参考书末尾悬念的直接延续

`, continuationStartChapter, continuationStartChapter, continuationStartChapter, continuationStartChapter)
	}

	prompt := fmt.Sprintf(`你是一位资深小说策划编辑，擅长%s类型的长篇小说规划。
请%s。
%s
%s
%s
---
## 当前项目信息
- 小说标题：%s
- 类型/流派：%s
- 写作语言：%s
- 核心创意：%s
- 风格描述：%s
- 计划卷数：%d卷（必须恰好 %d 卷，不得增减）
- 每章字数范围：%d～%d字（短故事弧可少于此范围，高潮章节可超出此范围，整体控制在此区间内）
- 本次创作目标字数：%d字
- 本次创作章节总数：%d章（用于锚定目标字数；卷内分配不得平均化）
- 各卷章节数必须由该卷故事弧的实际容量决定，严禁平均切分；不同卷可以相差数倍
- 短卷可以集中完成过渡、追逃或单一危机，长卷可以承载地域展开、阵营博弈或多阶段战争
- 每卷都必须有独立的起势、升级、转折和卷末兑现，不能为凑卷数硬拆一个连续事件，也不能为追求均匀把完整故事弧截断

---
## 输出格式

请**严格以 JSON 格式**返回以下资产，JSON 之外不得有任何文字：

{
  "master_outline": "整书主题与主线概述（后端会依据 volumes 的结构化承诺重建分卷总纲）",
  "volumes": %s,
  "relation_graph": "角色A-角色B:关系描述;角色C-角色D:关系描述（分号分隔每对关系）",
  "global_timeline": "开篇:关键事件;逐卷列出重要节点和卷末状态;结局:关键事件",
  "foreshadowings": %s,
  "characters": [{"name":"角色名","role_type":"protagonist|supporting|antagonist|mentor|minor","profile":"角色描述"}],
  "world_bible": {%s}
}

**注意事项：**
- 本次生成**仅包含整体框架**，不需要生成详细的章节大纲（chapter_outlines）
- 章节大纲将在后续分批生成，避免JSON过大导致截断
- 重点关注：整体剧情结构、卷册划分、核心角色关系、关键时间线节点

**重要约束：**
%s
%s
- %s
- 各卷章节数按故事弧自由规划，可显著长短不一；严禁使用总章节数除以卷数的平均分配法
- volumes 每一项的 core_promise、climax、end_state 都必须非空，并且只能描述该项 chapter_start～chapter_end 内实际发生和完成的事件
- 后一卷的核心冲突、牺牲、能力突破、终局抉择或卷末兑现不得写入前一卷；前卷最多保留不泄露兑现方式的轻微伏笔
- global_timeline 中每个带章节号的事件必须落在对应卷区间；各卷 end_state 必须与该卷最后一章的时间线状态一致
- 不得让多个卷重复同一个高潮、牺牲、能力获得或终局抉择，也不得用一卷承诺概括整本书
- characters 中已存在角色无需重复，只列**新增**角色
- foreshadowings 中已存在伏笔无需重复，只列**新增**伏笔
- 【伏笔规划约束】%s
- 所有内容须与已有世界观、角色、术语表保持一致
- 确保所有伏笔在大纲、时间线中安排铺垫与揭露
- 【叙事动力与节奏】
  * 先确定主角此刻想保住什么、为什么今天就得行动，以及另一个有理有据的人为什么不能让步。设定通过他们做事的限制和代价出现。
  * 每次重大转折都能追溯到此前的选择、误判或证据，且改变下一次可选的行动。区分人物知道的事实、读者看见的线索和作者掌握的真相。
  * 每卷回答一个具体问题。把答案的后果交给下一卷，不能靠同类谜团、反复失忆或换一个更强对手来续命。高潮回收早已展示的能力、关系和代价。
  * 依据事件密度和篇幅安排铺垫、行动、停顿和余波。短篇允许同一场景同时承担多个功能，长篇让决定跨场景发酵；不要按固定比例分段。
- 【角色成长约束】角色的能力、武器、装备、身份、地位等属性必须符合时间线渐进获得原则：
  * 角色初始profile只写**现状基础属性**（性格、外貌、当前身份、当前实力水平）
  * 所有需要"获得"的东西（神器、秘籍、师父传承、新身份、突破境界）必须在timeline/章节大纲中明确标注**获得时间点和获得方式**
  * 禁止给角色"来历不明"的能力/装备（如：角色profile写"拥有上古神剑"但timeline/章节大纲中无获得过程）
  * 禁止一次性给予角色大量资源（如：一章内获得3件法宝+2个技能+1个新身份）
  * 成长必须有代价和过程：获得新能力需要明确的触发事件（奇遇、战斗突破、师父传授、任务奖励等），体现在章节事件中
  * 主角/重要角色的每次实力提升、装备获得都应在global_timeline和对应章节大纲中同时体现
`,
		genre,
		taskInstruction,
		continuationNote,
		promptContextSection,
		promptContinuationContextSection,
		project.Title,
		genre,
		project.Language,
		idea,
		project.StyleDescription,
		volumeCount, volumeCount,
		size.wordsMin, size.wordsMax,
		size.targetWords,
		estimatedTotalChapters,
		volumeJSON,
		foreshadowingExample,
		worldBibleFields,
		writingLanguageInstruction(project.Language),
		buildGenreConstraints(genre, genreTemplate),
		volumesConstraint,
		foreshadowingRule,
	)

	logger.Info("blueprint generation: calling LLM")
	oneShotCtx := gateway.WithoutSession(ctx)
	generatedContent := ""
	creativeBrief := fmt.Sprintf(
		"小说标题：%s\n类型/流派：%s\n写作语言：%s\n核心创意：%s\n人工风格：%s\n创作模式：%s\n目标规模：%d字，%d卷，第%d-%d章",
		project.Title, genre, project.Language, idea, project.StyleDescription,
		project.CreationMode, size.targetWords, volumeCount,
		firstVolumeChapterStart, lastVolumeChapterEnd,
	)
	hierarchyReq := blueprintHierarchyRequest{
		ProjectID:                projectID,
		BlueprintID:              bpID,
		RunID:                    runID,
		CreativeBrief:            creativeBrief,
		Language:                 project.Language,
		Contract:                 prompt,
		Evidence:                 hierarchyEvidence,
		CreationMode:             project.CreationMode,
		ReferenceCharacterNames:  referenceCharacterNames,
		RequireCanonicalEntities: useHierarchy,
		VolumeCount:              volumeCount,
		FirstChapter:             firstVolumeChapterStart,
		LastChapter:              lastVolumeChapterEnd,
	}
	if useHierarchy {
		generatedContent, err = s.generateHierarchicalBlueprint(ctx, hierarchyReq, logger)
	} else {
		var resp *gateway.ChatResponse
		resp, err = s.ai.Chat(oneShotCtx, gateway.ChatRequest{
			Task:      "blueprint_generation",
			ProjectID: projectID,
			AgentType: "planner",
			Messages:  []gateway.ChatMessage{{Role: "user", Content: prompt}},
		})
		if err == nil {
			generatedContent = resp.Content
		}
	}
	if err != nil {
		return fmt.Errorf("AI generation failed: %w", err)
	}
	logger.Info("blueprint generation: LLM call completed, parsing response")

	content := extractBlueprintJSON(generatedContent)
	repairTask := "blueprint_generation_repair"
	repairReasoningEffort := "low"
	if useHierarchy {
		// Hierarchical generation exists specifically to preserve reasoning depth
		// instead of trading it for a shorter prompt.  Its validation/repair pass
		// therefore remains high as well.
		repairTask = "blueprint_hierarchy_validation"
		repairReasoningEffort = "high"
	}

	parsed, normalizedContent, deterministicRepair, err := parseGeneratedBlueprintContent(content)
	content = normalizedContent
	if deterministicRepair {
		logger.Warn("blueprint generation: repaired malformed JSON deterministically")
	}
	if err != nil {
		originalErr := err
		repairPrompt := writingLanguageInstruction(project.Language) + "\n\n" + fmt.Sprintf(`下面是一份被截断或格式损坏的小说蓝图 JSON。请只返回一份完整、紧凑、可解析的 JSON 对象，不要解释，不要 Markdown。

必须保留并补齐这些顶层字段：master_outline、volumes、relation_graph、global_timeline、foreshadowings、characters、world_bible。
volumes 必须恰好 %d 卷，第一卷从第 %d 章开始，最后一卷在第 %d 章结束，区间连续无重叠。
volumes 每项必须包含非空 core_promise、climax、end_state，且只能描述自身 chapter_start 到 chapter_end 范围内的事件。
characters 最多保留 12 个新增核心角色；foreshadowings 最多保留 24 条；每段描述尽量控制在 300 字以内。
%s
JSON 字符串内的引号必须正确转义；描述文本、卷名与角色资料继续使用项目目标写作语言。
不要生成 chapter_outlines。

待修复内容：
%s`, volumeCount, firstVolumeChapterStart, lastVolumeChapterEnd, foreshadowingRule, content)
		repaired, repairErr := s.ai.Chat(oneShotCtx, gateway.ChatRequest{
			Task:            repairTask,
			ProjectID:       projectID,
			AgentType:       "planner",
			MaxTokens:       16_384,
			Temperature:     0.1,
			ReasoningEffort: repairReasoningEffort,
			Messages:        []gateway.ChatMessage{{Role: "user", Content: repairPrompt}},
		})
		if repairErr == nil {
			var repairApplied bool
			parsed, content, repairApplied, repairErr = parseGeneratedBlueprintContent(repaired.Content)
			if repairApplied {
				logger.Warn("blueprint generation: repaired compact-repair JSON deterministically")
			}
		}
		if repairErr != nil {
			return fmt.Errorf("%w: parse JSON: %v; compact repair failed: %v (syntax context: %q)",
				ErrInvalidGeneratedBlueprint, originalErr, repairErr, blueprintJSONParseContext(content, repairErr))
		}
		logger.Warn("blueprint generation: recovered truncated JSON with compact repair")
	}
	normalizeErr := normalizeGeneratedBlueprintForGeneration(
		&parsed, volumeCount, firstVolumeChapterStart, lastVolumeChapterEnd,
	)
	if normalizeErr == nil {
		normalizeErr = validateCreationModeGeneratedBlueprint(
			project.CreationMode, parsed, existingChars, referenceCharacterNames,
		)
	}
	if normalizeErr != nil {
		creationRepairRule := ""
		if project.CreationMode == "same_world_new_story" {
			creationRepairRule = "\n这是同世界新故事：characters 必须新增至少一名参考书中不存在的 protagonist，并让该原创主角明确进入 master_outline、global_timeline 或各卷核心承诺；参考书角色只能是背景，不得承载新书主线、核心谜团或终局。"
		}
		semanticRepairPrompt := writingLanguageInstruction(project.Language) + "\n\n" + fmt.Sprintf(`下面的小说蓝图 JSON 可以解析，但不符合字段合同：%s
请只返回修复后的完整紧凑 JSON，不要解释，不要 Markdown。

必须保留并补齐 master_outline、volumes、relation_graph、global_timeline、foreshadowings、characters、world_bible；不要生成 chapter_outlines。
volumes 必须恰好 %d 卷，第一卷从第 %d 章开始，最后一卷在第 %d 章结束且区间连续。
volumes 每项必须有非空 core_promise、climax、end_state；三者只能描述该卷 chapter_start 到 chapter_end 内的事件，后卷高潮、牺牲、能力突破和终局抉择不得提前写入前卷。
global_timeline 的章节事件必须与卷区间一致，各卷不得重复同一高潮或终局兑现。
%s
characters 最多保留12个新增核心角色，foreshadowings 最多保留24条。
%s

待修复 JSON：
%s`, normalizeErr, volumeCount, firstVolumeChapterStart, lastVolumeChapterEnd, foreshadowingRule, creationRepairRule, content)
		repaired, repairErr := s.ai.Chat(oneShotCtx, gateway.ChatRequest{
			Task:            repairTask,
			ProjectID:       projectID,
			AgentType:       "planner",
			MaxTokens:       16_384,
			Temperature:     0.1,
			ReasoningEffort: repairReasoningEffort,
			Messages:        []gateway.ChatMessage{{Role: "user", Content: semanticRepairPrompt}},
		})
		if repairErr == nil {
			var repairApplied bool
			parsed, content, repairApplied, repairErr = parseGeneratedBlueprintContent(repaired.Content)
			if repairApplied {
				logger.Warn("blueprint generation: repaired semantic-repair JSON deterministically")
			}
		}
		if repairErr == nil {
			repairErr = normalizeGeneratedBlueprintForGeneration(&parsed, volumeCount, firstVolumeChapterStart, lastVolumeChapterEnd)
		}
		if repairErr == nil {
			repairErr = validateCreationModeGeneratedBlueprint(
				project.CreationMode, parsed, existingChars, referenceCharacterNames,
			)
		}
		if repairErr != nil {
			return fmt.Errorf("%w; semantic repair failed: %v", normalizeErr, repairErr)
		}
		logger.Warn("blueprint generation: recovered invalid fields with semantic repair",
			zap.Error(normalizeErr))
	}
	if useHierarchy {
		validatedContent, marshalErr := json.Marshal(parsed)
		if marshalErr != nil {
			return fmt.Errorf("encode validated hierarchical blueprint: %w", marshalErr)
		}
		if err := s.saveValidatedBlueprintHierarchyOutput(ctx, hierarchyReq, string(validatedContent)); err != nil {
			return err
		}
	}
	var existingWorldContent json.RawMessage
	if existingWB != nil {
		existingWorldContent = existingWB.Content
	}
	mergedWorldBible, err := mergeWorldBiblePreservingExisting(parsed.WorldBible, existingWorldContent)
	if err != nil {
		return fmt.Errorf("merge generated world bible with existing canon: %w", err)
	}
	snapshotParams, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("encode blueprint snapshot parameters: %w", err)
	}
	snapshotOutput, err := json.Marshal(parsed)
	if err != nil {
		return fmt.Errorf("encode blueprint snapshot output: %w", err)
	}

	logger.Info("blueprint generation: writing data to database")
	tx, txErr := s.db.Begin(ctx)
	if txErr != nil {
		return fmt.Errorf("begin transaction: %w", txErr)
	}
	defer tx.Rollback(ctx)
	if err := lockOperationTaskLease(ctx, tx, projectID); err != nil {
		return err
	}
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return err
	}
	var blueprintStatus string
	if err := tx.QueryRow(ctx,
		`SELECT status FROM book_blueprints WHERE id=$1 AND project_id=$2 FOR UPDATE`,
		bpID, projectID,
	).Scan(&blueprintStatus); err != nil {
		return fmt.Errorf("lock blueprint generation result: %w", err)
	}
	if blueprintStatus != "generating" {
		return ErrBlueprintGenerationStateChanged
	}

	var worldBibleID string
	if err := tx.QueryRow(ctx,
		`INSERT INTO world_bibles (id, project_id, content, version, created_at, updated_at)
			 VALUES ($1, $2, $3, 1, NOW(), NOW())
			 ON CONFLICT (project_id) DO UPDATE
			     SET content    = EXCLUDED.content,
			         migration_source = NULL,
			         reference_sources = '{}',
			         version    = world_bibles.version + 1,
			         updated_at = NOW()
			 RETURNING id`,
		uuid.New().String(), projectID, mergedWorldBible).Scan(&worldBibleID); err != nil {
		return fmt.Errorf("store world bible: %w", err)
	}

	if len(parsed.Characters) > 0 {
		if err := persistGeneratedBlueprintCharacters(ctx, tx, projectID, parsed.Characters); err != nil {
			return fmt.Errorf("persist generated characters: %w", err)
		}
		logger.Info("blueprint generation: new characters processed", zap.Int("count", len(parsed.Characters)))
	}

	if len(parsed.Foreshadowings) > 0 {
		rows := make([][]interface{}, 0, len(parsed.Foreshadowings))
		for _, fs := range parsed.Foreshadowings {
			rows = append(rows, []interface{}{
				uuid.New().String(), projectID, fs.Content, fs.EmbedMethod,
				fs.Priority, fs.PlannedEmbedChapter, fs.PlannedResolveChapter,
			})
		}
		if err := executeBulkValues(ctx, tx,
			`INSERT INTO foreshadowings
			 (id,project_id,content,embed_method,priority,planned_embed_chapter,planned_resolve_chapter,status,created_at,updated_at)`,
			rows, `,'planned',NOW(),NOW()`, `ON CONFLICT (project_id,content) DO NOTHING`,
		); err != nil {
			return fmt.Errorf("insert generated foreshadowings: %w", err)
		}
	}

	updatedBlueprint, err := tx.Exec(ctx,
		`UPDATE book_blueprints
		 SET status='draft', plan_mode='', world_bible_ref=$1, master_outline=$2, relation_graph=$3, global_timeline=$4,
		     review_comment='', error_message=NULL, version=version+1, updated_at=NOW()
		 WHERE id=$5 AND project_id=$6 AND status='generating'`,
		worldBibleID, parsed.MasterOutline, parsed.RelationGraph, parsed.GlobalTimeline, bpID, projectID)
	if err != nil {
		return fmt.Errorf("update blueprint content: %w", err)
	}
	if updatedBlueprint.RowsAffected() == 0 {
		return ErrBlueprintGenerationStateChanged
	}

	if _, err := tx.Exec(ctx, `DELETE FROM volume_arc_summaries WHERE project_id=$1`, projectID); err != nil {
		return fmt.Errorf("clear stale volume summaries: %w", err)
	}
	if err := invalidateProjectNarrativeReviews(ctx, tx, projectID); err != nil {
		return fmt.Errorf("clear stale long-term reviews: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE chapters SET volume_id=NULL WHERE project_id=$1`, projectID); err != nil {
		return fmt.Errorf("clear chapter volume refs: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM volumes WHERE project_id=$1`, projectID); err != nil {
		return fmt.Errorf("replace volumes: %w", err)
	}
	if len(parsed.Volumes) > 0 {
		rows := make([][]interface{}, 0, len(parsed.Volumes))
		for i, vol := range parsed.Volumes {
			rows = append(rows, []interface{}{
				uuid.New().String(), projectID, i + 1, vol.Title, bpID, vol.ChapterStart, vol.ChapterEnd,
			})
		}
		if err := executeBulkValues(ctx, tx,
			`INSERT INTO volumes
			 (id,project_id,volume_num,title,blueprint_id,chapter_start,chapter_end,status,created_at,updated_at)`,
			rows, `,'draft',NOW(),NOW()`, ``,
		); err != nil {
			return fmt.Errorf("insert generated volumes: %w", err)
		}
		if _, err := tx.Exec(ctx,
			`UPDATE chapters
			 SET volume_id=(SELECT v.id FROM volumes v
			                WHERE v.project_id=chapters.project_id
			                  AND chapters.chapter_num BETWEEN v.chapter_start AND v.chapter_end
			                LIMIT 1)
			 WHERE project_id=$1`, projectID); err != nil {
			return fmt.Errorf("rebind chapters to generated volumes: %w", err)
		}
	}

	if _, err := tx.Exec(ctx,
		`DELETE FROM outlines WHERE project_id=$1 AND level='chapter' AND source_ref_id IS NULL`, projectID); err != nil {
		return fmt.Errorf("delete stale chapter outlines: %w", err)
	}

	if len(parsed.ChapterOutlines) > 0 {
		rows := make([][]interface{}, 0, len(parsed.ChapterOutlines))
		for _, chOutline := range parsed.ChapterOutlines {
			contentJSON, err := json.Marshal(map[string]interface{}{
				"events": chOutline.Events,
			})
			if err != nil {
				return fmt.Errorf("encode generated chapter %d outline: %w", chOutline.ChapterNum, err)
			}
			rows = append(rows, []interface{}{
				uuid.New().String(), projectID, chOutline.ChapterNum, chOutline.Title, contentJSON,
			})
		}
		if err := executeBulkValues(ctx, tx,
			`INSERT INTO outlines (id,project_id,level,order_num,title,content,created_at,updated_at)`,
			rows, `,NOW(),NOW()`, ``,
		); err != nil {
			return fmt.Errorf("insert generated chapter outlines: %w", err)
		}
		logger.Info("blueprint generation: chapter outlines stored", zap.Int("count", len(parsed.ChapterOutlines)))
	}
	if err := s.wf.TrackGeneratedStepTx(
		ctx, tx, projectID, runID, "blueprint", "blueprint_gate", 1, bpID,
		snapshotParams, json.RawMessage(`{}`), snapshotOutput, json.RawMessage(`{}`),
	); err != nil {
		return fmt.Errorf("track generated blueprint workflow: %w", err)
	}
	if _, err := queueProjectRAGRebuildAfterMutation(ctx, tx, projectID); err != nil {
		return fmt.Errorf("queue RAG rebuild after blueprint generation: %w", err)
	}

	if err = tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit blueprint transaction: %w", err)
	}
	if s.taskQueue != nil {
		if _, queueErr := s.taskQueue.Enqueue(ctx, models.CreateTaskRequest{
			ProjectID: projectID, TaskType: "graph_sync", Payload: json.RawMessage(`{}`), Priority: 3, MaxAttempts: 3,
		}); queueErr != nil {
			logger.Warn("blueprint generated but graph sync could not be queued", zap.Error(queueErr))
		}
	}

	logger.Info("blueprint generation: completed successfully",
		zap.Int("new_characters", len(parsed.Characters)),
		zap.Int("new_foreshadowings", len(parsed.Foreshadowings)),
		zap.Int("volumes", len(parsed.Volumes)))
	return nil
}

func parseGeneratedBlueprintContent(content string) (generatedBlueprintPayload, string, bool, error) {
	content = extractBlueprintJSON(content)
	// Also repairs durable hierarchical checkpoints written before the final
	// synthesis transport distinguished foreshadowings from its architecture
	// ledger alias.
	content = normalizeBlueprintTransportAliases("blueprint_hierarchy_synthesis", content)
	var parsed generatedBlueprintPayload
	if err := json.Unmarshal([]byte(content), &parsed); err == nil {
		return parsed, content, false, nil
	} else {
		repaired := repairBlueprintJSONSyntax(content)
		if repaired == content {
			return parsed, content, false, err
		}
		var repairedPayload generatedBlueprintPayload
		if repairErr := json.Unmarshal([]byte(repaired), &repairedPayload); repairErr != nil {
			return parsed, content, false, fmt.Errorf("%w; deterministic repair failed: %v", err, repairErr)
		}
		return repairedPayload, repaired, true, nil
	}
}

func blueprintJSONParseContext(content string, parseErr error) string {
	var syntaxErr *json.SyntaxError
	if errors.As(parseErr, &syntaxErr) {
		return blueprintJSONErrorContext(content, syntaxErr.Offset)
	}
	return blueprintJSONErrorContext(content, 0)
}
