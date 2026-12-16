package models

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// ParseOpenAICompatibleModelIDs accepts both common OpenAI-compatible model
// list envelopes: {"data":[...]} and {"models":[...]}. It intentionally
// returns an empty list when the response only contains non-generative models.
func ParseOpenAICompatibleModelIDs(raw []byte) ([]string, error) {
	var payload map[string]interface{}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&payload); err != nil {
		return nil, fmt.Errorf("decode model discovery response: %w", err)
	}
	var trailing interface{}
	if err := decoder.Decode(&trailing); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("decode model discovery response: multiple JSON values")
		}
		return nil, fmt.Errorf("decode model discovery response: %w", err)
	}

	var items []interface{}
	for _, key := range []string{"data", "models"} {
		if candidates, ok := payload[key].([]interface{}); ok {
			items = candidates
			break
		}
	}
	if items == nil {
		return nil, fmt.Errorf("model discovery response has no data or models list")
	}

	result := make([]string, 0, len(items))
	seen := make(map[string]struct{}, len(items))
	for _, item := range items {
		var modelID string
		switch typed := item.(type) {
		case string:
			modelID = typed
		case map[string]interface{}:
			for _, key := range []string{"id", "model", "name"} {
				if value, ok := typed[key].(string); ok && strings.TrimSpace(value) != "" {
					modelID = value
					break
				}
			}
		}
		modelID = strings.TrimSpace(modelID)
		key := strings.ToLower(modelID)
		if modelID == "" || !LikelyGenerativeLLMModel(modelID) {
			continue
		}
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		result = append(result, modelID)
	}
	return result, nil
}

// LikelyGenerativeLLMModel excludes model families that cannot produce prose.
// Discovery remains advisory; configured model IDs are never removed by this
// heuristic.
func LikelyGenerativeLLMModel(modelID string) bool {
	normalized := strings.ToLower(strings.TrimSpace(modelID))
	for _, marker := range []string{
		"embedding", "embed-", "text-embedding", "rerank", "moderation",
		"whisper", "speech", "tts", "dall-e", "image", "bge-", "clip-",
	} {
		if strings.Contains(normalized, marker) {
			return false
		}
	}
	if normalized == "asr" || strings.HasPrefix(normalized, "asr-") ||
		strings.HasSuffix(normalized, "-asr") || strings.Contains(normalized, "/asr-") {
		return false
	}
	return normalized != ""
}
