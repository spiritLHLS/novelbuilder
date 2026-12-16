package services

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"go.uber.org/zap"
)

var ErrVectorStoreDisabled = errors.New("vector store is disabled")

const (
	defaultRAGIndexRevision = "initial"

	vectorSourceReference  = "reference"
	vectorSourceWorldBible = "world_bible"
	vectorSourceCharacter  = "character"
	vectorSourceChapter    = "chapter"
)

// RAGService handles vector retrieval.
// New architecture: delegates all embedding/search to the Python sidecar's
// Qdrant endpoints. The PostgreSQL vector_store table is kept for metadata
// but vector operations no longer use pgvector.
type RAGService struct {
	db         *database.DB
	sidecarURL string
	httpClient *http.Client
	logger     *zap.Logger
}

func NewRAGService(db *database.DB, sidecarURL string, timeout time.Duration, logger *zap.Logger) *RAGService {
	return &RAGService{
		db:         db,
		sidecarURL: sidecarURL,
		httpClient: newSidecarHTTPClient(timeout),
		logger:     logger,
	}
}

// ActiveIndexRevision resolves the complete vector snapshot currently visible
// for a project. Queue-driven rebuilds update this value only after the new
// snapshot has been fully written, so readers never mix staged and active data.
func (r *RAGService) ActiveIndexRevision(ctx context.Context, projectID string) (string, error) {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" || r == nil || r.db == nil {
		return "", nil
	}
	// Read the project pointer for every high-level RAG operation. A staged
	// rebuild is published transactionally, and a process-local cache would let
	// another app instance's activation remain invisible indefinitely.
	var revision string
	if err := r.db.QueryRow(ctx,
		`SELECT COALESCE(NULLIF(rag_index_revision,''),$2) FROM projects WHERE id=$1`,
		projectID, defaultRAGIndexRevision,
	).Scan(&revision); err != nil {
		return "", fmt.Errorf("load active RAG index revision: %w", err)
	}
	revision = strings.TrimSpace(revision)
	if revision == "" {
		revision = defaultRAGIndexRevision
	}
	return revision, nil
}

func (r *RAGService) attachActiveIndexRevision(ctx context.Context, projectID string, metadata map[string]interface{}) (map[string]interface{}, error) {
	metadata = cloneEmbeddingMetadata(metadata)
	if revision, exists := metadata["index_revision"].(string); exists && strings.TrimSpace(revision) != "" {
		return metadata, nil
	}
	revision, err := r.ActiveIndexRevision(ctx, projectID)
	if err != nil {
		return nil, err
	}
	if revision != "" {
		metadata["index_revision"] = revision
	}
	return metadata, nil
}

// embedRequest mirrors the Python sidecar /embed body.
type embedRequest struct {
	Text string `json:"text"`
}

type embedResponse struct {
	Embedding []float32 `json:"embedding"`
}

// GetEmbedding returns an embedding vector from the Python sidecar.
// Returns nil, nil on sidecar unavailability for graceful degradation.
func (r *RAGService) GetEmbedding(ctx context.Context, text string) ([]float32, error) {
	body, err := json.Marshal(embedRequest{Text: text})
	if err != nil {
		return nil, fmt.Errorf("encode embedding request: %w", err)
	}
	raw, err := doRetriableJSONRequest(ctx, r.httpClient, r.logger, "POST /embed", func(ctx context.Context) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost,
			r.sidecarURL+"/embed", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		return req, nil
	})
	if err != nil {
		if isSidecarFeatureDisabled(err, "qdrant") {
			return nil, nil
		}
		return nil, fmt.Errorf("embedding sidecar: %w", err)
	}

	var er embedResponse
	if err := json.Unmarshal(raw, &er); err != nil {
		return nil, err
	}
	return er.Embedding, nil
}

// sidecarPost is a helper for calling sidecar JSON endpoints.
func (r *RAGService) sidecarPost(ctx context.Context, path string, body interface{}) (json.RawMessage, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("encode sidecar %s request: %w", path, err)
	}
	raw, err := doRetriableJSONRequest(ctx, r.httpClient, r.logger, "POST "+path, func(ctx context.Context) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost,
			r.sidecarURL+path, bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		return req, nil
	})
	if err != nil {
		return nil, fmt.Errorf("sidecar %s: %w", path, err)
	}
	return raw, nil
}

// FilterVectorSearchResponse removes vector hits that do not belong to the
// requested project or active index revision, then verifies each reference hit
// against the source's completed state and current content revision. A
// replacement intentionally leaves the previous active Qdrant revision in place
// until publication; both database-backed checks are required to keep that old
// source generation out of new chapter prompts.
//
// The source IDs are collected first and checked with one bounded SQL query.
// This keeps retrieval independent of hit count and avoids an N+1 query path.
func (r *RAGService) FilterVectorSearchResponse(ctx context.Context, projectID string, raw json.RawMessage) (json.RawMessage, error) {
	if r == nil || r.db == nil || len(raw) == 0 {
		return raw, nil
	}
	activeIndexRevision, err := r.ActiveIndexRevision(ctx, projectID)
	if err != nil {
		return nil, err
	}
	return r.FilterVectorSearchResponseAtRevision(ctx, projectID, activeIndexRevision, raw)
}

// FilterVectorSearchResponseAtRevision accepts a revision already resolved by
// the caller so a request that has just loaded the active pointer does not make
// a duplicate database round trip.
func (r *RAGService) FilterVectorSearchResponseAtRevision(
	ctx context.Context,
	projectID string,
	activeIndexRevision string,
	raw json.RawMessage,
) (json.RawMessage, error) {
	if r == nil || r.db == nil || len(raw) == 0 {
		return raw, nil
	}
	projectID = strings.TrimSpace(projectID)
	activeIndexRevision = strings.TrimSpace(activeIndexRevision)
	if projectID == "" {
		return nil, fmt.Errorf("vector response project scope is required")
	}

	var response map[string]json.RawMessage
	if err := json.Unmarshal(raw, &response); err != nil {
		return nil, fmt.Errorf("decode vector search response: %w", err)
	}
	if response == nil {
		return raw, nil
	}

	type hitSet struct {
		field string
		hits  []vectorSearchHit
	}
	hitSets := make([]hitSet, 0, 2)
	referenceIDs := make(map[string]struct{})
	for _, field := range []string{"hits", "results"} {
		encoded, exists := response[field]
		if !exists || strings.TrimSpace(string(encoded)) == "null" {
			continue
		}
		var rawHits []json.RawMessage
		if err := json.Unmarshal(encoded, &rawHits); err != nil {
			return nil, fmt.Errorf("decode vector search %s: %w", field, err)
		}
		hits := make([]vectorSearchHit, 0, len(rawHits))
		for _, rawHit := range rawHits {
			hit := classifyVectorSearchHit(rawHit, projectID, activeIndexRevision)
			hits = append(hits, hit)
			if !hit.inProjectRevision || !hit.isReference {
				continue
			}
			// Invalid or absent IDs are deliberately not queried and will be
			// excluded below because they cannot be proven visible.
			if _, err := uuid.Parse(hit.sourceID); err == nil {
				referenceIDs[hit.sourceID] = struct{}{}
			}
		}
		hitSets = append(hitSets, hitSet{field: field, hits: hits})
	}
	if len(hitSets) == 0 {
		return raw, nil
	}

	visibleReferenceRevisions, err := r.completedReferenceRevisions(ctx, projectID, referenceIDs)
	if err != nil {
		return nil, err
	}
	for _, set := range hitSets {
		filtered := make([]json.RawMessage, 0, len(set.hits))
		for _, hit := range set.hits {
			if !hit.inProjectRevision ||
				(hit.isReference && (!validReferenceContentRevision(hit.sourceRevision) ||
					visibleReferenceRevisions[hit.sourceID] != hit.sourceRevision)) {
				continue
			}
			filtered = append(filtered, hit.raw)
		}
		encoded, err := json.Marshal(filtered)
		if err != nil {
			return nil, fmt.Errorf("encode filtered vector search %s: %w", set.field, err)
		}
		response[set.field] = encoded
	}
	filtered, err := json.Marshal(response)
	if err != nil {
		return nil, fmt.Errorf("encode filtered vector search response: %w", err)
	}
	return filtered, nil
}

type vectorSearchHit struct {
	raw               json.RawMessage
	isReference       bool
	sourceID          string
	sourceRevision    string
	inProjectRevision bool
}

func classifyVectorSearchHit(
	raw json.RawMessage,
	projectID string,
	activeIndexRevision string,
) vectorSearchHit {
	var hit struct {
		Metadata map[string]json.RawMessage `json:"metadata"`
	}
	if err := json.Unmarshal(raw, &hit); err != nil {
		return vectorSearchHit{}
	}
	result := vectorSearchHit{raw: raw}
	if hit.Metadata == nil {
		return result
	}
	projectRaw, ok := hit.Metadata["project_id"]
	if !ok {
		return result
	}
	var hitProjectID string
	if err := json.Unmarshal(projectRaw, &hitProjectID); err != nil {
		return vectorSearchHit{}
	}
	if strings.TrimSpace(hitProjectID) != projectID {
		return result
	}
	if activeIndexRevision != "" {
		revisionRaw, ok := hit.Metadata["index_revision"]
		if !ok {
			return result
		}
		var hitRevision string
		if err := json.Unmarshal(revisionRaw, &hitRevision); err != nil {
			return vectorSearchHit{}
		}
		if strings.TrimSpace(hitRevision) != activeIndexRevision {
			return result
		}
	}
	sourceTypeRaw, ok := hit.Metadata["source_type"]
	if !ok {
		return result
	}
	var sourceType string
	if err := json.Unmarshal(sourceTypeRaw, &sourceType); err != nil {
		return vectorSearchHit{}
	}
	sourceType = strings.TrimSpace(sourceType)
	if !isKnownVectorSourceType(sourceType) {
		return result
	}
	result.inProjectRevision = true
	if sourceType != vectorSourceReference {
		return result
	}
	result.isReference = true
	sourceID := ""
	if sourceIDRaw, ok := hit.Metadata["source_id"]; ok {
		if err := json.Unmarshal(sourceIDRaw, &sourceID); err != nil {
			return vectorSearchHit{}
		}
	}
	result.sourceID = strings.TrimSpace(sourceID)
	if sourceRevisionRaw, ok := hit.Metadata["source_revision"]; ok {
		if err := json.Unmarshal(sourceRevisionRaw, &result.sourceRevision); err != nil {
			return vectorSearchHit{}
		}
		result.sourceRevision = strings.TrimSpace(result.sourceRevision)
	}
	return result
}

// isKnownVectorSourceType is deliberately a closed set. New databases never
// write untyped vectors, so accepting an absent or arbitrary source type at
// read time would let malformed or legacy points bypass visibility checks.
func isKnownVectorSourceType(sourceType string) bool {
	switch sourceType {
	case vectorSourceReference, vectorSourceWorldBible, vectorSourceCharacter, vectorSourceChapter:
		return true
	default:
		return false
	}
}

func (r *RAGService) completedReferenceRevisions(ctx context.Context, projectID string, candidateIDs map[string]struct{}) (map[string]string, error) {
	visible := make(map[string]string, len(candidateIDs))
	ids := make([]string, 0, len(candidateIDs))
	for sourceID := range candidateIDs {
		if _, err := uuid.Parse(sourceID); err == nil {
			ids = append(ids, sourceID)
		}
	}
	if len(ids) == 0 {
		return visible, nil
	}
	sort.Strings(ids)
	rows, err := r.db.Query(ctx,
		`SELECT r.id::text, r.content_revision
		 FROM reference_materials r
		 WHERE r.project_id=$1 AND r.status='completed' AND r.id=ANY($2::uuid[])
		   AND `+completedReferenceSourcePredicate,
		projectID, ids)
	if err != nil {
		return nil, fmt.Errorf("load visible reference vector sources: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var sourceID, revision string
		if err := rows.Scan(&sourceID, &revision); err != nil {
			return nil, fmt.Errorf("scan visible reference vector source: %w", err)
		}
		if validReferenceContentRevision(revision) {
			visible[strings.TrimSpace(sourceID)] = strings.TrimSpace(revision)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate visible reference vector sources: %w", err)
	}
	return visible, nil
}

// SearchSensory retrieves semantically similar content from Qdrant via sidecar.
// Falls back to empty result if sidecar is unavailable.
func (r *RAGService) SearchSensory(ctx context.Context, projectID, query, collection string, k int) ([]string, error) {
	return r.searchSensoryBeforeChapter(ctx, projectID, query, collection, k, 0)
}

func (r *RAGService) SearchSensoryBeforeChapter(
	ctx context.Context, projectID, query, collection string, k, chapterBefore int,
) ([]string, error) {
	return r.searchSensoryBeforeChapter(ctx, projectID, query, collection, k, chapterBefore)
}

func (r *RAGService) searchSensoryBeforeChapter(
	ctx context.Context, projectID, query, collection string, k, chapterBefore int,
) ([]string, error) {
	revision, err := r.ActiveIndexRevision(ctx, projectID)
	if err != nil {
		return nil, err
	}
	body := map[string]interface{}{
		"project_id": projectID,
		"collection": collection,
		"query":      query,
		"limit":      k,
	}
	if chapterBefore > 0 {
		body["chapter_before"] = chapterBefore
	}
	if revision != "" {
		body["index_revision"] = revision
	}
	raw, err := r.sidecarPost(ctx, "/vector/search", body)
	if err != nil {
		if isSidecarFeatureDisabled(err, "qdrant") {
			return nil, nil
		}
		return nil, err
	}
	raw, err = r.FilterVectorSearchResponseAtRevision(ctx, projectID, revision, raw)
	if err != nil {
		return nil, err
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

// StoreEmbedding upserts a single piece of content into Qdrant via sidecar.
func (r *RAGService) StoreEmbedding(ctx context.Context, projectID, collection, content, sourceType, sourceID string, metadata map[string]interface{}) error {
	_, err := r.StoreEmbeddingWithStatus(ctx, projectID, collection, content, sourceType, sourceID, metadata)
	return err
}

// StoreEmbeddingWithStatus distinguishes a completed Qdrant write from an
// optional deployment where vector storage is disabled.
func (r *RAGService) StoreEmbeddingWithStatus(ctx context.Context, projectID, collection, content, sourceType, sourceID string, metadata map[string]interface{}) (bool, error) {
	metadata, err := r.attachActiveIndexRevision(ctx, projectID, metadata)
	if err != nil {
		return false, fmt.Errorf("resolve active RAG index revision: %w", err)
	}
	metadata["source_type"] = sourceType
	metadata["source_id"] = sourceID

	body := map[string]interface{}{
		"project_id": projectID,
		"collection": collection,
		"content":    content,
		"metadata":   metadata,
	}
	if sourceType == "chapter" && sourceID != "" {
		body["point_id"] = sourceID
	}
	_, err = r.sidecarPost(ctx, "/vector/upsert", body)
	if err != nil {
		if isSidecarFeatureDisabled(err, "qdrant") {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// BatchEmbedItem is the input unit for StoreEmbeddingBatch.
type BatchEmbedItem struct {
	Collection string
	Content    string
	SourceType string
	SourceID   string
	Metadata   map[string]interface{}
}

// StoreEmbeddingBatch sends all items to Qdrant in a single batch request.
// The Python sidecar handles concurrent embedding internally — no N+1 here.
func (r *RAGService) StoreEmbeddingBatch(ctx context.Context, projectID string, items []BatchEmbedItem) error {
	_, err := r.StoreEmbeddingBatchWithStatus(ctx, projectID, items)
	return err
}

// StoreEmbeddingBatchWithStatus reports whether the batch reached Qdrant.
// An empty batch is complete without contacting the sidecar.
func (r *RAGService) StoreEmbeddingBatchWithStatus(ctx context.Context, projectID string, items []BatchEmbedItem) (bool, error) {
	if len(items) == 0 {
		return true, nil
	}

	activeRevision, err := r.ActiveIndexRevision(ctx, projectID)
	if err != nil {
		return false, fmt.Errorf("resolve active RAG index revision: %w", err)
	}

	// The sidecar caps a request at 10,000 items. Smaller bounded batches also
	// keep large reference-library rebuilds under HTTP and embedding memory
	// limits while avoiding one request per chapter.
	const batchSize = 500
	for start := 0; start < len(items); start += batchSize {
		end := start + batchSize
		if end > len(items) {
			end = len(items)
		}
		qdrantItems := make([]map[string]interface{}, 0, end-start)
		for _, item := range items[start:end] {
			meta := cloneEmbeddingMetadata(item.Metadata)
			if _, explicit := meta["index_revision"].(string); !explicit && activeRevision != "" {
				meta["index_revision"] = activeRevision
			}
			meta["source_type"] = item.SourceType
			meta["source_id"] = item.SourceID
			qdrantItems = append(qdrantItems, map[string]interface{}{
				"collection": item.Collection,
				"content":    item.Content,
				"metadata":   meta,
			})
		}
		_, err := r.sidecarPost(ctx, "/vector/upsert-batch", map[string]interface{}{
			"project_id": projectID,
			"items":      qdrantItems,
		})
		if err != nil {
			if isSidecarFeatureDisabled(err, "qdrant") {
				return false, nil
			}
			return false, err
		}
	}
	return true, nil
}

func cloneEmbeddingMetadata(metadata map[string]interface{}) map[string]interface{} {
	clone := make(map[string]interface{}, len(metadata)+2)
	for key, value := range metadata {
		clone[key] = value
	}
	return clone
}

// DeleteBySourceID removes all Qdrant points for a specific source.
func (r *RAGService) DeleteBySourceID(ctx context.Context, projectID, sourceID string) error {
	body := map[string]interface{}{
		"project_id": projectID,
		"source_id":  sourceID,
	}
	_, err := r.sidecarPost(ctx, "/vector/delete-by-source", body)
	if err != nil {
		if isSidecarFeatureDisabled(err, "qdrant") {
			return nil
		}
		return err
	}
	return nil
}

// DeleteBySourceIDs removes a bounded set of sources without issuing one HTTP
// request per chapter. Large imports are chunked to keep request bodies small.
func (r *RAGService) DeleteBySourceIDs(ctx context.Context, projectID string, sourceIDs []string) error {
	return r.DeleteBySourceIDsKeepingRevisions(ctx, projectID, sourceIDs, nil)
}

// DeleteBySourceIDsKeepingRevisions removes stale points while preserving the
// current embedding for sources that were rewritten after the cleanup was
// queued. Older points and legacy points without a revision are removed.
func (r *RAGService) DeleteBySourceIDsKeepingRevisions(ctx context.Context, projectID string, sourceIDs []string, keepRevisions map[string]string) error {
	return r.DeleteBySourceIDsWithRevisionPolicy(ctx, projectID, sourceIDs, keepRevisions, nil)
}

// DeleteBySourceIDsWithRevisionPolicy supports two non-overlapping cleanup
// policies in one bounded request: preserve the current revision while deleting
// stale points, or delete one exact revision without touching a newer rewrite.
func (r *RAGService) DeleteBySourceIDsWithRevisionPolicy(
	ctx context.Context,
	projectID string,
	sourceIDs []string,
	keepRevisions map[string]string,
	deleteRevisions map[string]string,
) error {
	const chunkSize = 500
	seen := make(map[string]bool, len(sourceIDs))
	unique := make([]string, 0, len(sourceIDs))
	for _, sourceID := range sourceIDs {
		if sourceID != "" && !seen[sourceID] {
			seen[sourceID] = true
			unique = append(unique, sourceID)
		}
	}
	for start := 0; start < len(unique); start += chunkSize {
		end := start + chunkSize
		if end > len(unique) {
			end = len(unique)
		}
		keepChunk := make(map[string]string)
		deleteChunk := make(map[string]string)
		for _, sourceID := range unique[start:end] {
			if revision := strings.TrimSpace(keepRevisions[sourceID]); revision != "" {
				keepChunk[sourceID] = revision
			}
			if revision := strings.TrimSpace(deleteRevisions[sourceID]); revision != "" {
				deleteChunk[sourceID] = revision
			}
		}
		_, err := r.sidecarPost(ctx, "/vector/delete-by-sources", map[string]interface{}{
			"project_id":              projectID,
			"source_ids":              unique[start:end],
			"keep_source_revisions":   keepChunk,
			"delete_source_revisions": deleteChunk,
		})
		if err != nil {
			if isSidecarFeatureDisabled(err, "qdrant") {
				return nil
			}
			return err
		}
	}
	return nil
}

// DeleteForProject removes all vector data across every Qdrant collection for
// the given project. Called before a full rebuild so stale vectors don't linger.
func (r *RAGService) DeleteForProject(ctx context.Context, projectID string) error {
	return r.DeleteForProjectKeepingRevision(ctx, projectID, "")
}

func (r *RAGService) DeleteForProjectKeepingRevision(ctx context.Context, projectID, keepRevision string) error {
	body := map[string]interface{}{
		"project_id": projectID,
	}
	if keepRevision = strings.TrimSpace(keepRevision); keepRevision != "" {
		body["keep_source_revision"] = keepRevision
	}
	_, err := r.sidecarPost(ctx, "/vector/delete-project", body)
	if err != nil {
		if isSidecarFeatureDisabled(err, "qdrant") {
			return nil
		}
		return err
	}
	return nil
}

// DeleteForProjectRevision removes only one staged revision. It is used after a
// failed or cancelled rebuild so the prior complete project index remains live.
func (r *RAGService) DeleteForProjectRevision(ctx context.Context, projectID, revision string) error {
	revision = strings.TrimSpace(revision)
	if revision == "" {
		return fmt.Errorf("project revision cleanup requires source_revision")
	}
	_, err := r.sidecarPost(ctx, "/vector/delete-project", map[string]interface{}{
		"project_id":             projectID,
		"delete_source_revision": revision,
	})
	if err != nil {
		if isSidecarFeatureDisabled(err, "qdrant") {
			return nil
		}
		return err
	}
	return nil
}

// DeleteForProjectKeepingIndexRevision retires every inactive full-index
// snapshot. It deliberately targets index_revision rather than source_revision,
// which continues to protect targeted source cleanup from racing rewrites.
func (r *RAGService) DeleteForProjectKeepingIndexRevision(ctx context.Context, projectID, revision string) error {
	revision = strings.TrimSpace(revision)
	if revision == "" {
		return fmt.Errorf("active RAG index revision is required")
	}
	_, err := r.sidecarPost(ctx, "/vector/delete-project", map[string]interface{}{
		"project_id":          projectID,
		"keep_index_revision": revision,
	})
	if err != nil {
		if isSidecarFeatureDisabled(err, "qdrant") {
			return nil
		}
		return err
	}
	return nil
}

// DeleteForProjectIndexRevision discards one incomplete full-index snapshot.
func (r *RAGService) DeleteForProjectIndexRevision(ctx context.Context, projectID, revision string) error {
	revision = strings.TrimSpace(revision)
	if revision == "" {
		return fmt.Errorf("RAG index revision cleanup requires index_revision")
	}
	_, err := r.sidecarPost(ctx, "/vector/delete-project", map[string]interface{}{
		"project_id":            projectID,
		"delete_index_revision": revision,
	})
	if err != nil {
		if isSidecarFeatureDisabled(err, "qdrant") {
			return nil
		}
		return err
	}
	return nil
}

// CollectionStat carries per-collection counts.
type CollectionStat struct {
	Collection string `json:"collection"`
	Count      int    `json:"count"`
}

// GetProjectStats returns per-collection counts from the active complete index
// snapshot. A full rebuild may coexist with a staged snapshot briefly, and
// exposing both would make the reference UI overstate available content.
func (r *RAGService) GetProjectStats(ctx context.Context, projectID string) ([]CollectionStat, error) {
	revision, err := r.ActiveIndexRevision(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("resolve active RAG index revision: %w", err)
	}
	path := r.sidecarURL + "/vector/status/" + projectID
	if revision != "" {
		path += "?" + url.Values{"index_revision": []string{revision}}.Encode()
	}
	raw, err := doRetriableJSONRequest(ctx, r.httpClient, r.logger, "GET /vector/status", func(ctx context.Context) (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet,
			path, nil)
	})
	if err != nil {
		if isSidecarFeatureDisabled(err, "qdrant") {
			return []CollectionStat{}, nil
		}
		return nil, err
	}

	var result struct {
		Collections []CollectionStat `json:"collections"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, err
	}
	return result.Collections, nil
}
