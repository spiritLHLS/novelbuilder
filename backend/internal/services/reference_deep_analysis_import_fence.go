package services

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
)

// ErrReferenceAnalysisImportLeaseLost means a reset, replacement analysis, or
// another importer took ownership between two bounded import transactions.
// Callers must stop instead of publishing another partial batch.
var ErrReferenceAnalysisImportLeaseLost = errors.New("reference analysis import lease was lost")

const referenceAnalysisImportWriteBatchSize = 64

type referenceAnalysisImportOwner struct {
	JobID     string
	ProjectID string
	RefID     string
	Token     string
}

// referenceCanonMutationWaitError defers a queued deep-analysis task while a
// durable reference cleanup owns the project's canonical data. Retrying must
// not spend its finite model-attempt budget: the completed chunk checkpoint is
// still valid and can be published once the cleanup releases its lease.
type referenceCanonMutationWaitError struct{ cause error }

func (e referenceCanonMutationWaitError) Error() string { return e.cause.Error() }
func (e referenceCanonMutationWaitError) Unwrap() error { return e.cause }
func (referenceCanonMutationWaitError) PreserveTaskAttempt() bool {
	return true
}
func (referenceCanonMutationWaitError) RetryDelay() time.Duration {
	return 15 * time.Second
}

func deferReferenceCanonMutation(err error) error {
	if err == nil {
		return nil
	}
	return referenceCanonMutationWaitError{cause: err}
}

func (owner *referenceAnalysisImportOwner) verify(ctx context.Context, tx *database.Tx) error {
	if owner == nil {
		return nil
	}
	if strings.TrimSpace(owner.JobID) == "" || strings.TrimSpace(owner.ProjectID) == "" ||
		strings.TrimSpace(owner.RefID) == "" || strings.TrimSpace(owner.Token) == "" {
		return fmt.Errorf("%w: import owner is incomplete", ErrReferenceAnalysisImportLeaseLost)
	}

	var referenceProjectID, referenceStatus, currentJobID string
	var resetToken, contentCleanupToken *string
	if err := tx.QueryRow(ctx,
		`SELECT COALESCE(project_id::text,''),status,COALESCE(analysis_job_id::text,''),analysis_reset_token,content_cleanup_token
		 FROM reference_materials WHERE id=$1 FOR UPDATE`, owner.RefID,
	).Scan(&referenceProjectID, &referenceStatus, &currentJobID, &resetToken, &contentCleanupToken); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return fmt.Errorf("%w: reference no longer exists", ErrReferenceAnalysisImportLeaseLost)
		}
		return fmt.Errorf("lock reference analysis import owner: %w", err)
	}
	if referenceProjectID != owner.ProjectID || currentJobID != owner.JobID || resetToken != nil || contentCleanupToken != nil ||
		referenceStatus == "deleting" || referenceStatus == "importing" || referenceStatus == "import_failed" {
		return fmt.Errorf("%w: reference owner changed", ErrReferenceAnalysisImportLeaseLost)
	}

	var jobProjectID, jobRefID, importStatus string
	var importToken *string
	if err := tx.QueryRow(ctx,
		`SELECT project_id,ref_id,COALESCE(import_status,'pending'),import_token
		 FROM reference_analysis_jobs WHERE id=$1 FOR UPDATE`, owner.JobID,
	).Scan(&jobProjectID, &jobRefID, &importStatus, &importToken); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return fmt.Errorf("%w: analysis job no longer exists", ErrReferenceAnalysisImportLeaseLost)
		}
		return fmt.Errorf("lock analysis import job owner: %w", err)
	}
	if jobProjectID != owner.ProjectID || jobRefID != owner.RefID || importStatus != "processing" ||
		importToken == nil || *importToken != owner.Token {
		return fmt.Errorf("%w: analysis import owner changed", ErrReferenceAnalysisImportLeaseLost)
	}
	return nil
}

func (s *ReferenceDeepAnalysisService) withReferenceAnalysisImportMutation(
	ctx context.Context,
	projectID string,
	owner *referenceAnalysisImportOwner,
	label string,
	mutate func(*database.Tx) error,
) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin %s: %w", label, err)
	}
	defer tx.Rollback(ctx)
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return fmt.Errorf("%s requires a project", label)
	}
	if owner != nil && owner.ProjectID != projectID {
		return fmt.Errorf("%w: import owner project mismatch", ErrReferenceAnalysisImportLeaseLost)
	}
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return err
	}
	excludedJobID := ""
	if owner != nil {
		excludedJobID = owner.JobID
	}
	if err := ensureProjectReferenceCanonMutationIdleTx(ctx, tx, projectID, excludedJobID); err != nil {
		return err
	}
	if err := owner.verify(ctx, tx); err != nil {
		return err
	}
	if err := mutate(tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit %s: %w", label, err)
	}
	return nil
}

func referenceAnalysisImportLeaseActiveTx(
	ctx context.Context,
	tx *database.Tx,
	projectID, excludedJobID string,
) (bool, error) {
	var active bool
	args := []interface{}{projectID, time.Now().UTC().Add(-analysisImportLease)}
	query := `SELECT EXISTS(
	   SELECT 1 FROM reference_analysis_jobs
	   WHERE project_id=$1 AND (
	     import_status='failed'
	     OR (import_status='processing' AND updated_at >= $2)
	   )`
	if excludedJobID = strings.TrimSpace(excludedJobID); excludedJobID != "" {
		query += ` AND id<>$3`
		args = append(args, excludedJobID)
	}
	query += `)`
	if err := tx.QueryRow(ctx, query, args...).Scan(&active); err != nil {
		return false, fmt.Errorf("check active reference analysis import: %w", err)
	}
	return active, nil
}

func referenceBundleImportLeaseActiveTx(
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
		   WHERE project_id=$1 AND status='importing' AND import_token IS NOT NULL
		     AND (import_started_at IS NULL OR import_started_at >= $2)
		 )`, projectID, time.Now().UTC().Add(-referenceBundleImportLease),
	).Scan(&active); err != nil {
		return false, fmt.Errorf("check active reference bundle import: %w", err)
	}
	return active, nil
}

func referenceCanonicalReaderTaskTypes() []string {
	return []string{
		"blueprint_generate",
		"blueprint_discuss",
		"chapter_batch_generate",
		"chapter_generate",
		"chapter_import_process",
		"chapter_regenerate",
		"generate_chapter_outlines",
		"generate_next_chapter",
		"narrative_long_review",
		"quality_full_recheck",
		"volume_ai_cleanup",
	}
}

func taskReadsReferenceCanon(taskType string) bool {
	taskType = strings.TrimSpace(taskType)
	for _, candidate := range referenceCanonicalReaderTaskTypes() {
		if taskType == candidate {
			return true
		}
	}
	return false
}

func ensureProjectTaskCanReadReferenceCanonTx(
	ctx context.Context,
	tx *database.Tx,
	projectID, taskType string,
) error {
	if projectID == "" || !taskReadsReferenceCanon(taskType) {
		return nil
	}
	active, err := referenceAnalysisImportLeaseActiveTx(ctx, tx, projectID, "")
	if err != nil {
		return err
	}
	if active {
		return fmt.Errorf("%w: reference analysis import is publishing project canon", ErrReferenceAnalysisBusy)
	}
	resetActive, err := referenceContentMutationLeaseActiveTx(ctx, tx, projectID)
	if err != nil {
		return err
	}
	if resetActive {
		return fmt.Errorf("%w: reference content cleanup is rebuilding project canon", ErrReferenceAnalysisBusy)
	}
	bundleImportActive, err := referenceBundleImportLeaseActiveTx(ctx, tx, projectID)
	if err != nil {
		return err
	}
	if bundleImportActive {
		return fmt.Errorf("%w: reference bundle import is publishing project canon", ErrReferenceAnalysisBusy)
	}
	return nil
}

// ensureProjectTasksCanReadReferenceCanonBatchTx checks all reader projects in
// one query. The queue already holds those project rows, so this is a stable
// preflight without repeated lease lookups or a transaction that grows with the
// number of requested tasks.
func ensureProjectTasksCanReadReferenceCanonBatchTx(
	ctx context.Context,
	tx *database.Tx,
	reqs []models.CreateTaskRequest,
) error {
	projectIDs := taskRequestProjectIDs(reqs, taskReadsReferenceCanon)
	if len(projectIDs) == 0 {
		return nil
	}
	now := time.Now().UTC()
	var projectID, reason string
	err := tx.QueryRow(ctx,
		`SELECT project_id,reason FROM (
			   SELECT CAST(project_id AS TEXT) AS project_id,'reference analysis import' AS reason
			   FROM reference_analysis_jobs
			   WHERE project_id=ANY($1::uuid[]) AND (
			     import_status='failed'
			     OR (import_status='processing' AND updated_at >= $2)
			   )
		   UNION ALL
		   SELECT CAST(project_id AS TEXT),'reference content cleanup'
		   FROM reference_materials
		   WHERE project_id=ANY($3::uuid[]) AND content_cleanup_token IS NOT NULL
		   UNION ALL
		   SELECT CAST(project_id AS TEXT),'reference bundle import'
		   FROM reference_materials
		   WHERE project_id=ANY($4::uuid[]) AND status='importing' AND import_token IS NOT NULL
		     AND (import_started_at IS NULL OR import_started_at >= $5)
		 ) active_leases
		 ORDER BY project_id LIMIT 1`,
		projectIDs, now.Add(-analysisImportLease), projectIDs, projectIDs,
		now.Add(-referenceBundleImportLease),
	).Scan(&projectID, &reason)
	if errors.Is(err, database.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check active reference canon mutation for batch tasks: %w", err)
	}
	return fmt.Errorf("%w: %s is publishing project canon", ErrReferenceAnalysisBusy, reason)
}

func ensureNoActiveReferenceCanonicalReaderTasksTx(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
) error {
	var active bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(
		   SELECT 1 FROM task_queue
		   WHERE project_id=$1 AND task_type=ANY($2::text[])
		     AND status IN ('pending','running','paused')
		 )`, projectID, referenceCanonicalReaderTaskTypes(),
	).Scan(&active); err != nil {
		return fmt.Errorf("check active project tasks before reference import: %w", err)
	}
	if active {
		return fmt.Errorf("%w: generation or review task is active", ErrReferenceAnalysisBusy)
	}
	return nil
}

// ensureProjectReferenceCanonMutationIdleTx serializes every operation which
// publishes, clears, or replaces project-level reference canon.  A content
// cleanup intentionally has no expiry: the old rows may still be readable
// until its final batch commits, so treating it like the short reset lease
// would allow a second publisher to mix old and new source evidence.
func ensureProjectReferenceCanonMutationIdleTx(
	ctx context.Context,
	tx *database.Tx,
	projectID, excludedImportJobID string,
) error {
	activeImport, err := referenceAnalysisImportLeaseActiveTx(ctx, tx, projectID, excludedImportJobID)
	if err != nil {
		return err
	}
	if activeImport {
		return fmt.Errorf("%w: another reference analysis import is active", ErrReferenceAnalysisBusy)
	}
	activeCleanup, err := referenceContentMutationLeaseActiveTx(ctx, tx, projectID)
	if err != nil {
		return err
	}
	if activeCleanup {
		return fmt.Errorf("%w: reference content cleanup is rebuilding project canon", ErrReferenceAnalysisBusy)
	}
	activeBundleImport, err := referenceBundleImportLeaseActiveTx(ctx, tx, projectID)
	if err != nil {
		return err
	}
	if activeBundleImport {
		return fmt.Errorf("%w: reference bundle import is publishing project canon", ErrReferenceAnalysisBusy)
	}
	return ensureNoActiveReferenceCanonicalReaderTasksTx(ctx, tx, projectID)
}

func lockProjectForReferenceAnalysisImport(
	ctx context.Context,
	tx *database.Tx,
	projectID, jobID string,
) error {
	if err := lockProjectForTaskEnqueue(ctx, tx, projectID); err != nil {
		return err
	}
	return ensureProjectReferenceCanonMutationIdleTx(ctx, tx, projectID, jobID)
}
