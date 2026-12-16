package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/gateway"
	"github.com/novelbuilder/backend/internal/models"
	"go.uber.org/zap"
)

const (
	MaxChapterOutlineBatchSize              = 20
	RecommendedChapterOutlineChainBatchSize = 10
	chapterOutlineTransportRetryDelay       = 45 * time.Second
)

type chapterOutlineTransportRetryError struct {
	cause error
}

func (e *chapterOutlineTransportRetryError) Error() string { return e.cause.Error() }
func (e *chapterOutlineTransportRetryError) Unwrap() error { return e.cause }
func (e *chapterOutlineTransportRetryError) RetryDelay() time.Duration {
	return chapterOutlineTransportRetryDelay
}

const chapterOutlineTransportContract = `

为避免长 JSON 在流式传输中损坏，也允许使用以下逐章提交格式（与上面的 JSON 字段合同完全等价）：
NBMD/1
## CHAPTER 1
- chapter_num 1
- title 章节标题
- tension_target 5.5
- events[] 第一个事件
- events[] 第二个事件
---

每章必须单独写一条 CHAPTER 记录并立即用 --- 提交；不得输出未请求的章节、说明文字或代码围栏。`

const chapterOutlineNarrativePlanningRules = `- 【阅读体验与情绪压力】events 不只是按时间罗列“又发生了什么”。真正触碰人物欲望、偏见、顾虑或知情局限的刺激必须遇到具体阻力，并落实为判断、关系、风险或下一步选择的变化；日常章节不必强造大起大落，人物也可以拒绝改变，但这种固执造成的压力、代价或关系摩擦要能被后文追踪，不能连续只做平静交代。
- 【信息差与留白】伏笔、人物动机和异常细节先写可观察的证据、矛盾行为或未说完的信息；除非本章计划回收，否则不要在 events 中把读者和角色尚不应知道的原因、真相或标准答案全部解释清楚。留白必须公平：events 要保留后文可回看验证的痕迹，不得让视角人物无故忽略其必然知道且会影响行动的事实。
- 【多样性】本批章节的情绪着力点、冲突类型和断章落点应随人物关系与卷内进度变化，避免反复安排同一种误会、问答揭密、反转或半句话悬念；这不是要求每章套用固定情绪模板。
- 【反复调查禁令】不得把连续章节写成“发现文献/器物 -> 出现异常或幻觉 -> 私下记录或怀疑”的同一调查回路。调查章必须有明确人物目标和外部阻力，并在本章留下可追踪的选择、关系变化、冲突、代价或实际行动；连续四章最多两章以调查发现作为主要推进，其余应由行动、冲突、人物关系或错误后果承接。
- 【调查章闭环】凡以发现、观察、翻阅或异常感知作为主要推进的章节，至少要写出人物主动选择引起的外部回应，或可追踪的关系、权限、风险、资源、位置或计划变化；不能把“发现了某物 -> 有人提醒 -> 角色私下警觉”作为整章的终点，也不能把所有后果都集中到同一批中的一章。
- 【场景化】对白本身不是事件；需要对话时，events 应写清说话者公开目的与真实利害如何产生偏差，以及交流最终改变了什么信息、关系或选择。关键转折不可用“随后、接着、几天后”概述跳过人物反应和代价。`

type generatedChapterOutline struct {
	ChapterNum    int      `json:"chapter_num"`
	Title         string   `json:"title"`
	TensionTarget *float64 `json:"tension_target"`
	Events        []string `json:"events"`
}

type generatedChapterOutlineEnvelope struct {
	ChapterOutlines []generatedChapterOutline `json:"chapter_outlines"`
}

func parseGeneratedChapterOutlines(raw string) (generatedChapterOutlineEnvelope, string, string, error) {
	content := extractBlueprintJSON(raw)
	var parsed generatedChapterOutlineEnvelope
	parseErr := json.Unmarshal([]byte(content), &parsed)
	if parseErr == nil {
		return parsed, content, "json", nil
	}

	repaired := repairBlueprintJSONSyntax(content)
	if repaired != content {
		var repairedPayload generatedChapterOutlineEnvelope
		if err := json.Unmarshal([]byte(repaired), &repairedPayload); err == nil {
			return repairedPayload, repaired, "json_repaired", nil
		}
	}

	if flat := extractBlueprintNBMD(raw); flat != "" {
		var flatPayload generatedChapterOutlineEnvelope
		if err := json.Unmarshal([]byte(flat), &flatPayload); err == nil {
			return flatPayload, flat, "nbmd", nil
		}
	}

	if chapterOutlineResponseLikelyTruncated(content, parseErr) {
		parseErr = &chapterOutlineTransportRetryError{cause: parseErr}
	}
	return generatedChapterOutlineEnvelope{}, content, "", parseErr
}

func chapterOutlineResponseLikelyTruncated(content string, parseErr error) bool {
	if parseErr == nil {
		return false
	}
	if strings.Contains(strings.ToLower(parseErr.Error()), "unexpected end") {
		return true
	}

	content = strings.TrimSpace(content)
	if content == "" || !strings.HasPrefix(content, "{") {
		return false
	}
	depth := 0
	inString := false
	escaped := false
	for _, r := range content {
		if escaped {
			escaped = false
			continue
		}
		if inString && r == '\\' {
			escaped = true
			continue
		}
		if r == '"' {
			inString = !inString
			continue
		}
		if inString {
			continue
		}
		switch r {
		case '{', '[':
			depth++
		case '}', ']':
			depth--
		}
	}
	return depth > 0 || inString || escaped
}

func (s *BlueprintService) generateChapterOutlines(
	ctx context.Context,
	projectID string,
	volumeNum, batchSize, startChapter int,
	preserveSuffix, repairExistingChapters bool,
) error {
	logger := s.logger.With(zap.String("project_id", projectID), zap.Int("volume_num", volumeNum), zap.Int("start_chapter", startChapter))
	if repairExistingChapters && !preserveSuffix {
		return fmt.Errorf("repair_existing_chapters requires preserve_suffix")
	}
	if err := checkOperationTaskLease(ctx, s.db, projectID); err != nil {
		return err
	}

	var project models.Project
	var sourceRevision int64
	if err := s.db.QueryRow(ctx,
		`SELECT id, title, genre, description, style_description, COALESCE(language, 'zh-CN'),
		        status, narrative_review_revision, COALESCE(creation_mode, 'prompt_only')
		 FROM projects WHERE id = $1`, projectID,
	).Scan(
		&project.ID, &project.Title, &project.Genre, &project.Description,
		&project.StyleDescription, &project.Language, &project.Status, &sourceRevision,
		&project.CreationMode,
	); err != nil {
		return fmt.Errorf("get project: %w", err)
	}

	bp, err := s.Get(ctx, projectID)
	if err != nil {
		return fmt.Errorf("get blueprint: %w", err)
	}
	if bp == nil {
		return fmt.Errorf("no blueprint found")
	}

	var volume models.Volume
	if err := s.db.QueryRow(ctx,
		`SELECT id, volume_num, title, chapter_start, chapter_end FROM volumes WHERE project_id = $1 AND volume_num = $2`,
		projectID, volumeNum).Scan(&volume.ID, &volume.VolumeNum, &volume.Title, &volume.ChapterStart, &volume.ChapterEnd); err != nil {
		return fmt.Errorf("get volume: %w", err)
	}

	totalChapters := volume.ChapterEnd - volume.ChapterStart + 1

	// Only chapter numbers are needed to locate gaps and count progress. Detailed
	// outline bodies are loaded later for a bounded rolling context window. Keep
	// titles from this same query so later batches cannot silently repeat an old
	// title that fell outside that window.
	existingOutlinesMap := make(map[int]struct{})
	existingTitlesByChapter := make(map[int]string)
	existingChapterNums := make([]int, 0)
	rows, err := s.db.Query(ctx,
		`SELECT order_num, COALESCE(title, '') FROM outlines
		 WHERE project_id = $1 AND level = 'chapter' AND source_ref_id IS NULL
		 AND order_num >= $2 AND order_num <= $3
		 ORDER BY order_num`,
		projectID, volume.ChapterStart, volume.ChapterEnd)
	if err != nil {
		return fmt.Errorf("load existing chapter outlines: %w", err)
	}
	for rows.Next() {
		var chapterNum int
		var title string
		if err := rows.Scan(&chapterNum, &title); err != nil {
			return fmt.Errorf("scan existing chapter outline: %w", err)
		}
		existingOutlinesMap[chapterNum] = struct{}{}
		existingTitlesByChapter[chapterNum] = CanonicalChapterOutlineTitle(title, chapterNum)
		existingChapterNums = append(existingChapterNums, chapterNum)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("read existing chapter outlines: %w", err)
	}
	rows.Close()

	var nextChapterNum, endChapterNum int
	if startChapter > 0 {
		nextChapterNum = startChapter
		if nextChapterNum < volume.ChapterStart {
			nextChapterNum = volume.ChapterStart
		}
	} else {
		nextChapterNum = firstMissingChapterInRange(
			volume.ChapterStart, volume.ChapterEnd, existingChapterNums,
		)
	}

	if startChapter == 0 && nextChapterNum > volume.ChapterEnd {
		logger.Info("all chapters already generated, use start_chapter to regenerate")
		return fmt.Errorf("all chapters already generated, set start_chapter to regenerate specific chapters")
	}
	if batchSize <= 0 {
		batchSize = 10
	}
	var writtenInBatch int
	if err := s.db.QueryRow(ctx,
		`SELECT COUNT(*) FROM chapters
		 WHERE project_id=$1 AND chapter_num BETWEEN $2 AND $3`,
		projectID, nextChapterNum, min(volume.ChapterEnd, nextChapterNum+max(1, batchSize)-1),
	).Scan(&writtenInBatch); err != nil {
		return fmt.Errorf("check prose before chapter outline generation: %w", err)
	}
	if writtenInBatch > 0 && !repairExistingChapters {
		return fmt.Errorf("chapter outline range starting at %d contains written prose and requires explicit repair_existing_chapters authorization", nextChapterNum)
	}

	if batchSize > MaxChapterOutlineBatchSize {
		return fmt.Errorf("chapter outline batch_size must not exceed %d", MaxChapterOutlineBatchSize)
	}
	endChapterNum = nextChapterNum + batchSize - 1
	if endChapterNum > volume.ChapterEnd {
		endChapterNum = volume.ChapterEnd
	}
	if startChapter == 0 {
		endChapterNum = capAutomaticChapterOutlineEnd(
			nextChapterNum, endChapterNum, existingChapterNums,
		)
	}
	actualBatchSize := endChapterNum - nextChapterNum + 1
	usedTitles := make(map[string]int, len(existingTitlesByChapter))
	var usedTitlesBuilder strings.Builder
	for _, chapterNum := range existingChapterNums {
		if chapterNum >= nextChapterNum && chapterNum <= endChapterNum {
			continue
		}
		title := strings.TrimSpace(existingTitlesByChapter[chapterNum])
		normalized := normalizeChapterOutlineTitle(title)
		if normalized == "" {
			continue
		}
		usedTitles[normalized] = chapterNum
		usedTitlesBuilder.WriteString(fmt.Sprintf("- 第%d章：%s\n", chapterNum, title))
	}
	usedTitlesText := ""
	if usedTitlesBuilder.Len() > 0 {
		usedTitlesText = "\n---\n## 【本卷已使用标题（本批不得重复）】\n" + usedTitlesBuilder.String()
	}

	characters, err := s.loadOutlinePromptCharacters(ctx, projectID, project.CreationMode)
	if err != nil {
		return err
	}
	if project.CreationMode == "same_world_new_story" && !hasOriginalOutlineProtagonist(characters) {
		return fmt.Errorf("%w: same-world chapter outlines require an original protagonist before planning",
			ErrInvalidGeneratedBlueprint)
	}
	worldBible, err := s.worldBibles.Get(ctx, projectID)
	if err != nil {
		return fmt.Errorf("load outline world bible: %w", err)
	}
	glossaryBlock, err := s.glossary.BuildPromptBlock(ctx, projectID)
	if err != nil {
		return err
	}
	foreshadowings, err := s.loadOutlinePromptForeshadowings(ctx, projectID, volume.ChapterStart, volume.ChapterEnd)
	if err != nil {
		return err
	}

	var allVolumes []models.Volume
	volRows, err := s.db.Query(ctx,
		`SELECT id, volume_num, title, chapter_start, chapter_end FROM volumes WHERE project_id = $1 ORDER BY volume_num`, projectID)
	if err != nil {
		return fmt.Errorf("load project volumes: %w", err)
	}
	for volRows.Next() {
		var v models.Volume
		if err := volRows.Scan(&v.ID, &v.VolumeNum, &v.Title, &v.ChapterStart, &v.ChapterEnd); err != nil {
			return fmt.Errorf("scan project volume: %w", err)
		}
		allVolumes = append(allVolumes, v)
	}
	if err := volRows.Err(); err != nil {
		volRows.Close()
		return fmt.Errorf("read project volumes: %w", err)
	}
	volRows.Close()

	type previousOutlineTitle struct {
		ChapterNum int
		Title      string
	}
	previousTitlesByVolume := make(map[int][]previousOutlineTitle)
	previousVolumeFinalText := ""
	settledText, lastSettled, err := settledChapterEvidence(ctx, s.db, projectID, nextChapterNum, 3)
	if err != nil {
		return fmt.Errorf("load settled chapter evidence: %w", err)
	}
	if settledText != "" {
		settledText = "\n## 已审核前文（由近到远，实际经过优先于计划）\n" + settledText + "\n最近的已写章节与本批之间如有空档，按已有章纲跨过空档，切勿把前文重演。\n"
	}
	if volumeNum > 1 {
		previousRows, err := s.db.Query(ctx,
			`SELECT v.volume_num, o.order_num, o.title
			 FROM outlines o
			 JOIN volumes v ON v.project_id=o.project_id
			   AND o.order_num BETWEEN v.chapter_start AND v.chapter_end
			 WHERE o.project_id=$1 AND o.level='chapter' AND o.source_ref_id IS NULL
			   AND v.volume_num<$2
			 ORDER BY o.order_num DESC
			 LIMIT 80`,
			projectID, volumeNum)
		if err != nil {
			return fmt.Errorf("load previous outline titles: %w", err)
		}
		for previousRows.Next() {
			var item previousOutlineTitle
			var previousVolumeNum int
			if err := previousRows.Scan(&previousVolumeNum, &item.ChapterNum, &item.Title); err != nil {
				previousRows.Close()
				return fmt.Errorf("scan previous outline title: %w", err)
			}
			item.Title = CanonicalChapterOutlineTitle(item.Title, item.ChapterNum)
			previousTitlesByVolume[previousVolumeNum] = append(previousTitlesByVolume[previousVolumeNum], item)
		}
		if err := previousRows.Err(); err != nil {
			previousRows.Close()
			return fmt.Errorf("read previous outline titles: %w", err)
		}
		previousRows.Close()
		for previousVolumeNum, titles := range previousTitlesByVolume {
			for left, right := 0, len(titles)-1; left < right; left, right = left+1, right-1 {
				titles[left], titles[right] = titles[right], titles[left]
			}
			previousTitlesByVolume[previousVolumeNum] = titles
		}

		if nextChapterNum == volume.ChapterStart {
			var previousVolume *models.Volume
			for i := range allVolumes {
				if allVolumes[i].VolumeNum == volumeNum-1 {
					previousVolume = &allVolumes[i]
					break
				}
			}
			if previousVolume == nil {
				return fmt.Errorf("volume %d has no preceding volume metadata", volumeNum)
			}
			finalRows, err := s.db.Query(ctx,
				`SELECT order_num, title, content FROM outlines
				 WHERE project_id=$1 AND level='chapter' AND source_ref_id IS NULL
				   AND order_num BETWEEN $2 AND $3
				 ORDER BY order_num DESC LIMIT $4`,
				projectID, previousVolume.ChapterStart, previousVolume.ChapterEnd, previousVolumeFinalOutlineLimit)
			if err != nil {
				return fmt.Errorf("load previous volume final outlines: %w", err)
			}
			finalOutlines := make([]previousVolumeFinalOutline, 0, previousVolumeFinalOutlineLimit)
			for finalRows.Next() {
				var outline previousVolumeFinalOutline
				if err := finalRows.Scan(&outline.ChapterNum, &outline.Title, rawJSONScanner{dst: &outline.Content}); err != nil {
					finalRows.Close()
					return fmt.Errorf("scan previous volume final outline: %w", err)
				}
				outline.Title = CanonicalChapterOutlineTitle(outline.Title, outline.ChapterNum)
				finalOutlines = append(finalOutlines, outline)
			}
			if err := finalRows.Err(); err != nil {
				finalRows.Close()
				return fmt.Errorf("read previous volume final outlines: %w", err)
			}
			finalRows.Close()
			for left, right := 0, len(finalOutlines)-1; left < right; left, right = left+1, right-1 {
				finalOutlines[left], finalOutlines[right] = finalOutlines[right], finalOutlines[left]
			}
			if lastSettled == previousVolume.ChapterEnd {
				// The author may have rewritten the ending, or supplied prose
				// without an outline. Use the settled scene instead of the plan.
				finalOutlines = nil
			} else if len(finalOutlines) == 0 || finalOutlines[len(finalOutlines)-1].ChapterNum != previousVolume.ChapterEnd {
				return fmt.Errorf("cannot start volume %d before volume %d outline reaches chapter %d",
					volumeNum, previousVolume.VolumeNum, previousVolume.ChapterEnd)
			}
			if len(finalOutlines) > 0 {
				previousVolumeFinalText = renderPreviousVolumeFinalOutlines(previousVolume.Title, finalOutlines)
			}
		}
	}

	previousVolumesText := ""
	futureVolumesText := ""
	currentVolumeOutlineFromMaster := ""
	if len(allVolumes) > 1 {
		var prevBuilder strings.Builder
		hasPrev := false
		for _, v := range allVolumes {
			if v.VolumeNum < volumeNum {
				if !hasPrev {
					prevBuilder.WriteString("\n---\n## 【前卷规划回顾，不代表已经发生】\n")
					prevBuilder.WriteString("以下最多列出最近80章的章纲标题，前文若经作者修订，以已审核正文为准。请衔接已有进度，不要重演。\n\n")
					hasPrev = true
				}
				prevBuilder.WriteString(fmt.Sprintf("### %s（第%d～%d章）\n", v.Title, v.ChapterStart, v.ChapterEnd))
				for _, outline := range previousTitlesByVolume[v.VolumeNum] {
					prevBuilder.WriteString(fmt.Sprintf("  第%d章：%s\n", outline.ChapterNum, outline.Title))
				}
				prevBuilder.WriteString("\n")
			}
		}
		if hasPrev {
			previousVolumesText = prevBuilder.String()
		}

		var futureBuilder strings.Builder
		hasFuture := false
		for _, v := range allVolumes {
			if v.VolumeNum > volumeNum {
				if !hasFuture {
					futureBuilder.WriteString("\n---\n## 【后续卷目标题（禁入区域）】\n")
					futureBuilder.WriteString("以下卷目的剧情属于后续内容，本卷**严禁涉及**：\n")
					hasFuture = true
				}
				futureBuilder.WriteString(fmt.Sprintf("- 第%d卷：%s（第%d～%d章）\n", v.VolumeNum, v.Title, v.ChapterStart, v.ChapterEnd))
			}
		}
		if hasFuture {
			futureBuilder.WriteString("\n⚠️ 上述卷目的核心剧情、关键冲突、角色转变、能力突破等一律不得出现在本卷。仅允许极轻微的氛围暗示。\n")
			futureVolumesText = futureBuilder.String()
		}
	}

	masterOutlineFullText := extractTextFromJSON(bp.MasterOutline)
	if masterOutlineFullText != "" {
		currentVolumeOutlineFromMaster = extractVolumeSection(masterOutlineFullText, volumeNum, volume.Title)
	}

	foreshadowingText := outlineForeshadowingBlock(foreshadowings, nextChapterNum, endChapterNum)

	var ctxBuilder strings.Builder
	if entityAnchor := canonicalEntityMasterOutlineLine(masterOutlineFullText); entityAnchor != "" {
		ctxBuilder.WriteString("## 【不可替换实体锚点】\n")
		ctxBuilder.WriteString(entityAnchor)
		ctxBuilder.WriteString("\n章节大纲必须沿用该唯一主角、主要舞台和核心限制；不得改名、另造第二主角或把参考书人物改写成新书主线。\n\n")
	}
	if worldBible != nil && len(worldBible.Content) > 4 {
		ctxBuilder.WriteString("## 【世界观设定】\n")
		ctxBuilder.WriteString(string(worldBible.Content))
		ctxBuilder.WriteString("\n\n")
	}
	if len(characters) > 0 {
		ctxBuilder.WriteString("## 【角色列表】\n")
		for i, ch := range characters {
			if i >= 20 {
				break
			}
			label := ch.RoleType
			if ch.SourceReference {
				label = "参考作品背景角色/" + label
			}
			ctxBuilder.WriteString(fmt.Sprintf("- **%s**（%s）：%s\n", ch.Name, label, string(ch.Profile)))
		}
		if project.CreationMode == "same_world_new_story" {
			ctxBuilder.WriteString("参考作品背景角色不得成为新书主角、核心欲望承载者、核心谜团中心或终局解决者；章节主线必须围绕上方原创主角和原创事件链。\n")
		}
		ctxBuilder.WriteString("\n")
	}
	if glossaryBlock != "" {
		ctxBuilder.WriteString(glossaryBlock)
		ctxBuilder.WriteString("\n")
	}

	existingOutlinesText := ""
	if nextChapterNum > volume.ChapterStart {
		contextStart := nextChapterNum - 24
		if contextStart < volume.ChapterStart {
			contextStart = volume.ChapterStart
		}
		recentRows, recentErr := s.db.Query(ctx,
			`SELECT order_num, title, content FROM outlines
			 WHERE project_id=$1 AND level='chapter' AND source_ref_id IS NULL
			   AND order_num BETWEEN $2 AND $3
			 ORDER BY order_num`,
			projectID, contextStart, nextChapterNum-1)
		if recentErr != nil {
			return fmt.Errorf("load recent chapter outline context: %w", recentErr)
		}
		var outlineBuilder strings.Builder
		outlineBuilder.WriteString("\n---\n## 【本卷近期章节大纲】\n")
		outlineBuilder.WriteString("以下最多24章是当前批次的直接前文；更早进度以总纲、卷定位和前卷回顾为准：\n\n")
		for recentRows.Next() {
			var chapterNum int
			var title string
			var content json.RawMessage
			if err := recentRows.Scan(&chapterNum, &title, rawJSONScanner{dst: &content}); err != nil {
				recentRows.Close()
				return fmt.Errorf("scan recent chapter outline context: %w", err)
			}
			title = CanonicalChapterOutlineTitle(title, chapterNum)
			outlineBuilder.WriteString(fmt.Sprintf("**第%d章：%s**\n", chapterNum, title))
			var contentData map[string]interface{}
			if json.Unmarshal(content, &contentData) == nil {
				if events, ok := contentData["events"].([]interface{}); ok {
					for _, event := range events {
						if eventStr, ok := event.(string); ok {
							outlineBuilder.WriteString(fmt.Sprintf("  - %s\n", eventStr))
						}
					}
				}
			}
			outlineBuilder.WriteString("\n")
		}
		if err := recentRows.Err(); err != nil {
			recentRows.Close()
			return fmt.Errorf("read recent chapter outline context: %w", err)
		}
		recentRows.Close()
		existingOutlinesText = outlineBuilder.String()
	}
	// Load the neighboring event evidence before the model call. The same bounded
	// window is reused after parsing, so a retry can receive a concrete transition
	// constraint without adding a second query or holding a transaction open.
	neighbors, err := s.loadAdjacentChapterOutlineEvents(
		ctx, projectID, nextChapterNum, endChapterNum,
	)
	if err != nil {
		return err
	}
	transitionConstraint := chapterOutlineConsequenceConstraint(
		nextChapterNum, endChapterNum, operationTaskFromContext(ctx).Attempt, neighbors,
	)
	preservedSuffixText := ""
	if preserveSuffix {
		preservedSuffixText, err = s.loadPreservedOutlineSuffixPrompt(
			ctx, projectID, endChapterNum+1, volume.ChapterEnd,
		)
		if err != nil {
			return err
		}
	}

	globalTimelineText := extractTextFromJSON(bp.GlobalTimeline)

	currentVolumeGuide := ""
	if currentVolumeOutlineFromMaster != "" {
		currentVolumeGuide = fmt.Sprintf("\n**本卷核心定位（来自总纲）：** %s\n", currentVolumeOutlineFromMaster)
	} else if masterOutlineFullText != "" {
		currentVolumeGuide = fmt.Sprintf("\n**整书总纲（仅参考本卷相关部分）：** %s\n", masterOutlineFullText)
	}

	if bp.PlanMode != "" {
		if volumeNum == len(allVolumes) && bp.PlanMode == models.PlanSerialFinal {
			currentVolumeGuide += "\n这是作者指定的终卷。兑现全书核心承诺，结尾不预告下一卷。\n"
		} else {
			currentVolumeGuide += "\n作者采用逐卷规划。本卷的结尾不是全书结局。只兑现本卷承诺，交接时写清可验证的新处境，不擅自定下后续卷的路线、谜底或章号。\n"
		}
	}
	continuationText := ""
	if continuation, ccErr := loadContinuationContext(ctx, s.db, projectID); ccErr == nil &&
		continuation.Enabled && continuation.ReferenceChapterCount > 0 &&
		nextChapterNum <= continuation.StartChapter+batchSize {
		if tail, tailErr := loadContinuationTail(ctx, s.db, continuation.RefID, continuation.StartChapter, 8, 1000); tailErr == nil && len(tail) > 0 {
			var refBuilder strings.Builder
			refBuilder.WriteString("\n---\n## 【续写底本尾章状态】\n")
			refBuilder.WriteString("以下参考书尾章是本批章节细纲的直接前文。第一个续写细纲必须承接角色位置、悬念、情绪与关系状态，不得从新书第1章重新开场：\n\n")
			for _, ref := range tail {
				refBuilder.WriteString(fmt.Sprintf("- 参考书第%d章《%s》：%s\n", ref.ChapterNo, ref.Title, ref.Snippet))
			}
			continuationText = refBuilder.String()
		}
	}

	prompt := writingLanguageInstruction(project.Language) + "\n\n" + fmt.Sprintf(`你是一位资深小说策划编辑，擅长%s类型的长篇小说规划。

## 【创作模式合同】
%s

## 【实体一致性硬约束】
章节大纲必须沿用项目已有的不可替换实体锚点。每章最多推进角色的选择、关系、风险或认知变化，不得因为补充细节而重新命名主角、主要舞台或核心角色；参考书人物在同世界新故事中只能作为背景证据。

当前任务：为《%s》的【%s】生成详细的章节大纲。

## ⚠️ 【本卷剧情范围锁定 — 最高优先级硬约束】
- **本卷：%s（第%d章～第%d章，共%d章）**
- **本次生成范围：第%d章～第%d章（%d章）**
- **绝对红线：本卷章节大纲只允许包含属于本卷范围的剧情事件，任何后续卷目的核心冲突、关键转折、角色蜕变、能力突破等一律不得出现。**
- **剧情进度控制：本卷的情节推进速度必须匹配本卷的章节容量（%d章），不可试图在本卷内完成整卷以外的剧情。**
%s
%s
---
## 项目世界观与角色
%s
%s
---
## 本卷框架
%s
**全局时间线（仅取本卷或更早的约束，后续计划不可提前落实）：** %s
%s%s%s
---
## 输出格式

请**严格以 JSON 格式**返回章节大纲数组，JSON 之外不得有任何文字：

{
  "chapter_outlines": [
    {"chapter_num": %d, "title": "本章独有的标题", "tension_target": 4.5, "events": ["人物因何选择，遇到什么阻力，造成什么具体变化"]}
  ]
}

**约束要求：**
- 上方只演示第一条的格式。数组必须恰好包含%d章，按章号连续递增，标题不带编号。
- ⚠️ 每章最多1～3个核心事件（绝对上限3个，不可超过），事件描述简洁（50字以内）
- 只描述实际发生的情节，不做总结或展望
	- 章节事件应体现剧情推进：人物互动、冲突发展、信息揭露、场景转换
	- tension_target 必须是0～10之间的一位小数，表示人物在本章承受的选择、关系、认知和处境压力，不等同于打斗强度；根据事件后果安排局部起伏，避免整卷固定值、机械单调上升或锯齿跳变，卷末高潮可提高但不要让每章都处于峰值
- 章节标题必须从本章独有的动作、物件、地点、半句话或决定中取名，不要把抽象名词固定拼成“X的Y”、“X之Y”、“XのY”或“X of Y”；本批至少一半标题不使用这类连接式结构，也不要反复以“代价/裂痕/回响/抉择/低语”等抽象词收尾。标题不带“第N章”编号前缀
- **必须与本卷前面已生成的章节承接连贯，剧情自然过渡**
- **严禁同一卷内出现情节雷同、重复或相似的章节**（如：多次出现"酒宴初遇"、"化险为夷"等类似桥段）
- **每章情节必须独特且多样化**：避免使用相同的冲突模式、场景设置或事件类型
- 确保与整书大纲和时间线保持一致
- 角色能力获得需符合时间线，不可一次性获得多项能力
	- 【角色/道具来源约束】每章出现的角色必须来自角色列表或在本卷此前章节中已登场；新角色首次出场必须在events中注明身份来源（如"酒馆老板王五——镇上老住户"）。道具/法宝/武器首次出场必须注明来源（战利品/购买/赠予/祖传等），禁止凭空出现"一把剑""一件法宝"等无来源物品。
	- 【伏笔约束】如果伏笔时间线中指定了本批次需要植入或回收的伏笔，必须在对应章节的events中体现（植入：安排暗示性/铺垫性事件；回收：安排揭示/呼应事件）
	- 【自生伏笔】先区分承诺、证据与答案。只在有明确叙事用途时引入线索，临近卷末优先兑现已经许下的承诺；开放问题可以保留，但不能拿新谜团替代本卷答案。
	%s
	- 【情节推进】
  * 从上一个实际结果出发。行动已经发生就写它造成的新局面，不重演相遇、领悟、抵达或交付。只有计划而没有正文的部分仍按计划衔接。
  * 若本卷很短，开局、抉择和结果可以落在同一场戏。若篇幅充裕，让不同人物有机会利用先前的结果，改变对方可选的行动。
  * 单章不超过2个重大事件。紧张之后允许停顿，但停顿需要改变读者对先前事件、人物关系或风险的理解。不要机械轮换日常和冲突。
  * 关键决定须由当时能见的证据、利益和误判触发；不让无从知情的人提前得出真相。反派或配角有自己的目标，不能只在主角需要时才行动。
- 【卷边界硬约束 — 再次强调】
  * 本次输出的所有chapter_num必须在第%d章～第%d章范围内
  * 本卷只推进本卷应有的剧情线，不得"加速叙事"把后续卷的内容提前消费
  * 如果对后续卷有所铺垫，只允许用一句模糊暗示，不允许出现具体事件
  * 宁可单章不堆叠重大事件，也不可让主线停滞；必须按下方“本批卷内进度合同”抵达对应阶段目标
`,
		project.Genre,
		creationModePromptPolicy(project.CreationMode),
		project.Title,
		volume.Title,
		volume.Title, volume.ChapterStart, volume.ChapterEnd, totalChapters,
		nextChapterNum, endChapterNum, actualBatchSize,
		totalChapters,
		currentVolumeGuide,
		futureVolumesText,
		ctxBuilder.String(),
		previousVolumesText,
		previousVolumeFinalText+existingOutlinesText+preservedSuffixText+settledText,
		globalTimelineText,
		foreshadowingText,
		continuationText,
		transitionConstraint,
		nextChapterNum,
		actualBatchSize,
		chapterOutlineNarrativePlanningRules,
		nextChapterNum, endChapterNum,
	)
	prompt += usedTitlesText
	// Repeat a narrow transition correction immediately before the transport
	// contract. Long planning prompts otherwise make the first actionable event
	// constraint too easy for a provider to lose behind the background canon.
	prompt += transitionConstraint
	prompt += chapterOutlineBatchProgressContract(
		volume.ChapterStart, volume.ChapterEnd, nextChapterNum, endChapterNum,
	)
	prompt += strings.ReplaceAll(strings.ReplaceAll(chapterOutlineTransportContract,
		"## CHAPTER 1", fmt.Sprintf("## CHAPTER %d", nextChapterNum)),
		"- chapter_num 1", fmt.Sprintf("- chapter_num %d", nextChapterNum))

	logger.Info("generating chapter outlines",
		zap.Int("next_chapter", nextChapterNum),
		zap.Int("end_chapter", endChapterNum),
		zap.Int("batch_size", actualBatchSize),
		zap.Int("existing_in_volume", len(existingOutlinesMap)),
		zap.Bool("is_regeneration", startChapter > 0))
	resp, err := s.ai.Chat(gateway.WithoutSession(ctx), gateway.ChatRequest{
		Task:      "chapter_outline_generation",
		ProjectID: projectID,
		AgentType: "planner",
		Messages:  []gateway.ChatMessage{{Role: "user", Content: prompt}},
	})
	if err != nil {
		logger.Error("AI generation failed", zap.Error(err))
		return fmt.Errorf("AI generation failed: %w", err)
	}

	parsed, content, parseMode, parseErr := parseGeneratedChapterOutlines(resp.Content)
	logger.Info("AI response length", zap.Int("content_length", len(content)))
	if parseErr != nil {
		previewLen := 500
		if len(content) < previewLen {
			previewLen = len(content)
		}
		logger.Error("failed to parse chapter outlines",
			zap.Error(parseErr),
			zap.String("content_preview", content[:previewLen]),
			zap.String("syntax_context", chapterOutlineJSONErrorContext(content, parseErr)))
		return fmt.Errorf("parse chapter outlines (JSON and NBMD invalid): %w", parseErr)
	}
	if parseMode != "json" {
		logger.Warn("chapter outline transport recovered", zap.String("mode", parseMode))
	}

	validOutlines, incompleteReason, err := validGeneratedChapterOutlinePrefix(
		parsed.ChapterOutlines, nextChapterNum, endChapterNum, usedTitles,
	)
	if err != nil {
		return err
	}
	if titleErr := validateGeneratedChapterOutlineTitleVariety(validOutlines); titleErr != nil {
		logger.Warn("chapter outline titles require pre-prose batch rewrite", zap.Error(titleErr))
	}
	if len(validOutlines) != actualBatchSize {
		if startChapter > 0 || preserveSuffix {
			return &chapterOutlineTransportRetryError{cause: fmt.Errorf(
				"chapter outline rewrite batch is incomplete: expected %d valid entries, got %d (%s)",
				actualBatchSize, len(validOutlines), incompleteReason,
			)}
		}
		logger.Warn("committing complete chapter outline prefix",
			zap.Int("expected", actualBatchSize),
			zap.Int("committed", len(validOutlines)),
			zap.String("remaining_reason", incompleteReason))
	}
	parsed.ChapterOutlines = validOutlines
	if err := validateAdjacentChapterOutlineEvents(validOutlines, neighbors); err != nil {
		validationEvidence := summarizeGeneratedChapterOutlineEvents(validOutlines, 720)
		logger.Warn("chapter outline event validation rejected generated batch",
			zap.Error(err), zap.String("generated_events", validationEvidence))
		return &chapterOutlineTransportRetryError{cause: fmt.Errorf("%w; generated events: %s", err, validationEvidence)}
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockOperationTaskLease(ctx, tx, projectID); err != nil {
		return err
	}
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return err
	}
	var currentStatus string
	var currentRevision int64
	if err := tx.QueryRow(ctx,
		`SELECT status,narrative_review_revision FROM projects WHERE id=$1`, projectID,
	).Scan(&currentStatus, &currentRevision); err != nil {
		return err
	}
	if currentStatus != project.Status || currentRevision != sourceRevision {
		return fmt.Errorf(
			"chapter outline source changed during generation (project %s->%s, revision %d->%d)",
			project.Status, currentStatus, sourceRevision, currentRevision,
		)
	}

	writeRows := make([][]interface{}, 0, len(parsed.ChapterOutlines))
	for _, chOutline := range parsed.ChapterOutlines {
		title := chOutline.Title
		if title == "" {
			title = untitledChapterTitle(project.Language)
		}
		contentJSON, err := json.Marshal(map[string]interface{}{"events": chOutline.Events})
		if err != nil {
			return fmt.Errorf("encode chapter outline %d: %w", chOutline.ChapterNum, err)
		}
		if chOutline.TensionTarget == nil || math.IsNaN(*chOutline.TensionTarget) ||
			math.IsInf(*chOutline.TensionTarget, 0) || *chOutline.TensionTarget < 0 || *chOutline.TensionTarget > 10 {
			return fmt.Errorf("chapter outline %d has invalid tension_target", chOutline.ChapterNum)
		}
		writeRows = append(writeRows, []interface{}{
			uuid.New().String(), projectID, "chapter", chOutline.ChapterNum, title, contentJSON,
			*chOutline.TensionTarget,
		})
	}

	if err := executeBulkValues(ctx, tx,
		`INSERT INTO outlines (id,project_id,level,order_num,title,content,tension_target,created_at,updated_at)`,
		writeRows, `,NOW(),NOW()`,
		`ON CONFLICT (project_id,level,order_num)
		 WHERE source_ref_id IS NULL AND parent_id IS NULL DO UPDATE SET
		 title=EXCLUDED.title, content=EXCLUDED.content,
		 tension_target=EXCLUDED.tension_target, updated_at=NOW()`,
	); err != nil {
		return fmt.Errorf("store chapter outlines: %w", err)
	}
	if startChapter > 0 && !preserveSuffix {
		if _, err := tx.Exec(ctx,
			`DELETE FROM outlines
			 WHERE project_id=$1 AND level='chapter' AND source_ref_id IS NULL
			   AND order_num>$2 AND order_num<=$3`,
			projectID, endChapterNum, volume.ChapterEnd,
		); err != nil {
			return fmt.Errorf("clear stale regenerated outline suffix: %w", err)
		}
	}
	if err := invalidateNarrativeAndQualityReviewsFromChapter(
		ctx, tx, projectID, nextChapterNum,
	); err != nil {
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}

	totalGeneratedNow := len(existingOutlinesMap) + len(parsed.ChapterOutlines)
	for _, chOutline := range parsed.ChapterOutlines {
		if _, existed := existingOutlinesMap[chOutline.ChapterNum]; existed {
			totalGeneratedNow--
		}
	}
	remainingChapters := totalChapters - totalGeneratedNow
	logger.Info("chapter outlines generated successfully",
		zap.Int("generated_this_batch", len(parsed.ChapterOutlines)),
		zap.Int("total_generated_in_volume", totalGeneratedNow),
		zap.Int("remaining_in_volume", remainingChapters),
		zap.Int("chapter_range_start", nextChapterNum),
		zap.Int("chapter_range_end", endChapterNum))

	if startChapter == 0 && bp.PlanMode == "" {
		s.autoAssignForeshadowingTimings(ctx, projectID, logger)
	}

	return nil
}

func chapterOutlineJSONErrorContext(content string, err error) string {
	var syntaxErr *json.SyntaxError
	if !errors.As(err, &syntaxErr) {
		return ""
	}
	return blueprintJSONErrorContext(content, syntaxErr.Offset)
}

func normalizeChapterOutlineTitle(title string) string {
	return strings.ToLower(strings.Join(strings.Fields(strings.TrimSpace(title)), ""))
}

func firstMissingChapterInRange(start, end int, sortedExisting []int) int {
	candidate := start
	for _, chapterNum := range sortedExisting {
		if chapterNum < candidate {
			continue
		}
		if chapterNum > candidate || candidate > end {
			break
		}
		candidate++
	}
	return candidate
}

// capAutomaticChapterOutlineEnd keeps a resumable fill batch from crossing an
// already-written outline after a gap. Explicit regeneration may replace a
// suffix, but automatic continuation must leave existing chapter plans intact.
func capAutomaticChapterOutlineEnd(start, proposedEnd int, sortedExisting []int) int {
	for _, chapterNum := range sortedExisting {
		if chapterNum > start && chapterNum <= proposedEnd {
			return chapterNum - 1
		}
	}
	return proposedEnd
}
