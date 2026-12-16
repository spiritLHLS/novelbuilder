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
	"time"

	"go.uber.org/zap"
)

func (gw *AIGateway) chatOpenAI(ctx context.Context, r resolvedModel, msgs []ChatMessage) (*ChatResponse, error) {
	r = normalizeResolvedEndpoint(r)
	if err := gw.waitRateLimits(ctx, r, msgs); err != nil {
		return nil, fmt.Errorf("wait for model rate limit: %w", err)
	}
	releaseSlot, err := gw.acquireMimoRequestSlot(ctx, r)
	if err != nil {
		return nil, fmt.Errorf("wait for long-reasoning model request slot: %w", err)
	}
	defer releaseSlot()
	apiStyle := r.APIStyle
	if apiStyle == "" {
		apiStyle = "/chat/completions"
	}
	endpoint := strings.TrimRight(r.BaseURL, "/") + apiStyle
	body := buildOpenAIChatBody(r, msgs)
	providerStatusError := func(prefix string, status int, responseBody []byte) error {
		return openAIProviderStatusError(prefix, status, responseBody, r.APIKey)
	}
	gw.applyCachedOpenAIRequestCapabilities(r, body)
	applyOpenAICompletionTokenLimit(body, gw.openAICompletionTokenLimit(r))
	send := func(payload map[string]interface{}) (*http.Response, error) {
		bodyBytes, err := json.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("openai-compatible request marshal: %w", err)
		}
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
		if err != nil {
			return nil, fmt.Errorf("build openai-compatible request: %w", err)
		}
		httpReq.Header.Set("Content-Type", "application/json")
		if r.APIKey != "" {
			httpReq.Header.Set("Authorization", "Bearer "+r.APIKey)
		}
		return gw.openAIClient(r).Do(httpReq)
	}
	readResponse := func(resp *http.Response, payload map[string]interface{}) ([]byte, error) {
		expectStream, _ := payload["stream"].(bool)
		raw, readErr := readOpenAIResponseBody(
			resp,
			expectStream,
			openAIReasoningOnlyStreamEventLimit(r, payload),
			openAIReasoningOnlyStreamTimeout(r, payload),
		)
		if readErr != nil {
			return nil, fmt.Errorf("read openai-compatible response: %w", readErr)
		}
		return raw, nil
	}
	waitRetry := func(delay time.Duration) error {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return nil
		}
	}
	sendWithTransientTransportRetry := func(payload map[string]interface{}) (*http.Response, error) {
		for attempt := 0; ; attempt++ {
			resp, sendErr := send(payload)
			if sendErr == nil {
				return resp, nil
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if !isOpenAITransientTransportError(sendErr) {
				return nil, sendErr
			}
			if attempt >= openAITransientTransportRetryLimit(r) {
				return nil, openAIProviderTransportError(sendErr)
			}
			delay := openAITransientRetryDelay(nil, attempt, time.Now())
			if gw.logger != nil {
				gw.logger.Warn("retrying transient OpenAI-compatible transport failure",
					zap.String("model", r.ModelID),
					zap.Int("attempt", attempt+1),
					zap.Duration("backoff", delay),
					zap.Error(sendErr))
			}
			if err := waitRetry(delay); err != nil {
				return nil, err
			}
			if err := gw.waitRateLimits(ctx, r, msgs); err != nil {
				return nil, fmt.Errorf("wait for OpenAI-compatible transport retry rate limit: %w", err)
			}
		}
	}
	sendRateLimitedRetry := func(payload map[string]interface{}) (*http.Response, error) {
		if err := gw.waitRateLimits(ctx, r, msgs); err != nil {
			return nil, fmt.Errorf("wait for OpenAI-compatible retry rate limit: %w", err)
		}
		return sendWithTransientTransportRetry(payload)
	}
	waitTransientRetry := func() error { return waitRetry(2 * time.Second) }
	retryTransientStatus := func(resp *http.Response, payload map[string]interface{}) (*http.Response, error) {
		for attempt := 0; attempt < openAITransientStatusRetryLimit(r); attempt++ {
			if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode < 500 {
				return resp, nil
			}
			status := resp.StatusCode
			fromEffort, toEffort, loweredReasoning := "", "", false
			if status == http.StatusBadGateway || status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout {
				fromEffort, toEffort, loweredReasoning = lowerMimoReasoningAfterTransientStatus(r.ModelID, payload)
			}
			delay := openAITransientRetryDelay(resp, attempt, time.Now())
			if status == http.StatusTooManyRequests {
				gw.recordMimoRateLimit(r, delay)
			}
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
			_ = resp.Body.Close()
			if err := waitRetry(delay); err != nil {
				return nil, err
			}
			if gw.logger != nil {
				fields := []zap.Field{
					zap.Int("status", status), zap.String("model", r.ModelID),
					zap.Int("attempt", attempt+1), zap.Duration("backoff", delay),
				}
				if loweredReasoning {
					fields = append(fields,
						zap.String("from_effort", fromEffort), zap.String("to_effort", toEffort),
					)
				}
				gw.logger.Warn("retrying transient OpenAI-compatible HTTP status", fields...)
			}
			var err error
			resp, err = sendRateLimitedRetry(payload)
			if err != nil {
				return nil, err
			}
		}
		return resp, nil
	}
	retryMimoWithEffortAndTransport := func(effort string, stream bool) (openAIChatWireResponse, error) {
		effortLabel := effort
		if effortLabel == "" {
			effortLabel = "provider-default"
		}
		if rateErr := gw.waitRateLimits(ctx, r, msgs); rateErr != nil {
			return openAIChatWireResponse{}, fmt.Errorf("wait for adaptive reasoning %s retry rate limit: %w", effortLabel, rateErr)
		}
		fallbackBody := make(map[string]interface{}, len(body))
		for key, value := range body {
			fallbackBody[key] = value
		}
		if effort == "" {
			delete(fallbackBody, "reasoning_effort")
		} else {
			fallbackBody["reasoning_effort"] = effort
		}
		fallbackBody["stream"] = stream
		fallbackResp, fallbackErr := sendWithTransientTransportRetry(fallbackBody)
		if fallbackErr != nil {
			return openAIChatWireResponse{}, fmt.Errorf("adaptive reasoning %s retry request: %w", effortLabel, fallbackErr)
		}
		fallbackResp, fallbackErr = retryTransientStatus(fallbackResp, fallbackBody)
		if fallbackErr != nil {
			return openAIChatWireResponse{}, fmt.Errorf("adaptive reasoning %s transient retry: %w", effortLabel, fallbackErr)
		}
		if fallbackResp.StatusCode >= 400 {
			fallbackError, _ := io.ReadAll(io.LimitReader(fallbackResp.Body, 1<<20))
			_ = fallbackResp.Body.Close()
			return openAIChatWireResponse{}, providerStatusError(
				"adaptive reasoning "+effortLabel+" retry", fallbackResp.StatusCode, fallbackError,
			)
		}
		fallbackRaw, fallbackErr := readResponse(fallbackResp, fallbackBody)
		if fallbackErr != nil && ctx.Err() == nil && !isTimeoutLikeError(fallbackErr) {
			if waitErr := waitTransientRetry(); waitErr == nil {
				fallbackResp, fallbackErr = sendRateLimitedRetry(fallbackBody)
				if fallbackErr == nil && fallbackResp.StatusCode < 400 {
					fallbackRaw, fallbackErr = readResponse(fallbackResp, fallbackBody)
				} else if fallbackErr == nil {
					fallbackError, _ := io.ReadAll(io.LimitReader(fallbackResp.Body, 1<<20))
					_ = fallbackResp.Body.Close()
					fallbackErr = providerStatusError(
						"adaptive reasoning "+effortLabel+" response retry",
						fallbackResp.StatusCode, fallbackError,
					)
				}
			}
		}
		if fallbackErr != nil {
			return openAIChatWireResponse{}, fmt.Errorf("adaptive reasoning %s retry: %w", effortLabel, fallbackErr)
		}
		return decodeOpenAIChatResponse(fallbackRaw)
	}
	retryMimoWithEffort := func(effort string) (openAIChatWireResponse, error) {
		return retryMimoWithEffortAndTransport(effort, mimoTaskUsesStreaming(r.Task))
	}

	httpResp, err := sendWithTransientTransportRetry(body)
	if err != nil {
		return nil, fmt.Errorf("openai-compatible chat request: %w", err)
	}
	httpResp, err = retryTransientStatus(httpResp, body)
	if err != nil {
		return nil, fmt.Errorf("openai-compatible transient retry: %w", err)
	}
	capabilityRetries := 0
	for httpResp.StatusCode >= 400 {
		errorBody, _ := io.ReadAll(io.LimitReader(httpResp.Body, 1<<20))
		_ = httpResp.Body.Close()
		lowerError := strings.ToLower(string(errorBody))
		_, sentMaxTokens := body["max_tokens"]
		_, sentMaxCompletionTokens := body["max_completion_tokens"]
		sentCompletionTokens := sentMaxTokens || sentMaxCompletionTokens
		if httpResp.StatusCode == http.StatusBadRequest && len(bytes.TrimSpace(errorBody)) == 0 {
			if r.FailoverManaged {
				return nil, &providerFailoverError{cause: providerStatusError(
					"openai-compatible empty HTTP 400", httpResp.StatusCode, errorBody,
				)}
			}
			if gw.logger != nil {
				gw.logger.Warn("retrying OpenAI-compatible HTTP 400 with empty error body",
					zap.String("model", r.ModelID))
			}
			httpResp, err = sendRateLimitedRetry(body)
			if err != nil {
				return nil, fmt.Errorf("openai-compatible empty-400 retry request: %w", err)
			}
			if httpResp.StatusCode < 400 {
				break
			}
			fallbackError, _ := io.ReadAll(io.LimitReader(httpResp.Body, 1<<20))
			_ = httpResp.Body.Close()
			return nil, providerStatusError(
				"openai-compatible after empty-400 retry", httpResp.StatusCode, fallbackError,
			)
		} else if httpResp.StatusCode == http.StatusBadRequest {
			if parameter, removed := gw.removeRejectedOpenAIParameter(r, body, errorBody); removed {
				if gw.logger != nil {
					gw.logger.Warn("OpenAI-compatible endpoint rejected optional request parameter; omitting it for this provider capability",
						zap.String("model", r.ModelID), zap.String("parameter", parameter))
				}
				// This is request capability negotiation, not a model outage. Retry the
				// corrected payload against the same reachable candidate so a healthy
				// primary is not abandoned for an unavailable fallback provider.
				httpResp, err = sendRateLimitedRetry(body)
				if err == nil {
					httpResp, err = retryTransientStatus(httpResp, body)
				}
				if err != nil {
					return nil, fmt.Errorf("openai-compatible unsupported-parameter fallback request: %w", err)
				}
				if httpResp.StatusCode < 400 {
					break
				}
				capabilityRetries++
			} else if sentMaxTokens && strings.Contains(lowerError, "max_completion_tokens") {
				gw.rememberOpenAIRequiresMaxCompletionTokens(r)
				body["max_completion_tokens"] = body["max_tokens"]
				delete(body, "max_tokens")
				httpResp, err = sendRateLimitedRetry(body)
				if err != nil {
					return nil, fmt.Errorf("openai-compatible fallback request: %w", err)
				}
				if httpResp.StatusCode < 400 {
					break
				}
			} else if sentCompletionTokens {
				limit := openAICompletionTokenLimitFromError(errorBody)
				if limit <= 0 || !gw.rememberOpenAICompletionTokenLimit(r, limit) ||
					!applyOpenAICompletionTokenLimit(body, limit) {
					return nil, providerStatusError(
						"openai-compatible", httpResp.StatusCode, errorBody,
					)
				}
				if gw.logger != nil {
					gw.logger.Warn("OpenAI-compatible endpoint capped completion tokens",
						zap.String("model", r.ModelID), zap.Int("max_completion_tokens", limit))
				}
				httpResp, err = sendRateLimitedRetry(body)
				if err == nil {
					httpResp, err = retryTransientStatus(httpResp, body)
				}
				if err != nil {
					return nil, fmt.Errorf("openai-compatible completion-token fallback request: %w", err)
				}
				if httpResp.StatusCode < 400 {
					break
				}
				capabilityRetries++
			} else {
				return nil, providerStatusError(
					"openai-compatible", httpResp.StatusCode, errorBody,
				)
			}
		} else {
			return nil, providerStatusError(
				"openai-compatible", httpResp.StatusCode, errorBody,
			)
		}
		if capabilityRetries >= len(optionalOpenAIRequestParameters)+2 {
			fallbackError, _ := io.ReadAll(io.LimitReader(httpResp.Body, 1<<20))
			_ = httpResp.Body.Close()
			return nil, providerStatusError(
				"openai-compatible capability fallback", httpResp.StatusCode, fallbackError,
			)
		}
	}
	rawResponse, err := readResponse(httpResp, body)
	if err != nil && !r.FailoverManaged && ctx.Err() == nil && !isTimeoutLikeError(err) {
		if waitErr := waitTransientRetry(); waitErr == nil {
			httpResp, err = sendRateLimitedRetry(body)
			if err == nil {
				httpResp, err = retryTransientStatus(httpResp, body)
			}
			if err == nil && httpResp.StatusCode < 400 {
				rawResponse, err = readResponse(httpResp, body)
			} else if err == nil {
				errorBody, _ := io.ReadAll(io.LimitReader(httpResp.Body, 1<<20))
				_ = httpResp.Body.Close()
				err = providerStatusError("openai-compatible", httpResp.StatusCode, errorBody)
			}
		}
	}
	if err != nil {
		return nil, wrapProviderResponseError("openai-compatible", err)
	}
	effectiveEffort, _ := body["reasoning_effort"].(string)
	response, err := decodeOpenAIChatResponse(rawResponse)
	if err != nil {
		var noContent *openAIStreamNoContentError
		effort, _ := body["reasoning_effort"].(string)
		canFallback := !r.FailoverManaged && IsLongReasoningModel(r.ModelID) &&
			(effort == "" || effort == "high" || effort == "medium" || effort == "low") && errors.As(err, &noContent)
		if !canFallback {
			return nil, wrapProviderResponseError("openai-compatible", err)
		}
		lastErr := err
		// The relay occasionally completes a low-reasoning stream with reasoning
		// frames only. One rate-limited low replay is cheaper and safer than
		// restarting the durable chapter task after its other reviewers finished.
		fallbackEfforts := []string{}
		if effort == "" {
			if strings.EqualFold(strings.TrimSpace(r.Task), "state_settlement") {
				// The settlement caller already owns bounded independent retries. Do
				// not turn one provider-default attempt into another forced low-mode
				// stream, which is the transport behavior this task is escaping.
				fallbackEfforts = nil
			} else {
				fallbackEfforts = []string{"low"}
			}
		} else if effort == "high" {
			fallbackEfforts = []string{"medium", "low", ""}
		} else if effort == "medium" {
			fallbackEfforts = []string{"low", ""}
		} else if effort == "low" {
			if mimoCreativeProseTask(r.Task) {
				// A low-effort prose stream already receives a larger, bounded
				// reasoning window. Replaying it as provider-default and low again
				// repeats the same prompt without advancing durable task state.
				fallbackEfforts = nil
			} else {
				// Keep the recovery stream-only and do not replay the same low mode
				// after provider-default also returns reasoning without content. The
				// structured caller owns its bounded contract-level retry; repeating
				// low here multiplied one logical attempt into three long requests.
				fallbackEfforts = []string{""}
			}
		}
		initialEffort := effort
		if initialEffort == "" {
			initialEffort = "provider-default"
		}
		for _, fallbackEffort := range fallbackEfforts {
			fallbackLabel := fallbackEffort
			if fallbackLabel == "" {
				fallbackLabel = "provider-default"
			}
			if gw.logger != nil {
				fromLabel := effort
				if fromLabel == "" {
					fromLabel = "provider-default"
				}
				gw.logger.Warn("Long-reasoning model stream ended without content; retrying with lower reasoning",
					zap.String("model", r.ModelID),
					zap.String("from_effort", fromLabel),
					zap.String("to_effort", fallbackLabel),
					zap.Int("events", noContent.Events),
					zap.Int("reasoning_events", noContent.ReasoningEvents),
					zap.Bool("done", noContent.Done))
			}
			response, lastErr = retryMimoWithEffort(fallbackEffort)
			if lastErr == nil {
				effectiveEffort = fallbackEffort
				break
			}
			effort = fallbackEffort
			if !errors.As(lastErr, &noContent) {
				break
			}
		}
		if lastErr != nil {
			return nil, wrapProviderResponseError("openai-compatible", fmt.Errorf(
				"adaptive reasoning fallback exhausted after %s-reasoning failure: %w", initialEffort, lastErr,
			))
		}
	}
	if len(response.Choices) == 0 {
		return nil, wrapProviderResponseError("openai-compatible", errors.New("response contained no choices"))
	}
	content := strings.TrimSpace(response.Choices[0].Message.Content)
	if content == "" {
		return nil, wrapProviderResponseError("openai-compatible", errors.New("response contained no message content"))
	}
	modelName, err := gw.resolveOpenAIResponseModel(r.ModelID, response.Model, response.ReportedModels...)
	if err != nil {
		return nil, err
	}
	reportedModels, identityMatch := openAIReportedModelEvidence(
		r.ModelID, response.Model, response.ReportedModels...,
	)
	totalTokens := response.Usage.TotalTokens
	if totalTokens == 0 {
		totalTokens = response.Usage.PromptTokens + response.Usage.CompletionTokens
	}
	return &ChatResponse{
		Content:             content,
		Model:               modelName,
		RequestedModel:      r.ModelID,
		ReportedModels:      reportedModels,
		ModelIdentityPolicy: string(CurrentModelIdentityPolicy()),
		ModelIdentityMatch:  identityMatch,
		ReasoningEffort:     effectiveEffort,
		TokensUsed:          totalTokens,
		InputTokens:         response.Usage.PromptTokens,
		OutputTokens:        response.Usage.CompletionTokens,
	}, nil
}
