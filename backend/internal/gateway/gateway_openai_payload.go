package gateway

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/novelbuilder/backend/internal/models"
	"go.uber.org/zap"
)

type ModelIdentityPolicy string

const (
	ModelIdentityPolicyStrict ModelIdentityPolicy = "strict"
	ModelIdentityPolicyWarn   ModelIdentityPolicy = "warn"
)

// CurrentModelIdentityPolicy keeps generation available when compatible relays
// omit or rewrite response model IDs. Only an explicit strict policy enables
// fail-closed verification; malformed or legacy values remain diagnostic-only.
func CurrentModelIdentityPolicy() ModelIdentityPolicy {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("LLM_MODEL_IDENTITY_POLICY"))) {
	case string(ModelIdentityPolicyStrict):
		return ModelIdentityPolicyStrict
	default:
		return ModelIdentityPolicyWarn
	}
}

// ProviderModelIdentityError reports an observable provider contract violation.
// It is safe to expose through authenticated diagnostics because it contains
// model IDs only, never credentials or provider response content.
type ProviderModelIdentityError struct {
	RequestedModel string
	ReportedModel  string
}

func (e *ProviderModelIdentityError) Error() string {
	if strings.TrimSpace(e.ReportedModel) == "" {
		return fmt.Sprintf(
			"OpenAI-compatible response did not identify the requested long-reasoning model %q",
			e.RequestedModel,
		)
	}
	return fmt.Sprintf(
		"OpenAI-compatible response model %q does not match requested model %q",
		e.ReportedModel,
		e.RequestedModel,
	)
}

// PauseTaskOnFailure lets durable task queues preserve resumable long-form
// work when a relay substitutes a model. Retrying the same immutable provider
// contract only wastes attempts; the task can resume after the profile is fixed.
func (*ProviderModelIdentityError) PauseTaskOnFailure() bool    { return true }
func (*ProviderModelIdentityError) AllowProviderFailover() bool { return true }
func (*ProviderModelIdentityError) CandidatePermanent() bool    { return true }

func buildOpenAIChatBody(r resolvedModel, msgs []ChatMessage) map[string]interface{} {
	body := map[string]interface{}{
		"model":    r.ModelID,
		"messages": msgs,
	}
	if !r.OmitMaxTokens && r.MaxTokens > 0 {
		body["max_tokens"] = r.MaxTokens
	}
	if !r.OmitTemperature {
		body["temperature"] = r.Temperature
	}
	if r.TopP != nil {
		body["top_p"] = *r.TopP
	}
	if r.FrequencyPenalty != nil {
		body["frequency_penalty"] = *r.FrequencyPenalty
	}
	if r.PresencePenalty != nil {
		body["presence_penalty"] = *r.PresencePenalty
	}
	if r.Seed != nil {
		body["seed"] = *r.Seed
	}
	if effort := models.EffectiveReasoningEffort(r.ModelID, r.ReasoningEffort); effort != "" {
		body["reasoning_effort"] = effort
	}
	if IsLongReasoningModel(r.ModelID) {
		// Creative, review, and state-settlement calls stream so the relay does
		// not hold reasoning plus the response behind its gateway timeout. The
		// remaining small post-process contracts stay on ordinary JSON.
		body["stream"] = mimoTaskUsesStreaming(r.Task)
	}
	return body
}

// lowerMimoReasoningAfterTransientStatus keeps the configured high-reasoning
// request as the first attempt. Some OpenAI-compatible MiMo relays return 5xx
// rather than a reasoning-only response when that level cannot finish. Reuse
// the existing bounded transient-retry budget while stepping down, instead of
// multiplying the retry budget once per effort level.
func lowerMimoReasoningAfterTransientStatus(modelID string, payload map[string]interface{}) (from, to string, lowered bool) {
	if !IsLongReasoningModel(modelID) {
		return "", "", false
	}
	from, _ = payload["reasoning_effort"].(string)
	from = strings.ToLower(strings.TrimSpace(from))
	switch from {
	case "high":
		to = "medium"
	case "medium":
		to = "low"
	default:
		return "", "", false
	}
	if to == "" {
		delete(payload, "reasoning_effort")
	} else {
		payload["reasoning_effort"] = to
	}
	return from, to, true
}

// validateOpenAIResponseModel prevents an OpenAI-compatible relay from
// silently substituting a different model. An omitted response model remains
// compatible with providers that do not return that optional field, but a
// supplied name is an observable contract and must match the selected profile.
func validateOpenAIResponseModel(requested, returned string) error {
	return validateOpenAIResponseModelWithPolicy(requested, returned, CurrentModelIdentityPolicy())
}

func validateOpenAIResponseModelWithPolicy(requested, returned string, policy ModelIdentityPolicy) error {
	requested = strings.TrimSpace(requested)
	returned = strings.TrimSpace(returned)
	if requested == "" || returned == "" || openAIResponseModelMatches(requested, returned) {
		return nil
	}
	if policy == ModelIdentityPolicyWarn {
		return nil
	}
	return &ProviderModelIdentityError{RequestedModel: requested, ReportedModel: returned}
}

// resolveOpenAIResponseModel applies the same identity contract to every
// OpenAI-compatible transport. Long-reasoning models must identify themselves;
// ordinary providers may omit the optional field and inherit the requested ID.
func resolveOpenAIResponseModel(requested, returned string) (string, error) {
	return resolveOpenAIResponseModelWithPolicy(requested, returned, CurrentModelIdentityPolicy())
}

func resolveOpenAIResponseModelWithPolicy(requested, returned string, policy ModelIdentityPolicy) (string, error) {
	requested = strings.TrimSpace(requested)
	returned = strings.TrimSpace(returned)
	if returned == "" {
		if IsLongReasoningModel(requested) && policy != ModelIdentityPolicyWarn {
			return "", &ProviderModelIdentityError{RequestedModel: requested}
		}
		return requested, nil
	}
	if err := validateOpenAIResponseModelWithPolicy(requested, returned, policy); err != nil {
		return "", err
	}
	return returned, nil
}

func (gw *AIGateway) resolveOpenAIResponseModel(requested, returned string, observed ...string) (string, error) {
	policy := CurrentModelIdentityPolicy()
	resolved, err := resolveOpenAIResponseModelWithPolicy(requested, returned, policy)
	if err != nil || policy != ModelIdentityPolicyWarn || gw == nil || gw.logger == nil {
		return resolved, err
	}

	models := append([]string(nil), observed...)
	if len(models) == 0 && strings.TrimSpace(returned) != "" {
		models = append(models, returned)
	}
	if len(models) == 0 {
		gw.logger.Warn("OpenAI-compatible provider omitted model identity",
			zap.String("identity_policy", string(policy)),
			zap.String("requested_model", strings.TrimSpace(requested)))
		return resolved, nil
	}
	seen := make(map[string]struct{}, len(models))
	for _, reported := range models {
		reported = strings.TrimSpace(reported)
		if reported == "" {
			continue
		}
		key := strings.ToLower(reported)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		if !openAIResponseModelMatches(requested, reported) {
			gw.logger.Warn("OpenAI-compatible provider reported a different model",
				zap.String("identity_policy", string(policy)),
				zap.String("requested_model", strings.TrimSpace(requested)),
				zap.String("reported_model", reported))
		}
	}
	return resolved, nil
}

func openAIReportedModelEvidence(requested, returned string, observed ...string) ([]string, bool) {
	models := make([]string, 0, len(observed)+1)
	for _, model := range observed {
		model = strings.TrimSpace(model)
		if model != "" && !containsOpenAIResponseModel(models, model) {
			models = append(models, model)
		}
	}
	returned = strings.TrimSpace(returned)
	if returned != "" && !containsOpenAIResponseModel(models, returned) {
		models = append(models, returned)
	}
	if len(models) == 0 {
		return models, false
	}
	for _, model := range models {
		if !openAIResponseModelMatches(requested, model) {
			return models, false
		}
	}
	return models, true
}

// openAIResponseModelMatches accepts an exact model ID, a provider-qualified
// form of it, or the dated snapshot selected by an advertised rolling alias.
// It deliberately does not use loose substrings: a relay returning another
// model family must remain observable.
func openAIResponseModelMatches(requested, returned string) bool {
	requested = strings.ToLower(strings.TrimSpace(requested))
	returned = strings.ToLower(strings.TrimSpace(returned))
	if openAIResponseModelCandidateMatches(requested, returned) {
		return true
	}
	for _, separator := range []string{"/", ":"} {
		if strings.Count(returned, separator) != 1 {
			continue
		}
		parts := strings.Split(returned, separator)
		if len(parts) == 2 && parts[0] != "" &&
			openAIResponseModelCandidateMatches(requested, parts[1]) {
			return true
		}
	}
	return false
}

func openAIResponseModelCandidateMatches(requested, returned string) bool {
	if requested == "" || returned == "" {
		return false
	}
	if requested == returned {
		return true
	}
	const snapshotDateLength = len("2006-01-02")
	prefix := requested + "-"
	if !strings.HasPrefix(returned, prefix) || len(returned) != len(prefix)+snapshotDateLength {
		return false
	}
	_, err := time.Parse("2006-01-02", strings.TrimPrefix(returned, prefix))
	return err == nil
}
