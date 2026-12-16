package models

import (
	"fmt"
	"net/url"
	"strings"
)

// NormalizeLLMAPIStyle converts the legacy storage values to the path form used
// by every runtime transport. It deliberately leaves custom paths untouched.
func NormalizeLLMAPIStyle(value string) string {
	switch strings.TrimSpace(value) {
	case "chat_completions":
		return "/chat/completions"
	case "claude":
		return "/messages"
	case "responses":
		return "/responses"
	default:
		return strings.TrimSpace(value)
	}
}

// NormalizeLLMEndpoint canonicalizes an LLM profile's base URL and API style as
// a pair. Users commonly paste either a provider root, a /v1 base, or a full
// chat endpoint. Storing a single canonical pair prevents /v1/v1 and
// /chat/completions/chat/completions requests across the Go and Python paths.
func NormalizeLLMEndpoint(provider, baseURL, apiStyle string) (string, string, error) {
	provider = strings.ToLower(strings.TrimSpace(provider))
	style := NormalizeLLMAPIStyle(apiStyle)
	baseURL = strings.TrimSpace(baseURL)
	if baseURL == "" {
		return "", style, nil
	}
	if strings.ContainsAny(baseURL, "?#") {
		return "", style, fmt.Errorf("base_url must not include query or fragment")
	}

	u, err := url.ParseRequestURI(baseURL)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", style, fmt.Errorf("base_url must be an http(s) URL")
	}
	if u.User != nil || u.Fragment != "" || u.RawQuery != "" {
		return "", style, fmt.Errorf("base_url must not include credentials, query, or fragment")
	}

	path := strings.TrimRight(u.EscapedPath(), "/")
	styleEndpoint := canonicalLLMStyleEndpoint(style)
	if styleEndpoint != "" && strings.HasSuffix(strings.ToLower(path), styleEndpoint) {
		path = path[:len(path)-len(styleEndpoint)]
		path = strings.TrimRight(path, "/")
	}

	if shouldUseOpenAIV1Base(provider, style, u.Hostname()) {
		if path == "" && !strings.HasPrefix(strings.ToLower(style), "/v1/") {
			path = "/v1"
		}
		if strings.EqualFold(path, "/v1") && strings.HasPrefix(strings.ToLower(style), "/v1/") {
			style = style[len("/v1"):]
		}
	}

	u.Path = path
	u.RawPath = ""
	return strings.TrimRight(u.String(), "/"), style, nil
}

// LLMCredentialScopeMatches compares the immutable transport scope attached to
// a saved provider credential. Model names and sampling controls may change,
// but a credential must never be silently reused for another provider,
// endpoint, or wire protocol.
func LLMCredentialScopeMatches(
	savedProvider, savedBaseURL, savedAPIStyle string,
	requestedProvider, requestedBaseURL, requestedAPIStyle string,
) (bool, error) {
	normalize := func(provider, baseURL, apiStyle string) (string, string, string, error) {
		provider = strings.ToLower(strings.TrimSpace(provider))
		if strings.TrimSpace(apiStyle) == "" {
			switch provider {
			case "anthropic":
				apiStyle = "/messages"
			case "gemini":
				apiStyle = "gemini"
			default:
				apiStyle = "/chat/completions"
			}
		}
		baseURL, apiStyle, err := NormalizeLLMEndpoint(provider, baseURL, apiStyle)
		return provider, baseURL, apiStyle, err
	}

	savedProvider, savedBaseURL, savedAPIStyle, err := normalize(
		savedProvider, savedBaseURL, savedAPIStyle,
	)
	if err != nil {
		return false, err
	}
	requestedProvider, requestedBaseURL, requestedAPIStyle, err = normalize(
		requestedProvider, requestedBaseURL, requestedAPIStyle,
	)
	if err != nil {
		return false, err
	}
	return savedProvider == requestedProvider &&
		savedBaseURL == requestedBaseURL &&
		savedAPIStyle == requestedAPIStyle, nil
}

// ResolveLLMModelListEndpoint derives the model-list endpoint from the same
// canonical base URL and API style used by generation requests. In particular,
// an explicit /v1/chat/completions style must discover models from /v1/models,
// even when the configured base URL is only the provider root.
func ResolveLLMModelListEndpoint(provider, baseURL, apiStyle string) (string, string, error) {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if strings.TrimSpace(apiStyle) == "" {
		switch provider {
		case "anthropic":
			apiStyle = "/messages"
		case "gemini":
			apiStyle = "gemini"
		default:
			apiStyle = "/chat/completions"
		}
	}
	baseURL, apiStyle, err := NormalizeLLMEndpoint(provider, baseURL, apiStyle)
	if err != nil {
		return "", apiStyle, err
	}
	if baseURL == "" {
		return "", apiStyle, fmt.Errorf("base_url is required")
	}
	if apiStyle == "gemini" {
		return strings.TrimRight(baseURL, "/") + "/models", apiStyle, nil
	}

	style := strings.TrimRight(strings.TrimSpace(apiStyle), "/")
	prefix := ""
	matched := false
	for _, suffix := range []string{"/chat/completions", "/responses", "/messages"} {
		if strings.HasSuffix(strings.ToLower(style), suffix) {
			prefix = style[:len(style)-len(suffix)]
			matched = true
			break
		}
	}
	if !matched {
		return "", apiStyle, fmt.Errorf("model discovery is unsupported for api_style %q", apiStyle)
	}
	return strings.TrimRight(baseURL, "/") + strings.TrimRight(prefix, "/") + "/models", apiStyle, nil
}

func canonicalLLMStyleEndpoint(style string) string {
	style = strings.ToLower(strings.TrimRight(strings.TrimSpace(style), "/"))
	for _, endpoint := range []string{"/chat/completions", "/responses", "/messages"} {
		if strings.HasSuffix(style, endpoint) {
			return endpoint
		}
	}
	return ""
}

func shouldUseOpenAIV1Base(provider, style, hostname string) bool {
	if provider != "openai" && provider != "openai_compatible" {
		return false
	}
	if strings.EqualFold(style, "gemini") || strings.HasSuffix(strings.ToLower(style), "/messages") {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(hostname)) {
	case "api.openai.com", "api.deepseek.com":
		return true
	default:
		return false
	}
}
