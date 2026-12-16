package database

import (
	"time"
)

type ProjectSchema struct {
	ID                         string  `gorm:"type:uuid;primaryKey"`
	OwnerID                    *string `gorm:"type:uuid;index"`
	Title                      string  `gorm:"type:varchar(300);not null"`
	Genre                      string  `gorm:"type:varchar(50)"`
	Description                string  `gorm:"type:text"`
	StyleDescription           string  `gorm:"type:text"`
	Language                   string  `gorm:"type:varchar(20);not null;default:zh-CN"`
	TargetWords                int     `gorm:"not null;default:5000000"`
	ChapterWords               int     `gorm:"not null;default:3500"`
	Status                     string  `gorm:"type:varchar(20);default:active"`
	CreationMode               string  `gorm:"type:varchar(40);not null;default:prompt_only;index"`
	ProjectType                string  `gorm:"type:varchar(20);not null;default:original"`
	ContinuationRefID          *string `gorm:"type:uuid"`
	ContinuationStartChapter   int     `gorm:"not null;default:1"`
	FanficMode                 *string `gorm:"type:varchar(20)"`
	FanficSourceText           string  `gorm:"type:text"`
	AutoWriteEnabled           bool    `gorm:"not null;default:false"`
	AutoWriteInterval          int     `gorm:"not null;default:60"`
	NarrativeReviewRevision    int64   `gorm:"not null;default:0"`
	QualityReviewRevision      int64   `gorm:"not null;default:0"`
	DerivedReviewRevision      int64   `gorm:"not null;default:0"`
	GenerationSettings         JSONB   `gorm:"type:jsonb;not null;default:'{}'"`
	GenerationSettingsRevision int64   `gorm:"not null;default:0"`
	// RAGIndexRevision selects the complete vector snapshot visible to readers.
	// Source-level revisions remain independent and are used by targeted cleanup.
	RAGIndexRevision string `gorm:"type:varchar(128);not null;default:initial"`
	// RAGSourceRevision fences staged rebuild publication. Any committed source
	// mutation advances it, so a rebuild assembled from an older read snapshot
	// cannot become the active index.
	RAGSourceRevision int64 `gorm:"not null;default:0"`
	// LifecycleRevision fences asynchronous queue controls. Every explicit
	// project state action advances it so an older pause/resume/cancel request
	// cannot complete after a newer lifecycle action has taken ownership.
	LifecycleRevision int64 `gorm:"not null;default:0"`
	CreatedAt         *time.Time
	UpdatedAt         *time.Time
}

func (ProjectSchema) TableName() string { return "projects" }

type UserSchema struct {
	ID           string `gorm:"type:uuid;primaryKey"`
	Username     string `gorm:"type:varchar(120);not null;uniqueIndex"`
	PasswordHash string `gorm:"type:text;not null"`
	DisplayName  string `gorm:"type:varchar(120);not null;default:''"`
	Role         string `gorm:"type:varchar(20);not null;default:user;index"`
	Status       string `gorm:"type:varchar(20);not null;default:active;index"`
	ModelPolicy  JSONB  `gorm:"type:jsonb;not null;default:'{}'"`
	// Security changes invalidate sessions in both Redis and memory, including
	// tokens that are not used until after a disabled account is re-enabled.
	SessionVersion int64 `gorm:"not null;default:1"`
	CreatedAt      *time.Time
	UpdatedAt      *time.Time
}

func (UserSchema) TableName() string { return "users" }

type ReferenceMaterialSchema struct {
	ID                string  `gorm:"type:uuid;primaryKey"`
	ProjectID         *string `gorm:"type:uuid;index"`
	Title             string  `gorm:"type:varchar(500)"`
	Author            string  `gorm:"type:varchar(500)"`
	Genre             string  `gorm:"type:varchar(200)"`
	FilePath          string  `gorm:"type:varchar(500)"`
	SourceURL         string  `gorm:"type:varchar(4096)"`
	FetchStatus       string  `gorm:"type:varchar(20);default:none"`
	FetchDone         int     `gorm:"default:0"`
	FetchTotal        int     `gorm:"default:0"`
	FetchError        string  `gorm:"type:text"`
	FetchSite         string  `gorm:"type:varchar(100)"`
	FetchBookID       string  `gorm:"type:varchar(500)"`
	FetchChapterIDs   JSONB   `gorm:"type:jsonb;default:'[]'"`
	FetchTaskID       *string `gorm:"type:uuid;index"`
	StyleLayer        JSONB   `gorm:"type:jsonb"`
	NarrativeLayer    JSONB   `gorm:"type:jsonb"`
	AtmosphereLayer   JSONB   `gorm:"type:jsonb"`
	MigrationConfig   JSONB   `gorm:"type:jsonb"`
	StyleCollection   string  `gorm:"type:varchar(500)"`
	VectorFingerprint string  `gorm:"type:vector(1024)"`
	SampleTexts       JSONB   `gorm:"type:jsonb"`
	// ContentRevision identifies the exact canonical text/sample generation.
	// Application write paths always replace the sentinel with a unique value;
	// readers reject the sentinel so incomplete or out-of-band rows cannot make
	// stale vectors visible.
	ContentRevision        string     `gorm:"type:varchar(128);not null;default:unversioned"`
	Status                 string     `gorm:"type:varchar(20);default:processing"`
	AnalysisJobID          *string    `gorm:"type:uuid"`
	AnalysisTaskID         *string    `gorm:"type:uuid;index"`
	AnalysisResetToken     *string    `gorm:"type:uuid;index"`
	AnalysisResetStartedAt *time.Time `gorm:"index"`
	// Content cleanup is distinct from a normal analysis reset. It remains a
	// hard canonical-read fence until all reference-derived rows are cleared.
	ContentCleanupToken     *string    `gorm:"type:uuid;index"`
	ContentCleanupStartedAt *time.Time `gorm:"index"`
	// Bundle imports use a separate lease from deep-analysis imports.  The
	// reference remains invisible to generation until this token is cleared.
	// ImportPreviousFilePath preserves the prior managed source during a
	// replacement import so an interrupted process can restore it after restart.
	ImportPreviousFilePath string `gorm:"type:varchar(500);not null;default:''"`
	// ImportReplacing survives process restarts so recovery can distinguish a
	// partially staged new book from a replacement whose old derived canon must
	// be cleared before project generation is allowed to resume.
	ImportReplacing bool       `gorm:"not null;default:false;index"`
	ImportToken     *string    `gorm:"type:uuid;index"`
	ImportStartedAt *time.Time `gorm:"index"`
	CreatedAt       *time.Time
}

func (ReferenceMaterialSchema) TableName() string { return "reference_materials" }

type WorldBibleSchema struct {
	ID               string  `gorm:"type:uuid;primaryKey"`
	ProjectID        *string `gorm:"type:uuid;uniqueIndex"`
	Content          JSONB   `gorm:"type:jsonb;not null;default:'{}'"`
	MigrationSource  *string `gorm:"type:uuid"`
	ReferenceSources JSONB   `gorm:"type:jsonb;not null;default:'{}'"`
	Version          int     `gorm:"default:1"`
	CreatedAt        *time.Time
	UpdatedAt        *time.Time
}

func (WorldBibleSchema) TableName() string { return "world_bibles" }

type WorldBibleConstitutionSchema struct {
	ID               string  `gorm:"type:uuid;primaryKey"`
	ProjectID        *string `gorm:"type:uuid;uniqueIndex"`
	ImmutableRules   JSONB   `gorm:"type:jsonb;not null;default:'[]'"`
	MutableRules     JSONB   `gorm:"type:jsonb;not null;default:'[]'"`
	ForbiddenAnchors JSONB   `gorm:"type:jsonb;not null;default:'[]'"`
	ReferenceSources JSONB   `gorm:"type:jsonb;not null;default:'{}'"`
	Version          int     `gorm:"default:1"`
	CreatedAt        *time.Time
	UpdatedAt        *time.Time
}

func (WorldBibleConstitutionSchema) TableName() string { return "world_bible_constitutions" }

type CharacterSchema struct {
	ID              string     `gorm:"type:uuid;primaryKey"`
	ProjectID       *string    `gorm:"type:uuid;uniqueIndex:uq_characters_project_name;index"`
	Name            string     `gorm:"type:varchar(100);not null;uniqueIndex:uq_characters_project_name"`
	RoleType        string     `gorm:"type:varchar(30);default:supporting"`
	Profile         JSONB      `gorm:"type:jsonb;not null;default:'{}'"`
	CurrentState    JSONB      `gorm:"type:jsonb;default:'{}'"`
	VoiceCollection string     `gorm:"type:text"`
	CreatedAt       *time.Time `gorm:"not null;default:CURRENT_TIMESTAMP"`
	UpdatedAt       *time.Time `gorm:"not null;default:CURRENT_TIMESTAMP"`
}

func (CharacterSchema) TableName() string { return "characters" }

type OutlineSchema struct {
	ID            string     `gorm:"type:uuid;primaryKey"`
	ProjectID     *string    `gorm:"type:uuid;not null;index:idx_outlines_project_level_parent_order"`
	Level         string     `gorm:"type:varchar(20);not null;index:idx_outlines_project_level_parent_order"`
	ParentID      *string    `gorm:"type:uuid;index:idx_outlines_project_level_parent_order"`
	OrderNum      int        `gorm:"not null;default:0;index:idx_outlines_project_level_parent_order"`
	SourceRefID   *string    `gorm:"type:uuid;index"`
	Title         string     `gorm:"type:varchar(300)"`
	Content       JSONB      `gorm:"type:jsonb;not null;default:'{}'"`
	TensionTarget float64    `gorm:"default:5"`
	CreatedAt     *time.Time `gorm:"not null;default:CURRENT_TIMESTAMP"`
	UpdatedAt     *time.Time `gorm:"not null;default:CURRENT_TIMESTAMP"`
}

func (OutlineSchema) TableName() string { return "outlines" }

type ForeshadowingSchema struct {
	ID                    string     `gorm:"type:uuid;primaryKey"`
	ProjectID             *string    `gorm:"type:uuid;index;uniqueIndex:uq_foreshadowing_content"`
	Content               string     `gorm:"type:text;not null;uniqueIndex:uq_foreshadowing_content"`
	EmbedChapterID        *string    `gorm:"type:uuid"`
	ResolveChapterID      *string    `gorm:"type:uuid"`
	EmbedMethod           string     `gorm:"type:varchar(100)"`
	ResolveMethod         string     `gorm:"type:varchar(100)"`
	PlannedEmbedChapter   int        `gorm:"default:0"`
	PlannedResolveChapter int        `gorm:"default:0"`
	Priority              int16      `gorm:"default:3"`
	Status                string     `gorm:"type:varchar(20);default:planned"`
	Tags                  TextArray  `gorm:"type:text[]"`
	Origin                string     `gorm:"type:varchar(30);not null;default:manual"`
	CrossVolume           bool       `gorm:"not null;default:false"`
	CreatedAt             *time.Time `gorm:"not null;default:CURRENT_TIMESTAMP"`
	UpdatedAt             *time.Time `gorm:"not null;default:CURRENT_TIMESTAMP"`
}

func (ForeshadowingSchema) TableName() string { return "foreshadowings" }

// Workshop drafts and alternatives are intentionally separate from canon.
// They are never part of a blueprint export or a writer's context.
type BlueprintWorkshopSchema struct {
	ProjectID string `gorm:"type:uuid;primaryKey"`
	Revision  int64  `gorm:"not null;default:0"`
	State     JSONB  `gorm:"type:jsonb;not null;default:'{}'"`
	UpdatedAt *time.Time
}

func (BlueprintWorkshopSchema) TableName() string { return "blueprint_workshops" }

type BookBlueprintSchema struct {
	PlanMode       string  `gorm:"type:varchar(20);not null;default:''"`
	ID             string  `gorm:"type:uuid;primaryKey"`
	ProjectID      *string `gorm:"type:uuid;uniqueIndex"`
	WorldBibleRef  *string `gorm:"type:uuid"`
	MasterOutline  JSONB   `gorm:"type:jsonb;not null;default:'{}'"`
	RelationGraph  JSONB   `gorm:"type:jsonb;not null;default:'{}'"`
	GlobalTimeline JSONB   `gorm:"type:jsonb;not null;default:'[]'"`
	Status         string  `gorm:"type:varchar(20);default:draft"`
	Version        int     `gorm:"default:1"`
	ReviewComment  string  `gorm:"type:text"`
	ErrorMessage   string  `gorm:"type:text"`
	CreatedAt      *time.Time
	UpdatedAt      *time.Time
}

func (BookBlueprintSchema) TableName() string { return "book_blueprints" }

// Blueprint import rows are staged outside the canonical project transaction.
// The final publication uses INSERT ... SELECT, keeping a large portable bundle
// invisible until its complete replacement can be committed atomically.
type BlueprintImportCharacterStageSchema struct {
	StageToken      string     `gorm:"type:uuid;primaryKey"`
	Ordinal         int        `gorm:"primaryKey"`
	ProjectID       string     `gorm:"type:uuid;not null;index"`
	CharacterID     string     `gorm:"type:uuid;not null"`
	Name            string     `gorm:"type:varchar(100);not null"`
	RoleType        string     `gorm:"type:varchar(30);not null"`
	Profile         JSONB      `gorm:"type:jsonb;not null"`
	CurrentState    JSONB      `gorm:"type:jsonb;not null"`
	VoiceCollection string     `gorm:"type:text"`
	CreatedAt       *time.Time `gorm:"not null;default:CURRENT_TIMESTAMP;index"`
}

func (BlueprintImportCharacterStageSchema) TableName() string {
	return "blueprint_import_character_staging"
}

type BlueprintImportVolumeStageSchema struct {
	StageToken   string     `gorm:"type:uuid;primaryKey"`
	Ordinal      int        `gorm:"primaryKey"`
	ProjectID    string     `gorm:"type:uuid;not null;index"`
	VolumeID     string     `gorm:"type:uuid;not null"`
	VolumeNum    int        `gorm:"not null"`
	Title        string     `gorm:"type:varchar(200);not null"`
	ChapterStart int        `gorm:"not null"`
	ChapterEnd   int        `gorm:"not null"`
	CreatedAt    *time.Time `gorm:"not null;default:CURRENT_TIMESTAMP;index"`
}

func (BlueprintImportVolumeStageSchema) TableName() string {
	return "blueprint_import_volume_staging"
}

type BlueprintImportOutlineStageSchema struct {
	StageToken    string     `gorm:"type:uuid;primaryKey"`
	Ordinal       int        `gorm:"primaryKey"`
	ProjectID     string     `gorm:"type:uuid;not null;index"`
	OutlineID     string     `gorm:"type:uuid;not null"`
	OrderNum      int        `gorm:"not null"`
	Title         string     `gorm:"type:varchar(300);not null"`
	Content       JSONB      `gorm:"type:jsonb;not null"`
	TensionTarget float64    `gorm:"not null;default:5"`
	CreatedAt     *time.Time `gorm:"not null;default:CURRENT_TIMESTAMP;index"`
}

func (BlueprintImportOutlineStageSchema) TableName() string {
	return "blueprint_import_outline_staging"
}

type BlueprintImportForeshadowingStageSchema struct {
	StageToken            string     `gorm:"type:uuid;primaryKey"`
	Ordinal               int        `gorm:"primaryKey"`
	ProjectID             string     `gorm:"type:uuid;not null;index"`
	ForeshadowingID       string     `gorm:"type:uuid;not null"`
	Content               string     `gorm:"type:text;not null"`
	EmbedMethod           string     `gorm:"type:varchar(100)"`
	ResolveMethod         string     `gorm:"type:varchar(100)"`
	PlannedEmbedChapter   int        `gorm:"not null;default:0"`
	PlannedResolveChapter int        `gorm:"not null;default:0"`
	Priority              int16      `gorm:"not null;default:3"`
	Tags                  TextArray  `gorm:"type:text[]"`
	Origin                string     `gorm:"type:varchar(30);not null;default:manual"`
	CrossVolume           bool       `gorm:"not null;default:false"`
	CreatedAt             *time.Time `gorm:"not null;default:CURRENT_TIMESTAMP;index"`
}

func (BlueprintImportForeshadowingStageSchema) TableName() string {
	return "blueprint_import_foreshadowing_staging"
}

// BlueprintGenerationCheckpointSchema stores the durable map/reduce state for
// long-form blueprint generation.  A single checkpoint is kept per blueprint
// so a task retry can continue after the last successful context chunk or
// volume batch instead of paying for (and potentially drifting from) all
// earlier high-reasoning calls again.
type BlueprintGenerationCheckpointSchema struct {
	ID          string `gorm:"type:uuid;primaryKey"`
	BlueprintID string `gorm:"type:uuid;not null;uniqueIndex"`
	ProjectID   string `gorm:"type:uuid;not null;index"`
	RunID       string `gorm:"type:uuid;not null;index"`
	InputHash   string `gorm:"type:varchar(64);not null;index"`
	Phase       string `gorm:"type:text;not null;default:pending"`
	Checkpoint  JSONB  `gorm:"type:jsonb;not null;default:'{}'"`
	CreatedAt   *time.Time
	UpdatedAt   *time.Time
}

func (BlueprintGenerationCheckpointSchema) TableName() string {
	return "blueprint_generation_checkpoints"
}

type VolumeSchema struct {
	ID                   string  `gorm:"type:uuid;primaryKey"`
	ProjectID            *string `gorm:"type:uuid;uniqueIndex:uq_volumes_project_volume;index"`
	VolumeNum            int     `gorm:"not null;uniqueIndex:uq_volumes_project_volume"`
	Title                string  `gorm:"type:varchar(200)"`
	BlueprintID          *string `gorm:"type:uuid"`
	Status               string  `gorm:"type:varchar(20);default:draft"`
	ChapterStart         int
	ChapterEnd           int
	ReviewComment        string  `gorm:"type:text"`
	AICleanupStatus      string  `gorm:"type:varchar(20);not null;default:pending;index"`
	AICleanupTaskID      *string `gorm:"type:uuid;index"`
	AICleanupStats       JSONB   `gorm:"type:jsonb;not null;default:'{}'"`
	AICleanupCompletedAt *time.Time
	CreatedAt            *time.Time
	UpdatedAt            *time.Time
}

func (VolumeSchema) TableName() string { return "volumes" }

type ChapterSchema struct {
	ID                   string  `gorm:"type:uuid;primaryKey"`
	ProjectID            *string `gorm:"type:uuid;uniqueIndex:uq_chapters_project_chapter;index"`
	VolumeID             *string `gorm:"type:uuid"`
	ChapterNum           int     `gorm:"not null;uniqueIndex:uq_chapters_project_chapter"`
	Title                string  `gorm:"type:varchar(200)"`
	Content              string  `gorm:"type:text;default:''"`
	WordCount            int     `gorm:"default:0"`
	Summary              string  `gorm:"type:text;default:''"`
	GenParams            JSONB   `gorm:"type:jsonb;default:'{}'"`
	QualityReport        JSONB   `gorm:"type:jsonb;default:'{}'"`
	OriginalityScore     float64 `gorm:"default:0"`
	InputTokens          int     `gorm:"not null;default:0"`
	OutputTokens         int     `gorm:"not null;default:0"`
	GenreComplianceScore float64 `gorm:"not null;default:1.0"`
	GenreViolations      JSONB   `gorm:"type:jsonb;not null;default:'[]'"`
	Status               string  `gorm:"type:varchar(20);default:draft"`
	Version              int     `gorm:"default:1"`
	ReviewComment        string  `gorm:"type:text"`
	PostProcessStatus    string  `gorm:"type:varchar(20);not null;default:not_required;index"`
	PostProcessAttemptID *string `gorm:"type:uuid;index"`
	PostProcessTaskID    *string `gorm:"type:uuid;index"`
	PostProcessStartedAt *time.Time
	PostProcessedAt      *time.Time
	CreatedAt            *time.Time
	UpdatedAt            *time.Time
}

func (ChapterSchema) TableName() string { return "chapters" }

type ChapterSnapshotSchema struct {
	ID               string  `gorm:"type:uuid;primaryKey"`
	ChapterID        string  `gorm:"type:uuid;not null;index;uniqueIndex:uq_chapter_snapshot_version_source"`
	Version          int     `gorm:"not null;uniqueIndex:uq_chapter_snapshot_version_source"`
	Title            string  `gorm:"type:varchar(200)"`
	Content          string  `gorm:"type:text;not null"`
	WordCount        int     `gorm:"default:0"`
	Summary          string  `gorm:"type:text;default:''"`
	GenParams        JSONB   `gorm:"type:jsonb;default:'{}'"`
	QualityReport    JSONB   `gorm:"type:jsonb;default:'{}'"`
	OriginalityScore float64 `gorm:"default:0"`
	Source           string  `gorm:"type:varchar(40);not null;default:manual;uniqueIndex:uq_chapter_snapshot_version_source"`
	Note             string  `gorm:"type:text;default:''"`
	CreatedAt        *time.Time
}

func (ChapterSnapshotSchema) TableName() string { return "chapter_snapshots" }

type ChapterBranchSchema struct {
	ID          string `gorm:"type:uuid;primaryKey"`
	ChapterID   string `gorm:"type:uuid;not null;index;uniqueIndex:uq_chapter_branch_name"`
	Name        string `gorm:"type:varchar(100);not null;uniqueIndex:uq_chapter_branch_name"`
	Description string `gorm:"type:text;not null;default:''"`
	BaseVersion int    `gorm:"not null"`
	BaseTitle   string `gorm:"type:varchar(200);not null;default:''"`
	BaseContent string `gorm:"type:text;not null"`
	Title       string `gorm:"type:varchar(200);not null;default:''"`
	Content     string `gorm:"type:text;not null"`
	WordCount   int    `gorm:"not null;default:0"`
	Version     int    `gorm:"not null;default:1"`
	Status      string `gorm:"type:varchar(20);not null;default:open;index"`
	MergedAt    *time.Time
	CreatedAt   *time.Time
	UpdatedAt   *time.Time
}

func (ChapterBranchSchema) TableName() string { return "chapter_branches" }

type ChapterBranchCommitSchema struct {
	ID             string  `gorm:"type:uuid;primaryKey"`
	BranchID       string  `gorm:"type:uuid;not null;index;uniqueIndex:uq_chapter_branch_commit_version"`
	ParentCommitID *string `gorm:"type:uuid;index"`
	Version        int     `gorm:"not null;uniqueIndex:uq_chapter_branch_commit_version"`
	Title          string  `gorm:"type:varchar(200);not null;default:''"`
	Content        string  `gorm:"type:text;not null"`
	WordCount      int     `gorm:"not null;default:0"`
	Message        string  `gorm:"type:varchar(500);not null;default:''"`
	Source         string  `gorm:"type:varchar(20);not null;default:edit"`
	CreatedAt      *time.Time
}

func (ChapterBranchCommitSchema) TableName() string { return "chapter_branch_commits" }

type ChapterStateSettlementSchema struct {
	ID                  string  `gorm:"type:uuid;primaryKey"`
	ChapterID           string  `gorm:"type:uuid;not null;uniqueIndex"`
	TaskID              *string `gorm:"type:uuid;index"`
	ChapterVersion      int     `gorm:"not null"`
	CharacterBefore     JSONB   `gorm:"type:jsonb;not null;default:'{}'"`
	ForeshadowingBefore JSONB   `gorm:"type:jsonb;not null;default:'{}'"`
	CreatedAt           *time.Time
}

func (ChapterStateSettlementSchema) TableName() string { return "chapter_state_settlements" }

// OperationTimingSchema stores wall-clock spans for long-running project work.
// Timing writes are deliberately separate from story-state transactions so an
// external model call never keeps a database transaction open.
type OperationTimingSchema struct {
	ID            string  `gorm:"type:uuid;primaryKey"`
	ProjectID     string  `gorm:"type:uuid;not null;index"`
	TaskID        *string `gorm:"type:uuid;index"`
	ChapterID     *string `gorm:"type:uuid;index"`
	VolumeID      *string `gorm:"type:uuid;index"`
	ChapterNum    int     `gorm:"not null;default:0;index"`
	ChapterStart  int     `gorm:"not null;default:0"`
	ChapterEnd    int     `gorm:"not null;default:0"`
	OperationType string  `gorm:"type:varchar(50);not null;index"`
	Attempt       int     `gorm:"not null;default:1"`
	Status        string  `gorm:"type:varchar(20);not null;default:running;index"`
	Source        string  `gorm:"type:varchar(20);not null;default:exact"`
	StartedAt     time.Time
	CompletedAt   *time.Time
	DurationMS    int64  `gorm:"not null;default:0"`
	WordCount     int    `gorm:"not null;default:0"`
	ErrorMessage  string `gorm:"type:text;not null;default:''"`
	Metadata      JSONB  `gorm:"type:jsonb;not null;default:'{}'"`
	CreatedAt     *time.Time
	UpdatedAt     *time.Time
}

func (OperationTimingSchema) TableName() string { return "operation_timings" }

type WorkflowRunSchema struct {
	ID           string  `gorm:"type:uuid;primaryKey"`
	ProjectID    *string `gorm:"type:uuid;index"`
	StrictReview bool    `gorm:"default:true"`
	CurrentStep  string  `gorm:"type:varchar(50);not null;default:init"`
	Status       string  `gorm:"type:varchar(20);default:running"`
	CreatedAt    *time.Time
	UpdatedAt    *time.Time
}

func (WorkflowRunSchema) TableName() string { return "workflow_runs" }

type WorkflowStepSchema struct {
	ID            string  `gorm:"type:uuid;primaryKey"`
	RunID         *string `gorm:"type:uuid;index"`
	StepKey       string  `gorm:"type:varchar(50);not null"`
	StepOrder     int     `gorm:"not null"`
	GateLevel     string  `gorm:"type:varchar(20);not null"`
	Status        string  `gorm:"type:varchar(20);not null;default:pending;index"`
	OutputRef     *string `gorm:"type:uuid"`
	SnapshotRef   *string `gorm:"type:uuid"`
	ReviewComment string  `gorm:"type:text"`
	Version       int     `gorm:"default:1"`
	GeneratedAt   *time.Time
	ReviewedAt    *time.Time
	CreatedAt     *time.Time
}

func (WorkflowStepSchema) TableName() string { return "workflow_steps" }

type WorkflowReviewSchema struct {
	ID            string  `gorm:"type:uuid;primaryKey"`
	StepID        *string `gorm:"type:uuid;index"`
	Action        string  `gorm:"type:varchar(20);not null"`
	Operator      string  `gorm:"type:varchar(20);default:admin"`
	Reason        string  `gorm:"type:text"`
	FromStepOrder int
	ToStepOrder   int
	CreatedAt     *time.Time
}

func (WorkflowReviewSchema) TableName() string { return "workflow_reviews" }

type WorkflowSnapshotSchema struct {
	ID             string  `gorm:"type:uuid;primaryKey"`
	RunID          *string `gorm:"type:uuid;index"`
	StepKey        string  `gorm:"type:varchar(50);not null"`
	Params         JSONB   `gorm:"type:jsonb;not null;default:'{}'"`
	ContextPayload JSONB   `gorm:"type:jsonb"`
	OutputPayload  JSONB   `gorm:"type:jsonb"`
	QualityPayload JSONB   `gorm:"type:jsonb"`
	CreatedAt      *time.Time
}

func (WorkflowSnapshotSchema) TableName() string { return "workflow_snapshots" }

type IdempotencyKeySchema struct {
	ID             string `gorm:"type:uuid;primaryKey"`
	ProjectID      string `gorm:"type:uuid;not null;index;uniqueIndex:uq_idempotency_action"`
	IdempotencyKey string `gorm:"type:varchar(128);not null;uniqueIndex:uq_idempotency_action"`
	Action         string `gorm:"type:varchar(200);not null;uniqueIndex:uq_idempotency_action"`
	RequestHash    string `gorm:"type:varchar(128)"`
	StatusCode     int
	ResponseBody   JSONB `gorm:"type:jsonb"`
	CreatedAt      *time.Time
}

func (IdempotencyKeySchema) TableName() string { return "idempotency_keys" }

type PlotGraphSnapshotSchema struct {
	ID             string  `gorm:"type:uuid;primaryKey"`
	ProjectID      *string `gorm:"type:uuid;index"`
	ChapterID      *string `gorm:"type:uuid;uniqueIndex:uq_plot_snapshot_chapter_version"`
	ChapterVersion int     `gorm:"not null;default:1;uniqueIndex:uq_plot_snapshot_chapter_version"`
	GraphType      string  `gorm:"type:varchar(20);not null"`
	Nodes          JSONB   `gorm:"type:jsonb;not null;default:'[]'"`
	Edges          JSONB   `gorm:"type:jsonb;not null;default:'[]'"`
	CreatedAt      *time.Time
}

func (PlotGraphSnapshotSchema) TableName() string { return "plot_graph_snapshots" }

type OriginalityAuditSchema struct {
	ID                 string  `gorm:"type:uuid;primaryKey"`
	ChapterID          *string `gorm:"type:uuid;index;uniqueIndex:uq_originality_chapter_version"`
	ChapterVersion     int     `gorm:"not null;default:1;uniqueIndex:uq_originality_chapter_version"`
	SemanticSimilarity float64 `gorm:"default:0"`
	EventGraphDistance float64 `gorm:"default:0"`
	RoleOverlap        float64 `gorm:"default:0"`
	AIScore            float64 `gorm:"column:ai_score;not null;default:0"`
	SuspiciousSegments JSONB   `gorm:"type:jsonb;default:'[]'"`
	Pass               bool    `gorm:"default:false"`
	CreatedAt          *time.Time
}

func (OriginalityAuditSchema) TableName() string { return "originality_audits" }

type VectorStoreSchema struct {
	ID         string  `gorm:"type:uuid;primaryKey"`
	ProjectID  *string `gorm:"type:uuid;index"`
	Collection string  `gorm:"type:varchar(100);not null;index"`
	Content    string  `gorm:"type:text;not null"`
	Metadata   JSONB   `gorm:"type:jsonb;default:'{}'"`
	Embedding  string  `gorm:"type:vector(1024)"`
	SourceType string  `gorm:"type:varchar(50);not null;default:reference"`
	SourceID   string  `gorm:"type:varchar(100);index"`
	CreatedAt  *time.Time
}

func (VectorStoreSchema) TableName() string { return "vector_store" }

type ContentDependencySchema struct {
	ID            string `gorm:"type:uuid;primaryKey"`
	ProjectID     string `gorm:"type:uuid;not null;index"`
	DependentType string `gorm:"type:varchar(30);not null;uniqueIndex:uq_content_dep"`
	DependentID   string `gorm:"type:uuid;not null;uniqueIndex:uq_content_dep;index"`
	SourceType    string `gorm:"type:varchar(30);not null;uniqueIndex:uq_content_dep;index"`
	SourceID      string `gorm:"type:uuid;not null;uniqueIndex:uq_content_dep;index"`
	CreatedAt     *time.Time
}

func (ContentDependencySchema) TableName() string { return "content_dependencies" }

type ChangeEventSchema struct {
	ID            string `gorm:"type:uuid;primaryKey"`
	ProjectID     string `gorm:"type:uuid;not null;index"`
	EntityType    string `gorm:"type:varchar(30);not null"`
	EntityID      string `gorm:"type:uuid;not null"`
	ChangeSummary string `gorm:"type:text;not null;default:''"`
	OldSnapshot   JSONB  `gorm:"type:jsonb"`
	NewSnapshot   JSONB  `gorm:"type:jsonb"`
	Status        string `gorm:"type:varchar(20);not null;default:pending"`
	CreatedAt     *time.Time
	UpdatedAt     *time.Time
}

func (ChangeEventSchema) TableName() string { return "change_events" }

type PatchPlanSchema struct {
	ID            string `gorm:"type:uuid;primaryKey"`
	ChangeEventID string `gorm:"type:uuid;not null;index"`
	ProjectID     string `gorm:"type:uuid;not null;index"`
	ImpactSummary string `gorm:"type:text;not null;default:''"`
	TotalItems    int    `gorm:"not null;default:0"`
	DoneItems     int    `gorm:"not null;default:0"`
	Status        string `gorm:"type:varchar(20);not null;default:ready"`
	CreatedAt     *time.Time
	UpdatedAt     *time.Time
}

func (PatchPlanSchema) TableName() string { return "patch_plans" }

type PatchItemSchema struct {
	ID                string  `gorm:"type:uuid;primaryKey"`
	PlanID            string  `gorm:"type:uuid;not null;index:idx_patch_items_plan"`
	ItemType          string  `gorm:"type:varchar(30);not null"`
	ItemID            string  `gorm:"type:uuid;not null"`
	ItemOrder         int     `gorm:"not null;default:0;index:idx_patch_items_plan"`
	ImpactDescription string  `gorm:"type:text;not null;default:''"`
	PatchInstruction  string  `gorm:"type:text;not null;default:''"`
	Status            string  `gorm:"type:varchar(20);not null;default:pending"`
	ExecutionToken    *string `gorm:"type:uuid;index"`
	ResultSnapshot    JSONB   `gorm:"type:jsonb"`
	CreatedAt         *time.Time
	UpdatedAt         *time.Time
}

func (PatchItemSchema) TableName() string { return "patch_items" }

type TaskQueueSchema struct {
	ID          string  `gorm:"type:uuid;primaryKey"`
	ProjectID   *string `gorm:"type:uuid;index"`
	TaskType    string  `gorm:"type:varchar(100);not null"`
	Payload     JSONB   `gorm:"type:jsonb;not null;default:'{}'"`
	Status      string  `gorm:"type:varchar(20);not null;default:pending;index"`
	Priority    int     `gorm:"not null;default:5;index"`
	Attempts    int     `gorm:"not null;default:0"`
	MaxAttempts int     `gorm:"not null;default:3"`
	// Provider cooldowns do not use manuscript attempts, but must have a
	// durable limit even when successive retries land on different workers.
	ProviderDeferrals int        `gorm:"not null;default:0"`
	ErrorMessage      string     `gorm:"type:text;not null;default:''"`
	ScheduledAt       *time.Time `gorm:"index"`
	StartedAt         *time.Time
	ExecutionToken    *string `gorm:"type:uuid;index"`
	// Internal durable checkpoints for bounded project stop transitions.
	ControlToken  *string `gorm:"type:uuid;index"`
	ControlAction string  `gorm:"type:varchar(20);not null;default:'';index"`
	CompletedAt   *time.Time
	CreatedAt     *time.Time
	UpdatedAt     *time.Time
}

func (TaskQueueSchema) TableName() string { return "task_queue" }

type ChapterImportSchema struct {
	ID                string  `gorm:"type:uuid;primaryKey"`
	ProjectID         string  `gorm:"type:uuid;not null;index"`
	TaskID            *string `gorm:"type:uuid;index"`
	SourceText        string  `gorm:"type:text;not null"`
	SplitPattern      string  `gorm:"type:varchar(200);not null;default:第.{1,4}[章节回]"`
	FanficMode        *string `gorm:"type:varchar(20)"`
	Status            string  `gorm:"type:varchar(20);not null;default:pending"`
	TotalChapters     int     `gorm:"not null;default:0"`
	ProcessedChapters int     `gorm:"not null;default:0"`
	ErrorMessage      string  `gorm:"type:text;not null;default:''"`
	ReverseEngineered JSONB   `gorm:"type:jsonb;not null;default:'{}'"`
	StageToken        *string `gorm:"type:uuid;index"`
	ResultHash        string  `gorm:"type:varchar(64);not null;default:''"`
	CreatedAt         *time.Time
	UpdatedAt         *time.Time
}

func (ChapterImportSchema) TableName() string { return "chapter_imports" }

// ChapterImportStageSchema keeps analyzed chapter bodies outside the canonical
// chapter table until the import can be committed as one visible unit.
type ChapterImportStageSchema struct {
	ImportID   string `gorm:"type:uuid;not null;primaryKey;index:idx_chapter_import_stage_cleanup"`
	StageToken string `gorm:"type:uuid;not null;primaryKey;index:idx_chapter_import_stage_cleanup"`
	Ordinal    int    `gorm:"not null;primaryKey"`
	ChunkNum   int    `gorm:"not null;index:idx_chapter_import_stage_cleanup"`
	ChapterID  string `gorm:"type:uuid;not null"`
	Title      string `gorm:"type:varchar(200);not null;default:''"`
	Content    string `gorm:"type:text;not null"`
	WordCount  int    `gorm:"not null;default:0"`
	CreatedAt  *time.Time
}

func (ChapterImportStageSchema) TableName() string { return "chapter_import_staging" }

// ChapterJSONImportStageSchema holds a portable chapter replacement before
// the canonical set is published. Snapshot IDs are allocated during staging so
// the final transaction does not loop over chapter bodies or generate metadata.
type ChapterJSONImportStageSchema struct {
	StageToken       string     `gorm:"type:uuid;not null;primaryKey"`
	Ordinal          int        `gorm:"not null;primaryKey"`
	ProjectID        string     `gorm:"type:uuid;not null;index"`
	ChapterID        string     `gorm:"type:uuid;not null"`
	BeforeSnapshotID string     `gorm:"type:uuid;not null"`
	AfterSnapshotID  string     `gorm:"type:uuid;not null"`
	ChapterNum       int        `gorm:"not null;index"`
	Title            string     `gorm:"type:varchar(200);not null"`
	Content          string     `gorm:"type:text;not null"`
	WordCount        int        `gorm:"not null"`
	Summary          string     `gorm:"type:text;not null;default:''"`
	Status           string     `gorm:"type:varchar(20);not null"`
	CreatedAt        *time.Time `gorm:"not null;default:CURRENT_TIMESTAMP;index"`
}

func (ChapterJSONImportStageSchema) TableName() string {
	return "chapter_json_import_staging"
}

type StoryResourceSchema struct {
	ID          string  `gorm:"type:uuid;primaryKey"`
	ProjectID   string  `gorm:"type:uuid;not null;index;uniqueIndex:uq_story_resources_project_name"`
	Name        string  `gorm:"type:varchar(200);not null;uniqueIndex:uq_story_resources_project_name"`
	Category    string  `gorm:"type:varchar(50);not null;default:item"`
	Quantity    float64 `gorm:"type:numeric(15,2);not null;default:0"`
	Unit        string  `gorm:"type:varchar(50);not null;default:''"`
	Description string  `gorm:"type:text;not null;default:''"`
	Holder      string  `gorm:"type:varchar(200);not null;default:''"`
	CreatedAt   *time.Time
	UpdatedAt   *time.Time
}

func (StoryResourceSchema) TableName() string { return "story_resources" }

type StoryResourceChangeSchema struct {
	ID         string  `gorm:"type:uuid;primaryKey"`
	ResourceID string  `gorm:"type:uuid;not null;index"`
	ChapterID  *string `gorm:"type:uuid;index"`
	Delta      float64 `gorm:"type:numeric(15,2);not null;default:0"`
	Reason     string  `gorm:"type:text;not null;default:''"`
	CreatedAt  *time.Time
}

func (StoryResourceChangeSchema) TableName() string { return "story_resource_changes" }

type SystemSettingSchema struct {
	Key       string `gorm:"type:varchar(100);primaryKey"`
	Value     string `gorm:"type:text;not null;default:''"`
	UpdatedAt *time.Time
}

func (SystemSettingSchema) TableName() string { return "system_settings" }

type NotificationWebhookSchema struct {
	ID        string `gorm:"type:uuid;primaryKey"`
	ProjectID string `gorm:"type:uuid;not null;index;uniqueIndex:uq_webhook_project_url"`
	URL       string `gorm:"type:varchar(500);not null;uniqueIndex:uq_webhook_project_url"`
	Secret    string `gorm:"type:text;not null;default:''"`
	Events    JSONB  `gorm:"type:jsonb;not null;default:'[\"chapter_generated\",\"quality_failed\",\"workflow_step\"]'"`
	IsActive  bool   `gorm:"not null;default:true"`
	CreatedAt *time.Time
	UpdatedAt *time.Time
}

func (NotificationWebhookSchema) TableName() string { return "notification_webhooks" }

type ChapterSummarySchema struct {
	ID             string  `gorm:"type:uuid;primaryKey"`
	ProjectID      *string `gorm:"type:uuid;index"`
	ChapterID      *string `gorm:"type:uuid;uniqueIndex"`
	ChapterNum     int     `gorm:"not null;index"`
	ChapterVersion int     `gorm:"not null;default:1"`
	Summary        string  `gorm:"type:text;not null;default:''"`
	QdrantSync     bool    `gorm:"not null;default:false;index"`
	CreatedAt      *time.Time
	UpdatedAt      *time.Time
}

func (ChapterSummarySchema) TableName() string { return "chapter_summaries" }

type GraphSyncLogSchema struct {
	ID          string `gorm:"type:uuid;primaryKey"`
	ProjectID   string `gorm:"type:uuid;not null;index"`
	EntityType  string `gorm:"type:varchar(50);not null;uniqueIndex:uq_graph_sync_log"`
	EntityID    string `gorm:"type:uuid;not null;uniqueIndex:uq_graph_sync_log"`
	SyncedAt    *time.Time
	Neo4jNodeID string `gorm:"type:varchar(200)"`
}

func (GraphSyncLogSchema) TableName() string { return "graph_sync_log" }

type AuditReportSchema struct {
	ID                string  `gorm:"type:uuid;primaryKey"`
	ChapterID         string  `gorm:"type:uuid;not null;index;uniqueIndex:uq_audit_chapter_revision"`
	ChapterVersion    int     `gorm:"not null;uniqueIndex:uq_audit_chapter_revision"`
	ProjectID         string  `gorm:"type:uuid;not null;index"`
	Dimensions        JSONB   `gorm:"type:jsonb;not null;default:'{}'"`
	OverallScore      float64 `gorm:"not null;default:0"`
	Passed            bool    `gorm:"not null;default:false"`
	AIProbability     float64 `gorm:"column:ai_probability;not null;default:0"`
	Issues            JSONB   `gorm:"type:jsonb;not null;default:'[]'"`
	RevisionCount     int     `gorm:"not null;default:0;uniqueIndex:uq_audit_chapter_revision"`
	EvidenceRevision  int64   `gorm:"not null;default:0"`
	NarrativeRevision int64   `gorm:"not null;default:0"`
	CreatedAt         *time.Time
}

func (AuditReportSchema) TableName() string { return "audit_reports" }

type NarrativeReviewSchema struct {
	ID                  string  `gorm:"type:uuid;primaryKey"`
	ProjectID           string  `gorm:"type:uuid;not null;index;index:idx_narrative_review_project_evidence;uniqueIndex:uq_narrative_review_checkpoint_revision"`
	Scope               string  `gorm:"type:varchar(20);not null;index"`
	ScopeKey            string  `gorm:"type:varchar(100);not null;uniqueIndex:uq_narrative_review_checkpoint_revision"`
	VolumeID            *string `gorm:"type:uuid;index"`
	ChapterStart        int     `gorm:"not null;default:1"`
	ChapterEnd          int     `gorm:"not null;uniqueIndex:uq_narrative_review_checkpoint_revision"`
	Trigger             string  `gorm:"type:varchar(30);not null;default:manual"`
	OverallScore        float64 `gorm:"not null;default:0"`
	Passed              bool    `gorm:"not null;default:false"`
	Dimensions          JSONB   `gorm:"type:jsonb;not null;default:'{}'"`
	Issues              JSONB   `gorm:"type:jsonb;not null;default:'[]'"`
	ResolvedIssues      JSONB   `gorm:"type:jsonb;not null;default:'[]'"`
	ResolvedTrackingIDs JSONB   `gorm:"type:jsonb;not null;default:'[]'"`
	CarryForward        JSONB   `gorm:"type:jsonb;not null;default:'[]'"`
	Summary             string  `gorm:"type:text;not null;default:''"`
	EvidenceDigest      string  `gorm:"type:varchar(64);not null"`
	EvidenceRevision    int64   `gorm:"not null;default:0;index:idx_narrative_review_project_evidence;uniqueIndex:uq_narrative_review_checkpoint_revision"`
	CreatedAt           *time.Time
	UpdatedAt           *time.Time
}

func (NarrativeReviewSchema) TableName() string { return "narrative_reviews" }

// ReviewEvidenceInvalidation records the first affected chapter for a compact
// project review revision. It lets readers fence stale suffix evidence without
// rewriting every chapter or deleting historical review records.
type ReviewEvidenceInvalidationSchema struct {
	ProjectID    string `gorm:"type:uuid;primaryKey;index:idx_review_evidence_invalidation_lookup"`
	EvidenceKind string `gorm:"type:varchar(20);primaryKey;index:idx_review_evidence_invalidation_lookup"`
	Revision     int64  `gorm:"primaryKey;index:idx_review_evidence_invalidation_lookup"`
	ChapterStart int    `gorm:"not null;default:1;index:idx_review_evidence_invalidation_lookup"`
	CreatedAt    *time.Time
}

func (ReviewEvidenceInvalidationSchema) TableName() string {
	return "review_evidence_invalidations"
}

type ReferenceBookChapterSchema struct {
	ID        string `gorm:"type:uuid;primaryKey"`
	RefID     string `gorm:"type:uuid;not null;index;uniqueIndex:uq_reference_chapter_number"`
	ChapterNo int    `gorm:"not null;index;uniqueIndex:uq_reference_chapter_number"`
	ChapterID string `gorm:"type:varchar(1000);not null;default:''"`
	Title     string `gorm:"type:varchar(1000);not null;default:''"`
	Content   string `gorm:"type:text;not null;default:''"`
	WordCount int    `gorm:"not null;default:0"`
	IsDeleted bool   `gorm:"not null;default:false;index"`
	CreatedAt *time.Time
}

func (ReferenceBookChapterSchema) TableName() string { return "reference_book_chapters" }

type ReferenceAnalysisJobSchema struct {
	ID                      string  `gorm:"type:uuid;primaryKey"`
	RefID                   string  `gorm:"type:uuid;not null;index"`
	ProjectID               string  `gorm:"type:uuid;not null;index"`
	TaskID                  *string `gorm:"type:uuid;uniqueIndex"`
	Status                  string  `gorm:"type:text;not null;default:pending;index"`
	TotalChunks             int     `gorm:"not null;default:0"`
	DoneChunks              int     `gorm:"not null;default:0"`
	ErrorMessage            string  `gorm:"type:text"`
	ExtractedCharacters     JSONB   `gorm:"type:jsonb"`
	ExtractedWorld          JSONB   `gorm:"type:jsonb"`
	ExtractedOutline        JSONB   `gorm:"type:jsonb"`
	ChunkResults            JSONB   `gorm:"type:jsonb;not null;default:'[]'"`
	SourceDigest            string  `gorm:"type:varchar(64);not null;default:''"`
	ChunkChars              int     `gorm:"not null;default:0"`
	ExtractedGlossary       JSONB   `gorm:"type:jsonb"`
	ExtractedForeshadowings JSONB   `gorm:"type:jsonb"`
	ImportStatus            string  `gorm:"type:varchar(20);not null;default:pending;index"`
	ImportToken             *string `gorm:"type:uuid;index"`
	ImportError             string  `gorm:"type:text"`
	ImportedAt              *time.Time
	CreatedAt               *time.Time
	UpdatedAt               *time.Time
}

func (ReferenceAnalysisJobSchema) TableName() string { return "reference_analysis_jobs" }
