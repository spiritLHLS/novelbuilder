package services

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/novelbuilder/backend/internal/database"
)

// Reference cleanup can touch an entire downloaded book. Keep each write below
// the SQLite writer window and avoid holding project/reference locks while the
// next batch is being prepared.
const referenceContentCleanupBatchSize = 64

type referenceContentCleanupLease struct {
	ProjectID           string
	ReferenceID         string
	ExpectedStatus      string
	ImportToken         string
	AnalysisJobID       string
	ContentCleanupToken string
}

func (lease referenceContentCleanupLease) lostError() error {
	if lease.ImportToken != "" {
		return ErrReferenceBundleImportLeaseLost
	}
	return ErrReferenceBusy
}

// verify locks in the same project -> reference order used by import
// publication, review invalidation, and continuation configuration. Each
// cleanup batch rechecks it so a superseding import or project deletion cannot
// continue deleting stale data.
func (lease referenceContentCleanupLease) verify(ctx context.Context, tx *database.Tx) error {
	if strings.TrimSpace(lease.ReferenceID) == "" {
		return fmt.Errorf("reference cleanup lease is incomplete")
	}
	if lease.ProjectID != "" {
		var projectStatus string
		if err := tx.QueryRow(ctx, `SELECT status FROM projects WHERE id=$1 FOR UPDATE`, lease.ProjectID).Scan(&projectStatus); err != nil {
			if errors.Is(err, database.ErrNoRows) {
				return lease.lostError()
			}
			return fmt.Errorf("lock reference cleanup project: %w", err)
		}
		if projectStatus == "deleting" {
			return lease.lostError()
		}
	}

	var projectID, status, analysisJobID string
	var importToken, contentCleanupToken *string
	if err := tx.QueryRow(ctx,
		`SELECT COALESCE(project_id::text,''),status,COALESCE(analysis_job_id::text,''),import_token,content_cleanup_token
		 FROM reference_materials WHERE id=$1 FOR UPDATE`, lease.ReferenceID,
	).Scan(&projectID, &status, &analysisJobID, &importToken, &contentCleanupToken); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return lease.lostError()
		}
		return fmt.Errorf("lock reference cleanup lease: %w", err)
	}
	if lease.ProjectID != "" && projectID != lease.ProjectID {
		return lease.lostError()
	}
	if lease.ExpectedStatus != "" && status != lease.ExpectedStatus {
		return lease.lostError()
	}
	if lease.ExpectedStatus == "" && (status == "deleting" || status == "importing" || status == "import_failed") {
		return lease.lostError()
	}
	if lease.ImportToken != "" && (importToken == nil || *importToken != lease.ImportToken) {
		return ErrReferenceBundleImportLeaseLost
	}
	if lease.ImportToken != "" {
		// A replacement can clear a large reference in many bounded batches.
		// Refresh its durable lease from those same short transactions so another
		// process never mistakes an active import for a crashed one mid-cleanup.
		updated, err := tx.Exec(ctx,
			`UPDATE reference_materials SET import_started_at=NOW()
			 WHERE id=$1 AND project_id=$2 AND status='importing' AND import_token=$3`,
			lease.ReferenceID, lease.ProjectID, lease.ImportToken,
		)
		if err != nil {
			return fmt.Errorf("refresh reference bundle import lease: %w", err)
		}
		if updated.RowsAffected() != 1 {
			return ErrReferenceBundleImportLeaseLost
		}
	}
	if lease.ContentCleanupToken != "" &&
		(contentCleanupToken == nil || *contentCleanupToken != lease.ContentCleanupToken) {
		return lease.lostError()
	}
	if lease.AnalysisJobID != "" {
		if analysisJobID != lease.AnalysisJobID {
			return lease.lostError()
		}
		var jobStatus string
		if err := tx.QueryRow(ctx,
			`SELECT status FROM reference_analysis_jobs
			 WHERE id=$1 AND ref_id=$2 AND project_id=$3`,
			lease.AnalysisJobID, lease.ReferenceID, lease.ProjectID,
		).Scan(&jobStatus); err != nil {
			if errors.Is(err, database.ErrNoRows) {
				return lease.lostError()
			}
			return fmt.Errorf("verify reference analysis publication lease: %w", err)
		}
		if jobStatus != "running" {
			return lease.lostError()
		}
	}
	return nil
}

type referenceCleanupTarget struct {
	Table     string
	Predicate string
	Args      []interface{}
}

func (s *ReferenceService) deleteReferenceRowsInBatches(
	ctx context.Context,
	lease referenceContentCleanupLease,
	target referenceCleanupTarget,
) error {
	if target.Table == "" || target.Predicate == "" {
		return fmt.Errorf("reference cleanup target is incomplete")
	}
	for {
		tx, err := s.db.Begin(ctx)
		if err != nil {
			return fmt.Errorf("begin %s cleanup batch: %w", target.Table, err)
		}
		if err := lease.verify(ctx, tx); err != nil {
			_ = tx.Rollback(ctx)
			return err
		}

		args := append([]interface{}(nil), target.Args...)
		args = append(args, referenceContentCleanupBatchSize)
		query := fmt.Sprintf(
			`DELETE FROM %s WHERE id IN (SELECT id FROM %s WHERE %s LIMIT $%d)`,
			target.Table, target.Table, target.Predicate, len(args),
		)
		deleted, err := tx.Exec(ctx, query, args...)
		if err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("delete %s cleanup batch: %w", target.Table, err)
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("commit %s cleanup batch: %w", target.Table, err)
		}
		if deleted.RowsAffected() == 0 {
			return nil
		}
	}
}

func (s *ReferenceService) deleteReferenceDerivedCharactersInBatches(
	ctx context.Context,
	lease referenceContentCleanupLease,
) error {
	if lease.ProjectID == "" {
		return nil
	}
	characters, err := collectReferenceDerivedCharacters(ctx, s.db, lease.ProjectID, lease.ReferenceID)
	if err != nil {
		return err
	}
	for start := 0; start < len(characters); start += referenceDerivedCharacterCleanupBatchSize {
		end := min(len(characters), start+referenceDerivedCharacterCleanupBatchSize)
		tx, err := s.db.Begin(ctx)
		if err != nil {
			return fmt.Errorf("begin reference character cleanup batch: %w", err)
		}
		if err := lease.verify(ctx, tx); err != nil {
			_ = tx.Rollback(ctx)
			return err
		}
		if err := deleteReferenceDerivedCharacterBatchTx(ctx, tx, lease.ProjectID, characters[start:end]); err != nil {
			_ = tx.Rollback(ctx)
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("commit reference character cleanup batch: %w", err)
		}
	}
	return nil
}

func (s *ReferenceService) cleanupReferenceDerivedWorldWithLease(
	ctx context.Context,
	lease referenceContentCleanupLease,
) error {
	if lease.ProjectID == "" {
		return nil
	}
	if err := s.cleanupReferenceWorldAndConstitutionWithLease(ctx, lease); err != nil {
		return err
	}
	return s.cleanupReferenceGlossaryWithLease(ctx, lease)
}

// World and constitution each have one row per project, so they can be rebuilt
// together in one short lease-protected transaction. Glossary rows are handled
// below in independently committed pages because a downloaded reference can
// contribute thousands of terms.
func (s *ReferenceService) cleanupReferenceWorldAndConstitutionWithLease(
	ctx context.Context,
	lease referenceContentCleanupLease,
) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin reference world cleanup: %w", err)
	}
	if err := lease.verify(ctx, tx); err != nil {
		_ = tx.Rollback(ctx)
		return err
	}
	removing := map[string]struct{}{lease.ReferenceID: {}}
	if err := cleanupReferenceWorldSourcesTx(ctx, tx, lease.ProjectID, removing); err != nil {
		_ = tx.Rollback(ctx)
		return fmt.Errorf("clear reference-derived world evidence: %w", err)
	}
	if err := cleanupReferenceConstitutionSourcesTx(ctx, tx, lease.ProjectID, removing); err != nil {
		_ = tx.Rollback(ctx)
		return fmt.Errorf("clear reference-derived constitution evidence: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit reference world cleanup: %w", err)
	}
	return nil
}

func (s *ReferenceService) cleanupReferenceGlossaryWithLease(
	ctx context.Context,
	lease referenceContentCleanupLease,
) error {
	if lease.ProjectID == "" {
		return nil
	}
	afterTerm, afterID := "", ""
	removing := map[string]struct{}{lease.ReferenceID: {}}
	for {
		var page []referenceGlossaryRow
		tx, err := s.db.Begin(ctx)
		if err != nil {
			return fmt.Errorf("begin reference glossary cleanup batch: %w", err)
		}
		if err := lease.verify(ctx, tx); err != nil {
			_ = tx.Rollback(ctx)
			return err
		}
		page, err = loadReferenceGlossaryPageTx(
			ctx, tx, lease.ProjectID, afterTerm, afterID, referenceContentCleanupBatchSize,
		)
		if err == nil {
			rows := make(map[string]referenceGlossaryRow, len(page))
			for _, row := range page {
				rows[row.Term] = row
			}
			err = cleanupReferenceGlossaryRowsTx(ctx, tx, lease.ProjectID, rows, removing)
		}
		if err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("clear reference-derived glossary batch: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("commit reference glossary cleanup batch: %w", err)
		}
		if len(page) == 0 {
			return nil
		}
		last := page[len(page)-1]
		afterTerm, afterID = last.Term, last.ID
	}
}

// clearReferenceContentInBatches removes only material whose authority belongs
// to the reference. The reference remains non-readable under its cleanup lease,
// so callers can safely commit each bounded batch independently.
func (s *ReferenceService) clearReferenceContentInBatches(
	ctx context.Context,
	lease referenceContentCleanupLease,
) error {
	if err := s.deleteReferenceDerivedCharactersInBatches(ctx, lease); err != nil {
		return fmt.Errorf("clear reference-derived characters: %w", err)
	}
	if err := s.cleanupReferenceDerivedWorldWithLease(ctx, lease); err != nil {
		return err
	}

	targets := []referenceCleanupTarget{
		{Table: "reference_book_chapters", Predicate: "ref_id=$1", Args: []interface{}{lease.ReferenceID}},
		{Table: "reference_analysis_jobs", Predicate: "ref_id=$1", Args: []interface{}{lease.ReferenceID}},
	}
	if lease.ProjectID == "" {
		// Historical imports can predate project ownership. Match the old
		// deletion semantics exactly: their derived outlines and vectors are
		// project-less rather than rows with an empty project ID.
		targets = append(targets,
			referenceCleanupTarget{Table: "outlines", Predicate: "source_ref_id=$1", Args: []interface{}{lease.ReferenceID}},
			referenceCleanupTarget{Table: "vector_store", Predicate: "project_id IS NULL AND source_id=$1", Args: []interface{}{lease.ReferenceID}},
		)
	} else {
		targets = append(targets,
			referenceCleanupTarget{Table: "outlines", Predicate: "project_id=$1 AND source_ref_id=$2", Args: []interface{}{lease.ProjectID, lease.ReferenceID}},
			referenceCleanupTarget{Table: "vector_store", Predicate: "project_id=$1 AND source_id=$2", Args: []interface{}{lease.ProjectID, lease.ReferenceID}},
		)
	}
	plotTable := "plot_elements"
	if s.db.DriverName() == "postgres" {
		plotTable = "quarantine_zone.plot_elements"
	}
	targets = append(targets, referenceCleanupTarget{
		Table: plotTable, Predicate: "material_id=$1", Args: []interface{}{lease.ReferenceID},
	})
	for _, target := range targets {
		if err := s.deleteReferenceRowsInBatches(ctx, lease, target); err != nil {
			return err
		}
	}
	return nil
}

// clearProjectReviewEvidenceInBatches only resets volume cleanup lifecycle
// state after a reference mutation. Review rows remain historical evidence: the
// preceding range invalidation fence already keeps stale short, long, and audit
// evidence out of current reads without updating every chapter JSON column.
// The content-cleanup lease remains held for every bounded transaction.
type projectReviewEvidenceLease interface {
	verify(context.Context, *database.Tx) error
}

func (s *ReferenceService) clearProjectReviewEvidenceInBatches(
	ctx context.Context,
	projectID string,
	lease projectReviewEvidenceLease,
) error {
	if projectID == "" {
		return nil
	}
	for {
		tx, err := s.db.Begin(ctx)
		if err != nil {
			return fmt.Errorf("begin project review cleanup batch: %w", err)
		}
		if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
			_ = tx.Rollback(ctx)
			return err
		}
		if err := lease.verify(ctx, tx); err != nil {
			_ = tx.Rollback(ctx)
			return err
		}

		clearedVolumes, err := tx.Exec(ctx,
			`UPDATE volumes
			 SET ai_cleanup_status='pending', ai_cleanup_task_id=NULL,
			     ai_cleanup_completed_at=NULL, ai_cleanup_stats='{}', updated_at=NOW()
			 WHERE id IN (
			   SELECT id FROM volumes
				 WHERE project_id=$1
			     AND (
			       COALESCE(ai_cleanup_status,'') <> 'pending'
			       OR ai_cleanup_task_id IS NOT NULL
			       OR ai_cleanup_completed_at IS NOT NULL
			       OR ai_cleanup_stats IS NULL
			       OR ai_cleanup_stats <> '{}'
			     )
			   ORDER BY id LIMIT $2
			)`, projectID, referenceContentCleanupBatchSize)
		if err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("clear volume AI cleanup batch: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("commit project review cleanup batch: %w", err)
		}
		if clearedVolumes.RowsAffected() == 0 {
			return nil
		}
	}
}

// invalidateProjectReviewEvidenceInBatches publishes a project-wide range
// fence before resetting dependent volume cleanup state. If a later batch is
// interrupted, readers already reject stale evidence and a retry can safely
// resume the bounded lifecycle reset without a project-sized transaction.
func (s *ReferenceService) invalidateProjectReviewEvidenceInBatches(
	ctx context.Context,
	projectID string,
	lease projectReviewEvidenceLease,
) error {
	if projectID == "" {
		return nil
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin project review revision invalidation: %w", err)
	}
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		_ = tx.Rollback(ctx)
		return err
	}
	if err := lease.verify(ctx, tx); err != nil {
		_ = tx.Rollback(ctx)
		return err
	}
	if err := advanceProjectReviewRevisions(ctx, tx, projectID); err != nil {
		_ = tx.Rollback(ctx)
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit project review revision invalidation: %w", err)
	}
	return s.clearProjectReviewEvidenceInBatches(ctx, projectID, lease)
}

func (s *ReferenceService) finalizeReferenceDeletion(
	ctx context.Context,
	lease referenceContentCleanupLease,
	filePaths []string,
) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin reference deletion finalization: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lease.verify(ctx, tx); err != nil {
		return err
	}
	var inUse bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM projects WHERE continuation_ref_id=$1)`, lease.ReferenceID,
	).Scan(&inUse); err != nil {
		return fmt.Errorf("check reference continuation before deletion: %w", err)
	}
	if inUse {
		return ErrReferenceInUse
	}
	deleted, err := tx.Exec(ctx, `DELETE FROM reference_materials WHERE id=$1 AND status='deleting'`, lease.ReferenceID)
	if err != nil {
		return fmt.Errorf("delete reference record: %w", err)
	}
	if deleted.RowsAffected() != 1 {
		return lease.lostError()
	}
	if err := queueManagedUploadCleanup(ctx, tx, lease.ProjectID, filePaths); err != nil {
		return err
	}
	if lease.ProjectID != "" {
		if _, err := queueExternalDataCleanup(ctx, tx, externalDataCleanupPayload{
			ProjectID: lease.ProjectID, SourceID: lease.ReferenceID, DeleteVector: true,
		}); err != nil {
			return err
		}
		if _, err := queueProjectGraphSyncLocked(ctx, tx, lease.ProjectID); err != nil {
			return fmt.Errorf("queue graph sync after reference deletion: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit reference deletion finalization: %w", err)
	}
	return nil
}
