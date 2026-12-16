package handlers

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/novelbuilder/backend/internal/models"
	"github.com/novelbuilder/backend/internal/services"
)

func (h *Handler) GetProjectGenerationSettings(c *gin.Context) {
	settings, err := services.LoadProjectGenerationSettings(
		c.Request.Context(), h.projects.DB(), c.Param("id"),
	)
	if errors.Is(err, services.ErrProjectNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": "project not found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	defaults := services.DefaultProjectGenerationSettings()
	defaults.Revision = settings.Revision
	c.JSON(http.StatusOK, gin.H{"data": settings, "defaults": defaults})
}

func (h *Handler) UpdateProjectGenerationSettings(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20)
	decoder := json.NewDecoder(c.Request.Body)
	decoder.DisallowUnknownFields()
	var request models.ProjectGenerationSettings
	if err := decoder.Decode(&request); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err := ensureSingleJSONValue(decoder); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	settings, err := services.SaveProjectGenerationSettings(
		c.Request.Context(), h.projects.DB(), c.Param("id"), request,
	)
	switch {
	case errors.Is(err, services.ErrProjectNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "project not found"})
	case errors.Is(err, services.ErrProjectGenerationSettingsConflict):
		c.JSON(http.StatusConflict, gin.H{
			"error": err.Error(), "message": "配置已被其他会话更新，请刷新后重试。",
		})
	case err != nil:
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
	default:
		c.JSON(http.StatusOK, gin.H{"data": settings})
	}
}

func ensureSingleJSONValue(decoder *json.Decoder) error {
	var trailing interface{}
	if err := decoder.Decode(&trailing); errors.Is(err, io.EOF) {
		return nil
	} else if err != nil {
		return err
	}
	return errors.New("request body must contain one JSON object")
}
