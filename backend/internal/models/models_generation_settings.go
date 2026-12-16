package models

// CurrentProjectGenerationSettingsSchema is the persisted JSON contract
// version. Revision is a per-project optimistic-lock counter and is not part of
// the schema version.
const CurrentProjectGenerationSettingsSchema = 1

type ProjectGenerationSettings struct {
	SchemaVersion int                               `json:"schema_version"`
	Revision      int64                             `json:"revision"`
	Quality       ProjectGenerationQualitySettings  `json:"quality"`
	Recovery      ProjectGenerationRecoverySettings `json:"recovery"`
	TaskPolicies  map[string]GenerationTaskPolicy   `json:"task_policies"`
}

type ProjectGenerationQualitySettings struct {
	ChapterFinalAttempts     int `json:"chapter_final_attempts"`
	ReviewerContractAttempts int `json:"reviewer_contract_attempts"`
	VolumeCleanupAttempts    int `json:"volume_cleanup_attempts"`
}

type ProjectGenerationRecoverySettings struct {
	SegmentContinuityAttempts int `json:"segment_continuity_attempts"`
	SegmentAdjustmentAttempts int `json:"segment_adjustment_attempts"`
	StateSettlementAttempts   int `json:"state_settlement_attempts"`
	ForeshadowingAttempts     int `json:"foreshadowing_attempts"`
	StructuredTimeoutSeconds  int `json:"structured_timeout_seconds"`
}

// GenerationTaskPolicy overrides one project task. MaxTokens=0 keeps the
// existing provider-native token behavior. ReasoningEffort="inherit" keeps
// the selected LLM profile's reasoning setting, while "auto" explicitly asks
// the provider to choose it. Positive limits and concrete reasoning values are
// sent explicitly.
type GenerationTaskPolicy struct {
	MaxTokens       int    `json:"max_tokens"`
	ReasoningEffort string `json:"reasoning_effort"`
}
