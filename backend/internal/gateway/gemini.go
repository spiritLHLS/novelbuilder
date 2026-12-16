package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

func buildGeminiBody(r resolvedModel, msgs []ChatMessage) map[string]interface{} {
	var sysInstruction string
	var contents []map[string]interface{}
	for _, m := range msgs {
		if m.Role == "system" {
			sysInstruction = m.Content
			continue
		}
		role := m.Role
		if role == "assistant" {
			role = "model"
		}
		contents = append(contents, map[string]interface{}{
			"role":  role,
			"parts": []map[string]string{{"text": m.Content}},
		})
	}
	body := map[string]interface{}{"contents": contents}
	if sysInstruction != "" {
		body["systemInstruction"] = map[string]interface{}{
			"parts": []map[string]string{{"text": sysInstruction}},
		}
	}
	if !r.OmitMaxTokens || !r.OmitTemperature || r.TopP != nil || r.FrequencyPenalty != nil || r.PresencePenalty != nil || r.Seed != nil {
		genCfg := map[string]interface{}{}
		if !r.OmitMaxTokens {
			genCfg["maxOutputTokens"] = r.MaxTokens
		}
		if !r.OmitTemperature {
			genCfg["temperature"] = r.Temperature
		}
		if r.TopP != nil {
			genCfg["topP"] = *r.TopP
		}
		if r.FrequencyPenalty != nil {
			genCfg["frequencyPenalty"] = *r.FrequencyPenalty
		}
		if r.PresencePenalty != nil {
			genCfg["presencePenalty"] = *r.PresencePenalty
		}
		if r.Seed != nil {
			genCfg["seed"] = *r.Seed
		}
		body["generationConfig"] = genCfg
	}
	return body
}

func (gw *AIGateway) chatGemini(ctx context.Context, r resolvedModel, msgs []ChatMessage) (*ChatResponse, error) {
	r = normalizeResolvedEndpoint(r)
	if err := gw.waitRateLimits(ctx, r, msgs); err != nil {
		return nil, fmt.Errorf("wait for model rate limit: %w", err)
	}
	bodyBytes, err := json.Marshal(buildGeminiBody(r, msgs))
	if err != nil {
		return nil, fmt.Errorf("gemini marshal: %w", err)
	}
	endpoint := strings.TrimRight(r.BaseURL, "/") + "/models/" + r.ModelID + ":generateContent"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if r.APIKey != "" {
		httpReq.Header.Set("x-goog-api-key", r.APIKey)
	}
	resp, err := gw.httpClient().Do(httpReq)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &providerFailoverError{cause: fmt.Errorf("gemini api: %w", err)}
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, providerProtocolStatusError(
			"gemini", resp.StatusCode, []byte(readProviderErrorBody(resp.Body)), r.APIKey,
		)
	}
	rawResponse, err := readProviderResponseBody(resp.Body, maxProviderJSONResponseBytes, "gemini response")
	if err != nil {
		return nil, wrapProviderResponseError("gemini", err)
	}
	var result struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
		UsageMetadata struct {
			PromptTokenCount     int `json:"promptTokenCount"`
			CandidatesTokenCount int `json:"candidatesTokenCount"`
		} `json:"usageMetadata"`
	}
	if err := json.Unmarshal(rawResponse, &result); err != nil {
		return nil, wrapProviderResponseError("gemini", fmt.Errorf("decode response: %w", err))
	}
	var content strings.Builder
	for _, candidate := range result.Candidates {
		for _, part := range candidate.Content.Parts {
			content.WriteString(part.Text)
		}
	}
	if strings.TrimSpace(content.String()) == "" {
		return nil, wrapProviderResponseError("gemini", errors.New("response contained no text candidate"))
	}
	return &ChatResponse{
		Content:         content.String(),
		Model:           r.ProfileName,
		ReasoningEffort: r.ReasoningEffort,
		InputTokens:     result.UsageMetadata.PromptTokenCount,
		OutputTokens:    result.UsageMetadata.CandidatesTokenCount,
		TokensUsed:      result.UsageMetadata.PromptTokenCount + result.UsageMetadata.CandidatesTokenCount,
	}, nil
}
