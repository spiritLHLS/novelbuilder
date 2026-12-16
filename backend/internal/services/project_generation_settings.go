package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/gateway"
	"github.com/novelbuilder/backend/internal/models"
)

const (
	minGenerationAttempts = 1
	maxGenerationAttempts = 10
	minTaskTokenBudget    = 256
	maxTaskTokenBudget    = 1_000_000
	minStructuredTimeout  = 30
	maxStructuredTimeout  = 1_800
)

var ErrProjectGenerationSettingsConflict = errors.New("project generation settings changed")

var projectGenerationTaskKeys = []string{
	"blueprint_generation",
	"blueprint_generation_repair",
	"blueprint_context_map",
	"blueprint_context_reduce",
	"blueprint_architecture_core",
	"blueprint_architecture_world",
	"blueprint_architecture_characters",
	"blueprint_architecture_timeline",
	"blueprint_architecture_foreshadowing",
	"blueprint_volume_batch_generation",
	"blueprint_volume_reduce",
	"blueprint_hierarchy_synthesis",
	"blueprint_hierarchy_validation",
	"chapter_outline_generation",
	"chapter_generation",
	"chapter_regeneration",
	"chapter_segment_generation",
	"chapter_segment_final",
	"chapter_segment_revision",
	"chapter_style_revision",
	"chapter_length_adjustment",
	"review_chain",
	"independent_evaluation",
	"long_term_review",
	"state_settlement",
	"foreshadowing_extraction",
	"foreshadowing_assignment",
	"summarization",
	"volume_ai_cleanup",
	"chapter_fingerprint_revision",
	"agent_review",
	"impact_analysis",
	"propagation_patch",
	"prompt_rule_optimize",
	"radar_scan",
	"reference_deep_analysis",
	"chapter_import_reverse_engineer",
}

type projectGenerationSettingsContextKey struct{}

// projectGenerationSettingsContextValue keeps a settings snapshot tied to the
// project it was read from. Contexts can cross handler and worker boundaries;
// storing only the settings used to let a later operation for another project
// inherit a previous project's retries, token budgets, and reasoning policy.
type projectGenerationSettingsContextValue struct {
	ProjectID string
	Settings  models.ProjectGenerationSettings
}

func DefaultProjectGenerationSettings() models.ProjectGenerationSettings {
	policies := make(map[string]models.GenerationTaskPolicy, len(projectGenerationTaskKeys))
	for _, task := range projectGenerationTaskKeys {
		policies[task] = models.GenerationTaskPolicy{
			MaxTokens: 0, ReasoningEffort: "inherit",
		}
	}
	// Token parameters remain provider-native by default. Reasoning inherits the
	// selected profile so the DeepSeek V4 default of high reaches creative and
	// review work. Sentence-level cleanup stays provider-native because these
	// small structured batches are compatible with relays that reject a
	// reasoning parameter; authors can still override either task explicitly.
	policies["volume_ai_cleanup"] = models.GenerationTaskPolicy{MaxTokens: 0, ReasoningEffort: "auto"}
	policies["chapter_fingerprint_revision"] = models.GenerationTaskPolicy{MaxTokens: 0, ReasoningEffort: "auto"}
	return models.ProjectGenerationSettings{
		SchemaVersion: models.CurrentProjectGenerationSettingsSchema,
		Quality: models.ProjectGenerationQualitySettings{
			ChapterFinalAttempts:     maxChapterQualityAttempts,
			ReviewerContractAttempts: qualityRoleReviewAttempts,
			VolumeCleanupAttempts:    volumeAICleanupModelAttempts,
		},
		Recovery: models.ProjectGenerationRecoverySettings{
			SegmentContinuityAttempts: mimoSegmentContinuityAttempts,
			SegmentAdjustmentAttempts: mimoSegmentAdjustmentAttempts,
			StateSettlementAttempts:   chapterStateSettlementMaxAttempts,
			ForeshadowingAttempts:     autoForeshadowingMaxAttempts,
			StructuredTimeoutSeconds:  int(chapterStructuredLLMAttemptTimeout / time.Second),
		},
		TaskPolicies: policies,
	}
}

func NormalizeProjectGenerationSettings(
	input models.ProjectGenerationSettings,
) (models.ProjectGenerationSettings, error) {
	defaults := DefaultProjectGenerationSettings()
	if input.SchemaVersion == 0 {
		input.SchemaVersion = defaults.SchemaVersion
	}
	if input.SchemaVersion != models.CurrentProjectGenerationSettingsSchema {
		return models.ProjectGenerationSettings{}, fmt.Errorf(
			"unsupported generation settings schema_version %d", input.SchemaVersion,
		)
	}
	if input.Quality.ChapterFinalAttempts == 0 {
		input.Quality.ChapterFinalAttempts = defaults.Quality.ChapterFinalAttempts
	}
	if input.Quality.ReviewerContractAttempts == 0 {
		input.Quality.ReviewerContractAttempts = defaults.Quality.ReviewerContractAttempts
	}
	if input.Quality.VolumeCleanupAttempts == 0 {
		input.Quality.VolumeCleanupAttempts = defaults.Quality.VolumeCleanupAttempts
	}
	if input.Recovery.SegmentContinuityAttempts == 0 {
		input.Recovery.SegmentContinuityAttempts = defaults.Recovery.SegmentContinuityAttempts
	}
	if input.Recovery.SegmentAdjustmentAttempts == 0 {
		input.Recovery.SegmentAdjustmentAttempts = defaults.Recovery.SegmentAdjustmentAttempts
	}
	if input.Recovery.StateSettlementAttempts == 0 {
		input.Recovery.StateSettlementAttempts = defaults.Recovery.StateSettlementAttempts
	}
	if input.Recovery.ForeshadowingAttempts == 0 {
		input.Recovery.ForeshadowingAttempts = defaults.Recovery.ForeshadowingAttempts
	}
	if input.Recovery.StructuredTimeoutSeconds == 0 {
		input.Recovery.StructuredTimeoutSeconds = defaults.Recovery.StructuredTimeoutSeconds
	}

	known := make(map[string]struct{}, len(defaults.TaskPolicies))
	for task := range defaults.TaskPolicies {
		known[task] = struct{}{}
	}
	for task := range input.TaskPolicies {
		if _, ok := known[task]; !ok {
			return models.ProjectGenerationSettings{}, fmt.Errorf("unsupported task policy %q", task)
		}
	}
	if input.TaskPolicies == nil {
		input.TaskPolicies = make(map[string]models.GenerationTaskPolicy, len(defaults.TaskPolicies))
	}
	for task, fallback := range defaults.TaskPolicies {
		policy, ok := input.TaskPolicies[task]
		if !ok {
			input.TaskPolicies[task] = fallback
			continue
		}
		policy.ReasoningEffort = strings.ToLower(strings.TrimSpace(policy.ReasoningEffort))
		if policy.ReasoningEffort == "" {
			policy.ReasoningEffort = "inherit"
		}
		input.TaskPolicies[task] = policy
	}
	if err := ValidateProjectGenerationSettings(input); err != nil {
		return models.ProjectGenerationSettings{}, err
	}
	return input, nil
}

func ValidateProjectGenerationSettings(settings models.ProjectGenerationSettings) error {
	if settings.SchemaVersion != models.CurrentProjectGenerationSettingsSchema {
		return fmt.Errorf("schema_version must be %d", models.CurrentProjectGenerationSettingsSchema)
	}
	for name, value := range map[string]int{
		"quality.chapter_final_attempts":       settings.Quality.ChapterFinalAttempts,
		"quality.reviewer_contract_attempts":   settings.Quality.ReviewerContractAttempts,
		"quality.volume_cleanup_attempts":      settings.Quality.VolumeCleanupAttempts,
		"recovery.segment_continuity_attempts": settings.Recovery.SegmentContinuityAttempts,
		"recovery.segment_adjustment_attempts": settings.Recovery.SegmentAdjustmentAttempts,
		"recovery.state_settlement_attempts":   settings.Recovery.StateSettlementAttempts,
		"recovery.foreshadowing_attempts":      settings.Recovery.ForeshadowingAttempts,
	} {
		if value < minGenerationAttempts || value > maxGenerationAttempts {
			return fmt.Errorf("%s must be between %d and %d", name, minGenerationAttempts, maxGenerationAttempts)
		}
	}
	if timeout := settings.Recovery.StructuredTimeoutSeconds; timeout < minStructuredTimeout || timeout > maxStructuredTimeout {
		return fmt.Errorf("recovery.structured_timeout_seconds must be between %d and %d", minStructuredTimeout, maxStructuredTimeout)
	}
	for task, policy := range settings.TaskPolicies {
		if policy.MaxTokens != 0 && (policy.MaxTokens < minTaskTokenBudget || policy.MaxTokens > maxTaskTokenBudget) {
			return fmt.Errorf("task_policies.%s.max_tokens must be 0 or between %d and %d", task, minTaskTokenBudget, maxTaskTokenBudget)
		}
		switch strings.ToLower(strings.TrimSpace(policy.ReasoningEffort)) {
		case "inherit", "auto", "none", "low", "medium", "high", "xhigh", "max":
		default:
			return fmt.Errorf("task_policies.%s.reasoning_effort is invalid", task)
		}
	}
	return nil
}

func LoadProjectGenerationSettings(
	ctx context.Context, db *database.DB, projectID string,
) (*models.ProjectGenerationSettings, error) {
	if db == nil || strings.TrimSpace(projectID) == "" {
		return nil, fmt.Errorf("database and project id are required")
	}
	var raw string
	var revision int64
	if err := db.QueryRow(ctx,
		`SELECT COALESCE(CAST(generation_settings AS TEXT),'{}'),
		        COALESCE(generation_settings_revision,0)
		 FROM projects WHERE id=$1`, projectID,
	).Scan(&raw, &revision); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return nil, ErrProjectNotFound
		}
		return nil, fmt.Errorf("load project generation settings: %w", err)
	}
	settings, err := decodeStoredProjectGenerationSettings(raw, revision)
	if err != nil {
		return nil, err
	}
	return &settings, nil
}

// decodeStoredProjectGenerationSettings is shared by normal reads and the
// short queue-resume transaction. Keeping the decoder in one place prevents a
// paused task from accepting a policy that a regular settings read would reject.
func decodeStoredProjectGenerationSettings(
	raw string, revision int64,
) (models.ProjectGenerationSettings, error) {
	settings := DefaultProjectGenerationSettings()
	if strings.TrimSpace(raw) != "" && strings.TrimSpace(raw) != "{}" {
		if err := json.Unmarshal([]byte(raw), &settings); err != nil {
			return models.ProjectGenerationSettings{}, fmt.Errorf("decode project generation settings: %w", err)
		}
	}
	settings.Revision = revision
	normalized, err := NormalizeProjectGenerationSettings(settings)
	if err != nil {
		return models.ProjectGenerationSettings{}, fmt.Errorf("normalize project generation settings: %w", err)
	}
	return normalized, nil
}

func SaveProjectGenerationSettings(
	ctx context.Context, db *database.DB, projectID string, input models.ProjectGenerationSettings,
) (*models.ProjectGenerationSettings, error) {
	if db == nil || strings.TrimSpace(projectID) == "" {
		return nil, fmt.Errorf("database and project id are required")
	}
	normalized, err := NormalizeProjectGenerationSettings(input)
	if err != nil {
		return nil, err
	}
	expectedRevision := normalized.Revision
	normalized.Revision = expectedRevision + 1
	raw, err := json.Marshal(normalized)
	if err != nil {
		return nil, fmt.Errorf("encode project generation settings: %w", err)
	}
	var storedRevision int64
	err = db.QueryRow(ctx,
		`UPDATE projects
		 SET generation_settings=$1,
		     generation_settings_revision=generation_settings_revision+1,
		     updated_at=NOW()
		 WHERE id=$2 AND generation_settings_revision=$3 AND status<>'deleting'
		 RETURNING generation_settings_revision`, raw, projectID, expectedRevision,
	).Scan(&storedRevision)
	if errors.Is(err, database.ErrNoRows) {
		var exists bool
		if existsErr := db.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM projects WHERE id=$1 AND status<>'deleting')`, projectID,
		).Scan(&exists); existsErr != nil {
			return nil, existsErr
		}
		if !exists {
			return nil, ErrProjectNotFound
		}
		return nil, ErrProjectGenerationSettingsConflict
	}
	if err != nil {
		return nil, fmt.Errorf("save project generation settings: %w", err)
	}
	normalized.Revision = storedRevision
	return &normalized, nil
}

func cloneProjectGenerationSettings(settings models.ProjectGenerationSettings) models.ProjectGenerationSettings {
	copy := settings
	if settings.TaskPolicies != nil {
		copy.TaskPolicies = make(map[string]models.GenerationTaskPolicy, len(settings.TaskPolicies))
		for task, policy := range settings.TaskPolicies {
			copy.TaskPolicies[task] = policy
		}
	}
	return copy
}

// WithProjectGenerationSettings attaches an explicit unbound override. It is
// useful for narrowly scoped callers and tests, but EnsureProjectGenerationSettings
// will never treat it as a cached database snapshot for an arbitrary project.
func WithProjectGenerationSettings(
	ctx context.Context, settings models.ProjectGenerationSettings,
) context.Context {
	return withProjectGenerationSettingsForProject(ctx, "", settings)
}

// WithProjectGenerationSettingsForProject attaches a frozen project-owned
// settings snapshot. Production code should use this form whenever a project
// identity is available.
func WithProjectGenerationSettingsForProject(
	ctx context.Context, projectID string, settings models.ProjectGenerationSettings,
) context.Context {
	return withProjectGenerationSettingsForProject(ctx, projectID, settings)
}

func withProjectGenerationSettingsForProject(
	ctx context.Context, projectID string, settings models.ProjectGenerationSettings,
) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	settings = cloneProjectGenerationSettings(settings)
	ctx = context.WithValue(ctx, projectGenerationSettingsContextKey{}, projectGenerationSettingsContextValue{
		ProjectID: strings.TrimSpace(projectID),
		Settings:  settings,
	})
	policies := make(map[string]gateway.TaskRuntimePolicy, len(settings.TaskPolicies))
	for task, policy := range settings.TaskPolicies {
		policies[task] = gateway.TaskRuntimePolicy{
			MaxTokens: policy.MaxTokens, ReasoningEffort: policy.ReasoningEffort,
		}
	}
	return gateway.WithTaskRuntimePolicies(ctx, policies)
}

// LLMConfigWithProjectGenerationSettings copies the in-memory profile runtime
// config for a trusted sidecar call and adds non-secret task policy data. The
// copy can include the provider credential required for that live call, so it
// must never be serialized into a task payload or durable workflow artifact.
func LLMConfigWithProjectGenerationSettings(
	config map[string]interface{}, settings models.ProjectGenerationSettings,
) map[string]interface{} {
	out := make(map[string]interface{}, len(config)+3)
	for key, value := range config {
		out[key] = value
	}
	policies := make(map[string]models.GenerationTaskPolicy, len(settings.TaskPolicies))
	for task, policy := range settings.TaskPolicies {
		policies[task] = policy
	}
	out["generation_task_policies"] = policies
	out["generation_settings_revision"] = settings.Revision
	// Keep the structured-call deadline distinct from the provider profile.
	// The sidecar applies it only to its bounded JSON/analysis task classes,
	// never to long-form prose generation.
	out["structured_timeout_seconds"] = settings.Recovery.StructuredTimeoutSeconds
	return out
}

func ProjectGenerationSettingsFromContext(ctx context.Context) models.ProjectGenerationSettings {
	if ctx != nil {
		if value, ok := ctx.Value(projectGenerationSettingsContextKey{}).(projectGenerationSettingsContextValue); ok {
			return cloneProjectGenerationSettings(value.Settings)
		}
		// Keep legacy in-process callers functional while avoiding a panic if a
		// context was populated before project ownership was introduced.
		if settings, ok := ctx.Value(projectGenerationSettingsContextKey{}).(models.ProjectGenerationSettings); ok {
			return cloneProjectGenerationSettings(settings)
		}
	}
	return DefaultProjectGenerationSettings()
}

func EnsureProjectGenerationSettings(
	ctx context.Context, db *database.DB, projectID string,
) (context.Context, models.ProjectGenerationSettings, error) {
	if ctx != nil {
		if value, ok := ctx.Value(projectGenerationSettingsContextKey{}).(projectGenerationSettingsContextValue); ok &&
			value.ProjectID != "" && value.ProjectID == strings.TrimSpace(projectID) {
			return ctx, cloneProjectGenerationSettings(value.Settings), nil
		}
	}
	settings, err := LoadProjectGenerationSettings(ctx, db, projectID)
	if err != nil {
		return ctx, models.ProjectGenerationSettings{}, err
	}
	return WithProjectGenerationSettingsForProject(ctx, projectID, *settings), *settings, nil
}

func ResolveProjectGenerationSettingsSnapshot(
	ctx context.Context,
	db *database.DB,
	projectID string,
	snapshot *models.ProjectGenerationSettings,
) (context.Context, *models.ProjectGenerationSettings, bool, error) {
	if snapshot != nil {
		normalized, err := NormalizeProjectGenerationSettings(*snapshot)
		if err != nil {
			return ctx, nil, false, err
		}
		return WithProjectGenerationSettingsForProject(ctx, projectID, normalized), &normalized, false, nil
	}
	settings, err := LoadProjectGenerationSettings(ctx, db, projectID)
	if err != nil {
		return ctx, nil, false, err
	}
	return WithProjectGenerationSettingsForProject(ctx, projectID, *settings), settings, true, nil
}

func structuredLLMAttemptTimeout(ctx context.Context) time.Duration {
	seconds := ProjectGenerationSettingsFromContext(ctx).Recovery.StructuredTimeoutSeconds
	return time.Duration(seconds) * time.Second
}
