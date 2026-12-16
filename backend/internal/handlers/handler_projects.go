package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
	"github.com/novelbuilder/backend/internal/services"
	"github.com/novelbuilder/backend/internal/workflow"
	"go.uber.org/zap"
)

// ── Project CRUD ──────────────────────────────────────────────────────────────

func (h *Handler) ListProjects(c *gin.Context) {
	session := currentUser(c)
	projects, err := h.projects.ListForUser(c.Request.Context(), session.UserID, isAdmin(session))
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"data": projects})
}

func (h *Handler) CreateProject(c *gin.Context) {
	var req models.CreateProjectRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	project, err := h.projects.CreateForOwner(c.Request.Context(), req, currentUser(c).UserID)
	if err != nil {
		if errors.Is(err, services.ErrInvalidProjectRequest) {
			c.JSON(400, gin.H{"error": err.Error()})
		} else {
			c.JSON(500, gin.H{"error": err.Error()})
		}
		return
	}
	c.JSON(201, gin.H{"data": project})
}

func (h *Handler) GetProject(c *gin.Context) {
	project, err := h.projects.Get(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	if project == nil {
		c.JSON(404, gin.H{"error": "project not found"})
		return
	}
	c.JSON(200, gin.H{"data": project})
}

func (h *Handler) UpdateProject(c *gin.Context) {
	var req models.CreateProjectRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	project, err := h.projects.Update(c.Request.Context(), c.Param("id"), req)
	if err != nil {
		if errors.Is(err, services.ErrInvalidProjectRequest) {
			c.JSON(400, gin.H{"error": err.Error()})
		} else {
			c.JSON(500, gin.H{"error": err.Error()})
		}
		return
	}
	c.JSON(200, gin.H{"data": project})
}

func (h *Handler) DeleteProject(c *gin.Context) {
	projectID := c.Param("id")
	previousStatus, err := h.projects.ClaimDeletion(c.Request.Context(), projectID)
	resumingDeletion := errors.Is(err, services.ErrProjectDeletionInProgress)
	if resumingDeletion {
		err = nil
	}
	if errors.Is(err, services.ErrProjectNotFound) {
		c.JSON(404, gin.H{"error": "project not found"})
		return
	}
	if errors.Is(err, services.ErrProjectHasExternalPublication) {
		c.JSON(409, gin.H{"error": err.Error(), "message": "项目存在正在发布、已发布或结果不确定的外部章节，本地删除无法撤销远端内容。"})
		return
	}
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	deleted := false
	restoreOnFailure := !resumingDeletion
	defer func() {
		if deleted || !restoreOnFailure {
			return
		}
		restoreStatus := previousStatus
		if restoreStatus == "active" {
			restoreStatus = "paused"
		}
		restoreCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if restoreErr := h.projects.RestoreAfterFailedDeletion(restoreCtx, projectID, restoreStatus); restoreErr != nil {
			h.logger.Error("restore project after failed deletion", zap.String("project_id", projectID), zap.Error(restoreErr))
		}
	}()

	agentErr := h.cancelProjectAgentSessions(c.Request.Context(), projectID)
	_, taskErr := h.taskQueue.CancelProjectWithTransition(
		c.Request.Context(), projectID, h.projectArtifactTransition(),
	)
	if err := errors.Join(agentErr, taskErr); err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	waitCtx, cancel := context.WithTimeout(c.Request.Context(), 15*time.Second)
	err = h.taskQueue.WaitProjectStopped(waitCtx, projectID)
	cancel()
	if err != nil {
		c.JSON(409, gin.H{"error": err.Error(), "message": "项目任务尚未安全停止，请稍后重试删除。"})
		return
	}
	// Project cleanup commits bounded batches. Preserve its deleting lease after
	// this point so a retry continues safely instead of exposing partial data.
	restoreOnFailure = false
	if err := h.projects.Delete(c.Request.Context(), projectID); err != nil {
		if errors.Is(err, services.ErrProjectDeletionPending) {
			c.JSON(409, gin.H{"error": err.Error(), "message": "项目清理尚未完成，已保留删除状态，请重试。"})
		} else if errors.Is(err, services.ErrProjectHasExternalPublication) {
			c.JSON(409, gin.H{"error": err.Error()})
		} else {
			c.JSON(500, gin.H{"error": err.Error()})
		}
		return
	}
	deleted = true
	c.Status(204)
}

func (h *Handler) UpdateProjectState(c *gin.Context) {
	projectID := c.Param("id")
	action := c.Param("action")
	if action == "" {
		var req models.ProjectStateRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(400, gin.H{"error": err.Error()})
			return
		}
		action = req.Action
	}

	project, err := h.projects.Get(c.Request.Context(), projectID)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	if project == nil {
		c.JSON(404, gin.H{"error": "project not found"})
		return
	}

	fail := func(err error) {
		if errors.Is(err, services.ErrInvalidProjectTransition) ||
			errors.Is(err, services.ErrProjectLifecycleSuperseded) {
			c.JSON(409, gin.H{"error": err.Error()})
		} else {
			c.JSON(500, gin.H{"error": err.Error()})
		}
	}
	waitForTasks := func() error {
		waitCtx, cancel := context.WithTimeout(c.Request.Context(), 15*time.Second)
		defer cancel()
		return h.taskQueue.WaitProjectStopped(waitCtx, projectID)
	}

	var affected int64
	switch action {
	case "start", "resume", "continue":
		// Always fence a resume through paused first, including an already-active
		// project. This creates a fresh lifecycle revision so a concurrent pause
		// cannot be overwritten by a stale final activation.
		_, lifecycleRevision, stateErr := h.projects.TransitionStatusWithLifecycleRevision(
			c.Request.Context(), projectID, "paused", "draft", "active", "paused", "terminated",
		)
		if stateErr != nil {
			fail(stateErr)
			return
		}
		agentErr := h.cancelProjectAgentSessions(c.Request.Context(), projectID)
		// A resume must never reactivate queue work while a sidecar agent may
		// still be writing. Pause and drain the local queue even when the
		// sidecar cancellation fails, then leave the project paused for a
		// deliberate retry instead of allowing a mixed active state.
		_, pauseErr := h.taskQueue.PauseProjectWithTransitionAtLifecycleRevision(
			c.Request.Context(), projectID, lifecycleRevision, h.projectArtifactTransition(),
		)
		var stopErr error
		if pauseErr == nil {
			stopErr = waitForTasks()
		}
		if err := errors.Join(agentErr, pauseErr, stopErr); err != nil {
			fail(err)
			return
		}
		var taskErr error
		affected, taskErr = h.taskQueue.ResumeProjectWithGenerationSettingsAndActivateTransitionAtLifecycleRevision(
			c.Request.Context(), projectID, lifecycleRevision, h.projectArtifactTransition(),
		)
		if taskErr != nil {
			fail(taskErr)
			return
		}
		c.JSON(200, gin.H{"status": "resumed", "project_status": "active", "affected_tasks": affected})
		return
	case "pause":
		_, lifecycleRevision, stateErr := h.projects.TransitionStatusWithLifecycleRevision(
			c.Request.Context(), projectID, "paused", "draft", "active", "paused",
		)
		if stateErr != nil {
			fail(stateErr)
			return
		}
		agentErr := h.cancelProjectAgentSessions(c.Request.Context(), projectID)
		var taskErr error
		affected, taskErr = h.taskQueue.PauseProjectWithTransitionAtLifecycleRevision(
			c.Request.Context(), projectID, lifecycleRevision, h.projectArtifactTransition(),
		)
		if taskErr == nil {
			stopErr := waitForTasks()
			taskErr = stopErr
		}
		taskErr = errors.Join(agentErr, taskErr)
		if taskErr != nil {
			fail(taskErr)
			return
		}
		c.JSON(200, gin.H{"status": "paused", "project_status": "paused", "affected_tasks": affected})
		return
	case "terminate", "cancel":
		_, lifecycleRevision, stateErr := h.projects.TransitionStatusWithLifecycleRevision(
			c.Request.Context(), projectID, "terminated", "draft", "active", "paused", "terminated",
		)
		if stateErr != nil {
			fail(stateErr)
			return
		}
		agentErr := h.cancelProjectAgentSessions(c.Request.Context(), projectID)
		var taskErr error
		affected, taskErr = h.taskQueue.CancelProjectWithTransitionAtLifecycleRevision(
			c.Request.Context(), projectID, lifecycleRevision, h.projectArtifactTransition(),
		)
		if taskErr == nil {
			stopErr := waitForTasks()
			taskErr = stopErr
		}
		taskErr = errors.Join(agentErr, taskErr)
		if taskErr != nil {
			fail(taskErr)
			return
		}
		c.JSON(200, gin.H{"status": "terminated", "project_status": "terminated", "affected_tasks": affected})
		return
	case "reset":
		_, lifecycleRevision, stateErr := h.projects.TransitionStatusWithLifecycleRevision(
			c.Request.Context(), projectID, "paused", "draft", "active", "paused", "terminated", "completed",
		)
		if stateErr != nil {
			fail(stateErr)
			return
		}
		agentErr := h.cancelProjectAgentSessions(c.Request.Context(), projectID)
		var taskErr error
		affected, taskErr = h.taskQueue.ResetProjectTasksWithTransitionAtLifecycleRevision(
			c.Request.Context(), projectID, lifecycleRevision, h.projectArtifactTransition(),
		)
		if taskErr == nil {
			stopErr := waitForTasks()
			taskErr = stopErr
		}
		taskErr = errors.Join(agentErr, taskErr)
		if taskErr == nil {
			taskErr = h.projects.TransitionStatusAtLifecycleRevision(
				c.Request.Context(), projectID, "draft", lifecycleRevision, "paused",
			)
		}
		if taskErr != nil {
			fail(taskErr)
			return
		}
		c.JSON(200, gin.H{"status": "reset", "project_status": "draft", "affected_tasks": affected})
		return
	default:
		c.JSON(400, gin.H{"error": "unsupported project state action"})
		return
	}
}

func projectArtifactStateQueries(state string) ([]string, error) {
	var queries []string
	switch state {
	case "paused":
		queries = []string{
			`UPDATE book_blueprints SET status='paused', error_message='', updated_at=NOW()
			 WHERE project_id=$1 AND status='generating'`,
			`UPDATE reference_materials SET fetch_status='paused', fetch_error=''
			 WHERE project_id=$1 AND fetch_status='downloading'`,
			`UPDATE reference_materials SET status='paused'
			 WHERE project_id=$1 AND status='analyzing'`,
			`UPDATE reference_analysis_jobs SET status='paused', updated_at=NOW()
			 WHERE project_id=$1 AND status IN ('pending','running')`,
			`UPDATE chapter_imports SET status='paused', error_message='', updated_at=NOW()
			 WHERE project_id=$1 AND status IN ('queued','processing')`,
		}
	case "running":
		queries = []string{
			`UPDATE book_blueprints SET status='generating', error_message='', updated_at=NOW()
			 WHERE project_id=$1 AND status='paused'`,
			`UPDATE reference_materials SET fetch_status='downloading', fetch_error=''
			 WHERE project_id=$1 AND fetch_status='paused'`,
			`UPDATE reference_materials SET status='analyzing'
			 WHERE project_id=$1 AND status='paused'`,
			`UPDATE reference_analysis_jobs SET status='pending', error_message='', updated_at=NOW()
			 WHERE project_id=$1 AND status='paused'`,
			`UPDATE chapter_imports SET status='queued', error_message='', updated_at=NOW()
			 WHERE project_id=$1 AND status='paused'`,
		}
	case "cancelled":
		queries = []string{
			`UPDATE book_blueprints SET status='failed', error_message='project terminated', updated_at=NOW()
			 WHERE project_id=$1 AND status IN ('generating','paused')`,
			`UPDATE reference_materials SET fetch_status='failed', fetch_error='project terminated'
			 WHERE project_id=$1 AND fetch_status IN ('downloading','paused')`,
			`UPDATE reference_materials SET status='failed'
			 WHERE project_id=$1 AND status IN ('analyzing','paused')`,
			`UPDATE reference_analysis_jobs SET status='cancelled', updated_at=NOW()
			 WHERE project_id=$1 AND status IN ('pending','running','paused')`,
			`UPDATE chapter_imports SET status='failed', error_message='project terminated', updated_at=NOW()
			 WHERE project_id=$1 AND status IN ('processing','paused','queued')`,
		}
	case "reset":
		queries = []string{
			`UPDATE book_blueprints SET status='draft', error_message='reset requested', updated_at=NOW()
			 WHERE project_id=$1 AND status IN ('generating','paused','failed')`,
			`UPDATE reference_materials SET fetch_status='failed', fetch_error='reset requested'
			 WHERE project_id=$1 AND fetch_status IN ('downloading','paused')`,
			`UPDATE reference_materials SET status='failed'
			 WHERE project_id=$1 AND status IN ('analyzing','paused')`,
			`UPDATE reference_analysis_jobs SET status='cancelled', updated_at=NOW()
			 WHERE project_id=$1 AND status IN ('pending','running','paused')`,
			`UPDATE chapter_imports SET status='failed', error_message='reset requested', updated_at=NOW()
			 WHERE project_id=$1 AND status IN ('processing','paused','queued')`,
		}
	default:
		return nil, fmt.Errorf("unsupported project artifact state %q", state)
	}
	return queries, nil
}

func (h *Handler) syncProjectArtifactState(ctx context.Context, projectID, state string) error {
	queries, err := projectArtifactStateQueries(state)
	if err != nil {
		return err
	}
	tx, err := h.projects.DB().Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin project artifact state sync: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := syncProjectArtifactStateTx(ctx, tx, projectID, queries); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit project artifact state sync: %w", err)
	}
	return nil
}

func (h *Handler) projectArtifactTransition() services.ProjectTaskStopTransition {
	return func(ctx context.Context, tx *database.Tx, projectID, state string, taskIDs []string) error {
		if isTaskStopArtifactState(state) && len(taskIDs) > 0 {
			if h.chapters == nil {
				return fmt.Errorf("project chapter state service is unavailable")
			}
			if err := h.chapters.RollbackStoppedProjectChapterTasksTx(ctx, tx, projectID, taskIDs); err != nil {
				return fmt.Errorf("roll back stopped project chapter tasks: %w", err)
			}
		}
		if len(taskIDs) > 0 {
			return nil
		}
		queries, err := projectArtifactStateQueries(state)
		if err != nil {
			return err
		}
		return syncProjectArtifactStateTx(ctx, tx, projectID, queries)
	}
}

func syncProjectArtifactStateTx(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
	queries []string,
) error {
	for index, query := range queries {
		if _, err := tx.Exec(ctx, query, projectID); err != nil {
			return fmt.Errorf("sync project artifact state %d: %w", index+1, err)
		}
	}
	return nil
}

// ── Blueprint Workflow ────────────────────────────────────────────────────────

func (h *Handler) GenerateBlueprint(c *gin.Context) {
	var req models.GenerateBlueprintRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	projectID := c.Param("id")
	bp, runID, err := h.blueprints.PrepareGenerate(c.Request.Context(), projectID, req)
	if err != nil {
		if errors.Is(err, services.ErrBlueprintGenerationInProgress) {
			c.JSON(409, gin.H{"error": err.Error(), "code": "BP_001"})
		} else if errors.Is(err, services.ErrInvalidBlueprintRequest) {
			c.JSON(400, gin.H{"error": err.Error()})
		} else {
			c.JSON(500, gin.H{"error": err.Error()})
		}
		return
	}
	markQueueFailure := func(cause error) error {
		writeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, stateErr := h.projects.DB().Exec(writeCtx,
			`UPDATE book_blueprints SET status = 'failed', error_message = $2, updated_at = NOW() WHERE id = $1`,
			bp.ID, "failed to enqueue blueprint generation: "+cause.Error()); stateErr != nil {
			cause = errors.Join(cause, fmt.Errorf("mark blueprint enqueue failure: %w", stateErr))
		}
		if runErr := h.workflow.CompleteRun(writeCtx, runID, "failed"); runErr != nil {
			cause = errors.Join(cause, fmt.Errorf("mark blueprint workflow failed: %w", runErr))
		}
		return cause
	}
	payload, err := json.Marshal(models.BlueprintGenerateTaskPayload{
		Request:     req,
		BlueprintID: bp.ID,
		RunID:       runID,
	})
	if err != nil {
		err = markQueueFailure(fmt.Errorf("encode blueprint task: %w", err))
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	task, err := h.taskQueue.Enqueue(c.Request.Context(), models.CreateTaskRequest{
		ProjectID:   projectID,
		TaskType:    "blueprint_generate",
		Payload:     payload,
		Priority:    8,
		MaxAttempts: 3,
	})
	if err != nil {
		err = markQueueFailure(err)
		c.JSON(taskQueueEnqueueHTTPStatus(err), gin.H{"error": err.Error()})
		return
	}
	// 202: generation is tracked by task_queue; caller should poll blueprint/task status.
	c.JSON(202, gin.H{"data": bp, "task_id": task.ID, "status": "queued"})
}

func (h *Handler) GetBlueprint(c *gin.Context) {
	bp, err := h.blueprints.Get(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	if bp == nil {
		c.JSON(404, gin.H{"error": "blueprint not found"})
		return
	}
	c.JSON(200, gin.H{"data": bp})
}

func (h *Handler) UpdateBlueprint(c *gin.Context) {
	var req models.UpdateBlueprintRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	bp, err := h.blueprints.Update(c.Request.Context(), c.Param("id"), req)
	if err != nil {
		if errors.Is(err, workflow.ErrOptimisticLock) {
			c.JSON(409, gin.H{"error": err.Error(), "code": "WF_006", "message": "当前蓝图版本已过期，请刷新后重试。"})
		} else {
			c.JSON(500, gin.H{"error": err.Error()})
		}
		return
	}
	c.JSON(200, gin.H{"data": bp})
}

func (h *Handler) SubmitBlueprintReview(c *gin.Context) {
	if err := h.blueprints.SubmitReview(c.Request.Context(), c.Param("id")); err != nil {
		if writeBlueprintReviewError(c, err) {
			return
		}
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"status": "pending_review"})
}

func (h *Handler) ApproveBlueprint(c *gin.Context) {
	var req models.ReviewRequest
	if !bindOptionalJSON(c, &req) {
		return
	}
	if err := h.blueprints.Approve(c.Request.Context(), c.Param("id"), req.ReviewComment); err != nil {
		if writeBlueprintReviewError(c, err) {
			return
		}
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"status": "approved"})
}

func (h *Handler) RejectBlueprint(c *gin.Context) {
	var req models.ReviewRequest
	if !bindOptionalJSON(c, &req) {
		return
	}
	if err := h.blueprints.Reject(c.Request.Context(), c.Param("id"), req.ReviewComment); err != nil {
		if writeBlueprintReviewError(c, err) {
			return
		}
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"status": "rejected"})
}

func writeBlueprintReviewError(c *gin.Context, err error) bool {
	switch {
	case errors.Is(err, services.ErrInvalidBlueprintTransition), errors.Is(err, workflow.ErrInvalidTransition):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return true
	case errors.Is(err, database.ErrNoRows):
		c.JSON(http.StatusNotFound, gin.H{"error": "blueprint not found"})
		return true
	default:
		return false
	}
}

func (h *Handler) ExportBlueprint(c *gin.Context) {
	export, err := h.blueprints.Export(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.Header("Content-Disposition", `attachment; filename="blueprint.json"`)
	c.JSON(200, export)
}

func (h *Handler) ExportBlueprintTemplate(c *gin.Context) {
	export, err := h.blueprints.BlankTemplate(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.Header("Content-Disposition", `attachment; filename="blueprint-template.json"`)
	c.JSON(200, export)
}

func (h *Handler) ImportBlueprint(c *gin.Context) {
	var data services.BlueprintExport
	maxBytes := services.BlueprintImportMaxBytes()
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBytes)
	decoder := json.NewDecoder(c.Request.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&data); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{
				"error": fmt.Sprintf("blueprint bundle exceeds %d bytes", maxBytes),
			})
			return
		}
		c.JSON(400, gin.H{"error": "invalid blueprint bundle: " + err.Error()})
		return
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		c.JSON(400, gin.H{"error": "invalid blueprint bundle: trailing JSON data"})
		return
	}
	projectID := c.Param("id")
	if err := h.blueprints.Import(c.Request.Context(), projectID, &data); err != nil {
		if errors.Is(err, services.ErrInvalidBlueprintImport) {
			c.JSON(400, gin.H{"error": err.Error()})
			return
		}
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	response := gin.H{"status": "imported"}
	graphTask, err := h.queueProjectGraphSync(c.Request.Context(), projectID)
	if err != nil {
		h.logger.Warn("blueprint imported but graph sync could not be queued",
			zap.String("project_id", projectID), zap.Error(err))
		response["warning"] = "blueprint imported; graph sync could not be queued"
	} else {
		response["graph_sync_task_id"] = graphTask.ID
	}
	c.JSON(200, response)
}

func (h *Handler) GenerateChapterOutlines(c *gin.Context) {
	var req models.ChapterOutlineGenerateTaskPayload
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	// Runtime settings are server-owned task snapshots. Requests change them
	// only through the project generation-settings endpoint.
	req.GenerationSettings = nil
	if req.VolumeNum <= 0 {
		c.JSON(400, gin.H{"error": "volume_num must be at least 1"})
		return
	}
	if req.BatchSize <= 0 {
		req.BatchSize = 10 // Default: generate 10 chapters at a time (smaller batches to avoid timeout)
	}
	if req.BatchSize > services.MaxChapterOutlineBatchSize {
		c.JSON(400, gin.H{"error": fmt.Sprintf("batch_size must not exceed %d", services.MaxChapterOutlineBatchSize)})
		return
	}
	if req.StartChapter < 0 {
		c.JSON(400, gin.H{"error": "start_chapter cannot be negative"})
		return
	}
	if req.RepairExistingChapters {
		if req.StartChapter == 0 {
			c.JSON(400, gin.H{"error": "repair_existing_chapters requires start_chapter"})
			return
		}
		if req.ChainVolumes {
			c.JSON(400, gin.H{"error": "repair_existing_chapters cannot be combined with chain_volumes"})
			return
		}
		// Repair mode replaces one bounded outline batch at a time. Keeping the
		// old suffix until each follow-up commits prevents a partial provider or
		// task failure from leaving later written chapters without planning data.
		req.PreserveSuffix = true
	}
	var volumeStart, volumeEnd int
	if err := h.projects.DB().QueryRow(c.Request.Context(),
		`SELECT chapter_start, chapter_end FROM volumes WHERE project_id=$1 AND volume_num=$2`,
		c.Param("id"), req.VolumeNum).Scan(&volumeStart, &volumeEnd); err != nil {
		c.JSON(404, gin.H{"error": "volume not found"})
		return
	}
	if volumeStart <= 0 || volumeEnd < volumeStart {
		c.JSON(400, gin.H{"error": "volume has an invalid chapter range"})
		return
	}
	if req.StartChapter > 0 {
		if req.StartChapter < volumeStart || req.StartChapter > volumeEnd {
			c.JSON(400, gin.H{"error": fmt.Sprintf("start_chapter must be between %d and %d", volumeStart, volumeEnd)})
			return
		}
		var writtenChapters int
		if err := h.projects.DB().QueryRow(c.Request.Context(),
			`SELECT COUNT(*) FROM chapters WHERE project_id=$1 AND chapter_num BETWEEN $2 AND $3`,
			c.Param("id"), req.StartChapter, volumeEnd).Scan(&writtenChapters); err != nil {
			c.JSON(500, gin.H{"error": err.Error()})
			return
		}
		if writtenChapters > 0 && !req.RepairExistingChapters {
			c.JSON(409, gin.H{"error": fmt.Sprintf("无法从第%d章重写细纲：该范围已有%d章正文，请先处理正文后再重建细纲", req.StartChapter, writtenChapters)})
			return
		}
	}
	if req.PreserveSuffix {
		if req.StartChapter == 0 {
			c.JSON(400, gin.H{"error": "preserve_suffix requires start_chapter"})
			return
		}
		if req.ChainVolumes {
			c.JSON(400, gin.H{"error": "preserve_suffix cannot be combined with chain_volumes"})
			return
		}
		var outlineCount int
		if err := h.projects.DB().QueryRow(c.Request.Context(),
			`SELECT COUNT(DISTINCT order_num) FROM outlines
			 WHERE project_id=$1 AND level='chapter' AND source_ref_id IS NULL
			   AND order_num BETWEEN $2 AND $3`,
			c.Param("id"), volumeStart, volumeEnd,
		).Scan(&outlineCount); err != nil {
			c.JSON(500, gin.H{"error": err.Error()})
			return
		}
		if outlineCount != volumeEnd-volumeStart+1 {
			c.JSON(409, gin.H{"error": "preserve_suffix requires all outlines in the volume to exist"})
			return
		}
	}
	// These fields are durable worker checkpoints, never client instructions.
	req.ResetServerCheckpoint()
	// Create async task
	payload, err := json.Marshal(req)
	if err != nil {
		c.JSON(500, gin.H{"error": "failed to encode chapter outline task: " + err.Error()})
		return
	}
	task, err := h.taskQueue.EnqueueExclusiveProjectTask(c.Request.Context(), models.CreateTaskRequest{
		ProjectID:   c.Param("id"),
		TaskType:    "generate_chapter_outlines",
		Payload:     payload,
		Priority:    5,
		MaxAttempts: 3,
	})
	if err != nil {
		if errors.Is(err, services.ErrTaskAlreadyActive) {
			c.JSON(409, gin.H{"error": "该项目已有章节细纲任务正在排队、运行或暂停"})
			return
		}
		h.logger.Error("failed to enqueue chapter outline generation",
			zap.String("project_id", c.Param("id")),
			zap.Int("volume_num", req.VolumeNum),
			zap.Error(err))
		c.JSON(taskQueueEnqueueHTTPStatus(err), gin.H{"error": err.Error()})
		return
	}

	h.logger.Info("chapter outline generation task created",
		zap.String("project_id", c.Param("id")),
		zap.String("task_id", task.ID),
		zap.Int("volume_num", req.VolumeNum),
		zap.Int("batch_size", req.BatchSize),
		zap.Bool("chain_volumes", req.ChainVolumes))
	c.JSON(202, gin.H{"status": "queued", "task_id": task.ID, "message": "章节大纲生成任务已创建，请在任务队列查看进度"})
}

func (h *Handler) ListChapterOutlines(c *gin.Context) {
	var volumeNum *int
	if v := c.Query("volume_num"); v != "" {
		var vn int
		if _, err := fmt.Sscanf(v, "%d", &vn); err == nil {
			volumeNum = &vn
		}
	}

	outlines, err := h.outlines.ListChapterOutlines(c.Request.Context(), c.Param("id"), volumeNum)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"data": outlines})
}

// ── World Bible ───────────────────────────────────────────────────────────────

func (h *Handler) GetWorldBible(c *gin.Context) {
	wb, err := h.worldBibles.Get(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	if wb == nil {
		c.JSON(404, gin.H{"error": "world bible not found"})
		return
	}
	c.JSON(200, gin.H{"data": wb})
}

func (h *Handler) UpdateWorldBible(c *gin.Context) {
	var body json.RawMessage
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	wb, err := h.worldBibles.Update(c.Request.Context(), c.Param("id"), body)
	if err != nil {
		writeWorldDataError(c, err)
		return
	}
	h.queueProjectGraphSyncBestEffort(c.Request.Context(), c.Param("id"))
	c.JSON(200, gin.H{"data": wb})
}

func (h *Handler) GetConstitution(c *gin.Context) {
	wbc, err := h.worldBibles.GetConstitution(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	if wbc == nil {
		c.JSON(404, gin.H{"error": "constitution not found"})
		return
	}
	c.JSON(200, gin.H{"data": wbc})
}

func (h *Handler) UpdateConstitution(c *gin.Context) {
	var body struct {
		ImmutableRules   json.RawMessage `json:"immutable_rules"`
		MutableRules     json.RawMessage `json:"mutable_rules"`
		ForbiddenAnchors json.RawMessage `json:"forbidden_anchors"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	wbc, err := h.worldBibles.UpdateConstitution(c.Request.Context(), c.Param("id"),
		body.ImmutableRules, body.MutableRules, body.ForbiddenAnchors)
	if err != nil {
		writeWorldDataError(c, err)
		return
	}
	h.queueProjectGraphSyncBestEffort(c.Request.Context(), c.Param("id"))
	c.JSON(200, gin.H{"data": wbc})
}

// ── Fan Fiction Settings ──────────────────────────────────────────────────────

// ExportWorldBible streams a JSON bundle containing the world bible + constitution.
func (h *Handler) ExportWorldBible(c *gin.Context) {
	projectID := c.Param("id")
	bundle, err := h.worldBibles.Export(c.Request.Context(), projectID)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.Header("Content-Disposition", `attachment; filename="world_bible.json"`)
	c.JSON(200, bundle)
}

// ImportWorldBible accepts a versioned JSON bundle and replaces the included world state.
func (h *Handler) ImportWorldBible(c *gin.Context) {
	projectID := c.Param("id")
	var bundle services.WorldBibleBundle
	maxWorldBibleImportBytes := services.WorldBibleImportMaxBytes()
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxWorldBibleImportBytes)
	decoder := json.NewDecoder(c.Request.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&bundle); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{
				"error": fmt.Sprintf("world bible bundle exceeds %d bytes", maxWorldBibleImportBytes),
			})
			return
		}
		c.JSON(400, gin.H{"error": "invalid bundle JSON: " + err.Error()})
		return
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		c.JSON(400, gin.H{"error": "invalid bundle JSON: trailing JSON data"})
		return
	}
	if err := h.worldBibles.Import(c.Request.Context(), projectID, &bundle); err != nil {
		writeWorldDataError(c, err)
		return
	}
	h.queueProjectGraphSyncBestEffort(c.Request.Context(), projectID)
	c.JSON(200, gin.H{"status": "imported"})
}

func (h *Handler) UpdateProjectFanfic(c *gin.Context) {
	projectID := c.Param("id")
	var req models.UpdateProjectFanficRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	if req.FanficMode != nil {
		allowed := map[string]bool{"canon": true, "au": true, "ooc": true, "cp": true, "": true}
		if !allowed[*req.FanficMode] {
			c.JSON(400, gin.H{"error": "fanfic_mode must be one of: canon, au, ooc, cp"})
			return
		}
	}
	if err := h.projects.UpdateFanfic(c.Request.Context(), projectID, req.FanficMode, req.FanficSourceText); err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"ok": true})
}

// ── Auto-Write Daemon ─────────────────────────────────────────────────────────

func (h *Handler) SetAutoWrite(c *gin.Context) {
	projectID := c.Param("id")
	var req models.AutoWriteRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	if req.IntervalMinutes < 0 || req.IntervalMinutes > 1440 {
		c.JSON(400, gin.H{"error": "interval_minutes must be 0 (disabled) or between 1 and 1440"})
		return
	}
	enabled := req.IntervalMinutes > 0
	interval := req.IntervalMinutes
	if interval <= 0 {
		interval = 60
	}
	if err := h.projects.SetAutoWrite(c.Request.Context(), projectID, enabled, interval); err != nil {
		switch {
		case errors.Is(err, services.ErrProjectNotFound):
			c.JSON(404, gin.H{"error": "project not found"})
		case errors.Is(err, services.ErrInvalidProjectRequest):
			c.JSON(400, gin.H{"error": err.Error()})
		default:
			c.JSON(500, gin.H{"error": err.Error()})
		}
		return
	}
	c.JSON(200, gin.H{"auto_write_enabled": enabled, "auto_write_interval": interval})
}

// SetContinuationMode marks a project as a continuation of an imported reference book.
// The reference book's last chapters will be used as prior context when generating the first new chapters.
func (h *Handler) SetContinuationMode(c *gin.Context) {
	projectID := c.Param("id")
	var req struct {
		RefID        string `json:"ref_id" binding:"required"`
		StartChapter int    `json:"start_chapter"` // first AI-generated chapter number
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	if err := h.projects.SetContinuationMode(c.Request.Context(), projectID, req.RefID, req.StartChapter); err != nil {
		if errors.Is(err, services.ErrInvalidProjectRequest) {
			c.JSON(400, gin.H{"error": err.Error()})
		} else {
			c.JSON(500, gin.H{"error": err.Error()})
		}
		return
	}
	project, err := h.projects.Get(c.Request.Context(), projectID)
	if err != nil || project == nil {
		c.JSON(500, gin.H{"error": "continuation mode saved but project reload failed"})
		return
	}
	c.JSON(200, gin.H{"project_type": "continuation", "continuation_ref_id": req.RefID, "continuation_start_chapter": project.ContinuationStartChapter})
}
