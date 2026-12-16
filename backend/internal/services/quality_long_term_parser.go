package services

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/novelbuilder/backend/internal/models"
)

func parseNarrativeReviewResult(content string, chapterStart, chapterEnd int) (*narrativeReviewLLMResult, error) {
	candidate := extractJSON(content)
	var result narrativeReviewLLMResult
	if err := json.Unmarshal([]byte(candidate), &result); err != nil {
		repaired := repairBlueprintJSONSyntax(candidate)
		if repairErr := json.Unmarshal([]byte(repaired), &result); repairErr != nil {
			return nil, fmt.Errorf("decode response: %w", err)
		}
	}
	if result.OverallScore == nil || len(result.Dimensions) == 0 || strings.TrimSpace(result.Summary) == "" {
		return nil, errors.New("response is missing overall_score, dimensions, or summary")
	}
	if *result.OverallScore < 0 || *result.OverallScore > 10 {
		return nil, fmt.Errorf("overall_score %.2f is outside 0-10", *result.OverallScore)
	}
	if len(result.Dimensions) != len(narrativeReviewDimensionKeys) {
		return nil, fmt.Errorf("response must contain exactly %d review dimensions", len(narrativeReviewDimensionKeys))
	}
	normalizedDimensions := make(map[string]float64, len(narrativeReviewDimensionKeys))
	for _, key := range narrativeReviewDimensionKeys {
		score, exists := result.Dimensions[key]
		if !exists {
			return nil, fmt.Errorf("response is missing required dimension %s", key)
		}
		if score < 0 || score > 10 {
			return nil, fmt.Errorf("dimension %s score %.2f is outside 0-10", key, score)
		}
		normalizedDimensions[key] = score
	}
	result.Dimensions = normalizedDimensions
	if len(result.Issues) > 50 {
		return nil, errors.New("response contains more than 50 issues")
	}
	if len(result.ResolvedIssues) > 50 {
		return nil, errors.New("response contains more than 50 resolved issues")
	}
	seenIssues := make(map[string]struct{}, len(result.Issues))
	normalizedIssues := result.Issues[:0]
	for _, issue := range result.Issues {
		// Evidence packets include older volume conclusions so the reviewer can
		// avoid repeating them. Some compatible models nevertheless copy one of
		// those findings into the current volume's issues array. A finding wholly
		// before this scope remains owned by its original report and the global
		// lifecycle ledger; importing it here would both duplicate ownership and
		// make an otherwise valid current-volume response unparsable.
		if issue.ChapterStart > 0 && issue.ChapterEnd >= issue.ChapterStart &&
			issue.ChapterEnd < chapterStart {
			continue
		}
		issue.Type = normalizeNarrativeIssueType(issue.Type)
		switch issue.Type {
		case "continuity", "character_arc", "foreshadowing", "timeline", "resource",
			"pacing", "repetition", "volume_structure", "originality", "style_ai", "short_term_gate":
		default:
			return nil, fmt.Errorf("issue contains unsupported type %q", issue.Type)
		}
		issue.Severity = strings.ToLower(strings.TrimSpace(issue.Severity))
		switch issue.Severity {
		case "critical", "warning", "info":
		default:
			return nil, fmt.Errorf("issue contains unsupported severity %q", issue.Severity)
		}
		issue.Message = truncatePromptRunes(strings.TrimSpace(issue.Message), 1_000)
		issue.Suggestion = truncatePromptRunes(strings.TrimSpace(issue.Suggestion), 1_000)
		issue.Evidence = truncatePromptRunes(strings.TrimSpace(issue.Evidence), 500)
		if issue.Message == "" || issue.Evidence == "" || issue.Suggestion == "" {
			return nil, errors.New("every issue must include evidence, message, and suggestion")
		}
		if issue.ChapterStart < chapterStart || issue.ChapterStart > chapterEnd {
			return nil, fmt.Errorf("issue chapter_start %d is outside review range %d-%d",
				issue.ChapterStart, chapterStart, chapterEnd)
		}
		if issue.ChapterEnd < issue.ChapterStart || issue.ChapterEnd > chapterEnd {
			return nil, fmt.Errorf("issue chapter_end %d is outside review range %d-%d",
				issue.ChapterEnd, chapterStart, chapterEnd)
		}
		key := issue.Type + "\x00" + issue.Message
		if _, exists := seenIssues[key]; exists {
			continue
		}
		seenIssues[key] = struct{}{}
		normalizedIssues = append(normalizedIssues, issue)
	}
	result.Issues = normalizedIssues
	result.CarryForward = cleanNarrativeCarryForward(result.CarryForward, result.Issues, chapterEnd)
	result.Summary = truncatePromptRunes(result.Summary, 2_000)
	return &result, nil
}

func normalizeNarrativeIssueType(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "world", "logic", "consistency", "world_consistency":
		return "continuity"
	case "character", "character_consistency", "character_state":
		return "character_arc"
	case "time", "time_line", "timeline_consistency":
		return "timeline"
	case "reward", "reward_density", "hook", "hook_strength":
		return "pacing"
	case "narrative_summary":
		return "pacing"
	case "emotion":
		return "character_arc"
	case "outline_deviation":
		return "volume_structure"
	case "description", "dialogue", "exposition", "paragraph",
		"ai_detection", "ai_fingerprint", "ai_smell", "anti_ai":
		return "style_ai"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

func hasCriticalNarrativeIssue(issues []models.NarrativeReviewIssue) bool {
	for _, issue := range issues {
		if issue.Severity == "critical" {
			return true
		}
	}
	return false
}

func narrativeDimensionsPass(dimensions map[string]float64) bool {
	for _, key := range narrativeReviewDimensionKeys {
		if dimensions[key] < narrativeReviewDimensionPassFloor {
			return false
		}
	}
	return true
}
