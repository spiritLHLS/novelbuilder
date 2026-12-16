package gateway

import (
	"bytes"
	"encoding/json"
)

func openAIStreamLineHasFinishReason(payload string) bool {
	if payload == "" || payload[0] != '{' {
		return false
	}
	var event struct {
		Choices []struct {
			FinishReason json.RawMessage `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal([]byte(payload), &event); err != nil {
		return false
	}
	for _, choice := range event.Choices {
		trimmed := bytes.TrimSpace(choice.FinishReason)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte(`""`)) {
			continue
		}
		return true
	}
	return false
}
