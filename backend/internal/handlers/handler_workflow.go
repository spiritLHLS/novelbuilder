package handlers

import (
	"errors"
	"fmt"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
	"github.com/novelbuilder/backend/internal/services"
	"github.com/novelbuilder/backend/internal/workflow"
	"go.uber.org/zap"
)

func (h *Handler) StartWorkflow(c *gin.Context) {
	projectID := c.Param("id")
	strictReview := true
	if raw, found, err := h.systemSettings.Get(c.Request.Context(), "strict_review"); err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	} else if found {
		parsed, parseErr := strconv.ParseBool(raw)
		if parseErr != nil {
			c.JSON(500, gin.H{"error": "invalid strict_review system setting"})
			return
		}
		strictReview = parsed
	}
	runID, resumed, err := h.workflow.ResumeOrCreateRun(c.Request.Context(), projectID, strictReview)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	if err := h.workflow.SetStrictReview(c.Request.Context(), runID, strictReview); err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	// InitRunSteps is idempotent, so it also repairs a previously interrupted run.
	if initErr := h.workflow.InitRunSteps(c.Request.Context(), runID, projectID); initErr != nil {
		if !resumed {
			_ = h.workflow.CompleteRun(c.Request.Context(), runID, "failed")
		}
		h.logger.Error("StartWorkflow: failed to init run steps",
			zap.String("run_id", runID), zap.Error(initErr))
		c.JSON(500, gin.H{"error": "failed to initialize workflow: " + initErr.Error()})
		return
	}
	status := 201
	if resumed {
		status = 200
	}
	c.JSON(status, gin.H{"data": gin.H{"run_id": runID, "resumed": resumed}})
}

func (h *Handler) GetWorkflowHistory(c *gin.Context) {
	history, err := h.workflow.GetRunHistory(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"data": history})
}

func (h *Handler) WorkflowRollback(c *gin.Context) {
	var req models.RollbackRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	projectID, affected, err := h.chapters.RollbackWorkflow(
		c.Request.Context(), c.Param("id"), req.TargetStepID, req.Reason,
	)
	if err != nil {
		if errors.Is(err, workflow.ErrSnapshotNotFound) {
			c.JSON(404, gin.H{"error": err.Error(), "code": "WF_005", "message": "未找到可回退快照。"})
			return
		}
		if writeChapterMutationConflict(c, err) {
			return
		}
		if errors.Is(err, workflow.ErrInvalidTransition) {
			c.JSON(409, gin.H{"error": err.Error(), "code": "WF_004", "message": "仅活动工作流可执行回滚。"})
			return
		}
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	h.queueProjectGraphSyncBestEffort(c.Request.Context(), projectID)
	c.JSON(200, gin.H{"status": "rolled_back", "marked_as_needs_recheck": affected})
}

// GetWorkflowDiff returns two workflow snapshots for comparison.
// Query params: fromStep (step_key) and toStep (step_key).
func (h *Handler) GetWorkflowDiff(c *gin.Context) {
	runID := c.Param("id")
	fromStep := c.Query("fromStep")
	toStep := c.Query("toStep")
	if fromStep == "" || toStep == "" {
		c.JSON(400, gin.H{"error": "fromStep and toStep query params are required"})
		return
	}

	from, err := h.workflow.GetSnapshot(c.Request.Context(), runID, fromStep)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	if from == nil {
		c.JSON(404, gin.H{"error": fmt.Sprintf("snapshot not found for step '%s'", fromStep)})
		return
	}
	to, err := h.workflow.GetSnapshot(c.Request.Context(), runID, toStep)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	if to == nil {
		c.JSON(404, gin.H{"error": fmt.Sprintf("snapshot not found for step '%s'", toStep)})
		return
	}

	c.JSON(200, gin.H{"data": gin.H{"from": from, "to": to}})
}

// ── Change Propagation Handlers ───────────────────────────────────────────────

func (h *Handler) CreateChangeEvent(c *gin.Context) {
	projectID := c.Param("id")
	var req models.CreateChangeEventRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	plan, err := h.propagation.CreateChangeEventWithAnalysis(c.Request.Context(), projectID, req)
	if err != nil {
		switch {
		case errors.Is(err, services.ErrInvalidChangeEvent):
			c.JSON(400, gin.H{"error": err.Error()})
		case errors.Is(err, services.ErrChangeEventEntityNotFound):
			c.JSON(404, gin.H{"error": err.Error()})
		default:
			c.JSON(500, gin.H{"error": err.Error()})
		}
		return
	}
	c.JSON(200, gin.H{"data": plan})
}

func (h *Handler) ListChangeEvents(c *gin.Context) {
	projectID := c.Param("id")
	events, err := h.propagation.ListChangeEvents(c.Request.Context(), projectID)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"data": events})
}

func (h *Handler) GetPatchPlan(c *gin.Context) {
	planID := c.Param("id")
	if _, err := uuid.Parse(planID); err != nil {
		c.JSON(400, gin.H{"error": "invalid plan id"})
		return
	}
	plan, err := h.propagation.GetPlan(c.Request.Context(), planID)
	if err != nil {
		if errors.Is(err, database.ErrNoRows) {
			c.JSON(404, gin.H{"error": "patch plan not found"})
		} else {
			c.JSON(500, gin.H{"error": err.Error()})
		}
		return
	}
	c.JSON(200, gin.H{"data": plan})
}

func (h *Handler) UpdatePatchItemStatus(c *gin.Context) {
	itemID := c.Param("id")
	if _, err := uuid.Parse(itemID); err != nil {
		c.JSON(400, gin.H{"error": "invalid item id"})
		return
	}
	var req models.UpdatePatchItemStatusRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	allowed := map[string]bool{"approved": true, "skipped": true, "pending": true}
	if !allowed[req.Status] {
		c.JSON(400, gin.H{"error": "status must be approved, skipped, or pending"})
		return
	}
	if err := h.propagation.UpdatePatchItemStatus(c.Request.Context(), itemID, req.Status); err != nil {
		if errors.Is(err, services.ErrInvalidPatchItemTransition) {
			c.JSON(409, gin.H{"error": err.Error()})
		} else if errors.Is(err, database.ErrNoRows) {
			c.JSON(404, gin.H{"error": "patch item not found"})
		} else {
			c.JSON(500, gin.H{"error": err.Error()})
		}
		return
	}
	c.JSON(200, gin.H{"ok": true})
}

func (h *Handler) UpdatePatchItemsStatus(c *gin.Context) {
	planID := c.Param("id")
	if _, err := uuid.Parse(planID); err != nil {
		c.JSON(400, gin.H{"error": "invalid plan id"})
		return
	}
	var req models.UpdatePatchItemsStatusRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	updated, err := h.propagation.UpdatePatchItemsStatus(
		c.Request.Context(), planID, req.FromStatus, req.Status,
	)
	if err != nil {
		if errors.Is(err, services.ErrInvalidPatchItemTransition) {
			c.JSON(409, gin.H{"error": err.Error()})
		} else if errors.Is(err, database.ErrNoRows) {
			c.JSON(404, gin.H{"error": "patch plan not found"})
		} else {
			c.JSON(500, gin.H{"error": err.Error()})
		}
		return
	}
	c.JSON(200, gin.H{"ok": true, "updated": updated})
}

func (h *Handler) ExecutePatchItem(c *gin.Context) {
	itemID := c.Param("id")
	if _, err := uuid.Parse(itemID); err != nil {
		c.JSON(400, gin.H{"error": "invalid item id"})
		return
	}
	if err := h.propagation.ExecutePatchItem(c.Request.Context(), itemID); err != nil {
		if writeChapterMutationConflict(c, err) {
			return
		}
		switch {
		case errors.Is(err, workflow.ErrOptimisticLock), errors.Is(err, services.ErrPatchExecutionLeaseLost), errors.Is(err, services.ErrInvalidPatchItemTransition):
			c.JSON(409, gin.H{"error": err.Error(), "message": "修订项或章节状态已变化，请刷新后重试。"})
		case errors.Is(err, database.ErrNoRows):
			c.JSON(404, gin.H{"error": "patch item or chapter not found"})
		default:
			c.JSON(500, gin.H{"error": err.Error()})
		}
		return
	}
	c.JSON(200, gin.H{"ok": true})
}

// ApproveWorkflowStep approves a workflow step by transitioning its status.
func (h *Handler) ApproveWorkflowStep(c *gin.Context) {
	stepID := c.Param("id")
	if _, err := uuid.Parse(stepID); err != nil {
		c.JSON(400, gin.H{"error": "invalid step id"})
		return
	}
	var req struct {
		Comment string `json:"comment"`
		Version *int   `json:"version" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}

	if err := h.workflow.ReviewStep(c.Request.Context(), stepID, "approved", req.Comment, *req.Version); err != nil {
		if errors.Is(err, workflow.ErrOptimisticLock) {
			c.JSON(409, gin.H{"error": err.Error(), "code": "WF_006"})
		} else {
			c.JSON(500, gin.H{"error": err.Error()})
		}
		return
	}
	c.JSON(200, gin.H{"ok": true, "message": "步骤已通过"})
}

// RejectWorkflowStep rejects a workflow step by transitioning its status.
func (h *Handler) RejectWorkflowStep(c *gin.Context) {
	stepID := c.Param("id")
	if _, err := uuid.Parse(stepID); err != nil {
		c.JSON(400, gin.H{"error": "invalid step id"})
		return
	}
	var req struct {
		Comment string `json:"comment"`
		Version *int   `json:"version" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}

	if err := h.workflow.ReviewStep(c.Request.Context(), stepID, "rejected", req.Comment, *req.Version); err != nil {
		if errors.Is(err, workflow.ErrOptimisticLock) {
			c.JSON(409, gin.H{"error": err.Error(), "code": "WF_006"})
		} else {
			c.JSON(500, gin.H{"error": err.Error()})
		}
		return
	}
	c.JSON(200, gin.H{"ok": true, "message": "步骤已驳回"})
}
