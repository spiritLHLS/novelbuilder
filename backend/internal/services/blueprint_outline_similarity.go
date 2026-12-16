package services

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"unicode"
)

const (
	minEventsPerChapter                 = 2
	minimumOutlineDuplicateRunes        = 24
	minimumOutlineSharedRunes           = 18
	minimumOutlineDuplicateNgramOverlap = 0.25
	directOutlineDuplicateNgramOverlap  = 0.60
	chapterOutlineEventWindowSize       = 4
	chapterOutlineEventContextRadius    = chapterOutlineEventWindowSize - 1
)

type chapterOutlineEventEvidence struct {
	ChapterNum int
	EventIndex int
	Text       string
	Generated  bool
}

func (s *BlueprintService) loadPreservedOutlineSuffixPrompt(
	ctx context.Context,
	projectID string,
	startChapter, volumeEnd int,
) (string, error) {
	if startChapter > volumeEnd {
		return "", nil
	}
	endChapter := min(volumeEnd, startChapter+2)
	rows, err := s.db.Query(ctx,
		`SELECT order_num,title,content FROM outlines
		 WHERE project_id=$1 AND level='chapter' AND source_ref_id IS NULL
		   AND order_num BETWEEN $2 AND $3
		 ORDER BY order_num`,
		projectID, startChapter, endChapter,
	)
	if err != nil {
		return "", fmt.Errorf("load preserved outline suffix: %w", err)
	}
	defer rows.Close()

	var builder strings.Builder
	builder.WriteString("\n---\n## 【不可重写的后续章节细纲】\n")
	builder.WriteString("以下后续细纲已经提交且本次不会修改。修复后的当前批次必须自然导向这些状态，不得抢先完成、否定或重复其中事件：\n\n")
	count := 0
	for rows.Next() {
		var chapterNum int
		var title string
		var content json.RawMessage
		if err := rows.Scan(&chapterNum, &title, rawJSONScanner{dst: &content}); err != nil {
			return "", fmt.Errorf("scan preserved outline suffix: %w", err)
		}
		var payload struct {
			Events []string `json:"events"`
		}
		if err := json.Unmarshal(content, &payload); err != nil {
			return "", fmt.Errorf("decode preserved chapter %d outline: %w", chapterNum, err)
		}
		builder.WriteString(fmt.Sprintf("**第%d章：%s**\n", chapterNum,
			CanonicalChapterOutlineTitle(title, chapterNum)))
		for _, event := range payload.Events {
			builder.WriteString("  - ")
			builder.WriteString(strings.TrimSpace(event))
			builder.WriteByte('\n')
		}
		builder.WriteByte('\n')
		count++
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("read preserved outline suffix: %w", err)
	}
	if count != endChapter-startChapter+1 {
		return "", fmt.Errorf("preserved outline suffix %d-%d is incomplete", startChapter, endChapter)
	}
	return builder.String(), nil
}

func (s *BlueprintService) loadAdjacentChapterOutlineEvents(
	ctx context.Context,
	projectID string,
	startChapter, endChapter int,
) ([]chapterOutlineEventEvidence, error) {
	previousStart := startChapter - chapterOutlineEventContextRadius
	if previousStart < 1 {
		previousStart = 1
	}
	nextEnd := endChapter + chapterOutlineEventContextRadius
	rows, err := s.db.Query(ctx,
		`SELECT order_num,content FROM outlines
		 WHERE project_id=$1 AND level='chapter' AND source_ref_id IS NULL
		   AND ((order_num BETWEEN $2 AND $3) OR (order_num BETWEEN $4 AND $5))
		 ORDER BY order_num`,
		projectID, previousStart, startChapter-1, endChapter+1, nextEnd,
	)
	if err != nil {
		return nil, fmt.Errorf("load adjacent chapter outline events: %w", err)
	}
	defer rows.Close()

	result := make([]chapterOutlineEventEvidence, 0, chapterOutlineEventWindowSize*maxEventsPerChapter*2)
	for rows.Next() {
		var chapterNum int
		var content json.RawMessage
		if err := rows.Scan(&chapterNum, rawJSONScanner{dst: &content}); err != nil {
			return nil, fmt.Errorf("scan adjacent chapter outline events: %w", err)
		}
		var payload struct {
			Events []string `json:"events"`
		}
		if err := json.Unmarshal(content, &payload); err != nil {
			return nil, fmt.Errorf("decode adjacent chapter %d outline events: %w", chapterNum, err)
		}
		for eventIndex, event := range payload.Events {
			result = append(result, chapterOutlineEventEvidence{
				ChapterNum: chapterNum,
				EventIndex: eventIndex + 1,
				Text:       event,
			})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read adjacent chapter outline events: %w", err)
	}
	return result, nil
}

func validateAdjacentChapterOutlineEvents(
	generated []generatedChapterOutline,
	neighbors []chapterOutlineEventEvidence,
) error {
	evidence := append([]chapterOutlineEventEvidence(nil), neighbors...)
	for _, outline := range generated {
		for eventIndex, event := range outline.Events {
			evidence = append(evidence, chapterOutlineEventEvidence{
				ChapterNum: outline.ChapterNum,
				EventIndex: eventIndex + 1,
				Text:       event,
				Generated:  true,
			})
		}
	}
	for left := 0; left < len(evidence); left++ {
		for right := left + 1; right < len(evidence); right++ {
			first, second := evidence[left], evidence[right]
			if !first.Generated && !second.Generated {
				continue
			}
			chapterDistance := first.ChapterNum - second.ChapterNum
			if chapterDistance < 0 {
				chapterDistance = -chapterDistance
			}
			if chapterDistance != 1 || !chapterOutlineEventsNearDuplicate(first.Text, second.Text) {
				continue
			}
			return fmt.Errorf(
				"chapter outline %d event %d repeats adjacent chapter %d event %d",
				second.ChapterNum, second.EventIndex, first.ChapterNum, first.EventIndex,
			)
		}
	}
	return validateChapterOutlineEventPrototypeVariety(evidence)
}

type chapterOutlineEventProfile struct {
	ChapterNum     int
	Generated      bool
	Investigation  bool
	EvidenceObject bool
	Anomalous      bool
	PrivateRecord  bool
	DramaticTurn   bool
}

// validateChapterOutlineEventPrototypeVariety catches a recurring failure mode
// that string similarity cannot see: a chain of new documents or relics,
// uncanny perception, then private note-taking without a consequential choice.
// It is deliberately conservative and only rejects a clear repeated loop.
func validateChapterOutlineEventPrototypeVariety(evidence []chapterOutlineEventEvidence) error {
	profiles := chapterOutlineEventProfiles(evidence)

	for _, profile := range profiles {
		if profile.Generated && profile.isPassiveInvestigativeDiscovery() && !profile.DramaticTurn {
			return fmt.Errorf(
				"chapter outline %d uses a passive investigative-discovery loop without a consequential choice, relationship change, conflict, or cost",
				profile.ChapterNum,
			)
		}
	}

	for start := 0; start+chapterOutlineEventWindowSize <= len(profiles); start++ {
		window := profiles[start : start+chapterOutlineEventWindowSize]
		if window[len(window)-1].ChapterNum-window[0].ChapterNum != chapterOutlineEventWindowSize-1 {
			continue
		}
		containsGenerated := false
		passiveLoops := 0
		dramaticTurns := 0
		for _, profile := range window {
			containsGenerated = containsGenerated || profile.Generated
			if profile.isPassiveInvestigativeDiscovery() {
				passiveLoops++
			}
			if profile.DramaticTurn {
				dramaticTurns++
			}
		}
		if containsGenerated && passiveLoops >= 3 && dramaticTurns <= 1 {
			return fmt.Errorf(
				"chapter outlines %d-%d repeat the investigative-discovery loop %d times without enough distinct dramatic turns",
				window[0].ChapterNum, window[len(window)-1].ChapterNum, passiveLoops,
			)
		}
	}
	return nil
}

func chapterOutlineEventProfiles(evidence []chapterOutlineEventEvidence) []*chapterOutlineEventProfile {
	profilesByChapter := make(map[int]*chapterOutlineEventProfile, len(evidence))
	for _, item := range evidence {
		profile := profilesByChapter[item.ChapterNum]
		if profile == nil {
			profile = &chapterOutlineEventProfile{ChapterNum: item.ChapterNum}
			profilesByChapter[item.ChapterNum] = profile
		}
		profile.Generated = profile.Generated || item.Generated
		classifyChapterOutlineEventProfile(profile, item.Text)
	}
	profiles := make([]*chapterOutlineEventProfile, 0, len(profilesByChapter))
	for _, profile := range profilesByChapter {
		profiles = append(profiles, profile)
	}
	sort.Slice(profiles, func(left, right int) bool {
		return profiles[left].ChapterNum < profiles[right].ChapterNum
	})
	return profiles
}

// chapterOutlineConsequenceConstraint turns recent repetitive investigation
// evidence into a concrete planner instruction. It is intentionally derived
// before the model call and repeated on queue retries: a retry without this
// feedback would otherwise pay the same provider cost for the same generic
// discovery outline.
func chapterOutlineConsequenceConstraint(
	startChapter, endChapter, attempt int,
	neighbors []chapterOutlineEventEvidence,
) string {
	if startChapter <= 0 || endChapter < startChapter {
		return ""
	}
	recentPassiveChapters := make([]int, 0, chapterOutlineEventContextRadius)
	for _, profile := range chapterOutlineEventProfiles(neighbors) {
		if profile.ChapterNum >= startChapter ||
			profile.ChapterNum < startChapter-chapterOutlineEventContextRadius ||
			!profile.isPassiveInvestigativeDiscovery() {
			continue
		}
		recentPassiveChapters = append(recentPassiveChapters, profile.ChapterNum)
	}
	if len(recentPassiveChapters) == 0 && attempt <= 1 {
		return ""
	}

	var builder strings.Builder
	builder.WriteString("\n---\n## 【紧邻剧情的强制转向】\n")
	if len(recentPassiveChapters) > 0 {
		builder.WriteString("紧邻前文第")
		for index, chapterNum := range recentPassiveChapters {
			if index > 0 {
				builder.WriteString("、")
			}
			builder.WriteString(fmt.Sprintf("%d", chapterNum))
		}
		builder.WriteString("章已经以文献、器物或异常感知推动过剧情。\n")
	}
	if attempt > 1 {
		builder.WriteString(fmt.Sprintf("这是同一细纲范围的第%d次受控请求；上一轮未通过服务器的重复剧情校验。\n", attempt))
	}
	builder.WriteString(fmt.Sprintf(
		"第%d章不得再把发现、翻阅、观察、触摸线索或暗自记录怀疑作为主要推进。首个事件必须是主角的主动行动，并让另一名已知人物、组织或外部规则作出可见回应；本批每一章都必须至少落到具体选择、关系站队、公开对峙、风险代价或实际行动之一，不能把全部后果压在同一章。线索可以保留为背景痕迹，但不能替代后果。\n",
		startChapter,
	))
	return builder.String()
}

func summarizeGeneratedChapterOutlineEvents(outlines []generatedChapterOutline, limit int) string {
	if limit <= 0 {
		return ""
	}
	var builder strings.Builder
	for _, outline := range outlines {
		if builder.Len() > 0 {
			builder.WriteString(" | ")
		}
		builder.WriteString(fmt.Sprintf("第%d章", outline.ChapterNum))
		for _, event := range outline.Events {
			event = strings.Join(strings.Fields(event), " ")
			if event == "" {
				continue
			}
			builder.WriteString("：")
			builder.WriteString(event)
		}
	}
	runes := []rune(builder.String())
	if len(runes) <= limit {
		return string(runes)
	}
	return string(runes[:limit]) + "..."
}

func (p *chapterOutlineEventProfile) isPassiveInvestigativeDiscovery() bool {
	return p != nil && p.Investigation && p.EvidenceObject && (p.Anomalous || p.PrivateRecord)
}

func classifyChapterOutlineEventProfile(profile *chapterOutlineEventProfile, event string) {
	if profile == nil {
		return
	}
	event = strings.ToLower(strings.TrimSpace(event))
	if event == "" {
		return
	}
	profile.Investigation = profile.Investigation || containsOutlineEventMarker(event, outlineInvestigationMarkers)
	profile.EvidenceObject = profile.EvidenceObject || containsOutlineEventMarker(event, outlineEvidenceObjectMarkers)
	profile.Anomalous = profile.Anomalous || containsOutlineEventMarker(event, outlineAnomalyMarkers)
	profile.PrivateRecord = profile.PrivateRecord || containsOutlineEventMarker(event, outlinePrivateRecordMarkers)
	profile.DramaticTurn = profile.DramaticTurn || containsOutlineEventMarker(event, outlineDramaticTurnMarkers)
}

func containsOutlineEventMarker(event string, markers []string) bool {
	for _, marker := range markers {
		if strings.Contains(event, marker) {
			return true
		}
	}
	return false
}

var outlineInvestigationMarkers = []string{
	"发现", "找到", "察觉", "注意到", "目睹", "翻出", "翻阅", "查阅", "调查", "追查", "搜寻", "检视", "观察", "触摸", "触及", "整理", "清理", "对照", "描摹",
	"discover", "find", "notice", "spot", "uncover", "inspect", "search", "investigate", "examine", "read", "touch", "trace",
	"発見", "見つけ", "気づ", "調べ", "探", "観察", "触れ", "読み", "写し",
}

var outlineEvidenceObjectMarkers = []string{
	"编年史", "手抄本", "符文", "石碑", "碑文", "卷宗", "档案", "古籍", "书页", "残页", "手稿", "信笺", "乐谱", "图纸", "地图", "遗物", "印记", "铭文", "典籍", "证词", "笔记", "暗格",
	"manuscript", "chronicle", "rune", "inscription", "tablet", "archive", "document", "letter", "score", "ledger", "relic", "map", "note", "record",
	"写本", "碑文", "符文", "古文書", "書簡", "楽譜", "記録", "遺物", "地図",
}

var outlineAnomalyMarkers = []string{
	"幻觉", "幻象", "晕影", "迷离", "异样", "异常", "奇异", "古语", "涂改", "抹除", "浮现", "显现", "闪现", "异响", "幻听", "眩晕", "失真", "斑印", "斑点",
	"hallucination", "vision", "uncanny", "anomal", "strange", "blur", "erased", "altered", "glow", "appeared", "whisper", "distort",
	"幻覚", "幻影", "異常", "奇妙", "古語", "改竄", "消え", "浮か", "歪",
}

var outlinePrivateRecordMarkers = []string{
	"记录", "归档", "抄录", "描摹", "暗自", "私下", "收起", "藏起", "隐瞒", "思索", "怀疑", "压下",
	"record", "archive", "copy", "note", "privately", "secret", "hide", "conceal", "suspect",
	"記録", "書き留め", "写し", "密か", "隠", "疑",
}

var outlineDramaticTurnMarkers = []string{
	"决定", "选择", "拒绝", "答应", "承诺", "交换", "交给", "交出", "公开", "揭露", "对峙", "质问", "质疑", "质询", "争执", "冲突", "威胁", "阻拦", "阻止", "追捕", "受伤", "牺牲", "代价", "失去", "暴露", "背叛", "结盟", "联盟", "决裂", "裂痕", "和解", "求助", "协助", "联手", "反击", "逃离", "撤离", "潜入", "前往", "离开", "被迫", "限期", "封锁", "惩罚",
	"decide", "choose", "refuse", "accept", "promise", "exchange", "hand over", "reveal", "confront", "question", "argue", "conflict", "threat", "block", "pursue", "injur", "sacrifice", "cost", "lose", "expose", "betray", "alliance", "split", "reconcile", "ask for help", "join forces", "fight back", "escape", "infiltrate", "leave", "forced", "deadline", "seal off", "punish",
	"決め", "選", "拒", "約束", "引き換え", "渡", "暴", "対峙", "問い詰め", "衝突", "脅", "追", "傷", "犠牲", "代償", "失", "裏切", "同盟", "決裂", "和解", "助け", "反撃", "逃", "潜入", "出発", "強いら", "期限", "封鎖", "罰",
}

func chapterOutlineEventsNearDuplicate(first, second string) bool {
	first = normalizeChapterOutlineEvent(first)
	second = normalizeChapterOutlineEvent(second)
	firstRunes := []rune(first)
	secondRunes := []rune(second)
	if len(firstRunes) < minimumOutlineDuplicateRunes || len(secondRunes) < minimumOutlineDuplicateRunes {
		return false
	}
	if first == second {
		return true
	}
	overlap := proseNgramOverlap(first, second, 4)
	if overlap >= directOutlineDuplicateNgramOverlap {
		return true
	}
	return overlap >= minimumOutlineDuplicateNgramOverlap &&
		hasCommonOutlineRuneRun(firstRunes, secondRunes, minimumOutlineSharedRunes)
}

func normalizeChapterOutlineEvent(value string) string {
	runes := make([]rune, 0, len([]rune(value)))
	for _, r := range value {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			runes = append(runes, unicode.ToLower(r))
		}
	}
	return string(runes)
}

func hasCommonOutlineRuneRun(first, second []rune, minimum int) bool {
	if minimum <= 0 {
		return true
	}
	if len(first) < minimum || len(second) < minimum {
		return false
	}
	previous := make([]int, len(second)+1)
	for firstIndex := 1; firstIndex <= len(first); firstIndex++ {
		current := make([]int, len(second)+1)
		for secondIndex := 1; secondIndex <= len(second); secondIndex++ {
			if first[firstIndex-1] != second[secondIndex-1] {
				continue
			}
			current[secondIndex] = previous[secondIndex-1] + 1
			if current[secondIndex] >= minimum {
				return true
			}
		}
		previous = current
	}
	return false
}
