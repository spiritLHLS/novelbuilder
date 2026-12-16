package handlers

import (
	"errors"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/novelbuilder/backend/internal/services"
)

// ── Project analytics ─────────────────────────────────────────────────────────

func (h *Handler) GetProjectAnalytics(c *gin.Context) {
	data, err := h.analytics.GetProjectAnalytics(c.Request.Context(), c.Param("id"))
	if err != nil {
		if errors.Is(err, services.ErrProjectNotFound) {
			c.JSON(404, gin.H{"error": "project not found"})
			return
		}
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"data": data})
}

func (h *Handler) GetProjectTimingAnalytics(c *gin.Context) {
	query := services.OperationTimingQuery{
		GroupBy:   c.DefaultQuery("group_by", "chapter"),
		Operation: c.DefaultQuery("operation", services.OperationChapterPipeline),
		Status:    c.DefaultQuery("status", "all"),
		Source:    c.DefaultQuery("source", "all"),
	}
	var err error
	if value := c.Query("from_chapter"); value != "" {
		query.FromChapter, err = strconv.Atoi(value)
		if err != nil {
			c.JSON(400, gin.H{"error": "from_chapter must be an integer"})
			return
		}
	}
	if value := c.Query("to_chapter"); value != "" {
		query.ToChapter, err = strconv.Atoi(value)
		if err != nil {
			c.JSON(400, gin.H{"error": "to_chapter must be an integer"})
			return
		}
	}
	if value := c.Query("target_words"); value != "" {
		query.TargetWords, err = strconv.Atoi(value)
		if err != nil {
			c.JSON(400, gin.H{"error": "target_words must be an integer"})
			return
		}
	}
	data, err := h.analytics.GetOperationTimingAnalytics(c.Request.Context(), c.Param("id"), query)
	if err != nil {
		status := 500
		if errors.Is(err, services.ErrProjectNotFound) {
			status = 404
		} else if errors.Is(err, services.ErrInvalidOperationTimingQuery) {
			status = 400
		}
		c.JSON(status, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"data": data})
}
