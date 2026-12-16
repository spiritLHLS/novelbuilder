package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
	"github.com/novelbuilder/backend/internal/services"
	"go.uber.org/zap"
)

var (
	errAgentWriterBusy         = errors.New("another project writer is already active")
	errAgentProjectNotActive   = errors.New("project must be active before starting an agent writer")
	errAgentProjectUnavailable = errors.New("project must be draft or active before starting an agent")
)

// ── Agent Review Handlers ─────────────────────────────────────────────────────

func (h *Handler) StartAgentReview(c *gin.Context) {
	projectID := c.Param("id")
	var req models.AgentReviewRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	var err error
	req, err = services.NormalizeAgentReviewRequest(req)
	if err != nil {
		c.JSON(agentReviewErrorStatus(err), gin.H{"error": err.Error()})
		return
	}

	session, err := h.agentReview.StreamReview(c.Request.Context(), projectID, req, nil)
	if err != nil {
		c.JSON(agentReviewErrorStatus(err), gin.H{"error": err.Error()})
		return
	}
	c.JSON(201, session)
}

func (h *Handler) StreamAgentReview(c *gin.Context) {
	projectID := c.Param("id")
	scope := c.Query("scope")
	if scope == "" {
		scope = "full"
	}
	targetID := c.Query("target_id")
	roundsStr := c.DefaultQuery("rounds", "3")
	rounds, err := strconv.Atoi(roundsStr)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "rounds must be an integer"})
		return
	}

	req := models.AgentReviewRequest{Scope: scope, TargetID: targetID, Rounds: rounds}
	req, err = services.NormalizeAgentReviewRequest(req)
	if err != nil {
		c.JSON(agentReviewErrorStatus(err), gin.H{"error": err.Error()})
		return
	}

	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")

	_, err = h.agentReview.StreamReview(c.Request.Context(), projectID, req, func(msg models.AgentMessage) {
		data, e := json.Marshal(msg)
		if e != nil {
			data = []byte(`{"error":"agent stream message encoding failed"}`)
		}
		_, _ = fmt.Fprintf(c.Writer, "data: %s\n\n", string(data))
		c.Writer.Flush()
	})
	if err != nil {
		errData, marshalErr := json.Marshal(map[string]string{"error": err.Error()})
		if marshalErr != nil {
			errData = []byte(`{"error":"agent review failed"}`)
		}
		_, _ = fmt.Fprintf(c.Writer, "data: %s\n\n", errData)
		c.Writer.Flush()
		return
	}
	fmt.Fprintf(c.Writer, "data: {\"done\":true}\n\n")
	c.Writer.Flush()
}

func agentReviewErrorStatus(err error) int {
	switch {
	case errors.Is(err, services.ErrInvalidAgentReviewRequest):
		return http.StatusBadRequest
	case errors.Is(err, services.ErrAgentReviewTargetNotFound):
		return http.StatusNotFound
	default:
		return http.StatusInternalServerError
	}
}

func (h *Handler) GetAgentReview(c *gin.Context) {
	sessionID := c.Param("id")
	session, err := h.agentReview.GetSession(c.Request.Context(), sessionID)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	if session == nil {
		c.JSON(404, gin.H{"error": "session not found"})
		return
	}
	c.JSON(200, session)
}

func (h *Handler) ListAgentReviews(c *gin.Context) {
	projectID := c.Param("id")
	sessions, err := h.agentReview.ListSessions(c.Request.Context(), projectID)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, sessions)
}

// ── LangGraph Agent Handlers ──────────────────────────────────────────────────

func (h *Handler) AgentRun(c *gin.Context) {
	projectID := c.Param("id")
	var req models.AgentRunRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	if req.TaskType == "" {
		req.TaskType = "generate_chapter"
	}
	agentType, ok := agentTypeForTask(req.TaskType)
	if !ok {
		c.JSON(400, gin.H{"error": "unsupported task_type"})
		return
	}
	if req.ChapterNum != nil && *req.ChapterNum <= 0 {
		c.JSON(400, gin.H{"error": "chapter_num must be positive"})
		return
	}
	if req.TaskType == "generate_chapter" {
		// The sidecar produces attempt one. The durable Go quality gate owns the
		// only two possible whole-chapter rewrites after persistence.
		req.MaxRetries = 0
	} else {
		if req.MaxRetries <= 0 {
			req.MaxRetries = 2
		}
		if req.MaxRetries > 2 {
			c.JSON(400, gin.H{"error": "max_retries must not exceed 2 (three total attempts)"})
			return
		}
	}
	if req.MinQuality == 0 {
		req.MinQuality = 0.7
	}
	if req.MinQuality < 0.5 || req.MinQuality > 1 {
		c.JSON(400, gin.H{"error": "min_quality_score must be between 0.5 and 1"})
		return
	}
	if req.TaskType == "generate_chapter" {
		if req.ChapterNum == nil {
			c.JSON(400, gin.H{"error": "chapter_num is required for generate_chapter"})
			return
		}
		if err := h.workflow.CanGenerateThroughChapter(c.Request.Context(), projectID, *req.ChapterNum); err != nil {
			writeChapterGenerationWorkflowConflict(c, err)
			return
		}
		nextChapter, err := h.chapters.NextChapterNum(c.Request.Context(), projectID)
		if err != nil {
			c.JSON(500, gin.H{"error": "failed to determine next chapter number"})
			return
		}
		if *req.ChapterNum != nextChapter {
			c.JSON(409, gin.H{
				"error":            fmt.Sprintf("agent must generate the next writable chapter %d", nextChapter),
				"next_chapter_num": nextChapter,
			})
			return
		}
	}
	project, err := h.projects.Get(c.Request.Context(), projectID)
	if err != nil {
		c.JSON(500, gin.H{"error": "failed to load project language"})
		return
	}
	if project == nil {
		c.JSON(404, gin.H{"error": "project not found"})
		return
	}
	req.Language = project.Language
	settingsCtx, settings, err := services.EnsureProjectGenerationSettings(
		c.Request.Context(), h.projects.DB(), projectID,
	)
	if err != nil {
		c.JSON(500, gin.H{"error": "failed to load project generation settings: " + err.Error()})
		return
	}
	c.Request = c.Request.WithContext(settingsCtx)
	req.GenerationSettings = &settings

	llmCfg, ok := h.resolveRequestedAgentLLMConfig(c, agentType, projectID, req.LLMProfileID, settings)
	if !ok {
		return
	}
	req.LLMConfig = llmCfg
	req.LLMConfig = injectTaskSession(req.LLMConfig, taskSessionID(req.TaskType, projectID, req.ChapterNum, "interactive"))

	sessionID := uuid.NewString()
	if err := h.reserveAgentSession(c.Request.Context(), sessionID, projectID, req.TaskType, req); err != nil {
		if errors.Is(err, errAgentWriterBusy) || errors.Is(err, errAgentProjectNotActive) || errors.Is(err, errAgentProjectUnavailable) {
			c.JSON(409, gin.H{"error": err.Error()})
		} else if errors.Is(err, database.ErrNoRows) {
			c.JSON(404, gin.H{"error": "project not found"})
		} else {
			h.logger.Error("reserve agent session", zap.String("session_id", sessionID), zap.Error(err))
			c.JSON(500, gin.H{"error": "failed to reserve agent session"})
		}
		return
	}
	returnedSessionID, err := h.sidecar.RunAgent(c.Request.Context(), projectID, req, sessionID)
	if err != nil {
		_ = h.abortStartingAgentSession(sessionID, err)
		h.logger.Error("agent run failed", zap.Error(err))
		c.JSON(502, gin.H{"error": "agent service unavailable: " + err.Error()})
		return
	}
	if returnedSessionID != sessionID {
		err = fmt.Errorf("sidecar returned session id %q for reserved id %q", returnedSessionID, sessionID)
		_ = h.abortStartingAgentSession(sessionID, err)
		c.JSON(502, gin.H{"error": err.Error()})
		return
	}
	if err := h.markAgentSessionRunning(c.Request.Context(), sessionID); err != nil {
		_ = h.abortStartingAgentSession(sessionID, err)
		h.logger.Error("activate agent session", zap.String("session_id", sessionID), zap.Error(err))
		c.JSON(500, gin.H{"error": "failed to activate agent session"})
		return
	}
	h.startAgentSessionMonitor(sessionID, false)
	c.JSON(202, gin.H{"session_id": sessionID, "status": "running"})
}

func agentTypeForTask(taskType string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(taskType)) {
	case "generate_chapter", "chapter_continue_inline", "chapter_context_chat":
		return "writer", true
	case "review_chapter", "consistency_check":
		return "auditor", true
	case "world_build", "character_develop", "outline_expand", "summarize":
		return "planner", true
	default:
		return "", false
	}
}

// resolveRequestedAgentLLMConfig builds a live sidecar-only LLM config from a
// profile and the exact generation-settings snapshot already attached to the
// request. The caller must load that snapshot once before this function. Reading
// it again here would let a concurrent settings save split the durable session
// snapshot from the provider policy used by the same generation.
func (h *Handler) resolveRequestedAgentLLMConfig(
	c *gin.Context,
	agentType, projectID, profileID string,
	settings models.ProjectGenerationSettings,
) (map[string]interface{}, bool) {
	var cfg map[string]interface{}
	if profileID == "" {
		resolved, err := h.resolveAgentLLMConfig(c.Request.Context(), agentType, projectID)
		if err != nil {
			c.JSON(403, gin.H{"error": err.Error()})
			return nil, false
		}
		cfg = resolved
	} else {
		if !h.userCanUseProfile(c, &profileID) {
			return nil, false
		}
		resolved, err := h.resolveAgentLLMConfigWithPreferredProfile(
			c.Request.Context(), agentType, projectID, profileID,
		)
		if err != nil {
			switch {
			case errors.Is(err, services.ErrLLMProfileNotFound):
				c.JSON(404, gin.H{"error": "llm profile not found"})
			case errors.Is(err, services.ErrNoAllowedLLMProfile):
				c.JSON(403, gin.H{"error": err.Error()})
			default:
				c.JSON(500, gin.H{"error": err.Error()})
			}
			return nil, false
		}
		cfg = resolved
	}
	return services.LLMConfigWithProjectGenerationSettings(cfg, settings), true
}

func isDurableAgentWriter(taskType string) bool {
	return taskType == "generate_chapter" || taskType == "batch_generate_chapter"
}

func (h *Handler) reserveAgentSession(ctx context.Context, sessionID, projectID, taskType string, input interface{}) error {
	if _, err := uuid.Parse(sessionID); err != nil {
		return fmt.Errorf("invalid agent session id: %w", err)
	}
	inputJSON, err := marshalAgentSessionInput(input)
	if err != nil {
		return fmt.Errorf("marshal session input: %w", err)
	}
	tx, err := h.projects.DB().Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var projectStatus string
	if err := tx.QueryRow(ctx,
		`SELECT status FROM projects WHERE id=$1 FOR UPDATE`, projectID,
	).Scan(&projectStatus); err != nil {
		return err
	}
	if isDurableAgentWriter(taskType) {
		if projectStatus != "active" {
			return errAgentProjectNotActive
		}
		var busy bool
		if err := tx.QueryRow(ctx,
			`SELECT EXISTS(
			   SELECT 1 FROM task_queue
			    WHERE project_id=$1
			      AND status IN ('pending','running','paused')
			      AND task_type IN ('chapter_generate','chapter_regenerate','generate_next_chapter','chapter_batch_generate')
			 ) OR EXISTS(
			   SELECT 1 FROM agent_sessions
			    WHERE project_id=$1
			      AND task_type IN ('generate_chapter','batch_generate_chapter')
			      AND status IN ('starting','queued','running','syncing')
			 )`, projectID).Scan(&busy); err != nil {
			return err
		}
		if busy {
			return errAgentWriterBusy
		}
	} else if projectStatus != "active" && projectStatus != "draft" {
		return errAgentProjectUnavailable
	}
	if _, err = tx.Exec(ctx,
		`INSERT INTO agent_sessions
		 (id, project_id, task_type, status, session_key, input_params, created_at, updated_at)
		 VALUES ($1, $2, $3, 'starting', $4, $5, NOW(), NOW())`,
		// PostgreSQL gives each parameter one type. id is UUID while
		// session_key is TEXT, so bind the shared value separately.
		sessionID, projectID, taskType, sessionID, inputJSON); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (h *Handler) markAgentSessionRunning(ctx context.Context, sessionID string) error {
	tx, err := h.projects.DB().Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	// Read the immutable session ownership first, then lock the project. Every
	// project lifecycle transition follows the same project-first lock order.
	var projectID, taskType string
	if err := tx.QueryRow(ctx,
		`SELECT project_id, task_type FROM agent_sessions WHERE id=$1`, sessionID,
	).Scan(&projectID, &taskType); err != nil {
		return err
	}
	var projectStatus string
	if err := tx.QueryRow(ctx,
		`SELECT status FROM projects WHERE id=$1 FOR UPDATE`, projectID,
	).Scan(&projectStatus); err != nil {
		return err
	}
	allowed := projectStatus == "active" || (projectStatus == "draft" && !isDurableAgentWriter(taskType))
	if !allowed {
		message := "project state changed before agent activation"
		if _, err := tx.Exec(ctx,
			`UPDATE agent_sessions SET status='error', sync_token=NULL, error_msg=$3, updated_at=NOW()
			 WHERE id=$1 AND project_id=$2 AND status='starting'`, sessionID, projectID, message); err != nil {
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
		if isDurableAgentWriter(taskType) {
			return errAgentProjectNotActive
		}
		return errAgentProjectUnavailable
	}
	tag, err := tx.Exec(ctx,
		`UPDATE agent_sessions SET status='running', error_msg='', updated_at=NOW()
		 WHERE id=$1 AND project_id=$2 AND status='starting'`, sessionID, projectID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("reserved agent session changed before activation")
	}
	return tx.Commit(ctx)
}

func (h *Handler) abortStartingAgentSession(sessionID string, cause error) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	message := "agent startup failed"
	if cause != nil {
		message += ": " + cause.Error()
	}
	if len([]rune(message)) > 8_000 {
		message = string([]rune(message)[:8_000])
	}
	tag, err := h.projects.DB().Exec(ctx,
		`UPDATE agent_sessions SET status='error', error_msg=$2, updated_at=NOW()
		 WHERE id=$1 AND status='starting'`, sessionID, message)
	if err != nil {
		return err
	}
	cancelSidecar := func() {
		if h.sidecar == nil {
			return
		}
		if cancelErr := h.sidecar.CancelAgentSession(ctx, sessionID); cancelErr != nil && !services.IsSidecarSessionNotFound(cancelErr) && h.logger != nil {
			h.logger.Warn("cancel ambiguously started agent session", zap.String("session_id", sessionID), zap.Error(cancelErr))
		}
	}
	if tag.RowsAffected() == 0 {
		// Activation may have observed a lifecycle stop and recorded its own durable
		// terminal state. The sidecar must still be asked to stop the reserved ID.
		cancelSidecar()
		return fmt.Errorf("reserved agent session changed before startup failure was recorded")
	}
	cancelSidecar()
	return nil
}

func marshalAgentSessionInput(input interface{}) ([]byte, error) {
	raw, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	var value interface{}
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, err
	}
	redactAgentSessionSecrets(value)
	return json.Marshal(value)
}

func redactAgentSessionSecrets(value interface{}) {
	switch typed := value.(type) {
	case map[string]interface{}:
		for key, child := range typed {
			if isSensitiveCredentialKey(key) {
				delete(typed, key)
				continue
			}
			redactAgentSessionSecrets(child)
		}
	case []interface{}:
		for _, child := range typed {
			redactAgentSessionSecrets(child)
		}
	}
}

// isSensitiveCredentialKey intentionally recognizes the forms used by common
// OpenAI-compatible, Graphiti, and browser clients. Session checkpoints keep
// resumable generation settings, but never credential material.
func isSensitiveCredentialKey(key string) bool {
	normalized := strings.ToLower(strings.TrimSpace(key))
	normalized = strings.NewReplacer("_", "", "-", "", ".", "", " ", "").Replace(normalized)
	switch normalized {
	case "apikey", "xapikey", "graphitiapikey", "authorization", "auth",
		"cookie", "cookies", "password", "secret", "clientsecret", "privatekey",
		"accesstoken", "refreshtoken", "bearertoken", "sessiontoken", "token",
		"credential", "credentials":
		return true
	default:
		return strings.HasSuffix(normalized, "apikey") || strings.HasSuffix(normalized, "token")
	}
}
