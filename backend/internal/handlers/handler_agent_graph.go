package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/models"
	"github.com/novelbuilder/backend/internal/services"
)

const maxGraphQueryParameters = 64

const maxGraphUpsertBodyBytes = 64 << 10

var (
	// Raw graph diagnostics remain intentionally narrow: one project-rooted
	// read pattern followed by RETURN. Product flows use typed graph APIs.
	projectScopedGraphQueryRoot = regexp.MustCompile(`(?is)^\s*MATCH\s*\(\s*p\s*:\s*Project\s*\{\s*id\s*:\s*\$project_id\s*\}\s*\)(?:\s*-\s*\[[^\]\r\n]{0,200}\]\s*(?:->|<-|-)\s*\([^()\r\n]{0,500}\))*\s+RETURN\b`)
	graphQueryForbiddenTerms    = regexp.MustCompile(`(?i)\b(?:CREATE|MERGE|DELETE|DETACH|DROP|SET|REMOVE|CALL|LOAD\s+CSV|FOREACH|UNION|USE|SHOW|GRANT|DENY|REVOKE|ALTER|START|STOP|TERMINATE|SCHEMA|DBMS|APOC|WITH)\b`)
	graphQueryMatchTerm         = regexp.MustCompile(`(?i)\bMATCH\b`)
)

func validateProjectScopedGraphQuery(cypher string) error {
	if strings.ContainsAny(cypher, ";") || strings.Contains(cypher, "//") ||
		strings.Contains(cypher, "/*") || strings.Contains(cypher, "*/") {
		return fmt.Errorf("graph query comments and multiple statements are not allowed")
	}
	if graphQueryForbiddenTerms.MatchString(cypher) {
		return fmt.Errorf("graph query contains an unsupported clause")
	}
	if len(graphQueryMatchTerm.FindAllStringIndex(cypher, -1)) != 1 ||
		!projectScopedGraphQueryRoot.MatchString(cypher) {
		return fmt.Errorf("graph query must start at MATCH (p:Project {id: $project_id}) and return only that project's graph")
	}
	return nil
}

func (h *Handler) GetGraphEntities(c *gin.Context) {
	data, err := h.sidecar.GetGraphEntities(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.JSON(502, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, data)
}

func (h *Handler) QueryGraph(c *gin.Context) {
	if !isAdmin(currentUser(c)) {
		c.JSON(403, gin.H{"error": "raw graph queries require administrator access"})
		return
	}
	var req models.GraphQueryRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	req.Cypher = strings.TrimSpace(req.Cypher)
	if req.Cypher == "" || len(req.Cypher) > 50_000 {
		c.JSON(400, gin.H{"error": "cypher is required and must not exceed 50000 bytes"})
		return
	}
	projectID := c.Param("id")
	if _, err := uuid.Parse(projectID); err != nil {
		c.JSON(400, gin.H{"error": "project id must be a UUID"})
		return
	}
	if err := validateProjectScopedGraphQuery(req.Cypher); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	if len(req.Params) > maxGraphQueryParameters {
		c.JSON(400, gin.H{"error": "graph query supports at most 64 parameters"})
		return
	}
	params := make(map[string]interface{}, len(req.Params)+1)
	for key, value := range req.Params {
		key = strings.TrimSpace(key)
		if key == "" || len(key) > 128 {
			c.JSON(400, gin.H{"error": "graph query parameter names must be 1-128 characters"})
			return
		}
		if key != "project_id" {
			params[key] = value
		}
	}
	// The route owns the scope. A client-supplied project_id is never forwarded.
	params["project_id"] = projectID
	req.ProjectID = projectID
	req.Params = params
	raw, err := h.sidecar.QueryGraph(c.Request.Context(), req)
	if err != nil {
		c.JSON(502, gin.H{"error": err.Error()})
		return
	}
	c.Data(200, "application/json", raw)
}

func (h *Handler) UpsertGraphEntity(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxGraphUpsertBodyBytes)
	var req models.GraphUpsertRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	projectID := strings.TrimSpace(c.Param("id"))
	entityID := strings.TrimSpace(req.EntityID)
	entityType := strings.TrimSpace(req.EntityType)
	if _, err := uuid.Parse(projectID); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "project id must be a UUID"})
		return
	}
	if _, err := uuid.Parse(entityID); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "entity_id must be a UUID"})
		return
	}
	table, ok := map[string]string{
		"Character":     "characters",
		"Rule":          "book_rules",
		"Foreshadowing": "foreshadowings",
	}[entityType]
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{
			"error": "entity_type must be Character, Rule, or Foreshadowing; generated events are synchronized internally",
		})
		return
	}
	var exists bool
	query := "SELECT EXISTS(SELECT 1 FROM " + table + " WHERE id=$1 AND project_id=$2)"
	if err := h.projects.DB().QueryRow(c.Request.Context(), query, entityID, projectID).Scan(&exists); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to validate graph entity ownership"})
		return
	}
	if !exists {
		c.JSON(http.StatusNotFound, gin.H{"error": "graph entity not found in this project"})
		return
	}
	task, err := h.queueProjectGraphSync(c.Request.Context(), projectID)
	if err != nil {
		c.JSON(taskQueueEnqueueHTTPStatus(err), gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusAccepted, gin.H{
		"ok": true, "task_id": task.ID, "entity_type": entityType, "entity_id": entityID,
		"message": "canonical project graph sync queued",
	})
}

func (h *Handler) SyncProjectGraph(c *gin.Context) {
	task, err := h.queueProjectGraphSync(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.JSON(taskQueueEnqueueHTTPStatus(err), gin.H{"error": err.Error()})
		return
	}
	c.JSON(202, gin.H{"ok": true, "task_id": task.ID, "message": "graph sync queued"})
}

func (h *Handler) GetVectorStatus(c *gin.Context) {
	projectID := c.Param("id")
	revision := ""
	if h.rag != nil {
		var err error
		revision, err = h.rag.ActiveIndexRevision(c.Request.Context(), projectID)
		if err != nil {
			c.JSON(500, gin.H{"error": err.Error()})
			return
		}
	}
	status, err := h.sidecar.GetVectorStatusForRevision(c.Request.Context(), projectID, revision)
	if err != nil {
		c.JSON(502, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, status)
}

func (h *Handler) RebuildVectorIndex(c *gin.Context) {
	var req models.VectorRebuildRequest
	if !bindOptionalJSON(c, &req) {
		return
	}
	payload, err := json.Marshal(models.VectorRebuildTaskPayload{Force: req.Force})
	if err != nil {
		c.JSON(500, gin.H{"error": "encode vector rebuild request: " + err.Error()})
		return
	}
	request := models.CreateTaskRequest{
		ProjectID: c.Param("id"), TaskType: "vector_rebuild", Payload: payload,
		Priority: 3, MaxAttempts: 1,
	}
	var task *models.TaskQueueItem
	reused := false
	if req.Force {
		task, err = h.taskQueue.Enqueue(c.Request.Context(), request)
	} else {
		var taskID string
		taskID, reused, err = h.taskQueue.EnqueueCoalescedPendingProjectTask(c.Request.Context(), request)
		if err == nil {
			task, err = h.taskQueue.Get(c.Request.Context(), taskID)
			if err == nil && task == nil {
				err = fmt.Errorf("coalesced vector rebuild task %s was not found", taskID)
			}
		}
	}
	if err != nil {
		c.JSON(taskQueueEnqueueHTTPStatus(err), gin.H{"error": err.Error()})
		return
	}
	c.JSON(202, gin.H{"ok": true, "task_id": task.ID, "force": req.Force, "reused": reused})
}

func (h *Handler) SearchVector(c *gin.Context) {
	var req models.VectorSearchRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	req.Query = strings.TrimSpace(req.Query)
	if req.Query == "" {
		c.JSON(400, gin.H{"error": "query is required"})
		return
	}
	if req.TopK > 0 && (req.Limit <= 0 || req.TopK < req.Limit) {
		req.Limit = req.TopK
	}
	if req.Limit <= 0 {
		req.Limit = 5
	}
	if req.Limit > 50 {
		req.Limit = 50
	}
	if strings.TrimSpace(req.Collection) != "" && len(req.Collections) == 0 {
		req.Collections = []string{strings.TrimSpace(req.Collection)}
	}
	req.IndexRevision = ""
	if h.rag != nil {
		revision, err := h.rag.ActiveIndexRevision(c.Request.Context(), c.Param("id"))
		if err != nil {
			c.JSON(500, gin.H{"error": err.Error()})
			return
		}
		req.IndexRevision = revision
	}
	raw, err := h.sidecar.SearchVector(c.Request.Context(), c.Param("id"), req)
	if err != nil {
		c.JSON(502, gin.H{"error": err.Error()})
		return
	}
	if h.rag != nil {
		raw, err = h.rag.FilterVectorSearchResponseAtRevision(
			c.Request.Context(), c.Param("id"), req.IndexRevision, raw,
		)
		if err != nil {
			c.JSON(502, gin.H{"error": err.Error()})
			return
		}
	}
	c.Data(200, "application/json", raw)
}

func (h *Handler) ListAgentRoutes(c *gin.Context) {
	routes, err := h.agentRouting.List(c.Request.Context(), nil)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"data": routes})
}

func (h *Handler) UpsertAgentRoute(c *gin.Context) {
	agentType := c.Param("agent_type")
	if !validAgentType(agentType) {
		c.JSON(400, gin.H{"error": "unsupported agent type"})
		return
	}
	var req models.UpsertAgentRouteRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	req.AgentType = agentType
	req.ProjectID = nil
	route, err := h.agentRouting.Upsert(c.Request.Context(), req)
	if err != nil {
		if errors.Is(err, services.ErrLLMProfileNotFound) {
			c.JSON(400, gin.H{"error": err.Error()})
		} else {
			c.JSON(500, gin.H{"error": err.Error()})
		}
		return
	}
	c.JSON(200, gin.H{"data": route})
}

func (h *Handler) DeleteAgentRoute(c *gin.Context) {
	if !validAgentType(c.Param("agent_type")) {
		c.JSON(400, gin.H{"error": "unsupported agent type"})
		return
	}
	if err := h.agentRouting.Delete(c.Request.Context(), c.Param("agent_type"), nil); err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"ok": true})
}

func (h *Handler) ListProjectAgentRoutes(c *gin.Context) {
	pid := c.Param("id")
	routes, err := h.agentRouting.List(c.Request.Context(), &pid)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"data": routes})
}

func (h *Handler) UpsertProjectAgentRoute(c *gin.Context) {
	projectID := c.Param("id")
	agentType := c.Param("agent_type")
	if !validAgentType(agentType) {
		c.JSON(400, gin.H{"error": "unsupported agent type"})
		return
	}
	var req models.UpsertAgentRouteRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	if !h.userCanUseProfile(c, req.LLMProfileID) {
		return
	}
	req.AgentType = agentType
	req.ProjectID = &projectID
	route, err := h.agentRouting.Upsert(c.Request.Context(), req)
	if err != nil {
		if errors.Is(err, services.ErrLLMProfileNotFound) {
			c.JSON(400, gin.H{"error": err.Error()})
		} else {
			c.JSON(500, gin.H{"error": err.Error()})
		}
		return
	}
	c.JSON(200, gin.H{"data": route})
}

func (h *Handler) DeleteProjectAgentRoute(c *gin.Context) {
	pid := c.Param("id")
	if !validAgentType(c.Param("agent_type")) {
		c.JSON(400, gin.H{"error": "unsupported agent type"})
		return
	}
	if err := h.agentRouting.Delete(c.Request.Context(), c.Param("agent_type"), &pid); err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"ok": true})
}

func validAgentType(agentType string) bool {
	switch models.AgentType(strings.TrimSpace(agentType)) {
	case models.AgentTypeWriter, models.AgentTypeAuditor, models.AgentTypePlanner,
		models.AgentTypeReviser, models.AgentTypeRadar, models.AgentTypeModerator,
		models.AgentTypeReferenceAnalyzer:
		return true
	default:
		return false
	}
}

func (h *Handler) userCanUseProfile(c *gin.Context, profileID *string) bool {
	session := currentUser(c)
	if isAdmin(session) {
		return true
	}
	user, err := h.users.Get(c.Request.Context(), session.UserID)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return false
	}
	if user == nil || user.Status != models.UserStatusActive {
		c.JSON(403, gin.H{"error": "user is not allowed to configure model routes"})
		return false
	}
	if !services.ModelPolicyAllowsProfile(user.ModelPolicy, profileID) {
		c.JSON(403, gin.H{"error": "llm profile is not allowed by this user's model policy"})
		return false
	}
	return true
}
