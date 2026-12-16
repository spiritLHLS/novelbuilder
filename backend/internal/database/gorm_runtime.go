package database

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/novelbuilder/backend/internal/config"
	"go.uber.org/zap"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func NewGORM(cfg config.DatabaseConfig, logger *zap.Logger) (*gorm.DB, error) {
	var dialector gorm.Dialector
	switch strings.ToLower(cfg.Driver) {
	case "", "postgres", "postgresql":
		dsn := fmt.Sprintf(
			"host=%s port=%d user=%s password=%s dbname=%s sslmode=%s",
			cfg.Host, cfg.Port, cfg.User, cfg.Password, cfg.DBName, cfg.SSLMode,
		)
		dialector = postgres.Open(dsn)
	case "sqlite", "sqlite3":
		if cfg.SQLitePath == "" {
			return nil, fmt.Errorf("SQLITE_PATH is required when DB_DRIVER=sqlite")
		}
		if err := os.MkdirAll(filepath.Dir(cfg.SQLitePath), 0o755); err != nil {
			return nil, fmt.Errorf("create sqlite directory: %w", err)
		}
		separator := "?"
		if strings.Contains(cfg.SQLitePath, "?") {
			separator = "&"
		}
		sqliteDSN := cfg.SQLitePath + separator + strings.Join([]string{
			// Reserve SQLite's writer slot at Begin, before reading state that
			// will be updated. DEFERRED transactions can otherwise fail with
			// SQLITE_BUSY_SNAPSHOT even with a busy timeout when a queue worker
			// commits between the read and write. WAL readers remain concurrent.
			"_txlock=immediate",
			"_pragma=busy_timeout(30000)",
			"_pragma=journal_mode(WAL)",
			"_pragma=foreign_keys(1)",
			"_pragma=synchronous(NORMAL)",
		}, "&")
		dialector = sqlite.Open(sqliteDSN)
	default:
		return nil, fmt.Errorf("unsupported DB_DRIVER %q", cfg.Driver)
	}

	db, err := gorm.Open(dialector, &gorm.Config{
		Logger: gormlogger.New(
			log.New(os.Stdout, "\r\n", log.LstdFlags),
			gormlogger.Config{
				SlowThreshold:        200 * time.Millisecond,
				LogLevel:             gormlogger.Warn,
				ParameterizedQueries: true,
				Colorful:             false,
			},
		),
	})
	if err != nil {
		return nil, fmt.Errorf("open gorm database: %w", err)
	}
	if sqlDB, err := db.DB(); err == nil {
		maxOpenConns := cfg.MaxOpenConns
		maxIdleConns := cfg.MaxIdleConns
		// SQLite permits concurrent readers under WAL, but still serializes
		// writers. A small pool avoids a thundering herd of blocked writers.
		if db.Dialector.Name() == "sqlite" {
			maxOpenConns = min(maxOpenConns, 8)
			maxIdleConns = min(maxIdleConns, 4)
		}
		sqlDB.SetMaxOpenConns(maxOpenConns)
		sqlDB.SetMaxIdleConns(maxIdleConns)
		lifetimeMinutes := cfg.ConnMaxLifetimeMinutes
		if lifetimeMinutes <= 0 || lifetimeMinutes > 60 {
			lifetimeMinutes = 60
		}
		sqlDB.SetConnMaxLifetime(time.Duration(lifetimeMinutes) * time.Minute)
	}
	if logger != nil {
		logger.Info("GORM database opened", zap.String("driver", db.Dialector.Name()))
	}
	return db, nil
}

func AutoMigrate(ctx context.Context, db *gorm.DB, logger *zap.Logger) error {
	migrator := db.WithContext(ctx)
	if db.Dialector.Name() == "postgres" {
		if err := migrator.Exec(`CREATE EXTENSION IF NOT EXISTS vector`).Error; err != nil {
			return fmt.Errorf("create vector extension: %w", err)
		}
		if err := migrator.Exec(`CREATE SCHEMA IF NOT EXISTS quarantine_zone`).Error; err != nil {
			return fmt.Errorf("create quarantine schema: %w", err)
		}
	}

	models := []interface{}{
		&UserSchema{}, &ProjectSchema{}, &ReferenceMaterialSchema{},
		&WorldBibleSchema{}, &WorldBibleConstitutionSchema{}, &CharacterSchema{}, &OutlineSchema{},
		&ForeshadowingSchema{}, &BookBlueprintSchema{}, &BlueprintWorkshopSchema{},
		&BlueprintImportCharacterStageSchema{}, &BlueprintImportVolumeStageSchema{},
		&BlueprintImportOutlineStageSchema{}, &BlueprintImportForeshadowingStageSchema{},
		&BlueprintGenerationCheckpointSchema{}, &VolumeSchema{}, &ChapterSchema{}, &ChapterSnapshotSchema{},
		&ChapterBranchSchema{}, &ChapterBranchCommitSchema{}, &ChapterStateSettlementSchema{}, &OperationTimingSchema{},
		&WorkflowRunSchema{}, &WorkflowStepSchema{}, &WorkflowReviewSchema{}, &WorkflowSnapshotSchema{}, &IdempotencyKeySchema{},
		&PlotGraphSnapshotSchema{}, &OriginalityAuditSchema{}, &VectorStoreSchema{},
		&ContentDependencySchema{}, &ChangeEventSchema{}, &PatchPlanSchema{}, &PatchItemSchema{}, &TaskQueueSchema{},
		&AgentReviewSessionSchema{}, &AgentReviewMessageSchema{}, &LLMProfileSchema{}, &AgentModelRouteSchema{}, &AgentSessionSchema{},
		&PromptPresetSchema{}, &GlossaryTermSchema{}, &BookRuleSchema{}, &ChapterImportSchema{}, &ChapterImportStageSchema{}, &ChapterJSONImportStageSchema{},
		&StoryResourceSchema{}, &StoryResourceChangeSchema{}, &SystemSettingSchema{}, &NotificationWebhookSchema{},
		&ChapterSummarySchema{}, &GraphSyncLogSchema{}, &AuditReportSchema{}, &NarrativeReviewSchema{}, &ReviewEvidenceInvalidationSchema{},
		&ReferenceBookChapterSchema{}, &ReferenceAnalysisJobSchema{},
		&SubplotSchema{}, &SubplotCheckpointSchema{}, &EmotionalArcEntrySchema{}, &CharacterInteractionSchema{},
		&RadarScanResultSchema{}, &GenreTemplateSchema{},
		&VolumeArcSummarySchema{}, &ChapterSimilarityLogSchema{}, &EntityProvenanceSchema{},
		&FanqieAccountSchema{}, &FanqieUploadSchema{},
	}
	if db.Dialector.Name() == "postgres" {
		models = append(models, &PlotElementSchema{})
	} else if db.Dialector.Name() == "sqlite" {
		models = append(models, &PlotElementSQLiteSchema{})
	}
	if err := migrator.AutoMigrate(models...); err != nil {
		return fmt.Errorf("gorm automigrate: %w", err)
	}
	if err := ensureIndexes(ctx, db); err != nil {
		return err
	}
	if logger != nil {
		logger.Info("database schema auto-migrated", zap.String("driver", db.Dialector.Name()))
	}
	return nil
}

func ensureIndexes(ctx context.Context, db *gorm.DB) error {
	statements := []string{
		`CREATE INDEX IF NOT EXISTS idx_projects_continuation_ref ON projects(continuation_ref_id) WHERE continuation_ref_id IS NOT NULL`,
		`CREATE INDEX IF NOT EXISTS idx_projects_owner_created ON projects(owner_id, created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_ref_book_chapters_ref_all ON reference_book_chapters(ref_id, chapter_no)`,
		`CREATE INDEX IF NOT EXISTS idx_task_queue_pending ON task_queue(priority DESC, scheduled_at ASC) WHERE status = 'pending'`,
		`CREATE INDEX IF NOT EXISTS idx_task_queue_project_status ON task_queue(project_id, status)`,
		`CREATE INDEX IF NOT EXISTS idx_task_queue_project_type ON task_queue(project_id, task_type)`,
		`CREATE INDEX IF NOT EXISTS idx_task_queue_status_completed ON task_queue(status, completed_at)`,
		`CREATE INDEX IF NOT EXISTS idx_task_queue_stale_execution ON task_queue(status, updated_at)
		 WHERE started_at IS NOT NULL AND status IN ('running', 'paused', 'cancelled')`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_task_queue_project_running ON task_queue(project_id)
		 WHERE project_id IS NOT NULL AND status = 'running'`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_task_queue_quality_pipeline_active ON task_queue(project_id)
		 WHERE task_type IN ('quality_full_recheck', 'narrative_long_review', 'volume_ai_cleanup')
		   AND status IN ('pending', 'running', 'paused')`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_task_queue_chapter_generation_active ON task_queue(project_id)
		 WHERE task_type IN ('chapter_generate', 'chapter_regenerate', 'generate_next_chapter', 'chapter_batch_generate')
		   AND status IN ('pending', 'running', 'paused')`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_llm_profiles_single_default ON llm_profiles(is_default) WHERE is_default = TRUE`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_agent_route_project ON agent_model_routes(agent_type, project_id) WHERE project_id IS NOT NULL`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_agent_route_global ON agent_model_routes(agent_type) WHERE project_id IS NULL`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_agent_session_project_writer_active ON agent_sessions(project_id)
		 WHERE task_type IN ('generate_chapter','batch_generate_chapter')
		   AND status IN ('starting','queued','running','syncing')`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_workflow_run_active ON workflow_runs(project_id) WHERE status = 'running'`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_workflow_step_run_key ON workflow_steps(run_id, step_key)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_reference_analysis_active ON reference_analysis_jobs(ref_id) WHERE status IN ('pending', 'running', 'paused')`,
		`CREATE INDEX IF NOT EXISTS idx_chapter_summaries_nosync ON chapter_summaries(project_id) WHERE qdrant_sync = FALSE`,
		`CREATE INDEX IF NOT EXISTS idx_vector_store_source_id ON vector_store(project_id, source_id)`,
		`CREATE INDEX IF NOT EXISTS idx_chapter_snapshots_chapter_created ON chapter_snapshots(chapter_id, created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_chapter_similarity_project ON chapter_similarity_log(project_id, chapter_id)`,
		`CREATE INDEX IF NOT EXISTS idx_operation_timings_project_operation_chapter
		 ON operation_timings(project_id, operation_type, chapter_num, started_at)`,
		`CREATE INDEX IF NOT EXISTS idx_operation_timings_project_running
		 ON operation_timings(project_id, started_at) WHERE status='running'`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_outlines_root_order ON outlines(project_id, level, order_num) WHERE source_ref_id IS NULL AND parent_id IS NULL`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_outlines_child_order ON outlines(project_id, level, parent_id, order_num) WHERE source_ref_id IS NULL AND parent_id IS NOT NULL`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_reference_outline_order ON outlines(project_id, source_ref_id, order_num) WHERE source_ref_id IS NOT NULL`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_prompt_presets_project_name ON prompt_presets(project_id, name) WHERE project_id IS NOT NULL`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_prompt_presets_global_name ON prompt_presets(name) WHERE project_id IS NULL`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_narrative_review_checkpoint_revision
		 ON narrative_reviews(project_id, scope_key, chapter_end, evidence_revision)`,
		`DROP INDEX IF EXISTS uq_narrative_review_checkpoint`,
	}
	for _, stmt := range statements {
		if err := db.WithContext(ctx).Exec(stmt).Error; err != nil {
			return fmt.Errorf("ensure database index %q: %w", stmt, err)
		}
	}
	return nil
}
