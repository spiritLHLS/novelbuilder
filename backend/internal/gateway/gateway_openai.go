package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ── OpenAI / Chat Completions ──────────────────────────────────────────────

const maxOpenAITransientStatusRetries = 5
const maxOpenAITransientTransportRetries = 2
const mimoEmptyBadRequestRetryDelay = 3 * time.Minute
const openAITransientTaskRetryDelay = time.Minute
const openAIUnavailableCapacityTaskRetryDelay = 3 * time.Minute

func openAITransientStatusRetryLimit(r resolvedModel) int {
	if r.FailoverManaged {
		return 0
	}
	if IsLongReasoningModel(r.ModelID) {
		// Three retries are enough to step high -> medium -> low and retry the
		// lowest usable mode once. Provider-default is reserved for a completed
		// reasoning-only response fallback, not repeated relay 5xx responses.
		return 3
	}
	return maxOpenAITransientStatusRetries
}

func openAITransientTransportRetryLimit(r resolvedModel) int {
	if r.FailoverManaged {
		return 0
	}
	return maxOpenAITransientTransportRetries
}

func openAITransientRetryDelay(resp *http.Response, attempt int, now time.Time) time.Duration {
	if resp != nil {
		retryAfter := strings.TrimSpace(resp.Header.Get("Retry-After"))
		if seconds, err := strconv.Atoi(retryAfter); err == nil && seconds >= 0 {
			return min(time.Duration(seconds)*time.Second, 2*time.Minute)
		}
		if retryAt, err := http.ParseTime(retryAfter); err == nil {
			return min(max(time.Duration(0), retryAt.Sub(now)), 2*time.Minute)
		}
	}
	if attempt < 0 {
		attempt = 0
	}
	baseDelay := 2 * time.Second
	maxDelay := 30 * time.Second
	if resp != nil && resp.StatusCode == http.StatusTooManyRequests {
		// A relay-wide quota window is materially different from a short 5xx
		// outage. Retrying at 2/4/8 seconds only extends that window and can burn
		// the parent task's complete attempt budget before capacity returns.
		baseDelay = 15 * time.Second
		maxDelay = 2 * time.Minute
	}
	delay := baseDelay
	for i := 0; i < attempt && delay < maxDelay; i++ {
		delay *= 2
	}
	return min(delay, maxDelay)
}

func isOpenAITransientTransportError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		// http.Client.Timeout and a caller deadline both surface as
		// context.DeadlineExceeded. Retrying them extends a configured request
		// budget by the retry backoff and repeated client timeouts, so leave the
		// durable task policy to decide whether a later retry is appropriate.
		return false
	}
	var netErr net.Error
	if errors.As(err, &netErr) && (netErr.Timeout() || netErr.Temporary()) {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "tls handshake timeout") ||
		strings.Contains(lower, "connection reset") ||
		strings.Contains(lower, "connection refused") ||
		strings.Contains(lower, "broken pipe") ||
		strings.Contains(lower, "unexpected eof") ||
		strings.Contains(lower, "server closed idle connection")
}

func openAIProviderTransportError(err error) error {
	return &providerRetryDelayError{
		cause: fmt.Errorf("openai-compatible transient transport failure: %w", err),
		delay: openAITransientTaskRetryDelay,
	}
}

type providerRetryDelayError struct {
	cause error
	delay time.Duration
}

func (e *providerRetryDelayError) Error() string             { return e.cause.Error() }
func (e *providerRetryDelayError) Unwrap() error             { return e.cause }
func (e *providerRetryDelayError) RetryDelay() time.Duration { return e.delay }
func (e *providerRetryDelayError) PreserveTaskAttempt() bool { return true }
func (*providerRetryDelayError) AllowProviderFailover() bool { return true }

// ProviderConfigurationError identifies a durable profile problem rather than
// a transient generation failure. Task queues use PauseTaskOnFailure to keep
// the current checkpoint intact until the credential or access policy is
// corrected, instead of burning the chapter's limited generation attempts.
//
// Cause is intentionally private: callers can inspect the status code with
// errors.As, but only gateway code can attach an upstream response after it
// passes through the provider-error redaction path.
type ProviderConfigurationError struct {
	StatusCode int
	cause      error
}

func (e *ProviderConfigurationError) Error() string {
	if e == nil {
		return "OpenAI-compatible provider configuration rejected the request"
	}
	if e.cause != nil {
		return e.cause.Error()
	}
	if e.StatusCode > 0 {
		return fmt.Sprintf("OpenAI-compatible provider configuration rejected the request (HTTP %d)", e.StatusCode)
	}
	return "OpenAI-compatible provider configuration rejected the request"
}

func (e *ProviderConfigurationError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

// PauseTaskOnFailure is intentionally separate from retry-delay semantics:
// authentication and authorization will not become valid through a replay of
// the same immutable profile, but a user can resume the task after fixing it.
func (*ProviderConfigurationError) PauseTaskOnFailure() bool    { return true }
func (*ProviderConfigurationError) AllowProviderFailover() bool { return true }

var (
	openAIProviderErrorBearerPattern = regexp.MustCompile(`(?i)\bbearer[[:space:]]+[a-z0-9._~+/=-]{8,}`)
	openAIProviderErrorKeyPattern    = regexp.MustCompile(`(?i)(\b(?:api[_-]?key|authorization|access[_-]?token|refresh[_-]?token|client[_-]?secret|password|secret|token)\b[[:space:]]*[:=][[:space:]]*["']?)[^"'[:space:],}&]+`)
	openAIProviderErrorKeyIDPattern  = regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{12,}\b`)
)

// redactOpenAIProviderErrorBody prevents a provider's error echo from
// persisting the configured credential in queue state, logs, or API responses.
// Error bodies are provider controlled and cannot be trusted to omit request
// headers, payloads, or arbitrary key material.
func redactOpenAIProviderErrorBody(body []byte, secrets ...string) string {
	text := strings.TrimSpace(string(body))
	if text == "" {
		return ""
	}
	var value interface{}
	if json.Unmarshal(body, &value) == nil {
		redactOpenAIProviderErrorValue(value)
		if encoded, err := json.Marshal(value); err == nil {
			text = string(encoded)
		}
	}
	for _, secret := range secrets {
		secret = strings.TrimSpace(secret)
		if secret != "" {
			text = strings.ReplaceAll(text, secret, "[redacted]")
		}
	}
	text = openAIProviderErrorBearerPattern.ReplaceAllString(text, "Bearer [redacted]")
	text = openAIProviderErrorKeyPattern.ReplaceAllString(text, "${1}[redacted]")
	text = openAIProviderErrorKeyIDPattern.ReplaceAllString(text, "[redacted]")
	const maxErrorRunes = 8_000
	runes := []rune(text)
	if len(runes) > maxErrorRunes {
		return string(runes[:maxErrorRunes]) + " [truncated]"
	}
	return text
}

func redactOpenAIProviderErrorValue(value interface{}) {
	switch typed := value.(type) {
	case map[string]interface{}:
		for key, child := range typed {
			if isSensitiveOpenAIProviderErrorKey(key) {
				typed[key] = "[redacted]"
				continue
			}
			redactOpenAIProviderErrorValue(child)
		}
	case []interface{}:
		for _, child := range typed {
			redactOpenAIProviderErrorValue(child)
		}
	}
}

func isSensitiveOpenAIProviderErrorKey(key string) bool {
	normalized := strings.ToLower(strings.TrimSpace(key))
	normalized = strings.NewReplacer("-", "_", ".", "_", " ", "_").Replace(normalized)
	if normalized == "input" || normalized == "body" || normalized == "content" || normalized == "prompt" {
		return true
	}
	for _, marker := range []string{
		"cookie", "token", "secret", "password", "api_key", "apikey", "authorization", "credential",
	} {
		if strings.Contains(normalized, marker) {
			return true
		}
	}
	return false
}

func openAIProviderStatusError(prefix string, status int, body []byte, secrets ...string) error {
	sanitizedBody := redactOpenAIProviderErrorBody(body, secrets...)
	cause := fmt.Errorf("%s api error %d: %s", prefix, status, sanitizedBody)
	if providerStatusIsConfigurationError(status, sanitizedBody) {
		return &ProviderConfigurationError{StatusCode: status, cause: cause}
	}
	if status >= http.StatusInternalServerError &&
		providerStatusIsCandidatePermanent(status, sanitizedBody) {
		return &providerFailoverError{cause: cause, candidatePermanent: true}
	}
	if status == http.StatusBadRequest && len(bytes.TrimSpace(body)) == 0 {
		return &providerRetryDelayError{cause: cause, delay: mimoEmptyBadRequestRetryDelay}
	}
	if status == http.StatusTooManyRequests || status >= http.StatusInternalServerError {
		// The request already exhausted the bounded in-call retries. Preserve a
		// longer queue-level recovery window instead of letting callers relabel a
		// temporary relay outage as a permanent business or schema failure.
		delay := openAITransientTaskRetryDelay
		lowerBody := strings.ToLower(sanitizedBody)
		if status == http.StatusServiceUnavailable &&
			(strings.Contains(lowerBody, "gateway_error") ||
				strings.Contains(lowerBody, "没有可用的内网节点") ||
				strings.Contains(lowerBody, "no available internal")) {
			// No relay worker is available, so an immediate task replay cannot make
			// progress and only consumes the durable attempt budget.
			delay = openAIUnavailableCapacityTaskRetryDelay
		}
		return &providerRetryDelayError{cause: cause, delay: delay}
	}
	if providerStatusAllowsFailover(status, sanitizedBody) {
		return &providerFailoverError{
			cause:              cause,
			candidatePermanent: providerStatusIsCandidatePermanent(status, sanitizedBody),
		}
	}
	return cause
}

func readOpenAIResponseBody(
	resp *http.Response,
	expectStream bool,
	reasoningOnlyEventLimit int,
	reasoningOnlyTimeout time.Duration,
) ([]byte, error) {
	defer resp.Body.Close()
	if !expectStream && !strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		raw, err := io.ReadAll(io.LimitReader(resp.Body, maxOpenAIResponseBytes+1))
		if err != nil {
			return nil, err
		}
		if int64(len(raw)) > maxOpenAIResponseBytes {
			return nil, fmt.Errorf("openai-compatible response exceeds %d bytes", maxOpenAIResponseBytes)
		}
		return raw, nil
	}

	var buf bytes.Buffer
	progress := openAIStreamProgress{}
	var timeoutStop sync.Once
	timeoutDone := make(chan struct{})
	timedOut := make(chan struct{})
	if reasoningOnlyTimeout > 0 {
		timer := time.NewTimer(reasoningOnlyTimeout)
		go func() {
			select {
			case <-timer.C:
				close(timedOut)
				_ = resp.Body.Close()
			case <-timeoutDone:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
			}
		}()
	}
	stopReasoningTimer := func() {
		timeoutStop.Do(func() { close(timeoutDone) })
	}
	defer stopReasoningTimer()
	chunk := make([]byte, 32*1024)
	for {
		n, err := resp.Body.Read(chunk)
		if n > 0 {
			if int64(buf.Len()+n) > maxOpenAIResponseBytes {
				return nil, fmt.Errorf("openai-compatible response exceeds %d bytes", maxOpenAIResponseBytes)
			}
			buf.Write(chunk[:n])
			progress.consume(chunk[:n])
			if progress.contentSeen {
				stopReasoningTimer()
			}
			if progress.complete {
				return buf.Bytes(), nil
			}
			if reasoningOnlyEventLimit > 0 && progress.reasoningOnlyCount() >= reasoningOnlyEventLimit {
				return buf.Bytes(), nil
			}
		}
		if err != nil {
			select {
			case <-timedOut:
				return buf.Bytes(), nil
			default:
			}
			if errors.Is(err, io.EOF) {
				progress.finish()
				return buf.Bytes(), nil
			}
			return nil, err
		}
	}
}

func openAIReasoningOnlyStreamTimeout(r resolvedModel, payload map[string]interface{}) time.Duration {
	if !IsLongReasoningModel(r.ModelID) {
		return 0
	}
	expectStream, _ := payload["stream"].(bool)
	task := strings.ToLower(strings.TrimSpace(r.Task))
	effort, _ := payload["reasoning_effort"].(string)
	effort = strings.ToLower(strings.TrimSpace(effort))
	if expectStream && strings.HasPrefix(task, "blueprint_") {
		// Blueprint calls must remain streaming on the relay. A bounded wall-clock
		// escape is required when it emits heartbeats without enough JSON events to
		// reach the event cutoff.
		return 3 * time.Minute
	}
	if !expectStream {
		// Structured MiMo requests normally use JSON because this relay has a
		// reasoning-only SSE defect. Keep a bounded escape hatch when it ignores
		// stream=false and responds with an SSE body anyway.
		if strings.HasPrefix(task, "blueprint_") {
			return 2 * time.Minute
		}
		switch task {
		case "review_chain":
			return 2 * time.Minute
		case "long_term_review":
			return 3 * time.Minute
		case "state_settlement", "foreshadowing_extraction", "summarization":
			return 90 * time.Second
		default:
			return 0
		}
	}
	switch task {
	case "chapter_generation", "chapter_regeneration":
		// MiMo can emit thousands of tiny reasoning frames before the first prose
		// delta. Frames are not tokens, so use wall time as the primary guard for
		// long-form prose. The timer stops as soon as content appears.
		switch effort {
		case "high":
			return 20 * time.Minute
		case "medium":
			return 18 * time.Minute
		case "low":
			return 15 * time.Minute
		default:
			return 18 * time.Minute
		}
	case "chapter_segment_generation", "chapter_segment_final":
		switch effort {
		case "high":
			return 8 * time.Minute
		case "medium":
			return 6 * time.Minute
		default:
			return 4 * time.Minute
		}
	case "chapter_style_revision":
		// This task returns a complete edited chapter. Keep it below the generation
		// window but allow MiMo enough time to begin prose.
		return 8 * time.Minute
	case "chapter_segment_revision":
		// Segment repair already receives a bounded scene and exact event contract.
		// Waiting as long as a whole-chapter rewrite on a reasoning-only stream
		// turns one local edit into the dominant chapter bottleneck.
		return 4 * time.Minute
	case "review_chain":
		switch effort {
		case "high":
			return 5 * time.Minute
		case "medium":
			return 3 * time.Minute
		case "low":
			return 2 * time.Minute
		default:
			return 3 * time.Minute
		}
	case "long_term_review":
		switch effort {
		case "high":
			return 8 * time.Minute
		case "medium":
			return 5 * time.Minute
		case "low":
			return 3 * time.Minute
		}
	case "state_settlement":
		switch effort {
		case "high":
			return 4 * time.Minute
		case "medium":
			return 3 * time.Minute
		case "low":
			return 2 * time.Minute
		default:
			return 3 * time.Minute
		}
	case "foreshadowing_extraction", "summarization":
		switch effort {
		case "high":
			return 2 * time.Minute
		case "medium":
			return 90 * time.Second
		case "low":
			return 75 * time.Second
		default:
			return 90 * time.Second
		}
	}
	return 0
}

type openAIStreamProgress struct {
	pending             string
	complete            bool
	contentSeen         bool
	reasoningOnlyEvents int
}

func (p *openAIStreamProgress) consume(chunk []byte) {
	p.pending += string(chunk)
	for {
		lineEnd := strings.IndexByte(p.pending, '\n')
		if lineEnd < 0 {
			// Proxies are allowed to flush the terminal SSE field without a
			// trailing newline and keep the HTTP connection alive.
			if line := strings.TrimSpace(strings.TrimSuffix(p.pending, "\r")); line == "[DONE]" || line == "data: [DONE]" {
				p.pending = ""
				p.consumeLine(line)
			}
			return
		}
		line := p.pending[:lineEnd]
		p.pending = p.pending[lineEnd+1:]
		p.consumeLine(line)
	}
}

func (p *openAIStreamProgress) finish() {
	if p.pending != "" {
		p.consumeLine(p.pending)
		p.pending = ""
	}
}

func (p *openAIStreamProgress) consumeLine(rawLine string) {
	line := strings.TrimSpace(strings.TrimSuffix(rawLine, "\r"))
	if line == "" || strings.HasPrefix(line, ":") ||
		strings.HasPrefix(line, "event:") || strings.HasPrefix(line, "id:") ||
		strings.HasPrefix(line, "retry:") {
		return
	}
	payload := line
	if strings.HasPrefix(line, "data:") {
		payload = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
	}
	if payload == "[DONE]" {
		p.complete = true
		return
	}
	if payload == "" || !strings.HasPrefix(payload, "{") {
		return
	}
	if openAIStreamLineHasFinishReason(payload) {
		p.complete = true
	}

	var event openAIChatWireResponse
	if err := json.Unmarshal([]byte(payload), &event); err != nil {
		return
	}
	for _, choice := range event.Choices {
		piece := choice.Delta.Content
		if piece == "" {
			piece = choice.Message.Content
		}
		if piece == "" {
			piece = choice.Text
		}
		if strings.TrimSpace(piece) != "" {
			p.contentSeen = true
			continue
		}
		if hasJSONText(choice.Delta.ReasoningContent) || hasJSONText(choice.Message.ReasoningContent) {
			p.reasoningOnlyEvents++
		}
	}
}

func (p *openAIStreamProgress) reasoningOnlyCount() int {
	if p.contentSeen {
		return 0
	}
	return p.reasoningOnlyEvents
}

func openAIReasoningOnlyStreamEventLimit(r resolvedModel, payload map[string]interface{}) int {
	if !IsLongReasoningModel(r.ModelID) {
		return 0
	}
	expectStream, _ := payload["stream"].(bool)
	if !expectStream && mimoTaskUsesStreaming(r.Task) {
		return 0
	}
	// Quality gates need substantially more reasoning room than prose tasks, but
	// an unbounded reasoning-only stream can occupy one reviewer until the full
	// HTTP timeout. Reserve at least half of the completion budget for the
	// structured verdict, with a generous cap that remains well above the old
	// 768-frame cutoff. A no-content cutoff enters the existing lower-effort
	// replay path; it can never be interpreted as a passing review.
	switch strings.ToLower(strings.TrimSpace(r.Task)) {
	case "review_chain", "long_term_review":
		limit := r.MaxTokens / 2
		if limit < 2_048 {
			limit = 2_048
		}
		if limit > 8_192 {
			limit = 8_192
		}
		return limit
	case "chapter_generation", "chapter_regeneration":
		// Stream events are transport frames, not tokens. Keep this cutoff above
		// the useful wall-clock window so it only protects against an unusually
		// fast frame flood; openAIReasoningOnlyStreamTimeout is the primary bound.
		limit := r.MaxTokens * 2
		if limit < 16_384 {
			limit = 16_384
		}
		if limit > 65_536 {
			limit = 65_536
		}
		return limit
	case "chapter_segment_generation", "chapter_segment_final":
		limit := r.MaxTokens * 2
		if limit < 8_192 {
			limit = 8_192
		}
		if limit > 16_384 {
			limit = 16_384
		}
		return limit
	case "chapter_segment_revision":
		limit := r.MaxTokens
		if limit < 2_048 {
			limit = 2_048
		}
		if limit > 8_192 {
			limit = 8_192
		}
		return limit
	case "chapter_style_revision":
		limit := r.MaxTokens
		if limit < 16_384 {
			limit = 16_384
		}
		if limit > 32_768 {
			limit = 32_768
		}
		return limit
	case "chapter_length_adjustment":
		return 2_048
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(r.Task)), "blueprint_") {
		// Atomic blueprint stages regularly begin content after more than 1024
		// reasoning frames. Reserve one quarter of the completion budget for the
		// committed payload and let the wall-clock timeout handle heartbeat-only
		// streams. This remains far below an unbounded profile-sized completion.
		limit := r.MaxTokens * 3 / 4
		if limit < 1_536 {
			limit = 1_536
		}
		if limit > 4_096 {
			limit = 4_096
		}
		return limit
	}
	effort, _ := payload["reasoning_effort"].(string)
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "high", "medium":
		return mimoReasoningOnlyStreamEventLimit
	default:
		return 0
	}
}

func decodeOpenAIChatResponse(raw []byte) (openAIChatWireResponse, error) {
	var response openAIChatWireResponse
	trimmed := bytes.TrimSpace(raw)
	jsonErr := json.Unmarshal(trimmed, &response)
	if jsonErr == nil {
		content := strings.Builder{}
		reasoningEvents := 0
		for _, choice := range response.Choices {
			if hasJSONText(choice.Delta.ReasoningContent) || hasJSONText(choice.Message.ReasoningContent) {
				reasoningEvents++
			}
			piece := choice.Delta.Content
			if piece == "" {
				piece = choice.Message.Content
			}
			if piece == "" {
				piece = choice.Text
			}
			content.WriteString(piece)
		}
		if content.Len() == 0 {
			return response, &openAIStreamNoContentError{
				Events:          max(1, len(response.Choices)),
				ReasoningEvents: reasoningEvents,
				Done:            true,
			}
		}
		return response, nil
	}

	// Some OpenAI-compatible relays return SSE even when stream was not
	// requested, often beginning with one or more ": ping" comment frames.
	normalized := strings.ReplaceAll(string(raw), "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	cleanedLines := make([]string, 0)
	sawDataField := false
	for _, rawLine := range strings.Split(normalized, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, ":") ||
			strings.HasPrefix(line, "event:") || strings.HasPrefix(line, "id:") ||
			strings.HasPrefix(line, "retry:") {
			continue
		}
		if strings.HasPrefix(line, "data:") {
			sawDataField = true
			line = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		}
		if line != "" && line != "[DONE]" {
			cleanedLines = append(cleanedLines, line)
		}
	}
	if len(cleanedLines) > 0 && !sawDataField {
		if err := json.Unmarshal([]byte(strings.Join(cleanedLines, "\n")), &response); err == nil {
			return response, nil
		}
	}

	var aggregate openAIChatWireResponse
	var content strings.Builder
	parsedEvent := false
	parsedEvents := 0
	reasoningEvents := 0
	malformedEvents := 0
	doneSeen := false
	for _, rawLine := range strings.Split(normalized, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, ":") ||
			strings.HasPrefix(line, "event:") || strings.HasPrefix(line, "id:") ||
			strings.HasPrefix(line, "retry:") {
			continue
		}
		payload := line
		if strings.HasPrefix(line, "data:") {
			payload = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		}
		if payload == "[DONE]" {
			doneSeen = true
			continue
		}
		if payload == "" || !strings.HasPrefix(payload, "{") {
			continue
		}

		var event openAIChatWireResponse
		if err := json.Unmarshal([]byte(payload), &event); err != nil {
			malformedEvents++
			continue
		}
		parsedEvent = true
		parsedEvents++
		if event.Model != "" {
			if aggregate.Model != "" &&
				!openAIResponseModelMatches(aggregate.Model, event.Model) &&
				!openAIResponseModelMatches(event.Model, aggregate.Model) &&
				CurrentModelIdentityPolicy() != ModelIdentityPolicyWarn {
				return openAIChatWireResponse{}, fmt.Errorf(
					"OpenAI-compatible stream changed response model from %q to %q",
					aggregate.Model, event.Model,
				)
			}
			if !containsOpenAIResponseModel(aggregate.ReportedModels, event.Model) {
				aggregate.ReportedModels = append(aggregate.ReportedModels, event.Model)
			}
			aggregate.Model = event.Model
		}
		if event.Usage.PromptTokens != 0 || event.Usage.CompletionTokens != 0 || event.Usage.TotalTokens != 0 {
			aggregate.Usage = event.Usage
		}
		for _, choice := range event.Choices {
			if hasJSONText(choice.Delta.ReasoningContent) || hasJSONText(choice.Message.ReasoningContent) {
				reasoningEvents++
			}
			piece := choice.Delta.Content
			if piece == "" {
				piece = choice.Message.Content
			}
			if piece == "" {
				piece = choice.Text
			}
			content.WriteString(piece)
		}
	}
	if parsedEvent && content.Len() > 0 {
		aggregate.Choices = make([]openAIChatWireChoice, 1)
		aggregate.Choices[0].Message.Content = content.String()
		return aggregate, nil
	}
	if parsedEvent {
		return openAIChatWireResponse{}, &openAIStreamNoContentError{
			Events:          parsedEvents,
			ReasoningEvents: reasoningEvents,
			MalformedEvents: malformedEvents,
			Done:            doneSeen,
		}
	}
	return openAIChatWireResponse{}, fmt.Errorf("decode OpenAI-compatible JSON or SSE response: %w", jsonErr)
}

func containsOpenAIResponseModel(models []string, candidate string) bool {
	for _, model := range models {
		if strings.EqualFold(strings.TrimSpace(model), strings.TrimSpace(candidate)) {
			return true
		}
	}
	return false
}

func hasJSONText(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) && !bytes.Equal(trimmed, []byte(`""`))
}
