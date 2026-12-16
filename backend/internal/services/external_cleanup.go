package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
)

const externalDataCleanupTaskType = "external_data_cleanup"

const externalCleanupManagedFileBatchSize = 128

type externalDataCleanupPayload struct {
	ProjectID            string            `json:"project_id"`
	SourceID             string            `json:"source_id,omitempty"`
	SourceIDs            []string          `json:"source_ids,omitempty"`
	KeepSourceRevision   map[string]string `json:"keep_source_revisions,omitempty"`
	DeleteSourceRevision map[string]string `json:"delete_source_revisions,omitempty"`
	DeleteGraph          bool              `json:"delete_graph,omitempty"`
	DeleteVector         bool              `json:"delete_vector,omitempty"`
	DeleteMemory         bool              `json:"delete_memory,omitempty"`
	ManagedFiles         []string          `json:"managed_files,omitempty"`
}

func queueExternalDataCleanup(
	ctx context.Context,
	tx *database.Tx,
	payload externalDataCleanupPayload,
) (string, error) {
	var err error
	payload, err = normalizeExternalDataCleanupPayload(payload, "queue external cleanup")
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("queue external cleanup: encode payload: %w", err)
	}
	if err := validateTaskPayloadForPersistence(raw); err != nil {
		return "", err
	}
	taskID := uuid.New().String()
	now := time.Now()
	var taskProjectID interface{}
	if len(payload.SourceIDs) > 0 {
		// Source cleanup belongs to a live project and must serialize with its
		// generation/rebuild tasks. Full-project cleanup survives project deletion
		// by deliberately keeping a NULL queue project_id.
		taskProjectID = payload.ProjectID
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO task_queue
		    (id, project_id, task_type, payload, status, priority, attempts, max_attempts,
		     scheduled_at, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, 'pending', 20, 0, 20, $5, $5, $5)`,
		taskID, taskProjectID, externalDataCleanupTaskType, raw, now,
	); err != nil {
		return "", fmt.Errorf("queue external cleanup: %w", err)
	}
	return taskID, nil
}

func normalizeExternalDataCleanupPayload(
	payload externalDataCleanupPayload,
	prefix string,
) (externalDataCleanupPayload, error) {
	payload.ProjectID = strings.TrimSpace(payload.ProjectID)
	payload.SourceID = strings.TrimSpace(payload.SourceID)
	if payload.SourceID != "" {
		payload.SourceIDs = append(payload.SourceIDs, payload.SourceID)
	}
	uniqueSourceIDs := make([]string, 0, len(payload.SourceIDs))
	seenSourceIDs := make(map[string]struct{}, len(payload.SourceIDs))
	for _, sourceID := range payload.SourceIDs {
		sourceID = strings.TrimSpace(sourceID)
		if sourceID == "" {
			continue
		}
		if _, err := uuid.Parse(sourceID); err != nil {
			return externalDataCleanupPayload{}, fmt.Errorf("%s: invalid source_id", prefix)
		}
		if _, seen := seenSourceIDs[sourceID]; !seen {
			seenSourceIDs[sourceID] = struct{}{}
			uniqueSourceIDs = append(uniqueSourceIDs, sourceID)
		}
	}
	payload.SourceIDs = uniqueSourceIDs
	payload.SourceID = ""
	requiresProject := len(payload.SourceIDs) > 0 || payload.DeleteGraph || payload.DeleteVector || payload.DeleteMemory
	if payload.ProjectID != "" {
		if _, err := uuid.Parse(payload.ProjectID); err != nil {
			return externalDataCleanupPayload{}, fmt.Errorf("%s: invalid project_id", prefix)
		}
	} else if requiresProject {
		return externalDataCleanupPayload{}, fmt.Errorf("%s: project_id is required", prefix)
	}
	if len(payload.SourceIDs) > 0 && (payload.DeleteGraph || payload.DeleteMemory || len(payload.ManagedFiles) > 0) {
		return externalDataCleanupPayload{}, fmt.Errorf(
			"%s: source cleanup cannot delete project memory, graph, or managed files", prefix,
		)
	}
	keepRevisions, err := normalizeExternalCleanupRevisions(
		payload.KeepSourceRevision, seenSourceIDs, "keep_source_revisions",
	)
	if err != nil {
		return externalDataCleanupPayload{}, fmt.Errorf("%s: %w", prefix, err)
	}
	payload.KeepSourceRevision = keepRevisions
	deleteRevisions, err := normalizeExternalCleanupRevisions(
		payload.DeleteSourceRevision, seenSourceIDs, "delete_source_revisions",
	)
	if err != nil {
		return externalDataCleanupPayload{}, fmt.Errorf("%s: %w", prefix, err)
	}
	payload.DeleteSourceRevision = deleteRevisions
	for sourceID := range payload.DeleteSourceRevision {
		if _, overlaps := payload.KeepSourceRevision[sourceID]; overlaps {
			return externalDataCleanupPayload{}, fmt.Errorf(
				"%s: source %s cannot be both kept and deleted", prefix, sourceID,
			)
		}
	}
	managedFiles, err := normalizeManagedCleanupFiles(payload.ManagedFiles, externalCleanupManagedFileBatchSize)
	if err != nil {
		return externalDataCleanupPayload{}, fmt.Errorf("%s: %w", prefix, err)
	}
	payload.ManagedFiles = managedFiles
	if !payload.DeleteGraph && !payload.DeleteVector && !payload.DeleteMemory && len(payload.ManagedFiles) == 0 {
		return externalDataCleanupPayload{}, fmt.Errorf("%s: no cleanup target selected", prefix)
	}
	return payload, nil
}

func normalizeManagedCleanupFiles(filePaths []string, maxFiles int) ([]string, error) {
	if maxFiles > 0 && len(filePaths) > maxFiles {
		return nil, fmt.Errorf("managed file cleanup batch contains more than %d files", maxFiles)
	}
	seen := make(map[string]struct{}, len(filePaths))
	managed := make([]string, 0, len(filePaths))
	for _, filePath := range filePaths {
		if strings.TrimSpace(filePath) == "" {
			continue
		}
		target, err := ManagedUploadPath(filePath)
		if err != nil {
			return nil, fmt.Errorf("invalid managed file path: %w", err)
		}
		if _, ok := seen[target]; ok {
			continue
		}
		seen[target] = struct{}{}
		managed = append(managed, target)
	}
	return managed, nil
}

// queueManagedUploadCleanup writes project-independent file cleanup tasks. They
// deliberately use a NULL task project_id so project deletion cannot cascade
// them away before the worker removes the files.
func queueManagedUploadCleanup(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
	filePaths []string,
) error {
	managed, err := normalizeManagedCleanupFiles(filePaths, 0)
	if err != nil {
		return fmt.Errorf("queue managed upload cleanup: %w", err)
	}
	for start := 0; start < len(managed); start += externalCleanupManagedFileBatchSize {
		end := start + externalCleanupManagedFileBatchSize
		if end > len(managed) {
			end = len(managed)
		}
		if _, err := queueExternalDataCleanup(ctx, tx, externalDataCleanupPayload{
			ProjectID: projectID, ManagedFiles: managed[start:end],
		}); err != nil {
			return err
		}
	}
	return nil
}

func queueManagedUploadCleanupDurably(
	ctx context.Context,
	db *database.DB,
	projectID string,
	filePaths []string,
) error {
	if len(filePaths) == 0 {
		return nil
	}
	if db == nil {
		return fmt.Errorf("queue managed upload cleanup: database is unavailable")
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("queue managed upload cleanup transaction: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := queueManagedUploadCleanup(ctx, tx, projectID, filePaths); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit managed upload cleanup tasks: %w", err)
	}
	return nil
}

// queueExternalDataCleanupDurably creates a short database transaction for a
// cleanup outbox row. Callers use it after their business transaction commits;
// the worker still performs all external I/O outside a database transaction.
func queueExternalDataCleanupDurably(ctx context.Context, db *database.DB, payload externalDataCleanupPayload) error {
	if db == nil {
		return fmt.Errorf("queue external cleanup: database is unavailable")
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("queue external cleanup transaction: %w", err)
	}
	defer tx.Rollback(ctx)
	if _, err := queueExternalDataCleanup(ctx, tx, payload); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit external cleanup task: %w", err)
	}
	return nil
}

// NewExternalDataCleanupHandler builds the worker handler for durable cleanup
// tasks. The handler runs outside the database transaction and is retryable.
func NewExternalDataCleanupHandler(db *database.DB, rag *RAGService, sidecar *SidecarService) TaskHandler {
	return func(ctx context.Context, task models.TaskQueueItem) error {
		var payload externalDataCleanupPayload
		if err := json.Unmarshal(task.Payload, &payload); err != nil {
			return fmt.Errorf("external_data_cleanup: parse payload: %w", err)
		}
		var err error
		payload, err = normalizeExternalDataCleanupPayload(payload, "external_data_cleanup")
		if err != nil {
			return err
		}
		if task.ProjectID != nil && *task.ProjectID != payload.ProjectID {
			return fmt.Errorf("external_data_cleanup: task project does not match payload project")
		}
		leaseProjectID := ""
		if task.ProjectID != nil {
			leaseProjectID = *task.ProjectID
		}
		if err := checkOperationTaskLease(ctx, db, leaseProjectID); err != nil {
			return err
		}
		dynamicSourceIDs := make([]string, 0, len(payload.SourceIDs))
		if len(payload.SourceIDs) > 0 {
			if task.ProjectID == nil || *task.ProjectID == "" {
				return fmt.Errorf("external_data_cleanup: source cleanup requires task project_id")
			}
			for _, sourceID := range payload.SourceIDs {
				if _, exactDelete := payload.DeleteSourceRevision[sourceID]; !exactDelete {
					dynamicSourceIDs = append(dynamicSourceIDs, sourceID)
				}
			}
			currentRevisions, err := currentExternalSourceRevisions(
				ctx, db, payload.ProjectID, dynamicSourceIDs,
			)
			if err != nil {
				return fmt.Errorf("external_data_cleanup: resolve current revisions: %w", err)
			}
			payload.KeepSourceRevision = currentRevisions
		}

		var cleanupErrors []error
		checkLease := func(target string) bool {
			if err := checkOperationTaskLease(ctx, db, leaseProjectID); err != nil {
				cleanupErrors = append(cleanupErrors, fmt.Errorf("%s: %w", target, err))
				return false
			}
			return true
		}
		if payload.DeleteGraph && checkLease("delete project graph") {
			if sidecar == nil {
				cleanupErrors = append(cleanupErrors, fmt.Errorf("delete project graph: graph service is unavailable"))
			} else if err := sidecar.DeleteProjectGraph(ctx, payload.ProjectID); err != nil {
				cleanupErrors = append(cleanupErrors, fmt.Errorf("delete project graph: %w", err))
			}
		}
		if payload.DeleteVector && checkLease("delete project vectors") {
			if rag == nil {
				cleanupErrors = append(cleanupErrors, fmt.Errorf("delete project vectors: vector service is unavailable"))
			} else if len(payload.SourceIDs) > 0 {
				if err := rag.DeleteBySourceIDsWithRevisionPolicy(
					ctx, payload.ProjectID, payload.SourceIDs,
					payload.KeepSourceRevision, payload.DeleteSourceRevision,
				); err != nil {
					cleanupErrors = append(cleanupErrors, fmt.Errorf("delete source vectors: %w", err))
				} else if len(dynamicSourceIDs) > 0 {
					after, err := currentExternalSourceRevisions(ctx, db, payload.ProjectID, dynamicSourceIDs)
					if err != nil {
						cleanupErrors = append(cleanupErrors, fmt.Errorf("recheck source revisions: %w", err))
					} else if !equalExternalSourceRevisions(payload.KeepSourceRevision, after) {
						if err := queueProjectRAGRebuildDurably(ctx, db, payload.ProjectID); err != nil {
							cleanupErrors = append(cleanupErrors, fmt.Errorf("queue revision-race repair: %w", err))
						}
					}
				}
			} else if err := rag.DeleteForProject(ctx, payload.ProjectID); err != nil {
				cleanupErrors = append(cleanupErrors, fmt.Errorf("delete project vectors: %w", err))
			}
		}
		if payload.DeleteMemory && checkLease("delete project memory") {
			if sidecar == nil {
				cleanupErrors = append(cleanupErrors, fmt.Errorf("delete project memory: memory service is unavailable"))
			} else if err := sidecar.DeleteProjectMemory(ctx, payload.ProjectID); err != nil {
				cleanupErrors = append(cleanupErrors, fmt.Errorf("delete project memory: %w", err))
			}
		}
		if len(payload.ManagedFiles) > 0 && checkLease("delete managed upload files") {
			for _, filePath := range payload.ManagedFiles {
				if err := removeManagedUploadFile(filePath); err != nil {
					cleanupErrors = append(cleanupErrors, fmt.Errorf("delete managed upload file: %w", err))
				}
			}
		}
		if err := errors.Join(cleanupErrors...); err != nil {
			return fmt.Errorf("external_data_cleanup: %w", err)
		}
		return nil
	}
}

func normalizeExternalCleanupRevisions(
	input map[string]string,
	selected map[string]struct{},
	field string,
) (map[string]string, error) {
	normalized := make(map[string]string, len(input))
	for sourceID, revision := range input {
		sourceID = strings.TrimSpace(sourceID)
		revision = strings.TrimSpace(revision)
		if _, err := uuid.Parse(sourceID); err != nil || revision == "" || len(revision) > 128 {
			return nil, fmt.Errorf("invalid %s", field)
		}
		if _, included := selected[sourceID]; !included {
			return nil, fmt.Errorf("%s contains an unselected source", field)
		}
		normalized[sourceID] = revision
	}
	return normalized, nil
}

func equalExternalSourceRevisions(left, right map[string]string) bool {
	if len(left) != len(right) {
		return false
	}
	for sourceID, revision := range left {
		if right[sourceID] != revision {
			return false
		}
	}
	return true
}

// currentExternalSourceRevisions resolves every selected source in two bounded
// queries. It intentionally ignores the revision captured when the task was
// queued: a newer edit may have committed while cleanup was waiting.
func currentExternalSourceRevisions(
	ctx context.Context,
	db *database.DB,
	projectID string,
	sourceIDs []string,
) (map[string]string, error) {
	current := make(map[string]string)
	if db == nil || len(sourceIDs) == 0 {
		return current, nil
	}
	chapterRows, err := db.Query(ctx,
		`SELECT id::text, project_id::text, version FROM chapters WHERE id=ANY($1::uuid[])`, sourceIDs)
	if err != nil {
		return nil, err
	}
	for chapterRows.Next() {
		var sourceID, sourceProjectID string
		var version int
		if err := chapterRows.Scan(&sourceID, &sourceProjectID, &version); err != nil {
			chapterRows.Close()
			return nil, err
		}
		if sourceProjectID != projectID {
			chapterRows.Close()
			return nil, fmt.Errorf("source %s belongs to another project", sourceID)
		}
		current[sourceID] = fmt.Sprintf("v:%d", version)
	}
	if err := chapterRows.Err(); err != nil {
		chapterRows.Close()
		return nil, err
	}
	chapterRows.Close()

	referenceRows, err := db.Query(ctx,
		`SELECT id::text, project_id::text, content_revision
		 FROM reference_materials WHERE id=ANY($1::uuid[])`, sourceIDs)
	if err != nil {
		return nil, err
	}
	for referenceRows.Next() {
		var sourceID, sourceProjectID string
		var revision string
		if err := referenceRows.Scan(&sourceID, &sourceProjectID, &revision); err != nil {
			referenceRows.Close()
			return nil, err
		}
		if sourceProjectID != projectID {
			referenceRows.Close()
			return nil, fmt.Errorf("source %s belongs to another project", sourceID)
		}
		if validReferenceContentRevision(revision) {
			current[sourceID] = strings.TrimSpace(revision)
		}
	}
	if err := referenceRows.Err(); err != nil {
		referenceRows.Close()
		return nil, err
	}
	referenceRows.Close()
	return current, nil
}
