package models

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"unicode"
)

const (
	LLMFailoverSettingKey             = "llm_failover_policy"
	CreativeWritingRankingSourceURL   = "https://www.superclueai.com/specificpage?category=specialized&name=SuperCLUE-Writing+%E4%B8%AD%E6%96%87%E5%8E%9F%E7%94%9F%E5%88%9B%E6%84%8F%E5%86%99%E4%BD%9C&folder=Writing"
	CreativeWritingRankingSnapshot    = "2026-05"
	CreativeWritingMetricNovelStory   = "novel_story"
	CreativeWritingMetricOverall      = "overall"
	MaxLLMFailoverRetryCount          = 2
	DefaultLLMFailoverRetryCount      = MaxLLMFailoverRetryCount
	legacyLLMFailoverRetryCount       = 5
	DefaultLLMFailoverBaseDelayMS     = 1_000
	DefaultLLMFailoverMaxDelayMS      = 30_000
	DefaultLLMFailoverModelsPerRelay  = 3
	DefaultLLMCandidateCooldownSecs   = 15 * 60
	DefaultLLMProfileCooldownSecs     = 5 * 60
	DefaultLLMQualityEscalationFails  = 2
	DefaultLLMAdvancedQualityTries    = 2
	DefaultLLMQualityCycleTimeoutSecs = 60 * 60
	MinLLMQualityCycleTimeoutSecs     = 5 * 60
	MaxLLMQualityCycleTimeoutSecs     = 90 * 60
	MaxLLMQualitySequenceAttempts     = 10
	MaxLLMQualitySequenceProfiles     = 10
)

// LLMFailoverPolicy is stored as one JSON value in system_settings. The retry
// count is the number of retries after the initial request, shared by the
// complete provider/model chain rather than multiplied for every candidate.
type LLMFailoverPolicy struct {
	Enabled                    bool     `json:"enabled"`
	RetryCount                 int      `json:"retry_count"`
	BaseDelayMS                int      `json:"base_delay_ms"`
	MaxDelayMS                 int      `json:"max_delay_ms"`
	AutoDiscoverModels         bool     `json:"auto_discover_models"`
	MaxModelsPerProfile        int      `json:"max_models_per_profile"`
	CandidateCooldownSeconds   int      `json:"candidate_cooldown_seconds"`
	ProfileCooldownSeconds     int      `json:"profile_cooldown_seconds"`
	RankingMetric              string   `json:"ranking_metric"`
	ProfileOrder               []string `json:"profile_order,omitempty"`
	CreativeProfileOrder       []string `json:"creative_profile_order,omitempty"`
	AdvancedProfileOrder       []string `json:"advanced_profile_order,omitempty"`
	QualityEscalationFailures  int      `json:"quality_escalation_after_failures"`
	AdvancedQualityAttempts    int      `json:"advanced_quality_attempt_limit"`
	QualityCycleTimeoutSeconds int      `json:"quality_cycle_timeout_seconds"`
	ExcludedProfileIDs         []string `json:"excluded_profile_ids,omitempty"`
	CreativeRankingSourceURL   string   `json:"creative_ranking_source_url"`
	CreativeRankingSnapshot    string   `json:"creative_ranking_snapshot"`
}

func DefaultLLMFailoverPolicy() LLMFailoverPolicy {
	return LLMFailoverPolicy{
		Enabled:                    true,
		RetryCount:                 DefaultLLMFailoverRetryCount,
		BaseDelayMS:                DefaultLLMFailoverBaseDelayMS,
		MaxDelayMS:                 DefaultLLMFailoverMaxDelayMS,
		AutoDiscoverModels:         true,
		MaxModelsPerProfile:        DefaultLLMFailoverModelsPerRelay,
		CandidateCooldownSeconds:   DefaultLLMCandidateCooldownSecs,
		ProfileCooldownSeconds:     DefaultLLMProfileCooldownSecs,
		RankingMetric:              CreativeWritingMetricNovelStory,
		QualityEscalationFailures:  DefaultLLMQualityEscalationFails,
		AdvancedQualityAttempts:    DefaultLLMAdvancedQualityTries,
		QualityCycleTimeoutSeconds: DefaultLLMQualityCycleTimeoutSecs,
		CreativeRankingSourceURL:   CreativeWritingRankingSourceURL,
		CreativeRankingSnapshot:    CreativeWritingRankingSnapshot,
	}
}

func ParseLLMFailoverPolicy(raw string) (LLMFailoverPolicy, error) {
	policy := DefaultLLMFailoverPolicy()
	if strings.TrimSpace(raw) != "" {
		if err := json.Unmarshal([]byte(raw), &policy); err != nil {
			return LLMFailoverPolicy{}, fmt.Errorf("decode LLM failover policy: %w", err)
		}
		// Policies saved before the bounded retry change allowed three to five
		// retries. Clamp only that legacy range while keeping new writes strict.
		if policy.RetryCount > MaxLLMFailoverRetryCount &&
			policy.RetryCount <= legacyLLMFailoverRetryCount {
			policy.RetryCount = MaxLLMFailoverRetryCount
		}
	}
	if err := policy.NormalizeAndValidate(); err != nil {
		return LLMFailoverPolicy{}, err
	}
	return policy, nil
}

func (p *LLMFailoverPolicy) NormalizeAndValidate() error {
	if p == nil {
		return fmt.Errorf("LLM failover policy is required")
	}
	if p.RetryCount < 0 || p.RetryCount > MaxLLMFailoverRetryCount {
		return fmt.Errorf("retry_count must be between 0 and %d", MaxLLMFailoverRetryCount)
	}
	if p.BaseDelayMS < 100 || p.BaseDelayMS > 60_000 {
		return fmt.Errorf("base_delay_ms must be between 100 and 60000")
	}
	if p.MaxDelayMS < p.BaseDelayMS || p.MaxDelayMS > 120_000 {
		return fmt.Errorf("max_delay_ms must be between base_delay_ms and 120000")
	}
	if p.MaxModelsPerProfile < 1 || p.MaxModelsPerProfile > 10 {
		return fmt.Errorf("max_models_per_profile must be between 1 and 10")
	}
	if p.CandidateCooldownSeconds < 5 || p.CandidateCooldownSeconds > 86_400 {
		return fmt.Errorf("candidate_cooldown_seconds must be between 5 and 86400")
	}
	if p.ProfileCooldownSeconds < 5 || p.ProfileCooldownSeconds > 86_400 {
		return fmt.Errorf("profile_cooldown_seconds must be between 5 and 86400")
	}
	if p.QualityEscalationFailures < 1 || p.QualityEscalationFailures >= MaxLLMQualitySequenceAttempts {
		return fmt.Errorf(
			"quality_escalation_after_failures must be between 1 and %d",
			MaxLLMQualitySequenceAttempts-1,
		)
	}
	if p.AdvancedQualityAttempts < 1 ||
		p.AdvancedQualityAttempts > MaxLLMQualitySequenceAttempts-p.QualityEscalationFailures {
		return fmt.Errorf(
			"advanced_quality_attempt_limit must be between 1 and %d",
			MaxLLMQualitySequenceAttempts-p.QualityEscalationFailures,
		)
	}
	if p.QualityCycleTimeoutSeconds < MinLLMQualityCycleTimeoutSecs ||
		p.QualityCycleTimeoutSeconds > MaxLLMQualityCycleTimeoutSecs {
		return fmt.Errorf(
			"quality_cycle_timeout_seconds must be between %d and %d",
			MinLLMQualityCycleTimeoutSecs, MaxLLMQualityCycleTimeoutSecs,
		)
	}
	p.RankingMetric = strings.ToLower(strings.TrimSpace(p.RankingMetric))
	if p.RankingMetric == "" {
		p.RankingMetric = CreativeWritingMetricNovelStory
	}
	if p.RankingMetric != CreativeWritingMetricNovelStory && p.RankingMetric != CreativeWritingMetricOverall {
		return fmt.Errorf("ranking_metric must be %q or %q", CreativeWritingMetricNovelStory, CreativeWritingMetricOverall)
	}
	var err error
	p.ProfileOrder, err = normalizeLLMProfileIDList(p.ProfileOrder, "profile_order")
	if err != nil {
		return err
	}
	p.CreativeProfileOrder, err = normalizeLLMProfileIDList(
		p.CreativeProfileOrder, "creative_profile_order",
	)
	if err != nil {
		return err
	}
	p.AdvancedProfileOrder, err = normalizeLLMProfileIDList(
		p.AdvancedProfileOrder, "advanced_profile_order",
	)
	if err != nil {
		return err
	}
	if len(p.CreativeProfileOrder) > MaxLLMQualitySequenceProfiles {
		return fmt.Errorf(
			"creative_profile_order must contain at most %d profiles",
			MaxLLMQualitySequenceProfiles,
		)
	}
	if len(p.AdvancedProfileOrder) > MaxLLMQualitySequenceProfiles {
		return fmt.Errorf(
			"advanced_profile_order must contain at most %d profiles",
			MaxLLMQualitySequenceProfiles,
		)
	}
	p.ExcludedProfileIDs, err = normalizeLLMProfileIDList(p.ExcludedProfileIDs, "excluded_profile_ids")
	if err != nil {
		return err
	}
	if (len(p.CreativeProfileOrder) == 0) != (len(p.AdvancedProfileOrder) == 0) {
		return fmt.Errorf(
			"creative_profile_order and advanced_profile_order must both be empty or both be configured",
		)
	}
	creativeProfiles := stringListSet(p.CreativeProfileOrder)
	advancedProfiles := stringListSet(p.AdvancedProfileOrder)
	excludedProfiles := stringListSet(p.ExcludedProfileIDs)
	for profileID := range creativeProfiles {
		if _, exists := advancedProfiles[profileID]; exists {
			return fmt.Errorf(
				"profile %q cannot belong to both creative_profile_order and advanced_profile_order",
				profileID,
			)
		}
		if _, excluded := excludedProfiles[profileID]; excluded {
			return fmt.Errorf("profile %q cannot be both creative and excluded", profileID)
		}
	}
	for profileID := range advancedProfiles {
		if _, excluded := excludedProfiles[profileID]; excluded {
			return fmt.Errorf("profile %q cannot be both advanced and excluded", profileID)
		}
	}
	p.CreativeRankingSourceURL = CreativeWritingRankingSourceURL
	p.CreativeRankingSnapshot = CreativeWritingRankingSnapshot
	return nil
}

// ValidateProfileSequences closes the gap between a syntactically valid
// policy and the profiles the resolver can actually place in its fallback
// chain. Without this check a disabled or deleted profile would be silently
// skipped and a probe could appear to test one model while using another.
func (p LLMFailoverPolicy) ValidateProfileSequences(profiles []LLMProfile) error {
	if len(p.CreativeProfileOrder) == 0 && len(p.AdvancedProfileOrder) == 0 {
		return nil
	}
	available := make(map[string]LLMProfile, len(profiles))
	for _, profile := range profiles {
		available[profile.ID] = profile
	}
	for sequence, profileIDs := range map[string][]string{
		"creative_profile_order": p.CreativeProfileOrder,
		"advanced_profile_order": p.AdvancedProfileOrder,
	} {
		for _, profileID := range profileIDs {
			profile, exists := available[profileID]
			if !exists {
				return fmt.Errorf("%s references unknown profile %q", sequence, profileID)
			}
			if !profile.FailoverEnabled {
				return fmt.Errorf(
					"%s profile %q must enable failover before it can join a quality sequence",
					sequence, profileID,
				)
			}
		}
	}
	return nil
}

func (p LLMFailoverPolicy) QualitySequenceForProfile(profileID string) string {
	profileID = strings.TrimSpace(profileID)
	if profileID == "" {
		return ""
	}
	for _, candidate := range p.CreativeProfileOrder {
		if candidate == profileID {
			return "creative_profile_order"
		}
	}
	for _, candidate := range p.AdvancedProfileOrder {
		if candidate == profileID {
			return "advanced_profile_order"
		}
	}
	return ""
}

func stringListSet(values []string) map[string]struct{} {
	result := make(map[string]struct{}, len(values))
	for _, value := range values {
		result[value] = struct{}{}
	}
	return result
}

func normalizeLLMProfileIDList(values []string, field string) ([]string, error) {
	result := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if len(value) > 128 {
			return nil, fmt.Errorf("%s contains an identifier longer than 128 characters", field)
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	return result, nil
}

type CreativeWritingModelRanking struct {
	Model           string   `json:"model"`
	Organization    string   `json:"organization"`
	OverallScore    float64  `json:"overall_score"`
	NovelStoryScore float64  `json:"novel_story_score"`
	Aliases         []string `json:"-"`
}

// creativeWritingRankings is a source-backed snapshot of the SuperCLUE-Writing
// 2026-05 workbook. NovelBuilder defaults to the 小说故事 sub-score because it
// is more relevant than the benchmark's advertising, script, and comic tasks.
var creativeWritingRankings = []CreativeWritingModelRanking{
	{Model: "Claude-Opus-4.7(max)", Organization: "Anthropic", OverallScore: 87.97, NovelStoryScore: 81.23, Aliases: []string{"claude-opus-4.7", "claude-opus-4-7"}},
	{Model: "ERNIE-5.1", Organization: "百度", OverallScore: 87.57, NovelStoryScore: 84.20, Aliases: []string{"ernie-5.1", "ernie-5-1"}},
	{Model: "Gemini-3.1-Pro-Preview", Organization: "Google", OverallScore: 86.71, NovelStoryScore: 82.73, Aliases: []string{"gemini-3.1-pro-preview", "gemini-3-1-pro-preview"}},
	{Model: "Kimi-K2.6-Thinking", Organization: "月之暗面", OverallScore: 86.65, NovelStoryScore: 86.90, Aliases: []string{"kimi-k2.6-thinking", "kimi-k2-6-thinking"}},
	{Model: "Doubao-Seed-2.0-Pro-260215", Organization: "字节跳动", OverallScore: 86.52, NovelStoryScore: 86.85, Aliases: []string{"doubao-seed-2.0-pro-260215", "doubao-seed-2-pro"}},
	{Model: "Qwen3.6-Max-Preview-Thinking", Organization: "阿里巴巴", OverallScore: 86.47, NovelStoryScore: 80.75, Aliases: []string{"qwen3.6-max-preview-thinking", "qwen3-6-max-preview-thinking"}},
	{Model: "Grok-4.20-0309-Reasoning", Organization: "X.AI", OverallScore: 86.23, NovelStoryScore: 82.12, Aliases: []string{"grok-4.20-0309-reasoning", "grok-4-20-0309-reasoning"}},
	{Model: "GLM-5.1", Organization: "智谱AI", OverallScore: 85.71, NovelStoryScore: 76.22, Aliases: []string{"glm-5.1", "glm-5-1"}},
	{Model: "GPT-5.5(xhigh)", Organization: "OpenAI", OverallScore: 85.23, NovelStoryScore: 82.05, Aliases: []string{"gpt-5.5", "gpt-5-5"}},
	{Model: "Deepseek-V4-Pro(max)", Organization: "深度求索", OverallScore: 80.89, NovelStoryScore: 92.18, Aliases: []string{"deepseek-v4-pro", "deepseek-v4-pro-max"}},
	{Model: "MiMO-V2-Pro-Thinking", Organization: "小米集团", OverallScore: 78.90, NovelStoryScore: 85.52, Aliases: []string{"mimo-v2-pro-thinking", "mimo-v2-pro", "mimo-v2.5-pro"}},
	{Model: "Deepseek-V4-Flash(max)", Organization: "深度求索", OverallScore: 76.61, NovelStoryScore: 86.93, Aliases: []string{"deepseek-v4-flash", "deepseek-v4-flash-max"}},
	{Model: "HY3-Preview(think_high)", Organization: "腾讯", OverallScore: 75.28, NovelStoryScore: 77.42, Aliases: []string{"hy3-preview", "hy3-preview-think-high"}},
	{Model: "MiniMax M2.7", Organization: "MiniMax", OverallScore: 56.47, NovelStoryScore: 27.52, Aliases: []string{"minimax-m2.7", "minimax-m2-7"}},
}

func CreativeWritingRankingSnapshotData() []CreativeWritingModelRanking {
	result := make([]CreativeWritingModelRanking, len(creativeWritingRankings))
	for i, item := range creativeWritingRankings {
		item.Aliases = nil
		result[i] = item
	}
	return result
}

func CreativeWritingRankingForModel(model string) (CreativeWritingModelRanking, bool) {
	normalized := normalizeCreativeModelID(model)
	if normalized == "" {
		return CreativeWritingModelRanking{}, false
	}
	for _, entry := range creativeWritingRankings {
		candidates := append([]string{entry.Model}, entry.Aliases...)
		for _, candidate := range candidates {
			alias := normalizeCreativeModelID(candidate)
			if normalized == alias || (len(alias) >= 8 && strings.Contains(normalized, alias)) {
				entry.Aliases = nil
				return entry, true
			}
		}
	}
	return CreativeWritingModelRanking{}, false
}

func SortModelsByCreativeWritingRanking(modelIDs []string, metric string) []string {
	metric = strings.ToLower(strings.TrimSpace(metric))
	result := append([]string(nil), modelIDs...)
	sort.SliceStable(result, func(i, j int) bool {
		left, leftOK := CreativeWritingRankingForModel(result[i])
		right, rightOK := CreativeWritingRankingForModel(result[j])
		if leftOK != rightOK {
			return leftOK
		}
		if leftOK {
			leftScore, rightScore := left.NovelStoryScore, right.NovelStoryScore
			if metric == CreativeWritingMetricOverall {
				leftScore, rightScore = left.OverallScore, right.OverallScore
			}
			if leftScore != rightScore {
				return leftScore > rightScore
			}
			if left.OverallScore != right.OverallScore {
				return left.OverallScore > right.OverallScore
			}
		}
		return strings.ToLower(result[i]) < strings.ToLower(result[j])
	})
	return result
}

// CreativeWritingRankingAliases returns normalized provider-facing aliases in
// benchmark order. It is embedded in the transient routing config so the
// Python sidecar can rank models discovered from the same relay without
// maintaining a second, potentially divergent benchmark snapshot.
func CreativeWritingRankingAliases(metric string) []string {
	metric = strings.ToLower(strings.TrimSpace(metric))
	entries := append([]CreativeWritingModelRanking(nil), creativeWritingRankings...)
	sort.SliceStable(entries, func(i, j int) bool {
		leftScore, rightScore := entries[i].NovelStoryScore, entries[j].NovelStoryScore
		if metric == CreativeWritingMetricOverall {
			leftScore, rightScore = entries[i].OverallScore, entries[j].OverallScore
		}
		if leftScore != rightScore {
			return leftScore > rightScore
		}
		return entries[i].OverallScore > entries[j].OverallScore
	})

	result := make([]string, 0, len(entries)*2)
	seen := make(map[string]struct{}, len(entries)*2)
	for _, entry := range entries {
		for _, candidate := range append(entry.Aliases, entry.Model) {
			normalized := normalizeCreativeModelID(candidate)
			if normalized == "" {
				continue
			}
			if _, exists := seen[normalized]; exists {
				continue
			}
			seen[normalized] = struct{}{}
			result = append(result, normalized)
		}
	}
	return result
}

func normalizeCreativeModelID(value string) string {
	var builder strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(value)) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			builder.WriteRune(r)
		}
	}
	return builder.String()
}
