package models

import (
	"encoding/json"
	"strings"
	"time"
)

// ── LLM Profile Types ─────────────────────────────────────────────────────────

// LLMProfile represents a user-configured AI model profile stored in the database.
// API keys are stored encrypted at rest; the API response returns only HasAPIKey and MaskedAPIKey.
type LLMProfile struct {
	ID                 string    `json:"id"`
	Name               string    `json:"name"`
	Provider           string    `json:"provider"`
	BaseURL            string    `json:"base_url"`
	ModelName          string    `json:"model_name"`
	MaxTokens          int       `json:"max_tokens"`
	ContextWindow      int       `json:"context_window"`
	Temperature        float64   `json:"temperature"`
	TopP               *float64  `json:"top_p"`
	FrequencyPenalty   *float64  `json:"frequency_penalty"`
	PresencePenalty    *float64  `json:"presence_penalty"`
	Seed               *int      `json:"seed"`
	RPMLimit           int       `json:"rpm_limit"`
	TPMLimit           int       `json:"tpm_limit"`
	ThinkingMode       string    `json:"thinking_mode"`
	ThinkingBudget     int       `json:"thinking_budget"`
	ReasoningEffort    string    `json:"reasoning_effort"`
	AnthropicBeta      string    `json:"anthropic_beta"`
	OmitMaxTokens      bool      `json:"omit_max_tokens"`
	OmitTemperature    bool      `json:"omit_temperature"`
	APIStyle           string    `json:"api_style"`
	FailoverEnabled    bool      `json:"failover_enabled"`
	FailoverPriority   int       `json:"failover_priority"`
	AutoDiscoverModels bool      `json:"auto_discover_models"`
	FallbackModels     []string  `json:"fallback_models"`
	IsDefault          bool      `json:"is_default"`
	HasAPIKey          bool      `json:"has_api_key"`
	MaskedAPIKey       string    `json:"masked_api_key"`
	CreatedAt          time.Time `json:"created_at"`
	UpdatedAt          time.Time `json:"updated_at"`
}

// LLMProfileFull includes the raw API key, used internally only (never serialized in API responses).
type LLMProfileFull struct {
	LLMProfile
	APIKey string `json:"-"`
}

type CreateLLMProfileRequest struct {
	Name                    string   `json:"name" binding:"required"`
	Provider                string   `json:"provider" binding:"required"`
	BaseURL                 string   `json:"base_url" binding:"required"`
	APIKey                  string   `json:"api_key"`
	ModelName               string   `json:"model_name" binding:"required"`
	MaxTokens               int      `json:"max_tokens"`
	ContextWindow           int      `json:"context_window"`
	Temperature             *float64 `json:"temperature"`
	TopP                    *float64 `json:"top_p"`
	TopPEnabled             *bool    `json:"top_p_enabled"`
	FrequencyPenalty        *float64 `json:"frequency_penalty"`
	FrequencyPenaltyEnabled *bool    `json:"frequency_penalty_enabled"`
	PresencePenalty         *float64 `json:"presence_penalty"`
	PresencePenaltyEnabled  *bool    `json:"presence_penalty_enabled"`
	Seed                    *int     `json:"seed"`
	SeedEnabled             *bool    `json:"seed_enabled"`
	RPMLimit                int      `json:"rpm_limit"`
	TPMLimit                int      `json:"tpm_limit"`
	ThinkingMode            string   `json:"thinking_mode"`
	ThinkingBudget          int      `json:"thinking_budget"`
	ReasoningEffort         string   `json:"reasoning_effort"`
	AnthropicBeta           string   `json:"anthropic_beta"`
	OmitMaxTokens           bool     `json:"omit_max_tokens"`
	OmitTemperature         bool     `json:"omit_temperature"`
	APIStyle                string   `json:"api_style"`
	FailoverEnabled         *bool    `json:"failover_enabled"`
	FailoverPriority        int      `json:"failover_priority"`
	AutoDiscoverModels      *bool    `json:"auto_discover_models"`
	FallbackModels          []string `json:"fallback_models"`
	IsDefault               bool     `json:"is_default"`
}

type UpdateLLMProfileRequest struct {
	Name                    string    `json:"name"`
	Provider                string    `json:"provider"`
	BaseURL                 string    `json:"base_url"`
	APIKey                  string    `json:"api_key"`
	ModelName               string    `json:"model_name"`
	MaxTokens               *int      `json:"max_tokens"`
	ContextWindow           *int      `json:"context_window"`
	Temperature             *float64  `json:"temperature"`
	TopP                    *float64  `json:"top_p"`
	TopPEnabled             *bool     `json:"top_p_enabled"`
	FrequencyPenalty        *float64  `json:"frequency_penalty"`
	FrequencyPenaltyEnabled *bool     `json:"frequency_penalty_enabled"`
	PresencePenalty         *float64  `json:"presence_penalty"`
	PresencePenaltyEnabled  *bool     `json:"presence_penalty_enabled"`
	Seed                    *int      `json:"seed"`
	SeedEnabled             *bool     `json:"seed_enabled"`
	RPMLimit                *int      `json:"rpm_limit"`
	TPMLimit                *int      `json:"tpm_limit"`
	ThinkingMode            *string   `json:"thinking_mode"`
	ThinkingBudget          *int      `json:"thinking_budget"`
	ReasoningEffort         *string   `json:"reasoning_effort"`
	AnthropicBeta           *string   `json:"anthropic_beta"`
	OmitMaxTokens           *bool     `json:"omit_max_tokens"`
	OmitTemperature         *bool     `json:"omit_temperature"`
	APIStyle                string    `json:"api_style"`
	FailoverEnabled         *bool     `json:"failover_enabled"`
	FailoverPriority        *int      `json:"failover_priority"`
	AutoDiscoverModels      *bool     `json:"auto_discover_models"`
	FallbackModels          *[]string `json:"fallback_models"`
	IsDefault               *bool     `json:"is_default"`
}

const (
	DefaultLLMContextWindow    = 200_000
	DeepSeekV4ProContextWindow = 1_048_576
)

// DefaultContextWindowForModel supplies a conservative fallback when an API
// caller omits context_window. It deliberately only upgrades model families
// with a confirmed larger context contract; other OpenAI-compatible relays
// retain the generic default instead of receiving an unsupported claim.
func DefaultContextWindowForModel(modelName string) int {
	model := strings.ToLower(strings.TrimSpace(modelName))
	if strings.Contains(model, "deepseek-v4-pro") {
		return DeepSeekV4ProContextWindow
	}
	return DefaultLLMContextWindow
}

// IsLongReasoningModel identifies the model family whose relay transport and
// structured-output behavior need bounded streaming and reasoning fallbacks.
// Keep this capability predicate shared by gateway and service config paths so
// the default profile and explicitly routed profile cannot diverge.
func IsLongReasoningModel(modelName string) bool {
	model := strings.ToLower(strings.TrimSpace(modelName))
	return strings.Contains(model, "mimo-v2.5-pro") ||
		strings.Contains(model, "deepseek-v4-pro")
}

// IsAdvancedReasoningModel identifies model families suitable for the
// capability-escalation sequence. This is intentionally narrower than a
// general "frontier" label: an unknown relay model must not be advertised as
// an upgrade merely because its name contains a marketing suffix.
func IsAdvancedReasoningModel(modelName string) bool {
	model := strings.ToLower(strings.TrimSpace(modelName))
	if model == "" {
		return false
	}
	if IsLongReasoningModel(model) {
		return true
	}
	normalized := strings.NewReplacer("-", "", "_", "", ".", "", " ", "").Replace(model)
	for _, marker := range []string{
		"gpt5", "o1", "o3", "claudeopus", "gemini31pro",
		"kimik26thinking", "qwen36maxpreviewthinking",
		"grok4200309reasoning",
	} {
		if strings.Contains(normalized, strings.NewReplacer("-", "", "_", "", ".", "", " ", "").Replace(marker)) {
			return true
		}
	}
	return false
}

type LLMModelOption struct {
	ID                       string  `json:"id"`
	Name                     string  `json:"name"`
	Provider                 string  `json:"provider"`
	CreativeWritingScore     float64 `json:"creative_writing_score,omitempty"`
	NovelStoryScore          float64 `json:"novel_story_score,omitempty"`
	CreativeWritingSnapshot  string  `json:"creative_writing_snapshot,omitempty"`
	CreativeWritingSourceURL string  `json:"creative_writing_source_url,omitempty"`
}

type LLMProfileUsage struct {
	ProfileID       string `json:"profile_id"`
	ChapterCount    int    `json:"chapter_count"`
	InputTokens     int64  `json:"input_tokens"`
	OutputTokens    int64  `json:"output_tokens"`
	TotalTokens     int64  `json:"total_tokens"`
	EstimatedSource string `json:"estimated_source"`
}

// EffectiveReasoningEffort applies model-specific limits that are stricter
// than the shared OpenAI-compatible vocabulary.
func EffectiveReasoningEffort(modelName, requested string) string {
	effort := strings.ToLower(strings.TrimSpace(requested))
	if IsLongReasoningModel(modelName) &&
		(effort == "xhigh" || effort == "max") {
		return "high"
	}
	return effort
}

// ── RAG Types ─────────────────────────────────────────────────────────────────

// RAGCollectionStat is returned by GET /api/projects/:id/rag/status.
type RAGCollectionStat struct {
	Collection string `json:"collection"`
	Count      int    `json:"count"`
}

type RAGStatus struct {
	ProjectID   string              `json:"project_id"`
	Collections []RAGCollectionStat `json:"collections"`
	TotalChunks int                 `json:"total_chunks"`
}

// ── Reference Material Types ──────────────────────────────────────────────────

type ReferenceMaterial struct {
	ID              string          `json:"id" db:"id"`
	ProjectID       string          `json:"project_id" db:"project_id"`
	Title           string          `json:"title" db:"title"`
	Author          string          `json:"author" db:"author"`
	Genre           string          `json:"genre" db:"genre"`
	FilePath        string          `json:"file_path" db:"file_path"`
	SourceURL       string          `json:"source_url" db:"source_url"`
	StyleLayer      json.RawMessage `json:"style_layer" db:"style_layer"`
	NarrativeLayer  json.RawMessage `json:"narrative_layer" db:"narrative_layer"`
	AtmosphereLayer json.RawMessage `json:"atmosphere_layer" db:"atmosphere_layer"`
	MigrationConfig json.RawMessage `json:"migration_config" db:"migration_config"`
	StyleCollection string          `json:"style_collection" db:"style_collection"`
	SampleTexts     json.RawMessage `json:"sample_texts,omitempty" db:"sample_texts"`
	Status          string          `json:"status" db:"status"`
	// Download task tracking
	FetchStatus     string          `json:"fetch_status" db:"fetch_status"`
	FetchDone       int             `json:"fetch_done" db:"fetch_done"`
	FetchTotal      int             `json:"fetch_total" db:"fetch_total"`
	FetchError      string          `json:"fetch_error,omitempty" db:"fetch_error"`
	FetchSite       string          `json:"fetch_site,omitempty" db:"fetch_site"`
	FetchBookID     string          `json:"fetch_book_id,omitempty" db:"fetch_book_id"`
	FetchChapterIDs json.RawMessage `json:"fetch_chapter_ids,omitempty" db:"fetch_chapter_ids"`
	CreatedAt       time.Time       `json:"created_at" db:"created_at"`
}

// ReferenceChapter stores a single downloaded chapter of a reference book.
type ReferenceChapter struct {
	ID        string    `json:"id" db:"id"`
	RefID     string    `json:"ref_id" db:"ref_id"`
	ChapterNo int       `json:"chapter_no" db:"chapter_no"`
	ChapterID string    `json:"chapter_id" db:"chapter_id"`
	Title     string    `json:"title" db:"title"`
	Content   string    `json:"content,omitempty" db:"content"`
	WordCount int       `json:"word_count" db:"word_count"`
	IsDeleted bool      `json:"is_deleted" db:"is_deleted"`
	CreatedAt time.Time `json:"created_at" db:"created_at"`
}

// ReferenceExportBundle is the portable format for single/batch export.
type ReferenceExportBundle struct {
	Version    int                   `json:"version"`
	ExportedAt time.Time             `json:"exported_at"`
	References []ReferenceExportItem `json:"references"`
}

// ReferenceAnalysisExport captures the completed deep-analysis results for
// a reference book so they can be restored on import without re-running the
// full (expensive) LLM analysis.
type ReferenceAnalysisExport struct {
	ExtractedCharacters     json.RawMessage `json:"extracted_characters,omitempty"`
	ExtractedWorld          json.RawMessage `json:"extracted_world,omitempty"`
	ExtractedOutline        json.RawMessage `json:"extracted_outline,omitempty"`
	ExtractedGlossary       json.RawMessage `json:"extracted_glossary,omitempty"`
	ExtractedForeshadowings json.RawMessage `json:"extracted_foreshadowings,omitempty"`
}

type ReferenceExportItem struct {
	Material     ReferenceMaterial        `json:"material"`
	Chapters     []ReferenceChapter       `json:"chapters"`
	AnalysisData *ReferenceAnalysisExport `json:"analysis_data,omitempty"`
}

// ── Quality Analysis Types ────────────────────────────────────────────────────

type QualityReport struct {
	ReviewLayer    string `json:"review_layer,omitempty"`
	PolicyVersion  int    `json:"policy_version,omitempty"`
	ChapterVersion int    `json:"chapter_version,omitempty"`
	// QualityReviewRevision fences this short-term report to the project-wide
	// review inputs that were current when it was produced. ChapterVersion alone
	// cannot detect a later canon, rule, or reference-material mutation.
	QualityReviewRevision int64                     `json:"quality_review_revision,omitempty"`
	ReviewedAt            time.Time                 `json:"reviewed_at,omitempty"`
	EstimatedPerplexity   float64                   `json:"estimated_perplexity"`
	EstimatedBurstiness   float64                   `json:"estimated_burstiness"`
	AIScoreEstimate       float64                   `json:"ai_score_estimate"`
	AIProbability         float64                   `json:"ai_probability,omitempty"`
	OriginalityScore      float64                   `json:"originality_score"`
	SuspiciousSegments    []string                  `json:"suspicious_segments"`
	TechUsage             map[string]float64        `json:"tech_usage"`
	TensionCurve          []float64                 `json:"tension_curve"`
	RewardEventCount      int                       `json:"reward_event_count"`
	RewardEvents          []QualityRewardEvent      `json:"reward_events"`
	RewardDensity         float64                   `json:"reward_density"`
	HookStrength          float64                   `json:"hook_strength"`
	WorldConsistency      bool                      `json:"world_consistency"`
	CharConsistency       bool                      `json:"character_consistency"`
	TimeConsistency       bool                      `json:"timeline_consistency"`
	Scores                map[string]float64        `json:"scores,omitempty"`
	Thresholds            map[string]float64        `json:"thresholds,omitempty"`
	Burstiness            float64                   `json:"burstiness,omitempty"`
	OverallScore          float64                   `json:"overall_score"`
	Pass                  bool                      `json:"pass"`
	Issues                []QualityIssue            `json:"issues"`
	GenerationControl     *QualityGenerationControl `json:"generation_control,omitempty"`
	Reconciliations       []QualityReconciliation   `json:"reconciliations,omitempty"`
}

type QualityRewardEvent struct {
	Location   string `json:"location"`
	Event      string `json:"event"`
	Result     string `json:"result"`
	Cost       string `json:"cost"`
	EvidenceID string `json:"evidence_id,omitempty"`
	Evidence   string `json:"evidence"`
}

type QualityGenerationControl struct {
	AttemptCount      int      `json:"attempt_count"`
	MaxAttempts       int      `json:"max_attempts"`
	State             string   `json:"state"`
	Paused            bool     `json:"paused"`
	RecommendedAction string   `json:"recommended_action,omitempty"`
	LastIssues        []string `json:"last_issues,omitempty"`
}

// QualityReconciliation records a deterministic correction of a persisted
// model verdict. It does not consume another review or prose-rewrite attempt.
type QualityReconciliation struct {
	RuleVersion    int                     `json:"rule_version"`
	ChapterVersion int                     `json:"chapter_version"`
	ReconciledAt   time.Time               `json:"reconciled_at"`
	Recovered      []QualityRecoveredIssue `json:"recovered"`
}

type QualityRecoveredIssue struct {
	Location        string `json:"location"`
	Requirement     string `json:"requirement"`
	EvidenceID      string `json:"evidence_id"`
	Evidence        string `json:"evidence"`
	OriginalMessage string `json:"original_message"`
}

type QualityIssue struct {
	Reviewer   string `json:"reviewer,omitempty"`
	Type       string `json:"type"`
	Severity   string `json:"severity"`
	Location   string `json:"location"`
	Message    string `json:"message"`
	Suggestion string `json:"suggestion"`
}

type StyleLayer struct {
	AvgSentenceLength      float64            `json:"avg_sentence_length"`
	SentenceLengthStdDev   float64            `json:"sentence_length_std_dev"`
	ShortSentenceRatio     float64            `json:"short_sentence_ratio"`
	LongSentenceRatio      float64            `json:"long_sentence_ratio"`
	DashInnerMonologueRate float64            `json:"dash_inner_monologue_rate"`
	EllipsisRate           float64            `json:"ellipsis_rate"`
	HighFreqAdverbs        []string           `json:"high_freq_adverbs"`
	HighFreqVerbs          []string           `json:"high_freq_verbs"`
	RareWordRate           float64            `json:"rare_word_rate"`
	SensoryDistribution    map[string]float64 `json:"sensory_distribution"`
	DirectEmotionRate      float64            `json:"direct_emotion_rate"`
	BehaviorEmotionRate    float64            `json:"behavior_emotion_rate"`
	SensoryEmotionRate     float64            `json:"sensory_emotion_rate"`
	NLDescription          string             `json:"nl_description"`
}

type NarrativeStructureLayer struct {
	POVType              string   `json:"pov_type"`
	POVDriftFrequency    float64  `json:"pov_drift_frequency"`
	ChronologicalRatio   float64  `json:"chronological_ratio"`
	FlashbackFrequency   float64  `json:"flashback_frequency"`
	FlashbackReturnTypes []string `json:"flashback_return_types"`
	AvgParaPerChapter    float64  `json:"avg_para_per_chapter"`
	DialogueDensity      float64  `json:"dialogue_density"`
	DescriptionDensity   float64  `json:"description_density"`
	SidelongWritingRate  float64  `json:"sidelong_writing_rate"`
}

type AtmosphereLayer struct {
	TemporalSetting       string   `json:"temporal_setting"`
	TechnologicalLevel    string   `json:"technological_level"`
	SocialAtmosphere      string   `json:"social_atmosphere"`
	ToneDescriptions      []string `json:"tone_descriptions"`
	PowerSystemType       string   `json:"power_system_type"`
	PowerSystemRules      []string `json:"power_system_rules"`
	EnvironmentTone       string   `json:"environment_tone"`
	ConflictStyle         string   `json:"conflict_style"`
	SignatureVocabDomains []string `json:"signature_vocab_domains"`
}
