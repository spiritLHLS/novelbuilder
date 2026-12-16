package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
	"github.com/novelbuilder/backend/internal/gateway"
	"github.com/novelbuilder/backend/internal/models"
	"github.com/novelbuilder/backend/internal/services"
	"github.com/novelbuilder/backend/internal/workflow"
	"go.uber.org/zap"
)

type Handler struct {
	users                 *services.UserService
	dshBridge             *services.DSHBridgeService
	ai                    *gateway.AIGateway
	projects              *services.ProjectService
	blueprints            *services.BlueprintService
	chapters              *services.ChapterService
	worldBibles           *services.WorldBibleService
	characters            *services.CharacterService
	outlines              *services.OutlineService
	foreshadowings        *services.ForeshadowingService
	volumes               *services.VolumeService
	quality               *services.QualityService
	references            *services.ReferenceService
	rag                   *services.RAGService
	workflow              *workflow.Engine
	agentReview           *services.AgentReviewService
	export                *services.ExportService
	llmProfiles           *services.LLMProfileService
	propagation           *services.EditPropagationService
	promptPresets         *services.PromptPresetService
	glossary              *services.GlossaryService
	taskQueue             *services.TaskQueueService
	resourceLedger        *services.ResourceLedgerService
	webhooks              *services.WebhookService
	sidecar               *services.SidecarService
	systemSettings        *services.SystemSettingsService
	audit                 *services.AuditService
	bookRules             *services.BookRulesService
	imports               *services.ImportService
	agentRouting          *services.AgentRoutingService
	genreTemplates        *services.GenreTemplateService
	analytics             *services.AnalyticsService
	subplots              *services.SubplotService
	emotionalArcs         *services.EmotionalArcService
	characterInteractions *services.CharacterInteractionService
	radar                 *services.RadarService
	deepAnalysis          *services.ReferenceDeepAnalysisService
	encryptionKey         string
	logger                *zap.Logger

	// agentSessionMonitors prevents repeated recovery sweeps from attaching more
	// than one poller to the same durable session in this backend process.
	agentSessionMonitors sync.Map // sessionID -> struct{}
}

func bindOptionalJSON(c *gin.Context, dst interface{}) bool {
	if err := c.ShouldBindJSON(dst); err != nil && !errors.Is(err, io.EOF) {
		c.JSON(400, gin.H{"error": err.Error()})
		return false
	}
	return true
}

// queueProjectGraphSync keeps at most one waiting full-sync task per project.
// If a sync is already running, one pending task is still allowed so edits made
// after its snapshot are not lost.
func (h *Handler) queueProjectGraphSync(ctx context.Context, projectID string) (*models.TaskQueueItem, error) {
	taskID, _, err := h.taskQueue.EnqueueCoalescedPendingProjectTask(ctx, models.CreateTaskRequest{
		ProjectID:   projectID,
		TaskType:    "graph_sync",
		Payload:     json.RawMessage(`{}`),
		Priority:    3,
		MaxAttempts: 3,
	})
	if err != nil {
		return nil, err
	}
	task, err := h.taskQueue.Get(ctx, taskID)
	if err != nil {
		return nil, err
	}
	if task == nil {
		return nil, fmt.Errorf("coalesced graph sync task %s was not found", taskID)
	}
	return task, nil
}

func (h *Handler) queueProjectGraphSyncBestEffort(ctx context.Context, projectID string) {
	if strings.TrimSpace(projectID) == "" {
		return
	}
	if _, err := h.queueProjectGraphSync(ctx, projectID); err != nil {
		h.logger.Warn("could not queue project graph sync",
			zap.String("project_id", projectID), zap.Error(err))
	}
}

func (h *Handler) queueProjectRAGRebuildBestEffort(ctx context.Context, projectID string) (string, string, error) {
	if strings.TrimSpace(projectID) == "" {
		return "", "skipped", nil
	}
	taskID, reused, err := h.taskQueue.EnqueueCoalescedPendingProjectTask(ctx, models.CreateTaskRequest{
		ProjectID:   projectID,
		TaskType:    "rag_rebuild",
		Payload:     json.RawMessage(`{}`),
		Priority:    3,
		MaxAttempts: 3,
	})
	if err != nil {
		h.logger.Warn("could not queue project RAG rebuild",
			zap.String("project_id", projectID), zap.Error(err))
		return "", "enqueue_failed", err
	}
	if reused {
		task, getErr := h.taskQueue.Get(ctx, taskID)
		if getErr != nil {
			return "", "enqueue_failed", getErr
		}
		if task != nil && task.Status == "paused" {
			return taskID, "paused", nil
		}
	}
	return taskID, "queued", nil
}

func NewHandler(
	users *services.UserService,
	ai *gateway.AIGateway,
	projects *services.ProjectService,
	blueprints *services.BlueprintService,
	chapters *services.ChapterService,
	worldBibles *services.WorldBibleService,
	characters *services.CharacterService,
	outlines *services.OutlineService,
	foreshadowings *services.ForeshadowingService,
	volumes *services.VolumeService,
	quality *services.QualityService,
	references *services.ReferenceService,
	rag *services.RAGService,
	wf *workflow.Engine,
	agentReview *services.AgentReviewService,
	export *services.ExportService,
	llmProfiles *services.LLMProfileService,
	propagation *services.EditPropagationService,
	promptPresets *services.PromptPresetService,
	glossary *services.GlossaryService,
	taskQueue *services.TaskQueueService,
	resourceLedger *services.ResourceLedgerService,
	webhooks *services.WebhookService,
	sidecar *services.SidecarService,
	systemSettings *services.SystemSettingsService,
	audit *services.AuditService,
	bookRules *services.BookRulesService,
	imports *services.ImportService,
	agentRouting *services.AgentRoutingService,
	genreTemplates *services.GenreTemplateService,
	analytics *services.AnalyticsService,
	subplots *services.SubplotService,
	emotionalArcs *services.EmotionalArcService,
	characterInteractions *services.CharacterInteractionService,
	radar *services.RadarService,
	deepAnalysis *services.ReferenceDeepAnalysisService,
	encryptionKey string,
	logger *zap.Logger,
) *Handler {
	return &Handler{
		users:                 users,
		ai:                    ai,
		projects:              projects,
		blueprints:            blueprints,
		chapters:              chapters,
		worldBibles:           worldBibles,
		characters:            characters,
		outlines:              outlines,
		foreshadowings:        foreshadowings,
		volumes:               volumes,
		quality:               quality,
		references:            references,
		rag:                   rag,
		workflow:              wf,
		agentReview:           agentReview,
		export:                export,
		llmProfiles:           llmProfiles,
		propagation:           propagation,
		promptPresets:         promptPresets,
		glossary:              glossary,
		taskQueue:             taskQueue,
		resourceLedger:        resourceLedger,
		webhooks:              webhooks,
		sidecar:               sidecar,
		systemSettings:        systemSettings,
		audit:                 audit,
		bookRules:             bookRules,
		imports:               imports,
		agentRouting:          agentRouting,
		genreTemplates:        genreTemplates,
		analytics:             analytics,
		subplots:              subplots,
		emotionalArcs:         emotionalArcs,
		characterInteractions: characterInteractions,
		radar:                 radar,
		deepAnalysis:          deepAnalysis,
		encryptionKey:         encryptionKey,
		logger:                logger,
	}
}

// RegisterRoutes wires all API routes onto r.
// Pass authMiddleware to require authentication on all routes except
// the public auth endpoints (login/logout) which must be registered separately.
func (h *Handler) RegisterRoutes(r *gin.Engine, authMiddleware ...gin.HandlerFunc) {
	api := r.Group("/api")
	api.GET("/health", h.Health)
	if len(authMiddleware) > 0 {
		api.Use(authMiddleware...)
		api.Use(h.AuthorizeAPI)
	}

	api.GET("/users", h.ListUsers)
	api.POST("/users", h.CreateUser)
	api.GET("/users/:id", h.GetUser)
	api.PUT("/users/:id", h.UpdateUser)
	api.DELETE("/users/:id", h.DeleteUser)

	api.GET("/projects", h.ListProjects)
	api.POST("/projects", h.CreateProject)
	api.GET("/projects/:id", h.GetProject)
	api.PUT("/projects/:id", h.UpdateProject)
	api.DELETE("/projects/:id", h.DeleteProject)
	api.GET("/projects/:id/generation-settings", h.GetProjectGenerationSettings)
	api.PUT("/projects/:id/generation-settings", h.UpdateProjectGenerationSettings)
	api.POST("/projects/:id/state/:action", h.UpdateProjectState)
	api.POST("/projects/:id/evaluation/stateless-chat", h.StatelessEvaluationChat)

	api.GET("/projects/:id/blueprint/workshop", h.GetBlueprintWorkshop)
	api.PUT("/projects/:id/blueprint/workshop", h.SaveBlueprintWorkshop)
	api.POST("/projects/:id/blueprint/workshop/discuss", h.DiscussBlueprint)
	api.POST("/projects/:id/blueprint/workshop/publish", h.PublishWorkshopVolume)
	api.POST("/projects/:id/blueprint/generate", h.GenerateBlueprint)
	api.GET("/projects/:id/blueprint", h.GetBlueprint)
	api.GET("/projects/:id/blueprint/template", h.ExportBlueprintTemplate)
	api.GET("/projects/:id/blueprint/export", h.ExportBlueprint)
	api.POST("/projects/:id/blueprint/import", h.ImportBlueprint)
	api.POST("/projects/:id/blueprint/generate-chapter-outlines", h.GenerateChapterOutlines)
	api.GET("/projects/:id/blueprint/chapter-outlines", h.ListChapterOutlines)
	api.PUT("/projects/:id/blueprint/chapter-outline-titles", h.BatchUpdateChapterOutlineTitles)
	api.PUT("/blueprints/:id", h.UpdateBlueprint)
	api.POST("/blueprints/:id/submit-review", h.SubmitBlueprintReview)
	api.POST("/blueprints/:id/approve", h.ApproveBlueprint)
	api.POST("/blueprints/:id/reject", h.RejectBlueprint)

	api.GET("/projects/:id/world-bible", h.GetWorldBible)
	api.PUT("/projects/:id/world-bible", h.UpdateWorldBible)
	api.GET("/projects/:id/world-bible/export", h.ExportWorldBible)
	api.POST("/projects/:id/world-bible/import", h.ImportWorldBible)
	api.GET("/projects/:id/constitution", h.GetConstitution)
	api.PUT("/projects/:id/constitution", h.UpdateConstitution)

	api.GET("/projects/:id/characters", h.ListCharacters)
	api.POST("/projects/:id/characters", h.CreateCharacter)
	api.GET("/characters/:id", h.GetCharacter)
	api.PUT("/characters/:id", h.UpdateCharacter)
	api.DELETE("/characters/:id", h.DeleteCharacter)

	api.GET("/projects/:id/outlines", h.ListOutlines)
	api.POST("/projects/:id/outlines", h.CreateOutline)
	api.PUT("/projects/:id/outlines/reorder", h.ReorderOutlines)
	api.PUT("/outlines/:id", h.UpdateOutline)
	api.DELETE("/outlines/:id", h.DeleteOutline)

	api.GET("/projects/:id/foreshadowings", h.ListForeshadowings)
	api.POST("/projects/:id/foreshadowings", h.CreateForeshadowing)
	api.PUT("/foreshadowings/:id/status", h.UpdateForeshadowingStatus)
	api.PUT("/foreshadowings/:id", h.UpdateForeshadowing)
	api.DELETE("/foreshadowings/:id", h.DeleteForeshadowing)

	api.GET("/projects/:id/volumes", h.ListVolumes)
	api.POST("/volumes/:id/submit-review", h.SubmitVolumeReview)
	api.POST("/volumes/:id/approve", h.ApproveVolume)
	api.POST("/volumes/:id/reject", h.RejectVolume)

	api.GET("/projects/:id/chapters", h.ListChapters)
	api.GET("/projects/:id/chapters/export", h.ExportChaptersJSON)
	api.GET("/chapters/:id/branches", h.ListChapterBranches)
	api.POST("/chapters/:id/branches", h.CreateChapterBranch)
	api.GET("/chapter-branches/:id", h.GetChapterBranch)
	api.PUT("/chapter-branches/:id", h.UpdateChapterBranch)
	api.DELETE("/chapter-branches/:id", h.ArchiveChapterBranch)
	api.GET("/chapter-branches/:id/commits", h.ListChapterBranchCommits)
	api.POST("/chapter-branches/:id/restore", h.RestoreChapterBranch)
	api.POST("/chapter-branches/:id/merge", h.MergeChapterBranch)
	api.POST("/projects/:id/chapters/import", h.ImportChaptersJSON)
	api.POST("/projects/:id/chapters/prompt-preview", h.PreviewChapterPrompt)
	api.POST("/projects/:id/chapters/generate", h.GenerateChapter)
	api.POST("/projects/:id/chapters/continue", h.ContinueGenerate)
	api.POST("/chapters/:id/prompt-preview", h.PreviewChapterRegeneratePrompt)
	api.GET("/chapters/:id", h.GetChapter)
	api.PUT("/chapters/:id", h.UpdateChapter)
	api.DELETE("/chapters/:id", h.DeleteChapter)
	api.POST("/chapters/:id/submit-review", h.SubmitChapterReview)
	api.POST("/chapters/:id/approve", h.ApproveChapter)
	api.POST("/chapters/:id/reject", h.RejectChapter)
	api.POST("/chapters/:id/regenerate", h.RegenerateChapter)
	api.POST("/chapters/:id/quality-check", h.QualityCheck)
	api.POST("/chapters/:id/quality-sentence-cleanup", h.CleanupExhaustedChapterAI)
	api.POST("/chapters/:id/quality-reconcile", h.ReconcileChapterQualityReport)
	api.GET("/projects/:id/quality/long-reviews", h.ListLongTermQualityReviews)
	api.POST("/projects/:id/quality/long-reviews/run", h.RunLongTermQualityReview)
	api.POST("/projects/:id/quality/long-reviews/queue", h.QueueLongTermQualityReview)
	api.POST("/projects/:id/quality/recheck", h.StartProjectQualityRecheck)
	api.POST("/projects/:id/quality/volume-ai-cleanup/queue", h.QueueVolumeAICleanup)

	api.POST("/projects/:id/workflow/start", h.StartWorkflow)
	api.GET("/workflows/:id/history", h.GetWorkflowHistory)
	api.POST("/workflows/:id/rollback", h.WorkflowRollback)
	api.POST("/workflow-steps/:id/approve", h.ApproveWorkflowStep)
	api.POST("/workflow-steps/:id/reject", h.RejectWorkflowStep)

	api.GET("/projects/:id/references", h.ListReferences)
	api.POST("/projects/:id/references/upload", h.UploadReference)
	api.POST("/projects/:id/references/import-url", h.ImportReferenceFromURL)
	api.GET("/projects/:id/references/sites", h.ListReferenceNovelSites)
	api.POST("/projects/:id/references/search", h.SearchReferenceNovels)
	api.POST("/projects/:id/references/search-stream", h.SearchReferenceNovelsStream)
	api.POST("/projects/:id/references/resolve-url", h.ResolveReferenceNovelURL)
	api.POST("/projects/:id/references/book-info", h.GetReferenceBookInfo)
	api.POST("/projects/:id/references/fetch-import", h.FetchImportReference)
	api.POST("/projects/:id/references/import-local", h.ImportReferenceLocal)
	api.POST("/projects/:id/references/export-batch", h.ExportReferenceBatch)
	api.GET("/references/:id", h.GetReference)
	api.PUT("/references/:id/migration-config", h.UpdateMigrationConfig)
	api.POST("/references/:id/analyze", h.AnalyzeReference)
	// Deep (chunked, background) analysis
	api.POST("/references/:id/deep-analyze", h.StartDeepAnalysis)
	api.GET("/references/:id/deep-analyze/job", h.GetDeepAnalysisJob)
	api.POST("/references/:id/deep-analyze/cancel", h.CancelDeepAnalysisJob)
	api.POST("/references/:id/deep-analyze/reset", h.ResetDeepAnalysis)
	api.POST("/references/:id/deep-analyze/import", h.ImportDeepAnalysisResult)
	api.DELETE("/references/:id", h.DeleteReference)
	api.GET("/references/:id/export", h.ExportReferenceSingle)
	api.POST("/references/:id/resume-download", h.ResumeReferenceDownload)
	// Reference chapter management
	api.GET("/references/:id/chapters", h.ListReferenceChapters)
	api.DELETE("/reference-chapters/:id", h.DeleteReferenceChapter)
	api.POST("/references/:id/chapters/batch-delete", h.BatchDeleteReferenceChapters)

	// RAG knowledge base management
	api.POST("/projects/:id/rag/rebuild", h.RebuildRAG)
	api.GET("/projects/:id/rag/rebuild-status", h.GetRebuildRAGStatus)
	api.GET("/projects/:id/rag/status", h.GetRAGStatus)

	api.POST("/projects/:id/agent-reviews", h.StartAgentReview)
	api.GET("/projects/:id/agent-reviews", h.ListAgentReviews)
	api.GET("/projects/:id/agent-reviews/stream", h.StreamAgentReview)
	api.GET("/agent-reviews/:id", h.GetAgentReview)

	// Export
	api.GET("/projects/:id/export/txt", h.ExportTXT)
	api.GET("/projects/:id/export/markdown", h.ExportMarkdown)

	// Workflow diff
	api.GET("/workflows/:id/diff", h.GetWorkflowDiff)

	// LLM Profiles (database-driven model configuration)
	api.GET("/llm-profiles", h.ListLLMProfiles)
	api.POST("/llm-profiles", h.CreateLLMProfile)
	api.POST("/llm-profiles/test", h.TestLLMProfile)
	api.GET("/llm-profiles/usage", h.ListLLMProfileUsage)
	api.POST("/llm-profiles/models", h.DiscoverLLMModels)
	api.GET("/llm-profiles/failover-policy", h.GetLLMFailoverPolicy)
	api.PUT("/llm-profiles/failover-policy", h.UpdateLLMFailoverPolicy)
	api.GET("/llm-profiles/:id", h.GetLLMProfile)
	api.PUT("/llm-profiles/:id", h.UpdateLLMProfile)
	api.DELETE("/llm-profiles/:id", h.DeleteLLMProfile)
	api.POST("/llm-profiles/:id/set-default", h.SetDefaultLLMProfile)

	// System Settings (replaces config files and env vars for app-level config)
	api.GET("/settings", h.GetSystemSettings)
	api.PUT("/settings/:key", h.SetSystemSetting)
	api.DELETE("/settings/:key", h.DeleteSystemSetting)

	// Change propagation
	api.POST("/projects/:id/change-events", h.CreateChangeEvent)
	api.GET("/projects/:id/change-events", h.ListChangeEvents)
	api.GET("/patch-plans/:id", h.GetPatchPlan)
	api.PUT("/patch-plans/:id/items/status", h.UpdatePatchItemsStatus)
	api.PUT("/patch-items/:id/status", h.UpdatePatchItemStatus)
	api.POST("/patch-items/:id/execute", h.ExecutePatchItem)

	// Prompt Presets
	api.GET("/prompt-presets", h.ListGlobalPromptPresets)
	api.GET("/projects/:id/prompt-presets", h.ListProjectPromptPresets)
	api.GET("/projects/:id/prompt-presets/export", h.ExportProjectPromptPresets)
	api.POST("/projects/:id/prompt-presets/import", h.ImportProjectPromptPresets)
	api.POST("/prompt-presets", h.CreatePromptPreset)
	api.POST("/prompt-presets/optimize", h.OptimizePromptPreset)
	api.GET("/prompt-presets/:id", h.GetPromptPreset)
	api.PUT("/prompt-presets/:id", h.UpdatePromptPreset)
	api.DELETE("/prompt-presets/:id", h.DeletePromptPreset)

	// Glossary 术语表
	api.GET("/projects/:id/glossary", h.ListGlossary)
	api.POST("/projects/:id/glossary", h.CreateGlossaryTerm)
	api.DELETE("/glossary/:id", h.DeleteGlossaryTerm)

	// Task Queue
	api.GET("/tasks", h.ListTasks)
	api.GET("/projects/:id/tasks", h.ListTasks)
	api.GET("/tasks/stream", h.StreamTasks)
	api.GET("/projects/:id/tasks/stream", h.StreamTasks)
	api.GET("/tasks/stats", h.GetTaskStats)
	api.GET("/projects/:id/tasks/stats", h.GetTaskStats)
	api.POST("/tasks", h.EnqueueTask)
	api.GET("/tasks/:id", h.GetTask)
	api.POST("/tasks/:id/pause", h.PauseTask)
	api.POST("/tasks/:id/resume", h.ResumeTask)
	api.POST("/tasks/:id/cancel", h.CancelTask)
	api.POST("/tasks/:id/retry", h.RetryTask)
	api.PUT("/tasks/:id/payload", h.UpdateTaskPayload)

	// Resource Ledger (InkOS: particle_ledger)
	api.GET("/projects/:id/resources", h.ListResources)
	api.POST("/projects/:id/resources", h.CreateResource)
	api.GET("/resources/:id", h.GetResource)
	api.PUT("/resources/:id", h.UpdateResource)
	api.DELETE("/resources/:id", h.DeleteResource)
	api.POST("/resources/:id/changes", h.RecordResourceChange)
	api.GET("/resources/:id/changes", h.ListResourceChanges)

	// Vocab Fatigue (InkOS-inspired quality signal)
	api.GET("/projects/:id/quality/vocab-stats", h.GetVocabStats)

	// Webhook Notifications
	api.GET("/projects/:id/webhooks", h.ListWebhooks)
	api.POST("/projects/:id/webhooks", h.CreateWebhook)
	api.PUT("/webhooks/:id", h.UpdateWebhook)
	api.DELETE("/webhooks/:id", h.DeleteWebhook)

	// ── LangGraph Agent ──────────────────────────────────────────────────────
	api.POST("/projects/:id/agent/run", h.AgentRun)
	api.GET("/agent/sessions/:sid/status", h.AgentSessionStatus)
	api.GET("/agent/sessions/:sid/stream", h.AgentSessionStream)

	// ── Batch Agent (volume-based sequential generation) ─────────────────────
	api.POST("/projects/:id/agent/batch-run", h.AgentBatchRun)
	api.GET("/agent/batch/:bid/status", h.AgentBatchStatus)
	api.GET("/agent/batch/:bid/stream", h.AgentBatchStream)

	// ── Knowledge Graph (Neo4j) ───────────────────────────────────────────────
	api.GET("/projects/:id/graph/entities", h.GetGraphEntities)
	api.POST("/projects/:id/graph/query", h.QueryGraph)
	api.POST("/projects/:id/graph/upsert", h.UpsertGraphEntity)
	api.POST("/projects/:id/graph/sync", h.SyncProjectGraph)

	// ── Vector Store (Qdrant) ──────────────────────────────────────────────────
	api.GET("/projects/:id/vector/status", h.GetVectorStatus)
	api.POST("/projects/:id/vector/rebuild", h.RebuildVectorIndex)
	api.POST("/projects/:id/vector/search", h.SearchVector)

	// ── 33-Dimension Audit ────────────────────────────────────────────────────
	api.POST("/chapters/:id/audit", h.AuditChapter)
	api.POST("/chapters/:id/audit-revise", h.AuditReviseChapter)
	api.GET("/chapters/:id/audit-report", h.GetChapterAuditReport)
	api.GET("/chapters/:id/snapshots", h.ListChapterSnapshots)
	api.POST("/chapters/:id/restore", h.RestoreChapterSnapshot)

	// ── Anti-AI Rewrite (去AI味) ───────────────────────────────────────────────
	api.POST("/chapters/:id/anti-detect", h.AntiDetectChapter)

	// ── Book Rules (style guide) ───────────────────────────────────────────────
	api.GET("/projects/:id/book-rules", h.GetBookRules)
	api.PUT("/projects/:id/book-rules", h.UpdateBookRules)

	// ── Creative Brief (创作简报) ──────────────────────────────────────────────
	api.POST("/projects/:id/creative-brief", h.GenerateCreativeBrief)

	// ── Chapter Import (续写已有作品) ──────────────────────────────────────────
	api.POST("/projects/:id/import-chapters", h.CreateChapterImport)
	api.GET("/projects/:id/import-chapters", h.ListChapterImports)
	api.GET("/imports/:id", h.GetChapterImport)
	api.POST("/imports/:id/process", h.ProcessChapterImport)

	// ── Fan Fiction Settings ───────────────────────────────────────────────────
	api.PUT("/projects/:id/fanfic", h.UpdateProjectFanfic)

	// ── Per-Agent Model Routing ────────────────────────────────────────────────
	api.GET("/agent-routes", h.ListAgentRoutes)
	api.PUT("/agent-routes/:agent_type", h.UpsertAgentRoute)
	api.DELETE("/agent-routes/:agent_type", h.DeleteAgentRoute)
	api.GET("/projects/:id/agent-routes", h.ListProjectAgentRoutes)
	api.PUT("/projects/:id/agent-routes/:agent_type", h.UpsertProjectAgentRoute)
	api.DELETE("/projects/:id/agent-routes/:agent_type", h.DeleteProjectAgentRoute)

	// ── Auto-Write Daemon ─────────────────────────────────────────────────────
	api.PUT("/projects/:id/auto-write", h.SetAutoWrite)
	api.PUT("/projects/:id/continuation-mode", h.SetContinuationMode)

	// ── Analytics Dashboard ───────────────────────────────────────────────────
	api.GET("/projects/:id/analytics", h.GetProjectAnalytics)
	api.GET("/projects/:id/analytics/timings", h.GetProjectTimingAnalytics)

	// ── EPUB Export ───────────────────────────────────────────────────────────
	api.GET("/projects/:id/export/epub", h.ExportEPUB)

	// ── Batch Chapter Write ───────────────────────────────────────────────────
	api.POST("/projects/:id/chapters/batch-generate", h.BatchGenerateChapters)

	// ── Subplot Board ─────────────────────────────────────────────────────────
	api.GET("/projects/:id/subplots", h.ListSubplots)
	api.POST("/projects/:id/subplots", h.CreateSubplot)
	api.PUT("/subplots/:id", h.UpdateSubplot)
	api.DELETE("/subplots/:id", h.DeleteSubplot)
	api.GET("/subplots/:id/checkpoints", h.ListSubplotCheckpoints)
	api.POST("/subplots/:id/checkpoints", h.AddSubplotCheckpoint)

	// ── Emotional Arcs ────────────────────────────────────────────────────────
	api.GET("/projects/:id/emotional-arcs", h.ListEmotionalArcs)
	api.POST("/projects/:id/emotional-arcs", h.UpsertEmotionalArc)
	api.DELETE("/emotional-arcs/:id", h.DeleteEmotionalArc)

	// ── Character Interaction Matrix ──────────────────────────────────────────
	api.GET("/projects/:id/character-interactions", h.ListCharacterInteractions)
	api.POST("/projects/:id/character-interactions", h.UpsertCharacterInteraction)
	api.DELETE("/character-interactions/:id", h.DeleteCharacterInteraction)

	// ── Radar Market Scan ─────────────────────────────────────────────────────
	api.POST("/projects/:id/radar/scan", h.RadarScan)
	api.GET("/projects/:id/radar/history", h.ListRadarHistory)

	// ── Genre Templates ──────────────────────────────────────────────────────────
	api.GET("/genre-templates", h.ListGenreTemplates)
	api.GET("/genre-templates/:genre", h.GetGenreTemplate)
	api.PUT("/genre-templates/:genre", h.UpsertGenreTemplate)
	api.DELETE("/genre-templates/:genre", h.DeleteGenreTemplate)

	// ── Runtime Diagnostics ───────────────────────────────────────────────────
	api.GET("/doctor", h.Doctor)

	// ── Service Logs ──────────────────────────────────────────────────────────
	api.GET("/logs", h.GetServiceLogs)

	// ── 番茄小说网自动上传 ────────────────────────────────────────────────────
	api.GET("/projects/:id/fanqie/account", h.GetFanqieAccount)
	api.POST("/projects/:id/fanqie/configure", h.ConfigureFanqie)
	api.POST("/projects/:id/fanqie/validate", h.ValidateFanqieCookies)
	api.POST("/projects/:id/fanqie/books", h.ListFanqieBooks)
	api.POST("/projects/:id/fanqie/upload/:chapter_id", h.UploadChapterToFanqie)
	api.POST("/projects/:id/fanqie/batch-upload", h.BatchUploadToFanqie)
	api.GET("/projects/:id/fanqie/uploads", h.ListFanqieUploads)
	api.POST("/projects/:id/fanqie/login-screenshot", h.GetFanqieLoginScreenshot)
}

// resolveAgentLLMConfig returns an LLM config map for a given agent type,
// respecting project-level -> global-level -> default-profile priority order.
func (h *Handler) resolveAgentLLMConfig(ctx context.Context, agentType, projectID string) (map[string]interface{}, error) {
	return h.resolveAgentLLMConfigWithPreferredProfile(ctx, agentType, projectID, "")
}

func (h *Handler) resolveAgentLLMConfigWithPreferredProfile(
	ctx context.Context, agentType, projectID, profileID string,
) (map[string]interface{}, error) {
	if h == nil || h.agentRouting == nil {
		return nil, services.ErrNoAllowedLLMProfile
	}
	var (
		cfg map[string]interface{}
		err error
	)
	if strings.TrimSpace(profileID) == "" {
		cfg, err = h.agentRouting.ResolveForAgent(ctx, agentType, projectID)
	} else {
		cfg, err = h.agentRouting.ResolveForAgentWithPreferredProfile(
			ctx, agentType, projectID, profileID,
		)
	}
	if err != nil {
		return nil, err
	}
	if len(cfg) == 0 {
		return nil, services.ErrNoAllowedLLMProfile
	}
	model, _ := cfg["model"].(string)
	baseURL, _ := cfg["base_url"].(string)
	if strings.TrimSpace(model) == "" || strings.TrimSpace(baseURL) == "" {
		return nil, services.ErrNoAllowedLLMProfile
	}
	return cfg, nil
}

// containsStr reports whether sub appears in s (case-sensitive byte search).
func containsStr(s, sub string) bool {
	for i := 0; i <= len(s)-len(sub); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func cloneConfigMap(src map[string]interface{}) map[string]interface{} {
	if src == nil {
		return map[string]interface{}{}
	}
	cloned := make(map[string]interface{}, len(src))
	for key, value := range src {
		cloned[key] = value
	}
	return cloned
}

func taskSessionID(taskType, projectID string, chapterNum *int, suffix string) string {
	parts := []string{strings.TrimSpace(taskType), strings.TrimSpace(projectID)}
	if chapterNum != nil {
		parts = append(parts, fmt.Sprintf("chapter-%d", *chapterNum))
	}
	if trimmed := strings.TrimSpace(suffix); trimmed != "" {
		parts = append(parts, trimmed)
	}
	return strings.Join(parts, ":")
}

func injectTaskSession(cfg map[string]interface{}, sessionID string) map[string]interface{} {
	cloned := cloneConfigMap(cfg)
	if strings.TrimSpace(sessionID) == "" {
		return cloned
	}
	cloned["session_id"] = sessionID
	return cloned
}
