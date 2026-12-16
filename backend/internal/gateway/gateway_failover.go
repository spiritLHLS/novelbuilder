package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/novelbuilder/backend/internal/models"
	"go.uber.org/zap"
)

const (
	modelDiscoverySuccessTTL = 30 * time.Minute
	modelDiscoveryFailureTTL = 2 * time.Minute
	modelDiscoveryTimeout    = 15 * time.Second
	maxModelDiscoveryBytes   = 1 << 20
	modelDiscoveryCacheLimit = 256
)

type runtimeFailoverPolicy struct {
	Enabled             bool
	RetryCount          int
	BaseDelay           time.Duration
	MaxDelay            time.Duration
	AutoDiscoverModels  bool
	MaxModelsPerProfile int
	CandidateCooldown   time.Duration
	ProfileCooldown     time.Duration
	RankingMetric       string
}

type modelDiscoveryCacheEntry struct {
	models    []string
	errText   string
	expiresAt time.Time
}

type modelDiscoveryFlight struct {
	done   chan struct{}
	models []string
	err    error
}

func (gw *AIGateway) pruneModelDiscoveryCacheLocked(now time.Time, preserveKey string) {
	for key, entry := range gw.modelDiscoveryCache {
		if key != preserveKey && !now.Before(entry.expiresAt) {
			delete(gw.modelDiscoveryCache, key)
		}
	}
	for len(gw.modelDiscoveryCache) > modelDiscoveryCacheLimit {
		oldestKey := ""
		var oldestExpiry time.Time
		for key, entry := range gw.modelDiscoveryCache {
			if key == preserveKey {
				continue
			}
			if oldestKey == "" || entry.expiresAt.Before(oldestExpiry) {
				oldestKey, oldestExpiry = key, entry.expiresAt
			}
		}
		if oldestKey == "" {
			break
		}
		delete(gw.modelDiscoveryCache, oldestKey)
	}
}

type profileCandidatePlan struct {
	config               map[string]interface{}
	primary              resolvedModel
	modelNames           []string
	discovered           []string
	catalogAuthenticated bool
}

// providerFailoverExhaustedError is the boundary between the in-request
// provider budget and the durable task queue budget. Its explicit false
// markers shadow retry/pause markers on the final wrapped provider error, so a
// mixed or transiently exhausted chain consumes one bounded task attempt
// instead of being replayed forever with attempts reset to zero.
type providerFailoverExhaustedError struct {
	attempts                 int
	candidates               int
	cause                    error
	firstCause               error
	firstProfile             string
	firstModel               string
	lastProfile              string
	lastModel                string
	retryDelay               time.Duration
	allProfilesMisconfigured bool
	attemptedProfileIDs      []string
}

func (e *providerFailoverExhaustedError) Error() string {
	if e == nil {
		return "AI provider failover exhausted"
	}
	attemptLabel := "attempts"
	if e.attempts == 1 {
		attemptLabel = "attempt"
	}
	prefix := fmt.Sprintf(
		"AI provider failover exhausted after %d %s across %d candidates",
		e.attempts, attemptLabel, e.candidates,
	)
	if e.firstCause != nil && (e.firstCause.Error() != errorText(e.cause) ||
		e.firstProfile != e.lastProfile || e.firstModel != e.lastModel) {
		return fmt.Sprintf(
			"%s: first failure on %s: %v; last failure on %s: %v",
			prefix, providerFailureLabel(e.firstProfile, e.firstModel), e.firstCause,
			providerFailureLabel(e.lastProfile, e.lastModel), e.cause,
		)
	}
	return fmt.Sprintf("%s: %v", prefix, e.cause)
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func providerFailureLabel(profile, model string) string {
	profile = strings.TrimSpace(profile)
	model = strings.TrimSpace(model)
	switch {
	case profile != "" && model != "":
		return profile + "/" + model
	case profile != "":
		return profile
	case model != "":
		return model
	default:
		return "unknown candidate"
	}
}

func (e *providerFailoverExhaustedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func (e *providerFailoverExhaustedError) RetryDelay() time.Duration {
	if e == nil {
		return 0
	}
	return e.retryDelay
}

func (*providerFailoverExhaustedError) PreserveTaskAttempt() bool { return false }

func (*providerFailoverExhaustedError) ProviderFailoverExhausted() bool { return true }

func (e *providerFailoverExhaustedError) ProviderFailoverAttemptedProfileIDs() []string {
	if e == nil || len(e.attemptedProfileIDs) == 0 {
		return nil
	}
	return append([]string(nil), e.attemptedProfileIDs...)
}

type providerFailoverExhaustedMarker interface {
	ProviderFailoverExhausted() bool
}

type providerFailoverAttemptedProfilesMarker interface {
	ProviderFailoverAttemptedProfileIDs() []string
}

// IsProviderFailoverExhausted reports whether one bounded gateway request has
// already tried every eligible provider/model candidate in its active route.
// Callers can use this boundary without depending on the private diagnostic
// error or parsing its redacted message.
func IsProviderFailoverExhausted(err error) bool {
	var marker providerFailoverExhaustedMarker
	return errors.As(err, &marker) && marker.ProviderFailoverExhausted()
}

// ProviderFailoverAttemptedProfileIDs returns the unique profile IDs that the
// exhausted in-request route actually called, in first-seen order. It is safe
// to use with wrapped errors and returns nil for errors without that evidence.
func ProviderFailoverAttemptedProfileIDs(err error) []string {
	var marker providerFailoverAttemptedProfilesMarker
	if !errors.As(err, &marker) {
		return nil
	}
	seen := make(map[string]struct{})
	result := make([]string, 0)
	for _, profileID := range marker.ProviderFailoverAttemptedProfileIDs() {
		profileID = strings.TrimSpace(profileID)
		if profileID == "" {
			continue
		}
		if _, exists := seen[profileID]; exists {
			continue
		}
		seen[profileID] = struct{}{}
		result = append(result, profileID)
	}
	return result
}

func (e *providerFailoverExhaustedError) PauseTaskOnFailure() bool {
	return e != nil && e.allProfilesMisconfigured
}

func runtimeFailoverPolicyFromConfig(cfg map[string]interface{}) runtimeFailoverPolicy {
	defaults := models.DefaultLLMFailoverPolicy()
	policy := runtimeFailoverPolicy{
		Enabled:             defaults.Enabled,
		RetryCount:          defaults.RetryCount,
		BaseDelay:           time.Duration(defaults.BaseDelayMS) * time.Millisecond,
		MaxDelay:            time.Duration(defaults.MaxDelayMS) * time.Millisecond,
		AutoDiscoverModels:  defaults.AutoDiscoverModels,
		MaxModelsPerProfile: defaults.MaxModelsPerProfile,
		CandidateCooldown:   time.Duration(defaults.CandidateCooldownSeconds) * time.Second,
		ProfileCooldown:     time.Duration(defaults.ProfileCooldownSeconds) * time.Second,
		RankingMetric:       defaults.RankingMetric,
	}
	raw, ok := cfg["failover_policy"]
	if !ok || raw == nil {
		return policy
	}
	values, ok := raw.(map[string]interface{})
	if !ok {
		return policy
	}
	policy.Enabled = boolFromConfig(values["enabled"], defaults.Enabled)
	policy.RetryCount = boundedConfigInt(
		values["retry_count"], defaults.RetryCount, 0, models.MaxLLMFailoverRetryCount,
	)
	baseDelayMS := boundedConfigInt(values["base_delay_ms"], defaults.BaseDelayMS, 100, 60_000)
	maxDelayMS := boundedConfigInt(values["max_delay_ms"], defaults.MaxDelayMS, baseDelayMS, 120_000)
	policy.BaseDelay = time.Duration(baseDelayMS) * time.Millisecond
	policy.MaxDelay = time.Duration(maxDelayMS) * time.Millisecond
	policy.AutoDiscoverModels = boolFromConfig(values["auto_discover_models"], defaults.AutoDiscoverModels)
	policy.MaxModelsPerProfile = boundedConfigInt(
		values["max_models_per_profile"], defaults.MaxModelsPerProfile, 1, 10,
	)
	policy.CandidateCooldown = time.Duration(boundedConfigInt(
		values["candidate_cooldown_seconds"], defaults.CandidateCooldownSeconds, 5, 86_400,
	)) * time.Second
	policy.ProfileCooldown = time.Duration(boundedConfigInt(
		values["profile_cooldown_seconds"], defaults.ProfileCooldownSeconds, 5, 86_400,
	)) * time.Second
	metric, _ := values["ranking_metric"].(string)
	metric = strings.ToLower(strings.TrimSpace(metric))
	if metric == models.CreativeWritingMetricOverall {
		policy.RankingMetric = metric
	}
	return policy
}

func boundedConfigInt(value interface{}, fallback, minimum, maximum int) int {
	resolved, ok := configInt(value)
	if !ok {
		return fallback
	}
	if resolved < minimum {
		return minimum
	}
	if resolved > maximum {
		return maximum
	}
	return resolved
}

func configInt(value interface{}) (int, bool) {
	switch typed := value.(type) {
	case int:
		return typed, true
	case int32:
		return int(typed), true
	case int64:
		return int(typed), true
	case float32:
		resolved := int(typed)
		return resolved, float32(resolved) == typed
	case float64:
		resolved := int(typed)
		return resolved, float64(resolved) == typed
	case json.Number:
		parsed, err := typed.Int64()
		return int(parsed), err == nil
	default:
		return 0, false
	}
}

func boolFromConfig(value interface{}, fallback bool) bool {
	resolved, ok := value.(bool)
	if !ok {
		return fallback
	}
	return resolved
}

func stringSliceFromConfig(value interface{}) []string {
	var source []string
	switch typed := value.(type) {
	case []string:
		source = typed
	case []interface{}:
		source = make([]string, 0, len(typed))
		for _, item := range typed {
			if text, ok := item.(string); ok {
				source = append(source, text)
			}
		}
	}
	result := make([]string, 0, len(source))
	seen := make(map[string]struct{}, len(source))
	for _, item := range source {
		item = strings.TrimSpace(item)
		key := strings.ToLower(item)
		if item == "" {
			continue
		}
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		result = append(result, item)
	}
	return result
}

func configMapSlice(value interface{}) []map[string]interface{} {
	switch typed := value.(type) {
	case []map[string]interface{}:
		return append([]map[string]interface{}(nil), typed...)
	case []interface{}:
		result := make([]map[string]interface{}, 0, len(typed))
		for _, item := range typed {
			if cfg, ok := item.(map[string]interface{}); ok {
				result = append(result, cfg)
			}
		}
		return result
	default:
		return nil
	}
}

func cloneGatewayConfig(source map[string]interface{}) map[string]interface{} {
	result := make(map[string]interface{}, len(source))
	for key, value := range source {
		switch typed := value.(type) {
		case []string:
			result[key] = append([]string(nil), typed...)
		case []map[string]interface{}:
			copies := make([]map[string]interface{}, 0, len(typed))
			for _, nested := range typed {
				copies = append(copies, cloneGatewayConfig(nested))
			}
			result[key] = copies
		default:
			result[key] = value
		}
	}
	return result
}

func (gw *AIGateway) buildFailoverCandidates(
	ctx context.Context,
	req ChatRequest,
	cfg map[string]interface{},
	policy runtimeFailoverPolicy,
) []resolvedModel {
	if !policy.Enabled {
		return []resolvedModel{resolvedFromCfgContext(ctx, cfg, req)}
	}

	profileConfigs := []map[string]interface{}{cloneGatewayConfig(cfg)}
	for _, fallback := range configMapSlice(cfg["fallback_configs"]) {
		profileConfigs = append(profileConfigs, cloneGatewayConfig(fallback))
	}
	plans := make([]profileCandidatePlan, 0, len(profileConfigs))
	for _, profileConfig := range profileConfigs {
		primary := resolvedFromCfgContext(ctx, profileConfig, req)
		if strings.TrimSpace(primary.ModelID) == "" || strings.TrimSpace(primary.BaseURL) == "" {
			continue
		}
		modelNames := append([]string{primary.ModelID}, stringSliceFromConfig(profileConfig["fallback_models"])...)
		modelNames = uniqueModelNames(modelNames)
		plans = append(plans, profileCandidatePlan{
			config: profileConfig, primary: primary, modelNames: modelNames,
		})
	}
	if len(plans) == 0 {
		return nil
	}

	var waitGroup sync.WaitGroup
	semaphore := make(chan struct{}, 4)
	for index := range plans {
		profileAutoDiscover := boolFromConfig(
			plans[index].config["auto_discover_models"], plans[index].primary.AutoDiscoverModels,
		)
		if !policy.AutoDiscoverModels || !profileAutoDiscover ||
			len(plans[index].modelNames) >= policy.MaxModelsPerProfile {
			continue
		}
		waitGroup.Add(1)
		go func(planIndex int) {
			defer waitGroup.Done()
			select {
			case semaphore <- struct{}{}:
				defer func() { <-semaphore }()
			case <-ctx.Done():
				return
			}
			discovered, err := gw.discoverModelIDs(ctx, plans[planIndex].primary)
			if err != nil {
				if gw != nil && gw.logger != nil {
					gw.logger.Debug("LLM model auto-discovery unavailable; using configured candidates",
						zap.String("profile", plans[planIndex].primary.ProfileName),
						zap.String("model", plans[planIndex].primary.ModelID),
						zap.Error(err))
				}
				return
			}
			plans[planIndex].discovered = discovered
			plans[planIndex].catalogAuthenticated = true
		}(index)
	}
	waitGroup.Wait()

	perProfile := make([][]resolvedModel, 0, len(plans))
	for _, plan := range plans {
		configuredFallbacks := uniqueModelNames(plan.modelNames[1:])
		discoveredFallbacks := uniqueModelNames(plan.discovered)
		discoveredFallbacks = models.SortModelsByCreativeWritingRanking(
			discoveredFallbacks, policy.RankingMetric,
		)
		// Explicit fallback order is a user override. Ranked discovery only fills
		// the remaining slots and must not push configured recovery models out of
		// the per-profile candidate budget.
		modelNames := append([]string{plan.primary.ModelID}, configuredFallbacks...)
		modelNames = append(modelNames, discoveredFallbacks...)
		modelNames = uniqueModelNames(modelNames)
		if len(modelNames) > policy.MaxModelsPerProfile {
			modelNames = modelNames[:policy.MaxModelsPerProfile]
		}
		candidates := make([]resolvedModel, 0, len(modelNames))
		for _, modelName := range modelNames {
			candidateConfig := cloneGatewayConfig(plan.config)
			candidateConfig["model"] = modelName
			delete(candidateConfig, "fallback_configs")
			delete(candidateConfig, "failover_policy")
			candidate := resolvedFromCfgContext(ctx, candidateConfig, req)
			candidate.FailoverManaged = true
			candidate.CatalogAuthenticated = plan.catalogAuthenticated
			candidates = append(candidates, candidate)
		}
		perProfile = append(perProfile, candidates)
	}

	result := make([]resolvedModel, 0)
	seen := make(map[string]struct{})
	for round := 0; ; round++ {
		added := false
		for _, candidates := range perProfile {
			if round >= len(candidates) {
				continue
			}
			added = true
			candidate := candidates[round]
			key := resolvedRateLimitIdentity(candidate) + "|" +
				strings.ToLower(strings.TrimSpace(candidate.BaseURL)) + "|" +
				strings.ToLower(strings.TrimSpace(candidate.ModelID))
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			result = append(result, candidate)
		}
		if !added {
			break
		}
	}
	return result
}

func uniqueModelNames(values []string) []string {
	result := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		key := strings.ToLower(value)
		if value == "" {
			continue
		}
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		result = append(result, value)
	}
	return result
}

// resolvedProviderProfileIdentity groups model candidates that share the same
// endpoint and credential. Authentication failures apply to that complete
// profile, while model-not-found and response failures remain candidate-local.
func resolvedProviderProfileIdentity(resolved resolvedModel) string {
	credentialDigest := sha256.Sum256([]byte(strings.TrimSpace(resolved.APIKey)))
	identity := fmt.Sprintf(
		"%s|%s|%s|credential:%x",
		strings.ToLower(strings.TrimSpace(resolved.Provider)),
		strings.ToLower(strings.TrimRight(strings.TrimSpace(resolved.BaseURL), "/")),
		strings.ToLower(strings.TrimSpace(resolved.APIStyle)),
		credentialDigest[:12],
	)
	if profileID := strings.TrimSpace(resolved.ProfileID); profileID != "" {
		return "profile:" + profileID + "|" + identity
	}
	return identity
}

func resolvedProviderCandidateIdentity(resolved resolvedModel) string {
	return resolvedProviderProfileIdentity(resolved) + "|model:" +
		strings.ToLower(strings.TrimSpace(resolved.ModelID))
}

func providerFailureRetryDelay(err error) time.Duration {
	var delayed interface{ RetryDelay() time.Duration }
	if errors.As(err, &delayed) {
		return delayed.RetryDelay()
	}
	return 0
}

func providerFailureIsConfigurationError(err error) bool {
	var configuration *ProviderConfigurationError
	return errors.As(err, &configuration)
}

func providerFailureIsCandidatePermanent(err error) bool {
	var marker interface{ CandidatePermanent() bool }
	return errors.As(err, &marker) && marker.CandidatePermanent()
}

func failoverBackoff(policy runtimeFailoverPolicy, retryNumber int) time.Duration {
	if retryNumber <= 0 {
		return 0
	}
	delay := policy.BaseDelay
	for step := 1; step < retryNumber && delay < policy.MaxDelay; step++ {
		if delay > policy.MaxDelay/2 {
			delay = policy.MaxDelay
			break
		}
		delay *= 2
	}
	if delay > policy.MaxDelay {
		return policy.MaxDelay
	}
	return delay
}

func waitForFailoverRetry(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (gw *AIGateway) dispatchChatWithFailover(
	ctx context.Context,
	req ChatRequest,
	cfg map[string]interface{},
	baseMessages []ChatMessage,
) (*ChatResponse, resolvedModel, error) {
	policy := runtimeFailoverPolicyFromConfig(cfg)
	candidates := gw.buildFailoverCandidates(ctx, req, cfg, policy)
	if len(candidates) == 0 {
		return nil, resolvedModel{}, errors.New("resolved model configuration has no usable failover candidates")
	}
	attemptLimit := 1
	if policy.Enabled {
		attemptLimit += policy.RetryCount
	}
	attemptedModels := make([]string, 0, attemptLimit)
	attemptedProfileIDs := make([]string, 0, attemptLimit)
	candidateProfiles := make(map[string]struct{}, len(candidates))
	misconfiguredProfiles := make(map[string]struct{})
	blockedProfiles := make(map[string]struct{})
	blockedCandidates := make(map[string]struct{})
	authenticatedCatalogProfiles := make(map[string]struct{})
	candidateCursor := 0
	for _, candidate := range candidates {
		profileIdentity := resolvedProviderProfileIdentity(candidate)
		candidateProfiles[profileIdentity] = struct{}{}
		if candidate.CatalogAuthenticated {
			authenticatedCatalogProfiles[profileIdentity] = struct{}{}
		}
	}
	var lastErr error
	var lastResolved resolvedModel
	var firstErr error
	var firstResolved resolvedModel
	hadNonConfigurationFailure := false
	backoffRetryNumber := 0
	lastFailureConfiguration := false
	lastFailurePermanent := false
	for attempt := 0; attempt < attemptLimit; {
		var resolved resolvedModel
		foundCandidate := false
		var earliestHealthDelay time.Duration
		for scanned := 0; scanned < len(candidates); scanned++ {
			candidate := candidates[candidateCursor%len(candidates)]
			candidateCursor++
			if _, blocked := blockedProfiles[resolvedProviderProfileIdentity(candidate)]; blocked {
				continue
			}
			if _, blocked := blockedCandidates[resolvedProviderCandidateIdentity(candidate)]; blocked {
				continue
			}
			available, retryDelay := gw.tryAcquireProviderHealth(candidate, time.Now())
			if !available {
				if earliestHealthDelay == 0 || retryDelay < earliestHealthDelay {
					earliestHealthDelay = retryDelay
				}
				continue
			}
			resolved = candidate
			foundCandidate = true
			break
		}
		if !foundCandidate {
			if len(attemptedModels) == 0 && earliestHealthDelay > 0 {
				return nil, resolvedModel{}, providerHealthCooldownErrorFor(earliestHealthDelay)
			}
			break
		}
		if attempt > 0 && !lastFailureConfiguration && !lastFailurePermanent {
			backoffRetryNumber++
			delay := failoverBackoff(policy, backoffRetryNumber)
			if gw != nil && gw.logger != nil {
				gw.logger.Warn("retrying AI request with failover candidate",
					zap.Int("retry", attempt),
					zap.Int("retry_limit", policy.RetryCount),
					zap.Duration("backoff", delay),
					zap.Error(lastErr))
			}
			if err := waitForFailoverRetry(ctx, delay); err != nil {
				return nil, lastResolved, err
			}
		}
		lastResolved = resolved
		profileIdentity := resolvedProviderProfileIdentity(resolved)
		attemptedModels = append(attemptedModels, resolved.ModelID)
		attemptedProfileIDs = append(attemptedProfileIDs, resolved.ProfileID)
		gw.logExplicitChatAttempt(resolved, attempt, attemptLimit)
		preparedMessages := withRuntimeTokenBudget(baseMessages, resolved)
		response, err := gw.dispatchChat(ctx, resolved, preparedMessages)
		attempt++
		if err == nil {
			gw.recordProviderHealthSuccess(resolved)
			if resolved.StripReasoning {
				response.Content = stripLeadingReasoningBlocks(response.Content)
			}
			response.FailoverAttempts = attempt - 1
			response.FailoverModels = append([]string(nil), attemptedModels...)
			response.ResolvedProfileID = resolved.ProfileID
			response.FailoverProfileIDs = append([]string(nil), attemptedProfileIDs...)
			return response, resolved, nil
		}
		lastErr = err
		if firstErr == nil {
			firstErr = err
			firstResolved = resolved
		}
		if ctx.Err() != nil {
			gw.releaseProviderHealthProbe(resolved, time.Now())
			return nil, resolved, ctx.Err()
		}
		if !shouldFailoverProviderError(err) {
			gw.releaseProviderHealthProbe(resolved, time.Now())
			return nil, resolved, err
		}
		configurationFailure := providerFailureIsConfigurationError(err)
		candidatePermanent := providerFailureIsCandidatePermanent(err)
		_, catalogAuthenticated := authenticatedCatalogProfiles[profileIdentity]
		var configurationError *ProviderConfigurationError
		ambiguousForbidden := errors.As(err, &configurationError) &&
			configurationError.StatusCode == http.StatusForbidden
		if configurationFailure && ambiguousForbidden && !catalogAuthenticated &&
			policy.AutoDiscoverModels && resolved.AutoDiscoverModels {
			if _, discoveryErr := gw.discoverModelIDs(ctx, resolved); discoveryErr == nil {
				catalogAuthenticated = true
				authenticatedCatalogProfiles[profileIdentity] = struct{}{}
			}
		}
		catalogResolved := resolved
		catalogResolved.CatalogAuthenticated = catalogAuthenticated
		if configurationFailure && providerConfigurationFailureIsCandidateScoped(err, catalogResolved) {
			configurationFailure = false
			candidatePermanent = true
		}
		lastFailureConfiguration = configurationFailure
		lastFailurePermanent = candidatePermanent
		if gw != nil && gw.logger != nil {
			gw.logger.Warn("AI Chat candidate failed",
				zap.String("profile", resolved.ProfileName),
				zap.String("model", resolved.ModelID),
				zap.String("task", resolved.Task),
				zap.Int("attempt", attempt),
				zap.Bool("configuration_failure", configurationFailure),
				zap.Bool("candidate_permanent", candidatePermanent),
				zap.Error(err))
		}
		if configurationFailure || candidatePermanent {
			gw.recordProviderHealthFailure(
				resolved, configurationFailure, candidatePermanent, policy, time.Now(),
			)
		} else {
			// Count every transient candidate failure, including candidates that are
			// followed by a successful fallback. The threshold still permits one
			// later probe, while repeated 502/timeouts stop being retried by every
			// reviewer role and every chapter.
			gw.recordProviderHealthFailure(resolved, false, false, policy, time.Now())
		}
		if configurationFailure {
			// A credential or access-policy rejection cannot be repaired by trying
			// another model through the same immutable profile. Move directly to
			// the next provider without spending delay or request budget on it.
			blockedProfiles[profileIdentity] = struct{}{}
			misconfiguredProfiles[profileIdentity] = struct{}{}
		} else if candidatePermanent {
			blockedCandidates[resolvedProviderCandidateIdentity(resolved)] = struct{}{}
		} else {
			hadNonConfigurationFailure = true
		}
	}
	if !policy.Enabled || (attemptLimit == 1 && !boundedQualitySequenceRequest(cfg)) {
		return nil, lastResolved, lastErr
	}
	var identityErr *ProviderModelIdentityError
	if errors.As(lastErr, &identityErr) {
		// Identity failures may rotate to another explicitly configured candidate,
		// but exhausting that set must retain the typed pause signal. Wrapping it
		// as generic exhaustion would make the task queue retry the same substituted
		// model instead of waiting for the profile to be corrected.
		return nil, lastResolved, lastErr
	}
	return nil, lastResolved, &providerFailoverExhaustedError{
		attempts:            len(attemptedModels),
		candidates:          len(candidates),
		cause:               lastErr,
		firstCause:          firstErr,
		firstProfile:        firstResolved.ProfileName,
		firstModel:          firstResolved.ModelID,
		lastProfile:         lastResolved.ProfileName,
		lastModel:           lastResolved.ModelID,
		retryDelay:          providerFailureRetryDelay(lastErr),
		attemptedProfileIDs: append([]string(nil), attemptedProfileIDs...),
		allProfilesMisconfigured: !hadNonConfigurationFailure && len(candidateProfiles) > 0 &&
			len(candidateProfiles) == len(misconfiguredProfiles),
	}
}

func boundedQualitySequenceRequest(cfg map[string]interface{}) bool {
	if len(cfg) == 0 {
		return false
	}
	sequence, _ := cfg["quality_route_sequence"].(string)
	switch strings.ToLower(strings.TrimSpace(sequence)) {
	case "creative", "advanced":
		return true
	default:
		return false
	}
}

func (gw *AIGateway) logExplicitChatAttempt(resolved resolvedModel, attempt, attemptLimit int) {
	if gw == nil || gw.logger == nil {
		return
	}
	gw.logger.Info("AI Chat request",
		zap.String("profile", resolved.ProfileName),
		zap.String("model", resolved.ModelID),
		zap.String("api_style", resolved.APIStyle),
		zap.String("task", resolved.Task),
		zap.Int("attempt", attempt+1),
		zap.Int("attempt_limit", attemptLimit),
		zap.Int("max_tokens", resolved.MaxTokens),
		zap.Bool("max_tokens_on_wire", !resolved.OmitMaxTokens),
		zap.Bool("temperature_on_wire", !resolved.OmitTemperature),
		zap.String("reasoning_effort", resolved.ReasoningEffort),
		zap.Bool("reasoning_effort_on_wire",
			models.EffectiveReasoningEffort(resolved.ModelID, resolved.ReasoningEffort) != ""),
		zap.Bool("streaming",
			IsLongReasoningModel(resolved.ModelID) && mimoTaskUsesStreaming(resolved.Task)))
}

func (gw *AIGateway) discoverModelIDs(ctx context.Context, resolved resolvedModel) ([]string, error) {
	protocol := apiProtocol(resolved.APIStyle, resolved.Provider)
	if protocol != "openai" && protocol != "responses" {
		return nil, fmt.Errorf("model discovery is unsupported for %s protocol", protocol)
	}
	credentialHash := sha256.Sum256([]byte(strings.TrimSpace(resolved.APIKey)))
	cacheKey := fmt.Sprintf("%s|%s|%x",
		strings.ToLower(strings.TrimSpace(resolved.BaseURL)),
		strings.ToLower(strings.TrimSpace(resolved.APIStyle)), credentialHash,
	)

	now := time.Now()
	gw.modelDiscoveryMu.Lock()
	if gw.modelDiscoveryCache == nil {
		gw.modelDiscoveryCache = make(map[string]modelDiscoveryCacheEntry)
	}
	if gw.modelDiscoveryFlights == nil {
		gw.modelDiscoveryFlights = make(map[string]*modelDiscoveryFlight)
	}
	gw.pruneModelDiscoveryCacheLocked(now, "")
	if cached, ok := gw.modelDiscoveryCache[cacheKey]; ok && now.Before(cached.expiresAt) {
		gw.modelDiscoveryMu.Unlock()
		if cached.errText != "" {
			return nil, errors.New(cached.errText)
		}
		return append([]string(nil), cached.models...), nil
	}
	if flight, ok := gw.modelDiscoveryFlights[cacheKey]; ok {
		gw.modelDiscoveryMu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-flight.done:
			return append([]string(nil), flight.models...), flight.err
		}
	}
	flight := &modelDiscoveryFlight{done: make(chan struct{})}
	gw.modelDiscoveryFlights[cacheKey] = flight
	gw.modelDiscoveryMu.Unlock()

	discovered, err := gw.fetchModelIDs(ctx, resolved)
	cacheEntry := modelDiscoveryCacheEntry{models: append([]string(nil), discovered...)}
	if err != nil {
		cacheEntry.errText = err.Error()
		cacheEntry.expiresAt = time.Now().Add(modelDiscoveryFailureTTL)
	} else {
		cacheEntry.expiresAt = time.Now().Add(modelDiscoverySuccessTTL)
	}

	gw.modelDiscoveryMu.Lock()
	gw.modelDiscoveryCache[cacheKey] = cacheEntry
	gw.pruneModelDiscoveryCacheLocked(time.Now(), cacheKey)
	flight.models = append([]string(nil), discovered...)
	flight.err = err
	delete(gw.modelDiscoveryFlights, cacheKey)
	close(flight.done)
	gw.modelDiscoveryMu.Unlock()
	return discovered, err
}

func (gw *AIGateway) fetchModelIDs(ctx context.Context, resolved resolvedModel) ([]string, error) {
	endpoint, _, err := models.ResolveLLMModelListEndpoint(
		resolved.Provider, resolved.BaseURL, resolved.APIStyle,
	)
	if err != nil {
		return nil, fmt.Errorf("resolve model discovery endpoint: %w", err)
	}
	discoveryCtx, cancel := context.WithTimeout(ctx, modelDiscoveryTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(discoveryCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("build model discovery request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if resolved.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+resolved.APIKey)
	}
	resp, err := gw.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("model discovery request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusBadRequest {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxModelDiscoveryBytes))
		return nil, fmt.Errorf("model discovery returned HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxModelDiscoveryBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read model discovery response: %w", err)
	}
	if len(raw) > maxModelDiscoveryBytes {
		return nil, fmt.Errorf("model discovery response exceeds %d bytes", maxModelDiscoveryBytes)
	}
	modelIDs, err := models.ParseOpenAICompatibleModelIDs(raw)
	if err != nil {
		return nil, err
	}
	if len(modelIDs) == 0 {
		return nil, errors.New("model discovery response contained no generative model IDs")
	}
	return modelIDs, nil
}
