package handlers

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/services"
	"github.com/novelbuilder/backend/internal/workflow"
)

func (h *Handler) chapterBranches() *services.ChapterBranchService {
	return services.NewChapterBranchService(h.projects.DB(), h.chapters)
}

func (h *Handler) ListChapterBranches(c *gin.Context) {
	branches, err := h.chapterBranches().List(c.Request.Context(), c.Param("id"))
	if err != nil {
		writeChapterBranchError(c, err)
		return
	}
	c.JSON(200, gin.H{"data": branches})
}

func (h *Handler) CreateChapterBranch(c *gin.Context) {
	var req services.CreateChapterBranchRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	branch, err := h.chapterBranches().Create(c.Request.Context(), c.Param("id"), req)
	if err != nil {
		writeChapterBranchError(c, err)
		return
	}
	c.JSON(201, gin.H{"data": branch})
}

func (h *Handler) GetChapterBranch(c *gin.Context) {
	branch, err := h.chapterBranches().Get(c.Request.Context(), c.Param("id"))
	if err != nil {
		writeChapterBranchError(c, err)
		return
	}
	if branch == nil {
		c.JSON(404, gin.H{"error": "chapter branch not found"})
		return
	}
	c.JSON(200, gin.H{"data": branch})
}

func (h *Handler) UpdateChapterBranch(c *gin.Context) {
	var req services.UpdateChapterBranchRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	branch, err := h.chapterBranches().Update(c.Request.Context(), c.Param("id"), req)
	if err != nil {
		writeChapterBranchError(c, err)
		return
	}
	c.JSON(200, gin.H{"data": branch})
}

func (h *Handler) ListChapterBranchCommits(c *gin.Context) {
	commits, err := h.chapterBranches().ListCommits(c.Request.Context(), c.Param("id"))
	if err != nil {
		writeChapterBranchError(c, err)
		return
	}
	c.JSON(200, gin.H{"data": commits})
}

func (h *Handler) RestoreChapterBranch(c *gin.Context) {
	var req services.RestoreChapterBranchRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	branch, err := h.chapterBranches().Restore(c.Request.Context(), c.Param("id"), req)
	if err != nil {
		writeChapterBranchError(c, err)
		return
	}
	c.JSON(200, gin.H{"data": branch})
}

func (h *Handler) MergeChapterBranch(c *gin.Context) {
	var req services.MergeChapterBranchRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	chapter, err := h.chapterBranches().Merge(c.Request.Context(), c.Param("id"), req)
	if err != nil {
		if errors.Is(err, services.ErrChapterBranchConflict) {
			c.JSON(409, gin.H{
				"error": err.Error(), "code": "BR_001",
				"message": "主线和分支都已修改，请查看差异后明确选择以分支内容覆盖主线。",
			})
			return
		}
		if errors.Is(err, workflow.ErrOptimisticLock) {
			c.JSON(409, gin.H{"error": err.Error(), "code": "WF_006", "message": "主线或分支版本已变化，请刷新后重试。"})
			return
		}
		if writeChapterMutationConflict(c, err) {
			return
		}
		writeChapterBranchError(c, err)
		return
	}
	c.JSON(200, gin.H{"data": chapter, "status": "merged"})
}

func (h *Handler) ArchiveChapterBranch(c *gin.Context) {
	if err := h.chapterBranches().Archive(c.Request.Context(), c.Param("id")); err != nil {
		writeChapterBranchError(c, err)
		return
	}
	c.JSON(200, gin.H{"status": "archived"})
}

func writeChapterBranchError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, database.ErrNoRows):
		c.JSON(http.StatusNotFound, gin.H{"code": "CHAPTER_BRANCH_NOT_FOUND", "error": "chapter branch or commit not found"})
	case errors.Is(err, services.ErrInvalidChapterBranch):
		c.JSON(http.StatusBadRequest, gin.H{"code": "INVALID_CHAPTER_BRANCH", "error": err.Error()})
	case errors.Is(err, workflow.ErrOptimisticLock):
		c.JSON(http.StatusConflict, gin.H{"code": "CHAPTER_BRANCH_VERSION_CONFLICT", "error": err.Error()})
	case errors.Is(err, services.ErrChapterBranchClosed):
		c.JSON(http.StatusConflict, gin.H{"code": "CHAPTER_BRANCH_CLOSED", "error": err.Error()})
	default:
		c.JSON(http.StatusInternalServerError, gin.H{"code": "INTERNAL_ERROR", "error": "internal server error"})
	}
}
