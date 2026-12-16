package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/novelbuilder/backend/internal/gateway"
	"github.com/novelbuilder/backend/internal/models"
	"github.com/novelbuilder/backend/internal/services"
	"go.uber.org/zap"
)

var llmModelDiscoveryHTTPClient = &http.Client{
	Timeout: 20 * time.Second,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 3 {
			return fmt.Errorf("too many model discovery redirects")
		}
		return validateTestURL(req.URL.String())
	},
}

func allowLocalLLMEndpoints() bool {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv("ALLOW_LOCAL_LLM_ENDPOINTS")))
	if raw == "" {
		return true
	}
	return raw != "0" && raw != "false" && raw != "no" && raw != "off"
}

func isCarrierGradeNAT(ip net.IP) bool {
	_, block, _ := net.ParseCIDR("100.64.0.0/10")
	return block != nil && block.Contains(ip)
}

// validateTestURL protects the LLM test/discovery endpoints from dangerous
// targets while still allowing local Ollama/OpenAI-compatible deployments by
// default. Set ALLOW_LOCAL_LLM_ENDPOINTS=false in hardened multi-user installs.
func validateTestURL(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid url: %w", err)
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return fmt.Errorf("url scheme must be http or https")
	}
	host := u.Hostname()
	if host == "" {
		return fmt.Errorf("url host is empty")
	}
	allowLocal := allowLocalLLMEndpoints()
	checkIP := func(ip net.IP) error {
		if ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() {
			return fmt.Errorf("url must not point to a link-local, multicast, or unspecified address")
		}
		if allowLocal && (ip.IsLoopback() || ip.IsPrivate() || isCarrierGradeNAT(ip)) {
			return nil
		}
		if ip.IsLoopback() || ip.IsPrivate() || isCarrierGradeNAT(ip) {
			return fmt.Errorf("url must not point to a loopback/private/internal network address")
		}
		if !ip.IsGlobalUnicast() {
			return fmt.Errorf("url must point to a globally routable address")
		}
		return nil
	}
	if ip := net.ParseIP(host); ip != nil {
		return checkIP(ip)
	}
	ips, err := net.LookupIP(host)
	if err != nil {
		return fmt.Errorf("cannot resolve url host: %w", err)
	}
	for _, ip := range ips {
		if err := checkIP(ip); err != nil {
			return err
		}
	}
	return nil
}

func (h *Handler) ListLLMProfiles(c *gin.Context) {
	profiles, err := h.llmProfiles.List(c.Request.Context())
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	if profiles == nil {
		profiles = []models.LLMProfile{}
	}
	c.JSON(200, gin.H{"data": profiles})
}

func (h *Handler) ListLLMProfileUsage(c *gin.Context) {
	usage, err := h.llmProfiles.Usage(c.Request.Context())
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	if usage == nil {
		usage = []models.LLMProfileUsage{}
	}
	c.JSON(200, gin.H{"data": usage})
}

func validateCreateLLMProfileRequest(req models.CreateLLMProfileRequest) error {
	if strings.TrimSpace(req.Name) == "" {
		return errors.New("name is required")
	}
	if strings.TrimSpace(req.Provider) == "" {
		return errors.New("provider is required")
	}
	if strings.TrimSpace(req.BaseURL) == "" {
		return errors.New("base_url is required")
	}
	if strings.TrimSpace(req.APIKey) == "" && req.Provider != "openai_compatible" {
		return errors.New("api_key is required")
	}
	if strings.TrimSpace(req.ModelName) == "" {
		return errors.New("model_name is required")
	}
	if req.MaxTokens != 0 && req.MaxTokens < 100 {
		return fmt.Errorf("max_tokens must be at least 100 when provided")
	}
	if req.Temperature != nil && (*req.Temperature < 0 || *req.Temperature > 2) {
		return fmt.Errorf("temperature must be between 0 and 2")
	}
	if req.RPMLimit < 0 {
		return fmt.Errorf("rpm_limit must be 0 or greater")
	}
	if req.TPMLimit < 0 {
		return fmt.Errorf("tpm_limit must be 0 or greater")
	}
	return nil
}

func validateUpdateLLMProfileRequest(req models.UpdateLLMProfileRequest) error {
	if req.Name != "" && strings.TrimSpace(req.Name) == "" {
		return errors.New("name cannot be blank")
	}
	if req.Provider != "" && strings.TrimSpace(req.Provider) == "" {
		return errors.New("provider cannot be blank")
	}
	if req.BaseURL != "" && strings.TrimSpace(req.BaseURL) == "" {
		return errors.New("base_url cannot be blank")
	}
	if req.APIKey != "" && strings.TrimSpace(req.APIKey) == "" {
		return errors.New("api_key cannot be blank")
	}
	if req.ModelName != "" && strings.TrimSpace(req.ModelName) == "" {
		return errors.New("model_name cannot be blank")
	}
	if req.MaxTokens != nil && *req.MaxTokens != 0 && *req.MaxTokens < 100 {
		return fmt.Errorf("max_tokens must be at least 100 when provided")
	}
	if req.Temperature != nil && (*req.Temperature < 0 || *req.Temperature > 2) {
		return fmt.Errorf("temperature must be between 0 and 2")
	}
	if req.RPMLimit != nil && *req.RPMLimit < 0 {
		return fmt.Errorf("rpm_limit must be 0 or greater")
	}
	if req.TPMLimit != nil && *req.TPMLimit < 0 {
		return fmt.Errorf("tpm_limit must be 0 or greater")
	}
	return nil
}

func inferLLMAPIStyle(provider, apiStyle string) string {
	if apiStyle != "" {
		switch apiStyle {
		case "chat_completions":
			return "/chat/completions"
		case "responses":
			return "/responses"
		case "claude":
			return "/messages"
		default:
			return apiStyle
		}
	}
	switch provider {
	case "anthropic":
		return "/messages"
	case "gemini":
		return "gemini"
	default:
		return "/chat/completions"
	}
}

func savedLLMCredentialScopeMatches(
	profile *models.LLMProfileFull,
	provider string,
	baseURL string,
	apiStyle string,
) (bool, error) {
	if profile == nil {
		return false, nil
	}
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "" {
		provider = strings.ToLower(strings.TrimSpace(profile.Provider))
	}
	baseURL = strings.TrimSpace(baseURL)
	if baseURL == "" {
		baseURL = profile.BaseURL
	}
	apiStyle = strings.TrimSpace(apiStyle)
	if apiStyle == "" {
		apiStyle = profile.APIStyle
	}
	return models.LLMCredentialScopeMatches(
		profile.Provider, profile.BaseURL, profile.APIStyle,
		provider, baseURL, inferLLMAPIStyle(provider, apiStyle),
	)
}

func rejectSavedCredentialScopeChange(c *gin.Context, profile *models.LLMProfileFull, provider, baseURL, apiStyle string) bool {
	if profile == nil || strings.TrimSpace(profile.APIKey) == "" {
		return false
	}
	matches, err := savedLLMCredentialScopeMatches(profile, provider, baseURL, apiStyle)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("base_url rejected: %s", err.Error())})
		return true
	}
	if matches {
		return false
	}
	c.JSON(http.StatusBadRequest, gin.H{
		"error": "api_key is required after changing the saved profile provider, base_url, or api_style",
	})
	return true
}

func buildLLMModelRequest(ctx *gin.Context, method, endpoint, apiKey, apiStyle string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx.Request.Context(), method, endpoint, nil)
	if err != nil {
		return nil, err
	}
	switch {
	case apiStyle == "gemini":
	case strings.HasSuffix(apiStyle, "/messages"):
		req.Header.Set("x-api-key", apiKey)
		req.Header.Set("anthropic-version", "2023-06-01")
	default:
		if apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
	}
	return req, nil
}

func parseOpenAIModelOptions(raw []byte, provider string) []models.LLMModelOption {
	modelIDs, err := models.ParseOpenAICompatibleModelIDs(raw)
	if err != nil {
		return nil
	}
	out := make([]models.LLMModelOption, 0, len(modelIDs))
	for _, id := range modelIDs {
		out = append(out, models.LLMModelOption{ID: id, Name: id, Provider: provider})
	}
	return out
}

func parseGeminiModelOptions(raw []byte) []models.LLMModelOption {
	var parsed struct {
		Models []struct {
			Name             string   `json:"name"`
			DisplayName      string   `json:"displayName"`
			SupportedMethods []string `json:"supportedGenerationMethods"`
		} `json:"models"`
	}
	if json.Unmarshal(raw, &parsed) != nil {
		return nil
	}
	out := make([]models.LLMModelOption, 0, len(parsed.Models))
	for _, item := range parsed.Models {
		supportsGenerate := len(item.SupportedMethods) == 0
		for _, method := range item.SupportedMethods {
			if method == "generateContent" {
				supportsGenerate = true
				break
			}
		}
		if !supportsGenerate {
			continue
		}
		id := strings.TrimPrefix(strings.TrimSpace(item.Name), "models/")
		if id == "" {
			continue
		}
		name := strings.TrimSpace(item.DisplayName)
		if name == "" {
			name = id
		}
		out = append(out, models.LLMModelOption{ID: id, Name: name, Provider: "gemini"})
	}
	return out
}

func parseOllamaModelOptions(raw []byte) []models.LLMModelOption {
	var parsed struct {
		Models []struct {
			Name  string `json:"name"`
			Model string `json:"model"`
		} `json:"models"`
	}
	if json.Unmarshal(raw, &parsed) != nil {
		return nil
	}
	out := make([]models.LLMModelOption, 0, len(parsed.Models))
	for _, item := range parsed.Models {
		id := strings.TrimSpace(item.Model)
		if id == "" {
			id = strings.TrimSpace(item.Name)
		}
		if id == "" {
			continue
		}
		out = append(out, models.LLMModelOption{ID: id, Name: id, Provider: "ollama"})
	}
	return out
}

func sortModelOptions(models []models.LLMModelOption) {
	sort.SliceStable(models, func(i, j int) bool {
		left, leftRanked := models2CreativeRanking(models[i].ID)
		right, rightRanked := models2CreativeRanking(models[j].ID)
		if leftRanked != rightRanked {
			return leftRanked
		}
		if leftRanked {
			if left.NovelStoryScore != right.NovelStoryScore {
				return left.NovelStoryScore > right.NovelStoryScore
			}
			if left.OverallScore != right.OverallScore {
				return left.OverallScore > right.OverallScore
			}
		}
		return strings.ToLower(models[i].ID) < strings.ToLower(models[j].ID)
	})
}

func models2CreativeRanking(modelID string) (models.CreativeWritingModelRanking, bool) {
	return models.CreativeWritingRankingForModel(modelID)
}

func enrichModelOptionsWithCreativeRanking(options []models.LLMModelOption) {
	for index := range options {
		ranking, ok := models.CreativeWritingRankingForModel(options[index].ID)
		if !ok {
			continue
		}
		options[index].CreativeWritingScore = ranking.OverallScore
		options[index].NovelStoryScore = ranking.NovelStoryScore
		options[index].CreativeWritingSnapshot = models.CreativeWritingRankingSnapshot
		options[index].CreativeWritingSourceURL = models.CreativeWritingRankingSourceURL
	}
}

func (h *Handler) DiscoverLLMModels(c *gin.Context) {
	var req struct {
		ProfileID string `json:"profile_id"`
		BaseURL   string `json:"base_url"`
		APIKey    string `json:"api_key"`
		Provider  string `json:"provider"`
		APIStyle  string `json:"api_style"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}

	if req.ProfileID != "" {
		full, err := h.llmProfiles.GetFull(c.Request.Context(), req.ProfileID)
		if err != nil || full == nil {
			c.JSON(404, gin.H{"error": "profile not found"})
			return
		}
		if req.BaseURL == "" {
			req.BaseURL = full.BaseURL
		}
		if req.Provider == "" {
			req.Provider = full.Provider
		}
		if req.APIStyle == "" {
			req.APIStyle = full.APIStyle
		}
		if req.APIKey == "" {
			if rejectSavedCredentialScopeChange(c, full, req.Provider, req.BaseURL, req.APIStyle) {
				return
			}
			req.APIKey = full.APIKey
		}
	}
	req.BaseURL = strings.TrimSpace(req.BaseURL)
	req.APIKey = strings.TrimSpace(req.APIKey)
	req.Provider = strings.TrimSpace(req.Provider)
	req.APIStyle = inferLLMAPIStyle(req.Provider, req.APIStyle)
	if req.BaseURL == "" {
		c.JSON(400, gin.H{"error": "base_url is required"})
		return
	}
	if req.APIKey == "" && req.Provider != "openai_compatible" {
		c.JSON(400, gin.H{"error": "api_key is required for this provider"})
		return
	}
	normalizedBaseURL, normalizedStyle, normalizeErr := models.NormalizeLLMEndpoint(req.Provider, req.BaseURL, req.APIStyle)
	if normalizeErr != nil {
		c.JSON(400, gin.H{"error": fmt.Sprintf("base_url rejected: %s", normalizeErr.Error())})
		return
	}
	req.BaseURL, req.APIStyle = normalizedBaseURL, normalizedStyle
	if err := validateTestURL(req.BaseURL); err != nil {
		c.JSON(400, gin.H{"error": fmt.Sprintf("base_url rejected: %s", err.Error())})
		return
	}

	baseURL := strings.TrimRight(req.BaseURL, "/")
	endpoint, _, endpointErr := models.ResolveLLMModelListEndpoint(req.Provider, req.BaseURL, req.APIStyle)
	if endpointErr != nil {
		c.JSON(400, gin.H{"error": fmt.Sprintf("model discovery is unsupported: %s", endpointErr.Error())})
		return
	}
	if req.APIStyle == "gemini" {
		endpoint += "?key=" + url.QueryEscape(req.APIKey)
	}

	start := time.Now()
	httpReq, err := buildLLMModelRequest(c, http.MethodGet, endpoint, req.APIKey, req.APIStyle)
	if err != nil {
		c.JSON(500, gin.H{"error": fmt.Sprintf("build model request: %v", err)})
		return
	}
	resp, err := llmModelDiscoveryHTTPClient.Do(httpReq)
	if err != nil && req.Provider == "openai_compatible" {
		ollamaBase := strings.TrimSuffix(baseURL, "/v1")
		ollamaReq, buildErr := http.NewRequestWithContext(c.Request.Context(), http.MethodGet, ollamaBase+"/api/tags", nil)
		if buildErr == nil {
			resp, err = llmModelDiscoveryHTTPClient.Do(ollamaReq)
			endpoint = ollamaBase + "/api/tags"
		}
	}
	if err != nil {
		diagnostic := redactProviderDiagnosticBody([]byte(err.Error()), req.APIKey)
		c.JSON(200, gin.H{"ok": false, "error": "获取模型失败: " + diagnostic, "duration_ms": time.Since(start).Milliseconds()})
		return
	}
	if resp.StatusCode >= 400 && req.Provider == "openai_compatible" {
		initialResp := resp
		ollamaBase := strings.TrimSuffix(baseURL, "/v1")
		if ollamaReq, buildErr := http.NewRequestWithContext(c.Request.Context(), http.MethodGet, ollamaBase+"/api/tags", nil); buildErr == nil {
			if fallbackResp, fallbackErr := llmModelDiscoveryHTTPClient.Do(ollamaReq); fallbackErr == nil {
				initialResp.Body.Close()
				resp = fallbackResp
				endpoint = ollamaBase + "/api/tags"
			}
		}
	}
	defer resp.Body.Close()
	const maxModelDiscoveryResponseBytes = 1 << 20
	rawBody, readErr := io.ReadAll(io.LimitReader(resp.Body, maxModelDiscoveryResponseBytes+1))
	durationMs := time.Since(start).Milliseconds()
	if readErr != nil {
		c.JSON(200, gin.H{"ok": false, "error": fmt.Sprintf("读取模型列表失败: %v", readErr), "duration_ms": durationMs})
		return
	}
	if len(rawBody) > maxModelDiscoveryResponseBytes {
		c.JSON(200, gin.H{"ok": false, "error": "模型列表响应超过 1 MiB 限制", "duration_ms": durationMs})
		return
	}
	if resp.StatusCode >= 400 {
		c.JSON(200, gin.H{"ok": false, "error": fmt.Sprintf("HTTP %d", resp.StatusCode), "duration_ms": durationMs, "raw_body": redactProviderDiagnosticBody(rawBody)})
		return
	}

	var options []models.LLMModelOption
	switch {
	case req.APIStyle == "gemini":
		options = parseGeminiModelOptions(rawBody)
	case strings.HasSuffix(endpoint, "/api/tags"):
		options = parseOllamaModelOptions(rawBody)
	default:
		options = parseOpenAIModelOptions(rawBody, req.Provider)
	}
	if options == nil {
		c.JSON(200, gin.H{"ok": false, "error": "模型列表响应格式无效", "duration_ms": durationMs})
		return
	}
	enrichModelOptionsWithCreativeRanking(options)
	sortModelOptions(options)
	safeEndpoint := endpoint
	if req.APIStyle == "gemini" && req.APIKey != "" {
		safeEndpoint = strings.ReplaceAll(endpoint, url.QueryEscape(req.APIKey), "[REDACTED]")
	}
	c.JSON(200, gin.H{"ok": true, "models": options, "source": safeEndpoint, "duration_ms": durationMs})
}

func (h *Handler) GetLLMFailoverPolicy(c *gin.Context) {
	raw, found, err := h.systemSettings.Get(c.Request.Context(), models.LLMFailoverSettingKey)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if !found {
		raw = ""
	}
	policy, err := models.ParseLLMFailoverPolicy(raw)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	profiles, err := h.llmProfiles.List(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	policy = services.ResolveLLMQualitySequences(policy, profiles)
	c.JSON(http.StatusOK, gin.H{
		"data":     policy,
		"rankings": models.CreativeWritingRankingSnapshotData(),
	})
}

func (h *Handler) UpdateLLMFailoverPolicy(c *gin.Context) {
	policy := models.DefaultLLMFailoverPolicy()
	if err := c.ShouldBindJSON(&policy); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err := policy.NormalizeAndValidate(); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	profiles, err := h.llmProfiles.List(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if err := policy.ValidateProfileSequences(profiles); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	effectivePolicy := services.ResolveLLMQualitySequences(policy, profiles)
	encoded, err := json.Marshal(policy)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to encode failover policy"})
		return
	}
	if err := h.systemSettings.Set(c.Request.Context(), models.LLMFailoverSettingKey, string(encoded)); err != nil {
		if errors.Is(err, services.ErrInvalidSystemSetting) {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"data":     effectivePolicy,
		"rankings": models.CreativeWritingRankingSnapshotData(),
	})
}

func (h *Handler) qualitySequenceForLLMProfile(
	ctx context.Context,
	profileID string,
) (string, error) {
	raw, found, err := h.systemSettings.Get(ctx, models.LLMFailoverSettingKey)
	if err != nil {
		return "", err
	}
	if !found {
		raw = ""
	}
	policy, err := models.ParseLLMFailoverPolicy(raw)
	if err != nil {
		return "", err
	}
	return policy.QualitySequenceForProfile(profileID), nil
}

func (h *Handler) CreateLLMProfile(c *gin.Context) {
	var req models.CreateLLMProfileRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	if err := validateCreateLLMProfileRequest(req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	profile, err := h.llmProfiles.Create(c.Request.Context(), req)
	if err != nil {
		if errors.Is(err, services.ErrInvalidLLMProfile) {
			c.JSON(400, gin.H{"error": err.Error()})
		} else {
			c.JSON(500, gin.H{"error": err.Error()})
		}
		return
	}
	c.JSON(201, gin.H{"data": profile})
}

func (h *Handler) GetLLMProfile(c *gin.Context) {
	profile, err := h.llmProfiles.Get(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	if profile == nil {
		c.JSON(404, gin.H{"error": "profile not found"})
		return
	}
	c.JSON(200, gin.H{"data": profile})
}

func (h *Handler) UpdateLLMProfile(c *gin.Context) {
	var req models.UpdateLLMProfileRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	if err := validateUpdateLLMProfileRequest(req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	if req.FailoverEnabled != nil && !*req.FailoverEnabled {
		sequence, err := h.qualitySequenceForLLMProfile(c.Request.Context(), c.Param("id"))
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if sequence != "" {
			c.JSON(http.StatusConflict, gin.H{
				"error": fmt.Sprintf(
					"profile is still referenced by %s; remove it from the quality sequence before disabling failover",
					sequence,
				),
			})
			return
		}
	}
	profile, err := h.llmProfiles.Update(c.Request.Context(), c.Param("id"), req)
	if err != nil {
		if errors.Is(err, services.ErrInvalidLLMProfile) {
			c.JSON(400, gin.H{"error": err.Error()})
		} else {
			c.JSON(500, gin.H{"error": err.Error()})
		}
		return
	}
	c.JSON(200, gin.H{"data": profile})
}

func (h *Handler) DeleteLLMProfile(c *gin.Context) {
	sequence, err := h.qualitySequenceForLLMProfile(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if sequence != "" {
		c.JSON(http.StatusConflict, gin.H{
			"error": fmt.Sprintf(
				"profile is still referenced by %s; remove it from the quality sequence before deleting it",
				sequence,
			),
		})
		return
	}
	if err := h.llmProfiles.Delete(c.Request.Context(), c.Param("id")); err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(204, nil)
}

func (h *Handler) SetDefaultLLMProfile(c *gin.Context) {
	t := true
	req := models.UpdateLLMProfileRequest{IsDefault: &t}
	profile, err := h.llmProfiles.Update(c.Request.Context(), c.Param("id"), req)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"data": profile})
}

// TestLLMProfile sends a minimal probe request to the provider to verify that the
// supplied credentials and endpoint are reachable and return a valid response.
// It accepts either an explicit api_key or falls back to looking up a saved
// profile by profile_id so callers can test without revealing the key to the
// frontend again.
func (h *Handler) TestLLMProfile(c *gin.Context) {
	var req struct {
		ProfileID        string   `json:"profile_id"` // optional: re-test a saved profile
		BaseURL          string   `json:"base_url"`
		APIKey           string   `json:"api_key"`
		ModelName        string   `json:"model_name"`
		APIStyle         string   `json:"api_style"` // "chat_completions" | "responses" | "claude" | "gemini"
		Provider         string   `json:"provider"`  // hint used to fill missing api_style
		MaxTokens        int      `json:"max_tokens"`
		Temp             *float64 `json:"temperature"`
		ThinkingMode     string   `json:"thinking_mode"`
		ThinkingBudget   int      `json:"thinking_budget"`
		ReasoningEffort  string   `json:"reasoning_effort"`
		AnthropicBeta    string   `json:"anthropic_beta"`
		TopP             *float64 `json:"top_p"`
		FrequencyPenalty *float64 `json:"frequency_penalty"`
		PresencePenalty  *float64 `json:"presence_penalty"`
		Seed             *int     `json:"seed"`
		OmitMaxTokens    *bool    `json:"omit_max_tokens"`
		OmitTemperature  *bool    `json:"omit_temperature"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}

	// If a profile_id is given, load the complete saved profile. An encrypted key
	// may be reused only for its original endpoint scope; changing that scope
	// requires an explicit replacement key in this request.
	if req.ProfileID != "" {
		full, err := h.llmProfiles.GetFull(c.Request.Context(), req.ProfileID)
		if err != nil || full == nil {
			c.JSON(404, gin.H{"error": "profile not found"})
			return
		}
		if req.BaseURL == "" {
			req.BaseURL = full.BaseURL
		}
		if req.ModelName == "" {
			req.ModelName = full.ModelName
		}
		if req.APIStyle == "" {
			req.APIStyle = full.APIStyle
		}
		if req.Provider == "" {
			req.Provider = full.Provider
		}
		if req.ThinkingMode == "" {
			req.ThinkingMode = full.ThinkingMode
		}
		if req.ThinkingBudget == 0 {
			req.ThinkingBudget = full.ThinkingBudget
		}
		if req.ReasoningEffort == "" {
			req.ReasoningEffort = full.ReasoningEffort
		}
		if req.AnthropicBeta == "" {
			req.AnthropicBeta = full.AnthropicBeta
		}
		if req.OmitMaxTokens == nil {
			value := full.OmitMaxTokens
			req.OmitMaxTokens = &value
		}
		if req.OmitTemperature == nil {
			value := full.OmitTemperature
			req.OmitTemperature = &value
		}
		if req.Temp == nil {
			value := full.Temperature
			req.Temp = &value
		}
		if req.TopP == nil {
			req.TopP = full.TopP
		}
		if req.FrequencyPenalty == nil {
			req.FrequencyPenalty = full.FrequencyPenalty
		}
		if req.PresencePenalty == nil {
			req.PresencePenalty = full.PresencePenalty
		}
		if req.Seed == nil {
			req.Seed = full.Seed
		}
		if req.APIKey == "" {
			if rejectSavedCredentialScopeChange(c, full, req.Provider, req.BaseURL, req.APIStyle) {
				return
			}
			req.APIKey = full.APIKey
		}
	}

	if req.BaseURL == "" || req.ModelName == "" {
		c.JSON(400, gin.H{"error": "base_url and model_name are required"})
		return
	}
	if req.APIKey == "" && req.Provider != "openai_compatible" {
		c.JSON(400, gin.H{"error": "api_key is required for this provider"})
		return
	}

	// Infer api_style from provider when not explicitly set.
	if req.APIStyle == "" {
		switch req.Provider {
		case "anthropic":
			req.APIStyle = "/messages"
		case "gemini":
			req.APIStyle = "gemini"
		default:
			req.APIStyle = "/chat/completions"
		}
	}

	// Normalize legacy style names (stored before path-based values were introduced).
	switch req.APIStyle {
	case "chat_completions":
		req.APIStyle = "/chat/completions"
	case "responses":
		req.APIStyle = "/responses"
	case "claude":
		req.APIStyle = "/messages"
	}
	normalizedBaseURL, normalizedStyle, normalizeErr := models.NormalizeLLMEndpoint(req.Provider, req.BaseURL, req.APIStyle)
	if normalizeErr != nil {
		c.JSON(400, gin.H{"error": fmt.Sprintf("base_url rejected: %s", normalizeErr.Error())})
		return
	}
	req.BaseURL, req.APIStyle = normalizedBaseURL, normalizedStyle
	// Reject SSRF attempts: the test endpoint must only reach external LLM providers.
	if err := validateTestURL(req.BaseURL); err != nil {
		c.JSON(400, gin.H{"error": fmt.Sprintf("base_url rejected: %s", err.Error())})
		return
	}

	req.ReasoningEffort = models.EffectiveReasoningEffort(req.ModelName, req.ReasoningEffort)
	start := time.Now()

	probeMaxTokens := 16
	if req.ThinkingMode == "enabled" && req.ThinkingBudget > 0 {
		// buildAnthropicBody reserves at least 1024 tokens beyond the fixed
		// thinking budget. Keep the probe small while satisfying that invariant.
		probeMaxTokens = req.ThinkingBudget + 1025
	}
	omitMaxTokens := req.OmitMaxTokens != nil && *req.OmitMaxTokens
	omitTemperature := req.OmitTemperature != nil && *req.OmitTemperature
	temperature := 0.7
	if req.Temp != nil {
		temperature = *req.Temp
	}
	config := map[string]interface{}{
		"api_key":          req.APIKey,
		"model":            req.ModelName,
		"base_url":         req.BaseURL,
		"provider":         req.Provider,
		"api_style":        req.APIStyle,
		"max_tokens":       probeMaxTokens,
		"temperature":      temperature,
		"thinking_mode":    req.ThinkingMode,
		"thinking_budget":  req.ThinkingBudget,
		"reasoning_effort": req.ReasoningEffort,
		"anthropic_beta":   req.AnthropicBeta,
		"omit_max_tokens":  omitMaxTokens,
		"omit_temperature": omitTemperature,
		// A profile probe must validate the selected endpoint/model itself. Letting
		// the shared failover planner rotate to another model would report a false
		// positive and suppress MiMo's bounded provider-default -> low recovery.
		"failover_policy": map[string]interface{}{"enabled": false},
	}
	if req.TopP != nil {
		config["top_p"] = *req.TopP
	}
	if req.FrequencyPenalty != nil {
		config["frequency_penalty"] = *req.FrequencyPenalty
	}
	if req.PresencePenalty != nil {
		config["presence_penalty"] = *req.PresencePenalty
	}
	if req.Seed != nil {
		config["seed"] = *req.Seed
	}
	if req.ProfileID != "" {
		// Saved-profile generation is keyed by this ID. Reuse the same identity
		// here so a connectivity probe cannot bypass the profile-scoped MiMo gate
		// and overlap a long-running generation request with the same credential.
		config["rate_limit_key"] = req.ProfileID
	}
	if h.ai == nil {
		c.JSON(200, gin.H{"ok": false, "error": "AI gateway is unavailable", "duration_ms": time.Since(start).Milliseconds()})
		return
	}
	response, err := h.ai.ChatWithConfig(c.Request.Context(), gateway.ChatRequest{
		Task: "llm_profile_probe",
		Messages: []gateway.ChatMessage{{
			Role:    "user",
			Content: "Reply with the single word: ok",
		}},
		MaxTokens: probeMaxTokens,
	}, config)
	durationMs := time.Since(start).Milliseconds()
	if err != nil {
		errText := err.Error()
		if len(errText) > 500 {
			errText = errText[:500] + "..."
		}
		h.logger.Info("llm profile probe failed",
			zap.String("model", req.ModelName),
			zap.String("api_style", req.APIStyle),
			zap.Int64("duration_ms", durationMs),
			zap.String("error", errText))
		result := gin.H{"ok": false, "error": errText, "duration_ms": durationMs}
		var identityErr *gateway.ProviderModelIdentityError
		if errors.As(err, &identityErr) {
			result["code"] = "LLM_MODEL_IDENTITY_MISMATCH"
			result["requested_model"] = identityErr.RequestedModel
			result["reported_model"] = identityErr.ReportedModel
		}
		c.JSON(200, result)
		return
	}

	c.JSON(200, gin.H{
		"ok":                      true,
		"model":                   response.Model,
		"requested_model":         response.RequestedModel,
		"reported_models":         response.ReportedModels,
		"model_observation_count": len(response.ReportedModels),
		"identity_policy":         response.ModelIdentityPolicy,
		"model_match":             response.ModelIdentityMatch,
		"reasoning_effort":        response.ReasoningEffort,
		"duration_ms":             durationMs,
		"response":                response.Content,
	})
}

// ── Prompt Presets ────────────────────────────────────────────────────────────
