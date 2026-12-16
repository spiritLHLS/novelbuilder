package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
)

// ReferenceContentMutationCleanupTaskType is persisted only when an otherwise
// synchronous reference-content reset must be recovered after a write failure
// or process restart. It is intentionally not a canonical reader task.
const ReferenceContentMutationCleanupTaskType = "reference_content_cleanup"

const referenceContentMutationCleanupMaxAttempts = 10

// Startup recovery can encounter many interrupted imports after an outage.
// Keep its locks, task inspection, and inserts bounded instead of reopening one
// transaction per reference material.
const referenceContentMutationRecoveryBatchSize = 64

type referenceContentMutationCleanupPayload struct {
	RefID      string `json:"ref_id"`
	ResetToken string `json:"reset_token"`
}

func assertReferenceContentMutableTx(ctx context.Context, tx *database.Tx, refID string) error {
	var status string
	var activeTask, activeAnalysis, activeReset, activeImport bool
	err := tx.QueryRow(ctx,
		`SELECT reference.status,
		 EXISTS(
		   SELECT 1 FROM task_queue task
		   WHERE task.status IN ('pending','running','paused') AND (
		     task.id=reference.fetch_task_id OR task.id=reference.analysis_task_id OR
		     task.id IN (
		       SELECT task_id FROM reference_analysis_jobs
		       WHERE ref_id=reference.id AND task_id IS NOT NULL
		     )
		   )
		 ),
		 EXISTS(
		   SELECT 1 FROM reference_analysis_jobs job
		   WHERE job.ref_id=reference.id AND job.status IN ('pending','running','paused')
		 ),
		 reference.content_cleanup_token IS NOT NULL OR (
		   reference.analysis_reset_token IS NOT NULL
		   AND reference.analysis_reset_started_at >= $2
		 ),
		 EXISTS(
		   SELECT 1 FROM reference_analysis_jobs job
			   WHERE job.ref_id=reference.id AND (
			     job.import_status='failed' OR
			     (job.import_status='processing' AND job.updated_at >= $3)
			   )
		 )
		 FROM reference_materials reference
		 WHERE reference.id=$1 FOR UPDATE`,
		refID, time.Now().UTC().Add(-analysisResetLease), time.Now().UTC().Add(-analysisImportLease),
	).Scan(&status, &activeTask, &activeAnalysis, &activeReset, &activeImport)
	if errors.Is(err, database.ErrNoRows) {
		return database.ErrNoRows
	}
	if err != nil {
		return fmt.Errorf("load reference content mutation state: %w", err)
	}
	if status == "deleting" || status == "importing" || status == "import_failed" || activeTask || activeAnalysis || activeReset || activeImport {
		return ErrReferenceBusy
	}
	return nil
}

// referenceContentMutationLeaseActiveTx deliberately does not expire the
// content-cleanup lease. The old derived canon can remain physically present
// while batched cleanup resumes, so allowing a generation task after a clock
// timeout would reintroduce stale world data into a new chapter.
func referenceContentMutationLeaseActiveTx(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
) (bool, error) {
	if strings.TrimSpace(projectID) == "" {
		return false, nil
	}
	var active bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(
		   SELECT 1 FROM reference_materials
		   WHERE project_id=$1 AND content_cleanup_token IS NOT NULL
		 )`, projectID,
	).Scan(&active); err != nil {
		return false, fmt.Errorf("check pending reference content cleanup: %w", err)
	}
	return active, nil
}

func referenceContentMutationLeaseActive(
	ctx context.Context,
	db *database.DB,
	projectID string,
) (bool, error) {
	if db == nil || strings.TrimSpace(projectID) == "" {
		return false, nil
	}
	var active bool
	if err := db.QueryRow(ctx,
		`SELECT EXISTS(
		   SELECT 1 FROM reference_materials
		   WHERE project_id=$1 AND content_cleanup_token IS NOT NULL
		 )`, projectID,
	).Scan(&active); err != nil {
		return false, fmt.Errorf("check pending reference content cleanup: %w", err)
	}
	return active, nil
}

func claimReferenceContentMutationTx(
	ctx context.Context,
	tx *database.Tx,
	projectID, refID string,
) (referenceContentCleanupLease, error) {
	// Every mutation that can invalidate project-wide canon must obtain the
	// project row before the reference row. Deep-analysis publication, bundle
	// replacement, and deletion already use this order; preserving it here keeps
	// an overwrite from deadlocking with a concurrent import on PostgreSQL.
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return referenceContentCleanupLease{}, err
	}
	if err := ensureProjectReferenceCanonMutationIdleTx(ctx, tx, projectID, ""); err != nil {
		return referenceContentCleanupLease{}, err
	}
	var previousStatus string
	if err := tx.QueryRow(ctx,
		`SELECT status FROM reference_materials WHERE id=$1 AND project_id=$2 FOR UPDATE`,
		refID, projectID,
	).Scan(&previousStatus); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return referenceContentCleanupLease{}, ErrReferenceBusy
		}
		return referenceContentCleanupLease{}, fmt.Errorf("lock reference content mutation state: %w", err)
	}
	cleanupToken := uuid.NewString()
	var claimed int
	err := tx.QueryRow(ctx,
		`UPDATE reference_materials
		 SET status='pending',content_cleanup_token=$3,content_cleanup_started_at=NOW(),content_revision=$4
		 WHERE id=$1 AND project_id=$2
		   AND status NOT IN ('deleting','importing','import_failed')
		   AND content_cleanup_token IS NULL
		 RETURNING 1`,
		refID, projectID, cleanupToken, newReferenceContentRevision(),
	).Scan(&claimed)
	if errors.Is(err, database.ErrNoRows) {
		return referenceContentCleanupLease{}, ErrReferenceBusy
	}
	if err != nil {
		return referenceContentCleanupLease{}, fmt.Errorf("claim reference content mutation: %w", err)
	}
	// Downloaded references can already shape prompts before deep analysis marks
	// them completed. Fence review evidence for every durable content mutation,
	// then restrict the RAG source-revision change to sources that are actually
	// visible to the completed-reference index.
	if err := invalidateProjectNarrativeReviews(ctx, tx, projectID); err != nil {
		return referenceContentCleanupLease{}, fmt.Errorf("invalidate reviews before reference content mutation: %w", err)
	}
	if previousStatus == "completed" {
		if _, err := queueProjectRAGRebuildAfterMutation(ctx, tx, projectID); err != nil {
			return referenceContentCleanupLease{}, fmt.Errorf("queue RAG rebuild before reference content mutation: %w", err)
		}
	}
	return referenceContentCleanupLease{
		ProjectID:           projectID,
		ReferenceID:         refID,
		ExpectedStatus:      "pending",
		ContentCleanupToken: cleanupToken,
	}, nil
}

func (s *ReferenceService) clearReferenceAnalysisDerivedContentInBatches(
	ctx context.Context,
	lease referenceContentCleanupLease,
) error {
	if err := s.deleteReferenceDerivedCharactersInBatches(ctx, lease); err != nil {
		return fmt.Errorf("clear reference-derived characters after content mutation: %w", err)
	}
	if err := s.cleanupReferenceDerivedWorldWithLease(ctx, lease); err != nil {
		return fmt.Errorf("clear reference-derived world after content mutation: %w", err)
	}
	if err := s.deleteReferenceRowsInBatches(ctx, lease, referenceCleanupTarget{
		Table: "outlines", Predicate: "project_id=$1 AND source_ref_id=$2", Args: []interface{}{lease.ProjectID, lease.ReferenceID},
	}); err != nil {
		return fmt.Errorf("clear reference-derived outlines after content mutation: %w", err)
	}
	return nil
}

func (s *ReferenceService) finalizeReferenceContentMutation(
	ctx context.Context,
	lease referenceContentCleanupLease,
) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin reference content mutation finalization: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lease.verify(ctx, tx); err != nil {
		return err
	}
	updated, err := tx.Exec(ctx,
		`UPDATE reference_materials
		 SET analysis_job_id=NULL,analysis_task_id=NULL,
		     content_cleanup_token=NULL,content_cleanup_started_at=NULL,
		     style_layer='{}',narrative_layer='{}',atmosphere_layer='{}',sample_texts=NULL,
		     status='pending'
		 WHERE id=$1 AND project_id=$2 AND status='pending' AND content_cleanup_token=$3`,
		lease.ReferenceID, lease.ProjectID, lease.ContentCleanupToken,
	)
	if err != nil {
		return fmt.Errorf("finalize reference analysis invalidation after content mutation: %w", err)
	}
	if updated.RowsAffected() != 1 {
		return lease.lostError()
	}
	if _, err := queueProjectRAGRebuildAfterMutation(ctx, tx, lease.ProjectID); err != nil {
		return fmt.Errorf("queue reference index rebuild after content mutation: %w", err)
	}
	if _, err := queueProjectGraphSyncLocked(ctx, tx, lease.ProjectID); err != nil {
		return fmt.Errorf("queue graph sync after reference content mutation: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit reference content mutation finalization: %w", err)
	}
	return nil
}

func (s *ReferenceService) finishReferenceContentMutation(
	ctx context.Context,
	lease referenceContentCleanupLease,
) error {
	if err := s.clearReferenceAnalysisDerivedContentInBatches(ctx, lease); err != nil {
		return err
	}
	// claimReferenceContentMutationTx already advances the review revisions and
	// publishes the project-wide fence while it holds the canonical mutation
	// transaction. Recovery must only finish bounded lifecycle cleanup; advancing
	// again here would make one reference edit consume two review revisions.
	if err := s.clearProjectReviewEvidenceInBatches(ctx, lease.ProjectID, lease); err != nil {
		return fmt.Errorf("clear project review evidence after reference content mutation: %w", err)
	}
	return s.finalizeReferenceContentMutation(ctx, lease)
}

func queueReferenceContentMutationCleanupTx(
	ctx context.Context,
	tx *database.Tx,
	lease referenceContentCleanupLease,
) (string, error) {
	if lease.ProjectID == "" || lease.ReferenceID == "" || lease.ContentCleanupToken == "" {
		return "", fmt.Errorf("reference content cleanup lease is incomplete")
	}
	if err := lockProjectForTaskEnqueue(ctx, tx, lease.ProjectID); err != nil {
		return "", err
	}
	if err := lease.verify(ctx, tx); err != nil {
		// A synchronous cleanup or a project/reference deletion can finish while
		// its recovery path is being queued. In that case there is no remaining
		// owner for this task to recover, so deliberately avoid creating a stale
		// task that would otherwise consume every retry.
		if errors.Is(err, ErrReferenceBusy) {
			return "", nil
		}
		return "", err
	}
	payload, err := json.Marshal(referenceContentMutationCleanupPayload{
		RefID: lease.ReferenceID, ResetToken: lease.ContentCleanupToken,
	})
	if err != nil {
		return "", fmt.Errorf("encode reference content cleanup task: %w", err)
	}
	if err := validateTaskPayloadForPersistence(payload); err != nil {
		return "", err
	}
	// JSONB has no stable textual representation across database engines and
	// PostgreSQL versions. Compare the decoded ownership tuple under the project
	// enqueue lock instead of relying on CAST(payload AS TEXT).
	rows, err := tx.Query(ctx,
		`SELECT id,payload FROM task_queue
		 WHERE project_id=$1 AND task_type=$2
		   AND status IN ('pending','running','paused')
		 ORDER BY created_at FOR UPDATE`,
		lease.ProjectID, ReferenceContentMutationCleanupTaskType,
	)
	if err != nil {
		return "", fmt.Errorf("inspect pending reference content cleanup: %w", err)
	}
	for rows.Next() {
		var existingID string
		var existingPayload []byte
		if err := rows.Scan(&existingID, &existingPayload); err != nil {
			rows.Close()
			return "", fmt.Errorf("scan pending reference content cleanup: %w", err)
		}
		var existing referenceContentMutationCleanupPayload
		if json.Unmarshal(existingPayload, &existing) == nil &&
			existing.RefID == lease.ReferenceID && existing.ResetToken == lease.ContentCleanupToken {
			rows.Close()
			return existingID, nil
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return "", fmt.Errorf("iterate pending reference content cleanup: %w", err)
	}
	rows.Close()
	taskID := uuid.NewString()
	now := time.Now().UTC()
	if _, err := tx.Exec(ctx,
		`INSERT INTO task_queue
		 (id,project_id,task_type,payload,status,priority,attempts,max_attempts,scheduled_at,created_at,updated_at)
		 VALUES ($1,$2,$3,$4,'pending',9,0,$5,$6,$6,$6)`,
		taskID, lease.ProjectID, ReferenceContentMutationCleanupTaskType, payload,
		referenceContentMutationCleanupMaxAttempts, now,
	); err != nil {
		return "", fmt.Errorf("queue reference content cleanup: %w", err)
	}
	return taskID, nil
}

func (s *ReferenceService) queueReferenceContentMutationCleanup(
	ctx context.Context,
	lease referenceContentCleanupLease,
) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin reference content cleanup enqueue: %w", err)
	}
	defer tx.Rollback(ctx)
	if _, err := queueReferenceContentMutationCleanupTx(ctx, tx, lease); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit reference content cleanup enqueue: %w", err)
	}
	return nil
}

func referenceContentCleanupLeaseKey(projectID, referenceID, token string) string {
	return projectID + "\x00" + referenceID + "\x00" + token
}

func lockReferenceContentCleanupProjectsTx(
	ctx context.Context,
	tx *database.Tx,
	leases []referenceContentCleanupLease,
) error {
	projectIDs := make(map[string]struct{}, len(leases))
	for _, lease := range leases {
		if lease.ProjectID != "" {
			projectIDs[lease.ProjectID] = struct{}{}
		}
	}
	if len(projectIDs) == 0 {
		return nil
	}
	ids := make([]string, 0, len(projectIDs))
	for id := range projectIDs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	args := make([]interface{}, 0, len(ids))
	placeholders := make([]string, 0, len(ids))
	for _, id := range ids {
		args = append(args, id)
		placeholders = append(placeholders, fmt.Sprintf("$%d", len(args)))
	}
	rows, err := tx.Query(ctx,
		`SELECT id,COALESCE(status,'draft') FROM projects
		 WHERE id IN (`+strings.Join(placeholders, ",")+`)
		 ORDER BY id FOR UPDATE`, args...)
	if err != nil {
		return fmt.Errorf("lock reference cleanup projects: %w", err)
	}
	defer rows.Close()
	locked := make(map[string]string, len(ids))
	for rows.Next() {
		var id, status string
		if err := rows.Scan(&id, &status); err != nil {
			return fmt.Errorf("scan reference cleanup project lock: %w", err)
		}
		locked[id] = status
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate reference cleanup project locks: %w", err)
	}
	for _, id := range ids {
		status, ok := locked[id]
		if !ok {
			return fmt.Errorf("lock task project: %w", database.ErrNoRows)
		}
		// A project lifecycle stop must not strand a cleanup lease. A deleting
		// project is the exception because ProjectService owns its reference
		// deletion and will remove the lease with the project graph.
		if status == "deleting" {
			return fmt.Errorf("%w: project is %s", ErrProjectTaskUnavailable, status)
		}
	}
	return nil
}

func activeReferenceContentCleanupTasksTx(
	ctx context.Context,
	tx *database.Tx,
	leases []referenceContentCleanupLease,
) (map[string]struct{}, error) {
	projectIDs := make(map[string]struct{}, len(leases))
	for _, lease := range leases {
		if lease.ProjectID != "" {
			projectIDs[lease.ProjectID] = struct{}{}
		}
	}
	if len(projectIDs) == 0 {
		return map[string]struct{}{}, nil
	}
	ids := make([]string, 0, len(projectIDs))
	for id := range projectIDs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	args := make([]interface{}, 0, len(ids)+1)
	args = append(args, ReferenceContentMutationCleanupTaskType)
	placeholders := make([]string, 0, len(ids))
	for _, id := range ids {
		args = append(args, id)
		placeholders = append(placeholders, fmt.Sprintf("$%d", len(args)))
	}
	rows, err := tx.Query(ctx,
		`SELECT project_id,payload FROM task_queue
		 WHERE task_type=$1 AND project_id IN (`+strings.Join(placeholders, ",")+`)
		   AND status IN ('pending','running','paused')
		 ORDER BY project_id,created_at FOR UPDATE`, args...)
	if err != nil {
		return nil, fmt.Errorf("inspect pending reference content cleanups: %w", err)
	}
	defer rows.Close()
	active := make(map[string]struct{})
	for rows.Next() {
		var projectID string
		var raw []byte
		if err := rows.Scan(&projectID, &raw); err != nil {
			return nil, fmt.Errorf("scan pending reference content cleanup: %w", err)
		}
		var payload referenceContentMutationCleanupPayload
		if json.Unmarshal(raw, &payload) != nil {
			continue
		}
		active[referenceContentCleanupLeaseKey(projectID, payload.RefID, payload.ResetToken)] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate pending reference content cleanups: %w", err)
	}
	return active, nil
}

func queueReferenceContentMutationCleanupBatchTx(
	ctx context.Context,
	tx *database.Tx,
	leases []referenceContentCleanupLease,
) error {
	if len(leases) == 0 {
		return nil
	}
	if err := lockReferenceContentCleanupProjectsTx(ctx, tx, leases); err != nil {
		return err
	}
	return enqueueReferenceContentMutationCleanupBatchTx(ctx, tx, leases)
}

func enqueueReferenceContentMutationCleanupBatchTx(
	ctx context.Context,
	tx *database.Tx,
	leases []referenceContentCleanupLease,
) error {
	if len(leases) == 0 {
		return nil
	}
	active, err := activeReferenceContentCleanupTasksTx(ctx, tx, leases)
	if err != nil {
		return err
	}
	batch := &database.Batch{}
	now := time.Now().UTC()
	for _, lease := range leases {
		key := referenceContentCleanupLeaseKey(lease.ProjectID, lease.ReferenceID, lease.ContentCleanupToken)
		if _, exists := active[key]; exists {
			continue
		}
		payload, err := json.Marshal(referenceContentMutationCleanupPayload{
			RefID: lease.ReferenceID, ResetToken: lease.ContentCleanupToken,
		})
		if err != nil {
			return fmt.Errorf("encode reference content cleanup task: %w", err)
		}
		if err := validateTaskPayloadForPersistence(payload); err != nil {
			return err
		}
		batch.Queue(
			`INSERT INTO task_queue
			 (id,project_id,task_type,payload,status,priority,attempts,max_attempts,scheduled_at,created_at,updated_at)
			 VALUES ($1,$2,$3,$4,'pending',9,0,$5,$6,$6,$6)`,
			uuid.NewString(), lease.ProjectID, ReferenceContentMutationCleanupTaskType, payload,
			referenceContentMutationCleanupMaxAttempts, now,
		)
		active[key] = struct{}{}
	}
	if batch.Len() == 0 {
		return nil
	}
	results := tx.SendBatch(ctx, batch)
	for index := 0; index < batch.Len(); index++ {
		if _, err := results.Exec(); err != nil {
			_ = results.Close()
			return fmt.Errorf("queue reference content cleanup batch item %d: %w", index+1, err)
		}
	}
	if err := results.Close(); err != nil {
		return fmt.Errorf("close reference content cleanup batch: %w", err)
	}
	return nil
}

func lockPendingReferenceContentCleanupLeasesTx(
	ctx context.Context,
	tx *database.Tx,
	candidates []referenceContentCleanupLease,
) ([]referenceContentCleanupLease, error) {
	if len(candidates) == 0 {
		return nil, nil
	}
	args := make([]interface{}, 0, len(candidates))
	placeholders := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		args = append(args, candidate.ReferenceID)
		placeholders = append(placeholders, fmt.Sprintf("$%d", len(args)))
	}
	rows, err := tx.Query(ctx,
		`SELECT id,project_id,content_cleanup_token FROM reference_materials
		 WHERE id IN (`+strings.Join(placeholders, ",")+`)
		   AND project_id IS NOT NULL AND status='pending' AND content_cleanup_token IS NOT NULL
		 ORDER BY id FOR UPDATE`, args...)
	if err != nil {
		return nil, fmt.Errorf("lock pending reference content cleanup leases: %w", err)
	}
	defer rows.Close()
	leases := make([]referenceContentCleanupLease, 0, len(candidates))
	for rows.Next() {
		var lease referenceContentCleanupLease
		if err := rows.Scan(&lease.ReferenceID, &lease.ProjectID, &lease.ContentCleanupToken); err != nil {
			return nil, fmt.Errorf("scan locked reference content cleanup lease: %w", err)
		}
		lease.ExpectedStatus = "pending"
		leases = append(leases, lease)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate locked reference content cleanup leases: %w", err)
	}
	return leases, nil
}

func (s *ReferenceService) recoverReferenceContentMutationCleanupBatch(
	ctx context.Context,
	afterReferenceID string,
) (string, int, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return "", 0, fmt.Errorf("begin reference content cleanup recovery batch: %w", err)
	}
	defer tx.Rollback(ctx)
	// A deleting project owns reference cleanup through ProjectService.Delete.
	// Do not let an interrupted project deletion prevent unrelated durable
	// reference cleanups from being recovered at startup. The join also avoids
	// creating a queue item for a project whose cleanup will remove both rows.
	statement := `SELECT reference.id,reference.project_id,reference.content_cleanup_token
		 FROM reference_materials reference
		 JOIN projects project ON project.id=reference.project_id
		 WHERE reference.project_id IS NOT NULL
		   AND reference.status='pending'
		   AND reference.content_cleanup_token IS NOT NULL
		   AND COALESCE(project.status,'') <> 'deleting'`
	args := []interface{}{}
	if afterReferenceID != "" {
		args = append(args, afterReferenceID)
		statement += fmt.Sprintf(" AND reference.id>$%d", len(args))
	}
	args = append(args, referenceContentMutationRecoveryBatchSize)
	statement += fmt.Sprintf(" ORDER BY reference.id LIMIT $%d", len(args))
	rows, err := tx.Query(ctx, statement, args...)
	if err != nil {
		return "", 0, fmt.Errorf("list pending reference content cleanup batch: %w", err)
	}
	leases := make([]referenceContentCleanupLease, 0, referenceContentMutationRecoveryBatchSize)
	for rows.Next() {
		var lease referenceContentCleanupLease
		if err := rows.Scan(&lease.ReferenceID, &lease.ProjectID, &lease.ContentCleanupToken); err != nil {
			rows.Close()
			return "", 0, fmt.Errorf("scan pending reference content cleanup batch: %w", err)
		}
		lease.ExpectedStatus = "pending"
		leases = append(leases, lease)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return "", 0, fmt.Errorf("iterate pending reference content cleanup batch: %w", err)
	}
	rows.Close()
	if len(leases) == 0 {
		if err := tx.Commit(ctx); err != nil {
			return "", 0, fmt.Errorf("commit empty reference content cleanup recovery batch: %w", err)
		}
		return "", 0, nil
	}
	// Every other reference mutation takes the project lock before the source
	// row. Keep that order here: the first read is only a candidate snapshot;
	// after the project locks are held, re-read and lock only leases that still
	// belong to this recovery pass.
	if err := lockReferenceContentCleanupProjectsTx(ctx, tx, leases); err != nil {
		return "", 0, err
	}
	lockedLeases, err := lockPendingReferenceContentCleanupLeasesTx(ctx, tx, leases)
	if err != nil {
		return "", 0, err
	}
	if err := enqueueReferenceContentMutationCleanupBatchTx(ctx, tx, lockedLeases); err != nil {
		return "", 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", 0, fmt.Errorf("commit reference content cleanup recovery batch: %w", err)
	}
	return leases[len(leases)-1].ReferenceID, len(leases), nil
}

func (s *ReferenceService) recoverReferenceContentMutationCleanup(
	ctx context.Context,
	lease referenceContentCleanupLease,
	cleanupErr error,
) error {
	queueCtx, cancel := backgroundWriteContextFrom(ctx)
	defer cancel()
	if err := s.queueReferenceContentMutationCleanup(queueCtx, lease); err != nil {
		return errors.Join(cleanupErr, fmt.Errorf("queue reference content cleanup recovery: %w", err))
	}
	return cleanupErr
}

func (s *ReferenceService) referenceContentMutationLeaseOwned(
	ctx context.Context,
	lease referenceContentCleanupLease,
) (bool, error) {
	if lease.ProjectID == "" || lease.ReferenceID == "" || lease.ContentCleanupToken == "" {
		return false, fmt.Errorf("reference content cleanup lease is incomplete")
	}
	var owned bool
	if err := s.db.QueryRow(ctx,
		`SELECT EXISTS(
		   SELECT 1 FROM reference_materials
		   WHERE id=$1 AND project_id=$2 AND status='pending'
		     AND content_cleanup_token=$3
		 )`,
		lease.ReferenceID, lease.ProjectID, lease.ContentCleanupToken,
	).Scan(&owned); err != nil {
		return false, fmt.Errorf("check reference content cleanup ownership: %w", err)
	}
	return owned, nil
}

// RunReferenceContentMutationCleanupTask recovers a partially completed
// chapter-edit invalidation. It is safe to retry because every batch verifies
// the durable reset token before changing derived rows.
func (s *ReferenceService) RunReferenceContentMutationCleanupTask(
	ctx context.Context,
	task models.TaskQueueItem,
) error {
	if task.ProjectID == nil || strings.TrimSpace(*task.ProjectID) == "" {
		return fmt.Errorf("%s requires project_id", ReferenceContentMutationCleanupTaskType)
	}
	var payload referenceContentMutationCleanupPayload
	if err := json.Unmarshal(task.Payload, &payload); err != nil {
		return fmt.Errorf("parse reference content cleanup task: %w", err)
	}
	if _, err := uuid.Parse(strings.TrimSpace(payload.RefID)); err != nil {
		return fmt.Errorf("reference content cleanup task has invalid ref_id: %w", err)
	}
	if _, err := uuid.Parse(strings.TrimSpace(payload.ResetToken)); err != nil {
		return fmt.Errorf("reference content cleanup task has invalid reset_token: %w", err)
	}
	if err := checkOperationTaskLease(ctx, s.db, *task.ProjectID); err != nil {
		return err
	}
	lease := referenceContentCleanupLease{
		ProjectID:           *task.ProjectID,
		ReferenceID:         payload.RefID,
		ExpectedStatus:      "pending",
		ContentCleanupToken: payload.ResetToken,
	}
	owned, err := s.referenceContentMutationLeaseOwned(ctx, lease)
	if err != nil {
		return err
	}
	if !owned {
		// The synchronous path or a newer cleanup already reached finalization.
		// Treat this durable task as acknowledged rather than retrying a lease that
		// it no longer owns.
		return nil
	}
	if err := s.finishReferenceContentMutation(ctx, lease); err != nil {
		if errors.Is(err, ErrReferenceBusy) {
			owned, ownershipErr := s.referenceContentMutationLeaseOwned(ctx, lease)
			if ownershipErr != nil {
				return errors.Join(err, ownershipErr)
			}
			if !owned {
				return nil
			}
		}
		return err
	}
	return nil
}

// RecoverReferenceContentMutationCleanups schedules every reset which was
// durably claimed but did not reach finalization, including work interrupted by
// a process restart. The strict pending-token predicate distinguishes this from
// a normal deep-analysis reset.
func (s *ReferenceService) RecoverReferenceContentMutationCleanups(ctx context.Context) error {
	lastReferenceID := ""
	for {
		nextReferenceID, count, err := s.recoverReferenceContentMutationCleanupBatch(ctx, lastReferenceID)
		if err != nil {
			return err
		}
		if count == 0 {
			return nil
		}
		lastReferenceID = nextReferenceID
	}
}
