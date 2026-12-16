package services

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/novelbuilder/backend/internal/gateway"
)

func (s *BlueprintService) reduceBlueprintContextMaps(ctx context.Context, projectID string, mapped []string) (string, error) {
	// Mapping has already used high reasoning per evidence block. A second LLM
	// reduce proved counterproductive on the real MiMo relay (reasoning-only
	// streams lasting tens of minutes). Build a bounded, ordered evidence packet
	// deterministically and let the five semantic architecture stages perform
	// the actual high-reasoning synthesis.
	if len(mapped) > 1 {
		return prioritizedBlueprintEvidencePacket(mapped, blueprintHierarchyReduceRunes), nil
	}
	current := append([]string(nil), mapped...)
	for round := 0; round < 6; round++ {
		rawItems := make([]json.RawMessage, 0, len(current))
		allValid := true
		for _, item := range current {
			if !json.Valid([]byte(item)) {
				allValid = false
				break
			}
			rawItems = append(rawItems, json.RawMessage(item))
		}
		if encoded, err := json.Marshal(rawItems); allValid && err == nil && utf8.RuneCount(encoded) <= blueprintHierarchyReduceRunes {
			return string(encoded), nil
		}
		groups := groupBlueprintStringsByRunes(current, blueprintHierarchyReduceRunes)
		next := make([]string, 0, len(groups))
		for i, group := range groups {
			prompt := fmt.Sprintf(`你是长篇小说证据归并审校员。完整归并第 %d/%d 组映射结果，并优先交付可解析结果。
只返回 JSON，保留可追溯的具名事实、硬约束、人物末状态、因果锚点、风格技法、未决伏笔与冲突证据。
去除字面重复，但不得用“等”、“若干”丢失实体，不得把不确定项擅自改成定论。

待归并结果：
%s`, i+1, len(groups), group)
			reduced, err := s.callBlueprintHierarchyJSON(ctx, projectID, "blueprint_context_reduce", prompt, 8_192)
			if err != nil {
				// Preserve the evidence rather than failing the durable run when a
				// provider returns reasoning-only output. The high-depth call has
				// still been attempted; this bounded deterministic envelope keeps
				// every named fact available to later architecture stages.
				reduced = fmt.Sprintf(`{"fallback_evidence":%q,"reduction_error":%q}`,
					prioritizeBlueprintEvidenceText(group, blueprintHierarchyReduceRunes), err.Error())
			}
			next = append(next, reduced)
		}
		if len(next) >= len(current) && totalBlueprintRunes(next) >= totalBlueprintRunes(current) {
			return "", fmt.Errorf("blueprint context reduction did not converge")
		}
		current = next
	}
	return "", fmt.Errorf("blueprint context reduction exceeded maximum rounds")
}

func groupBlueprintStringsByRunes(items []string, maxRunes int) []string {
	if maxRunes <= 0 {
		maxRunes = blueprintHierarchyReduceRunes
	}
	groups := make([]string, 0)
	var sb strings.Builder
	for _, item := range items {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		itemRunes := utf8.RuneCountInString(item)
		if sb.Len() > 0 && utf8.RuneCountInString(sb.String())+itemRunes+2 > maxRunes {
			groups = append(groups, sb.String())
			sb.Reset()
		}
		if itemRunes > maxRunes {
			parts := splitIntoChunks(item, maxRunes)
			for _, part := range parts {
				if sb.Len() > 0 {
					groups = append(groups, sb.String())
					sb.Reset()
				}
				groups = append(groups, part)
			}
			continue
		}
		if sb.Len() > 0 {
			sb.WriteString("\n\n")
		}
		sb.WriteString(item)
	}
	if sb.Len() > 0 {
		groups = append(groups, sb.String())
	}
	if len(groups) == 0 {
		return []string{"{}"}
	}
	return groups
}

func totalBlueprintRunes(items []string) int {
	total := 0
	for _, item := range items {
		total += utf8.RuneCountInString(item)
	}
	return total
}

func (s *BlueprintService) callBlueprintHierarchyJSON(ctx context.Context, projectID, task, prompt string, maxTokens int, requestedEffort ...string) (string, error) {
	return s.callBlueprintHierarchyJSONAttempts(
		ctx, projectID, task, prompt, maxTokens, 2, requestedEffort...,
	)
}

func (s *BlueprintService) callBlueprintHierarchyJSONAttempts(
	ctx context.Context,
	projectID, task, prompt string,
	maxTokens, attempts int,
	requestedEffort ...string,
) (string, error) {
	requestCtx := gateway.WithoutSession(ctx)
	if attempts < 1 {
		attempts = 1
	}
	if attempts > 2 {
		attempts = 2
	}
	diagnostics := make([]string, 0, attempts)
	reasoningEffort := "high"
	if len(requestedEffort) > 0 {
		switch requestedEffort[0] {
		case "low", "medium", "high":
			reasoningEffort = requestedEffort[0]
		}
	}
	for attempt := 0; attempt < attempts; attempt++ {
		message := prompt + blueprintHierarchyTransportContract(task)
		if attempt > 0 {
			message += blueprintHierarchyRetryInstruction(task)
		}
		resp, err := s.ai.Chat(requestCtx, gateway.ChatRequest{
			Task:            task,
			ProjectID:       projectID,
			AgentType:       "planner",
			MaxTokens:       maxTokens,
			Temperature:     0.2,
			ReasoningEffort: reasoningEffort,
			Messages:        []gateway.ChatMessage{{Role: "user", Content: message}},
		})
		if err != nil {
			if attempt == attempts-1 {
				return "", err
			}
			continue
		}
		content := extractBlueprintJSON(resp.Content)
		var object map[string]interface{}
		for _, candidate := range []string{content, repairBlueprintJSONSyntax(content)} {
			if json.Unmarshal([]byte(candidate), &object) == nil && object != nil {
				return normalizeBlueprintTransportAliases(task, candidate), nil
			}
		}
		// NBMD/1 commits independent flat records, so a truncated stream keeps
		// every record completed before its partial tail. Convert it to the same
		// JSON object contract without lowering reasoning effort.
		if flat := extractBlueprintNBMD(resp.Content); flat != "" &&
			json.Unmarshal([]byte(flat), &object) == nil && object != nil {
			return normalizeBlueprintTransportAliases(task, flat), nil
		}
		if isCanonicalBlueprintNBMD(resp.Content) {
			// A MiMo stream can end after all requested records have been
			// explicitly committed but before the final END marker arrives. Keep
			// only that safe committed prefix; callers still run stage-specific
			// validators before persisting it.
			if flat := extractCanonicalBlueprintNBMDCommittedPrefix(resp.Content); flat != "" &&
				json.Unmarshal([]byte(flat), &object) == nil && object != nil {
				return normalizeBlueprintTransportAliases(task, flat), nil
			}
			// Do not reinterpret a malformed canonical stream as legacy YAML; that
			// would silently discard diagnostic and priority guarantees.
			diagnostics = append(diagnostics, fmt.Sprintf(
				"attempt=%d chars=%d json_prefix=%t canonical_nbmd=true",
				attempt+1, utf8.RuneCountInString(resp.Content),
				strings.HasPrefix(strings.TrimSpace(resp.Content), "{"),
			))
			continue
		}
		// Also accept the older indentation transport for compatibility.
		if flat := extractBlueprintFlatMarkdown(resp.Content); flat != "" &&
			json.Unmarshal([]byte(flat), &object) == nil && object != nil {
			return normalizeBlueprintTransportAliases(task, flat), nil
		}
		diagnostics = append(diagnostics, fmt.Sprintf(
			"attempt=%d chars=%d json_prefix=%t canonical_nbmd=%t",
			attempt+1, utf8.RuneCountInString(resp.Content),
			strings.HasPrefix(strings.TrimSpace(resp.Content), "{"),
			isCanonicalBlueprintNBMD(resp.Content),
		))
	}
	return "", fmt.Errorf("model did not return a complete JSON object or blueprint line payload (%s)", strings.Join(diagnostics, "; "))
}

func blueprintHierarchyTransportContract(task string) string {
	switch strings.ToLower(strings.TrimSpace(task)) {
	case "blueprint_context_map", "blueprint_context_reduce":
		return "\n\n只输出提示词指定字段的一个合法 JSON 对象；不要输出 Markdown、NBMD、解释、标题或代码块。"
	case "blueprint_architecture_timeline":
		return "\n\n只输出一个合法 JSON 对象，唯一顶层字段必须是 volume_arcs；不得输出 Markdown、NBMD、解释、标题或代码块。字符串内的引号必须正确转义。"
	default:
		return blueprintFlatMarkdownTransportContract
	}
}

func blueprintHierarchyRetryInstruction(task string) string {
	switch strings.ToLower(strings.TrimSpace(task)) {
	case "blueprint_context_map", "blueprint_context_reduce":
		return "\n\n上一次输出不是可解析的 JSON。请从头重新输出一个完整 JSON 对象，不得添加解释、Markdown 或合同之外的字段。"
	case "blueprint_architecture_timeline":
		return "\n\n上一次单卷对象不可解析。请从头输出完整 JSON，只含 volume_arcs；必须闭合全部字符串、数组和对象，不得输出 NBMD 或解释。"
	default:
		return "\n\n上一次输出不是可解析的 JSON 或完整蓝图行格式。请从头重新完整输出；NBMD 必须有 END、每条有优先级且按降序排列，不得添加合同之外的说明文字。"
	}
}

// normalizeBlueprintTransportAliases keeps the one flat wire protocol usable
// by stages whose business JSON names differ.  In particular, architecture
// records use FORESHADOWING -> foreshadowing_ledger while the persisted final
// payload uses foreshadowings; volume batch prompts use volumes while the
// compact VOLUME_ARC record maps naturally to volume_arcs.
func normalizeBlueprintTransportAliases(task, content string) string {
	var object map[string]json.RawMessage
	if json.Unmarshal([]byte(content), &object) != nil || object == nil {
		return content
	}
	changed := false
	if task == "blueprint_hierarchy_synthesis" {
		if _, exists := object["foreshadowings"]; !exists {
			if value, ok := object["foreshadowing_ledger"]; ok {
				object["foreshadowings"] = value
				changed = true
			}
		}
	}
	if task == "blueprint_volume_batch_generation" || task == "blueprint_volume_reduce" {
		if _, exists := object["volumes"]; !exists {
			if value, ok := object["volume_arcs"]; ok {
				object["volumes"] = value
				changed = true
			}
		}
	}
	if !changed {
		return content
	}
	encoded, err := json.Marshal(object)
	if err != nil {
		return content
	}
	return string(encoded)
}

func validBlueprintVolumeBatchPrefix(items []string, expected [][]map[string]int) int {
	limit := min(len(items), len(expected))
	for i := 0; i < limit; i++ {
		if err := validateBlueprintVolumeBatch(items[i], expected[i]); err != nil {
			return i
		}
	}
	return limit
}

func validateBlueprintVolumeBatch(content string, expected []map[string]int) error {
	var envelope struct {
		Volumes []struct {
			VolumeNum    int             `json:"volume_num"`
			Title        string          `json:"title"`
			ChapterStart int             `json:"chapter_start"`
			ChapterEnd   int             `json:"chapter_end"`
			OpeningState string          `json:"opening_state"`
			CorePromise  string          `json:"core_promise"`
			Climax       string          `json:"climax"`
			EndState     string          `json:"end_state"`
			Handoff      string          `json:"continuity_handoff"`
			HandoffAlt   string          `json:"handoff_to_next"`
			Turning      json.RawMessage `json:"major_turning_points"`
			Progression  json.RawMessage `json:"character_progressions"`
			Foreshadow   json.RawMessage `json:"foreshadowing_actions"`
		} `json:"volumes"`
	}
	if err := json.Unmarshal([]byte(content), &envelope); err != nil {
		return fmt.Errorf("invalid volume batch JSON: %w", err)
	}
	if len(envelope.Volumes) != len(expected) {
		return fmt.Errorf("volume batch has %d volumes, want %d", len(envelope.Volumes), len(expected))
	}
	seen := make(map[int]bool, len(expected))
	for i, volume := range envelope.Volumes {
		wantNum := expected[i]["volume_num"]
		wantStart := expected[i]["chapter_start"]
		wantEnd := expected[i]["chapter_end"]
		if volume.VolumeNum != wantNum || seen[volume.VolumeNum] {
			return fmt.Errorf("volume batch item %d has volume_num=%d, want unique %d", i, volume.VolumeNum, wantNum)
		}
		if volume.ChapterStart != wantStart || volume.ChapterEnd != wantEnd {
			return fmt.Errorf("volume %d range %d-%d, want %d-%d", volume.VolumeNum, volume.ChapterStart, volume.ChapterEnd, wantStart, wantEnd)
		}
		for name, value := range map[string]string{
			"title": volume.Title, "opening_state": volume.OpeningState,
			"core_promise": volume.CorePromise, "climax": volume.Climax,
			"end_state": volume.EndState,
		} {
			if strings.TrimSpace(value) == "" {
				return fmt.Errorf("volume %d missing %s", volume.VolumeNum, name)
			}
		}
		if strings.TrimSpace(volume.Handoff) == "" && strings.TrimSpace(volume.HandoffAlt) == "" {
			return fmt.Errorf("volume %d missing continuity handoff", volume.VolumeNum)
		}
		for name, raw := range map[string]json.RawMessage{
			"major_turning_points": volume.Turning, "character_progressions": volume.Progression,
			"foreshadowing_actions": volume.Foreshadow,
		} {
			if len(raw) == 0 || string(raw) == "null" {
				return fmt.Errorf("volume %d missing %s", volume.VolumeNum, name)
			}
		}
		seen[volume.VolumeNum] = true
	}
	return nil
}

const blueprintFlatMarkdownTransportContract = `

传输格式补充合同（覆盖上文“只返回 JSON”的格式限制，不改变字段合同）：
- 允许直接返回 JSON；内容较长时优先使用更省 token、可断点恢复的 NBMD/1 平面记录格式。
- 第一行 # NBMD/1 blueprint。每条记录以 ## TYPE id 开始，以独占一行的 --- 提交；全部完成后写 <!-- NBMD END -->；未写 --- 的尾记录会被丢弃并重试。
- 记录字段每行写 - field value；数组字段重复同名行。字段名只用小写 ASCII、数字和下划线；禁止嵌套、括号、逗号和引号。世界设定对象拆成多条 WORLD 记录，以 section、key、value 三字段表达。
- TYPE 映射：ROOT 写顶层标量/数组；VOLUME_ARC 写 volume_arcs；VOLUME 写 volumes；CHARACTER 写 characters；FORESHADOWING 写 foreshadowing_ledger。
- 每条记录必须包含 - priority 0到100（100最高）或 - rank 正整数（1最高），并严格按重要性从高到低输出。
- TOP-K 顺序：人工硬约束/不可破坏规则 > 主因果脊柱 > 不可逆人物与世界状态 > 高优先级伏笔及其依赖 > 可选细节。相同事实重试时沿用稳定 TYPE/id；同义事实不得换 id 重复输出。
- 字段名必须与上文 JSON 合同完全相同；数字、true、false 保持原类型；不写说明、代码围栏或尾注。
- 示例：
# NBMD/1 blueprint
## VOLUME 1
- priority 80
- volume_num 1
- title 雾港
- chapter_start 1
- chapter_end 80
- major_turning_points 发现旧录音
- major_turning_points 主角被迫公开身份
---
<!-- NBMD END -->
`

func plannedBlueprintVolumeRanges(volumeCount, firstChapter, lastChapter int) ([]map[string]int, error) {
	if volumeCount <= 0 {
		return nil, fmt.Errorf("volume count must be positive")
	}
	volumes := make([]generatedVolume, volumeCount)
	if err := normalizeVolumeChapterRanges(volumes, firstChapter, lastChapter); err != nil {
		return nil, fmt.Errorf("plan hierarchical volume ranges: %w", err)
	}
	ranges := make([]map[string]int, 0, volumeCount)
	for i, volume := range volumes {
		ranges = append(ranges, map[string]int{
			"volume_num":    i + 1,
			"chapter_start": volume.ChapterStart,
			"chapter_end":   volume.ChapterEnd,
		})
	}
	return ranges, nil
}

func plannedBlueprintVolumeRangesFromArchitecture(architecture string, volumeCount, firstChapter, lastChapter int) ([]map[string]int, error) {
	var envelope struct {
		VolumeArcs []struct {
			VolumeNum    int `json:"volume_num"`
			ChapterStart int `json:"chapter_start"`
			ChapterEnd   int `json:"chapter_end"`
		} `json:"volume_arcs"`
	}
	volumes := make([]generatedVolume, volumeCount)
	if json.Unmarshal([]byte(architecture), &envelope) == nil && len(envelope.VolumeArcs) == volumeCount {
		seen := make(map[int]bool, volumeCount)
		valid := true
		for _, arc := range envelope.VolumeArcs {
			if arc.VolumeNum < 1 || arc.VolumeNum > volumeCount || seen[arc.VolumeNum] {
				valid = false
				break
			}
			seen[arc.VolumeNum] = true
			volumes[arc.VolumeNum-1].ChapterStart = arc.ChapterStart
			volumes[arc.VolumeNum-1].ChapterEnd = arc.ChapterEnd
		}
		if !valid {
			volumes = make([]generatedVolume, volumeCount)
		}
	}
	if err := normalizeVolumeChapterRanges(volumes, firstChapter, lastChapter); err != nil {
		return nil, fmt.Errorf("plan hierarchical volume ranges from architecture: %w", err)
	}
	ranges := make([]map[string]int, 0, volumeCount)
	for i, volume := range volumes {
		ranges = append(ranges, map[string]int{
			"volume_num":    i + 1,
			"chapter_start": volume.ChapterStart,
			"chapter_end":   volume.ChapterEnd,
		})
	}
	return ranges, nil
}

func batchBlueprintVolumeRanges(ranges []map[string]int, batchSize int) [][]map[string]int {
	if batchSize <= 0 {
		batchSize = blueprintHierarchyVolumeBatchSize
	}
	batches := make([][]map[string]int, 0, (len(ranges)+batchSize-1)/batchSize)
	for start := 0; start < len(ranges); start += batchSize {
		end := start + batchSize
		if end > len(ranges) {
			end = len(ranges)
		}
		batches = append(batches, ranges[start:end])
	}
	return batches
}
