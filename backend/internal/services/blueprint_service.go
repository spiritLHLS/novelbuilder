package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/gateway"
	"github.com/novelbuilder/backend/internal/models"
	"github.com/novelbuilder/backend/internal/workflow"
	"go.uber.org/zap"
)

// ============================================================
// Blueprint Service
// ============================================================

var ErrBlueprintGenerationInProgress = errors.New("blueprint generation is already queued or running")
var ErrBlueprintTaskProjectMismatch = errors.New("blueprint task artifact does not belong to project")
var ErrBlueprintGenerationStateChanged = errors.New("blueprint generation state changed during processing")
var ErrInvalidBlueprintTransition = errors.New("invalid blueprint status transition")

type BlueprintService struct {
	db             *database.DB
	ai             *gateway.AIGateway
	wf             *workflow.Engine
	worldBibles    *WorldBibleService
	characters     *CharacterService
	foreshadowings *ForeshadowingService
	glossary       *GlossaryService
	outlines       *OutlineService
	references     *ReferenceService
	genreTemplates *GenreTemplateService
	taskQueue      *TaskQueueService
	logger         *zap.Logger
}

func NewBlueprintService(
	db *database.DB,
	ai *gateway.AIGateway,
	wf *workflow.Engine,
	worldBibles *WorldBibleService,
	characters *CharacterService,
	foreshadowings *ForeshadowingService,
	glossary *GlossaryService,
	outlines *OutlineService,
	references *ReferenceService,
	genreTemplates *GenreTemplateService,
	taskQueue *TaskQueueService,
	logger *zap.Logger,
) *BlueprintService {
	return &BlueprintService{
		db:             db,
		ai:             ai,
		wf:             wf,
		worldBibles:    worldBibles,
		characters:     characters,
		foreshadowings: foreshadowings,
		glossary:       glossary,
		outlines:       outlines,
		references:     references,
		genreTemplates: genreTemplates,
		taskQueue:      taskQueue,
		logger:         logger,
	}
}

// PrepareGenerate creates a placeholder blueprint record immediately
// (status="generating"). The actual AI work is performed by a tracked task via
// RunGenerateTask so project/task pause, resume, cancel and retry all use the
// same state machine.
func (s *BlueprintService) PrepareGenerate(ctx context.Context, projectID string, req models.GenerateBlueprintRequest) (*models.BookBlueprint, string, error) {
	// Validate that the project exists before creating anything.
	project, err := s.projectSnapshot(ctx, projectID)
	if err != nil {
		return nil, "", fmt.Errorf("project not found: %w", err)
	}
	if _, err := resolveBlueprintSize(project, req); err != nil {
		return nil, "", err
	}

	// New projects default to strict human review. If the user already started a
	// workflow with a different policy, ResumeOrCreateRun preserves that run.
	runID, resumed, err := s.wf.ResumeOrCreateRun(ctx, projectID, true)
	if err != nil {
		return nil, "", fmt.Errorf("prepare workflow run: %w", err)
	}
	finishNewRunOnError := func(cause error) error {
		if resumed {
			return cause
		}
		if cleanupErr := s.wf.CompleteRun(ctx, runID, "failed"); cleanupErr != nil {
			return errors.Join(cause, fmt.Errorf("mark new workflow run failed: %w", cleanupErr))
		}
		return cause
	}

	// Insert a placeholder blueprint record immediately so the frontend can track status.
	bpID := uuid.New().String()
	var bp models.BookBlueprint
	err = s.db.QueryRow(ctx,
		`INSERT INTO book_blueprints (id, project_id, master_outline, relation_graph, global_timeline, status, version, created_at, updated_at)
		 VALUES ($1, $2, '{}', '{}', '[]', 'generating', 1, NOW(), NOW())
		 ON CONFLICT (project_id) DO UPDATE SET
		     status = 'generating',
		     error_message = NULL,
		     updated_at = NOW()
		 WHERE book_blueprints.status NOT IN ('generating', 'paused')
		 RETURNING id, project_id, world_bible_ref, master_outline, relation_graph, global_timeline, status, version, review_comment, error_message, created_at, updated_at`,
		bpID, projectID).Scan(
		&bp.ID, &bp.ProjectID, &bp.WorldBibleRef,
		rawJSONScanner{dst: &bp.MasterOutline},
		rawJSONScanner{dst: &bp.RelationGraph},
		rawJSONScanner{dst: &bp.GlobalTimeline},
		&bp.Status, &bp.Version, &bp.ReviewComment, &bp.ErrorMessage,
		&bp.CreatedAt, &bp.UpdatedAt)
	if errors.Is(err, database.ErrNoRows) {
		return nil, "", finishNewRunOnError(ErrBlueprintGenerationInProgress)
	}
	if err != nil {
		return nil, "", finishNewRunOnError(fmt.Errorf("create blueprint placeholder: %w", err))
	}
	// On conflict, RETURNING gives us the existing row's id, not the new bpID.
	bpID = bp.ID

	s.logger.Info("blueprint generation queued",
		zap.String("project_id", projectID),
		zap.String("blueprint_id", bpID))
	return &bp, runID, nil
}

// Generate is kept as a synchronous helper for tests and internal callers.
func (s *BlueprintService) Generate(ctx context.Context, projectID string, req models.GenerateBlueprintRequest) (*models.BookBlueprint, error) {
	bp, runID, err := s.PrepareGenerate(ctx, projectID, req)
	if err != nil {
		return nil, err
	}
	if err := s.RunGenerateTask(ctx, projectID, bp.ID, runID, req); err != nil {
		return bp, err
	}
	return s.Get(ctx, projectID)
}

func (s *BlueprintService) RunGenerateTask(ctx context.Context, projectID, bpID, runID string, req models.GenerateBlueprintRequest) error {
	if err := checkOperationTaskLease(ctx, s.db, projectID); err != nil {
		return err
	}
	project, err := s.projectSnapshot(ctx, projectID)
	if err != nil {
		return fmt.Errorf("project not found: %w", err)
	}
	if err := s.validateGenerateTaskOwnership(ctx, projectID, bpID, runID); err != nil {
		return err
	}
	if err := s.transitionGenerateTaskState(
		ctx, projectID, bpID, "generating", "failed", "generating", "",
	); err != nil {
		return err
	}
	if err := s.doGenerateWork(ctx, projectID, bpID, runID, project, req); err != nil {
		if ctx.Err() != nil {
			return err
		}
		s.logger.Error("blueprint generation failed",
			zap.String("project_id", projectID),
			zap.String("blueprint_id", bpID),
			zap.Error(err))
		writeCtx, cancel := backgroundWriteContextFrom(ctx)
		stateErr := s.transitionGenerateTaskState(
			writeCtx, projectID, bpID, "generating", "generating", "failed", err.Error(),
		)
		cancel()
		if stateErr != nil {
			return errors.Join(err, fmt.Errorf("mark blueprint generation failed: %w", stateErr))
		}
		return err
	}
	return nil
}

func (s *BlueprintService) transitionGenerateTaskState(
	ctx context.Context,
	projectID, blueprintID string,
	fromStatus, alternateFromStatus string,
	toStatus, errorMessage string,
) error {
	if fromStatus == "" || alternateFromStatus == "" {
		return ErrBlueprintGenerationStateChanged
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin blueprint generation state transition: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockOperationTaskLease(ctx, tx, projectID); err != nil {
		return err
	}
	result, err := tx.Exec(ctx,
		`UPDATE book_blueprints
		 SET status=$1,error_message=NULLIF($2,''),updated_at=NOW()
		 WHERE id=$3 AND project_id=$4 AND status IN ($5,$6)`,
		toStatus, errorMessage, blueprintID, projectID, fromStatus, alternateFromStatus)
	if err != nil {
		return fmt.Errorf("transition blueprint generation state: %w", err)
	}
	if result.RowsAffected() == 0 {
		return ErrBlueprintGenerationStateChanged
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit blueprint generation state transition: %w", err)
	}
	return nil
}

func (s *BlueprintService) validateGenerateTaskOwnership(
	ctx context.Context,
	projectID, blueprintID, runID string,
) error {
	var blueprintProjectID string
	if err := s.db.QueryRow(ctx,
		`SELECT project_id FROM book_blueprints WHERE id=$1`, blueprintID,
	).Scan(&blueprintProjectID); err != nil {
		return fmt.Errorf("load blueprint task artifact: %w", err)
	}
	if blueprintProjectID != projectID {
		return fmt.Errorf("%w: blueprint project %q, task project %q",
			ErrBlueprintTaskProjectMismatch, blueprintProjectID, projectID)
	}
	var runProjectID string
	if err := s.db.QueryRow(ctx,
		`SELECT project_id FROM workflow_runs WHERE id=$1`, runID,
	).Scan(&runProjectID); err != nil {
		return fmt.Errorf("load blueprint workflow run: %w", err)
	}
	if runProjectID != projectID {
		return fmt.Errorf("%w: workflow project %q, task project %q",
			ErrBlueprintTaskProjectMismatch, runProjectID, projectID)
	}
	return nil
}

// doGenerateWork gathers all existing project assets, builds a context-rich prompt
// incorporating them, calls the LLM, then merges the AI response into the DB while
// preserving any user-edited content.
func (s *BlueprintService) doGenerateWork(ctx context.Context, projectID, bpID, runID string, project models.Project, req models.GenerateBlueprintRequest) error {
	return s.doGenerateBlueprintWork(ctx, projectID, bpID, runID, project, req)
}

func (s *BlueprintService) projectSnapshot(ctx context.Context, projectID string) (models.Project, error) {
	var project models.Project
	err := s.db.QueryRow(ctx,
		`SELECT id, title, genre, description, style_description, COALESCE(language, 'zh-CN'), target_words, chapter_words,
		        status, COALESCE(creation_mode,'prompt_only'), COALESCE(project_type,'original'), continuation_ref_id, COALESCE(continuation_start_chapter,1), created_at, updated_at
		 FROM projects WHERE id = $1`, projectID).Scan(
		&project.ID, &project.Title, &project.Genre, &project.Description, &project.StyleDescription,
		&project.Language, &project.TargetWords, &project.ChapterWords, &project.Status,
		&project.CreationMode, &project.ProjectType, &project.ContinuationRefID, &project.ContinuationStartChapter,
		&project.CreatedAt, &project.UpdatedAt)
	if err != nil {
		return models.Project{}, fmt.Errorf("project not found: %w", err)
	}
	return project, nil
}

func (s *BlueprintService) Get(ctx context.Context, projectID string) (*models.BookBlueprint, error) {
	var bp models.BookBlueprint
	err := s.db.QueryRow(ctx,
		`SELECT plan_mode, id, project_id, world_bible_ref, master_outline, relation_graph, global_timeline, status, version, review_comment, error_message, created_at, updated_at
		 FROM book_blueprints WHERE project_id = $1 ORDER BY created_at DESC LIMIT 1`,
		projectID).Scan(&bp.PlanMode, &bp.ID, &bp.ProjectID, &bp.WorldBibleRef,
		rawJSONScanner{dst: &bp.MasterOutline},
		rawJSONScanner{dst: &bp.RelationGraph},
		rawJSONScanner{dst: &bp.GlobalTimeline},
		&bp.Status, &bp.Version, &bp.ReviewComment, &bp.ErrorMessage,
		&bp.CreatedAt, &bp.UpdatedAt)
	if err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &bp, nil
}

func (s *BlueprintService) Update(ctx context.Context, id string, req models.UpdateBlueprintRequest) (*models.BookBlueprint, error) {
	masterOutline, err := json.Marshal(strings.TrimSpace(req.MasterOutline))
	if err != nil {
		return nil, fmt.Errorf("marshal master outline: %w", err)
	}
	relationGraph, err := json.Marshal(strings.TrimSpace(req.RelationGraph))
	if err != nil {
		return nil, fmt.Errorf("marshal relation graph: %w", err)
	}
	globalTimeline, err := json.Marshal(strings.TrimSpace(req.GlobalTimeline))
	if err != nil {
		return nil, fmt.Errorf("marshal global timeline: %w", err)
	}
	var projectID string
	if err := s.db.QueryRow(ctx,
		`SELECT project_id FROM book_blueprints WHERE id=$1`, id,
	).Scan(&projectID); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return nil, workflow.ErrOptimisticLock
		}
		return nil, fmt.Errorf("load blueprint project: %w", err)
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin blueprint update: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return nil, err
	}

	var bp models.BookBlueprint
	err = tx.QueryRow(ctx,
		`UPDATE book_blueprints
		 SET master_outline = $1,
		     relation_graph = $2,
		     global_timeline = $3,
		     status = 'draft',
		     error_message = NULL,
		     version = version + 1,
		     updated_at = NOW()
		 WHERE id = $4 AND project_id=$6 AND version = $5 AND status NOT IN ('generating', 'paused')
		 RETURNING plan_mode, id, project_id, world_bible_ref, master_outline, relation_graph, global_timeline,
		           status, version, review_comment, error_message, created_at, updated_at`,
		masterOutline, relationGraph, globalTimeline, id, req.Version, projectID,
	).Scan(
		&bp.PlanMode, &bp.ID, &bp.ProjectID, &bp.WorldBibleRef,
		rawJSONScanner{dst: &bp.MasterOutline},
		rawJSONScanner{dst: &bp.RelationGraph},
		rawJSONScanner{dst: &bp.GlobalTimeline},
		&bp.Status, &bp.Version, &bp.ReviewComment, &bp.ErrorMessage,
		&bp.CreatedAt, &bp.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return nil, workflow.ErrOptimisticLock
		}
		return nil, fmt.Errorf("update blueprint: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`UPDATE volumes SET status='draft', review_comment='', updated_at=NOW()
		 WHERE project_id=$1 AND status IN ('pending_review','approved','rejected')`, bp.ProjectID); err != nil {
		return nil, fmt.Errorf("invalidate volume reviews: %w", err)
	}
	if err := invalidateProjectNarrativeReviews(ctx, tx, bp.ProjectID); err != nil {
		return nil, fmt.Errorf("invalidate long-term reviews: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`UPDATE workflow_steps
		 SET status='needs_recheck', version=version+1, reviewed_at=NULL
		 WHERE run_id IN (SELECT id FROM workflow_runs WHERE project_id=$1 AND status='running')
		   AND step_key='blueprint' AND status IN ('generated','pending_review','approved','rejected')`, bp.ProjectID); err != nil {
		return nil, fmt.Errorf("invalidate blueprint workflow step: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit blueprint update: %w", err)
	}
	return &bp, nil
}

func (s *BlueprintService) SubmitReview(ctx context.Context, id string) error {
	result, err := s.db.Exec(ctx,
		`UPDATE book_blueprints SET status = 'pending_review', updated_at = NOW()
		 WHERE id = $1 AND status IN ('draft', 'rejected', 'failed')`, id)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		var exists bool
		if err := s.db.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM book_blueprints WHERE id=$1)`, id,
		).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return database.ErrNoRows
		}
		return fmt.Errorf("%w: blueprint is not ready for review", ErrInvalidBlueprintTransition)
	}
	return nil
}

func (s *BlueprintService) Approve(ctx context.Context, id, comment string) error {
	return s.reviewBlueprint(ctx, id, "approved", comment)
}

func (s *BlueprintService) Reject(ctx context.Context, id, comment string) error {
	return s.reviewBlueprint(ctx, id, "rejected", comment)
}

func (s *BlueprintService) reviewBlueprint(ctx context.Context, id, status, comment string) error {
	if status != "approved" && status != "rejected" {
		return workflow.ErrInvalidTransition
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var projectID, currentStatus string
	if err := tx.QueryRow(ctx,
		`SELECT project_id, status FROM book_blueprints WHERE id = $1 FOR UPDATE`, id).
		Scan(&projectID, &currentStatus); err != nil {
		return err
	}
	if currentStatus == status {
		return tx.Commit(ctx)
	}
	if currentStatus != "pending_review" {
		return fmt.Errorf(
			"%w: blueprint must be pending review before it can be %s",
			ErrInvalidBlueprintTransition, status,
		)
	}
	if _, err := tx.Exec(ctx,
		`UPDATE book_blueprints SET status = $1, review_comment = $2, updated_at = NOW() WHERE id = $3`,
		status, comment, id); err != nil {
		return err
	}

	var stepID string
	stepErr := tx.QueryRow(ctx,
		`SELECT ws.id FROM workflow_steps ws
		 JOIN workflow_runs wr ON ws.run_id = wr.id
		 WHERE wr.project_id = $1 AND wr.status='running' AND ws.step_key = 'blueprint'
		 ORDER BY wr.created_at DESC LIMIT 1`, projectID).Scan(&stepID)
	if stepErr != nil && !errors.Is(stepErr, database.ErrNoRows) {
		return stepErr
	}
	if stepID != "" {
		if _, err := tx.Exec(ctx,
			`UPDATE workflow_steps
			 SET status = $1, review_comment = $2, version = version + 1, reviewed_at = NOW()
			 WHERE id = $3`, status, comment, stepID); err != nil {
			return err
		}
	}
	currentStep := "blueprint"
	if status == "approved" {
		currentStep = "chapter_generate"
	}
	if _, err := tx.Exec(ctx,
		`UPDATE workflow_runs SET current_step=$2, updated_at=NOW()
		 WHERE project_id=$1 AND status='running'`, projectID, currentStep); err != nil {
		return fmt.Errorf("advance workflow run: %w", err)
	}
	return tx.Commit(ctx)
}

// GenerateChapterOutlines generates chapter outlines for a specific volume or batch of chapters.
// This allows for incremental generation to avoid overwhelming the AI with too many chapters at once.
// startChapter: 0 means auto-continue from where it left off, >0 means start from specific chapter (supports regeneration)
func (s *BlueprintService) GenerateChapterOutlines(
	ctx context.Context,
	projectID string,
	volumeNum, batchSize, startChapter int,
	preserveSuffix, repairExistingChapters bool,
) error {
	return s.generateChapterOutlines(
		ctx, projectID, volumeNum, batchSize, startChapter, preserveSuffix, repairExistingChapters,
	)
}

func (s *BlueprintService) Export(ctx context.Context, projectID string) (*BlueprintExport, error) {
	export := &BlueprintExport{
		ExportedAt: time.Now(),
		Version:    "1.0",
	}

	// Get blueprint
	bp, err := s.Get(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("get blueprint: %w", err)
	}
	if bp == nil {
		return nil, fmt.Errorf("no blueprint found for project")
	}
	export.Blueprint = *bp

	// Get volumes
	rows, err := s.db.Query(ctx,
		`SELECT id, project_id, volume_num, title, blueprint_id, status, chapter_start, chapter_end,
		        COALESCE(review_comment, ''), created_at, updated_at
		 FROM volumes WHERE project_id = $1 ORDER BY volume_num`, projectID)
	if err != nil {
		return nil, fmt.Errorf("query volumes: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var v models.Volume
		if err := rows.Scan(&v.ID, &v.ProjectID, &v.VolumeNum, &v.Title, &v.BlueprintID, &v.Status,
			&v.ChapterStart, &v.ChapterEnd, &v.ReviewComment, &v.CreatedAt, &v.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan volume: %w", err)
		}
		export.Volumes = append(export.Volumes, v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate volumes: %w", err)
	}

	// Get chapter outlines
	outlines, err := s.outlines.ListChapterOutlines(ctx, projectID, nil)
	if err != nil {
		return nil, fmt.Errorf("list outlines: %w", err)
	}
	export.ChapterOutlines = append(export.ChapterOutlines, outlines...)

	// Get characters
	chars, err := s.characters.List(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("list characters: %w", err)
	}
	export.Characters = chars

	// Get foreshadowings
	fss, err := s.foreshadowings.List(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("list foreshadowings: %w", err)
	}
	export.Foreshadowings = fss

	// Get world bible
	wb, err := s.worldBibles.Get(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("get world bible: %w", err)
	}
	if wb != nil {
		export.WorldBible = wb
	}

	return export, nil
}

func (s *BlueprintService) BlankTemplate(ctx context.Context, projectID string) (*BlueprintExport, error) {
	project, err := s.projectSnapshot(ctx, projectID)
	if err != nil {
		return nil, err
	}
	size, err := resolveBlueprintSize(project, models.GenerateBlueprintRequest{})
	if err != nil {
		return nil, err
	}
	first := 1
	if project.ProjectType == "continuation" {
		continuation, err := loadContinuationContext(ctx, s.db, projectID)
		if err != nil {
			return nil, err
		}
		first = max(first, project.ContinuationStartChapter, continuation.StartChapter)
	}
	last := first + size.chapters - 1
	volumeCount := size.volumes
	plannedVolumes := make([]generatedVolume, volumeCount)
	if err := normalizeVolumeChapterRanges(plannedVolumes, first, last); err != nil {
		return nil, fmt.Errorf("plan blank blueprint volumes: %w", err)
	}
	templateVolumes := make([]models.Volume, 0, volumeCount)
	for i, volume := range plannedVolumes {
		templateVolumes = append(templateVolumes, models.Volume{
			ProjectID: projectID, VolumeNum: i + 1, Title: fmt.Sprintf("第%d卷", i+1),
			ChapterStart: volume.ChapterStart, ChapterEnd: volume.ChapterEnd, Status: "draft",
		})
	}
	template := &BlueprintExport{
		ExportedAt: time.Now(),
		Version:    "1.0",
		Blueprint: models.BookBlueprint{
			ProjectID:      projectID,
			MasterOutline:  json.RawMessage(`"逐卷填写主题、核心冲突、高潮和卷末状态。"`),
			RelationGraph:  json.RawMessage(`"主角-核心对手:填写关系变化;主角-盟友:填写关系变化"`),
			GlobalTimeline: json.RawMessage(`"开篇:填写关键事件;第一卷末:填写转折;结局:填写终局状态"`),
			Status:         "draft",
			Version:        1,
		},
		WorldBible: &models.WorldBible{
			ProjectID: projectID,
			Content: json.RawMessage(`{
  "world_view": "填写世界观总览",
  "era_background": "填写时代背景",
  "geography": "填写地理/舞台",
  "power_system": "填写力量或职业体系",
  "social_structure": "填写社会结构与势力",
  "core_conflict": "填写全书核心冲突"
}`),
			Version: 1,
		},
		Volumes: templateVolumes,
		ChapterOutlines: []models.Outline{
			{ProjectID: projectID, Level: "chapter", OrderNum: first, Title: "填写章节标题", Content: json.RawMessage(`{"events":["填写本章事件1","填写本章事件2","填写本章断章点"]}`), TensionTarget: 5},
		},
		Characters: []models.Character{
			{ProjectID: projectID, Name: "主角姓名", RoleType: "protagonist", Profile: json.RawMessage(`{"description":"填写当前身份、欲望、弱点、初始能力"}`), CurrentState: json.RawMessage(`{}`)},
		},
		Foreshadowings: []models.Foreshadowing{},
	}
	if embed, resolve := fallbackForeshadowingChapters(0, 2, blueprintHierarchyRequest{FirstChapter: first, LastChapter: last}); embed > 0 {
		template.Foreshadowings = append(template.Foreshadowings, models.Foreshadowing{
			ProjectID: projectID, Content: "填写伏笔内容", EmbedMethod: "implicit",
			PlannedEmbedChapter: embed, PlannedResolveChapter: resolve, Priority: 5, Status: "planned",
		})
	}
	return template, nil
}

func (s *BlueprintService) Import(ctx context.Context, projectID string, data *BlueprintExport) error {
	if err := validateBlueprintImport(data); err != nil {
		return err
	}
	stage, err := s.stageBlueprintImport(ctx, projectID, data)
	if err != nil {
		return err
	}
	defer func() {
		cleanupCtx, cancel := backgroundWriteContextFrom(ctx)
		defer cancel()
		if cleanupErr := s.cleanupBlueprintImportStage(cleanupCtx, stage); cleanupErr != nil && s.logger != nil {
			s.logger.Warn("blueprint import staging cleanup failed",
				zap.String("project_id", projectID), zap.Error(cleanupErr))
		}
	}()
	rollbackPlan, err := loadProjectSettlementRollbackPlan(ctx, s.db, projectID)
	if err != nil {
		return err
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer tx.Rollback(ctx)

	if err := verifyBlueprintImportStage(ctx, tx, stage); err != nil {
		return err
	}
	if err := prepareWorldMutationTxWithOptions(
		ctx, tx, projectID, rollbackPlan,
		worldMutationOptions{skipBlueprintInvalidation: true},
	); err != nil {
		return err
	}
	if err := clearBlueprintReplacementDependenciesTx(ctx, tx, projectID); err != nil {
		return err
	}

	// Source IDs never cross project boundaries. A supplied world bible,
	// including {}, is upserted into the target project and its target ID is
	// used by the blueprint. An omitted world bible preserves the target one.
	var worldBibleRef *string
	if data.WorldBible != nil {
		var wbID string
		if err := tx.QueryRow(ctx,
			`INSERT INTO world_bibles (id, project_id, content, version, created_at, updated_at)
			 VALUES ($1, $2, $3, 1, NOW(), NOW())
			 ON CONFLICT (project_id) DO UPDATE
			     SET content    = EXCLUDED.content,
			         version    = world_bibles.version + 1,
			         migration_source = NULL,
			         reference_sources = '{}',
			         updated_at = NOW()
			 RETURNING id`,
			uuid.New().String(), projectID, data.WorldBible.Content).Scan(&wbID); err != nil {
			return fmt.Errorf("import world bible: %w", err)
		}
		worldBibleRef = &wbID
	} else {
		var wbID string
		err := tx.QueryRow(ctx, `SELECT id FROM world_bibles WHERE project_id=$1`, projectID).Scan(&wbID)
		if err != nil && !errors.Is(err, database.ErrNoRows) {
			return fmt.Errorf("load target world bible: %w", err)
		}
		if err == nil {
			worldBibleRef = &wbID
		}
	}

	// Blueprint packages are replacement snapshots. Empty collections clear
	// target-owned data instead of silently retaining stale rows.
	if _, err := tx.Exec(ctx, `DELETE FROM characters WHERE project_id=$1`, projectID); err != nil {
		return fmt.Errorf("clear characters: %w", err)
	}
	if err := publishBlueprintCharacters(ctx, tx, stage); err != nil {
		return err
	}

	if _, err := tx.Exec(ctx, `DELETE FROM foreshadowings WHERE project_id=$1`, projectID); err != nil {
		return fmt.Errorf("clear foreshadowings: %w", err)
	}
	if err := publishBlueprintForeshadowings(ctx, tx, stage); err != nil {
		return err
	}

	// RETURNING must be scanned: on conflict the source-generated ID does not
	// identify the existing target blueprint.
	var bpID string
	if err := tx.QueryRow(ctx,
		`INSERT INTO book_blueprints (id, project_id, world_bible_ref, master_outline, relation_graph, global_timeline, status, version, created_at, updated_at, plan_mode)
		 VALUES ($1, $2, $3, $4, $5, $6, 'draft', 1, NOW(), NOW(), $7)
		 ON CONFLICT (project_id) DO UPDATE SET
		     plan_mode = EXCLUDED.plan_mode,
		     world_bible_ref = EXCLUDED.world_bible_ref,
		     master_outline = EXCLUDED.master_outline,
		     relation_graph = EXCLUDED.relation_graph,
		     global_timeline = EXCLUDED.global_timeline,
		     status = 'draft',
		     review_comment = '',
		     error_message = NULL,
		     version = book_blueprints.version + 1,
		     updated_at = NOW()
		 RETURNING id`,
		uuid.New().String(), projectID, worldBibleRef, data.Blueprint.MasterOutline,
		data.Blueprint.RelationGraph, data.Blueprint.GlobalTimeline, data.Blueprint.PlanMode).Scan(&bpID); err != nil {
		return fmt.Errorf("import blueprint: %w", err)
	}

	if _, err := tx.Exec(ctx, `UPDATE chapters SET volume_id=NULL WHERE project_id=$1`, projectID); err != nil {
		return fmt.Errorf("clear chapter volume refs: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM volumes WHERE project_id=$1`, projectID); err != nil {
		return fmt.Errorf("clear volumes: %w", err)
	}
	if err := publishBlueprintVolumes(ctx, tx, stage, bpID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx,
		`UPDATE chapters
		 SET volume_id = (
		     SELECT v.id FROM volumes v
		     WHERE v.project_id=chapters.project_id
		       AND chapters.chapter_num BETWEEN v.chapter_start AND v.chapter_end
		     ORDER BY v.volume_num, v.id LIMIT 1
		 )
		 WHERE project_id=$1`, projectID); err != nil {
		return fmt.Errorf("assign imported volumes to chapters: %w", err)
	}

	if _, err := tx.Exec(ctx,
		`DELETE FROM outlines WHERE project_id=$1 AND level='chapter' AND source_ref_id IS NULL`, projectID); err != nil {
		return fmt.Errorf("clear chapter outlines: %w", err)
	}
	if err := publishBlueprintOutlines(ctx, tx, stage); err != nil {
		return err
	}

	if _, err := queueProjectRAGRebuildAfterMutation(ctx, tx, projectID); err != nil {
		return fmt.Errorf("queue RAG rebuild after blueprint import: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit import: %w", err)
	}

	s.logger.Info("blueprint imported successfully",
		zap.String("project_id", projectID),
		zap.Int("volumes", len(data.Volumes)),
		zap.Int("chapter_outlines", len(data.ChapterOutlines)),
		zap.Int("characters", len(data.Characters)),
		zap.Int("foreshadowings", len(data.Foreshadowings)))
	return nil
}
