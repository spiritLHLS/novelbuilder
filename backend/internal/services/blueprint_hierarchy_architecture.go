package services

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/novelbuilder/backend/internal/gateway"
	"go.uber.org/zap"
)

func (s *BlueprintService) generateBlueprintArchitectureParts(
	ctx context.Context,
	req blueprintHierarchyRequest,
	contract string,
	checkpoint blueprintHierarchyCheckpoint,
	logger *zap.Logger,
) (blueprintHierarchyCheckpoint, error) {
	microstages := blueprintArchitectureMicrostages(req)
	if len(checkpoint.ArchitectureParts) > len(microstages) {
		checkpoint.ArchitectureParts = checkpoint.ArchitectureParts[:len(microstages)]
	}
	for i := 0; i < len(checkpoint.ArchitectureParts) && i < len(microstages); i++ {
		checkpoint.ArchitectureParts[i] = normalizeBlueprintArchitectureMicrostagePayload(microstages[i], checkpoint.ArchitectureParts[i])
		checkpoint.ArchitectureParts[i] = normalizeBlueprintCharacterBatchDuplicates(
			microstages[i], checkpoint.ArchitectureParts[i], checkpoint.ArchitectureParts[:i],
		)
		var err error
		checkpoint.ArchitectureParts[i], err = normalizeBlueprintVolumeArcRangesDeterministically(
			microstages[i], checkpoint.ArchitectureParts[i], req,
		)
		if err != nil {
			return checkpoint, fmt.Errorf("normalize checkpoint volume range %s: %w", microstages[i].Name, err)
		}
		checkpoint.ArchitectureParts[i], err = normalizeBlueprintContinuityMicrostage(
			microstages[i], checkpoint.ArchitectureParts[i], req, checkpoint.ArchitectureParts[:i],
		)
		if err != nil {
			return checkpoint, fmt.Errorf("normalize checkpoint continuity %s: %w", microstages[i].Name, err)
		}
	}
	// Checkpoint length is not proof of semantic validity.  A provider can
	// return an object containing the target with an empty value, and older
	// workers may have accepted extra fields.  Truncate at the first such part
	// so a retry can regenerate it instead of being permanently stuck.
	validParts := validBlueprintArchitecturePrefixForRequest(checkpoint.ArchitectureParts, microstages, req)
	if validParts < len(checkpoint.ArchitectureParts) {
		checkpoint.ArchitectureParts = checkpoint.ArchitectureParts[:validParts]
		if err := s.saveBlueprintHierarchyCheckpoint(ctx, req, "architecture_prefix_repaired", checkpoint); err != nil {
			return checkpoint, err
		}
	}
	logger.Info("blueprint hierarchy: generating atomic architecture microstages",
		zap.Int("parts", len(microstages)),
		zap.Int("resuming_from", len(checkpoint.ArchitectureParts)))
	for i := len(checkpoint.ArchitectureParts); i < len(microstages); i++ {
		if err := ctx.Err(); err != nil {
			return checkpoint, err
		}
		stage := microstages[i]
		partial, err := mergeBlueprintArchitectureParts(checkpoint.ArchitectureParts)
		if err != nil {
			return checkpoint, fmt.Errorf("merge architecture prefix before %s: %w", stage.Name, err)
		}
		prompt := buildBlueprintArchitectureMicrostagePrompt(stage, req, contract, checkpoint.ContextDigest, partial)
		result := ""
		if stage.Target == "characters" && blueprintCanonicalCharactersCovered(checkpoint.ArchitectureParts) {
			result = `{"characters":[]}`
			logger.Info("blueprint hierarchy: skipped covered canonical character batch",
				zap.String("stage", stage.Name))
		} else if stage.Target == "global_timeline" {
			result, err = deriveBlueprintGlobalTimelineFromCommittedArcs(req, checkpoint.ArchitectureParts)
			if err == nil {
				logger.Info("blueprint hierarchy: derived global timeline from committed volume arcs",
					zap.Int("volumes", req.VolumeCount))
			}
		} else if stage.Target == "payoff_distribution_checks" {
			result, err = deriveBlueprintPayoffDistributionChecks(req, checkpoint.ArchitectureParts)
			if err == nil {
				logger.Info("blueprint hierarchy: derived payoff distribution checks from committed foreshadowings")
			}
		} else {
			completionBudget := blueprintArchitectureMicrostageCompletionBudget(stage, false)
			result, err = s.callBlueprintArchitectureMicrostage(ctx, req, stage, prompt, completionBudget)
		}
		if err == nil {
			result = isolateBlueprintArchitectureMicrostageTarget(stage, result)
			result = normalizeBlueprintArchitectureMicrostagePayload(stage, result)
			result = normalizeBlueprintCharacterBatchDuplicates(
				stage, result, checkpoint.ArchitectureParts,
			)
			result, err = normalizeBlueprintVolumeArcMicrostageRanges(
				stage, result, req, checkpoint.ArchitectureParts,
			)
			if err == nil {
				result, err = normalizeBlueprintVolumeArcRangesDeterministically(stage, result, req)
			}
			if err == nil {
				result, err = normalizeBlueprintContinuityMicrostage(
					stage, result, req, checkpoint.ArchitectureParts,
				)
			}
			if err == nil {
				err = validateBlueprintArchitectureMicrostageForRequest(stage, result, req)
			}
			if err == nil {
				_, err = validateBlueprintArchitecturePrefixContent(
					append(append([]string(nil), checkpoint.ArchitectureParts...), result),
					microstages, req,
				)
			}
		}
		if err != nil && stage.Target != "global_timeline" && stage.Target != "payoff_distribution_checks" {
			retryBudget := blueprintArchitectureMicrostageCompletionBudget(stage, true)
			retryPrompt := prompt
			if isBlueprintRootJSONMicrostage(stage) {
				retryPrompt += fmt.Sprintf(`

上一次未满足 %s 微阶段合同：%v。
完整重做这一个认知目标；只输出严格 JSON 对象并优先交付结果。`, stage.Name, err)
			} else {
				retryPrompt += fmt.Sprintf(`

上一次未满足 %s 微阶段合同：%v。
完整重做这一个认知目标；最多提交 %d 条 NBMD 记录，先提交最重要记录。`, stage.Name, err, stage.MaxRecords)
			}
			result, err = s.callBlueprintArchitectureMicrostage(ctx, req, stage, retryPrompt, retryBudget)
			if err == nil {
				result = isolateBlueprintArchitectureMicrostageTarget(stage, result)
				result = normalizeBlueprintArchitectureMicrostagePayload(stage, result)
				result = normalizeBlueprintCharacterBatchDuplicates(
					stage, result, checkpoint.ArchitectureParts,
				)
				result, err = normalizeBlueprintVolumeArcMicrostageRanges(
					stage, result, req, checkpoint.ArchitectureParts,
				)
				if err == nil {
					result, err = normalizeBlueprintVolumeArcRangesDeterministically(stage, result, req)
				}
				if err == nil {
					result, err = normalizeBlueprintContinuityMicrostage(
						stage, result, req, checkpoint.ArchitectureParts,
					)
				}
				if err == nil {
					err = validateBlueprintArchitectureMicrostageForRequest(stage, result, req)
				}
				if err == nil {
					_, err = validateBlueprintArchitecturePrefixContent(
						append(append([]string(nil), checkpoint.ArchitectureParts...), result),
						microstages, req,
					)
				}
			}
		}
		if err != nil {
			return checkpoint, fmt.Errorf("architecture part %s: %w", stage.Name, err)
		}
		checkpoint.ArchitectureParts = append(checkpoint.ArchitectureParts, result)
		if err := s.saveBlueprintHierarchyCheckpoint(ctx, req, "architecture_micro_"+stage.Name, checkpoint); err != nil {
			return checkpoint, err
		}
	}
	merged, err := mergeBlueprintArchitectureParts(checkpoint.ArchitectureParts)
	if err != nil {
		return checkpoint, err
	}
	if err := validateBlueprintArchitectureCompleteForRequest(merged, req); err != nil {
		return checkpoint, fmt.Errorf("atomic architecture incomplete: %w", err)
	}
	return checkpoint, nil
}

// The provider may suggest useful narrative capacity, but chapter boundaries
// are a cross-batch invariant. Reapply the same local weighted plan after each
// provider response so a gap in one batch can never reach prefix validation or
// the merged blueprint.
func normalizeBlueprintVolumeArcRangesDeterministically(
	stage blueprintArchitectureMicrostage, content string, req blueprintHierarchyRequest,
) (string, error) {
	if stage.Target != "volume_arcs" || req.FirstChapter <= 0 || req.LastChapter < req.FirstChapter || req.VolumeCount <= 0 {
		return content, nil
	}
	planned, err := plannedBlueprintVolumeRanges(req.VolumeCount, req.FirstChapter, req.LastChapter)
	if err != nil {
		return "", err
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal([]byte(content), &object); err != nil {
		return content, nil
	}
	var arcs []map[string]json.RawMessage
	if err := json.Unmarshal(object["volume_arcs"], &arcs); err != nil {
		return content, nil
	}
	for _, arc := range arcs {
		volumeNum, ok := blueprintRawInt(arc, "volume_num")
		if !ok || volumeNum < 1 || volumeNum > len(planned) {
			return content, nil
		}
		start, _ := json.Marshal(planned[volumeNum-1]["chapter_start"])
		end, _ := json.Marshal(planned[volumeNum-1]["chapter_end"])
		arc["chapter_start"] = start
		arc["chapter_end"] = end
	}
	encodedArcs, err := json.Marshal(arcs)
	if err != nil {
		return content, err
	}
	object["volume_arcs"] = encodedArcs
	encoded, err := json.Marshal(object)
	if err != nil {
		return content, err
	}
	return string(encoded), nil
}

func isBlueprintStorySpineMicrostage(stage blueprintArchitectureMicrostage) bool {
	return strings.HasPrefix(stage.Name, "core_story_spine_")
}

func isBlueprintRootJSONMicrostage(stage blueprintArchitectureMicrostage) bool {
	return stage.RecordType == "ROOT"
}

func normalizedBlueprintChapterBounds(req blueprintHierarchyRequest) (int, int) {
	first, last := req.FirstChapter, req.LastChapter
	if first <= 0 {
		first = 1
	}
	if last < first {
		last = first + max(1, req.VolumeCount)*12 - 1
	}
	return first, last
}

func blueprintArchitectureMicrostageCompletionBudget(stage blueprintArchitectureMicrostage, retry bool) int {
	// Atomic stages need enough room for their bounded records, not the profile's
	// full completion budget. A small budget makes the provider commit the JSON
	// or NBMD payload before the relay timeout while retries retain headroom.
	if isBlueprintRootJSONMicrostage(stage) {
		if stage.Target == "global_timeline" {
			if retry {
				return 8_192
			}
			return 4_096
		}
		if retry {
			return 4_096
		}
		return 2_048
	}
	if stage.Target == "volume_arcs" {
		// A real long-book arc can carry several dense state fields. Reserve 8K for
		// the first complete JSON object and 12K for the single contract retry; 4K
		// repeatedly ended after prose began but before the object was parseable.
		if retry {
			return 12_288
		}
		return 8_192
	}
	if retry {
		return 8_192
	}
	return 4_096
}

func (s *BlueprintService) callBlueprintArchitectureMicrostage(ctx context.Context, req blueprintHierarchyRequest, stage blueprintArchitectureMicrostage, prompt string, maxTokens int) (string, error) {
	if isBlueprintRootJSONMicrostage(stage) {
		return s.callBlueprintRootJSONMicrostage(ctx, req, stage, prompt, maxTokens)
	}
	return s.callBlueprintHierarchyJSONAttempts(
		ctx, req.ProjectID, stage.Task, prompt, maxTokens,
		1, blueprintArchitectureMicrostageReasoningEffort(stage),
	)
}

func blueprintArchitectureMicrostageReasoningEffort(stage blueprintArchitectureMicrostage) string {
	// Volume boundaries are normalized deterministically after the provider
	// supplies the narrative fields. MiMo high/medium repeatedly exhaust their
	// reasoning stream without committing these small transport objects, while
	// the eventual successful adaptive fallback is low. Keep high reasoning for
	// the cognitive timeline stage and lower only the batched volume transport.
	if stage.Target == "volume_arcs" && strings.HasPrefix(stage.Name, "timeline_volume_") {
		return "low"
	}
	return "high"
}

func (s *BlueprintService) callBlueprintRootJSONMicrostage(ctx context.Context, req blueprintHierarchyRequest, stage blueprintArchitectureMicrostage, prompt string, maxTokens int) (string, error) {
	requestCtx := gateway.WithoutSession(ctx)
	contract := blueprintRootJSONContract(stage, req)
	resp, err := s.ai.Chat(requestCtx, gateway.ChatRequest{
		Task:            stage.Task,
		ProjectID:       req.ProjectID,
		AgentType:       "planner",
		MaxTokens:       maxTokens,
		Temperature:     0.15,
		ReasoningEffort: "high",
		Messages:        []gateway.ChatMessage{{Role: "user", Content: prompt + contract}},
	})
	if err != nil {
		return "", err
	}
	for _, candidate := range []string{
		extractBlueprintJSON(resp.Content),
		repairBlueprintJSONSyntax(extractBlueprintJSON(resp.Content)),
		coerceBlueprintRootPlainText(stage, resp.Content),
	} {
		if strings.TrimSpace(candidate) == "" {
			continue
		}
		var object map[string]interface{}
		if json.Unmarshal([]byte(candidate), &object) == nil && object != nil {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("model did not return a complete JSON root microstage payload")
}

func blueprintRootJSONContract(stage blueprintArchitectureMicrostage, req blueprintHierarchyRequest) string {
	return fmt.Sprintf(`

输出格式（严格）：
只输出一个合法 JSON 对象，不要 Markdown，不要蓝图行协议，不要解释，不要标题，不要代码块。
对象必须且只能包含字段 %q，值必须满足：%s。
示例：
%s
`, stage.Target, blueprintRootJSONValueHint(stage, req.Language), blueprintRootJSONExample(stage, req))
}

// Providers sometimes wrap an otherwise valid atomic answer with redundant
// labels such as target/kind/content. The stage contract has exactly one
// authoritative field, so retain it and deterministically discard unrelated
// siblings before strict validation. This does not repair or invent a value.
func isolateBlueprintArchitectureMicrostageTarget(stage blueprintArchitectureMicrostage, content string) string {
	var object map[string]json.RawMessage
	if json.Unmarshal([]byte(content), &object) != nil {
		return content
	}
	value, exists := object[stage.Target]
	if !exists && isBlueprintRootStringTarget(stage.Target) {
		// MiMo occasionally follows the semantic instruction but wraps the
		// value as {"target":"<requested>","content":"..."}. Accept that
		// wrapper only when it explicitly names this exact stage; never infer a
		// value from an unrelated multi-field object.
		var declared string
		if raw := object["target"]; raw != nil {
			_ = json.Unmarshal(raw, &declared)
		}
		if declared == stage.Target {
			value, exists = object["content"]
		}
	}
	if !exists && isBlueprintRootStringTarget(stage.Target) {
		aliases := map[string][]string{
			"story_spine_origin":     {"origin", "inciting_incident", "trigger"},
			"story_spine_escalation": {"escalation", "turning_points", "rising_action"},
			"story_spine_midpoint":   {"midpoint", "irreversible_midpoint"},
			"story_spine_cost":       {"cost", "ending_cost", "climax_cost"},
			"story_spine_aftermath":  {"aftermath", "denouement", "new_state"},
		}
		for _, alias := range aliases[stage.Target] {
			if candidate, ok := object[alias]; ok {
				var text string
				if json.Unmarshal(candidate, &text) == nil && strings.TrimSpace(text) != "" {
					value, exists = candidate, true
					break
				}
			}
		}
	}
	if !exists {
		return content
	}
	isolated, err := json.Marshal(map[string]json.RawMessage{stage.Target: value})
	if err != nil {
		return content
	}
	return string(isolated)
}

func normalizeBlueprintArchitectureMicrostagePayload(stage blueprintArchitectureMicrostage, content string) string {
	content = isolateBlueprintArchitectureMicrostageTarget(stage, content)
	content = normalizeBlueprintStringEncodedArrayTarget(stage, content)
	if stage.Target != "foreshadowing_ledger" {
		return content
	}
	var object map[string]json.RawMessage
	if json.Unmarshal([]byte(content), &object) != nil {
		return content
	}
	value, exists := object[stage.Target]
	if !exists {
		return content
	}
	var items []map[string]json.RawMessage
	if json.Unmarshal(value, &items) != nil {
		return content
	}
	changed := false
	for _, item := range items {
		if jsonRawMessageHasValue(item["semantic_priority"]) {
			continue
		}
		if alias := item["priority"]; jsonRawMessageHasValue(alias) {
			item["semantic_priority"] = alias
			changed = true
		}
	}
	if !changed {
		return content
	}
	encodedItems, err := json.Marshal(items)
	if err != nil {
		return content
	}
	object[stage.Target] = encodedItems
	encoded, err := json.Marshal(object)
	if err != nil {
		return content
	}
	return string(encoded)
}

// Some OpenAI-compatible relays serialize a valid array a second time inside
// the target field. Decode only exact JSON arrays for array-valued stages; the
// normal strict stage validator still rejects prose, invalid records, and
// missing fields after this transport-only normalization.
func normalizeBlueprintStringEncodedArrayTarget(stage blueprintArchitectureMicrostage, content string) string {
	switch stage.Target {
	case "characters", "volume_arcs", "foreshadowing_ledger":
	default:
		return content
	}
	var object map[string]json.RawMessage
	if json.Unmarshal([]byte(content), &object) != nil {
		return content
	}
	raw, exists := object[stage.Target]
	if !exists {
		return content
	}
	var encoded string
	if json.Unmarshal(raw, &encoded) != nil {
		return content
	}
	encoded = strings.TrimSpace(encoded)
	var items []json.RawMessage
	if encoded == "" || json.Unmarshal([]byte(encoded), &items) != nil {
		return content
	}
	array, err := json.Marshal(items)
	if err != nil {
		return content
	}
	object[stage.Target] = array
	normalized, err := json.Marshal(object)
	if err != nil {
		return content
	}
	return string(normalized)
}

func normalizeBlueprintVolumeArcMicrostageRanges(
	stage blueprintArchitectureMicrostage,
	content string,
	req blueprintHierarchyRequest,
	prefix []string,
) (string, error) {
	if stage.Target != "volume_arcs" || req.FirstChapter <= 0 || req.LastChapter < req.FirstChapter || req.VolumeCount <= 0 {
		return content, nil
	}
	var object map[string]json.RawMessage
	if json.Unmarshal([]byte(content), &object) != nil {
		return content, nil
	}
	var arcs []map[string]json.RawMessage
	if json.Unmarshal(object["volume_arcs"], &arcs) != nil {
		return content, nil
	}
	wantCount := stage.VolumeEnd - stage.VolumeStart + 1
	if stage.VolumeStart <= 0 || wantCount <= 0 || len(arcs) != wantCount {
		return content, nil
	}
	for i, arc := range arcs {
		volumeNum, ok := blueprintRawInt(arc, "volume_num")
		if !ok || volumeNum != stage.VolumeStart+i {
			return content, nil
		}
	}

	first := req.FirstChapter
	if stage.VolumeStart > 1 {
		previousEnd, ok := lastBlueprintArchitectureVolumeEnd(prefix)
		if !ok {
			return content, nil
		}
		first = previousEnd + 1
	}
	last := req.LastChapter
	if stage.VolumeEnd < req.VolumeCount {
		planned, err := plannedBlueprintVolumeRanges(req.VolumeCount, req.FirstChapter, req.LastChapter)
		if err != nil {
			return "", fmt.Errorf("plan fallback range for volume batch %d-%d: %w", stage.VolumeStart, stage.VolumeEnd, err)
		}
		if stage.VolumeEnd > len(planned) {
			return "", fmt.Errorf("volume batch %d-%d exceeds %d planned volumes", stage.VolumeStart, stage.VolumeEnd, len(planned))
		}
		proposedEnd := planned[stage.VolumeEnd-1]["chapter_end"]
		if modelEnd, ok := blueprintRawInt(arcs[len(arcs)-1], "chapter_end"); ok {
			proposedEnd = modelEnd
		}
		minimumEnd := first + len(arcs) - 1
		totalChapters := req.LastChapter - req.FirstChapter + 1
		minimumFutureVolumeSize := max(1, totalChapters/(req.VolumeCount*4))
		maximumEnd := req.LastChapter - (req.VolumeCount-stage.VolumeEnd)*minimumFutureVolumeSize
		if maximumEnd < minimumEnd {
			return "", fmt.Errorf("cannot reserve non-empty ranges for volumes after %d", stage.VolumeEnd)
		}
		last = proposedEnd
		if last < minimumEnd {
			last = minimumEnd
		}
		if last > maximumEnd {
			last = maximumEnd
		}
	}

	volumes := make([]generatedVolume, len(arcs))
	for i, arc := range arcs {
		volumes[i].ChapterStart, _ = blueprintRawInt(arc, "chapter_start")
		volumes[i].ChapterEnd, _ = blueprintRawInt(arc, "chapter_end")
	}
	if err := normalizeVolumeChapterRanges(volumes, first, last); err != nil {
		return "", fmt.Errorf("normalize volume batch %d-%d ranges: %w", stage.VolumeStart, stage.VolumeEnd, err)
	}
	for i := range arcs {
		start, _ := json.Marshal(volumes[i].ChapterStart)
		end, _ := json.Marshal(volumes[i].ChapterEnd)
		arcs[i]["chapter_start"] = start
		arcs[i]["chapter_end"] = end
	}
	encodedArcs, err := json.Marshal(arcs)
	if err != nil {
		return "", err
	}
	object["volume_arcs"] = encodedArcs
	encoded, err := json.Marshal(object)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

func lastBlueprintArchitectureVolumeEnd(parts []string) (int, bool) {
	for i := len(parts) - 1; i >= 0; i-- {
		var object map[string]json.RawMessage
		if json.Unmarshal([]byte(parts[i]), &object) != nil {
			continue
		}
		var arcs []map[string]json.RawMessage
		if json.Unmarshal(object["volume_arcs"], &arcs) != nil || len(arcs) == 0 {
			continue
		}
		end, ok := blueprintRawInt(arcs[len(arcs)-1], "chapter_end")
		return end, ok
	}
	return 0, false
}

func jsonRawMessageHasValue(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	return trimmed != "" && trimmed != "null" && trimmed != `""`
}

func buildBlueprintArchitectureMicrostagePrompt(stage blueprintArchitectureMicrostage, req blueprintHierarchyRequest, contract, digest, partial string) string {
	// Atomic calls only need the hard contract clauses, the highest-value
	// evidence, and the already committed prefix. Sending the complete project
	// contract plus a 12K digest caused MiMo high-reasoning calls to consume a
	// 16K completion budget without ever reaching their 1-3 NBMD records.
	contractLimit, digestLimit, partialLimit := 4_000, 6_000, 6_000
	if strings.HasPrefix(stage.Name, "core_story_spine_") {
		// Keep the complete prompt below roughly four thousand runes.  The
		// provider already receives high reasoning; only the TOP-K hard facts,
		// causal anchors and the immediately preceding beat are useful here.
		contractLimit, digestLimit, partialLimit = 900, 1_200, 1_000
	} else if stage.Target == "volume_arcs" && strings.HasPrefix(stage.Name, "timeline_volume_") {
		// The dedicated continuity packet below carries the exact prior handoff
		// and all chapter ranges. Keep only the highest-value global evidence so
		// later volumes do not pay for an ever-growing architecture prefix.
		contractLimit, digestLimit, partialLimit = 1_600, 2_800, 3_200
	}
	canonicalPacket, canonicalPacketErr := canonicalEntityPacketFromArchitecture(partial)
	hasCanonicalPacket := canonicalPacketErr == nil
	var remainingCanonicalCharacters []string
	if stage.Target == "characters" && hasCanonicalPacket {
		remainingCanonicalCharacters = remainingBlueprintCanonicalCharacterNames(
			canonicalPacket, partial,
		)
	}
	continuityPacket := blueprintArchitectureContinuityPromptPacket(stage, partial, req)
	contract = prioritizeBlueprintEvidenceText(contract, contractLimit)
	digest = compactBlueprintPriorityPacket(digest, digestLimit)
	partial = compactBlueprintArchitecturePrefix(partial, partialLimit)
	creativeBrief := truncatePromptRunesBalanced(strings.TrimSpace(req.CreativeBrief), 1_800)
	if creativeBrief == "" {
		creativeBrief = "（未提供独立创作锚点；必须从项目合同提取标题、核心创意和人工风格。）"
	}
	languageContract := writingLanguageInstruction(req.Language)
	outputInstruction := fmt.Sprintf("输出最多 %d 条已提交 NBMD/1 %s 记录；每完成一条立即写 ---，先输出最高优先级事实。", stage.MaxRecords, stage.RecordType)
	if isBlueprintRootJSONMicrostage(stage) {
		outputInstruction = fmt.Sprintf("只输出一个合法 JSON 对象，且只能包含字段 %q；不要输出 Markdown、标题、解释或其他字段。", stage.Target)
	}
	common := fmt.Sprintf(`你是小说总架构师。请按项目的真实篇幅和分卷容量设计剧情。请完整推演当前目标，但优先交付可解析、可执行的结果。
	当前只处理一个原子认知目标：%s。不得同时推演其他字段；不要输出思考过程。
	%s
	创作锚点是最高优先级事实。不得替换其标题、核心创意、主角方向或核心矛盾，不得退化成通用题材模板。
	剧情承诺必须让人物欲望、偏见、顾虑或知情局限承受具体压力，并在选择、关系、风险或代价上留下后果；伏笔和动机先保留可验证的证据、矛盾行为或未说完的话，除非计划回收不得替读者解释成标准答案。每个阶段至少留下一个尚未解释但会改变后续判断的缺口。跨阶段要避免重复同一种情绪转折、问答揭密或悬念断法；这些是规划方向，不得把每个章节或每个角色强行套成同一公式。

	创作锚点：
	%s
	%s

	下方项目合同中的最终输出命令在当前子任务中不生效，但其事实、范围和写作约束仍然有效。

项目合同：
%s

分块证据总摘要：
%s

已完成架构前缀（不得推翻）：
%s

卷边界连续性合同（完整保留，不受前缀截断影响）：
%s

	`, stage.Target, outputInstruction, creativeBrief,
		canonicalEntityPromptBlock(canonicalPacket, hasCanonicalPacket, req), contract, digest, partial, continuityPacket)
	detail := microstageTargetContract(stage, req)
	if stage.Target == "characters" && hasCanonicalPacket {
		if len(remainingCanonicalCharacters) == 0 {
			detail += "\n白名单角色已全部覆盖；本批必须返回空 characters 数组。"
		} else {
			if stage.BatchIndex == 1 {
				for i, name := range remainingCanonicalCharacters {
					if strings.EqualFold(name, canonicalPacket.ProtagonistName) {
						remainingCanonicalCharacters[0], remainingCanonicalCharacters[i] = name, remainingCanonicalCharacters[0]
						break
					}
				}
			}
			batch := remainingCanonicalCharacters[:min(len(remainingCanonicalCharacters), stage.MaxRecords)]
			detail += "\n本批开始时尚未覆盖的白名单原名只有：" + strings.Join(remainingCanonicalCharacters, "、") + "。"
			detail += fmt.Sprintf("本批仅生成以下 %d 人：%s。其余角色留给后续批次，不得重复已完成角色。", len(batch), strings.Join(batch, "、"))
		}
	}
	return languageContract + "\n\n" + common + detail
}

func microstageTargetContract(stage blueprintArchitectureMicrostage, req blueprintHierarchyRequest) string {
	switch stage.Target {
	case "canonical_entities":
		referenceRule := ""
		if req.CreationMode == "same_world_new_story" && len(req.ReferenceCharacterNames) > 0 {
			referenceRule = fmt.Sprintf("以下参考书人物不得进入原创核心角色包：%s。", strings.Join(req.ReferenceCharacterNames, "、"))
		}
		return fmt.Sprintf(`只生成 canonical_entities，值必须是对象：{"protagonist_name":"唯一原创主角全名","primary_location":"主线起始且反复返回的主要舞台原名","core_character_names":["唯一主角","核心对手或盟友"],"protagonist_want":"可驱动选择的当前欲望","protagonist_constraint":"会迫使主角付出代价的限制"}。core_character_names 必须列出后续 characters 允许使用的全部 4-12 个原创核心角色原名并包含唯一主角；后续不得另造 protagonist。%s`, referenceRule)
	case "story_spine_origin":
		return `只生成 story_spine_origin：写清主角此刻想保住什么、触发事件为何迫使其行动，以及第一个主动决定的后果。提交 1 条 ROOT 记录，值为不超过 120 字的字符串。`
	case "story_spine_escalation":
		return `只生成 story_spine_escalation：承接已提交起因，写清两次因前次选择而生的转折，以及他人出于自身利益施加的选择压力。提交 1 条 ROOT 记录，值为不超过 120 字的字符串。`
	case "story_spine_midpoint":
		return `只生成 story_spine_midpoint：写清不可逆中点、真相改写和主角失去的退路。提交 1 条 ROOT 记录，值为不超过 120 字的字符串。`
	case "story_spine_cost":
		return `只生成 story_spine_cost：写清终局行动、必须支付的不可撤销代价及其因果依据。提交 1 条 ROOT 记录，值为不超过 120 字的字符串。`
	case "story_spine_aftermath":
		return `只生成 story_spine_aftermath：写清终局后的余波、世界状态和主角新状态，并与代价闭环。提交 1 条 ROOT 记录，值为不超过 120 字的字符串。`
	case "themes":
		return `只生成 themes；同一 ROOT 记录中重复 themes 字段，最多 5 条，每条必须能被剧情选择验证。`
	case "central_conflicts":
		return `只生成 central_conflicts；同一 ROOT 记录中重复该字段，最多 5 条，写清冲突双方与不可兼得条件。`
	case "ending_logic":
		return `只生成 ending_logic：终局为何成立、主角支付什么不可撤销代价。提交 1 条 ROOT 记录。`
	case "non_negotiable_payoffs":
		return `只生成 non_negotiable_payoffs；重复该字段，最多 5 条，必须可在终稿逐项验收。`
	case "world_bible":
		return `只生成 1-3 条 WORLD 记录；每条仅含 section、key、value，并写清一条会改变因果的世界事实。`
	case "continuity_invariants":
		return `只生成 continuity_invariants；重复字段，最多 5 条，优先人工硬约束和不可逆规则。`
	case "power_and_resource_rules":
		return `只生成 power_and_resource_rules；重复字段，最多 5 条，每条同时写获得条件、消耗、上限与例外。`
	case "forbidden_shortcuts":
		return `只生成 forbidden_shortcuts；重复字段，最多 5 条，禁止无代价升级、复活、巧合解围等破坏因果的捷径。`
	case "characters":
		firstBatchRule := ""
		if stage.BatchIndex == 1 {
			firstBatchRule = "本批第一条必须是实体包中的唯一主角，role_type 必须为 protagonist。"
		} else {
			firstBatchRule = "本批不得再生成 protagonist。"
		}
		return fmt.Sprintf(`这是角色批次 %d/%d。生成最多 %d 条此前未出现的 CHARACTER 记录；每条含 name、role_type、initial_state、desire、flaw、growth_cost、final_state。name 只能从不可替换实体包的 core_character_names 中选取，必须使用原名并在最后一批结束时覆盖白名单全部角色；不得重复已完成前缀角色。若本批开始时白名单已全部覆盖，后续批次只输出 {"characters":[]}。%s`, stage.BatchIndex, stage.BatchCount, stage.MaxRecords, firstBatchRule)
	case "relation_graph":
		return `只生成 relation_graph；同一 ROOT 记录中重复字段，最多 8 条，每条写“角色A -> 角色B：当前关系；变化原因；终局关系”。`
	case "character_arc_invariants":
		return `只生成 character_arc_invariants；重复字段，最多 5 条，约束能力、身份、资源和情感变化必须由哪些剧情获得。`
	case "global_timeline":
		return fmt.Sprintf(`只生成 global_timeline；必须按已提交 volume_arcs 逐卷生成且恰好 %d 项。每项都是对象，含 volume_num、chapter_start、chapter_end、opening_state、causal_progression、end_state。volume_num 和章节边界必须逐字复制卷边界连续性合同；第2卷起 opening_state 必须逐字等于前卷 handoff_to_next，不得把人物、地点、道具、伤势、关系或已完成事件回退到更早状态。causal_progression 必须写清该卷从卷首状态到卷末状态的不可逆因果推进并点名唯一主角。`, req.VolumeCount)
	case "volume_arcs":
		return fmt.Sprintf(`这是分卷范围批次 %d/%d。只生成第 %d-%d 卷，共 %d 条 VOLUME_ARC 记录；每条必须含 volume_num、title、chapter_start、chapter_end、opening_state、mission、turning_points、climax、end_state、handoff_to_next。全书从第 %d 章连续覆盖到第 %d 章；边界按故事容量分配而非平均切分。第2卷起 opening_state 必须逐字复制前卷 handoff_to_next；mission 和 turning_points 必须从该状态继续推进，不得重演已完成事件、无故返回旧地点或重新获得已有线索。每个转折写清主动行动和后果，本卷高潮用既有证据或关系兑现承诺。`, stage.BatchIndex, stage.BatchCount, stage.VolumeStart, stage.VolumeEnd, stage.MaxRecords, req.FirstChapter, req.LastChapter)
	case "foreshadowing_ledger":
		return fmt.Sprintf(`这是伏笔批次 %d/%d。只生成 foreshadowing_ledger，值必须是恰好含 1 个此前未出现对象的数组；对象必须含 content、embed_window、resolve_window、payoff、dependency、semantic_priority。semantic_priority 是 0-100 的伏笔业务优先级。高优先级批次先生成。按照 committed_clue_arcs 逐项核对人物所在地点、时刻、在场者和物件归属。不得为埋设线索改变已定行程和交接，不得重复 prior_setups。content 只写植入当场可见的细节，后续准备写在 dependency，答案只写在 payoff。`, stage.BatchIndex, stage.BatchCount) + blueprintPayoffWindowInstruction(stage, req)
	case "payoff_distribution_checks":
		return `只生成 payoff_distribution_checks；重复字段，最多 5 条，检查伏笔跨卷分布、依赖顺序和终局闭环。`
	default:
		return `只提交与目标同名的一个字段。`
	}
}

func validBlueprintArchitecturePrefix(parts []string, stages []blueprintArchitectureMicrostage) int {
	return validBlueprintArchitecturePrefixForRequest(parts, stages, blueprintHierarchyRequest{})
}

func validBlueprintArchitecturePrefixForRequest(parts []string, stages []blueprintArchitectureMicrostage, req blueprintHierarchyRequest) int {
	valid, _ := validateBlueprintArchitecturePrefixContent(parts, stages, req)
	return valid
}

func validateBlueprintArchitecturePrefixContent(parts []string, stages []blueprintArchitectureMicrostage, req blueprintHierarchyRequest) (int, error) {
	limit := min(len(parts), len(stages))
	previousVolumeEnd := 0
	previousVolumeHandoff := ""
	hasPreviousVolume := false
	volumeArcs := make([]blueprintVolumeArcContinuity, 0, req.VolumeCount)
	for i := 0; i < limit; i++ {
		if err := validateBlueprintArchitectureMicrostage(stages[i], parts[i]); err != nil {
			return i, err
		}
		if err := validateCanonicalEntityPrefix(parts[i], stages[i], req, parts[:i]); err != nil {
			return i, err
		}
		if stages[i].Target == "volume_arcs" {
			end, handoff, err := validateBlueprintVolumeArcBatchContinuity(
				stages[i], parts[i], req, previousVolumeEnd, previousVolumeHandoff, hasPreviousVolume,
			)
			if err != nil {
				return i, err
			}
			currentArcs, err := decodeBlueprintVolumeArcs(parts[i])
			if err != nil {
				return i, fmt.Errorf("decode volume narrative batch: %w", err)
			}
			candidateArcs := append(append([]blueprintVolumeArcContinuity(nil), volumeArcs...), currentArcs...)
			if err := validateBlueprintVolumeArcNarratives(candidateArcs); err != nil {
				return i, err
			}
			volumeArcs = candidateArcs
			previousVolumeEnd = end
			previousVolumeHandoff = handoff
			hasPreviousVolume = true
		}
	}
	return limit, nil
}

// Atomic volume batches are validated locally before they are checkpointed.
// This second validation protects the durable prefix from provider output that
// is internally valid but overlaps or leaves a gap at a batch boundary.
func validateBlueprintVolumeArcBatchContinuity(
	stage blueprintArchitectureMicrostage,
	content string,
	req blueprintHierarchyRequest,
	previousVolumeEnd int,
	previousVolumeHandoff string,
	hasPreviousVolume bool,
) (int, string, error) {
	var object map[string]json.RawMessage
	if err := json.Unmarshal([]byte(content), &object); err != nil {
		return 0, "", fmt.Errorf("volume_arcs batch is invalid: %w", err)
	}
	var arcs []struct {
		VolumeNum int    `json:"volume_num"`
		Start     int    `json:"chapter_start"`
		End       int    `json:"chapter_end"`
		Opening   string `json:"opening_state"`
		Handoff   string `json:"handoff_to_next"`
	}
	if err := json.Unmarshal(object["volume_arcs"], &arcs); err != nil {
		return 0, "", fmt.Errorf("volume_arcs batch is invalid: %w", err)
	}
	if stage.VolumeStart <= 0 || stage.VolumeEnd < stage.VolumeStart {
		return 0, "", nil
	}
	wantCount := stage.VolumeEnd - stage.VolumeStart + 1
	if len(arcs) != wantCount {
		return 0, "", fmt.Errorf("volume_arcs batch has %d items, want %d", len(arcs), wantCount)
	}
	for i, arc := range arcs {
		wantVolume := stage.VolumeStart + i
		if arc.VolumeNum != wantVolume {
			return 0, "", fmt.Errorf("volume_arcs batch item %d has volume_num=%d, want %d", i, arc.VolumeNum, wantVolume)
		}
	}
	if stage.VolumeStart == 1 {
		if req.FirstChapter > 0 && arcs[0].Start != req.FirstChapter {
			return 0, "", fmt.Errorf("first volume must start at chapter %d, got %d", req.FirstChapter, arcs[0].Start)
		}
	} else {
		if !hasPreviousVolume {
			return 0, "", fmt.Errorf("volume batch %d-%d has no preceding volume batch", stage.VolumeStart, stage.VolumeEnd)
		}
		if arcs[0].Start != previousVolumeEnd+1 {
			return 0, "", fmt.Errorf("volume batch %d-%d must start at chapter %d, got %d", stage.VolumeStart, stage.VolumeEnd, previousVolumeEnd+1, arcs[0].Start)
		}
		if strings.TrimSpace(arcs[0].Opening) != strings.TrimSpace(previousVolumeHandoff) {
			return 0, "", fmt.Errorf("volume %d opening_state must exactly match volume %d handoff_to_next", arcs[0].VolumeNum, arcs[0].VolumeNum-1)
		}
	}
	for i := 1; i < len(arcs); i++ {
		if strings.TrimSpace(arcs[i].Opening) != strings.TrimSpace(arcs[i-1].Handoff) {
			return 0, "", fmt.Errorf("volume %d opening_state must exactly match volume %d handoff_to_next", arcs[i].VolumeNum, arcs[i-1].VolumeNum)
		}
	}
	lastEnd := arcs[len(arcs)-1].End
	if req.VolumeCount > 0 && stage.VolumeEnd == req.VolumeCount && req.LastChapter > 0 && lastEnd != req.LastChapter {
		return 0, "", fmt.Errorf("last volume must end at chapter %d, got %d", req.LastChapter, lastEnd)
	}
	return lastEnd, strings.TrimSpace(arcs[len(arcs)-1].Handoff), nil
}

func validateBlueprintArchitectureMicrostage(stage blueprintArchitectureMicrostage, content string) error {
	return validateBlueprintArchitectureMicrostageForRequest(stage, content, blueprintHierarchyRequest{})
}

func validateBlueprintArchitectureMicrostageForRequest(stage blueprintArchitectureMicrostage, content string, req blueprintHierarchyRequest) error {
	var object map[string]json.RawMessage
	if err := json.Unmarshal([]byte(content), &object); err != nil {
		return fmt.Errorf("invalid JSON: %w", err)
	}
	if len(object) != 1 {
		keys := make([]string, 0, len(object))
		for key := range object {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		return fmt.Errorf("microstage must contain only target field %q (got fields %v)", stage.Target, keys)
	}
	value, ok := object[stage.Target]
	if !ok || len(value) == 0 || string(value) == "null" {
		return fmt.Errorf("missing atomic target field %q", stage.Target)
	}
	if stage.Target == "canonical_entities" {
		packet, err := decodeBlueprintCanonicalEntityPacket(value)
		if err != nil {
			return err
		}
		return validateBlueprintCanonicalEntityPacket(packet, req)
	}
	if stage.Target == "characters" || stage.Target == "volume_arcs" || stage.Target == "foreshadowing_ledger" {
		var items []json.RawMessage
		if err := json.Unmarshal(value, &items); err != nil {
			return fmt.Errorf("%s must be an array: %w", stage.Target, err)
		}
		minimumRecords := 1
		if stage.Target == "characters" && stage.BatchIndex > 1 {
			minimumRecords = 0
		}
		if len(items) < minimumRecords || len(items) > stage.MaxRecords {
			return fmt.Errorf("%s has %d records, want %d..%d", stage.Target, len(items), minimumRecords, stage.MaxRecords)
		}
		for i, item := range items {
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(item, &fields); err != nil || len(fields) == 0 {
				return fmt.Errorf("%s[%d] must be a non-empty object", stage.Target, i)
			}
			var required []string
			switch stage.Target {
			case "characters":
				required = []string{"name", "role_type", "initial_state", "desire", "flaw", "growth_cost", "final_state"}
			case "volume_arcs":
				required = []string{"volume_num", "title", "chapter_start", "chapter_end", "opening_state", "mission", "turning_points", "climax", "end_state", "handoff_to_next"}
			case "foreshadowing_ledger":
				if !jsonRawMessageHasValue(fields["semantic_priority"]) && jsonRawMessageHasValue(fields["priority"]) {
					fields["semantic_priority"] = fields["priority"]
				}
				required = []string{"content", "embed_window", "resolve_window", "payoff", "dependency", "semantic_priority"}
			}
			for _, key := range required {
				raw, exists := fields[key]
				if !exists || !jsonRawMessageHasValue(raw) {
					return fmt.Errorf("%s[%d] missing non-empty field %q", stage.Target, i, key)
				}
			}
			if stage.Target == "volume_arcs" {
				if err := validateBlueprintFlatStringArray(fields["turning_points"], 32); err != nil {
					return fmt.Errorf("volume_arcs[%d] turning_points: %w", i, err)
				}
			}
		}
		if stage.Target == "volume_arcs" {
			seen := make(map[int]bool, len(items))
			previousEnd := 0
			for i, item := range items {
				var arc struct {
					VolumeNum int `json:"volume_num"`
					Start     int `json:"chapter_start"`
					End       int `json:"chapter_end"`
				}
				if err := json.Unmarshal(item, &arc); err != nil {
					return fmt.Errorf("volume_arcs[%d] is invalid: %w", i, err)
				}
				if arc.VolumeNum < stage.VolumeStart || arc.VolumeNum > stage.VolumeEnd || seen[arc.VolumeNum] {
					return fmt.Errorf("volume_arcs[%d] has non-unique/out-of-batch volume_num %d", i, arc.VolumeNum)
				}
				if arc.Start <= 0 || arc.End < arc.Start || (req.FirstChapter > 0 && (arc.Start < req.FirstChapter || arc.End > req.LastChapter)) {
					return fmt.Errorf("volume_arcs[%d] has invalid chapter range %d-%d", i, arc.Start, arc.End)
				}
				if i > 0 && arc.Start != previousEnd+1 {
					return fmt.Errorf("volume_arcs[%d] is not contiguous with previous arc", i)
				}
				seen[arc.VolumeNum] = true
				previousEnd = arc.End
			}
		}
		return nil
	}
	if stage.Target == "global_timeline" {
		return validateBlueprintGlobalTimeline(content, req)
	}
	if stage.Target == "world_bible" {
		var world map[string]json.RawMessage
		if err := json.Unmarshal(value, &world); err != nil || len(world) == 0 {
			return fmt.Errorf("world_bible must be a non-empty object")
		}
		return nil
	}
	if stage.Target == "story_spine" || strings.HasPrefix(stage.Target, "story_spine_") || stage.Target == "ending_logic" {
		var text string
		if err := json.Unmarshal(value, &text); err != nil || strings.TrimSpace(text) == "" {
			return fmt.Errorf("%s must be a non-empty string", stage.Target)
		}
		if strings.HasPrefix(stage.Target, "story_spine_") && utf8.RuneCountInString(text) > 160 {
			return fmt.Errorf("%s has %d runes, want at most 160", stage.Target, utf8.RuneCountInString(text))
		}
		return nil
	}
	var list []json.RawMessage
	if err := json.Unmarshal(value, &list); err != nil || len(list) == 0 {
		return fmt.Errorf("%s must be a non-empty array", stage.Target)
	}
	maxItems := 8
	if stage.Target == "themes" || stage.Target == "central_conflicts" || stage.Target == "non_negotiable_payoffs" ||
		stage.Target == "continuity_invariants" || stage.Target == "power_and_resource_rules" || stage.Target == "forbidden_shortcuts" ||
		stage.Target == "character_arc_invariants" || stage.Target == "payoff_distribution_checks" {
		maxItems = 5
	}
	if len(list) > maxItems {
		return fmt.Errorf("%s has %d items, want 1..%d", stage.Target, len(list), maxItems)
	}
	return nil
}

func validateBlueprintFlatStringArray(raw json.RawMessage, maxItems int) error {
	var items []string
	if err := json.Unmarshal(raw, &items); err != nil {
		return fmt.Errorf("must be a flat string array: %w", err)
	}
	if maxItems > 0 && len(items) > maxItems {
		return fmt.Errorf("has %d items, want at most %d", len(items), maxItems)
	}
	for i, item := range items {
		item = strings.TrimSpace(item)
		if item == "" {
			return fmt.Errorf("item %d is empty", i)
		}
		var nested []json.RawMessage
		if strings.HasPrefix(item, "[") && json.Unmarshal([]byte(item), &nested) == nil {
			return fmt.Errorf("item %d contains a nested JSON array", i)
		}
		if utf8.RuneCountInString(item) > 2_000 {
			return fmt.Errorf("item %d exceeds 2000 characters", i)
		}
	}
	return nil
}
