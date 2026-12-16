package handlers

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/novelbuilder/backend/internal/services"
	"go.uber.org/zap"
)

func (h *Handler) AgentBatchStatus(c *gin.Context) {
	batchID := c.Param("bid")
	if durable, terminal, err := h.loadDurableAgentBatchStatus(c.Request.Context(), batchID); err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	} else if terminal {
		c.JSON(200, durable)
		return
	}
	if h.sidecar == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "agent sidecar is not configured"})
		return
	}
	status, err := h.sidecar.GetBatchAgentStatusTyped(c.Request.Context(), batchID)
	if err != nil {
		if services.IsSidecarSessionNotFound(err) {
			if settleErr := h.settleLostSidecarAgentSession(c.Request.Context(), batchID); settleErr != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": settleErr.Error()})
				return
			}
		}
		if durable, terminal, durableErr := h.loadDurableAgentBatchStatus(c.Request.Context(), batchID); durableErr != nil {
			c.JSON(500, gin.H{"error": durableErr.Error()})
			return
		} else if terminal {
			c.JSON(200, durable)
			return
		}
		if services.IsSidecarSessionNotFound(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "batch agent session not found"})
			return
		}
		c.JSON(502, gin.H{"error": err.Error()})
		return
	}
	status, err = h.syncBatchAgentStatus(c.Request.Context(), batchID, status)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, status)
}

func (h *Handler) AgentBatchStream(c *gin.Context) {
	bid := c.Param("bid")
	if emitted, err := h.emitDurableAgentBatchStream(c, bid); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	} else if emitted {
		return
	}
	if h.sidecar == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "agent sidecar is not configured"})
		return
	}
	streamURL := h.sidecar.BatchStreamURL(bid)

	req, err := http.NewRequestWithContext(c.Request.Context(), http.MethodGet, streamURL, nil)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}

	resp, err := agentStreamHTTPClient.Do(req)
	if err != nil {
		if emitted, durableErr := h.emitDurableAgentBatchStream(c, bid); durableErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": durableErr.Error()})
			return
		} else if emitted {
			return
		}
		c.JSON(502, gin.H{"error": "sidecar batch stream unavailable"})
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusBadRequest {
		if resp.StatusCode == http.StatusNotFound {
			if settleErr := h.settleLostSidecarAgentSession(c.Request.Context(), bid); settleErr != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": settleErr.Error()})
				return
			}
			if emitted, durableErr := h.emitDurableAgentBatchStream(c, bid); durableErr != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": durableErr.Error()})
				return
			} else if emitted {
				return
			}
			c.JSON(http.StatusNotFound, gin.H{"error": "batch agent session not found"})
			return
		}
		c.JSON(502, gin.H{"error": fmt.Sprintf("sidecar batch stream returned %d", resp.StatusCode)})
		return
	}

	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("X-Accel-Buffering", "no")
	c.Status(200)

	buf := make([]byte, 4096)
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			if _, writeErr := c.Writer.Write(buf[:n]); writeErr != nil {
				break
			}
			c.Writer.Flush()
		}
		if readErr != nil {
			break
		}
	}
	syncCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if status, syncErr := h.sidecar.GetBatchAgentStatusTyped(syncCtx, bid); syncErr != nil {
		if services.IsSidecarSessionNotFound(syncErr) {
			if settleErr := h.settleLostSidecarAgentSession(syncCtx, bid); settleErr != nil && h.logger != nil {
				h.logger.Warn("settle missing agent batch after stream", zap.String("batch_id", bid), zap.Error(settleErr))
			}
		} else if h.logger != nil {
			h.logger.Warn("refresh agent batch after stream", zap.String("batch_id", bid), zap.Error(syncErr))
		}
	} else if _, syncErr := h.syncBatchAgentStatus(syncCtx, bid, status); syncErr != nil {
		if h.logger != nil {
			h.logger.Warn("persist agent batch after stream", zap.String("batch_id", bid), zap.Error(syncErr))
		}
	}
}
