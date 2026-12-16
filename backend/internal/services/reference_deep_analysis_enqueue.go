package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"go.uber.org/zap"
)

// StartDeepAnalysis creates (or resumes) an analysis job + task-queue entry.
// If there is a cancelled or failed job for this reference that has partial
// chunk results, it is resumed from its last checkpoint instead of starting
// from scratch. Returns 202 immediately; poll GetDeepAnalysisJob for progress.
func (s *ReferenceDeepAnalysisService) StartDeepAnalysis(ctx context.Context, refID, projectID string) (*AnalysisJob, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin reference analysis task transaction: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockProjectForTaskEnqueue(ctx, tx, projectID); err != nil {
		return nil, err
	}
	if err := ensureProjectReferenceCanonMutationIdleTx(ctx, tx, projectID, ""); err != nil {
		return nil, err
	}

	var previousReferenceStatus string
	if err := tx.QueryRow(ctx,
		`SELECT status FROM reference_materials
		 WHERE id=$1 AND project_id=$2 FOR UPDATE`, refID, projectID,
	).Scan(&previousReferenceStatus); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return nil, fmt.Errorf("reference does not belong to project")
		}
		return nil, fmt.Errorf("lock reference analysis state: %w", err)
	}
	if previousReferenceStatus == "deleting" || previousReferenceStatus == "importing" || previousReferenceStatus == "import_failed" {
		return nil, ErrReferenceBusy
	}

	var referenceExists int
	if err := tx.QueryRow(ctx,
		`UPDATE reference_materials
		 SET analysis_reset_token=NULL, analysis_reset_started_at=NULL
		 WHERE id=$1 AND project_id=$2 AND status NOT IN ('deleting','importing','import_failed')
		   AND content_cleanup_token IS NULL
		   AND (
		     analysis_reset_token IS NULL
		     OR analysis_reset_started_at IS NULL
		     OR analysis_reset_started_at < $3
		   )
		 RETURNING 1`, refID, projectID, time.Now().UTC().Add(-analysisResetLease)).
		Scan(&referenceExists); err != nil {
		if err == database.ErrNoRows {
			var status string
			var resetToken, contentCleanupToken *string
			loadErr := tx.QueryRow(ctx,
				`SELECT status, analysis_reset_token, content_cleanup_token FROM reference_materials
					 WHERE id=$1 AND project_id=$2`, refID, projectID,
			).Scan(&status, &resetToken, &contentCleanupToken)
			if errors.Is(loadErr, database.ErrNoRows) {
				return nil, fmt.Errorf("reference does not belong to project")
			}
			if loadErr != nil {
				return nil, fmt.Errorf("load blocked reference analysis state: %w", loadErr)
			}
			if status == "deleting" || status == "importing" || status == "import_failed" {
				return nil, ErrReferenceBusy
			}
			if resetToken != nil || contentCleanupToken != nil {
				return nil, ErrReferenceAnalysisBusy
			}
			return nil, fmt.Errorf("reference analysis is unavailable")
		}
		return nil, fmt.Errorf("validate reference analysis project: %w", err)
	}
	var importActive bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(
		   SELECT 1 FROM reference_analysis_jobs
			   WHERE ref_id=$1 AND project_id=$2 AND (
			     import_status='failed'
			     OR (import_status='processing' AND updated_at >= $3)
			   )
		 )`, refID, projectID, time.Now().UTC().Add(-analysisImportLease),
	).Scan(&importActive); err != nil {
		return nil, fmt.Errorf("check reference analysis import: %w", err)
	}
	if importActive {
		return nil, ErrReferenceAnalysisBusy
	}
	var legacyAnalysisActive bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(
		   SELECT 1
		   FROM reference_materials r
		   JOIN task_queue t ON t.id=r.analysis_task_id
		   WHERE r.id=$1 AND t.status IN ('pending','running','paused')
		 )`, refID).Scan(&legacyAnalysisActive); err != nil {
		return nil, fmt.Errorf("check reference analysis task: %w", err)
	}
	if legacyAnalysisActive {
		return nil, ErrReferenceAnalysisBusy
	}
	if err := validateReferenceAnalysisSourceTx(ctx, tx, projectID, refID); err != nil {
		return nil, err
	}

	var activeJobID, activeJobStatus string
	activeErr := tx.QueryRow(ctx,
		`SELECT id,status FROM reference_analysis_jobs
		 WHERE ref_id=$1 AND project_id=$2 AND status IN ('pending','running','paused')
		 ORDER BY created_at DESC LIMIT 1`, refID, projectID).Scan(&activeJobID, &activeJobStatus)
	if activeErr == nil {
		targetStatus := "analyzing"
		if activeJobStatus == "paused" {
			targetStatus = "paused"
		}
		if err := transitionReferenceToDeepAnalysisStateTx(
			ctx, tx, projectID, refID, previousReferenceStatus, targetStatus,
		); err != nil {
			return nil, err
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, fmt.Errorf("commit active reference analysis check: %w", err)
		}
		return s.GetJob(ctx, activeJobID)
	}
	if activeErr != database.ErrNoRows {
		return nil, fmt.Errorf("check active reference analysis: %w", activeErr)
	}

	// Look for a resumable job (cancelled or failed) that has partial work.
	var resumableID string
	var resumableDone int
	var resumableTotal int
	var resumableChunkResults []byte
	var resumableSourceDigest string
	var resumableChunkChars int
	resumeErr := tx.QueryRow(ctx,
		`SELECT id, done_chunks, total_chunks, COALESCE(chunk_results, '[]'::jsonb),
		        COALESCE(source_digest, ''), chunk_chars
		 FROM reference_analysis_jobs
		 WHERE ref_id = $1 AND project_id = $2
		   AND status IN ('cancelled','failed')
		   AND done_chunks > 0
		 ORDER BY created_at DESC LIMIT 1`, refID, projectID,
	).Scan(&resumableID, &resumableDone, &resumableTotal, &resumableChunkResults,
		&resumableSourceDigest, &resumableChunkChars)
	if resumeErr != nil && resumeErr != database.ErrNoRows {
		return nil, fmt.Errorf("load resumable reference analysis: %w", resumeErr)
	}

	jobID := uuid.New().String()
	taskID := uuid.New().String()
	var job AnalysisJob
	if resumableID != "" {
		// Resume from the previous checkpoint, but create a fresh job row so any
		// stale worker that still holds the old job id cannot race the new run.
		s.logger.Info("resuming deep analysis from checkpoint",
			zap.String("job_id", resumableID),
			zap.Int("done_chunks", resumableDone),
			zap.Int("total_chunks", resumableTotal))
		err := tx.QueryRow(ctx,
			`INSERT INTO reference_analysis_jobs
			     (id, ref_id, project_id, task_id, status, total_chunks, done_chunks,
			      chunk_results, source_digest, chunk_chars, created_at, updated_at)
			 VALUES ($1, $2, $3, $4, 'pending', $5, $6, $7, $8, $9, NOW(), NOW())
			 RETURNING id, ref_id, project_id, task_id, status, total_chunks, done_chunks,
			           COALESCE(error_message,''), created_at, updated_at`,
			jobID, refID, projectID, taskID, resumableTotal, resumableDone, resumableChunkResults,
			resumableSourceDigest, resumableChunkChars).Scan(
			&job.ID, &job.RefID, &job.ProjectID, &job.TaskID, &job.Status,
			&job.TotalChunks, &job.DoneChunks, &job.ErrorMessage,
			&job.CreatedAt, &job.UpdatedAt)
		if err != nil {
			return nil, fmt.Errorf("resume analysis job: %w", err)
		}
	} else {
		err := tx.QueryRow(ctx,
			`INSERT INTO reference_analysis_jobs (id, ref_id, project_id, task_id, status, created_at, updated_at)
			 VALUES ($1, $2, $3, $4, 'pending', NOW(), NOW())
			 RETURNING id, ref_id, project_id, task_id, status, total_chunks, done_chunks,
			           COALESCE(error_message,''), created_at, updated_at`,
			jobID, refID, projectID, taskID).Scan(
			&job.ID, &job.RefID, &job.ProjectID, &job.TaskID, &job.Status,
			&job.TotalChunks, &job.DoneChunks, &job.ErrorMessage,
			&job.CreatedAt, &job.UpdatedAt)
		if err != nil {
			return nil, fmt.Errorf("create analysis job: %w", err)
		}
	}

	// Link the job to the reference row.
	linked, err := tx.Exec(ctx,
		`UPDATE reference_materials SET analysis_job_id=$1
		 WHERE id=$2 AND project_id=$3 AND status NOT IN ('deleting','importing','import_failed')`,
		jobID, refID, projectID)
	if err != nil {
		return nil, fmt.Errorf("link analysis job to reference: %w", err)
	}
	if linked.RowsAffected() == 0 {
		return nil, fmt.Errorf("reference does not belong to project")
	}

	payload, err := json.Marshal(map[string]string{
		"job_id":     jobID,
		"ref_id":     refID,
		"project_id": projectID,
	})
	if err != nil {
		return nil, fmt.Errorf("encode analysis task: %w", err)
	}
	payload, err = snapshotProjectGenerationSettingsPayload(
		ctx, tx, projectID, taskTypeRefAnalysis, payload, nil,
	)
	if err != nil {
		return nil, fmt.Errorf("snapshot analysis task settings: %w", err)
	}
	now := time.Now().UTC()
	if _, err := tx.Exec(ctx,
		`INSERT INTO task_queue
		 (id, project_id, task_type, payload, status, priority, attempts, max_attempts,
		  scheduled_at, created_at, updated_at)
		 VALUES ($1,$2,$3,$4,'pending',1,0,3,$5,$5,$5)`,
		taskID, projectID, taskTypeRefAnalysis, payload, now); err != nil {
		return nil, fmt.Errorf("enqueue analysis task: %w", err)
	}
	if err := transitionReferenceToDeepAnalysisStateTx(
		ctx, tx, projectID, refID, previousReferenceStatus, "analyzing",
	); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit reference analysis task: %w", err)
	}

	return &job, nil
}

// transitionReferenceToDeepAnalysisStateTx only makes a reference invisible
// once a deep-analysis job is known to exist. This keeps a paused job paused
// when it is queried again, while a completed reference is fenced before a
// rerun can materialize replacement source chapters.
func transitionReferenceToDeepAnalysisStateTx(
	ctx context.Context,
	tx *database.Tx,
	projectID, refID, previousStatus, targetStatus string,
) error {
	if targetStatus != "analyzing" && targetStatus != "paused" {
		return fmt.Errorf("invalid deep analysis reference status %q", targetStatus)
	}
	if previousStatus != targetStatus {
		updated, err := tx.Exec(ctx,
			`UPDATE reference_materials SET status=$3
			 WHERE id=$1 AND project_id=$2 AND status=$4`,
			refID, projectID, targetStatus, previousStatus,
		)
		if err != nil {
			return fmt.Errorf("transition reference for deep analysis: %w", err)
		}
		if updated.RowsAffected() != 1 {
			return ErrReferenceAnalysisBusy
		}
	}
	if previousStatus != "completed" {
		return nil
	}
	// A deep-analysis rerun can materialize replacement source chapters before
	// its model work starts. Hide the old completed reference and fence an
	// in-flight RAG snapshot before that first source write.
	if err := invalidateProjectNarrativeReviews(ctx, tx, projectID); err != nil {
		return fmt.Errorf("invalidate reviews before deep reference analysis: %w", err)
	}
	if _, err := queueProjectRAGRebuildAfterMutation(ctx, tx, projectID); err != nil {
		return fmt.Errorf("queue RAG rebuild before deep reference analysis: %w", err)
	}
	return nil
}
