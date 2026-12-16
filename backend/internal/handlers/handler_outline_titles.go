package handlers

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/novelbuilder/backend/internal/services"
)

const maxChapterOutlineTitleBatchBodyBytes = 2 << 20

func (h *Handler) BatchUpdateChapterOutlineTitles(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxChapterOutlineTitleBatchBodyBytes)
	var body struct {
		Titles []services.ChapterOutlineTitleUpdate `json:"titles"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "chapter outline title batch is too large"})
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid chapter outline title batch"})
		return
	}
	updated, err := h.outlines.BatchUpdateChapterTitles(c.Request.Context(), c.Param("id"), body.Titles)
	if err != nil {
		if errors.Is(err, services.ErrProjectNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "project not found"})
			return
		}
		if errors.Is(err, services.ErrInvalidChapterOutlineTitleBatch) {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "updated", "updated": updated})
}
