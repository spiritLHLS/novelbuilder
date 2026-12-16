package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/novelbuilder/backend/internal/models"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

// ProfileResolver is a minimal interface for looking up the active LLM profile from the database.
// This avoids a circular import with the services package.
type ProfileResolver interface {
	GetDefault(ctx context.Context) (*models.LLMProfileFull, error)
}

type AgentProfileResolver interface {
	ResolveForAgent(ctx context.Context, agentType string, projectID string) (map[string]interface{}, error)
}

// AIGateway routes all AI calls through the DB-configured default LLM profile.
// There is no config-file fallback; all model configuration lives in the database
// and is managed through the frontend Settings → AI 模型配置 page.
type AIGateway struct {
	profiles    ProfileResolver
	routes      AgentProfileResolver
	sessions    *redis.Client
	http        *http.Client
	httpTimeout time.Duration
	logger      *zap.Logger

	// MiMo-compatible relays are particularly sensitive to parallel, high-depth
	// streams. Gates are keyed by the profile rate-limit identity so unrelated
	// credentials never block each other and no request payload is shared.
	mimoGateMu sync.Mutex
	mimoGates  map[string]*mimoGateState

	unsupportedOpenAIParameterMu sync.RWMutex
	unsupportedOpenAIParameters  map[string]openAICapabilityCacheEntry
	openAICompletionTokenLimitMu sync.RWMutex
	openAICompletionTokenLimits  map[string]openAICompletionTokenLimitCacheEntry

	modelDiscoveryMu      sync.Mutex
	modelDiscoveryCache   map[string]modelDiscoveryCacheEntry
	modelDiscoveryFlights map[string]*modelDiscoveryFlight

	providerHealthMu sync.Mutex
	providerHealth   map[string]providerHealthEntry
}

const llmTLSHandshakeTimeout = 30 * time.Second

func newLLMHTTPClient(timeout time.Duration) *http.Client {
	transport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return &http.Client{Timeout: timeout, Transport: http.DefaultTransport}
	}
	clone := transport.Clone()
	// Several configured OpenAI-compatible relays negotiate TLS through a slow
	// upstream edge. The standard library's ten-second handshake window caused
	// deterministic failover before the much larger, task-scoped request budget
	// was relevant. Keep this bounded, but long enough for those relays.
	clone.TLSHandshakeTimeout = llmTLSHandshakeTimeout
	return &http.Client{Timeout: timeout, Transport: clone}
}

type ChatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type ChatRequest struct {
	Task            string        `json:"task"`
	TaskType        string        `json:"task_type"`
	ProjectID       string        `json:"project_id,omitempty"`
	AgentType       string        `json:"agent_type,omitempty"`
	SessionID       string        `json:"session_id"`
	Messages        []ChatMessage `json:"messages"`
	MaxTokens       int           `json:"max_tokens"`
	ModelName       string        `json:"model_name"`
	Temperature     float64       `json:"temperature"`
	ReasoningEffort string        `json:"reasoning_effort,omitempty"`
	// Only internal callers with a short visible-output budget can opt into
	// a larger total (reasoning + text) for a thinking DSH model. API callers
	// cannot raise their request cap through this field.
	DSHReasoningMaxTokens int `json:"-"`
}

type ChatResponse struct {
	Content             string   `json:"content"`
	Model               string   `json:"model"`
	RequestedModel      string   `json:"requested_model,omitempty"`
	ReportedModels      []string `json:"reported_models,omitempty"`
	ModelIdentityPolicy string   `json:"identity_policy,omitempty"`
	ModelIdentityMatch  bool     `json:"model_identity_match"`
	ReasoningEffort     string   `json:"reasoning_effort,omitempty"`
	TokensUsed          int      `json:"tokens_used"`
	InputTokens         int      `json:"input_tokens"`
	OutputTokens        int      `json:"output_tokens"`
	FailoverAttempts    int      `json:"failover_attempts,omitempty"`
	FailoverModels      []string `json:"failover_models,omitempty"`
	ResolvedProfileID   string   `json:"resolved_profile_id,omitempty"`
	FailoverProfileIDs  []string `json:"failover_profile_ids,omitempty"`
}

// resolvedModel holds all parameters needed to make an API call.
type resolvedModel struct {
	Provider             string
	APIStyle             string // normalized: "/chat/completions", "/messages", "/responses", "gemini", etc.
	APIKey               string
	ModelID              string // the model string sent to the provider (e.g. "gpt-4o")
	BaseURL              string
	MaxTokens            int
	ContextWindow        int
	Temperature          float64
	TopP                 *float64
	FrequencyPenalty     *float64
	PresencePenalty      *float64
	Seed                 *int
	ThinkingMode         string
	ThinkingBudget       int
	ReasoningEffort      string
	ReasoningDisabled    bool
	DSHBridge            bool
	AnthropicBeta        string
	OmitMaxTokens        bool
	OmitTemperature      bool
	StripReasoning       bool
	Task                 string
	ProfileName          string
	ProfileID            string
	RateLimitKey         string
	RPMLimit             int // 0 = unlimited
	TPMLimit             int // 0 = unlimited
	FailoverManaged      bool
	AutoDiscoverModels   bool
	FallbackModels       []string
	CatalogAuthenticated bool
}

const maxOpenAIResponseBytes int64 = 32 << 20

const defaultLLMHTTPTimeout = 30 * time.Minute
const minChapterProseHTTPTimeout = 3 * time.Minute
const minChapterPostProcessHTTPTimeout = 2 * time.Minute
const minChapterOutlineHTTPTimeout = 90 * time.Second
const maxQualityReviewHTTPTimeout = 90 * time.Second
const mimoReasoningOnlyStreamEventLimit = 768

type openAIChatWireResponse struct {
	Model          string                 `json:"model"`
	ReportedModels []string               `json:"-"`
	Choices        []openAIChatWireChoice `json:"choices"`
	Usage          struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		TotalTokens      int `json:"total_tokens"`
	} `json:"usage"`
}

type openAIChatWireChoice struct {
	Message struct {
		Content          string          `json:"content"`
		ReasoningContent json.RawMessage `json:"reasoning_content"`
	} `json:"message"`
	Delta struct {
		Content          string          `json:"content"`
		ReasoningContent json.RawMessage `json:"reasoning_content"`
	} `json:"delta"`
	Text string `json:"text"`
}

type openAIStreamNoContentError struct {
	Events          int
	ReasoningEvents int
	MalformedEvents int
	Done            bool
}

func (e *openAIStreamNoContentError) Error() string {
	return fmt.Sprintf(
		"OpenAI-compatible stream ended without message content (events=%d reasoning_events=%d malformed_events=%d done=%t)",
		e.Events, e.ReasoningEvents, e.MalformedEvents, e.Done,
	)
}

func (*openAIStreamNoContentError) AllowProviderFailover() bool { return true }

func NewAIGateway(
	profiles ProfileResolver,
	routes AgentProfileResolver,
	sessions *redis.Client,
	logger *zap.Logger,
	httpTimeout ...time.Duration,
) *AIGateway {
	timeout := defaultLLMHTTPTimeout
	if len(httpTimeout) > 0 && httpTimeout[0] > 0 {
		timeout = httpTimeout[0]
	}
	return &AIGateway{
		profiles:    profiles,
		routes:      routes,
		sessions:    sessions,
		http:        newLLMHTTPClient(timeout),
		httpTimeout: timeout,
		logger:      logger,
	}
}

// ResolveAgentConfig returns a defensive copy of the routed profile for an
// internal sidecar operation. Callers must keep the result transient: it can
// contain a decrypted API key and must never be stored in task payloads,
// metadata, sessions, logs, or API responses.
func (gw *AIGateway) ResolveAgentConfig(ctx context.Context, agentType, projectID string) (map[string]interface{}, error) {
	if gw == nil || gw.routes == nil {
		return nil, errors.New("project model routing is not configured")
	}
	cfg, err := gw.routes.ResolveForAgent(ctx, agentType, projectID)
	if err != nil {
		return nil, fmt.Errorf("resolve %s model for project: %w", agentType, err)
	}
	if len(cfg) == 0 {
		return nil, fmt.Errorf("no allowed %s model configured for project", agentType)
	}
	copyOfConfig := make(map[string]interface{}, len(cfg))
	for key, value := range cfg {
		copyOfConfig[key] = value
	}
	return copyOfConfig, nil
}

func (gw *AIGateway) httpClient() *http.Client {
	if gw != nil && gw.http != nil {
		return gw.http
	}
	return newLLMHTTPClient(defaultLLMHTTPTimeout)
}

const (
	mimoMaxConcurrentRequests = 1
	mimoStateCacheLimit       = 256
	mimoStateIdleTTL          = 30 * time.Minute
)

type mimoGateState struct {
	gate        chan struct{}
	nextAllowed time.Time
	lastUsed    time.Time
	users       int
}

func mimoRateLimitIdentity(r resolvedModel) string {
	return resolvedRateLimitIdentity(r)
}

func resolvedRateLimitIdentity(r resolvedModel) string {
	key := strings.TrimSpace(r.RateLimitKey)
	if key != "" {
		return key
	}
	credentialDigest := sha256.Sum256([]byte(strings.TrimSpace(r.APIKey)))
	return fmt.Sprintf("%s|%s|credential:%x",
		strings.TrimRight(strings.ToLower(strings.TrimSpace(r.BaseURL)), "/"),
		strings.ToLower(strings.TrimSpace(r.ModelID)), credentialDigest[:12])
}

func (gw *AIGateway) recordMimoRateLimit(r resolvedModel, delay time.Duration) {
	if gw == nil || delay <= 0 || !IsLongReasoningModel(r.ModelID) {
		return
	}
	key := mimoRateLimitIdentity(r)
	if key == "" {
		return
	}
	now := time.Now()
	gw.mimoGateMu.Lock()
	state := gw.ensureMimoStateLocked(key, now)
	nextAllowed := now.Add(delay)
	if nextAllowed.After(state.nextAllowed) {
		state.nextAllowed = nextAllowed
	}
	state.lastUsed = now
	gw.pruneMimoStatesLocked(now, key)
	gw.mimoGateMu.Unlock()
}

func (gw *AIGateway) ensureMimoStateLocked(key string, now time.Time) *mimoGateState {
	if gw.mimoGates == nil {
		gw.mimoGates = make(map[string]*mimoGateState)
	}
	state := gw.mimoGates[key]
	if state == nil {
		state = &mimoGateState{
			gate:     make(chan struct{}, mimoMaxConcurrentRequests),
			lastUsed: now,
		}
		gw.mimoGates[key] = state
	}
	return state
}

func (gw *AIGateway) pruneMimoStatesLocked(now time.Time, preserveKey string) {
	for key, state := range gw.mimoGates {
		if key == preserveKey || state == nil || state.users > 0 {
			continue
		}
		if !state.nextAllowed.After(now) && now.Sub(state.lastUsed) >= mimoStateIdleTTL {
			delete(gw.mimoGates, key)
		}
	}
	for len(gw.mimoGates) > mimoStateCacheLimit {
		oldestKey := ""
		var oldest time.Time
		for key, state := range gw.mimoGates {
			if key == preserveKey || state == nil || state.users > 0 {
				continue
			}
			if oldestKey == "" || state.lastUsed.Before(oldest) {
				oldestKey, oldest = key, state.lastUsed
			}
		}
		if oldestKey == "" {
			break
		}
		delete(gw.mimoGates, oldestKey)
	}
}

func (gw *AIGateway) waitMimoPacing(ctx context.Context, state *mimoGateState) error {
	for {
		gw.mimoGateMu.Lock()
		nextAllowed := state.nextAllowed
		gw.mimoGateMu.Unlock()
		wait := time.Until(nextAllowed)
		if wait <= 0 {
			return nil
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (gw *AIGateway) finishMimoRequestSlot(key string, state *mimoGateState, held bool) {
	if held {
		<-state.gate
	}
	now := time.Now()
	gw.mimoGateMu.Lock()
	if current := gw.mimoGates[key]; current == state {
		if state.users > 0 {
			state.users--
		}
		state.lastUsed = now
	}
	gw.pruneMimoStatesLocked(now, "")
	gw.mimoGateMu.Unlock()
}

func (gw *AIGateway) acquireMimoRequestSlot(ctx context.Context, r resolvedModel) (func(), error) {
	if !IsLongReasoningModel(r.ModelID) {
		return func() {}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	key := mimoRateLimitIdentity(r)
	if key == "" {
		return func() {}, nil
	}

	now := time.Now()
	gw.mimoGateMu.Lock()
	state := gw.ensureMimoStateLocked(key, now)
	state.users++
	state.lastUsed = now
	gw.pruneMimoStatesLocked(now, key)
	gw.mimoGateMu.Unlock()

	select {
	case state.gate <- struct{}{}:
		if err := gw.waitMimoPacing(ctx, state); err != nil {
			gw.finishMimoRequestSlot(key, state, true)
			return nil, err
		}
		var once sync.Once
		return func() {
			once.Do(func() { gw.finishMimoRequestSlot(key, state, true) })
		}, nil
	case <-ctx.Done():
		gw.finishMimoRequestSlot(key, state, false)
		return nil, ctx.Err()
	}
}

func (gw *AIGateway) httpClientForTask(task string) *http.Client {
	return gw.clientWithTimeout(gw.effectiveHTTPTimeoutForTask(task))
}

func (gw *AIGateway) openAIClient(r resolvedModel) *http.Client {
	// DSH returns the entire result only after local reasoning and persistence
	// finish. Keep a bounded deadline and honor shorter operator timeouts.
	if r.DSHBridge && r.Task == "review_chain" && r.MaxTokens > 4096 {
		return gw.clientWithTimeout(min(gw.effectiveHTTPTimeoutForTask(""), 4*time.Minute))
	}
	return gw.httpClientForTask(r.Task)
}

func (gw *AIGateway) clientWithTimeout(timeout time.Duration) *http.Client {
	base := gw.httpClient()
	if timeout <= 0 {
		return base
	}
	if timeout == base.Timeout {
		return base
	}
	// Keep the configured transport and policy surfaces so long-form task
	// clients share the same connection pool, proxy/TLS behavior, cookie jar,
	// and redirect checks. Only the deadline differs by task class.
	return &http.Client{
		Transport:     base.Transport,
		CheckRedirect: base.CheckRedirect,
		Jar:           base.Jar,
		Timeout:       timeout,
	}
}

func (gw *AIGateway) effectiveHTTPTimeoutForTask(task string) time.Duration {
	timeout := defaultLLMHTTPTimeout
	if gw != nil && gw.httpTimeout > 0 {
		timeout = gw.httpTimeout
	} else if gw != nil && gw.http != nil && gw.http.Timeout > 0 {
		timeout = gw.http.Timeout
	}
	switch strings.ToLower(strings.TrimSpace(task)) {
	case "review_chain":
		// Short reviewers return compact 4K JSON contracts. Letting one relay
		// inherit the long-form 30-minute client timeout can stall every role and
		// every chapter before the bounded model sequence gets a chance to move.
		if timeout > maxQualityReviewHTTPTimeout {
			return maxQualityReviewHTTPTimeout
		}
	case "chapter_generation", "chapter_regeneration", "chapter_style_revision", "chapter_length_adjustment",
		"long_term_review":
		if timeout < minChapterProseHTTPTimeout {
			return minChapterProseHTTPTimeout
		}
	case "state_settlement", "foreshadowing_extraction", "summarization":
		if timeout < minChapterPostProcessHTTPTimeout {
			return minChapterPostProcessHTTPTimeout
		}
	case "chapter_outline_generation":
		if timeout < minChapterOutlineHTTPTimeout {
			return minChapterOutlineHTTPTimeout
		}
	}
	return timeout
}

func isTimeoutLikeError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "client.timeout") ||
		strings.Contains(lower, "context deadline exceeded") ||
		strings.Contains(lower, "timeout awaiting response headers") ||
		strings.Contains(lower, "i/o timeout")
}

// normalizeAPIStyle converts legacy style names to path-based values.
func normalizeAPIStyle(s string) string {
	return models.NormalizeLLMAPIStyle(s)
}

// normalizeResolvedEndpoint keeps direct internal callers and DB-backed
// profiles on the same base-url/api-style contract. Invalid transient configs
// are left to the request builder to report; validated profiles always take the
// canonical path below.
func normalizeResolvedEndpoint(r resolvedModel) resolvedModel {
	baseURL, apiStyle, err := models.NormalizeLLMEndpoint(r.Provider, r.BaseURL, r.APIStyle)
	if err == nil {
		r.BaseURL = baseURL
		r.APIStyle = apiStyle
	}
	return r
}

// apiProtocol returns the dispatch protocol key based on api_style,
// falling back to provider when api_style is empty.
func apiProtocol(apiStyle, provider string) string {
	if apiStyle != "" {
		if strings.HasSuffix(apiStyle, "/messages") {
			return "anthropic"
		}
		if strings.HasSuffix(apiStyle, "/responses") {
			return "responses"
		}
		if apiStyle == "gemini" {
			return "gemini"
		}
		return "openai"
	}
	if provider == "anthropic" {
		return "anthropic"
	}
	return "openai"
}

// resolveModel returns the model parameters from the DB default profile.
func (gw *AIGateway) resolveModel(ctx context.Context, req ChatRequest) (resolvedModel, error) {
	profile, err := gw.profiles.GetDefault(ctx)
	if err != nil {
		return resolvedModel{}, fmt.Errorf("fetch default LLM profile: %w", err)
	}
	if profile == nil {
		return resolvedModel{}, fmt.Errorf(
			"no default AI model configured — please add a profile in Settings → AI 模型配置 and mark it as default")
	}
	resolved := resolvedModel{
		Provider:         profile.Provider,
		APIStyle:         normalizeAPIStyle(profile.APIStyle),
		APIKey:           profile.APIKey,
		ModelID:          profile.ModelName,
		BaseURL:          profile.BaseURL,
		MaxTokens:        profile.MaxTokens,
		ContextWindow:    profile.ContextWindow,
		Temperature:      profile.Temperature,
		TopP:             profile.TopP,
		FrequencyPenalty: profile.FrequencyPenalty,
		PresencePenalty:  profile.PresencePenalty,
		Seed:             profile.Seed,
		ThinkingMode:     profile.ThinkingMode,
		ThinkingBudget:   profile.ThinkingBudget,
		ReasoningEffort:  profile.ReasoningEffort,
		AnthropicBeta:    profile.AnthropicBeta,
		OmitMaxTokens:    profile.OmitMaxTokens,
		OmitTemperature:  profile.OmitTemperature,
		StripReasoning:   true,
		Task:             chatRequestTask(req),
		ProfileName:      profile.Name,
		RateLimitKey:     profile.ID,
		RPMLimit:         profile.RPMLimit,
		TPMLimit:         profile.TPMLimit,
	}
	resolved = normalizeResolvedEndpoint(resolved)
	if resolved.MaxTokens <= 0 {
		resolved.OmitMaxTokens = true
	}
	if req.MaxTokens > 0 {
		resolved.MaxTokens = req.MaxTokens
	}
	if req.Temperature > 0 {
		resolved.Temperature = req.Temperature
	}
	task := chatRequestTask(req)
	if strings.TrimSpace(req.ReasoningEffort) != "" {
		resolved.ReasoningEffort = models.EffectiveReasoningEffort(resolved.ModelID, req.ReasoningEffort)
	}
	resolved.ReasoningEffort = effectiveTaskReasoningEffort(resolved.ModelID, task, resolved.ReasoningEffort)
	resolved.MaxTokens = effectiveTaskMaxTokens(resolved.ModelID, task, resolved.MaxTokens)
	resolved.OmitMaxTokens = defaultTaskOmitMaxTokens(
		resolved.ModelID, task, resolved.OmitMaxTokens,
	)
	return applyTaskRuntimePolicy(ctx, resolved), nil
}

func (gw *AIGateway) Chat(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
	hasProjectRoute := req.ProjectID != "" || req.AgentType != ""
	if hasProjectRoute && (req.ProjectID == "" || req.AgentType == "") {
		return nil, errors.New("project_id and agent_type must be provided together")
	}
	// The routing service also owns the global default profile and its ranked
	// fallback chain. Use it for unscoped calls when available so those calls do
	// not silently bypass provider rotation and the shared retry budget.
	if gw != nil && gw.routes != nil {
		cfg, err := gw.routes.ResolveForAgent(ctx, req.AgentType, req.ProjectID)
		if err != nil {
			if hasProjectRoute {
				return nil, fmt.Errorf("resolve %s model for project: %w", req.AgentType, err)
			}
			return nil, fmt.Errorf("resolve default model route: %w", err)
		}
		if len(cfg) == 0 {
			if hasProjectRoute {
				return nil, fmt.Errorf("no allowed %s model configured for project", req.AgentType)
			}
			return nil, errors.New("no default AI model route configured")
		}
		return gw.ChatWithConfig(ctx, req, cfg)
	}
	if hasProjectRoute {
		return nil, errors.New("project model routing is not configured")
	}
	if gw == nil || gw.profiles == nil {
		return nil, errors.New("AI model routing is not configured")
	}
	resolved, err := gw.resolveModel(ctx, req)
	if err != nil {
		return nil, err
	}
	sessionID := scopeChatSessionID(
		req.ProjectID, req.AgentType, resolveChatSessionID(ctx, "", req.SessionID),
	)
	preparedMessages := withRuntimeTokenBudget(
		gw.prepareSessionMessages(ctx, sessionID, req.Messages), resolved,
	)
	if gw.logger != nil {
		gw.logger.Info("AI Chat request",
			zap.String("profile", resolved.ProfileName),
			zap.String("model", resolved.ModelID),
			zap.String("api_style", resolved.APIStyle),
			zap.String("task", req.Task),
			zap.String("session_id", sessionID),
			zap.Int("messages", len(preparedMessages)),
			zap.Int("max_tokens", resolved.MaxTokens),
			zap.Bool("max_tokens_on_wire", !resolved.OmitMaxTokens),
			zap.Bool("temperature_on_wire", !resolved.OmitTemperature),
			zap.String("reasoning_effort", resolved.ReasoningEffort),
			zap.Bool("reasoning_effort_on_wire",
				models.EffectiveReasoningEffort(resolved.ModelID, resolved.ReasoningEffort) != ""),
			zap.Bool("streaming",
				IsLongReasoningModel(resolved.ModelID) &&
					mimoTaskUsesStreaming(resolved.Task)))
	}

	response, err := gw.dispatchChat(ctx, resolved, preparedMessages)
	if err != nil {
		return nil, err
	}
	if resolved.StripReasoning {
		response.Content = stripLeadingReasoningBlocks(response.Content)
	}
	gw.persistSessionMessages(sessionID, req.Messages, response.Content)
	return response, nil
}

func (gw *AIGateway) dispatchChat(ctx context.Context, resolved resolvedModel, msgs []ChatMessage) (*ChatResponse, error) {
	resolved = normalizeResolvedEndpoint(resolved)
	switch apiProtocol(resolved.APIStyle, resolved.Provider) {
	case "openai":
		return gw.chatOpenAI(ctx, resolved, msgs)
	case "anthropic":
		return gw.chatAnthropic(ctx, resolved, msgs)
	case "responses":
		return gw.chatResponses(ctx, resolved, msgs)
	case "gemini":
		return gw.chatGemini(ctx, resolved, msgs)
	}
	return nil, fmt.Errorf("unsupported api_style: %q (provider: %s)", resolved.APIStyle, resolved.Provider)
}

// resolvedFromCfg builds a resolvedModel from an explicit credentials map.
func resolvedFromCfg(cfg map[string]interface{}, req ChatRequest) resolvedModel {
	return resolvedFromCfgContext(context.Background(), cfg, req)
}

func optionalFloat64FromConfig(cfg map[string]interface{}, key string) *float64 {
	value, exists := cfg[key]
	if !exists || value == nil {
		return nil
	}
	var resolved float64
	switch typed := value.(type) {
	case float64:
		resolved = typed
	case float32:
		resolved = float64(typed)
	case int:
		resolved = float64(typed)
	case int64:
		resolved = float64(typed)
	case json.Number:
		parsed, err := typed.Float64()
		if err != nil {
			return nil
		}
		resolved = parsed
	default:
		return nil
	}
	return &resolved
}

func optionalIntFromConfig(cfg map[string]interface{}, key string) *int {
	value, exists := cfg[key]
	if !exists || value == nil {
		return nil
	}
	var resolved int
	switch typed := value.(type) {
	case int:
		resolved = typed
	case int64:
		resolved = int(typed)
	case float64:
		if typed != float64(int(typed)) {
			return nil
		}
		resolved = int(typed)
	case json.Number:
		parsed, err := typed.Int64()
		if err != nil {
			return nil
		}
		resolved = int(parsed)
	default:
		return nil
	}
	return &resolved
}

func resolvedFromCfgContext(ctx context.Context, cfg map[string]interface{}, req ChatRequest) resolvedModel {
	apiKey, _ := cfg["api_key"].(string)
	model, _ := cfg["model"].(string)
	baseURL, _ := cfg["base_url"].(string)
	provider, _ := cfg["provider"].(string)
	rawStyle, _ := cfg["api_style"].(string)
	apiStyle := normalizeAPIStyle(rawStyle)
	omitMaxTokens, _ := cfg["omit_max_tokens"].(bool)
	omitTemperature, _ := cfg["omit_temperature"].(bool)
	stripReasoning := true
	if value, exists := cfg["strip_reasoning"]; exists {
		if enabled, ok := value.(bool); ok {
			stripReasoning = enabled
		}
	}

	if provider == "" {
		switch {
		case baseURL == "":
			provider = "openai"
		case strings.HasPrefix(baseURL, "https://api.anthropic.com"):
			provider = "anthropic"
		default:
			provider = "openai_compatible"
		}
	}

	maxTokens := 4096
	profileMaxTokens := 0
	if v, ok := cfg["max_tokens"]; ok {
		if configured, valid := configInt(v); valid {
			maxTokens = configured
			if configured > 0 {
				profileMaxTokens = configured
			}
		}
	}
	if maxTokens <= 0 {
		omitMaxTokens = true
	}
	contextWindow := 0
	if v, ok := cfg["context_window"]; ok {
		switch cv := v.(type) {
		case int:
			contextWindow = cv
		case float64:
			contextWindow = int(cv)
		}
	}
	temperature := 0.7
	if v, ok := cfg["temperature"]; ok {
		if tv, ok := v.(float64); ok {
			temperature = tv
		}
	}
	localBridge, _ := cfg["dsh_bridge"].(bool)
	if req.MaxTokens > 0 {
		maxTokens = req.MaxTokens
	}
	if req.Temperature > 0 {
		temperature = req.Temperature
	}
	topP := optionalFloat64FromConfig(cfg, "top_p")
	frequencyPenalty := optionalFloat64FromConfig(cfg, "frequency_penalty")
	presencePenalty := optionalFloat64FromConfig(cfg, "presence_penalty")
	seed := optionalIntFromConfig(cfg, "seed")
	task := chatRequestTask(req)
	maxTokens = effectiveTaskMaxTokens(model, task, maxTokens)
	omitMaxTokens = defaultTaskOmitMaxTokens(model, task, omitMaxTokens)
	rpmLimit := 0
	if v, ok := cfg["rpm_limit"]; ok {
		switch rv := v.(type) {
		case int:
			rpmLimit = rv
		case float64:
			rpmLimit = int(rv)
		}
	}
	tpmLimit := 0
	if v, ok := cfg["tpm_limit"]; ok {
		switch tv := v.(type) {
		case int:
			tpmLimit = tv
		case float64:
			tpmLimit = int(tv)
		}
	}
	rateLimitKey, _ := cfg["rate_limit_key"].(string)
	profileID, _ := cfg["profile_id"].(string)
	profileName, _ := cfg["profile_name"].(string)
	autoDiscoverModels, _ := cfg["auto_discover_models"].(bool)
	fallbackModels := stringSliceFromConfig(cfg["fallback_models"])
	thinkingMode, _ := cfg["thinking_mode"].(string)
	thinkingBudget := 0
	if v, ok := cfg["thinking_budget"]; ok {
		switch bv := v.(type) {
		case int:
			thinkingBudget = bv
		case float64:
			thinkingBudget = int(bv)
		}
	}
	reasoningEffort, _ := cfg["reasoning_effort"].(string)
	if strings.TrimSpace(req.ReasoningEffort) != "" {
		reasoningEffort = models.EffectiveReasoningEffort(model, req.ReasoningEffort)
	}
	reasoningEffort = effectiveTaskReasoningEffort(model, task, reasoningEffort)
	anthropicBeta, _ := cfg["anthropic_beta"].(string)

	resolved := applyTaskRuntimePolicy(ctx, normalizeResolvedEndpoint(resolvedModel{
		Provider:           provider,
		APIStyle:           apiStyle,
		APIKey:             apiKey,
		ModelID:            model,
		BaseURL:            baseURL,
		MaxTokens:          maxTokens,
		ContextWindow:      contextWindow,
		Temperature:        temperature,
		TopP:               topP,
		FrequencyPenalty:   frequencyPenalty,
		PresencePenalty:    presencePenalty,
		Seed:               seed,
		ThinkingMode:       thinkingMode,
		ThinkingBudget:     thinkingBudget,
		ReasoningEffort:    reasoningEffort,
		DSHBridge:          localBridge,
		AnthropicBeta:      anthropicBeta,
		OmitMaxTokens:      omitMaxTokens,
		OmitTemperature:    omitTemperature,
		StripReasoning:     stripReasoning,
		Task:               task,
		ProfileName:        profileName,
		ProfileID:          profileID,
		RateLimitKey:       rateLimitKey,
		RPMLimit:           rpmLimit,
		TPMLimit:           tpmLimit,
		AutoDiscoverModels: autoDiscoverModels,
		FallbackModels:     fallbackModels,
	}))
	// A positive profile max_tokens value is the operator hard limit for chapter
	// generation and revision calls. Request-specific budgets and project task
	// policies may lower it, but must not make a long prose request exceed it. A
	// zero value keeps the existing provider-default/omit behavior. Structured
	// review tasks retain their task-specific minimums for backward compatibility.
	if profileMaxTokens > 0 && profileMaxTokensHardCapsChapterTask(task) &&
		!resolved.OmitMaxTokens && resolved.MaxTokens > profileMaxTokens {
		resolved.MaxTokens = profileMaxTokens
	}
	if localBridge {
		if resolved.ReasoningDisabled {
			resolved.ReasoningEffort = "none"
		}
		effort := strings.ToLower(strings.TrimSpace(resolved.ReasoningEffort))
		if req.MaxTokens > 0 && req.DSHReasoningMaxTokens > req.MaxTokens && effort != "" && effort != "off" && effort != "none" {
			// Reapply the task and context limits to the total allowance. An
			// explicitly smaller user budget always takes precedence.
			req.MaxTokens = req.DSHReasoningMaxTokens
			resolved.MaxTokens = req.MaxTokens
			resolved = applyTaskRuntimePolicy(ctx, resolved)
		}
		// The local service has an explicit bounded contract. A generic provider
		// policy that omits max_tokens must not silently discard a UI/task cap.
		resolved.OmitMaxTokens = false
		if req.MaxTokens > 0 && resolved.MaxTokens > req.MaxTokens {
			resolved.MaxTokens = req.MaxTokens
		}
		if profileMaxTokens > 0 && resolved.MaxTokens > profileMaxTokens {
			resolved.MaxTokens = profileMaxTokens
		}
	}
	return resolved
}

func profileMaxTokensHardCapsChapterTask(task string) bool {
	task = strings.ToLower(strings.TrimSpace(task))
	return task == "completed_book_repair" || strings.HasPrefix(task, "chapter_")
}

func chatRequestTask(req ChatRequest) string {
	if task := strings.TrimSpace(req.Task); task != "" {
		return task
	}
	return strings.TrimSpace(req.TaskType)
}

func effectiveTaskMaxTokens(modelID, task string, configured int) int {
	if configured <= 0 || !IsLongReasoningModel(modelID) {
		return configured
	}
	type tokenRange struct{ min, max int }
	limits := map[string]tokenRange{
		"blueprint_generation":                 {8_192, 16_384},
		"blueprint_generation_repair":          {8_192, 16_384},
		"blueprint_context_map":                {2_048, 8_192},
		"blueprint_context_reduce":             {2_048, 8_192},
		"blueprint_architecture_core":          {2_048, 8_192},
		"blueprint_architecture_world":         {2_048, 8_192},
		"blueprint_architecture_characters":    {2_048, 8_192},
		"blueprint_architecture_timeline":      {2_048, 12_288},
		"blueprint_architecture_foreshadowing": {2_048, 8_192},
		"blueprint_volume_batch_generation":    {4_096, 12_288},
		"blueprint_volume_reduce":              {4_096, 12_288},
		"blueprint_hierarchy_synthesis":        {4_096, 12_288},
		"blueprint_hierarchy_validation":       {2_048, 8_192},
		"chapter_outline_generation":           {8_192, 12_288},
		"chapter_generation":                   {8_192, 65_536},
		"chapter_regeneration":                 {8_192, 65_536},
		"chapter_segment_generation":           {4_096, 8_192},
		"chapter_segment_final":                {2_048, 4_096},
		"chapter_segment_revision":             {4_096, 8_192},
		"chapter_style_revision":               {8_192, 32_768},
		"chapter_length_adjustment":            {4_096, 32_768},
		// Each short reviewer has a deliberately compact JSON contract. Honor the
		// caller's 4096-token bound so hidden reasoning cannot silently triple the
		// cost and latency of every role and every chapter attempt.
		"review_chain":             {4_096, 4_096},
		"long_term_review":         {12_288, 24_576},
		"state_settlement":         {4_096, 8_192},
		"foreshadowing_extraction": {4_096, 8_192},
		"summarization":            {2_048, 4_096},
	}
	limit, ok := limits[strings.ToLower(strings.TrimSpace(task))]
	if !ok {
		return configured
	}
	if configured < limit.min {
		return limit.min
	}
	if configured > limit.max {
		return limit.max
	}
	return configured
}

func defaultTaskOmitMaxTokens(modelID, task string, configured bool) bool {
	if IsLongReasoningModel(modelID) {
		switch strings.ToLower(strings.TrimSpace(task)) {
		case "llm_profile_probe":
			// Connectivity probes do not need an output ceiling. Generation tasks
			// honor the profile first and the project task policy afterwards.
			return true
		}
	}
	return configured
}

func effectiveTaskReasoningEffort(modelID, task, configured string) string {
	configured = models.EffectiveReasoningEffort(modelID, configured)
	if IsLongReasoningModel(modelID) &&
		strings.EqualFold(strings.TrimSpace(task), "llm_profile_probe") {
		// Connectivity probes do not benefit from forced reasoning depth.
		return ""
	}
	return configured
}

// ChatWithConfig performs a chat using an explicitly provided credentials map.
// Falls back to Chat() only when cfg is nil or does not identify a target model.
func (gw *AIGateway) ChatWithConfig(ctx context.Context, req ChatRequest, cfg map[string]interface{}) (*ChatResponse, error) {
	if cfg == nil {
		return gw.Chat(ctx, req)
	}
	apiKey, _ := cfg["api_key"].(string)
	model, _ := cfg["model"].(string)
	baseURL, _ := cfg["base_url"].(string)
	if apiKey == "" && model == "" && baseURL == "" {
		if req.ProjectID != "" || req.AgentType != "" {
			return nil, errors.New("resolved project model configuration is incomplete")
		}
		return gw.Chat(ctx, req)
	}
	if strings.TrimSpace(model) == "" || strings.TrimSpace(baseURL) == "" {
		return nil, errors.New("resolved model configuration requires model and base_url")
	}
	sessionID := scopeChatSessionID(
		req.ProjectID, req.AgentType,
		resolveChatSessionID(ctx, sessionIDFromConfig(cfg), req.SessionID),
	)
	baseMessages := gw.prepareSessionMessages(ctx, sessionID, req.Messages)
	response, resolved, err := gw.dispatchChatWithFailover(ctx, req, cfg, baseMessages)
	if err != nil {
		return nil, err
	}
	if resolved.StripReasoning {
		response.Content = stripLeadingReasoningBlocks(response.Content)
	}
	gw.persistSessionMessages(sessionID, req.Messages, response.Content)
	return response, nil
}

func stripLeadingReasoningBlocks(content string) string {
	result := strings.TrimSpace(content)
	for {
		removed := false
		for _, tag := range []string{"think", "analysis"} {
			lower := strings.ToLower(result)
			opening := "<" + tag
			if !strings.HasPrefix(lower, opening) {
				continue
			}
			openingEnd := strings.Index(lower, ">")
			if openingEnd < len(opening) {
				continue
			}
			closing := "</" + tag + ">"
			closingStart := strings.Index(lower[openingEnd+1:], closing)
			if closingStart < 0 {
				continue
			}
			result = strings.TrimSpace(result[openingEnd+1+closingStart+len(closing):])
			removed = true
			break
		}
		if !removed {
			return result
		}
	}
}

func (gw *AIGateway) waitRateLimits(ctx context.Context, r resolvedModel, messages []ChatMessage) error {
	key := resolvedRateLimitIdentity(r)
	tokenCharge := estimatedTokenCharge(r, messages)
	if shared, err := waitSharedRateLimits(ctx, gw.sessions, key, r.RPMLimit, r.TPMLimit, tokenCharge, gw.logger); err != nil {
		return err
	} else if shared {
		return nil
	}
	return waitLocalRateLimits(ctx, key, r.RPMLimit, r.TPMLimit, tokenCharge, gw.logger)
}
