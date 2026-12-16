package gateway

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
)

// providerFailoverError marks an upstream response that another configured
// model or provider may recover from without replaying a local programming
// error.
type providerFailoverError struct {
	cause              error
	candidatePermanent bool
}

func (e *providerFailoverError) Error() string {
	if e == nil || e.cause == nil {
		return "LLM provider candidate is unavailable"
	}
	return e.cause.Error()
}

func (e *providerFailoverError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func (*providerFailoverError) AllowProviderFailover() bool { return true }

func (e *providerFailoverError) CandidatePermanent() bool {
	return e != nil && e.candidatePermanent
}

// providerResponseError identifies a malformed, incomplete, or empty response
// from an otherwise reachable provider. It is distinct from request-building
// and parameter-validation errors, which must not be replayed.
type providerResponseError struct{ cause error }

func (e *providerResponseError) Error() string {
	if e == nil || e.cause == nil {
		return "LLM provider returned an invalid response"
	}
	return e.cause.Error()
}

func (e *providerResponseError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func (*providerResponseError) AllowProviderFailover() bool { return true }

func wrapProviderResponseError(protocol string, err error) error {
	if err == nil {
		return nil
	}
	return &providerResponseError{cause: fmt.Errorf("%s provider response: %w", protocol, err)}
}

func providerStatusAllowsFailover(status int, detail string) bool {
	if status == 401 || status == 402 || status == 403 || status == 404 || status == 408 ||
		status == 409 || status == 410 || status == 425 || status == 429 || status >= 500 {
		return true
	}
	if status != 400 && status != 422 {
		return false
	}
	lower := strings.ToLower(detail)
	// Relays often wrap an upstream account/model rejection as a generic 400
	// with bad_response_status_code or upstream_error. The request reached the
	// relay, so another explicitly configured provider can still succeed. Local
	// serialization and ordinary validation errors remain non-retryable.
	if providerErrorIsRelayUpstream(lower) {
		return true
	}
	hasModel := strings.Contains(lower, "model") || strings.Contains(lower, "模型")
	hasUnavailable := false
	for _, marker := range []string{
		"not found", "unavailable", "unsupported", "not available", "does not exist",
		"no available", "不存在", "不可用", "不支持",
	} {
		if strings.Contains(lower, marker) {
			hasUnavailable = true
			break
		}
	}
	return hasModel && hasUnavailable
}

func providerPaymentErrorIsModelScoped(detail string) bool {
	lower := strings.ToLower(detail)
	hasModel := strings.Contains(lower, "model") || strings.Contains(lower, "模型")
	if !hasModel {
		return false
	}
	for _, marker := range []string{
		"subscription_required",
		"requires an active subscription",
		"requires a subscription",
		"model subscription",
		"需要订阅",
		"模型订阅",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// providerStatusIsConfigurationError distinguishes a credential rejected by
// the configured relay from a relay-authenticated request whose selected
// upstream account failed. NewAPI-compatible relays use
// bad_response_status_code or upstream_error for the latter, so another model
// or upstream node on the same relay can still be usable when a forwarded
// 401/403 is returned.
func providerStatusIsConfigurationError(status int, detail string) bool {
	if status == 401 {
		return !providerErrorIsRelayUpstream(detail)
	}
	if status == 402 {
		// A relay/account billing failure applies to every model in the profile,
		// while a model-specific subscription requirement can be recovered by
		// another candidate on the same relay.
		return !providerPaymentErrorIsModelScoped(detail)
	}
	if status != 403 {
		return false
	}
	return !providerErrorIsRelayUpstream(detail)
}

func providerErrorIsRelayUpstream(detail string) bool {
	lower := strings.ToLower(detail)
	for _, marker := range []string{
		"bad_response_status_code",
		"upstream_error",
		"upstream status",
		"upstream response",
		"upstream account",
		"上游",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func providerStatusIsCandidatePermanent(status int, detail string) bool {
	lower := strings.ToLower(detail)
	hasModel := strings.Contains(lower, "model") || strings.Contains(lower, "模型")
	// A relay may wrap an invalid profile credential in an `upstream_error`
	// envelope. These messages describe a stable key/endpoint problem, so
	// retrying the same candidate only burns the bounded in-call retry budget.
	// Keep generic upstream 401 responses retryable because the remote account
	// can still recover without a configuration change.
	if status == http.StatusUnauthorized {
		for _, marker := range []string{
			"invalid subscription key",
			"wrong api endpoint",
			"invalid api key",
			"invalid api token",
			"authentication failed",
			"无效订阅密钥",
			"错误 api 端点",
			"无效 api key",
		} {
			if strings.Contains(lower, marker) {
				return true
			}
		}
		return false
	}
	if status >= http.StatusInternalServerError && providerServerErrorIsModelUnavailable(lower, hasModel) {
		return true
	}
	if status == http.StatusGone {
		return true
	}
	if status == http.StatusNotFound {
		return hasModel || strings.Contains(lower, "model_not_found")
	}
	if status == http.StatusForbidden && !providerStatusIsConfigurationError(status, detail) {
		return true
	}
	if status == http.StatusPaymentRequired {
		return providerPaymentErrorIsModelScoped(detail)
	}
	if status != http.StatusBadRequest && status != http.StatusUnprocessableEntity {
		return false
	}
	for _, marker := range []string{
		"max_tokens", "max_completion_tokens", "unknown parameter",
		"unrecognized request argument", "unsupported parameter",
		"parameter is not supported",
	} {
		if strings.Contains(lower, marker) {
			return false
		}
	}
	if !hasModel {
		return false
	}
	for _, marker := range []string{
		"not found", "unavailable", "unsupported", "not available", "does not exist",
		"no available", "不存在", "不可用", "不支持",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func providerServerErrorIsModelUnavailable(lowerDetail string, hasModel bool) bool {
	if strings.Contains(lowerDetail, "model_not_found") {
		return true
	}
	if !hasModel {
		return false
	}
	for _, marker := range []string{
		"no available channel", "no available provider", "no available distributor",
		"model unavailable", "model is unavailable", "无可用渠道", "模型不可用",
	} {
		if strings.Contains(lowerDetail, marker) {
			return true
		}
	}
	return false
}

func providerProtocolStatusError(prefix string, status int, body []byte, secrets ...string) error {
	sanitized := redactOpenAIProviderErrorBody(body, secrets...)
	cause := fmt.Errorf("%s api error %d: %s", prefix, status, sanitized)
	if providerStatusIsConfigurationError(status, sanitized) {
		return &ProviderConfigurationError{StatusCode: status, cause: cause}
	}
	if status >= http.StatusInternalServerError &&
		providerStatusIsCandidatePermanent(status, sanitized) {
		return &providerFailoverError{cause: cause, candidatePermanent: true}
	}
	if status >= 500 || status == 429 {
		return &providerRetryDelayError{cause: cause, delay: openAITransientTaskRetryDelay}
	}
	if providerStatusAllowsFailover(status, sanitized) {
		return &providerFailoverError{
			cause:              cause,
			candidatePermanent: providerStatusIsCandidatePermanent(status, sanitized),
		}
	}
	return cause
}

type providerFailoverMarker interface {
	AllowProviderFailover() bool
}

// shouldFailoverProviderError classifies an upstream candidate failure after
// dispatchChatWithFailover has already checked the caller context. A transport
// deadline can therefore move to the next candidate, while caller cancellation
// and deadlines still stop in dispatchChatWithFailover before this is called.
func shouldFailoverProviderError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var marker providerFailoverMarker
	if errors.As(err, &marker) {
		return marker.AllowProviderFailover()
	}
	var netErr net.Error
	if errors.As(err, &netErr) && (netErr.Timeout() || netErr.Temporary()) {
		return true
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr != nil && urlErr.Op != "parse" {
		return true
	}
	return false
}
