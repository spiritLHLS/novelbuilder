package database

import "time"

// Agent, model-routing, and prompt configuration schemas.
type AgentReviewSessionSchema struct {
	ID          string `gorm:"type:uuid;primaryKey"`
	ProjectID   string `gorm:"type:uuid;not null;index"`
	ReviewScope string `gorm:"type:varchar(50);not null;default:full"`
	TargetID    string `gorm:"type:varchar(255)"`
	Status      string `gorm:"type:varchar(50);not null;default:running;index"`
	Rounds      int    `gorm:"not null;default:3"`
	Consensus   string `gorm:"type:text;not null;default:''"`
	Issues      JSONB  `gorm:"type:jsonb;not null;default:'[]'"`
	CreatedAt   *time.Time
	CompletedAt *time.Time
}

func (AgentReviewSessionSchema) TableName() string { return "agent_review_sessions" }

type AgentReviewMessageSchema struct {
	ID        string `gorm:"type:uuid;primaryKey"`
	SessionID string `gorm:"type:uuid;not null;index"`
	Position  int    `gorm:"not null;default:0;index"`
	Round     int    `gorm:"not null"`
	AgentRole string `gorm:"type:varchar(100);not null"`
	AgentName string `gorm:"type:varchar(100);not null"`
	Content   string `gorm:"type:text;not null"`
	Tags      JSONB  `gorm:"type:jsonb;not null;default:'[]'"`
	CreatedAt *time.Time
}

func (AgentReviewMessageSchema) TableName() string { return "agent_review_messages" }

type LLMProfileSchema struct {
	ID                 string  `gorm:"type:uuid;primaryKey"`
	Name               string  `gorm:"type:varchar(100);not null;uniqueIndex"`
	Provider           string  `gorm:"type:varchar(50);not null;default:openai"`
	BaseURL            string  `gorm:"type:varchar(500);not null;default:https://api.openai.com/v1"`
	APIKey             string  `gorm:"type:text;not null"`
	ModelName          string  `gorm:"type:varchar(200);not null"`
	MaxTokens          int     `gorm:"not null;default:8192"`
	ContextWindow      int     `gorm:"not null;default:200000"`
	Temperature        float64 `gorm:"not null;default:0.7"`
	TopP               *float64
	FrequencyPenalty   *float64
	PresencePenalty    *float64
	Seed               *int
	IsDefault          bool   `gorm:"not null;default:false;index"`
	RPMLimit           int    `gorm:"not null;default:0"`
	TPMLimit           int    `gorm:"not null;default:0"`
	ThinkingMode       string `gorm:"type:varchar(20);not null;default:disabled"`
	ThinkingBudget     int    `gorm:"not null;default:0"`
	ReasoningEffort    string `gorm:"type:varchar(20);not null;default:''"`
	AnthropicBeta      string `gorm:"type:varchar(500);not null;default:''"`
	OmitMaxTokens      bool   `gorm:"not null;default:false"`
	OmitTemperature    bool   `gorm:"not null;default:false"`
	APIStyle           string `gorm:"type:varchar(50);not null;default:chat_completions"`
	FailoverEnabled    bool   `gorm:"not null;default:true"`
	FailoverPriority   int    `gorm:"not null;default:0;index"`
	AutoDiscoverModels bool   `gorm:"not null;default:true"`
	FallbackModels     JSONB  `gorm:"type:jsonb;not null;default:'[]'"`
	CreatedAt          *time.Time
	UpdatedAt          *time.Time
}

func (LLMProfileSchema) TableName() string { return "llm_profiles" }

type AgentModelRouteSchema struct {
	ID           string            `gorm:"type:uuid;primaryKey"`
	AgentType    string            `gorm:"type:varchar(50);not null;index"`
	LLMProfileID *string           `gorm:"type:uuid;index"`
	LLMProfile   *LLMProfileSchema `gorm:"foreignKey:LLMProfileID;references:ID;constraint:OnUpdate:CASCADE,OnDelete:CASCADE"`
	ProjectID    *string           `gorm:"type:uuid;index"`
	CreatedAt    *time.Time
	UpdatedAt    *time.Time
}

func (AgentModelRouteSchema) TableName() string { return "agent_model_routes" }

type AgentSessionSchema struct {
	ID           string  `gorm:"type:uuid;primaryKey"`
	ProjectID    *string `gorm:"type:uuid;index"`
	TaskType     string  `gorm:"type:varchar(50);not null;default:generate_chapter"`
	Status       string  `gorm:"type:varchar(20);not null;default:running;index"`
	SessionKey   string  `gorm:"type:varchar(200)"`
	InputParams  JSONB   `gorm:"type:jsonb;default:'{}'"`
	Result       JSONB   `gorm:"type:jsonb"`
	ErrorMsg     string  `gorm:"type:text"`
	QualityScore float64
	SyncToken    *string `gorm:"type:uuid;index"`
	CreatedAt    *time.Time
	UpdatedAt    *time.Time
}

func (AgentSessionSchema) TableName() string { return "agent_sessions" }

type PromptPresetSchema struct {
	ID          string  `gorm:"type:uuid;primaryKey"`
	ProjectID   *string `gorm:"type:uuid;index"`
	Name        string  `gorm:"type:varchar(200);not null"`
	Description string  `gorm:"type:text;not null;default:''"`
	Category    string  `gorm:"type:varchar(50);not null;default:general;index"`
	Content     string  `gorm:"type:text;not null"`
	Variables   JSONB   `gorm:"type:jsonb;not null;default:'{}'"`
	IsGlobal    bool    `gorm:"not null;default:false;index"`
	SortOrder   int     `gorm:"not null;default:0"`
	CreatedAt   *time.Time
	UpdatedAt   *time.Time
}

func (PromptPresetSchema) TableName() string { return "prompt_presets" }

type GlossaryTermSchema struct {
	ID               string     `gorm:"type:uuid;primaryKey"`
	ProjectID        string     `gorm:"type:uuid;not null;uniqueIndex:uq_glossary_term_project;index"`
	Term             string     `gorm:"type:varchar(200);not null;uniqueIndex:uq_glossary_term_project"`
	Definition       string     `gorm:"type:text;not null;default:''"`
	Aliases          JSONB      `gorm:"type:jsonb;not null;default:'[]'"`
	Category         string     `gorm:"type:varchar(50);not null;default:general;index"`
	SourceRefID      *string    `gorm:"type:uuid;index"`
	ReferenceSources JSONB      `gorm:"type:jsonb;not null;default:'{}'"`
	CreatedAt        *time.Time `gorm:"not null;default:CURRENT_TIMESTAMP"`
	UpdatedAt        *time.Time `gorm:"not null;default:CURRENT_TIMESTAMP"`
}

func (GlossaryTermSchema) TableName() string { return "glossary_terms" }

type BookRuleSchema struct {
	ID             string `gorm:"type:uuid;primaryKey"`
	ProjectID      string `gorm:"type:uuid;not null;uniqueIndex"`
	RulesContent   string `gorm:"type:text;not null;default:''"`
	StyleGuide     string `gorm:"type:text;not null;default:''"`
	AntiAIWordlist JSONB  `gorm:"type:jsonb;not null;default:'[]'"`
	BannedPatterns JSONB  `gorm:"type:jsonb;not null;default:'[]'"`
	CreatedAt      *time.Time
	UpdatedAt      *time.Time
}

func (BookRuleSchema) TableName() string { return "book_rules" }
