package services

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

var (
	blueprintPlanningVolumePattern = regexp.MustCompile(
		`(?i)(?:第\s*([0-9]{1,4}|[零〇一二两三四五六七八九十百千万]{1,12})\s*卷|\bvol(?:ume)?\.?\s*([0-9]{1,4})\b)`,
	)
	blueprintPlanningPlainRangePattern = regexp.MustCompile(
		`(?i)^\s*([0-9]{1,8})\s*(?:-|–|—|~|～|至|到|to|through)\s*([0-9]{1,8})\s*$`,
	)
)

func blueprintPlanningWindowChapter(
	raw json.RawMessage,
	volumes []deterministicBlueprintVolume,
	req blueprintHierarchyRequest,
	resolve bool,
) (int, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return 0, false
	}
	var numeric int
	if json.Unmarshal(raw, &numeric) == nil {
		return blueprintPlanningNumericWindow(numeric, volumes, req, resolve)
	}
	var text string
	if json.Unmarshal(raw, &text) != nil {
		return 0, false
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return 0, false
	}

	chapters := explicitBlueprintChapterReferences(text)
	if len(chapters) > 0 {
		sort.Ints(chapters)
		candidate := chapters[0]
		if resolve {
			candidate = chapters[len(chapters)-1]
		}
		if candidate >= req.FirstChapter && candidate <= req.LastChapter {
			return candidate, true
		}
	}
	if match := blueprintPlanningPlainRangePattern.FindStringSubmatch(text); len(match) == 3 {
		start, startErr := parseBlueprintChapterReference(match[1])
		end, endErr := parseBlueprintChapterReference(match[2])
		if startErr == nil && endErr == nil {
			if start > end {
				start, end = end, start
			}
			candidate := start
			if resolve {
				candidate = end
			}
			if candidate >= req.FirstChapter && candidate <= req.LastChapter {
				return candidate, true
			}
		}
	}
	if match := blueprintPlanningVolumePattern.FindStringSubmatch(text); len(match) == 3 {
		value := firstNonEmpty(match[1], match[2])
		if volumeNum, err := parseBlueprintChapterReference(value); err == nil {
			return blueprintPlanningVolumeBoundary(volumeNum, volumes, resolve)
		}
	}
	if value, ok := firstIntInString(text); ok {
		return blueprintPlanningNumericWindow(value, volumes, req, resolve)
	}
	return 0, false
}

func blueprintPlanningNumericWindow(
	value int,
	volumes []deterministicBlueprintVolume,
	req blueprintHierarchyRequest,
	resolve bool,
) (int, bool) {
	if chapter, ok := blueprintPlanningVolumeBoundary(value, volumes, resolve); ok {
		return chapter, true
	}
	if value >= req.FirstChapter && value <= req.LastChapter {
		return value, true
	}
	return 0, false
}

func blueprintPlanningVolumeBoundary(
	volumeNum int,
	volumes []deterministicBlueprintVolume,
	resolve bool,
) (int, bool) {
	for _, volume := range volumes {
		if volume.VolumeNum != volumeNum {
			continue
		}
		if resolve {
			return volume.ChapterEnd, true
		}
		return volume.ChapterStart, true
	}
	return 0, false
}

func deriveBlueprintPayoffDistributionChecks(
	req blueprintHierarchyRequest,
	parts []string,
) (string, error) {
	if blueprintHasShortTimelineRange(req) {
		checks := []string{
			fmt.Sprintf("全书仅第%d-%d章，不建立跨至少五章的长期伏笔账本；线索只在本篇内完成可验证的收束。", req.FirstChapter, req.LastChapter),
			"短篇可以保留异常、误导和情绪余波，但不得承诺本篇范围之外的强制回收。",
			"章节纲必须在最终章闭合主角当前目标、主要代价与核心因果，未解处只作为非强制的续作留白。",
		}
		encoded, err := json.Marshal(map[string]interface{}{
			"payoff_distribution_checks": checks,
		})
		if err != nil {
			return "", fmt.Errorf("encode short-book payoff distribution checks: %w", err)
		}
		return string(encoded), nil
	}
	merged, err := mergeBlueprintArchitectureParts(parts)
	if err != nil {
		return "", fmt.Errorf("merge committed architecture for payoff checks: %w", err)
	}
	var architecture map[string]json.RawMessage
	if err := json.Unmarshal([]byte(merged), &architecture); err != nil {
		return "", fmt.Errorf("decode committed architecture for payoff checks: %w", err)
	}
	volumes, err := deterministicBlueprintVolumesFromArchitecture(architecture["volume_arcs"])
	if err != nil {
		return "", fmt.Errorf("decode committed volume arcs for payoff checks: %w", err)
	}
	foreshadowings := deterministicBlueprintForeshadowings(architecture, volumes, req)
	if len(foreshadowings) == 0 {
		return "", fmt.Errorf("committed foreshadowing ledger produced no valid planned entries")
	}

	embedVolumes := make(map[int]struct{})
	resolveVolumes := make(map[int]struct{})
	finalVolumeResolves := 0
	for i, item := range foreshadowings {
		if item.PlannedEmbedChapter < req.FirstChapter || item.PlannedResolveChapter > req.LastChapter ||
			item.PlannedResolveChapter < item.PlannedEmbedChapter+5 {
			return "", fmt.Errorf(
				"foreshadowing %d has invalid planned range %d-%d",
				i+1, item.PlannedEmbedChapter, item.PlannedResolveChapter,
			)
		}
		embedVolume := blueprintVolumeForChapter(volumes, item.PlannedEmbedChapter)
		resolveVolume := blueprintVolumeForChapter(volumes, item.PlannedResolveChapter)
		if embedVolume == 0 || resolveVolume == 0 || resolveVolume < embedVolume {
			return "", fmt.Errorf(
				"foreshadowing %d cannot be mapped to ordered volume windows", i+1,
			)
		}
		embedVolumes[embedVolume] = struct{}{}
		resolveVolumes[resolveVolume] = struct{}{}
		if resolveVolume == len(volumes) {
			finalVolumeResolves++
		}
	}
	// A payoff must follow its setup by five chapters. Some plans have
	// no legal payoff chapter outside the last volume.
	earlyWindow := len(volumes) > 1 && volumes[len(volumes)-1].ChapterStart > req.FirstChapter+5
	if earlyWindow && len(foreshadowings) > 1 && len(resolveVolumes) == 1 && finalVolumeResolves == len(foreshadowings) {
		return "", fmt.Errorf("all %d foreshadowings resolve in the final volume", len(foreshadowings))
	}

	checks := []string{
		fmt.Sprintf("共%d条伏笔，埋设覆盖%d个卷窗口，回收覆盖%d个卷窗口。", len(foreshadowings), len(embedVolumes), len(resolveVolumes)),
		fmt.Sprintf("全部%d条伏笔的回收章均至少晚于埋设章5章，且位于全书第%d-%d章范围内。", len(foreshadowings), req.FirstChapter, req.LastChapter),
		fmt.Sprintf("终卷回收%d条，其余%d条在终卷前完成。", finalVolumeResolves, len(foreshadowings)-finalVolumeResolves),
		"每条伏笔均保留独立的前置依赖和明确回收内容，后续章纲必须按计划窗口落实。",
		"卷级回收顺序已按埋设章、回收章和依赖边界校验，终局只承接仍未完成的闭环。",
	}
	encoded, err := json.Marshal(map[string]interface{}{
		"payoff_distribution_checks": checks,
	})
	if err != nil {
		return "", fmt.Errorf("encode payoff distribution checks: %w", err)
	}
	return string(encoded), nil
}

func blueprintVolumeForChapter(volumes []deterministicBlueprintVolume, chapter int) int {
	for _, volume := range volumes {
		if chapter >= volume.ChapterStart && chapter <= volume.ChapterEnd {
			return volume.VolumeNum
		}
	}
	return 0
}

func blueprintPayoffWindowInstruction(stage blueprintArchitectureMicrostage, req blueprintHierarchyRequest) string {
	if blueprintHasShortTimelineRange(req) {
		return "仅安排场景内线索，必须在本篇内收束。"
	}
	embed, resolve := fallbackForeshadowingChapters(stage.BatchIndex-1, stage.BatchCount, req)
	if embed < 1 || resolve <= embed {
		return ""
	}
	return fmt.Sprintf("以第%d章埋设、第%d章回收为本条建议窗口。必须使用全书第%d至%d章内的明确章号，回收比埋设至少晚五章。有可行的前卷回收窗口时分散到各卷，否则在终卷内错开回收。", embed, resolve, req.FirstChapter, req.LastChapter)
}
