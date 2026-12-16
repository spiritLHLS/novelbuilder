package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
	"go.uber.org/zap"
)

func validatePublicHTTPURL(rawURL string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return validateOutboundPublicURL(ctx, rawURL, "reference URL")
}

// isTextContentType returns true for text-based MIME types.
func isTextContentType(ct string) bool {
	ct = strings.ToLower(ct)
	allowedPrefixes := []string{"text/", "application/json", "application/xml", "application/atom", "application/rss"}
	for _, prefix := range allowedPrefixes {
		if strings.Contains(ct, prefix) {
			return true
		}
	}
	return false
}

// ============================================================
// Reference Material Service
// ============================================================

type ReferenceService struct {
	db         *database.DB
	sidecarURL string
	rag        *RAGService
	logger     *zap.Logger
	urlHTTP    *http.Client
}

var (
	ErrReferenceInUse              = errors.New("reference is used by a continuation project")
	ErrReferenceBusy               = errors.New("reference still has active tasks")
	ErrReferenceDeletionInProgress = errors.New("reference deletion cleanup is already in progress")
	ErrReferenceDeletionPending    = errors.New("reference deletion cleanup requires retry")
	ErrRAGSourceChanged            = errors.New("RAG source data changed during rebuild")
)

func NewReferenceService(db *database.DB, sidecarURL string, rag *RAGService, logger *zap.Logger) *ReferenceService {
	return &ReferenceService{
		db: db, sidecarURL: sidecarURL, rag: rag, logger: logger,
		urlHTTP: newPublicHTTPClient(30*time.Second, 5),
	}
}

func (s *ReferenceService) referenceURLHTTPClient() *http.Client {
	if s != nil && s.urlHTTP != nil {
		return s.urlHTTP
	}
	// Literal test services and older embedding code can omit the constructor.
	// Keep that path functional without introducing a racy lazy assignment.
	return newPublicHTTPClient(30*time.Second, 5)
}

func (s *ReferenceService) Create(ctx context.Context, projectID, title, author, genre, filePath, sourceURL string) (*models.ReferenceMaterial, error) {
	var err error
	title, author, genre, sourceURL, err = normalizeReferenceMaterialMetadata(title, author, genre, sourceURL)
	if err != nil {
		return nil, err
	}
	refID := uuid.New().String()
	contentRevision := newReferenceContentRevision()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin reference creation: %w", err)
	}
	defer tx.Rollback(ctx)
	// A reference source is project-owned content. Lock the project before the
	// insert so a deletion claim cannot race an upload or URL import and leave a
	// source row behind after its cleanup pass has already moved on.
	if err := lockProjectForTaskEnqueue(ctx, tx, projectID); err != nil {
		return nil, err
	}
	var ref models.ReferenceMaterial
	err = tx.QueryRow(ctx,
		`INSERT INTO reference_materials
		   (id, project_id, title, author, genre, file_path, source_url, content_revision, status, created_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'pending', NOW())
		 RETURNING id, project_id, title, author, genre, file_path, COALESCE(source_url,''), status, created_at`,
		refID, projectID, title, author, genre, filePath, sourceURL, contentRevision).Scan(
		&ref.ID, &ref.ProjectID, &ref.Title, &ref.Author, &ref.Genre, &ref.FilePath,
		&ref.SourceURL, &ref.Status, &ref.CreatedAt)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit reference creation: %w", err)
	}
	return &ref, nil
}

func (s *ReferenceService) Get(ctx context.Context, id string) (*models.ReferenceMaterial, error) {
	var ref models.ReferenceMaterial
	err := s.db.QueryRow(ctx,
		`SELECT id, project_id, title, author, genre, COALESCE(file_path, ''),
		        COALESCE(source_url, ''),
		        COALESCE(style_layer, '{}'), COALESCE(narrative_layer, '{}'), COALESCE(atmosphere_layer, '{}'),
		        COALESCE(migration_config, '{}'), COALESCE(style_collection, ''), status, created_at,
		        sample_texts,
		        COALESCE(fetch_status,'none'), COALESCE(fetch_done,0), COALESCE(fetch_total,0),
		        COALESCE(fetch_error,''), COALESCE(fetch_site,''), COALESCE(fetch_book_id,''),
		        COALESCE(fetch_chapter_ids,'[]'::jsonb)
		 FROM reference_materials WHERE id = $1`, id).Scan(
		&ref.ID, &ref.ProjectID, &ref.Title, &ref.Author, &ref.Genre, &ref.FilePath,
		&ref.SourceURL,
		rawJSONScanner{dst: &ref.StyleLayer},
		rawJSONScanner{dst: &ref.NarrativeLayer},
		rawJSONScanner{dst: &ref.AtmosphereLayer},
		rawJSONScanner{dst: &ref.MigrationConfig},
		&ref.StyleCollection, &ref.Status, &ref.CreatedAt,
		rawJSONScanner{dst: &ref.SampleTexts},
		&ref.FetchStatus, &ref.FetchDone, &ref.FetchTotal,
		&ref.FetchError, &ref.FetchSite, &ref.FetchBookID, rawJSONScanner{dst: &ref.FetchChapterIDs})
	if err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &ref, nil
}

func (s *ReferenceService) List(ctx context.Context, projectID string) ([]models.ReferenceMaterial, error) {
	rows, err := s.db.Query(ctx,
		`SELECT id, project_id, title, author, genre, COALESCE(file_path, ''),
		        COALESCE(source_url, ''),
		        COALESCE(style_layer, '{}'), COALESCE(narrative_layer, '{}'), COALESCE(atmosphere_layer, '{}'),
		        COALESCE(migration_config, '{}'), COALESCE(style_collection, ''), status, created_at,
		        sample_texts,
		        COALESCE(fetch_status,'none'), COALESCE(fetch_done,0), COALESCE(fetch_total,0),
		        COALESCE(fetch_error,''), COALESCE(fetch_site,''), COALESCE(fetch_book_id,''),
		        COALESCE(fetch_chapter_ids,'[]'::jsonb)
		 FROM reference_materials WHERE project_id = $1 ORDER BY created_at, id`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	refs := make([]models.ReferenceMaterial, 0)
	for rows.Next() {
		var ref models.ReferenceMaterial
		if err := rows.Scan(&ref.ID, &ref.ProjectID, &ref.Title, &ref.Author, &ref.Genre, &ref.FilePath,
			&ref.SourceURL,
			rawJSONScanner{dst: &ref.StyleLayer},
			rawJSONScanner{dst: &ref.NarrativeLayer},
			rawJSONScanner{dst: &ref.AtmosphereLayer},
			rawJSONScanner{dst: &ref.MigrationConfig},
			&ref.StyleCollection, &ref.Status, &ref.CreatedAt,
			rawJSONScanner{dst: &ref.SampleTexts},
			&ref.FetchStatus, &ref.FetchDone, &ref.FetchTotal,
			&ref.FetchError, &ref.FetchSite, &ref.FetchBookID, rawJSONScanner{dst: &ref.FetchChapterIDs}); err != nil {
			return nil, err
		}
		refs = append(refs, ref)
	}
	return refs, rows.Err()
}

func (s *ReferenceService) ClaimDeletion(ctx context.Context, id string) (string, []string, string, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return "", nil, "", err
	}
	defer tx.Rollback(ctx)
	var projectID, previousStatus string
	var contentCleanupToken *string
	var inUse, analysisMutationActive bool
	if err := tx.QueryRow(ctx,
		`SELECT COALESCE(project_id::text, '') FROM reference_materials WHERE id=$1`, id,
	).Scan(&projectID); err != nil {
		return "", nil, "", err
	}
	if projectID != "" {
		if err := lockProjectForTaskEnqueue(ctx, tx, projectID); err != nil {
			return "", nil, "", err
		}
	}
	if err := tx.QueryRow(ctx,
		`SELECT COALESCE(project_id::text, ''), status, EXISTS(
		   SELECT 1 FROM projects WHERE continuation_ref_id=$1
		 ), content_cleanup_token IS NOT NULL OR (
		   analysis_reset_token IS NOT NULL AND analysis_reset_started_at >= $2
		 ) OR EXISTS(
		   SELECT 1 FROM reference_analysis_jobs job
		   WHERE job.ref_id=reference_materials.id
		     AND job.import_status='processing' AND job.updated_at >= $3
		   ), content_cleanup_token FROM reference_materials WHERE id=$1 FOR UPDATE`,
		id, time.Now().UTC().Add(-analysisResetLease), time.Now().UTC().Add(-analysisImportLease),
	).Scan(&projectID, &previousStatus, &inUse, &analysisMutationActive, &contentCleanupToken); err != nil {
		return "", nil, "", err
	}
	if inUse {
		return "", nil, "", ErrReferenceInUse
	}
	if previousStatus == "importing" {
		return "", nil, "", ErrReferenceBusy
	}
	if previousStatus != "deleting" && projectID != "" {
		if err := ensureProjectReferenceCanonMutationIdleTx(ctx, tx, projectID, ""); err != nil {
			if errors.Is(err, ErrReferenceAnalysisBusy) {
				return "", nil, "", fmt.Errorf("%w: %v", ErrReferenceBusy, err)
			}
			return "", nil, "", err
		}
	}
	if previousStatus != "deleting" && analysisMutationActive {
		return "", nil, "", ErrReferenceBusy
	}
	rows, err := tx.Query(ctx,
		`WITH candidate_tasks AS (
		   SELECT fetch_task_id AS id FROM reference_materials WHERE id=$1 AND fetch_task_id IS NOT NULL
		   UNION
		   SELECT analysis_task_id AS id FROM reference_materials WHERE id=$1 AND analysis_task_id IS NOT NULL
		   UNION
		   SELECT task_id AS id FROM reference_analysis_jobs WHERE ref_id=$1 AND task_id IS NOT NULL
		 )
		 SELECT tq.id FROM task_queue tq
		 JOIN candidate_tasks candidate ON candidate.id=tq.id
		 WHERE tq.status IN ('pending','running','paused')`, id)
	if err != nil {
		return "", nil, "", err
	}
	defer rows.Close()
	var taskIDs []string
	for rows.Next() {
		var taskID string
		if err := rows.Scan(&taskID); err != nil {
			return "", nil, "", err
		}
		taskIDs = append(taskIDs, taskID)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return "", nil, "", err
	}
	rows.Close()
	if previousStatus == "deleting" {
		return projectID, taskIDs, "", ErrReferenceDeletionInProgress
	}
	cleanupToken := uuid.NewString()
	updated, err := tx.Exec(ctx,
		`UPDATE reference_materials
		 SET status='deleting', content_cleanup_token=$3, content_cleanup_started_at=NOW()
		 WHERE id=$1 AND status=$2 AND content_cleanup_token IS NULL`, id, previousStatus, cleanupToken)
	if err != nil {
		return "", nil, "", err
	}
	if updated.RowsAffected() == 0 {
		return "", nil, "", ErrReferenceBusy
	}
	if previousStatus == "completed" && projectID != "" {
		if err := invalidateProjectNarrativeReviews(ctx, tx, projectID); err != nil {
			return "", nil, "", fmt.Errorf("invalidate reviews before reference deletion: %w", err)
		}
		if _, err := queueProjectRAGRebuildAfterMutation(ctx, tx, projectID); err != nil {
			return "", nil, "", fmt.Errorf("queue RAG rebuild before reference deletion: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return "", nil, "", err
	}
	return projectID, taskIDs, previousStatus, nil
}

func (s *ReferenceService) RestoreAfterFailedDeletion(ctx context.Context, id, previousStatus string) error {
	if previousStatus == "" || previousStatus == "deleting" {
		previousStatus = "failed"
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	// Legacy imports can predate project ownership. They still need a
	// resumable deletion path, but cannot own project review or RAG state.
	var projectID string
	if err := tx.QueryRow(ctx,
		`SELECT COALESCE(project_id::text, '') FROM reference_materials WHERE id=$1`, id,
	).Scan(&projectID); err != nil {
		return err
	}
	if projectID != "" {
		projectID, err = lockReferenceProjectByReference(ctx, tx, id)
		if err != nil {
			return err
		}
	}
	updated, err := tx.Exec(ctx,
		`UPDATE reference_materials
		 SET status=$2, content_cleanup_token=NULL, content_cleanup_started_at=NULL
		 WHERE id=$1 AND status='deleting'`, id, previousStatus)
	if err != nil {
		return err
	}
	if updated.RowsAffected() == 0 {
		return fmt.Errorf("reference deletion claim no longer exists")
	}
	if previousStatus == "completed" && projectID != "" {
		if err := invalidateProjectNarrativeReviews(ctx, tx, projectID); err != nil {
			return fmt.Errorf("invalidate reviews after reference deletion restore: %w", err)
		}
		if _, err := queueProjectRAGRebuildAfterMutation(ctx, tx, projectID); err != nil {
			return fmt.Errorf("queue RAG rebuild after reference deletion restore: %w", err)
		}
	}
	return tx.Commit(ctx)
}

func (s *ReferenceService) Delete(ctx context.Context, id string) error {
	var projectID, filePath, previousFilePath, status string
	var contentCleanupToken *string
	var inUse, hasActiveTasks bool
	if err := s.db.QueryRow(ctx,
		`SELECT COALESCE(rm.project_id::text, ''), COALESCE(rm.file_path, ''),
		        COALESCE(rm.import_previous_file_path, ''), rm.status,
		        rm.content_cleanup_token,
		        EXISTS(SELECT 1 FROM projects WHERE continuation_ref_id=rm.id),
		        EXISTS(
		          SELECT 1 FROM task_queue tq
		          WHERE tq.status IN ('pending','running','paused') AND (
		            tq.id=rm.fetch_task_id OR tq.id=rm.analysis_task_id OR tq.id IN (
		              SELECT task_id FROM reference_analysis_jobs WHERE ref_id=rm.id AND task_id IS NOT NULL
		            )
		          )
		        )
		 FROM reference_materials rm WHERE rm.id=$1`, id).Scan(
		&projectID, &filePath, &previousFilePath, &status,
		&contentCleanupToken, &inUse, &hasActiveTasks); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return nil
		}
		return err
	}
	if inUse {
		return ErrReferenceInUse
	}
	if hasActiveTasks {
		return ErrReferenceBusy
	}
	if status != "deleting" {
		return fmt.Errorf("reference must be claimed before deletion")
	}
	lease := referenceContentCleanupLease{
		ProjectID:      projectID,
		ReferenceID:    id,
		ExpectedStatus: "deleting",
	}
	if contentCleanupToken != nil {
		lease.ContentCleanupToken = *contentCleanupToken
	}
	if err := s.clearReferenceContentInBatches(ctx, lease); err != nil {
		return fmt.Errorf("%w: clear reference content before deletion: %w", ErrReferenceDeletionPending, err)
	}
	if err := s.invalidateProjectReviewEvidenceInBatches(ctx, projectID, lease); err != nil {
		return fmt.Errorf("%w: clear project review evidence before deletion: %w", ErrReferenceDeletionPending, err)
	}
	filePaths := []string{filePath, previousFilePath}
	if err := s.finalizeReferenceDeletion(ctx, lease, filePaths); err != nil {
		return fmt.Errorf("%w: finalize reference deletion: %w", ErrReferenceDeletionPending, err)
	}
	for _, filePath := range filePaths {
		if filePath == "" {
			continue
		}
		if err := removeManagedUploadFile(filePath); err != nil {
			if s.logger != nil {
				s.logger.Warn("failed to remove reference upload file", zap.String("path", filePath), zap.Error(err))
			}
		}
	}
	return nil
}

// CreateFromURL downloads the content at rawURL, saves it to the upload directory, and
// creates a reference_materials record. It enforces SSRF-safe URL validation.
func (s *ReferenceService) CreateFromURL(ctx context.Context, projectID, rawURL, title, author, genre string) (*models.ReferenceMaterial, error) {
	if err := validateOutboundPublicURL(ctx, rawURL, "reference URL"); err != nil {
		return nil, err
	}
	parsedURL, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("parse reference URL: %w", err)
	}
	if strings.TrimSpace(title) == "" {
		candidate := strings.TrimSuffix(filepath.Base(parsedURL.Path), filepath.Ext(parsedURL.Path))
		if decoded, decodeErr := url.PathUnescape(candidate); decodeErr == nil {
			candidate = decoded
		}
		candidate = strings.TrimSpace(candidate)
		if candidate == "" || candidate == "." || candidate == "/" {
			candidate = parsedURL.Hostname()
		}
		title = candidate
	}
	title, author, genre, rawURL, err = normalizeReferenceMaterialMetadata(title, author, genre, rawURL)
	if err != nil {
		return nil, err
	}

	const maxBytes = 20 * 1024 * 1024 // 20 MB
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("User-Agent", "NovelBuilder/1.0")

	resp, err := s.referenceURLHTTPClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch URL: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("remote server returned HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > maxBytes {
		return nil, fmt.Errorf("remote content exceeds 20 MB limit")
	}

	// Enforce content-type: must be text-based
	ct := resp.Header.Get("Content-Type")
	if ct != "" && !isTextContentType(ct) {
		return nil, fmt.Errorf("unsupported content type %q; only text types are allowed", ct)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(maxBytes)+1))
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}
	if len(body) > maxBytes {
		return nil, fmt.Errorf("remote content exceeds 20 MB limit")
	}
	if !utf8.Valid(body) || bytesContainNUL(body) {
		return nil, fmt.Errorf("remote content is not valid UTF-8 text")
	}

	uploadDir, err := EnsureUploadDirectory()
	if err != nil {
		return nil, fmt.Errorf("create upload dir: %w", err)
	}

	ext := ".txt"
	if parsedURL != nil {
		candidate := strings.ToLower(filepath.Ext(parsedURL.Path))
		switch candidate {
		case ".txt", ".md", ".html", ".htm":
			ext = candidate
		}
	}

	fileName := uuid.New().String() + ext
	filePath := filepath.Join(uploadDir, fileName)
	if err := os.WriteFile(filePath, body, 0o644); err != nil {
		return nil, fmt.Errorf("save file: %w", err)
	}

	ref, err := s.Create(ctx, projectID, title, author, genre, filePath, rawURL)
	if err != nil {
		_ = os.Remove(filePath)
		return nil, err
	}
	return ref, nil
}

func bytesContainNUL(value []byte) bool {
	for _, b := range value {
		if b == 0 {
			return true
		}
	}
	return false
}

func (s *ReferenceService) UpdateMigrationConfig(ctx context.Context, id string, config json.RawMessage) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	projectID, err := lockReferenceProjectByReference(ctx, tx, id)
	if errors.Is(err, database.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	updated, err := tx.Exec(ctx,
		`UPDATE reference_materials SET migration_config = $1
		 WHERE id = $2 AND status NOT IN ('deleting','importing','import_failed')`,
		config, id)
	if err != nil {
		return err
	}
	if updated.RowsAffected() == 0 {
		return ErrReferenceBusy
	}
	if err := invalidateProjectNarrativeReviews(ctx, tx, projectID); err != nil {
		return fmt.Errorf("invalidate reviews after reference migration update: %w", err)
	}
	return tx.Commit(ctx)
}

func (s *ReferenceService) UpdateAnalysis(ctx context.Context, id, projectID string, style, narrative, atmosphere json.RawMessage) error {
	for name, value := range map[string]json.RawMessage{
		"style_layer": style, "narrative_layer": narrative, "atmosphere_layer": atmosphere,
	} {
		if len(value) == 0 || !json.Valid(value) {
			return fmt.Errorf("%s must be valid JSON", name)
		}
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin reference analysis update: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockReferenceAnalysisLease(ctx, tx, id); err != nil {
		return err
	}
	lockedProjectID, err := lockReferenceProjectByReference(ctx, tx, id)
	if err != nil {
		return err
	}
	if lockedProjectID != projectID {
		return database.ErrNoRows
	}
	tag, err := tx.Exec(ctx,
		`UPDATE reference_materials SET style_layer = $1, narrative_layer = $2, atmosphere_layer = $3
		 WHERE id = $4 AND project_id = $5 AND status='analyzing'`,
		style, narrative, atmosphere, id, projectID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return database.ErrNoRows
	}
	return tx.Commit(ctx)
}

// RebuildProject re-ingests all completed project sources into a private index
// revision. Readers stay on the previous revision until activation commits.
// Reference chapters are streamed and sampled with bounded memory; no database
// transaction spans embedding or sidecar I/O.
func (s *ReferenceService) RebuildProject(ctx context.Context, projectID string) (rebuilt int, retErr error) {
	if s.rag == nil {
		return 0, fmt.Errorf("RAG service not configured")
	}
	if err := checkOperationTaskLease(ctx, s.db, projectID); err != nil {
		return 0, err
	}

	var sourceRevision int64
	if err := s.db.QueryRow(ctx,
		`SELECT rag_source_revision FROM projects WHERE id=$1`, projectID,
	).Scan(&sourceRevision); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return 0, ErrProjectNotFound
		}
		return 0, fmt.Errorf("load RAG source revision: %w", err)
	}

	var projectChapterCount int
	if err := s.db.QueryRow(ctx,
		`SELECT COUNT(*) FROM chapters WHERE project_id = $1`, projectID,
	).Scan(&projectChapterCount); err != nil {
		return 0, fmt.Errorf("count project chapters for RAG rebuild: %w", err)
	}
	const minSamples = 20
	targetSamples := projectChapterCount
	if targetSamples < minSamples {
		targetSamples = minSamples
	}

	type sampleCache struct {
		Style   []string `json:"style"`
		Sensory []string `json:"sensory"`
	}

	rebuildRevision := "rebuild:" + uuid.New().String()
	writer := newRAGRebuildWriter(ctx, s.db, s.rag, projectID, rebuildRevision)
	promotionAttempted := false
	defer func() {
		if retErr == nil || !writer.attempted || promotionAttempted {
			return
		}
		cleanupErr := s.discardStagedRAGRevision(context.Background(), projectID, rebuildRevision)
		if cleanupErr != nil {
			retErr = errors.Join(retErr, cleanupErr)
		}
	}()

	// Only the current reference's bounded reservoir is retained at any moment.
	// Each keyset page is closed before writer.Add can flush an embedding batch.
	freshReferenceIDs := make(map[string]struct{})
	currentRefID := ""
	currentRefRevision := ""
	var reservoir *referenceSentenceReservoir
	flushReference := func() error {
		if reservoir == nil || currentRefID == "" || len(reservoir.samples) == 0 {
			return nil
		}
		metadata := map[string]interface{}{"ref_id": currentRefID}
		if currentRefRevision != "" {
			metadata["source_revision"] = currentRefRevision
		}
		for _, sample := range reservoir.samples {
			if err := writer.Add(BatchEmbedItem{
				Collection: "style_samples",
				Content:    sample,
				SourceType: "reference",
				SourceID:   currentRefID,
				Metadata:   metadata,
			}); err != nil {
				return fmt.Errorf("stage reference style samples: %w", err)
			}
		}
		freshReferenceIDs[currentRefID] = struct{}{}
		rebuilt++
		return nil
	}
	afterRefID, afterChapterID := "", ""
	afterChapterNo := -1
	for {
		page, err := s.loadRAGReferenceChapterPage(ctx, projectID, afterRefID, afterChapterNo, afterChapterID)
		if err != nil {
			return rebuilt, err
		}
		if len(page) == 0 {
			break
		}
		for _, record := range page {
			if record.RefID != currentRefID {
				if err := flushReference(); err != nil {
					return rebuilt, err
				}
				currentRefID = record.RefID
				currentRefRevision = strings.TrimSpace(record.ContentRevision)
				if !validReferenceContentRevision(currentRefRevision) {
					return rebuilt, fmt.Errorf("reference %s has no valid content revision", currentRefID)
				}
				reservoir = newReferenceSentenceReservoir(record.RefID, targetSamples)
			} else if strings.TrimSpace(record.ContentRevision) != currentRefRevision {
				return rebuilt, fmt.Errorf("%w: reference %s changed while its chapters were read", ErrRAGSourceChanged, currentRefID)
			}
			if referenceChapterEligibleForStyle(record.Title, record.Content) {
				reservoir.AddAll(sampleSentences(record.Content, targetSamples))
			}
		}
		last := page[len(page)-1]
		afterRefID, afterChapterNo, afterChapterID = last.RefID, last.ChapterNo, last.ChapterID
	}
	if err := flushReference(); err != nil {
		return rebuilt, err
	}

	// Preserve analysis-selected samples even when the same reference has source
	// chapters. The chapter reservoir provides broad stylistic coverage, while
	// the cached samples carry the analysis pass's deliberately selected style
	// and sensory evidence. Dropping the latter during a rebuild quietly weakens
	// prompts after any unrelated source mutation.
	for afterRefID := ""; ; {
		page, err := s.loadRAGReferenceSamplePage(ctx, projectID, afterRefID)
		if err != nil {
			return rebuilt, err
		}
		if len(page) == 0 {
			break
		}
		if err := checkOperationTaskLease(ctx, s.db, projectID); err != nil {
			return rebuilt, err
		}
		for _, record := range page {
			if len(record.Samples) <= 2 {
				continue
			}
			var cache sampleCache
			if err := json.Unmarshal(record.Samples, &cache); err != nil {
				return rebuilt, fmt.Errorf("decode cached samples for reference %s: %w", record.RefID, err)
			}
			revision := strings.TrimSpace(record.ContentRevision)
			if !validReferenceContentRevision(revision) {
				return rebuilt, fmt.Errorf("reference %s has no valid content revision", record.RefID)
			}
			metadata := map[string]interface{}{
				"ref_id": record.RefID, "source_revision": revision,
			}
			added := false
			for _, sample := range cache.Style {
				if err := writer.Add(BatchEmbedItem{
					Collection: "style_samples", Content: sample,
					SourceType: "reference", SourceID: record.RefID,
					Metadata: metadata,
				}); err != nil {
					return rebuilt, fmt.Errorf("stage cached reference style samples: %w", err)
				}
				added = true
			}
			for _, sample := range cache.Sensory {
				if err := writer.Add(BatchEmbedItem{
					Collection: "sensory_samples", Content: sample,
					SourceType: "reference", SourceID: record.RefID,
					Metadata: metadata,
				}); err != nil {
					return rebuilt, fmt.Errorf("stage cached reference sensory samples: %w", err)
				}
				added = true
			}
			if _, fresh := freshReferenceIDs[record.RefID]; added && !fresh {
				rebuilt++
			}
		}
		afterRefID = page[len(page)-1].RefID
	}

	// World knowledge, character profiles, and chapter summaries use the same
	// close-page-then-embed rule as reference chapters.
	for afterID := ""; ; {
		page, err := s.loadRAGWorldBiblePage(ctx, projectID, afterID)
		if err != nil {
			return rebuilt, err
		}
		if len(page) == 0 {
			break
		}
		for _, record := range page {
			for _, chunk := range splitParagraphs(record.Content, 300) {
				if err := writer.Add(BatchEmbedItem{
					Collection: "world_knowledge", Content: chunk,
					SourceType: "world_bible", SourceID: record.ID,
					Metadata: map[string]interface{}{"project_id": projectID},
				}); err != nil {
					return rebuilt, fmt.Errorf("stage world bible vectors: %w", err)
				}
			}
		}
		afterID = page[len(page)-1].ID
	}

	for afterID := ""; ; {
		page, err := s.loadRAGCharacterPage(ctx, projectID, afterID)
		if err != nil {
			return rebuilt, err
		}
		if len(page) == 0 {
			break
		}
		for _, record := range page {
			text := record.Name
			if record.Profile != "" && record.Profile != "null" {
				text += "\n" + record.Profile
			}
			if len([]rune(text)) < 10 {
				continue
			}
			for _, chunk := range splitParagraphs(text, 300) {
				if err := writer.Add(BatchEmbedItem{
					Collection: "character_voices", Content: chunk,
					SourceType: "character", SourceID: record.ID,
					Metadata: map[string]interface{}{"project_id": projectID, "name": record.Name},
				}); err != nil {
					return rebuilt, fmt.Errorf("stage character vectors: %w", err)
				}
			}
		}
		afterID = page[len(page)-1].ID
	}

	for afterChapterNum, afterID := 0, ""; ; {
		page, err := s.loadRAGChapterSummaryPage(ctx, projectID, afterChapterNum, afterID)
		if err != nil {
			return rebuilt, err
		}
		if len(page) == 0 {
			break
		}
		for _, record := range page {
			if len([]rune(record.Summary)) < 10 {
				continue
			}
			if err := writer.Add(BatchEmbedItem{
				Collection: "chapter_summaries", Content: record.Summary,
				SourceType: "chapter", SourceID: record.ID,
				Metadata: map[string]interface{}{
					"project_id":      projectID,
					"chapter_num":     record.ChapterNum,
					"source_revision": fmt.Sprintf("v:%d", record.Version),
				},
			}); err != nil {
				return rebuilt, fmt.Errorf("stage chapter summary vectors: %w", err)
			}
		}
		last := page[len(page)-1]
		afterChapterNum, afterID = last.ChapterNum, last.ID
	}

	if !writer.queued {
		if err := checkOperationTaskLease(ctx, s.db, projectID); err != nil {
			return rebuilt, err
		}
		if err := s.activateRAGIndexRevision(ctx, projectID, rebuildRevision, sourceRevision); err != nil {
			return rebuilt, err
		}
		promotionAttempted = true
		if err := s.rag.DeleteForProjectKeepingIndexRevision(ctx, projectID, rebuildRevision); err != nil {
			return rebuilt, fmt.Errorf("clear inactive project vectors: %w", err)
		}
		return rebuilt, nil
	}
	if err := writer.Flush(); err != nil {
		return rebuilt, fmt.Errorf("flush final RAG rebuild batch: %w", err)
	}
	if err := checkOperationTaskLease(ctx, s.db, projectID); err != nil {
		return rebuilt, err
	}
	if err := s.activateRAGIndexRevision(ctx, projectID, rebuildRevision, sourceRevision); err != nil {
		return rebuilt, err
	}
	promotionAttempted = true
	if err := s.rag.DeleteForProjectKeepingIndexRevision(ctx, projectID, rebuildRevision); err != nil {
		return rebuilt, fmt.Errorf("remove stale project vectors: %w", err)
	}
	return rebuilt, nil
}

func (s *ReferenceService) activateRAGIndexRevision(ctx context.Context, projectID, revision string, sourceRevision int64) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin RAG index activation: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockOperationTaskLease(ctx, tx, projectID); err != nil {
		return err
	}
	updated, err := tx.Exec(ctx,
		`UPDATE projects
		 SET rag_index_revision=$2,updated_at=NOW()
		 WHERE id=$1 AND rag_source_revision=$3`, projectID, revision, sourceRevision)
	if err != nil {
		return fmt.Errorf("activate RAG index revision: %w", err)
	}
	if updated.RowsAffected() != 1 {
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM projects WHERE id=$1)`, projectID).Scan(&exists); err != nil {
			return fmt.Errorf("check RAG activation project: %w", err)
		}
		if !exists {
			return ErrProjectNotFound
		}
		return fmt.Errorf("%w: expected source revision %d", ErrRAGSourceChanged, sourceRevision)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit RAG index activation: %w", err)
	}
	return nil
}

func (s *ReferenceService) discardStagedRAGRevision(ctx context.Context, projectID, revision string) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	if err := s.rag.DeleteForProjectIndexRevision(cleanupCtx, projectID, revision); err != nil {
		return fmt.Errorf("discard partial staged RAG index: %w", err)
	}
	return nil
}
