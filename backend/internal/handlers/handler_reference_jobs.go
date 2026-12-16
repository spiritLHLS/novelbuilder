package handlers

import (
	"encoding/json"
	"errors"

	"github.com/gin-gonic/gin"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/services"
)

// RebuildRAG enqueues a tracked task to re-index all project vectors and
// returns 202 immediately. The frontend should poll GET /projects/:id/rag/rebuild-status.
func (h *Handler) RebuildRAG(c *gin.Context) {
	projectID := c.Param("id")
	taskID, status, err := h.queueProjectRAGRebuildBestEffort(c.Request.Context(), projectID)
	if err != nil {
		c.JSON(taskQueueEnqueueHTTPStatus(err), gin.H{"error": err.Error()})
		return
	}
	c.JSON(202, gin.H{"status": status, "project_id": projectID, "task_id": taskID})
}

// GetRebuildRAGStatus returns the current state of the most recent rebuild job.
func (h *Handler) GetRebuildRAGStatus(c *gin.Context) {
	projectID := c.Param("id")
	task, err := h.latestTaskByType(c.Request.Context(), projectID, "rag_rebuild")
	if err == nil && task != nil {
		status := task.Status
		switch status {
		case "pending":
			status = "queued"
		case "done":
			status = "completed"
		}
		var result struct {
			RebuiltSources int `json:"rebuilt_sources"`
		}
		if len(task.Payload) > 0 {
			_ = json.Unmarshal(task.Payload, &result)
		}
		c.JSON(200, gin.H{
			"status":          status,
			"rebuilt_sources": result.RebuiltSources,
			"error":           task.ErrorMessage,
			"task_id":         task.ID,
		})
		return
	}
	c.JSON(200, gin.H{"status": "idle"})
}

func (h *Handler) GetRAGStatus(c *gin.Context) {
	projectID := c.Param("id")
	if h.rag == nil {
		c.JSON(200, gin.H{"project_id": projectID, "collections": []interface{}{}, "total_chunks": 0})
		return
	}
	stats, err := h.rag.GetProjectStats(c.Request.Context(), projectID)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	total := 0
	for _, s := range stats {
		total += s.Count
	}
	c.JSON(200, gin.H{
		"project_id":   projectID,
		"collections":  stats,
		"total_chunks": total,
	})
}

// StartDeepAnalysis enqueues a chunked background analysis job for a reference novel.
// Response is 202 Accepted with job details; poll GetDeepAnalysisJob for progress.
func (h *Handler) StartDeepAnalysis(c *gin.Context) {
	refID := c.Param("id")
	ref, err := h.references.Get(c.Request.Context(), refID)
	if err != nil || ref == nil {
		c.JSON(404, gin.H{"error": "reference not found"})
		return
	}
	if h.deepAnalysis == nil {
		c.JSON(503, gin.H{"error": "deep analysis service not configured"})
		return
	}
	job, err := h.deepAnalysis.StartDeepAnalysis(c.Request.Context(), refID, ref.ProjectID)
	if err != nil {
		if errors.Is(err, services.ErrReferenceAnalysisBusy) || errors.Is(err, services.ErrReferenceBusy) || errors.Is(err, services.ErrReferenceSourceIncomplete) {
			c.JSON(409, gin.H{"error": err.Error()})
		} else if errors.Is(err, services.ErrProjectTaskUnavailable) {
			c.JSON(409, gin.H{"error": err.Error()})
		} else {
			c.JSON(500, gin.H{"error": err.Error()})
		}
		return
	}
	c.JSON(202, gin.H{"data": job})
}

// GetDeepAnalysisJob returns the progress/result of a deep analysis job by ref_id.
func (h *Handler) GetDeepAnalysisJob(c *gin.Context) {
	refID := c.Param("id")
	if h.deepAnalysis == nil {
		c.JSON(200, gin.H{"data": nil})
		return
	}
	job, err := h.deepAnalysis.GetJobByRef(c.Request.Context(), refID)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"data": job})
}

// CancelDeepAnalysisJob cancels a pending or running deep analysis job.
func (h *Handler) CancelDeepAnalysisJob(c *gin.Context) {
	refID := c.Param("id")
	if h.deepAnalysis == nil {
		c.JSON(503, gin.H{"error": "deep analysis service not configured"})
		return
	}
	job, err := h.deepAnalysis.GetJobByRef(c.Request.Context(), refID)
	if err != nil || job == nil {
		c.JSON(404, gin.H{"error": "no analysis job found for this reference"})
		return
	}
	if err := h.deepAnalysis.CancelJob(c.Request.Context(), job.ID); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"status": "cancelled", "job_id": job.ID})
}

// ResetDeepAnalysis cancels any running job and deletes all prior analysis records
// for a reference so the next StartDeepAnalysis call begins completely from scratch.
func (h *Handler) ResetDeepAnalysis(c *gin.Context) {
	refID := c.Param("id")
	if h.deepAnalysis == nil {
		c.JSON(503, gin.H{"error": "deep analysis service not configured"})
		return
	}
	if err := h.deepAnalysis.ResetAnalysis(c.Request.Context(), refID); err != nil {
		switch {
		case errors.Is(err, services.ErrReferenceBusy), errors.Is(err, services.ErrReferenceAnalysisBusy):
			c.JSON(409, gin.H{"error": err.Error()})
		case errors.Is(err, database.ErrNoRows):
			c.JSON(404, gin.H{"error": "reference not found"})
		default:
			c.JSON(500, gin.H{"error": err.Error()})
		}
		return
	}
	c.JSON(200, gin.H{"status": "reset", "ref_id": refID})
}

// ImportDeepAnalysisResult imports the extracted entities from a completed deep analysis job
// into the current project's world_bibles, characters, and outlines tables.
func (h *Handler) ImportDeepAnalysisResult(c *gin.Context) {
	refID := c.Param("id")
	ref, err := h.references.Get(c.Request.Context(), refID)
	if err != nil || ref == nil {
		c.JSON(404, gin.H{"error": "reference not found"})
		return
	}
	if h.deepAnalysis == nil {
		c.JSON(503, gin.H{"error": "deep analysis service not configured"})
		return
	}
	job, err := h.deepAnalysis.GetJobByRef(c.Request.Context(), refID)
	if err != nil || job == nil {
		c.JSON(404, gin.H{"error": "no analysis job found for this reference"})
		return
	}
	if job.Status != "completed" {
		c.JSON(400, gin.H{"error": "analysis is not completed yet", "status": job.Status})
		return
	}
	if err := h.deepAnalysis.ImportResult(c.Request.Context(), job.ID, ref.ProjectID); err != nil {
		if errors.Is(err, services.ErrReferenceAnalysisBusy) || errors.Is(err, services.ErrReferenceBusy) || errors.Is(err, services.ErrReferenceSourceIncomplete) {
			c.JSON(409, gin.H{"error": err.Error()})
		} else {
			c.JSON(500, gin.H{"error": err.Error()})
		}
		return
	}
	c.JSON(200, gin.H{"status": "imported", "job_id": job.ID, "project_id": ref.ProjectID})
}
