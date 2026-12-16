package handlers

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/gateway"
	"github.com/novelbuilder/backend/internal/services"
	"go.uber.org/zap"
)

const (
	statelessEvaluationMaxBodyBytes    = 3 << 20
	statelessEvaluationMaxMessages     = 8
	statelessEvaluationMaxContentBytes = 2304 << 10
	statelessEvaluationMinTokens       = 256
	statelessEvaluationMaxTokens       = 12_288
	statelessEvaluationTimeout         = 30 * time.Minute
)

type statelessEvaluationChatRequest struct {
	LLMProfileID string                `json:"llm_profile_id"`
	Messages     []gateway.ChatMessage `json:"messages"`
	MaxTokens    int                   `json:"max_tokens"`
}

func contextWithTimeoutWithoutSession(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(gateway.WithoutSession(parent), timeout)
}

// StatelessEvaluationChat provides a bounded transport for out-of-process
// acceptance reviewers. The provider credential stays encrypted in the
// application database and no request or response is added to gateway memory.
func (h *Handler) StatelessEvaluationChat(c *gin.Context) {
	if h.ai == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "AI gateway is unavailable"})
		return
	}

	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, statelessEvaluationMaxBodyBytes)
	var req statelessEvaluationChatRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "evaluation request body is too large"})
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid evaluation request"})
		return
	}

	projectID := strings.TrimSpace(c.Param("id"))
	req.LLMProfileID = strings.TrimSpace(req.LLMProfileID)
	if req.LLMProfileID != "" {
		if _, err := uuid.Parse(req.LLMProfileID); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "llm_profile_id must be a UUID"})
			return
		}
	}
	if req.MaxTokens < statelessEvaluationMinTokens || req.MaxTokens > statelessEvaluationMaxTokens {
		c.JSON(http.StatusBadRequest, gin.H{"error": "max_tokens must be between 256 and 12288"})
		return
	}
	if len(req.Messages) == 0 || len(req.Messages) > statelessEvaluationMaxMessages {
		c.JSON(http.StatusBadRequest, gin.H{"error": "messages must contain between 1 and 8 items"})
		return
	}
	totalContentBytes := 0
	for index := range req.Messages {
		message := &req.Messages[index]
		message.Role = strings.ToLower(strings.TrimSpace(message.Role))
		if message.Role != "system" && message.Role != "user" && message.Role != "assistant" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "messages contain an unsupported role"})
			return
		}
		if strings.TrimSpace(message.Content) == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "messages must not contain empty content"})
			return
		}
		totalContentBytes += len(message.Content)
	}
	if totalContentBytes > statelessEvaluationMaxContentBytes {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "evaluation message content is too large"})
		return
	}

	settingsCtx, settings, err := services.EnsureProjectGenerationSettings(
		c.Request.Context(), h.projects.DB(), projectID,
	)
	if errors.Is(err, services.ErrProjectNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": "project not found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load project generation settings: " + err.Error()})
		return
	}
	c.Request = c.Request.WithContext(settingsCtx)

	llmConfig, ok := h.resolveRequestedAgentLLMConfig(
		c, "auditor", projectID, req.LLMProfileID, settings,
	)
	if !ok {
		return
	}

	evaluationCtx, cancel := contextWithTimeoutWithoutSession(
		settingsCtx, statelessEvaluationTimeout,
	)
	defer cancel()
	response, err := h.ai.ChatWithConfig(evaluationCtx, gateway.ChatRequest{
		Task:        "independent_evaluation",
		ProjectID:   projectID,
		AgentType:   "auditor",
		Messages:    req.Messages,
		MaxTokens:   req.MaxTokens,
		Temperature: 0.15,
	}, llmConfig)
	if err != nil {
		h.logger.Warn("stateless independent evaluation failed",
			zap.String("project_id", projectID), zap.Error(err))
		result := gin.H{"error": "stateless evaluation provider request failed"}
		var identityErr *gateway.ProviderModelIdentityError
		if errors.As(err, &identityErr) {
			result["code"] = "LLM_MODEL_IDENTITY_MISMATCH"
			result["requested_model"] = identityErr.RequestedModel
			result["reported_model"] = identityErr.ReportedModel
		}
		c.JSON(http.StatusBadGateway, result)
		return
	}
	if strings.TrimSpace(response.Content) == "" {
		c.JSON(http.StatusBadGateway, gin.H{"error": "stateless evaluation provider returned empty content"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"content":                 response.Content,
		"model":                   response.Model,
		"requested_model":         response.RequestedModel,
		"reported_models":         response.ReportedModels,
		"model_observation_count": len(response.ReportedModels),
		"identity_policy":         response.ModelIdentityPolicy,
		"model_match":             response.ModelIdentityMatch,
		"failover_attempts":       response.FailoverAttempts,
		"failover_models":         response.FailoverModels,
		"resolved_profile_id":     response.ResolvedProfileID,
		"failover_profile_ids":    response.FailoverProfileIDs,
		"reasoning_effort":        response.ReasoningEffort,
		"input_tokens":            response.InputTokens,
		"output_tokens":           response.OutputTokens,
		"total_tokens":            response.TokensUsed,
	}})
}
