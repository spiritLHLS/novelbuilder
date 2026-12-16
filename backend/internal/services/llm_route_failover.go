package services

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/novelbuilder/backend/internal/crypto"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
)

// ResolveForAgent returns the preferred model config and a transient fallback
// chain. Credentials remain in-memory and are never written to task payloads.
func (s *AgentRoutingService) ResolveForAgent(
	ctx context.Context,
	agentType string,
	projectID string,
) (map[string]interface{}, error) {
	if s.dshBridge != nil {
		if cfg, selected, err := s.dshBridge.Resolve(ctx, projectID); selected || err != nil {
			return cfg, err
		}
	}
	candidates, policy, err := s.resolveAgentCandidates(ctx, agentType, projectID, "")
	if err != nil {
		return nil, err
	}
	return buildResolvedAgentFailoverConfig(candidates, policy)
}

// ResolveForAgentWithPreferredProfile keeps an explicitly selected profile as
// the first candidate while retaining the same policy-governed fallback chain.
// The selected profile must exist and be allowed by the project's owner policy.
func (s *AgentRoutingService) ResolveForAgentWithPreferredProfile(
	ctx context.Context,
	agentType string,
	projectID string,
	profileID string,
) (map[string]interface{}, error) {
	profileID = strings.TrimSpace(profileID)
	if profileID == "" {
		return s.ResolveForAgent(ctx, agentType, projectID)
	}
	if s.dshBridge != nil {
		if cfg, selected, err := s.dshBridge.Resolve(ctx, projectID); selected || err != nil {
			return cfg, err
		}
	}
	candidates, policy, err := s.resolveAgentCandidates(ctx, agentType, projectID, profileID)
	if err != nil {
		return nil, err
	}
	return buildResolvedAgentFailoverConfig(candidates, policy)
}

func buildResolvedAgentFailoverConfig(
	candidates []map[string]interface{},
	policy models.LLMFailoverPolicy,
) (map[string]interface{}, error) {
	if len(candidates) == 0 {
		return nil, newLLMProfileConfigurationError(ErrNoAllowedLLMProfile)
	}
	primary := cloneLLMConfig(candidates[0])
	primary["failover_policy"] = llmFailoverPolicyConfig(policy)
	for _, candidate := range candidates {
		candidate["failover_policy"] = llmFailoverPolicyConfig(policy)
	}
	if policy.Enabled && len(candidates) > 1 {
		fallbacks := make([]map[string]interface{}, 0, len(candidates)-1)
		for _, candidate := range candidates[1:] {
			fallbacks = append(fallbacks, cloneLLMConfig(candidate))
		}
		primary["fallback_configs"] = fallbacks
	}
	return primary, nil
}

// ResolveCandidatesForAgent is used by the Go gateway when it can consume the
// chain directly. It intentionally returns independent maps so one request's
// model override cannot mutate another candidate or concurrent task.
func (s *AgentRoutingService) ResolveCandidatesForAgent(
	ctx context.Context,
	agentType string,
	projectID string,
) ([]map[string]interface{}, error) {
	if s.dshBridge != nil {
		if cfg, selected, err := s.dshBridge.Resolve(ctx, projectID); selected || err != nil {
			if err != nil {
				return nil, err
			}
			return []map[string]interface{}{cfg}, nil
		}
	}
	candidates, _, err := s.resolveAgentCandidates(ctx, agentType, projectID, "")
	if err != nil {
		return nil, err
	}
	result := make([]map[string]interface{}, 0, len(candidates))
	for _, candidate := range candidates {
		result = append(result, cloneLLMConfig(candidate))
	}
	return result, nil
}

func (s *AgentRoutingService) resolveAgentCandidates(
	ctx context.Context,
	agentType string,
	projectID string,
	preferredProfileID string,
) ([]map[string]interface{}, models.LLMFailoverPolicy, error) {
	policy, err := s.loadLLMFailoverPolicy(ctx)
	if err != nil {
		return nil, models.LLMFailoverPolicy{}, err
	}
	routedProfileID := strings.TrimSpace(preferredProfileID)
	routeUsesDefault := false
	if routedProfileID == "" {
		var err error
		routedProfileID, routeUsesDefault, err = s.resolveRoutedProfileID(ctx, agentType, projectID)
		if err != nil {
			return nil, models.LLMFailoverPolicy{}, err
		}
	}
	modelPolicy, hasModelPolicy, err := s.loadProjectModelPolicy(ctx, projectID)
	if err != nil {
		return nil, models.LLMFailoverPolicy{}, err
	}
	profiles, err := s.listFullLLMProfiles(ctx)
	if err != nil {
		return nil, models.LLMFailoverPolicy{}, err
	}
	policy = ResolveLLMQualitySequences(policy, qualityProfilesFromFull(profiles))
	if len(profiles) == 0 {
		if strings.TrimSpace(preferredProfileID) != "" {
			return nil, policy, newLLMProfileConfigurationError(ErrLLMProfileNotFound)
		}
		return nil, policy, newLLMProfileConfigurationError(ErrNoAllowedLLMProfile)
	}

	excluded := stringSet(policy.ExcludedProfileIDs)
	allowedProfile := func(profile models.LLMProfileFull, preferred bool) bool {
		if !preferred {
			if !profile.FailoverEnabled {
				return false
			}
			if _, blocked := excluded[profile.ID]; blocked {
				return false
			}
		}
		if !hasModelPolicy {
			return true
		}
		// The default profile is governed by allow_default regardless of how the
		// request reached it. A denied explicit route must still be able to fall
		// back to the globally allowed default profile.
		if profile.IsDefault {
			return ModelPolicyAllowsProfile(modelPolicy, nil)
		}
		id := profile.ID
		return ModelPolicyAllowsProfile(modelPolicy, &id)
	}

	preferredIndex := -1
	preferredExists := routedProfileID == ""
	for index, profile := range profiles {
		preferred := routedProfileID != "" && profile.ID == routedProfileID
		if profile.ID == routedProfileID {
			preferredExists = true
		}
		if routeUsesDefault && profile.IsDefault {
			preferred = true
		}
		if preferred && allowedProfile(profile, true) {
			preferredIndex = index
			break
		}
	}
	if strings.TrimSpace(preferredProfileID) != "" {
		if !preferredExists {
			return nil, policy, newLLMProfileConfigurationError(ErrLLMProfileNotFound)
		}
		if preferredIndex < 0 {
			return nil, policy, newLLMProfileConfigurationError(ErrNoAllowedLLMProfile)
		}
	}
	if preferredIndex < 0 {
		for index, profile := range profiles {
			if profile.IsDefault && allowedProfile(profile, true) {
				preferredIndex = index
				break
			}
		}
	}

	ordered := make([]models.LLMProfileFull, 0, len(profiles))
	if preferredIndex >= 0 {
		ordered = append(ordered, profiles[preferredIndex])
	}
	fallbacks := make([]models.LLMProfileFull, 0, len(profiles))
	for index, profile := range profiles {
		if index == preferredIndex || !allowedProfile(profile, false) {
			continue
		}
		fallbacks = append(fallbacks, profile)
	}
	sortLLMFailoverProfiles(fallbacks, policy)
	if preferredIndex < 0 && len(fallbacks) > 0 {
		ordered = append(ordered, fallbacks[0])
		fallbacks = fallbacks[1:]
	}
	if policy.Enabled {
		ordered = append(ordered, fallbacks...)
	}
	if len(ordered) == 0 {
		return nil, policy, newLLMProfileConfigurationError(ErrNoAllowedLLMProfile)
	}

	configs := make([]map[string]interface{}, 0, len(ordered))
	for _, profile := range ordered {
		configs = append(configs, llmConfigFromFullProfile(profile, policy))
	}
	return configs, policy, nil
}

func qualityProfilesFromFull(profiles []models.LLMProfileFull) []models.LLMProfile {
	result := make([]models.LLMProfile, 0, len(profiles))
	for _, profile := range profiles {
		result = append(result, profile.LLMProfile)
	}
	return result
}

func (s *AgentRoutingService) resolveRoutedProfileID(
	ctx context.Context,
	agentType string,
	projectID string,
) (profileID string, usesDefault bool, err error) {
	if strings.TrimSpace(agentType) == "" && strings.TrimSpace(projectID) == "" {
		// Global gateway calls have no project UUID or agent-specific override.
		// Avoid binding an empty string to the PostgreSQL UUID column and resolve
		// the same database-backed default profile used by unrouted agents.
		return "", true, nil
	}
	var selected sql.NullString
	err = s.db.QueryRow(ctx,
		`SELECT llm_profile_id
		   FROM agent_model_routes
		  WHERE agent_type = $1 AND (project_id = $2 OR project_id IS NULL)
		  ORDER BY CASE WHEN project_id = $2 THEN 0 ELSE 1 END
		  LIMIT 1`,
		agentType, projectID,
	).Scan(&selected)
	if errors.Is(err, database.ErrNoRows) {
		return "", true, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("resolve routed LLM profile: %w", err)
	}
	if !selected.Valid || strings.TrimSpace(selected.String) == "" {
		return "", true, nil
	}
	return strings.TrimSpace(selected.String), false, nil
}

func (s *AgentRoutingService) loadProjectModelPolicy(
	ctx context.Context,
	projectID string,
) (string, bool, error) {
	if strings.TrimSpace(projectID) == "" {
		return "", false, nil
	}
	var raw sql.NullString
	if err := s.db.QueryRow(ctx,
		`SELECT u.model_policy
		   FROM projects p
		   LEFT JOIN users u ON u.id = p.owner_id
		  WHERE p.id = $1`,
		projectID,
	).Scan(&raw); err != nil {
		return "", false, fmt.Errorf("load project model policy: %w", err)
	}
	return raw.String, raw.Valid, nil
}

func (s *AgentRoutingService) loadLLMFailoverPolicy(ctx context.Context) (models.LLMFailoverPolicy, error) {
	var raw string
	err := s.db.QueryRow(ctx,
		`SELECT value FROM system_settings WHERE key = $1`, models.LLMFailoverSettingKey,
	).Scan(&raw)
	if errors.Is(err, database.ErrNoRows) {
		return models.DefaultLLMFailoverPolicy(), nil
	}
	if err != nil {
		return models.LLMFailoverPolicy{}, fmt.Errorf("load LLM failover policy: %w", err)
	}
	policy, err := models.ParseLLMFailoverPolicy(raw)
	if err != nil {
		return models.LLMFailoverPolicy{}, newLLMProfileConfigurationError(err)
	}
	return policy, nil
}

func (s *AgentRoutingService) listFullLLMProfiles(ctx context.Context) ([]models.LLMProfileFull, error) {
	rows, err := s.db.Query(ctx,
		`SELECT id, name, provider, base_url, api_key, model_name, max_tokens, context_window,
		        temperature, top_p, frequency_penalty, presence_penalty, seed,
		        rpm_limit, COALESCE(tpm_limit, 0), thinking_mode, thinking_budget,
		        reasoning_effort, anthropic_beta, omit_max_tokens, omit_temperature, api_style,
		        failover_enabled, failover_priority, auto_discover_models, fallback_models,
		        is_default, created_at, updated_at
		   FROM llm_profiles`,
	)
	if err != nil {
		return nil, fmt.Errorf("list LLM failover profiles: %w", err)
	}
	defer rows.Close()
	profiles := make([]models.LLMProfileFull, 0)
	for rows.Next() {
		var profile models.LLMProfileFull
		var encryptedKey string
		var fallbackRaw json.RawMessage
		if err := rows.Scan(
			&profile.ID, &profile.Name, &profile.Provider, &profile.BaseURL, &encryptedKey,
			&profile.ModelName, &profile.MaxTokens, &profile.ContextWindow, &profile.Temperature,
			&profile.TopP, &profile.FrequencyPenalty, &profile.PresencePenalty, &profile.Seed,
			&profile.RPMLimit, &profile.TPMLimit, &profile.ThinkingMode, &profile.ThinkingBudget,
			&profile.ReasoningEffort, &profile.AnthropicBeta, &profile.OmitMaxTokens,
			&profile.OmitTemperature, &profile.APIStyle, &profile.FailoverEnabled,
			&profile.FailoverPriority, &profile.AutoDiscoverModels, rawJSONScanner{dst: &fallbackRaw},
			&profile.IsDefault, &profile.CreatedAt, &profile.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan LLM failover profile: %w", err)
		}
		profile.APIKey, err = crypto.Decrypt(encryptedKey, s.encryptionKey)
		if err != nil {
			return nil, fmt.Errorf("decrypt LLM failover profile %s: %w", profile.ID, err)
		}
		profile.HasAPIKey = profile.APIKey != ""
		profile.FallbackModels, err = decodeFallbackModels(fallbackRaw, profile.ModelName)
		if err != nil {
			return nil, fmt.Errorf("profile %s: %w", profile.ID, err)
		}
		profiles = append(profiles, profile)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate LLM failover profiles: %w", err)
	}
	return profiles, nil
}

func sortLLMFailoverProfiles(profiles []models.LLMProfileFull, policy models.LLMFailoverPolicy) {
	order := make(map[string]int, len(policy.ProfileOrder))
	for index, profileID := range policy.ProfileOrder {
		order[profileID] = index
	}
	sort.SliceStable(profiles, func(i, j int) bool {
		leftOrder, leftOrdered := order[profiles[i].ID]
		rightOrder, rightOrdered := order[profiles[j].ID]
		if leftOrdered != rightOrdered {
			return leftOrdered
		}
		if leftOrdered && leftOrder != rightOrder {
			return leftOrder < rightOrder
		}
		leftManual := profiles[i].FailoverPriority > 0
		rightManual := profiles[j].FailoverPriority > 0
		if leftManual != rightManual {
			return leftManual
		}
		if leftManual && profiles[i].FailoverPriority != profiles[j].FailoverPriority {
			return profiles[i].FailoverPriority < profiles[j].FailoverPriority
		}
		leftRank, leftRanked := models.CreativeWritingRankingForModel(profiles[i].ModelName)
		rightRank, rightRanked := models.CreativeWritingRankingForModel(profiles[j].ModelName)
		if leftRanked != rightRanked {
			return leftRanked
		}
		if leftRanked {
			leftScore, rightScore := leftRank.NovelStoryScore, rightRank.NovelStoryScore
			if policy.RankingMetric == models.CreativeWritingMetricOverall {
				leftScore, rightScore = leftRank.OverallScore, rightRank.OverallScore
			}
			if leftScore != rightScore {
				return leftScore > rightScore
			}
		}
		return profiles[i].CreatedAt.Before(profiles[j].CreatedAt)
	})
}

func llmConfigFromFullProfile(profile models.LLMProfileFull, policy models.LLMFailoverPolicy) map[string]interface{} {
	// A profile's fallback list is an explicit user override. Benchmark ranking
	// applies to discovered models and profile-to-profile routing, not this order.
	fallbackModels := append([]string{}, profile.FallbackModels...)
	config := map[string]interface{}{
		"profile_id":           profile.ID,
		"profile_name":         profile.Name,
		"provider":             profile.Provider,
		"api_key":              profile.APIKey,
		"model":                profile.ModelName,
		"base_url":             profile.BaseURL,
		"max_tokens":           profile.MaxTokens,
		"context_window":       profile.ContextWindow,
		"temperature":          profile.Temperature,
		"rpm_limit":            profile.RPMLimit,
		"tpm_limit":            profile.TPMLimit,
		"thinking_mode":        profile.ThinkingMode,
		"thinking_budget":      profile.ThinkingBudget,
		"reasoning_effort":     profile.ReasoningEffort,
		"anthropic_beta":       profile.AnthropicBeta,
		"omit_max_tokens":      profile.OmitMaxTokens,
		"omit_temperature":     profile.OmitTemperature,
		"api_style":            profile.APIStyle,
		"rate_limit_key":       profile.ID,
		"auto_discover_models": profile.AutoDiscoverModels,
		"fallback_models":      fallbackModels,
	}
	if profile.TopP != nil {
		config["top_p"] = *profile.TopP
	}
	if profile.FrequencyPenalty != nil {
		config["frequency_penalty"] = *profile.FrequencyPenalty
	}
	if profile.PresencePenalty != nil {
		config["presence_penalty"] = *profile.PresencePenalty
	}
	if profile.Seed != nil {
		config["seed"] = *profile.Seed
	}
	contextBudget := profile.ContextWindow / 8
	if contextBudget < 14_000 {
		contextBudget = 14_000
	}
	if contextBudget > 120_000 {
		contextBudget = 120_000
	}
	config["context_char_budget"] = contextBudget
	model := strings.ToLower(profile.ModelName)
	config["json_mode"] = !(models.IsLongReasoningModel(profile.ModelName) ||
		strings.Contains(model, "reasoner") || strings.Contains(model, "o1") || strings.Contains(model, "o3"))
	return config
}

func llmFailoverPolicyConfig(policy models.LLMFailoverPolicy) map[string]interface{} {
	return map[string]interface{}{
		"enabled":                           policy.Enabled,
		"retry_count":                       policy.RetryCount,
		"base_delay_ms":                     policy.BaseDelayMS,
		"max_delay_ms":                      policy.MaxDelayMS,
		"auto_discover_models":              policy.AutoDiscoverModels,
		"max_models_per_profile":            policy.MaxModelsPerProfile,
		"candidate_cooldown_seconds":        policy.CandidateCooldownSeconds,
		"profile_cooldown_seconds":          policy.ProfileCooldownSeconds,
		"ranking_metric":                    policy.RankingMetric,
		"creative_profile_order":            append([]string{}, policy.CreativeProfileOrder...),
		"advanced_profile_order":            append([]string{}, policy.AdvancedProfileOrder...),
		"quality_escalation_after_failures": policy.QualityEscalationFailures,
		"advanced_quality_attempt_limit":    policy.AdvancedQualityAttempts,
		"quality_cycle_timeout_seconds":     policy.QualityCycleTimeoutSeconds,
		"creative_ranking_source_url":       policy.CreativeRankingSourceURL,
		"creative_ranking_snapshot":         policy.CreativeRankingSnapshot,
		"ranked_model_aliases":              models.CreativeWritingRankingAliases(policy.RankingMetric),
	}
}

func cloneLLMConfig(source map[string]interface{}) map[string]interface{} {
	result := make(map[string]interface{}, len(source))
	for key, value := range source {
		switch typed := value.(type) {
		case []string:
			result[key] = append([]string{}, typed...)
		default:
			result[key] = value
		}
	}
	return result
}

func stringSet(values []string) map[string]struct{} {
	result := make(map[string]struct{}, len(values))
	for _, value := range values {
		result[value] = struct{}{}
	}
	return result
}
