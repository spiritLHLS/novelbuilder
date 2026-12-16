package database

import "time"

type SubplotSchema struct {
	ID             string `gorm:"type:uuid;primaryKey"`
	ProjectID      string `gorm:"type:uuid;not null;index"`
	Title          string `gorm:"type:varchar(200);not null"`
	LineLabel      string `gorm:"type:varchar(10);not null;default:A"`
	Description    string `gorm:"type:text;not null;default:''"`
	Status         string `gorm:"type:varchar(20);not null;default:active"`
	Priority       int    `gorm:"not null;default:3"`
	StartChapter   *int
	ResolveChapter *int
	Tags           TextArray `gorm:"type:text[];not null;default:'{}'"`
	CreatedAt      *time.Time
	UpdatedAt      *time.Time
}

func (SubplotSchema) TableName() string { return "subplots" }

type SubplotCheckpointSchema struct {
	ID         string  `gorm:"type:uuid;primaryKey"`
	SubplotID  string  `gorm:"type:uuid;not null;index"`
	ChapterID  *string `gorm:"type:uuid"`
	ChapterNum *int    `gorm:"index"`
	Note       string  `gorm:"type:text;not null;default:''"`
	Progress   int     `gorm:"not null;default:0"`
	CreatedAt  *time.Time
}

func (SubplotCheckpointSchema) TableName() string { return "subplot_checkpoints" }

type EmotionalArcEntrySchema struct {
	ID          string  `gorm:"type:uuid;primaryKey"`
	ProjectID   string  `gorm:"type:uuid;not null;index"`
	CharacterID string  `gorm:"type:uuid;not null;uniqueIndex:uq_emotional_arc_char_chapter;index"`
	ChapterID   *string `gorm:"type:uuid"`
	ChapterNum  int     `gorm:"not null;uniqueIndex:uq_emotional_arc_char_chapter;index"`
	Emotion     string  `gorm:"type:varchar(50);not null;default:neutral"`
	Intensity   float64 `gorm:"not null;default:0.5"`
	Note        string  `gorm:"type:text;not null;default:''"`
	CreatedAt   *time.Time
	UpdatedAt   *time.Time
}

func (EmotionalArcEntrySchema) TableName() string { return "emotional_arc_entries" }

type CharacterInteractionSchema struct {
	ID                  string `gorm:"type:uuid;primaryKey"`
	ProjectID           string `gorm:"type:uuid;not null;uniqueIndex:uq_character_interaction;index"`
	CharAID             string `gorm:"type:uuid;not null;uniqueIndex:uq_character_interaction;index"`
	CharBID             string `gorm:"type:uuid;not null;uniqueIndex:uq_character_interaction;index"`
	FirstMeetChapter    *int
	LastInteractChapter *int
	Relationship        string     `gorm:"type:varchar(100);not null;default:acquaintance"`
	InfoKnownByA        JSONB      `gorm:"type:jsonb;not null;default:'[]'"`
	InfoKnownByB        JSONB      `gorm:"type:jsonb;not null;default:'[]'"`
	InteractionCount    int        `gorm:"not null;default:1"`
	Notes               string     `gorm:"type:text;not null;default:''"`
	CreatedAt           *time.Time `gorm:"not null;default:CURRENT_TIMESTAMP"`
	UpdatedAt           *time.Time `gorm:"not null;default:CURRENT_TIMESTAMP"`
}

func (CharacterInteractionSchema) TableName() string { return "character_interactions" }

type RadarScanResultSchema struct {
	ID        string  `gorm:"type:uuid;primaryKey"`
	ProjectID *string `gorm:"type:uuid;index"`
	Genre     string  `gorm:"type:varchar(50);not null;default:''"`
	Platform  string  `gorm:"type:varchar(50);not null;default:general"`
	Result    JSONB   `gorm:"type:jsonb;not null;default:'{}'"`
	CreatedAt *time.Time
}

func (RadarScanResultSchema) TableName() string { return "radar_scan_results" }

type GenreTemplateSchema struct {
	ID                   string `gorm:"type:uuid;primaryKey"`
	Genre                string `gorm:"type:text;not null;uniqueIndex"`
	RulesContent         string `gorm:"type:text;not null;default:''"`
	LanguageConstraints  string `gorm:"type:text;not null;default:''"`
	RhythmRules          string `gorm:"type:text;not null;default:''"`
	AuditDimensionsExtra JSONB  `gorm:"type:jsonb;not null;default:'{}'"`
	CreatedAt            *time.Time
	UpdatedAt            *time.Time
}

func (GenreTemplateSchema) TableName() string { return "genre_templates" }

type VolumeArcSummarySchema struct {
	ID                string `gorm:"type:uuid;primaryKey"`
	ProjectID         string `gorm:"type:uuid;not null;uniqueIndex:uq_volume_arc_project_volume;index"`
	VolumeID          string `gorm:"type:uuid;not null;uniqueIndex:uq_volume_arc_project_volume"`
	Summary           string `gorm:"type:text;not null;default:''"`
	KeyEvents         string `gorm:"type:text;not null;default:''"`
	UnresolvedThreads string `gorm:"type:text;not null;default:''"`
	LastChapterNum    int    `gorm:"not null;default:0"`
	CreatedAt         *time.Time
	UpdatedAt         *time.Time
}

func (VolumeArcSummarySchema) TableName() string { return "volume_arc_summaries" }

type ChapterSimilarityLogSchema struct {
	ID               string  `gorm:"type:uuid;primaryKey"`
	ProjectID        string  `gorm:"type:uuid;not null;index"`
	ChapterID        string  `gorm:"type:uuid;not null;index;uniqueIndex:uq_chapter_similarity_pair"`
	SimilarChapterID string  `gorm:"type:uuid;not null;uniqueIndex:uq_chapter_similarity_pair"`
	SimilarityScore  float64 `gorm:"not null;default:0"`
	SimilarSegments  JSONB   `gorm:"type:jsonb;not null;default:'[]'"`
	CreatedAt        *time.Time
}

func (ChapterSimilarityLogSchema) TableName() string { return "chapter_similarity_log" }

type EntityProvenanceSchema struct {
	ID              string  `gorm:"type:uuid;primaryKey"`
	ProjectID       string  `gorm:"type:uuid;not null;uniqueIndex:uq_entity_provenance;index"`
	EntityType      string  `gorm:"type:varchar(30);not null;uniqueIndex:uq_entity_provenance"`
	EntityName      string  `gorm:"type:varchar(200);not null;uniqueIndex:uq_entity_provenance"`
	FirstChapterID  *string `gorm:"type:uuid"`
	FirstChapterNum *int
	SourceType      string `gorm:"type:varchar(30);not null;default:outlined"`
	SourceDetail    string `gorm:"type:text;not null;default:''"`
	IsJustified     bool   `gorm:"not null;default:true"`
	CreatedAt       *time.Time
}

func (EntityProvenanceSchema) TableName() string { return "entity_provenance" }

type FanqieAccountSchema struct {
	ID              string `gorm:"type:uuid;primaryKey"`
	ProjectID       string `gorm:"type:uuid;not null;uniqueIndex"`
	BookID          string `gorm:"type:text;not null;default:''"`
	BookTitle       string `gorm:"type:text;not null;default:''"`
	Cookies         string `gorm:"type:text;not null;default:''"`
	Status          string `gorm:"type:text;not null;default:unconfigured"`
	LastValidatedAt *time.Time
	CreatedAt       *time.Time
	UpdatedAt       *time.Time
}

func (FanqieAccountSchema) TableName() string { return "fanqie_accounts" }
