package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/novelbuilder/backend/internal/dshbridge"
	"github.com/novelbuilder/backend/internal/services"
)

func (h *Handler) SetDSHBridge(s *services.DSHBridgeService) { h.dshBridge = s }

// Register separately from the account administration routes: every signed-in
// user controls only their own bridge. Runtime credentials grant model calls,
// never account or project APIs, and are revoked on connection replacement.
func (h *Handler) RegisterDSHBridgeRoutes(r *gin.Engine, auth gin.HandlerFunc) {
	if h.dshBridge == nil {
		return
	}
	g := r.Group("/api/dsh", auth)
	g.Use(func(c *gin.Context) { c.Header("Cache-Control", "no-store") })
	g.GET("/status", func(c *gin.Context) {
		status, err := h.dshBridge.Status(c.Request.Context(), c.GetString("user_id"))
		if err != nil {
			c.JSON(503, gin.H{"error": "could not read model source"})
			return
		}
		c.JSON(200, status)
	})
	g.POST("/connect", func(c *gin.Context) {
		var model dshbridge.Model
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 8192)
		if c.ShouldBindJSON(&model) != nil || model.Validate() != nil {
			c.JSON(400, gin.H{"error": "invalid model metadata"})
			return
		}
		lease, err := h.dshBridge.Connect(c.Request.Context(), c.GetString("user_id"), model)
		if err != nil {
			c.JSON(409, gin.H{"error": "could not connect DSH model"})
			return
		}
		c.JSON(200, gin.H{"lease": lease})
	})
	g.POST("/disable", func(c *gin.Context) {
		if err := h.dshBridge.Disable(c.Request.Context(), c.GetString("user_id"), c.GetHeader("X-DSH-Connection")); err != nil {
			if errors.Is(err, dshbridge.ErrStale) {
				c.JSON(409, gin.H{"error": "connection was replaced"})
				return
			}
			c.JSON(503, gin.H{"error": "could not change model source"})
			return
		}
		c.JSON(200, gin.H{"enabled": false})
	})
	g.POST("/disconnect", func(c *gin.Context) {
		if c.GetHeader("X-DSH-Connection") == "" {
			c.JSON(400, gin.H{"error": "connection required"})
			return
		}
		if err := h.dshBridge.Manager.Close(c.GetString("user_id"), c.GetHeader("X-DSH-Connection")); err != nil {
			c.JSON(409, gin.H{"error": err.Error()})
			return
		}
		c.JSON(200, gin.H{"online": false})
	})
	g.POST("/poll", func(c *gin.Context) {
		result, err := h.dshBridge.Manager.Poll(c.Request.Context(), c.GetString("user_id"), c.GetHeader("X-DSH-Connection"), c.GetHeader("X-DSH-Busy") == "true")
		if err != nil {
			if c.Request.Context().Err() != nil {
				return
			}
			// A proxy can retry before the original long poll has drained.
			// The desktop treats a 409 as permanent lease revocation.
			if errors.Is(err, dshbridge.ErrBusy) {
				c.Header("Retry-After", "1")
				c.JSON(http.StatusTooManyRequests, gin.H{"error": "previous model poll still active"})
				return
			}
			c.JSON(409, gin.H{"error": err.Error()})
			return
		}
		c.JSON(200, result)
	})
	g.POST("/result", func(c *gin.Context) {
		var result dshbridge.Result
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 6*dshbridge.MaxOutputBytes+8192)
		if c.ShouldBindJSON(&result) != nil {
			c.JSON(400, gin.H{"error": "invalid model result"})
			return
		}
		if err := h.dshBridge.Manager.Complete(c.GetString("user_id"), c.GetHeader("X-DSH-Connection"), result); err != nil {
			c.JSON(409, gin.H{"error": err.Error()})
			return
		}
		c.JSON(200, gin.H{"accepted": true})
	})
	r.POST("/api/dsh-runtime/v1/chat/completions", h.dshRuntimeChat)
}

func (h *Handler) dshRuntimeChat(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	key := strings.TrimPrefix(c.GetHeader("Authorization"), "Bearer ")
	if key == "" || key == c.GetHeader("Authorization") || !h.dshBridge.Manager.Authorized(key) {
		c.JSON(401, gin.H{"error": "unauthorized"})
		return
	}
	var input struct {
		dshbridge.Request
		Stream              bool              `json:"stream"`
		MaxCompletionTokens int               `json:"max_completion_tokens"`
		Tools               []json.RawMessage `json:"tools"`
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, dshbridge.MaxInputBytes)
	if c.ShouldBindJSON(&input) != nil || len(input.Tools) > 0 {
		c.JSON(400, gin.H{"error": "only bounded text model calls are supported"})
		return
	}
	if input.MaxCompletionTokens > 0 {
		input.MaxTokens = input.MaxCompletionTokens
	}
	result, err := h.dshBridge.Manager.Call(c.Request.Context(), key, input.Request)
	if err != nil {
		if c.Request.Context().Err() != nil {
			return
		}
		status := 400
		if errors.Is(err, dshbridge.ErrBusy) {
			status = 429
		}
		c.JSON(status, gin.H{"error": gin.H{"message": err.Error(), "type": "dsh_bridge_error", "code": "dsh_bridge_unavailable"}})
		return
	}
	finish := "stop"
	if result.FinishReason == "max-tokens" {
		finish = "length"
	}
	usage := gin.H{"prompt_tokens": result.InputTokens, "completion_tokens": result.OutputTokens, "total_tokens": result.InputTokens + result.OutputTokens}
	if input.Stream {
		c.Header("Content-Type", "text/event-stream")
		payload, _ := json.Marshal(gin.H{"id": result.ID, "object": "chat.completion.chunk", "model": input.Model, "choices": []gin.H{{"index": 0, "delta": gin.H{"content": result.Content}, "finish_reason": finish}}, "usage": usage})
		_, _ = fmt.Fprintf(c.Writer, "data: %s\n\ndata: [DONE]\n\n", payload)
		c.Writer.Flush()
		return
	}
	c.JSON(200, gin.H{"id": result.ID, "object": "chat.completion", "model": input.Model, "choices": []gin.H{{"index": 0, "message": gin.H{"role": "assistant", "content": result.Content}, "finish_reason": finish}}, "usage": usage})
}
