package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/novelbuilder/backend/internal/models"
)

var (
	errChapterQualityModelRoute   = errors.New("chapter quality model route is unavailable")
	errChapterQualityCycleTimeout = errors.New("chapter quality model cycle reached its hard time limit")
)

type chapterQualityAdvancedCycleContextKey struct{}
type chapterQualityModelRoutePolicyContextKey struct{}

type chapterQualityModelRoutePolicy struct {
	creativeProfileOrder      []string
	advancedProfileOrder      []string
	escalationAfterFailures   int
	advancedQualityAttemptMax int
	qualityCycleTimeout       time.Duration
}

func chapterQualityModelRoutePolicyFromConfig(
	config map[string]interface{},
) (chapterQualityModelRoutePolicy, bool) {
	if len(config) == 0 {
		return chapterQualityModelRoutePolicy{}, false
	}
	rawPolicy, ok := config["failover_policy"].(map[string]interface{})
	if !ok || !qualityRouteBool(rawPolicy["enabled"], true) {
		return chapterQualityModelRoutePolicy{}, false
	}
	creative := qualityRouteStringList(rawPolicy["creative_profile_order"])
	advanced := qualityRouteStringList(rawPolicy["advanced_profile_order"])
	if len(creative) == 0 || len(advanced) == 0 {
		return chapterQualityModelRoutePolicy{}, false
	}
	defaults := models.DefaultLLMFailoverPolicy()
	escalation := qualityRouteBoundedInt(
		rawPolicy["quality_escalation_after_failures"],
		defaults.QualityEscalationFailures, 1, models.MaxLLMQualitySequenceAttempts-1,
	)
	advancedMax := qualityRouteBoundedInt(
		rawPolicy["advanced_quality_attempt_limit"],
		defaults.AdvancedQualityAttempts, 1, models.MaxLLMQualitySequenceAttempts-escalation,
	)
	cycleTimeoutSeconds := qualityRouteBoundedInt(
		rawPolicy["quality_cycle_timeout_seconds"],
		defaults.QualityCycleTimeoutSeconds,
		models.MinLLMQualityCycleTimeoutSecs,
		models.MaxLLMQualityCycleTimeoutSecs,
	)
	return chapterQualityModelRoutePolicy{
		creativeProfileOrder:      creative,
		advancedProfileOrder:      advanced,
		escalationAfterFailures:   escalation,
		advancedQualityAttemptMax: advancedMax,
		qualityCycleTimeout:       time.Duration(cycleTimeoutSeconds) * time.Second,
	}, true
}

func (p chapterQualityModelRoutePolicy) attemptBudget() int {
	return p.escalationAfterFailures + p.advancedQualityAttemptMax
}

func withAdvancedChapterQualityModelCycle(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, chapterQualityAdvancedCycleContextKey{}, true)
}

func chapterQualityUsesAdvancedModelCycle(ctx context.Context) bool {
	advanced, _ := ctx.Value(chapterQualityAdvancedCycleContextKey{}).(bool)
	return advanced
}

func withAdvancedChapterQualityModelCycleAfterFailure(
	ctx context.Context,
	chapter *models.Chapter,
	config map[string]interface{},
) context.Context {
	policy, active := chapterQualityModelRoutePolicyFromConfig(config)
	if !active || chapter == nil {
		return ctx
	}
	var report models.QualityReport
	if json.Unmarshal(chapter.QualityReport, &report) != nil || report.Pass ||
		!qualityReportReviewedForVersionAtRevision(
			&report, chapter.Version, chapter.QualityReviewRevision,
		) || report.GenerationControl == nil ||
		report.GenerationControl.AttemptCount < policy.escalationAfterFailures {
		return ctx
	}
	return withAdvancedChapterQualityModelCycle(ctx)
}

// A newly requested regeneration starts a fresh bounded quality cycle. If the
// persisted draft was already produced by the advanced sequence, keep that
// escalation even when a later manual review replaced generation_control.
// Task recovery uses withAdvancedChapterQualityModelCycleFromDraft instead so
// a full-cycle attempt can continue with its original global attempt number.
func withAdvancedChapterQualityModelCycleForRegeneration(
	ctx context.Context,
	chapter *models.Chapter,
	config map[string]interface{},
) context.Context {
	ctx = withAdvancedChapterQualityModelCycleAfterFailure(ctx, chapter, config)
	if chapterQualityUsesAdvancedModelCycle(ctx) {
		return ctx
	}
	if _, active := chapterQualityModelRoutePolicyFromConfig(config); active &&
		chapterGeneratedWithAdvancedQualityRoute(chapter) {
		return withAdvancedChapterQualityModelCycle(ctx)
	}
	return ctx
}

func withAdvancedChapterQualityModelCycleFromDraft(
	ctx context.Context,
	chapter *models.Chapter,
	config map[string]interface{},
) context.Context {
	policy, active := chapterQualityModelRoutePolicyFromConfig(config)
	if !active || !chapterGeneratedWithAdvancedQualityRoute(chapter) ||
		!chapterGeneratedInAdvancedQualityCycle(chapter, policy) {
		return ctx
	}
	return withAdvancedChapterQualityModelCycle(ctx)
}

func chapterGeneratedInAdvancedQualityCycle(
	chapter *models.Chapter,
	policy chapterQualityModelRoutePolicy,
) bool {
	if chapter == nil || len(chapter.GenParams) == 0 {
		return false
	}
	var metadata struct {
		LLM struct {
			QualityRouteAttempt int    `json:"quality_route_attempt"`
			QualityRouteScope   string `json:"quality_route_attempt_scope"`
		} `json:"llm"`
	}
	if json.Unmarshal(chapter.GenParams, &metadata) != nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(metadata.LLM.QualityRouteScope)) {
	case "advanced_cycle":
		return true
	case "full_cycle":
		return false
	}
	// Backward-compatible inference for drafts written before the scope marker:
	// full-cycle advanced attempts start strictly after the creative threshold,
	// while a dedicated advanced cycle is numbered locally from one.
	return metadata.LLM.QualityRouteAttempt > 0 &&
		metadata.LLM.QualityRouteAttempt <= policy.escalationAfterFailures
}

func chapterGeneratedWithAdvancedQualityRoute(chapter *models.Chapter) bool {
	if chapter == nil || len(chapter.GenParams) == 0 {
		return false
	}
	var metadata struct {
		LLM struct {
			QualityRouteSequence string `json:"quality_route_sequence"`
		} `json:"llm"`
	}
	return json.Unmarshal(chapter.GenParams, &metadata) == nil &&
		strings.EqualFold(strings.TrimSpace(metadata.LLM.QualityRouteSequence), "advanced")
}

func chapterQualityModelBudgetExhausted(
	chapter *models.Chapter,
	config map[string]interface{},
) (*models.QualityReport, bool) {
	policy, active := chapterQualityModelRoutePolicyFromConfig(config)
	if !active || chapter == nil || len(chapter.QualityReport) == 0 {
		return nil, false
	}
	var report models.QualityReport
	if json.Unmarshal(chapter.QualityReport, &report) != nil ||
		report.PolicyVersion != CurrentShortTermQualityPolicyVersion ||
		report.ChapterVersion != chapter.Version ||
		report.QualityReviewRevision < chapter.QualityReviewRevision ||
		report.GenerationControl == nil {
		return nil, false
	}
	control := report.GenerationControl
	terminalFailure := control.Paused ||
		strings.EqualFold(strings.TrimSpace(control.State), "paused") ||
		chapterQualityAttemptFailureState(control.State)
	budget := policy.attemptBudget()
	if chapterGeneratedWithAdvancedQualityRoute(chapter) &&
		chapterGeneratedInAdvancedQualityCycle(chapter, policy) {
		budget = policy.advancedQualityAttemptMax
	}
	return &report, terminalFailure && control.AttemptCount >= budget
}

func chapterQualityModelAttemptBudget(
	ctx context.Context,
	policy chapterQualityModelRoutePolicy,
) int {
	if chapterQualityUsesAdvancedModelCycle(ctx) {
		return policy.advancedQualityAttemptMax
	}
	return policy.attemptBudget()
}

func withChapterQualityModelAttemptBudget(
	ctx context.Context,
	projectID string,
	config map[string]interface{},
) context.Context {
	policy, active := chapterQualityModelRoutePolicyFromConfig(config)
	if !active {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = context.WithValue(ctx, chapterQualityModelRoutePolicyContextKey{}, policy)
	settings := ProjectGenerationSettingsFromContext(ctx)
	budget := chapterQualityModelAttemptBudget(ctx, policy)
	if settings.Quality.ChapterFinalAttempts <= budget {
		return ctx
	}
	settings.Quality.ChapterFinalAttempts = budget
	return WithProjectGenerationSettingsForProject(ctx, projectID, settings)
}

func withChapterQualityModelCycleTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	policy, active := ctx.Value(chapterQualityModelRoutePolicyContextKey{}).(chapterQualityModelRoutePolicy)
	if !active || policy.qualityCycleTimeout <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeoutCause(ctx, policy.qualityCycleTimeout, errChapterQualityCycleTimeout)
}

func chapterQualityModelCycleTimedOut(ctx context.Context) bool {
	return ctx != nil && errors.Is(context.Cause(ctx), errChapterQualityCycleTimeout)
}

func chapterQualityModelCycleTimeoutError(ctx context.Context, operationErr error) error {
	if !chapterQualityModelCycleTimedOut(ctx) {
		return nil
	}
	if operationErr == nil {
		return errChapterQualityCycleTimeout
	}
	return fmt.Errorf("%w: %v", errChapterQualityCycleTimeout, operationErr)
}

func chapterRequestForQualityAttempt(
	ctx context.Context,
	request models.GenerateChapterRequest,
) (models.GenerateChapterRequest, error) {
	config, err := llmConfigForChapterQualityAttempt(ctx, request.LLMConfig)
	if err != nil {
		return request, err
	}
	request.LLMConfig = config
	return request, nil
}

func llmConfigForChapterQualityAttempt(
	ctx context.Context,
	config map[string]interface{},
) (map[string]interface{}, error) {
	policy, active := chapterQualityModelRoutePolicyFromConfig(config)
	if !active {
		return config, nil
	}
	attempt := chapterQualityAttemptFromContext(ctx)
	if attempt < 1 {
		return config, nil
	}
	budget := chapterQualityModelAttemptBudget(ctx, policy)
	if attempt > budget {
		return nil, fmt.Errorf(
			"%w: attempt %d exceeds the bounded quality model budget of %d",
			errChapterQualityModelRoute, attempt, budget,
		)
	}

	candidates := qualityRouteCandidatesByProfile(config)
	sequence := "creative"
	requiredProfileIDs := policy.creativeProfileOrder
	sequenceAttempt := attempt
	if chapterQualityUsesAdvancedModelCycle(ctx) || attempt > policy.escalationAfterFailures {
		sequence = "advanced"
		requiredProfileIDs = policy.advancedProfileOrder
		if !chapterQualityUsesAdvancedModelCycle(ctx) {
			sequenceAttempt = attempt - policy.escalationAfterFailures
		}
	}
	// A model that can return prose but repeatedly fails the quality gate is a
	// capability failure, not a transport failure. Rotate the primary profile
	// within the active sequence on every quality attempt so the next configured
	// model actually gets a turn. Once escalation starts, keep the request inside
	// the advanced sequence; silently falling back to the creative sequence would
	// defeat the capability escalation while still consuming its bounded budget.
	orderedProfileIDs := rotateQualityRouteProfileIDs(requiredProfileIDs, sequenceAttempt-1)
	sequenceAvailable := false
	for _, profileID := range requiredProfileIDs {
		if _, exists := candidates[profileID]; exists {
			sequenceAvailable = true
			break
		}
	}
	if !sequenceAvailable {
		return nil, fmt.Errorf(
			"%w: %s sequence has no resolved profile for quality attempt %d",
			errChapterQualityModelRoute, sequence, attempt,
		)
	}

	ordered := make([]map[string]interface{}, 0, len(orderedProfileIDs))
	seen := make(map[string]struct{}, len(orderedProfileIDs))
	for _, profileID := range orderedProfileIDs {
		if _, exists := seen[profileID]; exists {
			continue
		}
		candidate, exists := candidates[profileID]
		if !exists {
			continue
		}
		seen[profileID] = struct{}{}
		copy := cloneQualityRouteCandidate(candidate)
		ordered = append(ordered, copy)
	}
	primary := ordered[0]
	copyQualityRouteEnvelope(primary, config)
	primary["quality_route_sequence"] = sequence
	primary["quality_route_attempt"] = attempt
	primary["quality_route_attempt_scope"] = "full_cycle"
	if chapterQualityUsesAdvancedModelCycle(ctx) {
		primary["quality_route_attempt_scope"] = "advanced_cycle"
	}
	if len(ordered) > 1 {
		primary["fallback_configs"] = ordered[1:]
	} else {
		delete(primary, "fallback_configs")
	}
	return primary, nil
}

func cloneQualityRouteCandidate(candidate map[string]interface{}) map[string]interface{} {
	copy := cloneLLMConfig(candidate)
	delete(copy, "fallback_configs")
	// Quality sequences classify the explicitly configured model, not every
	// model a relay happens to advertise. Discovery and per-profile model
	// fallbacks could otherwise cross the creative/advanced capability boundary
	// without consuming a visible quality attempt.
	copy["auto_discover_models"] = false
	copy["fallback_models"] = []string{}
	return copy
}

func rotateQualityRouteProfileIDs(profileIDs []string, offset int) []string {
	if len(profileIDs) == 0 {
		return nil
	}
	if offset < 0 {
		offset = 0
	}
	offset %= len(profileIDs)
	result := make([]string, 0, len(profileIDs))
	result = append(result, profileIDs[offset:]...)
	result = append(result, profileIDs[:offset]...)
	return result
}

func qualityRouteCandidatesByProfile(
	config map[string]interface{},
) map[string]map[string]interface{} {
	result := make(map[string]map[string]interface{})
	add := func(candidate map[string]interface{}) {
		profileID, ok := candidate["profile_id"].(string)
		profileID = strings.TrimSpace(profileID)
		if !ok || profileID == "" {
			return
		}
		if _, exists := result[profileID]; !exists {
			result[profileID] = candidate
		}
	}
	add(config)
	for _, candidate := range qualityRouteConfigList(config["fallback_configs"]) {
		add(candidate)
	}
	return result
}

func copyQualityRouteEnvelope(target, source map[string]interface{}) {
	for _, key := range []string{
		"failover_policy",
		"session_id",
		"generation_task_policies",
		"generation_settings_revision",
		"structured_timeout_seconds",
	} {
		if value, exists := source[key]; exists {
			target[key] = value
		}
	}
}

func qualityRouteConfigList(value interface{}) []map[string]interface{} {
	switch typed := value.(type) {
	case []map[string]interface{}:
		return typed
	case []interface{}:
		result := make([]map[string]interface{}, 0, len(typed))
		for _, item := range typed {
			if config, ok := item.(map[string]interface{}); ok {
				result = append(result, config)
			}
		}
		return result
	default:
		return nil
	}
}

func qualityRouteStringList(value interface{}) []string {
	var source []string
	switch typed := value.(type) {
	case []string:
		source = typed
	case []interface{}:
		for _, item := range typed {
			if text, ok := item.(string); ok {
				source = append(source, text)
			}
		}
	}
	result := make([]string, 0, len(source))
	seen := make(map[string]struct{}, len(source))
	for _, item := range source {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if _, exists := seen[item]; exists {
			continue
		}
		seen[item] = struct{}{}
		result = append(result, item)
	}
	return result
}

func qualityRouteBool(value interface{}, fallback bool) bool {
	resolved, ok := value.(bool)
	if !ok {
		return fallback
	}
	return resolved
}

func qualityRouteBoundedInt(value interface{}, fallback, minimum, maximum int) int {
	resolved, ok := qualityRouteInt(value)
	if !ok {
		return fallback
	}
	if resolved < minimum {
		return minimum
	}
	if resolved > maximum {
		return maximum
	}
	return resolved
}

func qualityRouteInt(value interface{}) (int, bool) {
	switch typed := value.(type) {
	case int:
		return typed, true
	case int32:
		return int(typed), true
	case int64:
		return int(typed), true
	case float32:
		resolved := int(typed)
		return resolved, float32(resolved) == typed
	case float64:
		resolved := int(typed)
		return resolved, float64(resolved) == typed
	case json.Number:
		resolved, err := typed.Int64()
		return int(resolved), err == nil
	default:
		return 0, false
	}
}
