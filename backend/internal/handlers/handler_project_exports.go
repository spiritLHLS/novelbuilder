package handlers

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/novelbuilder/backend/internal/services"
	"go.uber.org/zap"
)

func novelExportScope(c *gin.Context) (services.NovelExportScope, bool) {
	scope, err := services.ParseNovelExportScope(c.Query("scope"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"code": "EXPORT_SCOPE_INVALID", "error": err.Error(),
		})
		return "", false
	}
	return scope, true
}

func (h *Handler) writeNovelExportError(c *gin.Context, projectID string, err error) {
	if errors.Is(err, services.ErrNovelExportNeedsRecheck) {
		c.JSON(http.StatusConflict, gin.H{"code": "EXPORT_NEEDS_RECHECK", "error": err.Error(), "message": "章节的审稿依据已变化，请重新质检后导出最终稿；当前可导出工作稿。"})
		return
	}
	if errors.Is(err, services.ErrProjectNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"code": "PROJECT_NOT_FOUND", "error": "project not found"})
		return
	}
	if errors.Is(err, services.ErrInvalidNovelExportScope) {
		c.JSON(http.StatusBadRequest, gin.H{"code": "EXPORT_SCOPE_INVALID", "error": err.Error()})
		return
	}
	if h.logger != nil {
		h.logger.Error("failed to export novel", zap.String("project_id", projectID), zap.Error(err))
	}
	c.JSON(http.StatusInternalServerError, gin.H{
		"code": "NOVEL_EXPORT_FAILED", "error": "failed to export novel",
	})
}

func (h *Handler) ExportTXT(c *gin.Context) {
	projectID := c.Param("id")
	scope, ok := novelExportScope(c)
	if !ok {
		return
	}
	data, err := h.export.ExportTXTWithScope(c.Request.Context(), projectID, scope)
	if err != nil {
		h.writeNovelExportError(c, projectID, err)
		return
	}
	suffix := ""
	if scope == services.NovelExportScopeWorking {
		suffix = "_working"
	}
	c.Header("X-Novel-Export-Scope", string(scope))
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=\"novel_%s%s.txt\"", projectID, suffix))
	c.Data(http.StatusOK, "text/plain; charset=utf-8", data)
}

func (h *Handler) ExportMarkdown(c *gin.Context) {
	projectID := c.Param("id")
	scope, ok := novelExportScope(c)
	if !ok {
		return
	}
	data, err := h.export.ExportMarkdownWithScope(c.Request.Context(), projectID, scope)
	if err != nil {
		h.writeNovelExportError(c, projectID, err)
		return
	}
	suffix := ""
	if scope == services.NovelExportScopeWorking {
		suffix = "_working"
	}
	c.Header("X-Novel-Export-Scope", string(scope))
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=\"novel_%s%s.md\"", projectID, suffix))
	c.Data(http.StatusOK, "text/markdown; charset=utf-8", data)
}

func (h *Handler) ExportEPUB(c *gin.Context) {
	projectID := c.Param("id")
	scope, ok := novelExportScope(c)
	if !ok {
		return
	}
	data, err := h.export.ExportEPUBWithScope(c.Request.Context(), projectID, scope)
	if err != nil {
		h.writeNovelExportError(c, projectID, err)
		return
	}
	suffix := ""
	if scope == services.NovelExportScopeWorking {
		suffix = "_working"
	}
	c.Header("X-Novel-Export-Scope", string(scope))
	c.Header("Content-Disposition", fmt.Sprintf(`attachment; filename="novel_%s%s.epub"`, projectID, suffix))
	c.Data(http.StatusOK, "application/epub+zip", data)
}
