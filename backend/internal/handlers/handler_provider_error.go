package handlers

import (
	"encoding/json"
	"net/url"
	"regexp"
	"strings"
)

const maxProviderDiagnosticRunes = 500

var (
	providerDiagnosticBearerPattern = regexp.MustCompile(`(?i)\bbearer\s+[a-z0-9._~+/=-]{8,}`)
	providerDiagnosticKeyIDPattern  = regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{12,}\b`)
	providerDiagnosticNamedPattern  = regexp.MustCompile(
		`(?i)(\b(?:api[_-]?key|authorization|access[_-]?token|refresh[_-]?token|client[_-]?secret|chapter[_-]?access[_-]?key|password|secret|token|credential|cookie|input|body|content|prompt|messages)\b\s*[:=]\s*["']?)[^"'\s,}&]+`,
	)
)

// redactProviderDiagnosticBody keeps the model-test diagnostic useful without
// allowing a provider to reflect credentials or request content back to users.
func redactProviderDiagnosticBody(raw []byte, secrets ...string) string {
	var value interface{}
	if json.Unmarshal(raw, &value) == nil {
		redactProviderDiagnosticValue(value)
		if encoded, err := json.Marshal(value); err == nil {
			raw = encoded
		}
	}
	text := redactProviderDiagnosticText(strings.TrimSpace(string(raw)), secrets...)
	if text == "" {
		return ""
	}
	runes := []rune(text)
	if len(runes) > maxProviderDiagnosticRunes {
		return string(runes[:maxProviderDiagnosticRunes]) + "..."
	}
	return text
}

func redactProviderDiagnosticText(value string, secrets ...string) string {
	for _, secret := range secrets {
		secret = strings.TrimSpace(secret)
		if secret == "" {
			continue
		}
		for _, candidate := range []string{secret, url.QueryEscape(secret), url.PathEscape(secret)} {
			if candidate != "" {
				value = strings.ReplaceAll(value, candidate, "[redacted]")
			}
		}
	}
	value = providerDiagnosticBearerPattern.ReplaceAllString(value, "Bearer [redacted]")
	value = providerDiagnosticNamedPattern.ReplaceAllString(value, "${1}[redacted]")
	return providerDiagnosticKeyIDPattern.ReplaceAllString(value, "[redacted]")
}

func redactProviderDiagnosticValue(value interface{}) {
	switch typed := value.(type) {
	case map[string]interface{}:
		for key, child := range typed {
			if isSensitiveProviderDiagnosticKey(key) {
				typed[key] = "[redacted]"
				continue
			}
			redactProviderDiagnosticValue(child)
		}
	case []interface{}:
		for _, child := range typed {
			redactProviderDiagnosticValue(child)
		}
	}
}

func isSensitiveProviderDiagnosticKey(key string) bool {
	key = strings.ToLower(strings.TrimSpace(key))
	if key == "input" || key == "body" || key == "content" || key == "prompt" || key == "messages" {
		return true
	}
	for _, marker := range []string{"cookie", "token", "secret", "password", "api_key", "apikey", "authorization", "credential"} {
		if strings.Contains(key, marker) {
			return true
		}
	}
	return false
}
