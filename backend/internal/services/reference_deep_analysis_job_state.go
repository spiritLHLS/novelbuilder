package services

import (
	"context"
	"errors"
	"strings"

	"github.com/novelbuilder/backend/internal/database"
	"go.uber.org/zap"
)

const maxReferenceAnalysisFailureRunes = 4_000

func referenceAnalysisFailureMessage(message string) string {
	message = strings.TrimSpace(message)
	if message != "" {
		// Some callers receive a raw JSON sidecar error instead of a typed
		// sidecarHTTPStatusError. Apply the same recursive field redaction before
		// this value is stored on the durable analysis job.
		message = string(redactSidecarErrorBody([]byte(message)))
	}
	message = redactSidecarErrorText(message)
	if message == "" {
		message = "reference analysis task failed"
	}
	runes := []rune(message)
	if len(runes) > maxReferenceAnalysisFailureRunes {
		return string(runes[:maxReferenceAnalysisFailureRunes]) + "..."
	}
	return message
}

func (s *ReferenceDeepAnalysisService) isJobCancelled(ctx context.Context, jobID string) (bool, error) {
	var status string
	err := s.db.QueryRow(ctx,
		`SELECT status FROM reference_analysis_jobs WHERE id=$1`, jobID).Scan(&status)
	if err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return true, nil
		}
		return false, err
	}
	return status != "running", nil
}

func (s *ReferenceDeepAnalysisService) failJob(ctx context.Context, jobID, msg string) {
	s.transitionReferenceAnalysisJob(ctx, jobID, "failed", msg, nil)
}

// pauseJob preserves an existing checkpoint. It is used before chunk loading
// when a missing or invalid LLM profile can be corrected without redoing work.
func (s *ReferenceDeepAnalysisService) pauseJob(ctx context.Context, jobID, msg string) {
	s.transitionReferenceAnalysisJob(ctx, jobID, "paused", msg, nil)
}

func (s *ReferenceDeepAnalysisService) pauseJobWithCheckpoint(
	ctx context.Context,
	jobID string,
	doneChunks int,
	chunkResults []byte,
	msg string,
) {
	s.transitionReferenceAnalysisJob(ctx, jobID, "paused", msg, &referenceAnalysisCheckpoint{
		DoneChunks:   doneChunks,
		ChunkResults: chunkResults,
	})
}

type referenceAnalysisCheckpoint struct {
	DoneChunks   int
	ChunkResults []byte
}

// transitionReferenceAnalysisJob updates the durable analysis artifact and its
// reference material in one short transaction. It does not hold a DB lock over
// any model or sidecar request, and the task lease rejects late workers.
func (s *ReferenceDeepAnalysisService) transitionReferenceAnalysisJob(
	ctx context.Context,
	jobID, jobStatus, message string,
	checkpoint *referenceAnalysisCheckpoint,
) {
	if ctx != nil && errors.Is(ctx.Err(), context.Canceled) {
		return
	}
	message = referenceAnalysisFailureMessage(message)
	writeCtx, cancel := backgroundWriteContextFrom(ctx)
	defer cancel()
	tx, err := s.db.Begin(writeCtx)
	if err != nil {
		s.logReferenceAnalysisStateFailure("begin reference analysis state transition", jobID, message, err)
		return
	}
	defer tx.Rollback(writeCtx)
	if err := lockReferenceDeepAnalysisLease(writeCtx, tx, jobID); err != nil {
		s.logReferenceAnalysisStateFailure("lock reference analysis state transition", jobID, message, err)
		return
	}

	var updated database.CommandTag
	if checkpoint == nil {
		updated, err = tx.Exec(writeCtx,
			`UPDATE reference_analysis_jobs SET status=$1,error_message=$2,updated_at=NOW()
			 WHERE id=$3 AND status='running'`,
			jobStatus, message, jobID)
	} else {
		updated, err = tx.Exec(writeCtx,
			`UPDATE reference_analysis_jobs
			 SET status=$1,done_chunks=$2,chunk_results=$3,error_message=$4,updated_at=NOW()
			 WHERE id=$5 AND status='running'`,
			jobStatus, checkpoint.DoneChunks, checkpoint.ChunkResults, message, jobID)
	}
	if err != nil {
		s.logReferenceAnalysisStateFailure("update reference analysis job state", jobID, message, err)
		return
	}
	if updated.RowsAffected() == 0 {
		return
	}
	if _, err := tx.Exec(writeCtx,
		`UPDATE reference_materials SET status=$1
		 WHERE analysis_job_id=$2 AND status IN ('analyzing','paused')`, jobStatus, jobID); err != nil {
		s.logReferenceAnalysisStateFailure("update reference analysis material state", jobID, message, err)
		return
	}
	if err := tx.Commit(writeCtx); err != nil {
		s.logReferenceAnalysisStateFailure("commit reference analysis state transition", jobID, message, err)
	}
}

func (s *ReferenceDeepAnalysisService) logReferenceAnalysisStateFailure(operation, jobID, message string, err error) {
	if s.logger == nil {
		return
	}
	s.logger.Error(operation,
		zap.String("job_id", jobID),
		zap.String("message", message),
		zap.Error(err),
	)
}
