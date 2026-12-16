package services

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/models"
	"go.uber.org/zap"
)

// SidecarService proxies requests to the Python agent service.
// It handles agent sessions, graph (Neo4j), and vector (Qdrant) operations.
type SidecarService struct {
	baseURL string
	client  *http.Client
	logger  *zap.Logger
}

func NewSidecarService(baseURL string, timeout time.Duration, logger *zap.Logger) *SidecarService {
	return &SidecarService{
		baseURL: baseURL,
		client:  newSidecarHTTPClient(timeout),
		logger:  logger,
	}
}

// BaseURL returns the configured base URL of the Python sidecar.
func (s *SidecarService) BaseURL() string {
	return s.baseURL
}

// Post exposes the internal HTTP POST helper for handler layers that need
// to call arbitrary sidecar endpoints (e.g. Fanqie upload routes).
func (s *SidecarService) Post(ctx context.Context, path string, body interface{}) (json.RawMessage, error) {
	return s.post(ctx, path, body)
}

// PostOnce sends a non-idempotent sidecar request exactly once. Publication
// endpoints must use this path because retrying after a lost response can
// create duplicate remote chapters.
func (s *SidecarService) PostOnce(ctx context.Context, path string, body interface{}) (json.RawMessage, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("marshal: %w", err)
	}
	raw, err := doJSONRequestOnce(ctx, s.client, "POST "+path, func(ctx context.Context) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.baseURL+path, bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		return req, nil
	})
	if err != nil {
		return nil, fmt.Errorf("sidecar POST %s: %w", path, err)
	}
	return raw, nil
}

func (s *SidecarService) post(ctx context.Context, path string, body interface{}) (json.RawMessage, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("marshal: %w", err)
	}
	raw, err := doRetriableJSONRequest(ctx, s.client, s.logger, "POST "+path, func(ctx context.Context) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.baseURL+path, bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		return req, nil
	})
	if err != nil {
		return nil, fmt.Errorf("sidecar POST %s: %w", path, err)
	}
	return raw, nil
}

func (s *SidecarService) get(ctx context.Context, path string) (json.RawMessage, error) {
	raw, err := doRetriableJSONRequest(ctx, s.client, s.logger, "GET "+path, func(ctx context.Context) (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, s.baseURL+path, nil)
	})
	if err != nil {
		return nil, fmt.Errorf("sidecar GET %s: %w", path, err)
	}
	return raw, nil
}

// ── Agent ─────────────────────────────────────────────────────────────────────

// RunAgent starts an agent session and returns the session ID immediately.
func (s *SidecarService) RunAgent(ctx context.Context, projectID string, req models.AgentRunRequest, requestID ...string) (string, error) {
	req.Language = normalizeQualityLanguage(req.Language)
	stableRequestID := ""
	if len(requestID) > 0 {
		stableRequestID = requestID[0]
	}
	if stableRequestID == "" {
		stableRequestID = uuid.NewString()
	}
	// Merge project_id into request body
	body := map[string]interface{}{
		"request_id":        stableRequestID,
		"project_id":        projectID,
		"task_type":         req.TaskType,
		"language":          req.Language,
		"user_prompt":       req.UserPrompt,
		"outline_hint":      req.OutlineHint,
		"llm_config":        req.LLMConfig,
		"max_retries":       req.MaxRetries,
		"min_quality_score": req.MinQuality,
	}
	if req.ChapterNum != nil {
		body["chapter_num"] = *req.ChapterNum
	}
	if req.StyleProfile != nil {
		body["style_profile"] = req.StyleProfile
	}

	raw, err := s.post(ctx, "/agent/run", body)
	if err != nil {
		return "", err
	}
	var result struct {
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return "", fmt.Errorf("parse agent/run response: %w", err)
	}
	return result.SessionID, nil
}

// GetAgentStatus fetches the current session state.
func (s *SidecarService) GetAgentStatus(ctx context.Context, sessionID string) (*models.AgentSessionStatus, error) {
	raw, err := s.get(ctx, "/agent/status/"+sessionID)
	if err != nil {
		return nil, err
	}
	var status models.AgentSessionStatus
	if err := json.Unmarshal(raw, &status); err != nil {
		return nil, err
	}
	status.SessionID = sessionID
	return &status, nil
}

// SyncProjectGraph triggers a full sync of PostgreSQL project data → Neo4j.
// Called after project creation, character updates, or constitution changes.
func (s *SidecarService) SyncProjectGraph(ctx context.Context, projectID string) error {
	_, err := s.post(ctx, "/graph/sync-project/"+projectID, nil)
	if isSidecarFeatureDisabled(err, "neo4j") {
		return nil
	}
	return err
}

func (s *SidecarService) DeleteProjectGraph(ctx context.Context, projectID string) error {
	_, err := s.post(ctx, "/graph/delete-project", map[string]string{"project_id": projectID})
	// Project deletion also runs on minimal and standard deployments, where
	// Neo4j is intentionally absent and therefore there is no graph to delete.
	if isSidecarFeatureDisabled(err, "neo4j") {
		return nil
	}
	return err
}

// DeleteProjectMemory removes Redis continuity keys and the sidecar's local
// accepted-version fence after the relational project has been deleted.
func (s *SidecarService) DeleteProjectMemory(ctx context.Context, projectID string) error {
	_, err := s.post(ctx, "/agent/memory/delete-project", map[string]string{"project_id": projectID})
	return err
}

// ── Graph ─────────────────────────────────────────────────────────────────────

// GetGraphEntities returns the full knowledge graph for a project.
func (s *SidecarService) GetGraphEntities(ctx context.Context, projectID string) (*models.GraphData, error) {
	raw, err := s.get(ctx, "/graph/entities/"+projectID)
	if err != nil {
		return nil, err
	}
	var data models.GraphData
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, err
	}
	return &data, nil
}

// QueryGraph executes a read Cypher query.
func (s *SidecarService) QueryGraph(ctx context.Context, req models.GraphQueryRequest) (json.RawMessage, error) {
	return s.post(ctx, "/graph/query", req)
}

// ── Vector ────────────────────────────────────────────────────────────────────

// GetVectorStatus returns Qdrant collection stats for every stored revision of
// a project. Most callers should use GetVectorStatusForRevision so a staged
// rebuild cannot inflate the active index's visible counts.
func (s *SidecarService) GetVectorStatus(ctx context.Context, projectID string) (*models.VectorStatus, error) {
	return s.getVectorStatus(ctx, projectID, "")
}

// GetVectorStatusForRevision returns Qdrant collection stats for exactly one
// complete project index revision.
func (s *SidecarService) GetVectorStatusForRevision(ctx context.Context, projectID, indexRevision string) (*models.VectorStatus, error) {
	return s.getVectorStatus(ctx, projectID, indexRevision)
}

func (s *SidecarService) getVectorStatus(ctx context.Context, projectID, indexRevision string) (*models.VectorStatus, error) {
	path := "/vector/status/" + projectID
	if indexRevision != "" {
		path += "?" + url.Values{"index_revision": []string{indexRevision}}.Encode()
	}
	raw, err := s.get(ctx, path)
	if err != nil {
		return nil, err
	}
	var status models.VectorStatus
	if err := json.Unmarshal(raw, &status); err != nil {
		return nil, err
	}
	return &status, nil
}

// SearchVector performs a semantic search against a Qdrant collection.
func (s *SidecarService) SearchVector(ctx context.Context, projectID string, req models.VectorSearchRequest) (json.RawMessage, error) {
	body := map[string]interface{}{
		"project_id": projectID,
		"query":      req.Query,
		"limit":      req.Limit,
	}
	if req.TopK > 0 {
		body["top_k"] = req.TopK
	}
	if req.Collection != "" {
		body["collection"] = req.Collection
	}
	if len(req.Collections) > 0 {
		body["collections"] = req.Collections
	}
	if req.ScoreThreshold != nil {
		body["score_threshold"] = *req.ScoreThreshold
	}
	if req.IndexRevision != "" {
		body["index_revision"] = req.IndexRevision
	}
	return s.post(ctx, "/vector/search", body)
}

// ── RAG (backward-compat wrapper used by legacy chapter service) ──────────────

// StreamURL returns the SSE stream URL for the agent session.
func (s *SidecarService) StreamURL(sessionID string) string {
	return s.baseURL + "/agent/stream/" + sessionID
}

// BatchStreamURL returns the SSE URL for a batch generation session.
func (s *SidecarService) BatchStreamURL(batchID string) string {
	return s.baseURL + "/agent/batch-stream/" + batchID
}

// RunBatchAgent starts a sequential multi-chapter agent batch and returns the batch ID.
func (s *SidecarService) RunBatchAgent(ctx context.Context, projectID string, req models.BatchAgentRunRequest, requestID ...string) (string, error) {
	req.Language = normalizeQualityLanguage(req.Language)
	stableRequestID := ""
	if len(requestID) > 0 {
		stableRequestID = requestID[0]
	}
	if stableRequestID == "" {
		stableRequestID = uuid.NewString()
	}
	body := map[string]interface{}{
		"request_id":        stableRequestID,
		"project_id":        projectID,
		"chapter_nums":      req.ChapterNums,
		"language":          req.Language,
		"outline_hints":     req.OutlineHints,
		"llm_config":        req.LLMConfig,
		"max_retries":       req.MaxRetries,
		"min_quality_score": req.MinQuality,
	}
	if req.StyleProfile != nil {
		body["style_profile"] = req.StyleProfile
	}
	raw, err := s.post(ctx, "/agent/batch-run", body)
	if err != nil {
		return "", err
	}
	var result struct {
		BatchID string `json:"batch_id"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return "", fmt.Errorf("parse agent/batch-run response: %w", err)
	}
	return result.BatchID, nil
}

// AcknowledgeBatchChapter releases the sidecar batch after the backend has
// persisted and quality-gated the chapter. It is idempotent, so a retry after
// a lost HTTP response cannot advance the batch twice.
func (s *SidecarService) AcknowledgeBatchChapter(
	ctx context.Context,
	batchID string,
	projectID string,
	chapterNum int,
	finalText, chapterSummary string,
) error {
	_, err := s.post(ctx, "/agent/batch-ack/"+batchID, map[string]interface{}{
		"batch_id":        batchID,
		"project_id":      projectID,
		"chapter_num":     chapterNum,
		"final_text":      finalText,
		"chapter_summary": chapterSummary,
	})
	return err
}

// CancelProjectAgentSessions stops all sidecar agent work for a project in one
// idempotent call. Project lifecycle handlers freeze the database rows first,
// so a delayed response can never be persisted after pause/reset/delete.
func (s *SidecarService) CancelProjectAgentSessions(ctx context.Context, projectID string) error {
	_, err := s.post(ctx, "/agent/cancel-project/"+projectID, nil)
	return err
}

// CancelAgentSession stops one idempotent agent request. It is used after a
// startup acknowledgement is ambiguous so a lost response cannot leave an
// expensive sidecar run detached from its durable backend session.
func (s *SidecarService) CancelAgentSession(ctx context.Context, sessionID string) error {
	_, err := s.post(ctx, "/agent/cancel/"+url.PathEscape(sessionID), nil)
	return err
}

// GetBatchAgentStatus fetches the current state of a batch generation session.
func (s *SidecarService) GetBatchAgentStatus(ctx context.Context, batchID string) (json.RawMessage, error) {
	return s.get(ctx, "/agent/batch-status/"+batchID)
}

func (s *SidecarService) GetBatchAgentStatusTyped(ctx context.Context, batchID string) (*models.AgentBatchStatus, error) {
	raw, err := s.GetBatchAgentStatus(ctx, batchID)
	if err != nil {
		return nil, err
	}
	var status models.AgentBatchStatus
	if err := json.Unmarshal(raw, &status); err != nil {
		return nil, fmt.Errorf("parse agent/batch-status response: %w", err)
	}
	if status.Chapters == nil {
		status.Chapters = map[string]models.AgentBatchChapterResult{}
	}
	return &status, nil
}

// SearchSensoryViaQdrant replaces the old pgvector-based SearchSensory.
// Calls the Python sidecar's Qdrant-backed vector search.
func (s *SidecarService) SearchSensoryViaQdrant(ctx context.Context, projectID, query, collection string, k int) ([]string, error) {
	body := map[string]interface{}{
		"project_id": projectID,
		"collection": collection,
		"query":      query,
		"limit":      k,
	}
	raw, err := s.post(ctx, "/vector/search", body)
	if err != nil {
		s.logger.Warn("Qdrant search failed, returning empty", zap.Error(err))
		return nil, nil // graceful degradation
	}
	var result struct {
		Hits []struct {
			Content string `json:"content"`
		} `json:"hits"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(result.Hits))
	for _, h := range result.Hits {
		out = append(out, h.Content)
	}
	return out, nil
}
