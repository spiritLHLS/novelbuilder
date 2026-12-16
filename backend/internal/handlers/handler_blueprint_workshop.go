package handlers

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/services"
	"github.com/novelbuilder/backend/internal/workflow"
	"go.uber.org/zap"
)

func (h *Handler) GetBlueprintWorkshop(c *gin.Context) {
	data, err := h.blueprints.GetWorkshop(c.Request.Context(), c.Param("id"))
	h.respondWorkshop(c, 200, data, err)
}

func (h *Handler) SaveBlueprintWorkshop(c *gin.Context) { h.saveWorkshop(c, false) }
func (h *Handler) DiscussBlueprint(c *gin.Context)      { h.saveWorkshop(c, true) }

func (h *Handler) saveWorkshop(c *gin.Context, discuss bool) {
	req, ok := bindWorkshop(c)
	if !ok {
		return
	}
	data, err := h.blueprints.SaveWorkshop(c.Request.Context(), c.Param("id"), req, discuss)
	status := 200
	if discuss {
		status = 202
	}
	h.respondWorkshop(c, status, data, err)
}

func (h *Handler) PublishWorkshopVolume(c *gin.Context) {
	req, ok := bindWorkshop(c)
	if !ok {
		return
	}
	data, err := h.blueprints.PublishWorkshopVolume(c.Request.Context(), c.Param("id"), req)
	h.respondWorkshop(c, 201, data, err)
}

func bindWorkshop(c *gin.Context) (services.WorkshopRequest, bool) {
	var req services.WorkshopRequest
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 128<<10)
	if err := c.ShouldBindJSON(&req); err != nil || req.Revision < 0 || req.ScopeKey == "" {
		c.JSON(400, gin.H{"error": "构思数据不完整或超出上限，请检查卷章数和字段。"})
		return req, false
	}
	return req, true
}

func (h *Handler) respondWorkshop(c *gin.Context, status int, data any, err error) {
	c.Header("Cache-Control", "no-store")
	switch {
	case err == nil:
		c.JSON(status, gin.H{"data": data})
	case errors.Is(err, services.ErrWorkshopInput):
		c.JSON(400, gin.H{"error": err.Error()})
	case errors.Is(err, workflow.ErrOptimisticLock):
		c.JSON(409, gin.H{"code": "WF_006", "error": "另一窗口已保存更新，请先核对最新版本。"})
	case errors.Is(err, services.ErrWorkshopConflict):
		c.JSON(409, gin.H{"code": "WORKSHOP_CHANGED", "error": err.Error()})
	case errors.Is(err, services.ErrReferenceAnalysisBusy), errors.Is(err, services.ErrTaskAlreadyActive):
		c.JSON(409, gin.H{"code": "WORKSHOP_BUSY", "error": "项目有在途任务，请先等它完成或取消。"})
	case errors.Is(err, services.ErrProjectTaskUnavailable):
		c.JSON(409, gin.H{"error": "当前项目状态暂不允许编辑。"})
	case errors.Is(err, database.ErrNoRows):
		c.JSON(404, gin.H{"error": "项目不存在或已删除。"})
	default:
		h.logger.Error("blueprint workshop request failed", zap.Error(err))
		c.JSON(500, gin.H{"error": "构思操作未完成，请稍后重试。"})
	}
}
