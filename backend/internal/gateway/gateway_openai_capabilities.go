package gateway

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

var openAICompletionTokenLimitPattern = regexp.MustCompile(`(?i)(?:at\s+most|maximum(?:\s+is|\s+of)?|up\s+to)\s+([0-9][0-9_,]*)\s+(?:completion\s+)?tokens?`)

// Optional sampling controls are sent only when a profile explicitly enables
// them. Capability observations are scoped per endpoint/model/profile so one
// relay rejecting a field never changes another profile's request contract.
var optionalOpenAIRequestParameters = []string{
	"reasoning_effort",
	"top_p",
	"frequency_penalty",
	"presence_penalty",
	"seed",
}

const openAIRequiresMaxCompletionTokensCapability = "requires_max_completion_tokens"

const (
	openAICapabilityCacheTTL        = 6 * time.Hour
	openAICapabilityCacheLimit      = 1_024
	openAICompletionLimitCacheLimit = 512
)

type openAICapabilityCacheEntry struct {
	expiresAt time.Time
}

type openAICompletionTokenLimitCacheEntry struct {
	limit     int
	expiresAt time.Time
}

func (gw *AIGateway) pruneOpenAICapabilitiesLocked(now time.Time, preserveKey string) {
	for key, entry := range gw.unsupportedOpenAIParameters {
		if key != preserveKey && !now.Before(entry.expiresAt) {
			delete(gw.unsupportedOpenAIParameters, key)
		}
	}
	for len(gw.unsupportedOpenAIParameters) > openAICapabilityCacheLimit {
		oldestKey := ""
		var oldestExpiry time.Time
		for key, entry := range gw.unsupportedOpenAIParameters {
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
		delete(gw.unsupportedOpenAIParameters, oldestKey)
	}
}

func (gw *AIGateway) pruneOpenAICompletionLimitsLocked(now time.Time, preserveKey string) {
	for key, entry := range gw.openAICompletionTokenLimits {
		if key != preserveKey && !now.Before(entry.expiresAt) {
			delete(gw.openAICompletionTokenLimits, key)
		}
	}
	for len(gw.openAICompletionTokenLimits) > openAICompletionLimitCacheLimit {
		oldestKey := ""
		var oldestExpiry time.Time
		for key, entry := range gw.openAICompletionTokenLimits {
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
		delete(gw.openAICompletionTokenLimits, oldestKey)
	}
}

func (gw *AIGateway) applyCachedOpenAIRequestCapabilities(r resolvedModel, payload map[string]interface{}) {
	gw.removeCachedUnsupportedOpenAIParameters(r, payload)
	if !gw.openAIParameterUnsupported(r, openAIRequiresMaxCompletionTokensCapability) {
		return
	}
	if value, exists := payload["max_tokens"]; exists {
		payload["max_completion_tokens"] = value
		delete(payload, "max_tokens")
	}
}

func (gw *AIGateway) rememberOpenAIRequiresMaxCompletionTokens(r resolvedModel) bool {
	return gw.rememberUnsupportedOpenAIParameter(r, openAIRequiresMaxCompletionTokensCapability)
}

func (gw *AIGateway) removeCachedUnsupportedOpenAIParameters(r resolvedModel, payload map[string]interface{}) {
	for _, parameter := range optionalOpenAIRequestParameters {
		if gw.openAIParameterUnsupported(r, parameter) {
			delete(payload, parameter)
		}
	}
}

func (gw *AIGateway) removeRejectedOpenAIParameter(r resolvedModel, payload map[string]interface{}, errorBody []byte) (string, bool) {
	for _, parameter := range optionalOpenAIRequestParameters {
		if _, sent := payload[parameter]; !sent || !openAIErrorRejectsParameter(errorBody, parameter) {
			continue
		}
		gw.rememberUnsupportedOpenAIParameter(r, parameter)
		delete(payload, parameter)
		return parameter, true
	}
	return "", false
}

func openAIParameterCapabilityKey(r resolvedModel, parameter string) string {
	return openAIProviderCapabilityIdentity(r) + "|" + strings.ToLower(strings.TrimSpace(parameter))
}

func openAIProviderCapabilityIdentity(r resolvedModel) string {
	return resolvedRateLimitIdentity(r) + "|" +
		strings.TrimRight(strings.ToLower(strings.TrimSpace(r.BaseURL)), "/") + "|" +
		strings.ToLower(strings.TrimSpace(r.ModelID))
}

func (gw *AIGateway) openAIParameterUnsupported(r resolvedModel, parameter string) bool {
	if gw == nil {
		return false
	}
	key := openAIParameterCapabilityKey(r, parameter)
	now := time.Now()
	gw.unsupportedOpenAIParameterMu.RLock()
	entry, unsupported := gw.unsupportedOpenAIParameters[key]
	gw.unsupportedOpenAIParameterMu.RUnlock()
	if !unsupported || now.Before(entry.expiresAt) {
		return unsupported
	}
	gw.unsupportedOpenAIParameterMu.Lock()
	if current, exists := gw.unsupportedOpenAIParameters[key]; exists && !now.Before(current.expiresAt) {
		delete(gw.unsupportedOpenAIParameters, key)
	}
	gw.unsupportedOpenAIParameterMu.Unlock()
	return false
}

// rememberUnsupportedOpenAIParameter caches only a provider capability, never
// prompts or credentials. The key scopes the result to one endpoint/model/profile.
func (gw *AIGateway) rememberUnsupportedOpenAIParameter(r resolvedModel, parameter string) bool {
	if gw == nil {
		return false
	}
	key := openAIParameterCapabilityKey(r, parameter)
	now := time.Now()
	gw.unsupportedOpenAIParameterMu.Lock()
	defer gw.unsupportedOpenAIParameterMu.Unlock()
	if gw.unsupportedOpenAIParameters == nil {
		gw.unsupportedOpenAIParameters = make(map[string]openAICapabilityCacheEntry)
	}
	gw.pruneOpenAICapabilitiesLocked(now, "")
	if entry, exists := gw.unsupportedOpenAIParameters[key]; exists && now.Before(entry.expiresAt) {
		return false
	}
	gw.unsupportedOpenAIParameters[key] = openAICapabilityCacheEntry{expiresAt: now.Add(openAICapabilityCacheTTL)}
	gw.pruneOpenAICapabilitiesLocked(now, key)
	return true
}

func openAIErrorRejectsParameter(body []byte, parameter string) bool {
	lower := strings.ToLower(string(body))
	parameter = strings.ToLower(strings.TrimSpace(parameter))
	if parameter == "" || !strings.Contains(lower, parameter) {
		return false
	}
	return strings.Contains(lower, "unrecognized request argument") ||
		strings.Contains(lower, "unknown parameter") ||
		strings.Contains(lower, "unsupported parameter") ||
		strings.Contains(lower, "parameter is not supported")
}

func openAICompletionTokenLimitKey(r resolvedModel) string {
	return openAIProviderCapabilityIdentity(r) + "|completion_token_limit"
}

func (gw *AIGateway) openAICompletionTokenLimit(r resolvedModel) int {
	if gw == nil {
		return 0
	}
	key := openAICompletionTokenLimitKey(r)
	now := time.Now()
	gw.openAICompletionTokenLimitMu.RLock()
	entry, exists := gw.openAICompletionTokenLimits[key]
	gw.openAICompletionTokenLimitMu.RUnlock()
	if !exists {
		return 0
	}
	if now.Before(entry.expiresAt) {
		return entry.limit
	}
	gw.openAICompletionTokenLimitMu.Lock()
	if current, ok := gw.openAICompletionTokenLimits[key]; ok && !now.Before(current.expiresAt) {
		delete(gw.openAICompletionTokenLimits, key)
	}
	gw.openAICompletionTokenLimitMu.Unlock()
	return 0
}

// rememberOpenAICompletionTokenLimit retains the tightest explicit provider
// ceiling seen for one endpoint/model/profile. This is process-local because
// remote capabilities may legitimately change after a profile is edited.
func (gw *AIGateway) rememberOpenAICompletionTokenLimit(r resolvedModel, limit int) bool {
	if gw == nil || limit <= 0 {
		return false
	}
	key := openAICompletionTokenLimitKey(r)
	now := time.Now()
	gw.openAICompletionTokenLimitMu.Lock()
	defer gw.openAICompletionTokenLimitMu.Unlock()
	if gw.openAICompletionTokenLimits == nil {
		gw.openAICompletionTokenLimits = make(map[string]openAICompletionTokenLimitCacheEntry)
	}
	gw.pruneOpenAICompletionLimitsLocked(now, "")
	previous := gw.openAICompletionTokenLimits[key]
	if now.Before(previous.expiresAt) && previous.limit > 0 && previous.limit <= limit {
		return false
	}
	gw.openAICompletionTokenLimits[key] = openAICompletionTokenLimitCacheEntry{
		limit: limit, expiresAt: now.Add(openAICapabilityCacheTTL),
	}
	gw.pruneOpenAICompletionLimitsLocked(now, key)
	return true
}

func applyOpenAICompletionTokenLimit(payload map[string]interface{}, limit int) bool {
	if limit <= 0 {
		return false
	}
	for _, parameter := range []string{"max_tokens", "max_completion_tokens"} {
		value, exists := payload[parameter]
		if !exists {
			continue
		}
		requested, ok := value.(int)
		if !ok || requested <= limit {
			continue
		}
		payload[parameter] = limit
		return true
	}
	return false
}

func openAICompletionTokenLimitFromError(body []byte) int {
	match := openAICompletionTokenLimitPattern.FindSubmatch(body)
	if len(match) != 2 {
		return 0
	}
	normalized := strings.NewReplacer("_", "", ",", "").Replace(string(match[1]))
	limit, err := strconv.Atoi(normalized)
	if err != nil || limit <= 0 {
		return 0
	}
	return limit
}
