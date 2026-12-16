package services

import (
	"encoding/json"
	"errors"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/novelbuilder/backend/internal/models"
)

func isChinese(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

func parseIssues(content string) []models.QualityIssue {
	issues, err := parseIssuesStrict(content)
	if err == nil {
		return issues
	}
	return []models.QualityIssue{{
		Type:       "review_integrity",
		Severity:   "critical",
		Location:   "全章",
		Message:    "结构化审稿响应无法完整解析",
		Suggestion: "必须重新审稿并获得完整结构化结果后才能通过",
	}}
}

func parseIssuesStrict(content string) ([]models.QualityIssue, error) {
	var issues []models.QualityIssue
	if err := json.Unmarshal([]byte(extractJSONArray(content)), &issues); err == nil {
		return normalizeQualityIssues(issues, 8), nil
	}

	objectCandidate := extractJSON(content)
	var wrapper struct {
		Issues []models.QualityIssue `json:"issues"`
	}
	if err := json.Unmarshal([]byte(objectCandidate), &wrapper); err == nil && wrapper.Issues != nil {
		return normalizeQualityIssues(wrapper.Issues, 8), nil
	}
	var single models.QualityIssue
	if err := json.Unmarshal([]byte(objectCandidate), &single); err == nil && strings.TrimSpace(single.Type) != "" {
		return normalizeQualityIssues([]models.QualityIssue{single}, 8), nil
	}
	return nil, errors.New("structured review response is not complete JSON")
}

func isCriticalSeverity(severity string) bool {
	severity = strings.TrimSpace(severity)
	return strings.EqualFold(severity, "critical") || severity == "严重"
}

func normalizeQualityIssues(issues []models.QualityIssue, limit int) []models.QualityIssue {
	if limit <= 0 {
		limit = len(issues)
	}
	normalized := make([]models.QualityIssue, 0, min(limit, len(issues)))
	for _, issue := range issues {
		issue.Type = strings.ToLower(strings.TrimSpace(issue.Type))
		if issue.Type == "" {
			issue.Type = "review"
		}
		severity := strings.ToLower(strings.TrimSpace(issue.Severity))
		switch {
		case isCriticalSeverity(severity):
			issue.Severity = "critical"
		case severity == "info" || severity == "提示" || severity == "次要":
			issue.Severity = "info"
		default:
			issue.Severity = "warning"
		}
		issue.Location = truncatePromptRunes(issue.Location, 200)
		if issue.Location == "" {
			issue.Location = "全章"
		}
		issue.Message = truncatePromptRunes(issue.Message, 1_000)
		issue.Suggestion = truncatePromptRunes(issue.Suggestion, 1_000)
		if issue.Message == "" {
			continue
		}
		normalized = append(normalized, issue)
		if len(normalized) == limit {
			break
		}
	}
	return normalized
}

func tagQualityReviewer(issues []models.QualityIssue, reviewer string) []models.QualityIssue {
	for i := range issues {
		issues[i].Reviewer = reviewer
	}
	return issues
}

func recoverJSONNumber(raw, field string) (float64, bool) {
	pattern := regexp.MustCompile(`"` + regexp.QuoteMeta(field) + `"\s*:\s*(-?[0-9]+(?:\.[0-9]+)?)`)
	match := pattern.FindStringSubmatch(raw)
	if len(match) != 2 {
		return 0, false
	}
	value, err := strconv.ParseFloat(match[1], 64)
	return value, err == nil
}

func scoreIssues(issues []models.QualityIssue) float64 {
	score := 10.0
	for _, issue := range issues {
		switch issue.Severity {
		case "critical":
			score -= 2.5
		case "warning":
			score -= 1.0
		default:
			score -= 0.25
		}
	}
	return clampScore(score)
}

func clampScore(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 10 {
		return 10
	}
	return math.Round(v*10) / 10
}

func clampProbability(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

func estimatePerplexity(content string) float64 {
	words := regexp.MustCompile(`[\p{Han}]+|[a-zA-Z]+`).FindAllString(strings.ToLower(content), -1)
	if len(words) == 0 {
		return 0
	}
	unique := make(map[string]struct{}, len(words))
	for _, word := range words {
		unique[word] = struct{}{}
	}
	diversity := float64(len(unique)) / float64(len(words))
	return math.Round(diversity*1000) / 10
}

func estimateBurstiness(content string) float64 {
	parts := strings.FieldsFunc(content, func(r rune) bool {
		switch r {
		case '。', '！', '？', '；', '!', '?', ';', '\n':
			return true
		default:
			return false
		}
	})
	lengths := make([]float64, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		lengths = append(lengths, float64(len([]rune(part))))
	}
	if len(lengths) < 2 {
		return 0
	}
	mean := 0.0
	for _, v := range lengths {
		mean += v
	}
	mean /= float64(len(lengths))
	if mean == 0 {
		return 0
	}
	variance := 0.0
	for _, v := range lengths {
		delta := v - mean
		variance += delta * delta
	}
	variance /= float64(len(lengths))
	stddev := math.Sqrt(variance)
	return math.Round((stddev/mean)*1000) / 1000
}
