package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/novelbuilder/backend/internal/config"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/gateway"
	"github.com/novelbuilder/backend/internal/handlers"
	"github.com/novelbuilder/backend/internal/models"
	"github.com/novelbuilder/backend/internal/services"
	"github.com/novelbuilder/backend/internal/sessions"
	"github.com/novelbuilder/backend/internal/workflow"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

var version = "1.1.0"

func attachTaskSession(ctx context.Context, cfg map[string]interface{}, sessionID string) (context.Context, map[string]interface{}) {
	// Task settings live in the Go request context. Copy their non-secret
	// policies into the sidecar config so Go and Python calls use the same
	// frozen queue snapshot, including calls that do not require a session.
	policyConfig := services.LLMConfigWithProjectGenerationSettings(
		cfg, services.ProjectGenerationSettingsFromContext(ctx),
	)
	cloned := make(map[string]interface{}, len(policyConfig)+1)
	for key, value := range policyConfig {
		cloned[key] = value
	}
	if sessionID == "" {
		return ctx, cloned
	}
	cloned["session_id"] = sessionID
	return gateway.WithSessionID(ctx, sessionID), cloned
}

func main() {
	// Build a human-readable console logger (GVA style).
	encCfg := zap.NewProductionEncoderConfig()
	encCfg.EncodeTime = zapcore.TimeEncoderOfLayout("2006/01/02 - 15:04:05.000")
	encCfg.EncodeLevel = zapcore.CapitalLevelEncoder
	encCfg.EncodeCaller = zapcore.ShortCallerEncoder
	encCfg.ConsoleSeparator = " "
	logCore := zapcore.NewCore(
		zapcore.NewConsoleEncoder(encCfg),
		zapcore.AddSync(os.Stdout),
		zapcore.InfoLevel,
	)
	logger := zap.New(logCore, zap.AddCaller(), zap.AddStacktrace(zapcore.ErrorLevel))
	defer logger.Sync()

	// Load infrastructure config (env-vars only, no config files)
	cfg := config.Load()

	// Set Gin mode
	if cfg.Server.Mode == "release" {
		gin.SetMode(gin.ReleaseMode)
	}

	// Initialize database
	db, err := database.NewPool(cfg.Database, logger)
	if err != nil {
		logger.Fatal("failed to connect to database", zap.Error(err))
	}
	defer db.Close()
	if err := database.AutoMigrate(context.Background(), db.GORM(), logger); err != nil {
		logger.Fatal("failed to auto-migrate database schema", zap.Error(err))
	}
	taskWorkers := cfg.TaskQueue.Workers
	if taskWorkers < 1 {
		taskWorkers = 1
	}
	if strings.EqualFold(db.DriverName(), "sqlite") && taskWorkers > 1 {
		logger.Info("sqlite runtime detected; using a single task worker to avoid write-lock contention",
			zap.Int("configured_workers", taskWorkers))
		taskWorkers = 1
	}

	// Initialize Redis
	rdb, err := database.NewRedis(cfg.Redis, logger)
	if err != nil {
		logger.Fatal("failed to connect to redis", zap.Error(err))
	}
	if rdb != nil {
		defer rdb.Close()
	}
	sessionStore := sessions.NewStore(rdb, logger)

	// Bootstrap system settings: auto-generate encryption key on first run.
	// No ENCRYPTION_KEY env var is needed; the key is stored in system_settings.
	sysSettings := services.NewSystemSettingsService(db, logger)
	encryptionKey, err := sysSettings.BootstrapEncryptionKey(context.Background())
	if err != nil {
		logger.Fatal("failed to bootstrap encryption key", zap.Error(err))
	}
	if err := sysSettings.SyncDefaults(context.Background(), map[string]string{
		"quality.ai_fingerprint_guard": "enabled",
		"ai_score_threshold":           "60",
		"originality_threshold":        "0.7",
		"reward_density_reference":     "1.5",
		"hook_strength_threshold":      "0.55",
		"strict_review":                "true",
		"generation.context_policy":    "ledger-window-summary",
		"generation.default_language":  "zh-CN",
	}); err != nil {
		logger.Fatal("failed to sync default settings", zap.Error(err))
	}
	if err := sysSettings.SyncRuntimeSnapshot(context.Background(), map[string]string{
		"runtime.profile":                  cfg.App.Profile,
		"runtime.database_driver":          cfg.Database.Driver,
		"runtime.redis_enabled":            fmt.Sprintf("%t", rdb != nil),
		"runtime.session_store":            sessionStore.Mode(),
		"runtime.sidecar_url":              cfg.PythonSidecar.URL,
		"runtime.task_workers":             fmt.Sprintf("%d", taskWorkers),
		"runtime.llm_http_timeout_seconds": fmt.Sprintf("%d", cfg.LLM.HTTPTimeoutSeconds),
		"runtime.task_timeout_seconds":     fmt.Sprintf("%d", cfg.TaskQueue.TimeoutSeconds),
	}); err != nil {
		logger.Fatal("failed to sync runtime settings", zap.Error(err))
	}

	// All AI model config is stored in the database (llm_profiles table).
	// The frontend Settings → AI 模型配置 page manages these profiles.
	llmProfileService := services.NewLLMProfileService(db, encryptionKey, logger)
	agentRoutingService := services.NewAgentRoutingService(db, encryptionKey, logger)
	dshBridgeService := services.NewDSHBridgeService(db, fmt.Sprintf("http://127.0.0.1:%d/api/dsh-runtime/v1", cfg.Server.Port))
	agentRoutingService.SetDSHBridge(dshBridgeService)
	aiGateway := gateway.NewAIGateway(
		llmProfileService,
		agentRoutingService,
		rdb,
		logger,
		time.Duration(cfg.LLM.HTTPTimeoutSeconds)*time.Second,
	)

	// Initialize Workflow Engine
	wfEngine := workflow.NewEngine(db, logger, services.LockOperationTaskLease)

	// Initialize Services
	projectService := services.NewProjectService(db, db.GORM(), logger)
	userService := services.NewUserService(db, db.GORM(), logger)
	_, adminCreated, err := userService.BootstrapAdmin(
		context.Background(), cfg.Auth.Username, cfg.Auth.Password, !cfg.Auth.PasswordGenerated,
	)
	if err != nil {
		logger.Fatal("failed to bootstrap admin user", zap.Error(err))
	}
	if cfg.Auth.PasswordGenerated && adminCreated {
		logger.Warn("ADMIN_PASSWORD is not set; generated a temporary admin password for the new administrator",
			zap.String("admin_username", cfg.Auth.Username),
			zap.String("temporary_admin_password", cfg.Auth.Password))
	} else if cfg.Auth.PasswordGenerated {
		logger.Warn("ADMIN_PASSWORD is not set; retaining the existing administrator password",
			zap.String("admin_username", cfg.Auth.Username),
			zap.String("recovery", "set ADMIN_PASSWORD and restart to reset the bootstrap administrator password"))
	}
	sidecarTimeout := time.Duration(cfg.PythonSidecar.Timeout) * time.Second
	ragService := services.NewRAGService(db, cfg.PythonSidecar.URL, sidecarTimeout, logger)
	originalityService := services.NewOriginalityService(db, cfg.PythonSidecar.URL, logger)
	propagationService := services.NewEditPropagationService(db, aiGateway, rdb, ragService, logger)
	glossaryService := services.NewGlossaryService(db, logger)
	webhookService := services.NewWebhookService(db, encryptionKey, logger)
	chapterService := services.NewChapterService(db, rdb, aiGateway, wfEngine, ragService, originalityService, propagationService, glossaryService, webhookService, cfg.PythonSidecar.URL, logger)
	worldBibleService := services.NewWorldBibleService(db, aiGateway, logger)
	characterService := services.NewCharacterService(db, aiGateway, logger)
	outlineService := services.NewOutlineService(db, aiGateway, logger)
	foreshadowingService := services.NewForeshadowingService(db, logger)
	volumeService := services.NewVolumeService(db, logger)
	operationTimingService := services.NewOperationTimingService(db, logger)
	qualityService := services.NewQualityService(db, aiGateway, originalityService, logger, operationTimingService)
	referenceService := services.NewReferenceService(db, cfg.PythonSidecar.URL, ragService, logger)
	agentReviewService := services.NewAgentReviewService(db, aiGateway, logger)
	exportService := services.NewExportService(db, logger)
	promptPresetService := services.NewPromptPresetService(db, logger)
	taskQueueService := services.NewTaskQueueService(
		db,
		taskWorkers,
		cfg.TaskQueue.MaxRetries,
		logger,
		time.Duration(cfg.TaskQueue.TimeoutSeconds)*time.Second,
	)
	resourceLedgerService := services.NewResourceLedgerService(db, logger)

	// Sidecar proxy service (agent / graph / vector)
	sidecarService := services.NewSidecarService(cfg.PythonSidecar.URL, sidecarTimeout, logger)

	// ── New inkos-parity services ─────────────────────────────────────────────
	auditService := services.NewAuditService(db, cfg.PythonSidecar.URL, logger)
	bookRulesService := services.NewBookRulesService(db, cfg.PythonSidecar.URL, logger)
	importService := services.NewImportService(db, cfg.PythonSidecar.URL, logger)

	// ── Phase-2 feature services ──────────────────────────────────────────────
	analyticsService := services.NewAnalyticsService(db, logger)
	subplotService := services.NewSubplotService(db, logger)
	emotionalArcService := services.NewEmotionalArcService(db, logger)
	characterInteractionService := services.NewCharacterInteractionService(db, logger)
	radarService := services.NewRadarService(db, aiGateway, logger)
	genreTemplateService := services.NewGenreTemplateService(db, logger)
	if err := genreTemplateService.EnsureDefaults(context.Background()); err != nil {
		logger.Warn("failed to seed genre templates", zap.Error(err))
	}
	blueprintService := services.NewBlueprintService(
		db, aiGateway, wfEngine,
		worldBibleService, characterService, foreshadowingService,
		glossaryService, outlineService, referenceService,
		genreTemplateService, taskQueueService, logger,
	)

	// ── Deep reference analysis service (chunked, background) ────────────────
	// Must be created AFTER taskQueueService so it can register its handler.
	deepAnalysisService := services.NewReferenceDeepAnalysisService(
		db,
		cfg.PythonSidecar.URL,
		referenceService,
		characterService,
		outlineService,
		worldBibleService,
		taskQueueService,
		agentRoutingService,
		logger,
	)

	// ── Auto-Write background daemon ──────────────────────────────────────────────
	// Every minute, enqueue generate_next_chapter for each project with auto_write_enabled.
	serverCtx, serverCancel := context.WithCancel(context.Background())
	defer serverCancel()
	startAutoWriteScheduler(serverCtx, db, rdb, taskQueueService, logger)

	// Initialize Handler
	h := handlers.NewHandler(
		userService,
		aiGateway,
		projectService,
		blueprintService,
		chapterService,
		worldBibleService,
		characterService,
		outlineService,
		foreshadowingService,
		volumeService,
		qualityService,
		referenceService,
		ragService,
		wfEngine,
		agentReviewService,
		exportService,
		llmProfileService,
		propagationService,
		promptPresetService,
		glossaryService,
		taskQueueService,
		resourceLedgerService,
		webhookService,
		sidecarService,
		sysSettings,
		auditService,
		bookRulesService,
		importService,
		agentRoutingService,
		genreTemplateService,
		analyticsService,
		subplotService,
		emotionalArcService,
		characterInteractionService,
		radarService,
		deepAnalysisService,
		encryptionKey,
		logger,
	)

	// Register background task handlers.
	h.SetDSHBridge(dshBridgeService)
	taskQueueService.RegisterHandler(
		services.ReferenceContentMutationCleanupTaskType,
		referenceService.RunReferenceContentMutationCleanupTask,
	)
	postApproval := chapterPostApprovalCoordinator{
		quality: qualityService,
		queue:   taskQueueService,
		logger:  logger,
	}
	autoApproveChapterIfAllowed := func(
		ctx context.Context,
		projectID string,
		chapter *models.Chapter,
		report *models.QualityReport,
		runLongTermReview bool,
	) error {
		if chapter == nil {
			return nil
		}
		if chapter.ProjectID != "" && chapter.ProjectID != projectID {
			return fmt.Errorf("chapter %s does not belong to task project", chapter.ID)
		}
		if chapter.Status == "approved" {
			if chapter.PostProcessStatus != "" && chapter.PostProcessStatus != "completed" {
				return fmt.Errorf("approved chapter %s has incomplete post-processing", chapter.ID)
			}
			if !runLongTermReview {
				return nil
			}
			return postApproval.Run(ctx, projectID, chapter.ID)
		}
		if !models.ShortTermQualityReportPassesFinalizationAtRevision(
			report, chapter.Version, chapter.QualityReviewRevision,
		) {
			return nil
		}
		if wfEngine.IsStrictReview(ctx, projectID) {
			if chapter.Status == "pending_review" {
				return nil
			}
			return chapterService.SubmitReview(ctx, chapter.ID)
		}
		if err := chapterService.AutoApprove(ctx, chapter.ID, "auto-approved after passing generation quality gate"); err != nil {
			return err
		}
		if !runLongTermReview {
			return nil
		}
		return postApproval.Run(ctx, projectID, chapter.ID)
	}
	autoApproveIfAllowed := func(ctx context.Context, projectID string, chapter *models.Chapter, report *models.QualityReport) error {
		return autoApproveChapterIfAllowed(ctx, projectID, chapter, report, true)
	}
	batchAutoApproveIfAllowed := func(ctx context.Context, projectID string, chapter *models.Chapter, report *models.QualityReport) error {
		return autoApproveChapterIfAllowed(ctx, projectID, chapter, report, false)
	}
	qualityRecheckFinalizeDeferred := func(
		ctx context.Context,
		projectID string,
		chapter *models.Chapter,
		report *models.QualityReport,
	) error {
		if wfEngine.IsStrictReview(ctx, projectID) {
			if chapter.Status != "pending_review" {
				if err := chapterService.SubmitReview(ctx, chapter.ID); err != nil {
					return err
				}
			}
			return services.NonRetryableTaskError(fmt.Errorf(
				"chapter %d passed quality recheck and is awaiting manual approval",
				chapter.ChapterNum,
			))
		}
		return batchAutoApproveIfAllowed(ctx, projectID, chapter, report)
	}

	taskQueueService.RegisterHandler("narrative_long_review", func(ctx context.Context, task models.TaskQueueItem) error {
		if task.ProjectID == nil || *task.ProjectID == "" {
			return fmt.Errorf("narrative_long_review requires project_id")
		}
		var payload models.NarrativeReviewTaskPayload
		if len(task.Payload) > 0 {
			if err := json.Unmarshal(task.Payload, &payload); err != nil {
				return fmt.Errorf("narrative_long_review: parse payload: %w", err)
			}
		}
		settingsCtx, generationSettings, settingsLoaded, err := resolveTaskGenerationSettings(
			ctx, db, *task.ProjectID, payload.GenerationSettings,
		)
		if err != nil {
			return fmt.Errorf("narrative_long_review: %w", err)
		}
		ctx = settingsCtx
		payload.GenerationSettings = generationSettings
		if settingsLoaded {
			raw, err := json.Marshal(payload)
			if err != nil {
				return fmt.Errorf("narrative_long_review: encode generation settings checkpoint: %w", err)
			}
			if err := taskQueueService.CheckpointPayload(ctx, task.ID, raw); err != nil {
				return fmt.Errorf("narrative_long_review: persist generation settings checkpoint: %w", err)
			}
		}
		if payload.ChapterID != "" {
			_, err = qualityService.RunLongTermReviewsAfterProjectChapter(
				ctx, *task.ProjectID, payload.ChapterID,
			)
			return err
		}
		_, err = qualityService.RunLongTermReview(ctx, *task.ProjectID, payload.Request)
		return err
	})
	registerQualityRecheckHandler(db, taskQueueService, chapterService, qualityService, qualityRecheckFinalizeDeferred)
	registerVolumeAICleanupHandler(db, taskQueueService, chapterService, qualityService, operationTimingService)

	taskQueueService.RegisterHandler("blueprint_discuss", blueprintService.RunWorkshopDiscussion)
	taskQueueService.RegisterHandler("blueprint_generate", func(ctx context.Context, task models.TaskQueueItem) error {
		if task.ProjectID == nil || *task.ProjectID == "" {
			return fmt.Errorf("blueprint_generate requires project_id")
		}
		var payload models.BlueprintGenerateTaskPayload
		if len(task.Payload) > 0 {
			if err := json.Unmarshal(task.Payload, &payload); err != nil {
				return fmt.Errorf("blueprint_generate: parse payload: %w", err)
			}
		}
		if payload.BlueprintID == "" || payload.RunID == "" {
			return fmt.Errorf("blueprint_generate: missing blueprint_id or run_id")
		}
		settingsCtx, generationSettings, settingsLoaded, err := resolveTaskGenerationSettings(
			ctx, db, *task.ProjectID, payload.GenerationSettings,
		)
		if err != nil {
			return fmt.Errorf("blueprint_generate: %w", err)
		}
		ctx = settingsCtx
		payload.GenerationSettings = generationSettings
		if settingsLoaded {
			raw, err := json.Marshal(payload)
			if err != nil {
				return fmt.Errorf("blueprint_generate: encode generation settings checkpoint: %w", err)
			}
			if err := taskQueueService.CheckpointPayload(ctx, task.ID, raw); err != nil {
				return fmt.Errorf("blueprint_generate: persist generation settings checkpoint: %w", err)
			}
		}
		// The gateway owns the per-request timeout and the task queue owns the
		// overall deadline. A shorter nested timeout can expire while Mimo is
		// legitimately trying high -> medium -> low reasoning fallbacks.
		return blueprintService.RunGenerateTask(ctx, *task.ProjectID, payload.BlueprintID, payload.RunID, payload.Request)
	})

	registerSingleChapterTaskHandlers(
		db, taskQueueService, chapterService, qualityService, operationTimingService,
		agentRoutingService, autoApproveIfAllowed,
	)
	registerChapterBatchHandler(db, taskQueueService, chapterService, qualityService, operationTimingService, agentRoutingService, batchAutoApproveIfAllowed)

	// chapter_import_process: enqueued by ProcessChapterImport handler.
	// Runs the AI-assisted chapter-split and reverse-engineering pipeline for an import record.
	taskQueueService.RegisterHandler("chapter_import_process", func(ctx context.Context, task models.TaskQueueItem) error {
		var payload struct {
			ImportID           string                            `json:"import_id"`
			GenerationSettings *models.ProjectGenerationSettings `json:"generation_settings,omitempty"`
		}
		if len(task.Payload) > 0 {
			if err := json.Unmarshal(task.Payload, &payload); err != nil {
				return fmt.Errorf("chapter_import_process: parse payload: %w", err)
			}
		}
		if payload.ImportID == "" {
			return fmt.Errorf("chapter_import_process: missing import_id")
		}
		if task.ProjectID == nil || *task.ProjectID == "" {
			return fmt.Errorf("chapter_import_process requires project_id")
		}
		if _, err := importService.GetForProject(ctx, *task.ProjectID, payload.ImportID); err != nil {
			return fmt.Errorf("chapter_import_process: import does not belong to task project: %w", err)
		}
		settingsCtx, generationSettings, settingsLoaded, err := resolveTaskGenerationSettings(
			ctx, db, *task.ProjectID, payload.GenerationSettings,
		)
		if err != nil {
			return fmt.Errorf("chapter_import_process: %w", err)
		}
		ctx = settingsCtx
		payload.GenerationSettings = generationSettings
		if settingsLoaded {
			raw, err := json.Marshal(payload)
			if err != nil {
				return fmt.Errorf("chapter_import_process: encode generation settings checkpoint: %w", err)
			}
			if err := taskQueueService.CheckpointPayload(ctx, task.ID, raw); err != nil {
				return fmt.Errorf("chapter_import_process: persist generation settings checkpoint: %w", err)
			}
		}

		// Resolve LLM config at execution time only after artifact ownership has
		// been checked; credentials are never stored in the task payload.
		llmCfg, err := agentRoutingService.ResolveForAgent(ctx, "writer", *task.ProjectID)
		if err != nil {
			cause := fmt.Errorf("chapter_import_process: resolve writer model: %w", err)
			if ctx.Err() == nil {
				writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				stateErr := importService.MarkTaskFailure(
					writeCtx, *task.ProjectID, payload.ImportID, cause,
				)
				cancel()
				if stateErr != nil && !errors.Is(stateErr, services.ErrChapterImportStateChanged) {
					cause = errors.Join(cause, fmt.Errorf("mark chapter import routing failure: %w", stateErr))
				}
			}
			return cause
		}
		llmCfg = services.LLMConfigWithProjectGenerationSettings(llmCfg, *generationSettings)
		return importService.ProcessForProject(ctx, *task.ProjectID, payload.ImportID, llmCfg)
	})

	taskQueueService.RegisterHandler("reference_fetch_import", func(ctx context.Context, task models.TaskQueueItem) error {
		var payload struct {
			RefID      string   `json:"ref_id"`
			Site       string   `json:"site"`
			BookID     string   `json:"book_id"`
			Title      string   `json:"title"`
			Author     string   `json:"author"`
			ChapterIDs []string `json:"chapter_ids"`
		}
		if len(task.Payload) > 0 {
			if err := json.Unmarshal(task.Payload, &payload); err != nil {
				return fmt.Errorf("reference_fetch_import: parse payload: %w", err)
			}
		}
		if payload.RefID == "" || payload.Site == "" || payload.BookID == "" || len(payload.ChapterIDs) == 0 {
			return fmt.Errorf("reference_fetch_import: missing ref/site/book/chapters")
		}
		if task.ProjectID == nil || *task.ProjectID == "" {
			return fmt.Errorf("reference_fetch_import requires project_id")
		}
		ref, err := referenceService.Get(ctx, payload.RefID)
		if err != nil {
			return fmt.Errorf("reference_fetch_import: load reference: %w", err)
		}
		if ref == nil || ref.ProjectID != *task.ProjectID {
			return fmt.Errorf("reference_fetch_import: reference does not belong to task project")
		}
		return h.RunReferenceDownload(ctx, payload.RefID, cfg.PythonSidecar.URL, payload.Site, payload.BookID, payload.Title, payload.Author, payload.ChapterIDs)
	})

	taskQueueService.RegisterHandler("reference_analyze", func(ctx context.Context, task models.TaskQueueItem) error {
		var payload struct {
			RefID string `json:"ref_id"`
		}
		if len(task.Payload) > 0 {
			if err := json.Unmarshal(task.Payload, &payload); err != nil {
				return fmt.Errorf("reference_analyze: parse payload: %w", err)
			}
		}
		if payload.RefID == "" {
			return fmt.Errorf("reference_analyze: missing ref_id")
		}
		if task.ProjectID == nil || *task.ProjectID == "" {
			return fmt.Errorf("reference_analyze requires project_id")
		}
		ref, err := referenceService.Get(ctx, payload.RefID)
		if err != nil {
			return fmt.Errorf("reference_analyze: load reference: %w", err)
		}
		if ref == nil || ref.ProjectID != *task.ProjectID {
			return fmt.Errorf("reference_analyze: reference does not belong to task project")
		}
		return h.RunReferenceAnalyze(ctx, payload.RefID)
	})
	taskQueueService.RegisterHandler("external_data_cleanup", services.NewExternalDataCleanupHandler(db, ragService, sidecarService))

	taskQueueService.RegisterHandler("rag_rebuild", func(ctx context.Context, task models.TaskQueueItem) error {
		if task.ProjectID == nil || *task.ProjectID == "" {
			return fmt.Errorf("rag_rebuild requires project_id")
		}
		if !deploymentProfileSupportsVectorStore(cfg.App.Profile) {
			payload := json.RawMessage(`{"rebuilt_sources":0,"skipped":"vector_store_disabled"}`)
			if err := taskQueueService.CheckpointPayload(ctx, task.ID, payload); err != nil {
				return fmt.Errorf("rag_rebuild: persist disabled result: %w", err)
			}
			return nil
		}
		rebuilt, err := referenceService.RebuildProject(ctx, *task.ProjectID)
		if err != nil {
			return err
		}
		payload, err := json.Marshal(map[string]int{"rebuilt_sources": rebuilt})
		if err != nil {
			return fmt.Errorf("rag_rebuild: encode result: %w", err)
		}
		if err := taskQueueService.CheckpointPayload(ctx, task.ID, payload); err != nil {
			return fmt.Errorf("rag_rebuild: persist result: %w", err)
		}
		return nil
	})

	taskQueueService.RegisterHandler("graph_sync", func(ctx context.Context, task models.TaskQueueItem) error {
		if task.ProjectID == nil || *task.ProjectID == "" {
			return fmt.Errorf("graph_sync requires project_id")
		}
		if err := services.CheckOperationTaskLease(ctx, db, *task.ProjectID); err != nil {
			return err
		}
		return sidecarService.SyncProjectGraph(ctx, *task.ProjectID)
	})

	taskQueueService.RegisterHandler("vector_rebuild", func(ctx context.Context, task models.TaskQueueItem) error {
		if task.ProjectID == nil || *task.ProjectID == "" {
			return fmt.Errorf("vector_rebuild requires project_id")
		}
		var payload models.VectorRebuildTaskPayload
		if len(task.Payload) > 0 {
			if err := json.Unmarshal(task.Payload, &payload); err != nil {
				return fmt.Errorf("vector_rebuild: parse payload: %w", err)
			}
		}
		// Force is an enqueue policy: it creates a fresh maintenance task instead
		// of reusing a pending rebuild. Every execution is already a complete,
		// revision-staged rebuild and therefore has the same safe write path.
		if !deploymentProfileSupportsVectorStore(cfg.App.Profile) {
			result, err := json.Marshal(map[string]interface{}{
				"rebuilt_sources": 0, "force": payload.Force, "skipped": "vector_store_disabled",
			})
			if err != nil {
				return fmt.Errorf("vector_rebuild: encode disabled result: %w", err)
			}
			if err := taskQueueService.CheckpointPayload(ctx, task.ID, result); err != nil {
				return fmt.Errorf("vector_rebuild: persist disabled result: %w", err)
			}
			return nil
		}
		rebuilt, err := referenceService.RebuildProject(ctx, *task.ProjectID)
		if err != nil {
			return err
		}
		result, err := json.Marshal(map[string]interface{}{
			"rebuilt_sources": rebuilt, "force": payload.Force,
		})
		if err != nil {
			return fmt.Errorf("vector_rebuild: encode result: %w", err)
		}
		if err := taskQueueService.CheckpointPayload(ctx, task.ID, result); err != nil {
			return fmt.Errorf("vector_rebuild: persist result: %w", err)
		}
		return nil
	})

	// generate_chapter_outlines: enqueued by GenerateChapterOutlines handler.
	// Generates chapter outlines for a specific volume in batches.
	// Auto-chains: after completing one batch, enqueues next batch if chapters remain.
	taskQueueService.RegisterHandler("generate_chapter_outlines", func(ctx context.Context, task models.TaskQueueItem) error {
		if task.ProjectID == nil || *task.ProjectID == "" {
			return fmt.Errorf("generate_chapter_outlines requires project_id")
		}

		var payload models.ChapterOutlineGenerateTaskPayload
		if len(task.Payload) > 0 {
			if err := json.Unmarshal(task.Payload, &payload); err != nil {
				return fmt.Errorf("generate_chapter_outlines: parse payload: %w", err)
			}
		}
		if payload.VolumeNum <= 0 {
			return fmt.Errorf("generate_chapter_outlines: invalid volume_num")
		}
		if payload.BatchSize <= 0 {
			payload.BatchSize = 10
		}
		if payload.BatchSize > services.MaxChapterOutlineBatchSize {
			return fmt.Errorf("generate_chapter_outlines: batch_size must not exceed %d", services.MaxChapterOutlineBatchSize)
		}
		if payload.RepairExistingChapters {
			if payload.StartChapter == 0 && payload.ResolvedStartChapter == 0 {
				return fmt.Errorf("generate_chapter_outlines: repair_existing_chapters requires start_chapter")
			}
			if !payload.PreserveSuffix {
				return fmt.Errorf("generate_chapter_outlines: repair_existing_chapters requires preserve_suffix")
			}
			if payload.ChainVolumes {
				return fmt.Errorf("generate_chapter_outlines: repair_existing_chapters cannot chain volumes")
			}
		}
		payload.BatchSize = effectiveChapterOutlineBatchSize(payload.BatchSize, payload.ChainVolumes)
		settingsCtx, generationSettings, settingsLoaded, err := resolveTaskGenerationSettings(
			ctx, db, *task.ProjectID, payload.GenerationSettings,
		)
		if err != nil {
			return fmt.Errorf("generate_chapter_outlines: %w", err)
		}
		ctx = settingsCtx
		payload.GenerationSettings = generationSettings
		if settingsLoaded {
			raw, err := json.Marshal(payload)
			if err != nil {
				return fmt.Errorf("generate_chapter_outlines: encode generation settings checkpoint: %w", err)
			}
			if err := taskQueueService.CheckpointPayload(ctx, task.ID, raw); err != nil {
				return fmt.Errorf("generate_chapter_outlines: persist generation settings checkpoint: %w", err)
			}
		}

		// Resolve the volume before the external call so malformed regeneration
		// ranges and already-written prose fail without spending model tokens.
		var volStart, volEnd int
		if err := db.QueryRow(ctx,
			`SELECT chapter_start, chapter_end FROM volumes WHERE project_id = $1 AND volume_num = $2`,
			*task.ProjectID, payload.VolumeNum).Scan(&volStart, &volEnd); err != nil {
			return fmt.Errorf("load outline volume range: %w", err)
		}
		if volStart <= 0 || volEnd < volStart {
			return fmt.Errorf("generate_chapter_outlines: volume has an invalid chapter range")
		}
		if payload.StartChapter > 0 {
			if payload.StartChapter < volStart || payload.StartChapter > volEnd {
				return fmt.Errorf("generate_chapter_outlines: start_chapter must be between %d and %d", volStart, volEnd)
			}
			var writtenChapters int
			if err := db.QueryRow(ctx,
				`SELECT COUNT(*) FROM chapters
				 WHERE project_id=$1 AND chapter_num BETWEEN $2 AND $3`,
				*task.ProjectID, payload.StartChapter, volEnd).Scan(&writtenChapters); err != nil {
				return fmt.Errorf("check written chapters before outline regeneration: %w", err)
			}
			if writtenChapters > 0 && !payload.RepairExistingChapters {
				return fmt.Errorf("generate_chapter_outlines: cannot rewrite outlines from chapter %d because %d chapters in that range already have prose", payload.StartChapter, writtenChapters)
			}
		}
		if payload.PreserveSuffix {
			if payload.StartChapter == 0 {
				return fmt.Errorf("generate_chapter_outlines: preserve_suffix requires start_chapter")
			}
			if payload.ChainVolumes {
				return fmt.Errorf("generate_chapter_outlines: preserve_suffix cannot chain volumes")
			}
			var outlineCount int
			if err := db.QueryRow(ctx,
				`SELECT COUNT(DISTINCT order_num) FROM outlines
				 WHERE project_id=$1 AND level='chapter' AND source_ref_id IS NULL
				   AND order_num BETWEEN $2 AND $3`,
				*task.ProjectID, volStart, volEnd,
			).Scan(&outlineCount); err != nil {
				return fmt.Errorf("check complete outline volume before in-place repair: %w", err)
			}
			if outlineCount != volEnd-volStart+1 {
				return fmt.Errorf("generate_chapter_outlines: preserve_suffix requires a complete volume outline")
			}
		}

		// Resolve an automatic chain item once and checkpoint the immutable range
		// before calling the provider. A retry after a successful DB commit must
		// finish this same batch (or observe it as committed), not move to the next
		// gap under the old task's attempt budget.
		if payload.ResolvedStartChapter == 0 || payload.ResolvedEndChapter == 0 {
			resolvedStart := payload.StartChapter
			var existing []int
			if resolvedStart == 0 {
				rows, err := db.Query(ctx,
					`SELECT order_num FROM outlines
					 WHERE project_id=$1 AND level='chapter' AND source_ref_id IS NULL
					   AND order_num BETWEEN $2 AND $3 ORDER BY order_num`,
					*task.ProjectID, volStart, volEnd)
				if err != nil {
					return fmt.Errorf("load existing outline range: %w", err)
				}
				existing = make([]int, 0)
				for rows.Next() {
					var chapterNum int
					if err := rows.Scan(&chapterNum); err != nil {
						rows.Close()
						return fmt.Errorf("scan existing outline range: %w", err)
					}
					existing = append(existing, chapterNum)
				}
				if err := rows.Err(); err != nil {
					rows.Close()
					return fmt.Errorf("read existing outline range: %w", err)
				}
				rows.Close()
				resolvedStart = firstMissingChapterOutline(volStart, volEnd, existing)
			}
			if resolvedStart > volEnd {
				return fmt.Errorf("generate_chapter_outlines: volume has no missing chapter outlines")
			}
			payload.ResolvedStartChapter = resolvedStart
			payload.ResolvedEndChapter = min(resolvedStart+payload.BatchSize-1, volEnd)
			if payload.StartChapter == 0 {
				payload.ResolvedEndChapter = automaticChapterOutlineBatchEnd(
					resolvedStart, payload.ResolvedEndChapter, existing,
				)
			}
			var resolvedAt time.Time
			if err := db.QueryRow(ctx, `SELECT CURRENT_TIMESTAMP`).Scan(&resolvedAt); err != nil {
				return fmt.Errorf("resolve outline batch timestamp: %w", err)
			}
			payload.ResolvedAt = &resolvedAt
			raw, err := json.Marshal(payload)
			if err != nil {
				return fmt.Errorf("encode pinned outline batch: %w", err)
			}
			if err := taskQueueService.CheckpointPayload(ctx, task.ID, raw); err != nil {
				return fmt.Errorf("checkpoint pinned outline batch: %w", err)
			}
		}
		if payload.ResolvedStartChapter < volStart || payload.ResolvedEndChapter > volEnd ||
			payload.ResolvedEndChapter < payload.ResolvedStartChapter {
			return fmt.Errorf("generate_chapter_outlines: invalid pinned range %d-%d",
				payload.ResolvedStartChapter, payload.ResolvedEndChapter)
		}
		if payload.ResolvedAt == nil || payload.ResolvedAt.IsZero() {
			return fmt.Errorf("generate_chapter_outlines: pinned range is missing its source timestamp")
		}
		var writtenInPinnedRange int
		if err := db.QueryRow(ctx,
			`SELECT COUNT(*) FROM chapters
			 WHERE project_id=$1 AND chapter_num BETWEEN $2 AND $3`,
			*task.ProjectID, payload.ResolvedStartChapter, payload.ResolvedEndChapter,
		).Scan(&writtenInPinnedRange); err != nil {
			return fmt.Errorf("check prose in pinned outline range: %w", err)
		}
		if writtenInPinnedRange > 0 && !payload.RepairExistingChapters {
			return fmt.Errorf("generate_chapter_outlines: pinned range %d-%d contains %d written chapters and is not an explicit repair task",
				payload.ResolvedStartChapter, payload.ResolvedEndChapter, writtenInPinnedRange)
		}

		pinnedSize := payload.ResolvedEndChapter - payload.ResolvedStartChapter + 1
		var pinnedCount, committedCount int
		if err := db.QueryRow(ctx,
			`SELECT COUNT(DISTINCT order_num),
			        COUNT(DISTINCT CASE WHEN updated_at >= $4 THEN order_num END)
			 FROM outlines
			 WHERE project_id=$1 AND level='chapter' AND source_ref_id IS NULL
			   AND order_num BETWEEN $2 AND $3`,
			*task.ProjectID, payload.ResolvedStartChapter, payload.ResolvedEndChapter,
			*payload.ResolvedAt,
		).Scan(&pinnedCount, &committedCount); err != nil {
			return fmt.Errorf("count pinned outline batch: %w", err)
		}
		if !payload.BatchCommitted && committedCount == pinnedSize {
			payload.BatchCommitted = true
			raw, err := json.Marshal(payload)
			if err != nil {
				return fmt.Errorf("encode recovered outline batch: %w", err)
			}
			if err := taskQueueService.CheckpointPayload(ctx, task.ID, raw); err != nil {
				return fmt.Errorf("checkpoint recovered outline batch: %w", err)
			}
		}

		// Generate one batch
		if !payload.BatchCommitted {
			generateStart := payload.StartChapter
			generateSize := pinnedSize
			if generateStart == 0 {
				// Automatic mode chooses the first gap itself. Because outline writes
				// are atomic, this is either the pinned start or a fully committed range.
				generateSize = payload.ResolvedEndChapter - payload.ResolvedStartChapter + 1
			}
			if err := blueprintService.GenerateChapterOutlines(
				ctx, *task.ProjectID, payload.VolumeNum, generateSize, generateStart,
				payload.PreserveSuffix, payload.RepairExistingChapters,
			); err != nil {
				return err
			}
			if err := db.QueryRow(ctx,
				`SELECT COUNT(DISTINCT order_num),
				        COUNT(DISTINCT CASE WHEN updated_at >= $4 THEN order_num END)
				 FROM outlines
				 WHERE project_id=$1 AND level='chapter' AND source_ref_id IS NULL
				   AND order_num BETWEEN $2 AND $3`,
				*task.ProjectID, payload.ResolvedStartChapter, payload.ResolvedEndChapter,
				*payload.ResolvedAt,
			).Scan(&pinnedCount, &committedCount); err != nil {
				return fmt.Errorf("verify pinned outline batch: %w", err)
			}
			if pinnedCount != pinnedSize || committedCount != pinnedSize {
				return fmt.Errorf("generate_chapter_outlines: pinned range %d-%d is incomplete (present %d/%d, committed %d/%d)",
					payload.ResolvedStartChapter, payload.ResolvedEndChapter, pinnedCount, pinnedSize, committedCount, pinnedSize)
			}
			payload.BatchCommitted = true
			raw, err := json.Marshal(payload)
			if err != nil {
				return fmt.Errorf("encode committed outline batch: %w", err)
			}
			if err := taskQueueService.CheckpointPayload(ctx, task.ID, raw); err != nil {
				return fmt.Errorf("checkpoint committed outline batch: %w", err)
			}
		}

		// After successful generation, check if more chapters remain in this volume.
		totalChapters := volEnd - volStart + 1
		var existingCount int
		if err := db.QueryRow(ctx,
			`SELECT COUNT(DISTINCT order_num) FROM outlines
				 WHERE project_id = $1 AND level = 'chapter' AND source_ref_id IS NULL
				 AND order_num >= $2 AND order_num <= $3`,
			*task.ProjectID, volStart, volEnd).Scan(&existingCount); err != nil {
			return fmt.Errorf("count generated outlines for chaining: %w", err)
		}

		remaining := totalChapters - existingCount
		// Explicit repair tasks walk a pinned range even when the old suffix is
		// intentionally preserved. Ordinary preserve-suffix calls remain single
		// batch operations for backwards compatibility.
		if payload.PreserveSuffix && payload.RepairExistingChapters {
			if nextPayloadValue, ok := nextChapterOutlineRepairPayload(payload, volEnd); ok {
				notBefore := time.Now().Add(chapterOutlineChainCooldown)
				nextPayload, err := json.Marshal(nextPayloadValue)
				if err != nil {
					return fmt.Errorf("encode next repair outline batch payload: %w", err)
				}
				if _, _, enqErr := taskQueueService.EnqueueProjectFollowup(ctx, task.ID, models.CreateTaskRequest{
					ProjectID: *task.ProjectID, TaskType: "generate_chapter_outlines",
					Payload: nextPayload, Priority: 5, NotBefore: &notBefore,
				}); enqErr != nil {
					return fmt.Errorf("enqueue next repair outline batch: %w", enqErr)
				}
				logger.Info("auto-enqueued next repair outline batch",
					zap.String("project_id", *task.ProjectID), zap.Int("volume_num", payload.VolumeNum),
					zap.Int("next_start", nextPayloadValue.StartChapter))
			}
			return nil
		}
		if payload.PreserveSuffix {
			return nil
		}
		if remaining > 0 {
			// More chapters remain: enqueue next batch (auto-continue from where we left off)
			notBefore := time.Now().Add(chapterOutlineChainCooldown)
			nextStart := 0
			if payload.RepairExistingChapters {
				nextStart = payload.ResolvedEndChapter + 1
			}
			if nextStart > volEnd {
				return nil
			}
			nextPayload, err := json.Marshal(models.ChapterOutlineGenerateTaskPayload{
				VolumeNum: payload.VolumeNum, BatchSize: payload.BatchSize,
				StartChapter: nextStart, ChainVolumes: payload.ChainVolumes,
				PreserveSuffix:         payload.PreserveSuffix,
				RepairExistingChapters: payload.RepairExistingChapters,
				GenerationSettings:     payload.GenerationSettings,
			})
			if err != nil {
				return fmt.Errorf("encode next outline batch payload: %w", err)
			}
			_, reused, enqErr := taskQueueService.EnqueueProjectFollowup(ctx, task.ID, models.CreateTaskRequest{
				ProjectID: *task.ProjectID,
				TaskType:  "generate_chapter_outlines",
				Payload:   nextPayload,
				Priority:  5,
				NotBefore: &notBefore,
			})
			if enqErr != nil {
				return fmt.Errorf("enqueue next outline batch: %w", enqErr)
			}
			logger.Info("auto-enqueued next chapter outline batch",
				zap.String("project_id", *task.ProjectID),
				zap.Int("volume_num", payload.VolumeNum),
				zap.Int("remaining", remaining),
				zap.Bool("reused", reused))
		} else {
			logger.Info("chapter outline generation complete for volume",
				zap.String("project_id", *task.ProjectID),
				zap.Int("volume_num", payload.VolumeNum),
				zap.Int("total_chapters", totalChapters))
			if payload.ChainVolumes {
				var nextVolumeNum int
				nextErr := db.QueryRow(ctx,
					`SELECT v.volume_num
					 FROM volumes v
					 WHERE v.project_id=$1 AND v.volume_num>$2
					   AND (v.chapter_end-v.chapter_start+1) > (
					     SELECT COUNT(DISTINCT o.order_num) FROM outlines o
					     WHERE o.project_id=v.project_id AND o.level='chapter' AND o.source_ref_id IS NULL
					       AND o.order_num BETWEEN v.chapter_start AND v.chapter_end
					   )
					 ORDER BY v.volume_num LIMIT 1`,
					*task.ProjectID, payload.VolumeNum).Scan(&nextVolumeNum)
				if nextErr == nil {
					notBefore := time.Now().Add(chapterOutlineChainCooldown)
					nextPayload, err := json.Marshal(models.ChapterOutlineGenerateTaskPayload{
						VolumeNum: nextVolumeNum, BatchSize: payload.BatchSize, ChainVolumes: true,
						GenerationSettings: payload.GenerationSettings,
					})
					if err != nil {
						return fmt.Errorf("encode next volume outline payload: %w", err)
					}
					_, reused, enqErr := taskQueueService.EnqueueProjectFollowup(ctx, task.ID, models.CreateTaskRequest{
						ProjectID: *task.ProjectID,
						TaskType:  "generate_chapter_outlines",
						Payload:   nextPayload,
						Priority:  5,
						NotBefore: &notBefore,
					})
					if enqErr != nil {
						return fmt.Errorf("enqueue next volume outline generation: %w", enqErr)
					}
					logger.Info("auto-enqueued next volume outline generation",
						zap.String("project_id", *task.ProjectID),
						zap.Int("volume_num", nextVolumeNum),
						zap.Bool("reused", reused))
				} else if !errors.Is(nextErr, database.ErrNoRows) {
					return fmt.Errorf("find next incomplete volume: %w", nextErr)
				}
			}
		}

		return nil
	})

	// Queue recovery work only after its handler is registered. Starting the
	// worker pool below then makes interrupted imports and reference resets
	// resumable without letting a pending source re-enter generation as stale canon.
	if err := referenceService.RecoverReferenceBundleImports(context.Background()); err != nil {
		logger.Warn("failed to recover expired reference bundle imports", zap.Error(err))
	}
	if err := referenceService.RecoverReferenceContentMutationCleanups(context.Background()); err != nil {
		logger.Warn("failed to recover pending reference content cleanups", zap.Error(err))
	}

	// Start the worker pool only after every handler is registered. Starting it
	// earlier can pick up pending rows and mark them failed before their handler
	// exists.
	taskQueueService.Start()
	defer taskQueueService.Stop()
	go func() {
		initialDelay := time.NewTimer(5 * time.Second)
		defer initialDelay.Stop()
		select {
		case <-serverCtx.Done():
			return
		case <-initialDelay.C:
		}
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			recoveryCtx, cancel := context.WithTimeout(serverCtx, 30*time.Second)
			if err := h.RecoverAgentSessionMonitors(recoveryCtx); err != nil {
				logger.Warn("failed to recover agent session monitors", zap.Error(err))
			}
			cancel()
			select {
			case <-serverCtx.Done():
				return
			case <-ticker.C:
			}
		}
	}()

	runHTTPServer(cfg, logger, h, userService, sessionStore, rdb != nil)
}
