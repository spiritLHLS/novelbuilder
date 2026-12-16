package models

import (
	"encoding/json"
	"time"
)

const (
	DefaultProjectTargetWords  = 5_000_000
	DefaultProjectChapterWords = 3500
)

type Project struct {
	ID                       string    `json:"id" db:"id"`
	OwnerID                  string    `json:"owner_id,omitempty" db:"owner_id"`
	Title                    string    `json:"title" db:"title"`
	Genre                    string    `json:"genre" db:"genre"`
	Description              string    `json:"description" db:"description"`
	StyleDescription         string    `json:"style_description" db:"style_description"`
	Language                 string    `json:"language" db:"language"` // zh-CN | en-US | ja-JP
	TargetWords              int       `json:"target_words" db:"target_words"`
	ChapterWords             int       `json:"chapter_words" db:"chapter_words"`
	Status                   string    `json:"status" db:"status"`
	CreationMode             string    `json:"creation_mode" db:"creation_mode"`             // scratch | own_outline | prompt_only | reference_style | rewrite_original | continuation | same_world_new_story | same_style_new_world
	ProjectType              string    `json:"project_type" db:"project_type"`               // original | continuation
	ContinuationRefID        *string   `json:"continuation_ref_id" db:"continuation_ref_id"` // reference_materials.id
	ContinuationStartChapter int       `json:"continuation_start_chapter" db:"continuation_start_chapter"`
	CreatedAt                time.Time `json:"created_at" db:"created_at"`
	UpdatedAt                time.Time `json:"updated_at" db:"updated_at"`
}

type WorldBible struct {
	ID              string          `json:"id" db:"id"`
	ProjectID       string          `json:"project_id" db:"project_id"`
	Content         json.RawMessage `json:"content" db:"content"`
	MigrationSource *string         `json:"migration_source" db:"migration_source"`
	Version         int             `json:"version" db:"version"`
	CreatedAt       time.Time       `json:"created_at" db:"created_at"`
	UpdatedAt       time.Time       `json:"updated_at" db:"updated_at"`
}

type WorldBibleConstitution struct {
	ID               string          `json:"id" db:"id"`
	ProjectID        string          `json:"project_id" db:"project_id"`
	ImmutableRules   json.RawMessage `json:"immutable_rules" db:"immutable_rules"`
	MutableRules     json.RawMessage `json:"mutable_rules" db:"mutable_rules"`
	ForbiddenAnchors json.RawMessage `json:"forbidden_anchors" db:"forbidden_anchors"`
	Version          int             `json:"version" db:"version"`
	CreatedAt        time.Time       `json:"created_at" db:"created_at"`
	UpdatedAt        time.Time       `json:"updated_at" db:"updated_at"`
}

type Character struct {
	ID              string          `json:"id" db:"id"`
	ProjectID       string          `json:"project_id" db:"project_id"`
	Name            string          `json:"name" db:"name"`
	RoleType        string          `json:"role_type" db:"role_type"`
	Profile         json.RawMessage `json:"profile" db:"profile"`
	CurrentState    json.RawMessage `json:"current_state" db:"current_state"`
	VoiceCollection string          `json:"voice_collection" db:"voice_collection"`
	CreatedAt       time.Time       `json:"created_at" db:"created_at"`
	UpdatedAt       time.Time       `json:"updated_at" db:"updated_at"`
}

type Outline struct {
	ID            string          `json:"id" db:"id"`
	ProjectID     string          `json:"project_id" db:"project_id"`
	Level         string          `json:"level" db:"level"`
	ParentID      *string         `json:"parent_id" db:"parent_id"`
	OrderNum      int             `json:"order_num" db:"order_num"`
	Title         string          `json:"title" db:"title"`
	Content       json.RawMessage `json:"content" db:"content"`
	TensionTarget float64         `json:"tension_target" db:"tension_target"`
	CreatedAt     time.Time       `json:"created_at" db:"created_at"`
	UpdatedAt     time.Time       `json:"updated_at" db:"updated_at"`
}

type Foreshadowing struct {
	ID                    string    `json:"id" db:"id"`
	ProjectID             string    `json:"project_id" db:"project_id"`
	Content               string    `json:"content" db:"content"`
	EmbedChapterID        *string   `json:"embed_chapter_id" db:"embed_chapter_id"`
	ResolveChapterID      *string   `json:"resolve_chapter_id" db:"resolve_chapter_id"`
	EmbedMethod           string    `json:"embed_method" db:"embed_method"`
	ResolveMethod         string    `json:"resolve_method" db:"resolve_method"`
	PlannedEmbedChapter   int       `json:"planned_embed_chapter" db:"planned_embed_chapter"`
	PlannedResolveChapter int       `json:"planned_resolve_chapter" db:"planned_resolve_chapter"`
	Priority              int       `json:"priority" db:"priority"`
	Status                string    `json:"status" db:"status"`
	Tags                  []string  `json:"tags" db:"tags"`
	Origin                string    `json:"origin" db:"origin"`
	CrossVolume           bool      `json:"cross_volume" db:"cross_volume"`
	CreatedAt             time.Time `json:"created_at" db:"created_at"`
	UpdatedAt             time.Time `json:"updated_at" db:"updated_at"`
}

const (
	PlanSerial       = "serial"
	PlanSerialFinal  = "serial_final"
	MaxSerialVolumes = 100
)

type BookBlueprint struct {
	PlanMode       string          `json:"plan_mode,omitempty" db:"plan_mode"`
	ID             string          `json:"id" db:"id"`
	ProjectID      string          `json:"project_id" db:"project_id"`
	WorldBibleRef  *string         `json:"world_bible_ref" db:"world_bible_ref"`
	MasterOutline  json.RawMessage `json:"master_outline" db:"master_outline"`
	RelationGraph  json.RawMessage `json:"relation_graph" db:"relation_graph"`
	GlobalTimeline json.RawMessage `json:"global_timeline" db:"global_timeline"`
	Status         string          `json:"status" db:"status"`
	Version        int             `json:"version" db:"version"`
	ReviewComment  *string         `json:"review_comment" db:"review_comment"`
	ErrorMessage   *string         `json:"error_message" db:"error_message"`
	CreatedAt      time.Time       `json:"created_at" db:"created_at"`
	UpdatedAt      time.Time       `json:"updated_at" db:"updated_at"`
}

type Volume struct {
	ID                   string          `json:"id" db:"id"`
	ProjectID            string          `json:"project_id" db:"project_id"`
	VolumeNum            int             `json:"volume_num" db:"volume_num"`
	Title                string          `json:"title" db:"title"`
	BlueprintID          *string         `json:"blueprint_id" db:"blueprint_id"`
	Status               string          `json:"status" db:"status"`
	ChapterStart         int             `json:"chapter_start" db:"chapter_start"`
	ChapterEnd           int             `json:"chapter_end" db:"chapter_end"`
	ReviewComment        string          `json:"review_comment" db:"review_comment"`
	AICleanupStatus      string          `json:"ai_cleanup_status" db:"ai_cleanup_status"`
	AICleanupTaskID      *string         `json:"ai_cleanup_task_id,omitempty" db:"ai_cleanup_task_id"`
	AICleanupStats       json.RawMessage `json:"ai_cleanup_stats" db:"ai_cleanup_stats"`
	AICleanupCompletedAt *time.Time      `json:"ai_cleanup_completed_at,omitempty" db:"ai_cleanup_completed_at"`
	AICleanupReady       bool            `json:"ai_cleanup_ready" db:"-"`
	CreatedAt            time.Time       `json:"created_at" db:"created_at"`
	UpdatedAt            time.Time       `json:"updated_at" db:"updated_at"`
}

type Chapter struct {
	ID            string          `json:"id" db:"id"`
	ProjectID     string          `json:"project_id" db:"project_id"`
	VolumeID      *string         `json:"volume_id" db:"volume_id"`
	ChapterNum    int             `json:"chapter_num" db:"chapter_num"`
	Title         string          `json:"title" db:"title"`
	Content       string          `json:"content" db:"content"`
	WordCount     int             `json:"word_count" db:"word_count"`
	Summary       string          `json:"summary" db:"summary"`
	GenParams     json.RawMessage `json:"gen_params" db:"gen_params"`
	QualityReport json.RawMessage `json:"quality_report" db:"quality_report"`
	// The per-chapter evidence floor also lets clients distinguish historical
	// passing reports from reviews of the current canon.
	QualityReviewRevision int64           `json:"quality_review_revision" db:"quality_review_revision"`
	QualityReviewStale    bool            `json:"quality_review_stale" db:"-"`
	OriginalityScore      float64         `json:"originality_score" db:"originality_score"`
	GenreComplianceScore  float64         `json:"genre_compliance_score" db:"genre_compliance_score"`
	GenreViolations       json.RawMessage `json:"genre_violations" db:"genre_violations"`
	Status                string          `json:"status" db:"status"`
	Version               int             `json:"version" db:"version"`
	ReviewComment         string          `json:"review_comment" db:"review_comment"`
	PostProcessStatus     string          `json:"post_process_status" db:"post_process_status"`
	PostProcessStartedAt  *time.Time      `json:"post_process_started_at,omitempty" db:"post_process_started_at"`
	PostProcessedAt       *time.Time      `json:"post_processed_at,omitempty" db:"post_processed_at"`
	CreatedAt             time.Time       `json:"created_at" db:"created_at"`
	UpdatedAt             time.Time       `json:"updated_at" db:"updated_at"`
}

type ChapterSnapshot struct {
	ID               string          `json:"id"`
	ChapterID        string          `json:"chapter_id"`
	Version          int             `json:"version"`
	Title            string          `json:"title"`
	Content          string          `json:"content"`
	WordCount        int             `json:"word_count"`
	Summary          string          `json:"summary"`
	GenParams        json.RawMessage `json:"gen_params"`
	QualityReport    json.RawMessage `json:"quality_report"`
	OriginalityScore float64         `json:"originality_score"`
	Source           string          `json:"source"`
	Note             string          `json:"note"`
	CreatedAt        time.Time       `json:"created_at"`
}

type WorkflowRun struct {
	ID           string    `json:"id" db:"id"`
	ProjectID    string    `json:"project_id" db:"project_id"`
	StrictReview bool      `json:"strict_review" db:"strict_review"`
	CurrentStep  string    `json:"current_step" db:"current_step"`
	Status       string    `json:"status" db:"status"`
	CreatedAt    time.Time `json:"created_at" db:"created_at"`
	UpdatedAt    time.Time `json:"updated_at" db:"updated_at"`
}

type WorkflowStep struct {
	ID            string     `json:"id" db:"id"`
	RunID         string     `json:"run_id" db:"run_id"`
	StepKey       string     `json:"step_key" db:"step_key"`
	StepOrder     int        `json:"step_order" db:"step_order"`
	GateLevel     string     `json:"gate_level" db:"gate_level"`
	Status        string     `json:"status" db:"status"`
	OutputRef     *string    `json:"output_ref" db:"output_ref"`
	SnapshotRef   *string    `json:"snapshot_ref" db:"snapshot_ref"`
	ReviewComment string     `json:"review_comment" db:"review_comment"`
	Version       int        `json:"version" db:"version"`
	GeneratedAt   *time.Time `json:"generated_at" db:"generated_at"`
	ReviewedAt    *time.Time `json:"reviewed_at" db:"reviewed_at"`
	CreatedAt     time.Time  `json:"created_at" db:"created_at"`
}

type WorkflowReview struct {
	ID            string    `json:"id" db:"id"`
	StepID        string    `json:"step_id" db:"step_id"`
	Action        string    `json:"action" db:"action"`
	Operator      string    `json:"operator" db:"operator"`
	Reason        string    `json:"reason" db:"reason"`
	FromStepOrder int       `json:"from_step_order" db:"from_step_order"`
	ToStepOrder   int       `json:"to_step_order" db:"to_step_order"`
	CreatedAt     time.Time `json:"created_at" db:"created_at"`
}

type WorkflowSnapshot struct {
	ID             string          `json:"id" db:"id"`
	RunID          string          `json:"run_id" db:"run_id"`
	StepKey        string          `json:"step_key" db:"step_key"`
	Params         json.RawMessage `json:"params" db:"params"`
	ContextPayload json.RawMessage `json:"context_payload" db:"context_payload"`
	OutputPayload  json.RawMessage `json:"output_payload" db:"output_payload"`
	QualityPayload json.RawMessage `json:"quality_payload" db:"quality_payload"`
	CreatedAt      time.Time       `json:"created_at" db:"created_at"`
}

type VectorStoreEntry struct {
	ID         string          `json:"id" db:"id"`
	ProjectID  string          `json:"project_id" db:"project_id"`
	Collection string          `json:"collection" db:"collection"`
	Content    string          `json:"content" db:"content"`
	Metadata   json.RawMessage `json:"metadata" db:"metadata"`
	CreatedAt  time.Time       `json:"created_at" db:"created_at"`
}

// Request/Response types

type CreateProjectRequest struct {
	Title                    string  `json:"title" binding:"required"`
	Genre                    string  `json:"genre"`
	Description              string  `json:"description"`
	StyleDescription         string  `json:"style_description"`
	Language                 string  `json:"language"`
	TargetWords              int     `json:"target_words"`
	ChapterWords             int     `json:"chapter_words"`
	CreationMode             string  `json:"creation_mode"`
	ProjectType              string  `json:"project_type"`               // optional: "original" (default) | "continuation"
	ContinuationRefID        *string `json:"continuation_ref_id"`        // required when project_type="continuation"
	ContinuationStartChapter int     `json:"continuation_start_chapter"` // first AI-generated chapter number
}

type GenerateBlueprintRequest struct {
	Idea            string `json:"idea"`
	Genre           string `json:"genre"`
	VolumeCount     int    `json:"volume_count"`
	ChapterWordsMin int    `json:"chapter_words_min"`
	ChapterWordsMax int    `json:"chapter_words_max"`
}

type BlueprintGenerateTaskPayload struct {
	Request            GenerateBlueprintRequest   `json:"request"`
	BlueprintID        string                     `json:"blueprint_id"`
	RunID              string                     `json:"run_id"`
	GenerationSettings *ProjectGenerationSettings `json:"generation_settings,omitempty"`
}

type ChapterOutlineGenerateTaskPayload struct {
	VolumeNum      int  `json:"volume_num"`
	BatchSize      int  `json:"batch_size"`
	StartChapter   int  `json:"start_chapter"` // 0 continues from the first gap.
	ChainVolumes   bool `json:"chain_volumes"`
	PreserveSuffix bool `json:"preserve_suffix,omitempty"`
	// RepairExistingChapters explicitly authorizes replacing planning data for a
	// range whose prose already exists. It never deletes or rewrites chapter
	// bodies; prose repair remains a separate snapshotted chapter task.
	RepairExistingChapters bool `json:"repair_existing_chapters,omitempty"`
	// ResolvedStart/End pin one queue item to one immutable batch. Without
	// these checkpoints, a transport retry after a committed write can skip to
	// the next gap and accidentally spend the same task's retry budget there.
	ResolvedStartChapter int                        `json:"resolved_start_chapter,omitempty"`
	ResolvedEndChapter   int                        `json:"resolved_end_chapter,omitempty"`
	ResolvedAt           *time.Time                 `json:"resolved_at,omitempty"`
	BatchCommitted       bool                       `json:"batch_committed,omitempty"`
	GenerationSettings   *ProjectGenerationSettings `json:"generation_settings,omitempty"`
}

func (p *ChapterOutlineGenerateTaskPayload) ResetServerCheckpoint() {
	if p == nil {
		return
	}
	p.ResolvedStartChapter = 0
	p.ResolvedEndChapter = 0
	p.ResolvedAt = nil
	p.BatchCommitted = false
}

type UpdateBlueprintRequest struct {
	MasterOutline  string `json:"master_outline"`
	RelationGraph  string `json:"relation_graph"`
	GlobalTimeline string `json:"global_timeline"`
	Version        int    `json:"version" binding:"required,min=1"`
}

type ReviewRequest struct {
	ReviewComment string `json:"review_comment"`
	StrictReview  bool   `json:"strict_review"`
}

type RollbackRequest struct {
	TargetStepID string `json:"target_step_id" binding:"required,uuid"`
	Reason       string `json:"reason" binding:"required,max=5000"`
}

type ContinueGenerateRequest struct {
	IdempotencyKey string `json:"idempotency_key"`
}

type GenerateChapterRequest struct {
	ChapterNum      int     `json:"chapter_num"`
	NarrativeOrder  string  `json:"narrative_order"`
	POVCharacter    string  `json:"pov_character"`
	AllowPOVDrift   bool    `json:"allow_pov_drift"`
	TargetPace      string  `json:"target_pace"`
	EndHookType     string  `json:"end_hook_type"`
	EndHookStrength int     `json:"end_hook_strength"`
	TensionLevel    float64 `json:"tension_level"`
	// ChapterWordsMin/Max define the word-count range for this chapter (0 = derive from the project target).
	ChapterWordsMin int `json:"chapter_words_min"`
	ChapterWordsMax int `json:"chapter_words_max"`
	// ContextHint is an optional per-chapter creative direction injected into the user prompt.
	ContextHint string `json:"context_hint"`
	// ManuscriptConstraints carries exact, machine-verifiable boundaries for a
	// generation or regeneration. Semantic story requirements remain in the
	// outline and ContextHint; these fields cover constraints that must never be
	// left to a subjective reviewer.
	ManuscriptConstraints *ChapterManuscriptConstraints `json:"manuscript_constraints,omitempty"`
	// LLMConfig is populated internally by the handler via agent routing; not sent from the frontend.
	LLMConfig map[string]interface{} `json:"-"`
}

type ChapterManuscriptConstraints struct {
	ParagraphsMin               int      `json:"paragraphs_min,omitempty"`
	ParagraphsMax               int      `json:"paragraphs_max,omitempty"`
	RequiredFinalParagraph      string   `json:"required_final_paragraph,omitempty"`
	RequiredTerms               []string `json:"required_terms,omitempty"`
	ForbiddenTerms              []string `json:"forbidden_terms,omitempty"`
	RequiredFirstParagraphTerms []string `json:"required_first_paragraph_terms,omitempty"`
	ForbiddenDialogueSpeakers   []string `json:"forbidden_dialogue_speakers,omitempty"`
	RequiredPenultimateTerms    []string `json:"required_penultimate_terms,omitempty"`
	ForbiddenPenultimateTerms   []string `json:"forbidden_penultimate_terms,omitempty"`
	RequireMinimumLength        bool     `json:"require_minimum_length,omitempty"`
}

type ProjectStateRequest struct {
	Action string `json:"action" binding:"required"`
}

type ChapterGenerateTaskPayload struct {
	Request            GenerateChapterRequest     `json:"request"`
	GenerationSettings *ProjectGenerationSettings `json:"generation_settings,omitempty"`
}

// ChapterBatchGenerateTaskPayload represents one resumable, strictly ordered
// chapter range. NextChapter is checkpointed after every accepted chapter so a
// server restart resumes at the first unfinished chapter without parallelizing
// chapters that depend on one another's state.
type ChapterBatchGenerateTaskPayload struct {
	StartChapter int `json:"start_chapter"`
	EndChapter   int `json:"end_chapter"`
	NextChapter  int `json:"next_chapter"`
	// A retry after an exhausted quality cycle may consume the approved
	// checkpoint but may never start another rewrite of that chapter.
	RequireApprovedChapter int `json:"require_approved_chapter,omitempty"`
	// CompletionPriority preserves already generated prose and defers quality,
	// long-review, and volume-cleanup work until the manuscript is complete.
	CompletionPriority bool              `json:"completion_priority,omitempty"`
	OutlineHints       map[string]string `json:"outline_hints,omitempty"`
	// ContextHint is a batch-level direction merged with, rather than replacing,
	// each chapter's outline hint when a paused batch is resumed.
	ContextHint     string `json:"context_hint,omitempty"`
	ChapterWordsMin int    `json:"chapter_words_min,omitempty"`
	ChapterWordsMax int    `json:"chapter_words_max,omitempty"`
	TargetWords     int    `json:"target_words,omitempty"`
	CompletePlan    bool   `json:"complete_plan,omitempty"`
	// VolumeCleanup keeps the in-task volume-end sentence cleanup resumable.
	// Long-term review findings never feed an automatic whole-chapter rewrite.
	VolumeCleanup      *VolumeAICleanupTaskPayload `json:"volume_cleanup,omitempty"`
	GenerationSettings *ProjectGenerationSettings  `json:"generation_settings,omitempty"`
}

type ChapterRegenerateTaskPayload struct {
	ChapterID string                 `json:"chapter_id"`
	Request   GenerateChapterRequest `json:"request"`
	// BaseVersion pins the manuscript selected at enqueue, before the first
	// task-owned draft has been checkpointed.
	BaseVersion int `json:"base_version,omitempty"`
	// CompletedBookRepair switches an explicit regeneration into the finished
	// manuscript maintenance path. That path keeps downstream prose and
	// settled story state in place while it replaces one version under a
	// state-neutral repair contract; ordinary regeneration keeps its historical
	// suffix rollback semantics.
	CompletedBookRepair *CompletedBookRepairRequest `json:"completed_book_repair,omitempty"`
	// ReviewPendingVersion is the durable prose version produced by this task.
	// It does not assert that review started or finished: transport retries use
	// the version-fenced quality report to choose review versus rewrite.
	ReviewPendingVersion int `json:"review_pending_version,omitempty"`
	// CompletedBookRepairAttempt is checkpointed separately from the chapter
	// version so a worker restart cannot grant the repair a fresh writer cycle.
	CompletedBookRepairAttempt int                        `json:"completed_book_repair_attempt,omitempty"`
	GenerationSettings         *ProjectGenerationSettings `json:"generation_settings,omitempty"`
}

// RegenerationVersion returns the only draft this job may replace. Older
// payloads without a base version can still resume their own checkpoint.
func (p ChapterRegenerateTaskPayload) RegenerationVersion() int {
	if p.ReviewPendingVersion > 0 {
		return p.ReviewPendingVersion
	}
	return p.BaseVersion
}

// ChapterQualityCheckTaskPayload is the durable checkpoint for one
// model-backed quality review. The chapter identity is scoped by the queue
// project and the generation-settings snapshot is persisted with the task so
// a retry cannot silently use a different policy after an HTTP request has
// returned.
type ChapterQualityCheckTaskPayload struct {
	ChapterID          string                     `json:"chapter_id"`
	GenerationSettings *ProjectGenerationSettings `json:"generation_settings,omitempty"`
}

// CompletedBookRepairRequest is the bounded, state-neutral contract used for
// sparse repairs after a manuscript has already been completed. The caller
// supplies the independently adjudicated reason; the writer may only repair
// that issue and must preserve the chapter's established end state and the
// downstream chapter chain.
type CompletedBookRepairRequest struct {
	Source           string `json:"source"`
	Reason           string `json:"reason"`
	ExpectedAction   string `json:"expected_action"`
	PreserveEndState bool   `json:"preserve_end_state"`
}

type GenerateNextChapterTaskPayload struct {
	Request            GenerateChapterRequest     `json:"request"`
	ResolvedChapterNum int                        `json:"resolved_chapter_num,omitempty"`
	GenerationSettings *ProjectGenerationSettings `json:"generation_settings,omitempty"`
}

type UpdateChapterContentRequest struct {
	Title           string  `json:"title"`
	Content         string  `json:"content" binding:"required"`
	Version         int     `json:"version" binding:"required,min=1"`
	SummaryOverride *string `json:"summary_override,omitempty"`
}

type UploadReferenceRequest struct {
	Title  string `json:"title" binding:"required"`
	Author string `json:"author"`
	Genre  string `json:"genre"`
}

type MigrationConfigRequest struct {
	Config map[string]bool `json:"config" binding:"required"`
}

type RestoreChapterSnapshotRequest struct {
	SnapshotID string `json:"snapshot_id" binding:"required,uuid"`
	Version    int    `json:"version" binding:"required,min=1"`
}

// ============================================================
// Chapter Import
// ============================================================

type ChapterImport struct {
	ID                string          `json:"id"`
	ProjectID         string          `json:"project_id"`
	TaskID            *string         `json:"task_id,omitempty"`
	SourceText        string          `json:"source_text,omitempty"`
	SplitPattern      string          `json:"split_pattern"`
	FanficMode        *string         `json:"fanfic_mode"`
	Status            string          `json:"status"`
	TotalChapters     int             `json:"total_chapters"`
	ProcessedChapters int             `json:"processed_chapters"`
	ErrorMessage      string          `json:"error_message"`
	ReverseEngineered json.RawMessage `json:"reverse_engineered"`
	CreatedAt         time.Time       `json:"created_at"`
	UpdatedAt         time.Time       `json:"updated_at"`
}

type CreateImportRequest struct {
	SourceText   string  `json:"source_text"   binding:"required"`
	SplitPattern string  `json:"split_pattern"`
	FanficMode   *string `json:"fanfic_mode"`
	LLMProfileID string  `json:"llm_profile_id"`
}

type ProjectFull struct {
	Project
	FanficMode        *string `json:"fanfic_mode"`
	AutoWriteEnabled  bool    `json:"auto_write_enabled"`
	AutoWriteInterval int     `json:"auto_write_interval"`
}

type UpdateProjectFanficRequest struct {
	FanficMode       *string `json:"fanfic_mode"`
	FanficSourceText string  `json:"fanfic_source_text"`
}

type AutoWriteRequest struct {
	IntervalMinutes int    `json:"interval_minutes"`
	LLMProfileID    string `json:"llm_profile_id"`
}
