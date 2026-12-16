package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/crypto"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
	"go.uber.org/zap"
)

var ErrInvalidLLMProfile = errors.New("invalid LLM profile")

// LLMProfileService provides CRUD operations for LLM profiles stored in the database.
// All AI services resolve their model configuration through this service at runtime,
// meaning a single profile with is_default=true is used for everything unless overridden.
type LLMProfileService struct {
	db            *database.DB
	encryptionKey string
	logger        *zap.Logger
}

func NewLLMProfileService(db *database.DB, encryptionKey string, logger *zap.Logger) *LLMProfileService {
	return &LLMProfileService{db: db, encryptionKey: encryptionKey, logger: logger}
}

func maskAPIKey(key string) string {
	if key == "" {
		return ""
	}
	if len(key) <= 8 {
		return "****"
	}
	return key[:4] + "****" + key[len(key)-4:]
}

func validateLLMProfileValues(
	provider string,
	maxTokens, contextWindow int,
	omitMaxTokens bool,
	temperature float64,
	rpmLimit, tpmLimit int,
	thinkingMode string,
	thinkingBudget int,
	reasoningEffort, anthropicBeta string,
) error {
	if rpmLimit < 0 || rpmLimit > 1_000_000 {
		return fmt.Errorf("%w: rpm_limit must be between 0 and 1000000", ErrInvalidLLMProfile)
	}
	if tpmLimit < 0 || tpmLimit > 1_000_000_000 {
		return fmt.Errorf("%w: tpm_limit must be between 0 and 1000000000", ErrInvalidLLMProfile)
	}
	if maxTokens == 0 {
		if !omitMaxTokens {
			return fmt.Errorf("%w: max_tokens must be positive unless it is omitted", ErrInvalidLLMProfile)
		}
	} else if maxTokens < 100 || maxTokens > 1_000_000 {
		return fmt.Errorf("%w: max_tokens must be 0 (automatic) or between 100 and 1000000", ErrInvalidLLMProfile)
	}
	if contextWindow < 1_024 || contextWindow > 4_000_000 {
		return fmt.Errorf("%w: context_window must be between 1024 and 4000000", ErrInvalidLLMProfile)
	}
	if maxTokens > 0 && maxTokens+1_024 > contextWindow {
		return fmt.Errorf("%w: context_window must leave at least 1024 tokens for input after max_tokens", ErrInvalidLLMProfile)
	}
	if temperature < 0 || temperature > 2 {
		return fmt.Errorf("%w: temperature must be between 0 and 2", ErrInvalidLLMProfile)
	}
	if thinkingMode != "disabled" && provider != "anthropic" {
		return fmt.Errorf("%w: thinking_mode is only supported by Anthropic profiles", ErrInvalidLLMProfile)
	}
	if thinkingMode == "enabled" {
		if omitMaxTokens || maxTokens == 0 {
			return fmt.Errorf("%w: fixed Anthropic thinking requires an explicit max_tokens value", ErrInvalidLLMProfile)
		}
		if thinkingBudget < 1_024 {
			return fmt.Errorf("%w: thinking_budget must be at least 1024 when fixed thinking is enabled", ErrInvalidLLMProfile)
		}
		if thinkingBudget+1_024 >= maxTokens {
			return fmt.Errorf("%w: max_tokens must leave at least 1024 tokens after thinking_budget", ErrInvalidLLMProfile)
		}
	} else if thinkingBudget != 0 {
		return fmt.Errorf("%w: thinking_budget must be 0 unless thinking_mode is enabled", ErrInvalidLLMProfile)
	}
	if reasoningEffort != "" && thinkingMode == "disabled" && provider == "anthropic" {
		return fmt.Errorf("%w: Anthropic reasoning_effort requires adaptive or fixed thinking", ErrInvalidLLMProfile)
	}
	if anthropicBeta != "" && provider != "anthropic" {
		return fmt.Errorf("%w: anthropic_beta is only supported by Anthropic profiles", ErrInvalidLLMProfile)
	}
	return nil
}

// validateLLMSamplingParameters keeps the optional OpenAI-compatible controls
// distinct from provider-native defaults. A nil pointer means the parameter is
// intentionally omitted, while zero remains a valid explicit value.
func validateLLMSamplingParameters(topP, frequencyPenalty, presencePenalty *float64, seed *int) error {
	if topP != nil && (*topP < 0 || *topP > 1) {
		return fmt.Errorf("%w: top_p must be between 0 and 1", ErrInvalidLLMProfile)
	}
	if frequencyPenalty != nil && (*frequencyPenalty < -2 || *frequencyPenalty > 2) {
		return fmt.Errorf("%w: frequency_penalty must be between -2 and 2", ErrInvalidLLMProfile)
	}
	if presencePenalty != nil && (*presencePenalty < -2 || *presencePenalty > 2) {
		return fmt.Errorf("%w: presence_penalty must be between -2 and 2", ErrInvalidLLMProfile)
	}
	if seed != nil && (*seed < 0 || *seed > 2_147_483_647) {
		return fmt.Errorf("%w: seed must be between 0 and 2147483647", ErrInvalidLLMProfile)
	}
	return nil
}

func applyOptionalFloatParameter(current **float64, requested *float64, enabled *bool, name string) error {
	if enabled != nil {
		if !*enabled {
			if requested != nil {
				return fmt.Errorf("%w: %s must be omitted when %s_enabled is false", ErrInvalidLLMProfile, name, name)
			}
			*current = nil
			return nil
		}
		if requested == nil {
			return fmt.Errorf("%w: %s is required when %s_enabled is true", ErrInvalidLLMProfile, name, name)
		}
	}
	if requested != nil {
		*current = requested
	}
	return nil
}

func applyOptionalIntParameter(current **int, requested *int, enabled *bool, name string) error {
	if enabled != nil {
		if !*enabled {
			if requested != nil {
				return fmt.Errorf("%w: %s must be omitted when %s_enabled is false", ErrInvalidLLMProfile, name, name)
			}
			*current = nil
			return nil
		}
		if requested == nil {
			return fmt.Errorf("%w: %s is required when %s_enabled is true", ErrInvalidLLMProfile, name, name)
		}
	}
	if requested != nil {
		*current = requested
	}
	return nil
}

func normalizeThinkingMode(value string) (string, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" || value == "off" || value == "none" {
		return "disabled", nil
	}
	switch value {
	case "disabled", "enabled", "adaptive":
		return value, nil
	default:
		return "", fmt.Errorf("%w: thinking_mode must be disabled, enabled, or adaptive", ErrInvalidLLMProfile)
	}
}

func normalizeReasoningEffort(value string) (string, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	switch value {
	case "", "low", "medium", "high", "xhigh", "max":
		return value, nil
	default:
		return "", fmt.Errorf("%w: reasoning_effort must be low, medium, high, xhigh, or max", ErrInvalidLLMProfile)
	}
}

func normalizeAnthropicBeta(value string) (string, error) {
	if strings.TrimSpace(value) == "" {
		return "", nil
	}
	parts := strings.Split(value, ",")
	seen := make(map[string]struct{}, len(parts))
	normalized := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" || len(part) > 100 {
			return "", fmt.Errorf("%w: anthropic_beta contains an invalid feature name", ErrInvalidLLMProfile)
		}
		for _, char := range []byte(part) {
			if !((char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') ||
				(char >= '0' && char <= '9') || char == '-' || char == '_' || char == '.') {
				return "", fmt.Errorf("%w: anthropic_beta contains an invalid character", ErrInvalidLLMProfile)
			}
		}
		if _, exists := seen[part]; exists {
			continue
		}
		seen[part] = struct{}{}
		normalized = append(normalized, part)
	}
	return strings.Join(normalized, ","), nil
}

func normalizeAndValidateLLMProfile(name, provider, baseURL, modelName, apiStyle, apiKey string) (string, string, string, string, string, error) {
	name = strings.TrimSpace(name)
	provider = strings.ToLower(strings.TrimSpace(provider))
	baseURL = strings.TrimSpace(baseURL)
	modelName = normalizeModelName(modelName)
	apiStyle = models.NormalizeLLMAPIStyle(apiStyle)
	if name == "" || len(name) > 100 {
		return "", "", "", "", "", fmt.Errorf("%w: name is required and must not exceed 100 characters", ErrInvalidLLMProfile)
	}
	allowedProviders := map[string]bool{
		"openai": true, "openai_compatible": true, "anthropic": true, "gemini": true,
	}
	if !allowedProviders[provider] {
		return "", "", "", "", "", fmt.Errorf("%w: unsupported provider %q", ErrInvalidLLMProfile, provider)
	}
	if baseURL == "" || len(baseURL) > 500 {
		return "", "", "", "", "", fmt.Errorf("%w: base_url is required and must not exceed 500 characters", ErrInvalidLLMProfile)
	}
	if apiStyle == "" {
		apiStyle = "chat_completions"
	}
	apiStyle = models.NormalizeLLMAPIStyle(apiStyle)
	normalizedBaseURL, normalizedStyle, normalizeErr := models.NormalizeLLMEndpoint(provider, baseURL, apiStyle)
	if normalizeErr != nil {
		return "", "", "", "", "", fmt.Errorf("%w: %v", ErrInvalidLLMProfile, normalizeErr)
	}
	baseURL, apiStyle = normalizedBaseURL, normalizedStyle
	u, err := url.ParseRequestURI(baseURL)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Fragment != "" || u.RawQuery != "" {
		return "", "", "", "", "", fmt.Errorf("%w: base_url must be an http(s) URL without credentials, query, or fragment", ErrInvalidLLMProfile)
	}
	if modelName == "" || len(modelName) > 200 {
		return "", "", "", "", "", fmt.Errorf("%w: model_name is required and must not exceed 200 characters", ErrInvalidLLMProfile)
	}
	knownStyle := map[string]bool{
		"chat_completions": true, "responses": true, "claude": true, "gemini": true,
		"/chat/completions": true, "/responses": true, "/messages": true,
	}
	if !knownStyle[apiStyle] {
		if !strings.HasPrefix(apiStyle, "/") || len(apiStyle) > 100 || strings.ContainsAny(apiStyle, "?#") {
			return "", "", "", "", "", fmt.Errorf("%w: unsupported api_style %q", ErrInvalidLLMProfile, apiStyle)
		}
	}
	if provider != "openai_compatible" && strings.TrimSpace(apiKey) == "" {
		return "", "", "", "", "", fmt.Errorf("%w: api_key is required for provider %s", ErrInvalidLLMProfile, provider)
	}
	if len(apiKey) > 16_384 {
		return "", "", "", "", "", fmt.Errorf("%w: api_key is too long", ErrInvalidLLMProfile)
	}
	return name, provider, baseURL, modelName, apiStyle, nil
}

func normalizeModelName(model string) string {
	model = strings.TrimSpace(model)
	model = strings.ReplaceAll(model, "claude-sonet", "claude-sonnet")
	model = strings.ReplaceAll(model, "Claude-Sonet", "Claude-Sonnet")
	return model
}

func normalizeFallbackModels(primary string, values []string) ([]string, error) {
	if len(values) > 20 {
		return nil, fmt.Errorf("%w: fallback_models cannot contain more than 20 models", ErrInvalidLLMProfile)
	}
	primaryKey := strings.ToLower(strings.TrimSpace(primary))
	result := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		value = normalizeModelName(value)
		if value == "" {
			continue
		}
		if len(value) > 200 {
			return nil, fmt.Errorf("%w: fallback model name must not exceed 200 characters", ErrInvalidLLMProfile)
		}
		key := strings.ToLower(value)
		if key == primaryKey {
			continue
		}
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		result = append(result, value)
	}
	return result, nil
}

func decodeFallbackModels(raw json.RawMessage, primary string) ([]string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return []string{}, nil
	}
	var values []string
	if err := json.Unmarshal(raw, &values); err != nil {
		return nil, fmt.Errorf("decode fallback_models: %w", err)
	}
	return normalizeFallbackModels(primary, values)
}

func validateLLMFailoverProfile(priority int, fallbackModels []string, primary string) ([]string, error) {
	if priority < 0 || priority > 10_000 {
		return nil, fmt.Errorf("%w: failover_priority must be between 0 and 10000", ErrInvalidLLMProfile)
	}
	return normalizeFallbackModels(primary, fallbackModels)
}

func (s *LLMProfileService) List(ctx context.Context) ([]models.LLMProfile, error) {
	rows, err := s.db.Query(ctx,
		`SELECT id, name, provider, base_url, api_key, model_name, max_tokens, context_window, temperature,
		        top_p, frequency_penalty, presence_penalty, seed, rpm_limit, COALESCE(tpm_limit, 0),
		        thinking_mode, thinking_budget, reasoning_effort, anthropic_beta,
		        omit_max_tokens, omit_temperature, api_style,
		        failover_enabled, failover_priority, auto_discover_models, fallback_models,
		        is_default, created_at, updated_at
		 FROM llm_profiles ORDER BY is_default DESC, created_at ASC`)
	if err != nil {
		return nil, fmt.Errorf("list llm_profiles: %w", err)
	}
	defer rows.Close()

	profiles := make([]models.LLMProfile, 0)
	for rows.Next() {
		var p models.LLMProfile
		var rawKey string
		var fallbackRaw json.RawMessage
		if err := rows.Scan(&p.ID, &p.Name, &p.Provider, &p.BaseURL, &rawKey,
			&p.ModelName, &p.MaxTokens, &p.ContextWindow, &p.Temperature,
			&p.TopP, &p.FrequencyPenalty, &p.PresencePenalty, &p.Seed, &p.RPMLimit, &p.TPMLimit,
			&p.ThinkingMode, &p.ThinkingBudget, &p.ReasoningEffort, &p.AnthropicBeta,
			&p.OmitMaxTokens, &p.OmitTemperature, &p.APIStyle,
			&p.FailoverEnabled, &p.FailoverPriority, &p.AutoDiscoverModels, rawJSONScanner{dst: &fallbackRaw},
			&p.IsDefault,
			&p.CreatedAt, &p.UpdatedAt); err != nil {
			return nil, err
		}
		plain, err := crypto.Decrypt(rawKey, s.encryptionKey)
		if err != nil {
			return nil, fmt.Errorf("decrypt API key for profile %s: %w", p.ID, err)
		}
		p.HasAPIKey = plain != ""
		p.MaskedAPIKey = maskAPIKey(plain)
		p.FallbackModels, err = decodeFallbackModels(fallbackRaw, p.ModelName)
		if err != nil {
			return nil, fmt.Errorf("profile %s: %w", p.ID, err)
		}
		profiles = append(profiles, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list llm_profiles rows: %w", err)
	}
	return profiles, nil
}

func (s *LLMProfileService) Get(ctx context.Context, id string) (*models.LLMProfile, error) {
	var p models.LLMProfile
	var rawKey string
	var fallbackRaw json.RawMessage
	err := s.db.QueryRow(ctx,
		`SELECT id, name, provider, base_url, api_key, model_name, max_tokens, context_window, temperature,
		        top_p, frequency_penalty, presence_penalty, seed, rpm_limit, COALESCE(tpm_limit, 0),
		        thinking_mode, thinking_budget, reasoning_effort, anthropic_beta,
		        omit_max_tokens, omit_temperature, api_style,
		        failover_enabled, failover_priority, auto_discover_models, fallback_models,
		        is_default, created_at, updated_at
		 FROM llm_profiles WHERE id = $1`, id).Scan(
		&p.ID, &p.Name, &p.Provider, &p.BaseURL, &rawKey,
		&p.ModelName, &p.MaxTokens, &p.ContextWindow, &p.Temperature,
		&p.TopP, &p.FrequencyPenalty, &p.PresencePenalty, &p.Seed, &p.RPMLimit, &p.TPMLimit,
		&p.ThinkingMode, &p.ThinkingBudget, &p.ReasoningEffort, &p.AnthropicBeta,
		&p.OmitMaxTokens, &p.OmitTemperature, &p.APIStyle,
		&p.FailoverEnabled, &p.FailoverPriority, &p.AutoDiscoverModels, rawJSONScanner{dst: &fallbackRaw},
		&p.IsDefault,
		&p.CreatedAt, &p.UpdatedAt)
	if err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("get llm_profile: %w", err)
	}
	plain, decErr := crypto.Decrypt(rawKey, s.encryptionKey)
	if decErr != nil {
		return nil, fmt.Errorf("decrypt API key for profile %s: %w", p.ID, decErr)
	}
	p.HasAPIKey = plain != ""
	p.MaskedAPIKey = maskAPIKey(plain)
	p.FallbackModels, err = decodeFallbackModels(fallbackRaw, p.ModelName)
	if err != nil {
		return nil, fmt.Errorf("profile %s: %w", p.ID, err)
	}
	return &p, nil
}

// GetFull returns the profile including the raw API key (for internal use by gateway only).
func (s *LLMProfileService) GetFull(ctx context.Context, id string) (*models.LLMProfileFull, error) {
	var p models.LLMProfileFull
	var storedKey string
	var fallbackRaw json.RawMessage
	err := s.db.QueryRow(ctx,
		`SELECT id, name, provider, base_url, api_key, model_name, max_tokens, context_window, temperature,
		        top_p, frequency_penalty, presence_penalty, seed, rpm_limit, COALESCE(tpm_limit, 0),
		        thinking_mode, thinking_budget, reasoning_effort, anthropic_beta,
		        omit_max_tokens, omit_temperature, api_style,
		        failover_enabled, failover_priority, auto_discover_models, fallback_models,
		        is_default, created_at, updated_at
		 FROM llm_profiles WHERE id = $1`, id).Scan(
		&p.ID, &p.Name, &p.Provider, &p.BaseURL, &storedKey,
		&p.ModelName, &p.MaxTokens, &p.ContextWindow, &p.Temperature,
		&p.TopP, &p.FrequencyPenalty, &p.PresencePenalty, &p.Seed, &p.RPMLimit, &p.TPMLimit,
		&p.ThinkingMode, &p.ThinkingBudget, &p.ReasoningEffort, &p.AnthropicBeta,
		&p.OmitMaxTokens, &p.OmitTemperature, &p.APIStyle,
		&p.FailoverEnabled, &p.FailoverPriority, &p.AutoDiscoverModels, rawJSONScanner{dst: &fallbackRaw},
		&p.IsDefault,
		&p.CreatedAt, &p.UpdatedAt)
	if err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("get llm_profile full: %w", err)
	}
	rawKey, err := crypto.Decrypt(storedKey, s.encryptionKey)
	if err != nil {
		return nil, fmt.Errorf("decrypt llm_profile API key: %w", err)
	}
	p.APIKey = rawKey
	p.HasAPIKey = rawKey != ""
	p.MaskedAPIKey = maskAPIKey(rawKey)
	p.FallbackModels, err = decodeFallbackModels(fallbackRaw, p.ModelName)
	if err != nil {
		return nil, fmt.Errorf("profile %s: %w", p.ID, err)
	}
	return &p, nil
}

// GetDefault returns the default profile (is_default = true) with its raw API key.
// Returns nil, nil when no default profile is configured.
func (s *LLMProfileService) GetDefault(ctx context.Context) (*models.LLMProfileFull, error) {
	var p models.LLMProfileFull
	var storedKey string
	var fallbackRaw json.RawMessage
	err := s.db.QueryRow(ctx,
		`SELECT id, name, provider, base_url, api_key, model_name, max_tokens, context_window, temperature,
		        top_p, frequency_penalty, presence_penalty, seed, rpm_limit, COALESCE(tpm_limit, 0),
		        thinking_mode, thinking_budget, reasoning_effort, anthropic_beta,
		        omit_max_tokens, omit_temperature, api_style,
		        failover_enabled, failover_priority, auto_discover_models, fallback_models,
		        is_default, created_at, updated_at
		 FROM llm_profiles WHERE is_default = TRUE LIMIT 1`).Scan(
		&p.ID, &p.Name, &p.Provider, &p.BaseURL, &storedKey,
		&p.ModelName, &p.MaxTokens, &p.ContextWindow, &p.Temperature,
		&p.TopP, &p.FrequencyPenalty, &p.PresencePenalty, &p.Seed, &p.RPMLimit, &p.TPMLimit,
		&p.ThinkingMode, &p.ThinkingBudget, &p.ReasoningEffort, &p.AnthropicBeta,
		&p.OmitMaxTokens, &p.OmitTemperature, &p.APIStyle,
		&p.FailoverEnabled, &p.FailoverPriority, &p.AutoDiscoverModels, rawJSONScanner{dst: &fallbackRaw},
		&p.IsDefault,
		&p.CreatedAt, &p.UpdatedAt)
	if err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return nil, nil // no default profile configured yet
		}
		return nil, fmt.Errorf("get default llm_profile: %w", err)
	}
	rawKey, err := crypto.Decrypt(storedKey, s.encryptionKey)
	if err != nil {
		return nil, fmt.Errorf("decrypt default llm_profile API key: %w", err)
	}
	p.APIKey = rawKey
	p.HasAPIKey = rawKey != ""
	p.MaskedAPIKey = maskAPIKey(rawKey)
	p.FallbackModels, err = decodeFallbackModels(fallbackRaw, p.ModelName)
	if err != nil {
		return nil, fmt.Errorf("profile %s: %w", p.ID, err)
	}
	return &p, nil
}

func (s *LLMProfileService) Create(ctx context.Context, req models.CreateLLMProfileRequest) (*models.LLMProfile, error) {
	var err error
	req.Name, req.Provider, req.BaseURL, req.ModelName, req.APIStyle, err = normalizeAndValidateLLMProfile(
		req.Name, req.Provider, req.BaseURL, req.ModelName, req.APIStyle, req.APIKey)
	if err != nil {
		return nil, err
	}
	// Persist one unambiguous wire contract: zero is provider-native automatic
	// mode; a positive value is an explicit user limit.
	req.OmitMaxTokens = req.MaxTokens == 0
	if req.ContextWindow == 0 {
		req.ContextWindow = models.DefaultContextWindowForModel(req.ModelName)
	}
	req.ThinkingMode, err = normalizeThinkingMode(req.ThinkingMode)
	if err != nil {
		return nil, err
	}
	req.ReasoningEffort, err = normalizeReasoningEffort(req.ReasoningEffort)
	if err != nil {
		return nil, err
	}
	req.ReasoningEffort = models.EffectiveReasoningEffort(req.ModelName, req.ReasoningEffort)
	req.AnthropicBeta, err = normalizeAnthropicBeta(req.AnthropicBeta)
	if err != nil {
		return nil, err
	}
	if req.ThinkingMode != "enabled" {
		req.ThinkingBudget = 0
	}
	temperature := 0.7
	if req.Temperature != nil {
		temperature = *req.Temperature
	}
	if err := applyOptionalFloatParameter(&req.TopP, req.TopP, req.TopPEnabled, "top_p"); err != nil {
		return nil, err
	}
	if err := applyOptionalFloatParameter(&req.FrequencyPenalty, req.FrequencyPenalty, req.FrequencyPenaltyEnabled, "frequency_penalty"); err != nil {
		return nil, err
	}
	if err := applyOptionalFloatParameter(&req.PresencePenalty, req.PresencePenalty, req.PresencePenaltyEnabled, "presence_penalty"); err != nil {
		return nil, err
	}
	if err := applyOptionalIntParameter(&req.Seed, req.Seed, req.SeedEnabled, "seed"); err != nil {
		return nil, err
	}
	if err := validateLLMProfileValues(
		req.Provider, req.MaxTokens, req.ContextWindow, req.OmitMaxTokens,
		temperature, req.RPMLimit, req.TPMLimit,
		req.ThinkingMode, req.ThinkingBudget, req.ReasoningEffort, req.AnthropicBeta,
	); err != nil {
		return nil, err
	}
	if err := validateLLMSamplingParameters(req.TopP, req.FrequencyPenalty, req.PresencePenalty, req.Seed); err != nil {
		return nil, err
	}
	req.FallbackModels, err = validateLLMFailoverProfile(req.FailoverPriority, req.FallbackModels, req.ModelName)
	if err != nil {
		return nil, err
	}
	failoverEnabled := true
	if req.FailoverEnabled != nil {
		failoverEnabled = *req.FailoverEnabled
	}
	autoDiscoverModels := true
	if req.AutoDiscoverModels != nil {
		autoDiscoverModels = *req.AutoDiscoverModels
	}
	fallbackModelsJSON, err := json.Marshal(req.FallbackModels)
	if err != nil {
		return nil, fmt.Errorf("encode fallback_models: %w", err)
	}

	id := uuid.New().String()
	now := time.Now()

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	// If this is to be the default, clear existing default first
	if req.IsDefault {
		if _, err := tx.Exec(ctx, `UPDATE llm_profiles SET is_default = FALSE WHERE is_default = TRUE`); err != nil {
			return nil, fmt.Errorf("clear existing default: %w", err)
		}
	}

	encryptedKey, err := crypto.Encrypt(req.APIKey, s.encryptionKey)
	if err != nil {
		return nil, fmt.Errorf("encrypt api key: %w", err)
	}

	apiStyle := req.APIStyle
	if _, err := tx.Exec(ctx,
		`INSERT INTO llm_profiles
		 (id, name, provider, base_url, api_key, model_name, max_tokens, context_window,
		  temperature, top_p, frequency_penalty, presence_penalty, seed, rpm_limit, tpm_limit,
		  thinking_mode, thinking_budget, reasoning_effort, anthropic_beta, omit_max_tokens,
		  omit_temperature, api_style, failover_enabled, failover_priority,
		  auto_discover_models, fallback_models, is_default, created_at, updated_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,$28,$28)`,
		id, req.Name, req.Provider, req.BaseURL, encryptedKey, req.ModelName,
		req.MaxTokens, req.ContextWindow, temperature, req.TopP, req.FrequencyPenalty, req.PresencePenalty, req.Seed,
		req.RPMLimit, req.TPMLimit,
		req.ThinkingMode, req.ThinkingBudget, req.ReasoningEffort, req.AnthropicBeta,
		req.OmitMaxTokens, req.OmitTemperature, apiStyle,
		failoverEnabled, req.FailoverPriority, autoDiscoverModels, string(fallbackModelsJSON),
		req.IsDefault, now); err != nil {
		return nil, fmt.Errorf("insert llm_profile: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}

	return &models.LLMProfile{
		ID:                 id,
		Name:               req.Name,
		Provider:           req.Provider,
		BaseURL:            req.BaseURL,
		ModelName:          req.ModelName,
		MaxTokens:          req.MaxTokens,
		ContextWindow:      req.ContextWindow,
		Temperature:        temperature,
		TopP:               req.TopP,
		FrequencyPenalty:   req.FrequencyPenalty,
		PresencePenalty:    req.PresencePenalty,
		Seed:               req.Seed,
		RPMLimit:           req.RPMLimit,
		TPMLimit:           req.TPMLimit,
		ThinkingMode:       req.ThinkingMode,
		ThinkingBudget:     req.ThinkingBudget,
		ReasoningEffort:    req.ReasoningEffort,
		AnthropicBeta:      req.AnthropicBeta,
		OmitMaxTokens:      req.OmitMaxTokens,
		OmitTemperature:    req.OmitTemperature,
		APIStyle:           apiStyle,
		FailoverEnabled:    failoverEnabled,
		FailoverPriority:   req.FailoverPriority,
		AutoDiscoverModels: autoDiscoverModels,
		FallbackModels:     req.FallbackModels,
		IsDefault:          req.IsDefault,
		HasAPIKey:          req.APIKey != "",
		MaskedAPIKey:       maskAPIKey(req.APIKey),
		CreatedAt:          now,
		UpdatedAt:          now,
	}, nil
}

func (s *LLMProfileService) Update(ctx context.Context, id string, req models.UpdateLLMProfileRequest) (*models.LLMProfile, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	// Read existing to handle partial updates
	var existing models.LLMProfileFull
	var fallbackRaw json.RawMessage
	if err := tx.QueryRow(ctx,
		`SELECT id, name, provider, base_url, api_key, model_name, max_tokens, context_window,
		        temperature, top_p, frequency_penalty, presence_penalty, seed,
		        rpm_limit, COALESCE(tpm_limit, 0), thinking_mode, thinking_budget,
		        reasoning_effort, anthropic_beta, omit_max_tokens, omit_temperature,
		        api_style, failover_enabled, failover_priority, auto_discover_models,
		        fallback_models, is_default, created_at, updated_at
		 FROM llm_profiles WHERE id = $1 FOR UPDATE`, id).Scan(
		&existing.ID, &existing.Name, &existing.Provider, &existing.BaseURL, &existing.APIKey,
		&existing.ModelName, &existing.MaxTokens, &existing.ContextWindow,
		&existing.Temperature, &existing.TopP, &existing.FrequencyPenalty, &existing.PresencePenalty, &existing.Seed,
		&existing.RPMLimit, &existing.TPMLimit,
		&existing.ThinkingMode, &existing.ThinkingBudget, &existing.ReasoningEffort, &existing.AnthropicBeta,
		&existing.OmitMaxTokens, &existing.OmitTemperature, &existing.APIStyle,
		&existing.FailoverEnabled, &existing.FailoverPriority, &existing.AutoDiscoverModels,
		rawJSONScanner{dst: &fallbackRaw}, &existing.IsDefault,
		&existing.CreatedAt, &existing.UpdatedAt); err != nil {
		return nil, fmt.Errorf("profile not found: %w", err)
	}
	existing.FallbackModels, err = decodeFallbackModels(fallbackRaw, existing.ModelName)
	if err != nil {
		return nil, fmt.Errorf("profile %s: %w", existing.ID, err)
	}
	plainExistingKey, err := crypto.Decrypt(existing.APIKey, s.encryptionKey)
	if err != nil {
		return nil, fmt.Errorf("decrypt existing API key: %w", err)
	}
	if req.APIKey == "" && strings.TrimSpace(plainExistingKey) != "" {
		requestedProvider := existing.Provider
		if req.Provider != "" {
			requestedProvider = req.Provider
		}
		requestedBaseURL := existing.BaseURL
		if req.BaseURL != "" {
			requestedBaseURL = req.BaseURL
		}
		requestedAPIStyle := existing.APIStyle
		if req.APIStyle != "" {
			requestedAPIStyle = req.APIStyle
		}
		matches, scopeErr := models.LLMCredentialScopeMatches(
			existing.Provider, existing.BaseURL, existing.APIStyle,
			requestedProvider, requestedBaseURL, requestedAPIStyle,
		)
		if scopeErr != nil {
			return nil, fmt.Errorf("%w: invalid credential endpoint: %v", ErrInvalidLLMProfile, scopeErr)
		}
		if !matches {
			return nil, fmt.Errorf(
				"%w: api_key is required after changing provider, base_url, or api_style",
				ErrInvalidLLMProfile,
			)
		}
	}

	// Apply partial updates
	if req.Name != "" {
		existing.Name = req.Name
	}
	if req.Provider != "" {
		existing.Provider = req.Provider
	}
	if req.BaseURL != "" {
		existing.BaseURL = req.BaseURL
	}
	// maskedKey tracks the plain-text key for safe display in the returned struct.
	var maskedKey string
	if req.APIKey != "" {
		maskedKey = req.APIKey
		encKey, err := crypto.Encrypt(req.APIKey, s.encryptionKey)
		if err != nil {
			return nil, fmt.Errorf("encrypt api key: %w", err)
		}
		existing.APIKey = encKey
	} else {
		maskedKey = plainExistingKey
	}
	if req.ModelName != "" {
		existing.ModelName = normalizeModelName(req.ModelName)
	}
	if req.ContextWindow != nil {
		existing.ContextWindow = *req.ContextWindow
	}
	if req.Temperature != nil {
		existing.Temperature = *req.Temperature
	}
	if err := applyOptionalFloatParameter(&existing.TopP, req.TopP, req.TopPEnabled, "top_p"); err != nil {
		return nil, err
	}
	if err := applyOptionalFloatParameter(&existing.FrequencyPenalty, req.FrequencyPenalty, req.FrequencyPenaltyEnabled, "frequency_penalty"); err != nil {
		return nil, err
	}
	if err := applyOptionalFloatParameter(&existing.PresencePenalty, req.PresencePenalty, req.PresencePenaltyEnabled, "presence_penalty"); err != nil {
		return nil, err
	}
	if err := applyOptionalIntParameter(&existing.Seed, req.Seed, req.SeedEnabled, "seed"); err != nil {
		return nil, err
	}
	if req.RPMLimit != nil {
		existing.RPMLimit = *req.RPMLimit
	}
	if req.TPMLimit != nil {
		existing.TPMLimit = *req.TPMLimit
	}
	if req.ThinkingMode != nil {
		existing.ThinkingMode = *req.ThinkingMode
	}
	if req.ThinkingBudget != nil {
		existing.ThinkingBudget = *req.ThinkingBudget
	}
	if req.ReasoningEffort != nil {
		existing.ReasoningEffort = *req.ReasoningEffort
	}
	if req.AnthropicBeta != nil {
		existing.AnthropicBeta = *req.AnthropicBeta
	}
	if req.MaxTokens != nil {
		existing.MaxTokens = *req.MaxTokens
		existing.OmitMaxTokens = existing.MaxTokens == 0
	} else if req.OmitMaxTokens != nil {
		existing.OmitMaxTokens = *req.OmitMaxTokens
		if existing.OmitMaxTokens {
			existing.MaxTokens = 0
		}
	}
	if req.OmitTemperature != nil {
		existing.OmitTemperature = *req.OmitTemperature
	}
	if req.APIStyle != "" {
		existing.APIStyle = req.APIStyle
	}
	if req.FailoverEnabled != nil {
		existing.FailoverEnabled = *req.FailoverEnabled
	}
	if req.FailoverPriority != nil {
		existing.FailoverPriority = *req.FailoverPriority
	}
	if req.AutoDiscoverModels != nil {
		existing.AutoDiscoverModels = *req.AutoDiscoverModels
	}
	if req.FallbackModels != nil {
		existing.FallbackModels = append([]string(nil), (*req.FallbackModels)...)
	}
	if req.IsDefault != nil {
		existing.IsDefault = *req.IsDefault
	}
	existing.Name, existing.Provider, existing.BaseURL, existing.ModelName, existing.APIStyle, err = normalizeAndValidateLLMProfile(
		existing.Name, existing.Provider, existing.BaseURL, existing.ModelName, existing.APIStyle, maskedKey)
	if err != nil {
		return nil, err
	}
	existing.ThinkingMode, err = normalizeThinkingMode(existing.ThinkingMode)
	if err != nil {
		return nil, err
	}
	existing.ReasoningEffort, err = normalizeReasoningEffort(existing.ReasoningEffort)
	if err != nil {
		return nil, err
	}
	existing.ReasoningEffort = models.EffectiveReasoningEffort(existing.ModelName, existing.ReasoningEffort)
	existing.AnthropicBeta, err = normalizeAnthropicBeta(existing.AnthropicBeta)
	if err != nil {
		return nil, err
	}
	if existing.ThinkingMode != "enabled" {
		existing.ThinkingBudget = 0
	}
	if err := validateLLMProfileValues(
		existing.Provider, existing.MaxTokens, existing.ContextWindow, existing.OmitMaxTokens,
		existing.Temperature,
		existing.RPMLimit, existing.TPMLimit, existing.ThinkingMode, existing.ThinkingBudget,
		existing.ReasoningEffort, existing.AnthropicBeta,
	); err != nil {
		return nil, err
	}
	if err := validateLLMSamplingParameters(existing.TopP, existing.FrequencyPenalty, existing.PresencePenalty, existing.Seed); err != nil {
		return nil, err
	}
	existing.FallbackModels, err = validateLLMFailoverProfile(
		existing.FailoverPriority, existing.FallbackModels, existing.ModelName,
	)
	if err != nil {
		return nil, err
	}
	fallbackModelsJSON, err := json.Marshal(existing.FallbackModels)
	if err != nil {
		return nil, fmt.Errorf("encode fallback_models: %w", err)
	}

	// If becoming default, clear others
	if req.IsDefault != nil && *req.IsDefault {
		if _, err := tx.Exec(ctx, `UPDATE llm_profiles SET is_default = FALSE WHERE is_default = TRUE AND id != $1`, id); err != nil {
			return nil, fmt.Errorf("clear existing default: %w", err)
		}
	}

	now := time.Now()
	if _, err := tx.Exec(ctx,
		`UPDATE llm_profiles SET name=$1, provider=$2, base_url=$3, api_key=$4, model_name=$5,
		 max_tokens=$6, context_window=$7, temperature=$8, top_p=$9, frequency_penalty=$10,
		 presence_penalty=$11, seed=$12, rpm_limit=$13, tpm_limit=$14,
		 thinking_mode=$15, thinking_budget=$16, reasoning_effort=$17, anthropic_beta=$18,
		 omit_max_tokens=$19, omit_temperature=$20, api_style=$21,
		 failover_enabled=$22, failover_priority=$23, auto_discover_models=$24,
		 fallback_models=$25, is_default=$26, updated_at=$27 WHERE id=$28`,
		existing.Name, existing.Provider, existing.BaseURL, existing.APIKey, existing.ModelName,
		existing.MaxTokens, existing.ContextWindow, existing.Temperature,
		existing.TopP, existing.FrequencyPenalty, existing.PresencePenalty, existing.Seed,
		existing.RPMLimit, existing.TPMLimit,
		existing.ThinkingMode, existing.ThinkingBudget, existing.ReasoningEffort, existing.AnthropicBeta,
		existing.OmitMaxTokens, existing.OmitTemperature, existing.APIStyle,
		existing.FailoverEnabled, existing.FailoverPriority, existing.AutoDiscoverModels,
		string(fallbackModelsJSON), existing.IsDefault, now, id); err != nil {
		return nil, fmt.Errorf("update llm_profile: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}

	return &models.LLMProfile{
		ID:                 existing.ID,
		Name:               existing.Name,
		Provider:           existing.Provider,
		BaseURL:            existing.BaseURL,
		ModelName:          existing.ModelName,
		MaxTokens:          existing.MaxTokens,
		ContextWindow:      existing.ContextWindow,
		Temperature:        existing.Temperature,
		TopP:               existing.TopP,
		FrequencyPenalty:   existing.FrequencyPenalty,
		PresencePenalty:    existing.PresencePenalty,
		Seed:               existing.Seed,
		RPMLimit:           existing.RPMLimit,
		TPMLimit:           existing.TPMLimit,
		ThinkingMode:       existing.ThinkingMode,
		ThinkingBudget:     existing.ThinkingBudget,
		ReasoningEffort:    existing.ReasoningEffort,
		AnthropicBeta:      existing.AnthropicBeta,
		OmitMaxTokens:      existing.OmitMaxTokens,
		OmitTemperature:    existing.OmitTemperature,
		APIStyle:           existing.APIStyle,
		FailoverEnabled:    existing.FailoverEnabled,
		FailoverPriority:   existing.FailoverPriority,
		AutoDiscoverModels: existing.AutoDiscoverModels,
		FallbackModels:     existing.FallbackModels,
		IsDefault:          existing.IsDefault,
		HasAPIKey:          maskedKey != "",
		MaskedAPIKey:       maskAPIKey(maskedKey),
		CreatedAt:          existing.CreatedAt,
		UpdatedAt:          now,
	}, nil
}

func (s *LLMProfileService) Usage(ctx context.Context) ([]models.LLMProfileUsage, error) {
	profiles, err := s.List(ctx)
	if err != nil {
		return nil, err
	}
	usageByID := make(map[string]*models.LLMProfileUsage, len(profiles))
	profileByModel := make(map[string]string, len(profiles))
	for _, p := range profiles {
		usageByID[p.ID] = &models.LLMProfileUsage{
			ProfileID:       p.ID,
			EstimatedSource: "chapters.gen_params.llm.model",
		}
		if model := strings.ToLower(strings.TrimSpace(p.ModelName)); model != "" {
			profileByModel[model] = p.ID
		}
	}

	rows, err := s.db.Query(ctx,
		`SELECT COALESCE(gen_params, '{}'), COALESCE(input_tokens, 0), COALESCE(output_tokens, 0)
		   FROM chapters
		  WHERE COALESCE(input_tokens, 0) > 0 OR COALESCE(output_tokens, 0) > 0`)
	if err != nil {
		return nil, fmt.Errorf("list chapter token usage: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var genParamsRaw string
		var inputTokens, outputTokens int64
		if err := rows.Scan(&genParamsRaw, &inputTokens, &outputTokens); err != nil {
			return nil, err
		}
		modelName := strings.ToLower(strings.TrimSpace(extractUsageModel(genParamsRaw)))
		profileID := profileByModel[modelName]
		if profileID == "" {
			for _, p := range profiles {
				model := strings.ToLower(strings.TrimSpace(p.ModelName))
				if model != "" && strings.Contains(strings.ToLower(genParamsRaw), model) {
					profileID = p.ID
					break
				}
			}
		}
		if profileID == "" {
			continue
		}
		u := usageByID[profileID]
		u.ChapterCount++
		u.InputTokens += inputTokens
		u.OutputTokens += outputTokens
		u.TotalTokens += inputTokens + outputTokens
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("chapter token usage rows: %w", err)
	}

	out := make([]models.LLMProfileUsage, 0, len(profiles))
	for _, p := range profiles {
		out = append(out, *usageByID[p.ID])
	}
	return out, nil
}

func extractUsageModel(raw string) string {
	var payload struct {
		LLM map[string]interface{} `json:"llm"`
	}
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return ""
	}
	if payload.LLM == nil {
		return ""
	}
	if model, ok := payload.LLM["model"].(string); ok {
		return model
	}
	return ""
}

func (s *LLMProfileService) Delete(ctx context.Context, id string) error {
	// NULL is the explicit "use default" route value. Remove dependent routes
	// in the same short transaction so a deleted profile cannot leave unusable
	// routing records, including on databases created before the FK constraint.
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `DELETE FROM agent_model_routes WHERE llm_profile_id = $1`, id); err != nil {
		return fmt.Errorf("delete dependent agent routes: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM llm_profiles WHERE id = $1`, id); err != nil {
		return fmt.Errorf("delete llm profile: %w", err)
	}
	return tx.Commit(ctx)
}
