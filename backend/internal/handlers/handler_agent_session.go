package handlers

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/novelbuilder/backend/internal/services"
	"go.uber.org/zap"
)

var agentStreamHTTPClient = &http.Client{
	Transport: &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
	},
}

func writeTerminalAgentStream(c *gin.Context, payload interface{}) {
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("X-Accel-Buffering", "no")
	c.Status(http.StatusOK)
	c.SSEvent("message", payload)
	c.Writer.Flush()
}

func (h *Handler) emitDurableAgentSessionStream(c *gin.Context, sessionID string) (bool, error) {
	status, terminal, err := h.loadDurableAgentSessionStatus(c.Request.Context(), sessionID)
	if err != nil || !terminal {
		return terminal, err
	}
	writeTerminalAgentStream(c, status)
	return true, nil
}

func (h *Handler) emitDurableAgentBatchStream(c *gin.Context, batchID string) (bool, error) {
	status, terminal, err := h.loadDurableAgentBatchStatus(c.Request.Context(), batchID)
	if err != nil || !terminal {
		return terminal, err
	}
	writeTerminalAgentStream(c, status)
	return true, nil
}

func (h *Handler) AgentSessionStatus(c *gin.Context) {
	sid := c.Param("sid")
	if durable, terminal, err := h.loadDurableAgentSessionStatus(c.Request.Context(), sid); err != nil {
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
	status, err := h.sidecar.GetAgentStatus(c.Request.Context(), sid)
	if err != nil {
		if services.IsSidecarSessionNotFound(err) {
			if settleErr := h.settleLostSidecarAgentSession(c.Request.Context(), sid); settleErr != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": settleErr.Error()})
				return
			}
		}
		if durable, terminal, durableErr := h.loadDurableAgentSessionStatus(c.Request.Context(), sid); durableErr != nil {
			c.JSON(500, gin.H{"error": durableErr.Error()})
			return
		} else if terminal {
			c.JSON(200, durable)
			return
		}
		if services.IsSidecarSessionNotFound(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "agent session not found"})
			return
		}
		c.JSON(502, gin.H{"error": err.Error()})
		return
	}
	status, err = h.syncAgentSessionStatus(c.Request.Context(), sid, status)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, status)
}

func (h *Handler) AgentSessionStream(c *gin.Context) {
	sid := c.Param("sid")
	if emitted, err := h.emitDurableAgentSessionStream(c, sid); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	} else if emitted {
		return
	}
	if h.sidecar == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "agent sidecar is not configured"})
		return
	}
	sidecarURL := h.sidecar.StreamURL(sid)

	req, err := http.NewRequestWithContext(c.Request.Context(), http.MethodGet, sidecarURL, nil)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}

	resp, err := agentStreamHTTPClient.Do(req)
	if err != nil {
		if emitted, durableErr := h.emitDurableAgentSessionStream(c, sid); durableErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": durableErr.Error()})
			return
		} else if emitted {
			return
		}
		c.JSON(502, gin.H{"error": "sidecar stream unavailable"})
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusBadRequest {
		if resp.StatusCode == http.StatusNotFound {
			if settleErr := h.settleLostSidecarAgentSession(c.Request.Context(), sid); settleErr != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": settleErr.Error()})
				return
			}
			if emitted, durableErr := h.emitDurableAgentSessionStream(c, sid); durableErr != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": durableErr.Error()})
				return
			} else if emitted {
				return
			}
			c.JSON(http.StatusNotFound, gin.H{"error": "agent session not found"})
			return
		}
		c.JSON(502, gin.H{"error": fmt.Sprintf("sidecar stream returned %d", resp.StatusCode)})
		return
	}

	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("X-Accel-Buffering", "no")
	c.Status(200)

	buf := make([]byte, 4096)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if _, writeErr := c.Writer.Write(buf[:n]); writeErr != nil {
				break
			}
			c.Writer.Flush()
		}
		if err != nil {
			break
		}
	}
	syncCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if status, syncErr := h.sidecar.GetAgentStatus(syncCtx, sid); syncErr != nil {
		if services.IsSidecarSessionNotFound(syncErr) {
			if settleErr := h.settleLostSidecarAgentSession(syncCtx, sid); settleErr != nil && h.logger != nil {
				h.logger.Warn("settle missing agent session after stream", zap.String("session_id", sid), zap.Error(settleErr))
			}
		} else if h.logger != nil {
			h.logger.Warn("refresh agent session after stream", zap.String("session_id", sid), zap.Error(syncErr))
		}
	} else if _, syncErr := h.syncAgentSessionStatus(syncCtx, sid, status); syncErr != nil {
		if h.logger != nil {
			h.logger.Warn("persist agent session after stream", zap.String("session_id", sid), zap.Error(syncErr))
		}
	}
}
