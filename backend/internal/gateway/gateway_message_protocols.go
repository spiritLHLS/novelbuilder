package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

const maxProviderJSONResponseBytes int64 = 32 << 20
const maxProviderErrorResponseBytes int64 = 1 << 20

func readProviderResponseBody(body io.Reader, limit int64, label string) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", label, err)
	}
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("%s exceeds %d bytes", label, limit)
	}
	return raw, nil
}

func readProviderErrorBody(body io.Reader) string {
	raw, err := io.ReadAll(io.LimitReader(body, maxProviderErrorResponseBytes+1))
	if err != nil {
		return "<error body could not be read>"
	}
	if int64(len(raw)) > maxProviderErrorResponseBytes {
		raw = raw[:maxProviderErrorResponseBytes]
		return strings.TrimSpace(string(raw)) + " [truncated]"
	}
	return strings.TrimSpace(string(raw))
}

func buildAnthropicBody(r resolvedModel, msgs []ChatMessage) (map[string]interface{}, error) {
	maxTokens := r.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 8192
	}
	if r.ThinkingMode == "enabled" && r.ThinkingBudget+1024 >= maxTokens {
		return nil, fmt.Errorf("max_tokens (%d) must leave at least 1024 tokens after thinking_budget (%d)", maxTokens, r.ThinkingBudget)
	}

	var systemParts []string
	messageParts := make([]map[string]string, 0, len(msgs))
	for _, message := range msgs {
		switch message.Role {
		case "system":
			if content := strings.TrimSpace(message.Content); content != "" {
				systemParts = append(systemParts, content)
			}
		case "user", "assistant":
			messageParts = append(messageParts, map[string]string{
				"role": message.Role, "content": message.Content,
			})
		}
	}
	if len(messageParts) == 0 {
		return nil, errors.New("anthropic request requires at least one user or assistant message")
	}

	body := map[string]interface{}{
		"model":      r.ModelID,
		"max_tokens": maxTokens,
		"messages":   messageParts,
	}
	if len(systemParts) > 0 {
		body["system"] = strings.Join(systemParts, "\n\n")
	}
	switch r.ThinkingMode {
	case "adaptive":
		body["thinking"] = map[string]interface{}{"type": "adaptive"}
	case "enabled":
		body["thinking"] = map[string]interface{}{
			"type": "enabled", "budget_tokens": r.ThinkingBudget,
		}
	}
	if r.ReasoningEffort != "" {
		body["output_config"] = map[string]interface{}{"effort": r.ReasoningEffort}
	}
	if r.ThinkingMode == "disabled" && !r.OmitTemperature {
		body["temperature"] = r.Temperature
	}
	if r.TopP != nil {
		body["top_p"] = *r.TopP
	}
	return body, nil
}

func (gw *AIGateway) chatAnthropic(ctx context.Context, r resolvedModel, msgs []ChatMessage) (*ChatResponse, error) {
	r = normalizeResolvedEndpoint(r)
	if err := gw.waitRateLimits(ctx, r, msgs); err != nil {
		return nil, fmt.Errorf("wait for model rate limit: %w", err)
	}
	body, err := buildAnthropicBody(r, msgs)
	if err != nil {
		return nil, err
	}
	bodyBytes, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("anthropic request marshal: %w", err)
	}
	apiStyle := r.APIStyle
	if apiStyle == "" {
		apiStyle = "/messages"
	}
	endpoint := strings.TrimRight(r.BaseURL, "/") + apiStyle
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("build anthropic request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("x-api-key", r.APIKey)
	httpReq.Header.Set("anthropic-version", "2023-06-01")
	if beta := strings.TrimSpace(r.AnthropicBeta); beta != "" {
		httpReq.Header.Set("anthropic-beta", beta)
	}

	httpResp, err := gw.httpClient().Do(httpReq)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &providerFailoverError{cause: fmt.Errorf("anthropic chat request: %w", err)}
	}
	defer httpResp.Body.Close()
	if httpResp.StatusCode >= 400 {
		return nil, providerProtocolStatusError(
			"anthropic", httpResp.StatusCode, []byte(readProviderErrorBody(httpResp.Body)), r.APIKey,
		)
	}
	rawResponse, err := readProviderResponseBody(httpResp.Body, maxProviderJSONResponseBytes, "anthropic response")
	if err != nil {
		return nil, wrapProviderResponseError("anthropic", err)
	}
	var response struct {
		Model   string `json:"model"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Usage struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(rawResponse, &response); err != nil {
		return nil, wrapProviderResponseError("anthropic", fmt.Errorf("decode response: %w", err))
	}
	var content strings.Builder
	for _, block := range response.Content {
		if block.Type == "text" && block.Text != "" {
			content.WriteString(block.Text)
		}
	}
	if strings.TrimSpace(content.String()) == "" {
		return nil, wrapProviderResponseError("anthropic", errors.New("response contained no text block"))
	}
	modelName := response.Model
	if modelName == "" {
		modelName = r.ModelID
	}
	return &ChatResponse{
		Content:         content.String(),
		Model:           modelName,
		ReasoningEffort: r.ReasoningEffort,
		TokensUsed:      response.Usage.InputTokens + response.Usage.OutputTokens,
		InputTokens:     response.Usage.InputTokens,
		OutputTokens:    response.Usage.OutputTokens,
	}, nil
}

func buildResponsesBody(r resolvedModel, msgs []ChatMessage) map[string]interface{} {
	var instructions string
	var inputParts []map[string]interface{}
	for _, m := range msgs {
		if m.Role == "system" {
			instructions = m.Content
			continue
		}
		inputParts = append(inputParts, map[string]interface{}{"role": m.Role, "content": m.Content})
	}
	body := map[string]interface{}{"model": r.ModelID, "input": inputParts}
	if instructions != "" {
		body["instructions"] = instructions
	}
	if !r.OmitMaxTokens {
		body["max_output_tokens"] = r.MaxTokens
	}
	if !r.OmitTemperature {
		body["temperature"] = r.Temperature
	}
	if r.TopP != nil {
		body["top_p"] = *r.TopP
	}
	if r.ReasoningEffort != "" {
		body["reasoning"] = map[string]interface{}{"effort": r.ReasoningEffort}
	}
	return body
}

func (gw *AIGateway) chatResponses(ctx context.Context, r resolvedModel, msgs []ChatMessage) (*ChatResponse, error) {
	r = normalizeResolvedEndpoint(r)
	if err := gw.waitRateLimits(ctx, r, msgs); err != nil {
		return nil, fmt.Errorf("wait for model rate limit: %w", err)
	}
	bodyBytes, err := json.Marshal(buildResponsesBody(r, msgs))
	if err != nil {
		return nil, fmt.Errorf("responses marshal: %w", err)
	}
	endpoint := strings.TrimRight(r.BaseURL, "/") + r.APIStyle
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+r.APIKey)

	resp, err := gw.httpClient().Do(httpReq)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &providerFailoverError{cause: fmt.Errorf("responses api: %w", err)}
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, providerProtocolStatusError(
			"responses", resp.StatusCode, []byte(readProviderErrorBody(resp.Body)), r.APIKey,
		)
	}
	rawResponse, err := readProviderResponseBody(resp.Body, maxProviderJSONResponseBytes, "responses api response")
	if err != nil {
		return nil, wrapProviderResponseError("responses", err)
	}
	var result struct {
		Model  string `json:"model"`
		Output []struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"output"`
		Usage struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(rawResponse, &result); err != nil {
		return nil, wrapProviderResponseError("responses", fmt.Errorf("decode response: %w", err))
	}
	var content strings.Builder
	for _, output := range result.Output {
		for _, item := range output.Content {
			content.WriteString(item.Text)
		}
	}
	if strings.TrimSpace(content.String()) == "" {
		return nil, wrapProviderResponseError("responses", errors.New("response contained no text output"))
	}
	modelName, err := gw.resolveOpenAIResponseModel(r.ModelID, result.Model)
	if err != nil {
		return nil, err
	}
	reportedModels, identityMatch := openAIReportedModelEvidence(r.ModelID, result.Model)
	return &ChatResponse{
		Content:             content.String(),
		Model:               modelName,
		RequestedModel:      r.ModelID,
		ReportedModels:      reportedModels,
		ModelIdentityPolicy: string(CurrentModelIdentityPolicy()),
		ModelIdentityMatch:  identityMatch,
		ReasoningEffort:     r.ReasoningEffort,
		InputTokens:         result.Usage.InputTokens,
		OutputTokens:        result.Usage.OutputTokens,
		TokensUsed:          result.Usage.InputTokens + result.Usage.OutputTokens,
	}, nil
}
