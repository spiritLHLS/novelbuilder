package services

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
)

const (
	referenceBundleFailurePairBatchSize = (bulkWriteParameterLimit - 2) / 2
	referenceBundleFailureJobBatchSize  = (bulkWriteParameterLimit - 1) / 3
)

type referenceBundleFailureCleanupClaim struct {
	ProjectID    string
	ReferenceID  string
	CleanupToken string
}

func splitReferenceBundleImportItems(
	items []referenceBundleImportItem,
) (creating, replacing []referenceBundleImportItem) {
	creating = make([]referenceBundleImportItem, 0, len(items))
	replacing = make([]referenceBundleImportItem, 0, len(items))
	for _, item := range items {
		if item.Replacing {
			replacing = append(replacing, item)
		} else {
			creating = append(creating, item)
		}
	}
	return creating, replacing
}

func referenceBundleItemPairPredicate(
	items []referenceBundleImportItem,
	firstParameter int,
) (string, []interface{}) {
	clauses := make([]string, 0, len(items))
	args := make([]interface{}, 0, len(items)*2)
	for _, item := range items {
		refParameter := firstParameter + len(args)
		tokenParameter := refParameter + 1
		clauses = append(clauses, fmt.Sprintf(
			"(id=$%d AND import_token=$%d)", refParameter, tokenParameter,
		))
		args = append(args, item.RefID, item.Token)
	}
	return strings.Join(clauses, " OR "), args
}

func failCreatedReferenceBundleItemsTx(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
	items []referenceBundleImportItem,
) error {
	for start := 0; start < len(items); start += referenceBundleFailurePairBatchSize {
		end := min(len(items), start+referenceBundleFailurePairBatchSize)
		predicate, pairArgs := referenceBundleItemPairPredicate(items[start:end], 2)
		args := append([]interface{}{projectID}, pairArgs...)
		if _, err := tx.Exec(ctx,
			`UPDATE reference_materials
			 SET status='import_failed', fetch_status='failed',
			     fetch_error='导入未完成，请重新覆盖导入',
			     analysis_job_id=NULL, analysis_task_id=NULL,
			     import_previous_file_path='', import_replacing=FALSE,
			     import_token=NULL, import_started_at=NULL
			 WHERE project_id=$1 AND status='importing' AND (`+predicate+`)`,
			args...,
		); err != nil {
			return fmt.Errorf("mark created reference imports failed: %w", err)
		}
	}
	return nil
}

func claimFailedReferenceBundleReplacementsTx(
	ctx context.Context,
	tx *database.Tx,
	projectID, cleanupToken string,
	items []referenceBundleImportItem,
) ([]string, error) {
	claimed := make([]string, 0, len(items))
	for start := 0; start < len(items); start += referenceBundleFailurePairBatchSize {
		end := min(len(items), start+referenceBundleFailurePairBatchSize)
		predicate, pairArgs := referenceBundleItemPairPredicate(items[start:end], 3)
		args := append([]interface{}{projectID, cleanupToken}, pairArgs...)
		rows, err := tx.Query(ctx,
			`UPDATE reference_materials
			 SET status='import_failed', fetch_status='failed',
			     fetch_error='导入未完成，请重新覆盖导入',
			     file_path=CASE WHEN COALESCE(import_previous_file_path, '') <> ''
			                    THEN import_previous_file_path ELSE file_path END,
			     analysis_job_id=NULL, analysis_task_id=NULL,
			     import_previous_file_path='', import_token=NULL, import_started_at=NULL,
			     content_cleanup_token=$2, content_cleanup_started_at=NOW()
			 WHERE project_id=$1 AND status='importing' AND import_replacing=TRUE
			   AND (`+predicate+`)
			 RETURNING id`, args...)
		if err != nil {
			return nil, fmt.Errorf("claim failed reference replacements: %w", err)
		}
		for rows.Next() {
			var referenceID string
			if err := rows.Scan(&referenceID); err != nil {
				rows.Close()
				return nil, fmt.Errorf("scan failed reference replacement claim: %w", err)
			}
			claimed = append(claimed, referenceID)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("iterate failed reference replacement claims: %w", err)
		}
		rows.Close()
	}
	return claimed, nil
}

func deleteStagedReferenceBundleAnalysisJobsTx(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
	items []referenceBundleImportItem,
) error {
	withAnalysis := make([]referenceBundleImportItem, 0, len(items))
	for _, item := range items {
		if item.AnalysisJobID != nil {
			withAnalysis = append(withAnalysis, item)
		}
	}
	for start := 0; start < len(withAnalysis); start += referenceBundleFailureJobBatchSize {
		end := min(len(withAnalysis), start+referenceBundleFailureJobBatchSize)
		clauses := make([]string, 0, end-start)
		args := []interface{}{projectID}
		for _, item := range withAnalysis[start:end] {
			jobParameter := len(args) + 1
			refParameter := jobParameter + 1
			tokenParameter := refParameter + 1
			clauses = append(clauses, fmt.Sprintf(
				"(id=$%d AND ref_id=$%d AND import_token=$%d)",
				jobParameter, refParameter, tokenParameter,
			))
			args = append(args, *item.AnalysisJobID, item.RefID, item.Token)
		}
		if _, err := tx.Exec(ctx,
			`DELETE FROM reference_analysis_jobs
			 WHERE project_id=$1 AND (`+strings.Join(clauses, " OR ")+`)`, args...,
		); err != nil {
			return fmt.Errorf("delete staged imported reference analyses: %w", err)
		}
	}
	return nil
}

func (s *ReferenceService) finalizeFailedReferenceBundleCleanup(
	ctx context.Context,
	projectID, cleanupToken string,
	referenceIDs []string,
) error {
	if len(referenceIDs) == 0 {
		return nil
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin failed reference replacement finalization: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return err
	}
	updated, err := tx.Exec(ctx,
		`UPDATE reference_materials
		 SET content_cleanup_token=NULL, content_cleanup_started_at=NULL,
		     import_replacing=FALSE
		 WHERE project_id=$1 AND id=ANY($2::uuid[]) AND status='import_failed'
		   AND content_cleanup_token=$3`,
		projectID, referenceIDs, cleanupToken,
	)
	if err != nil {
		return fmt.Errorf("finalize failed reference replacements: %w", err)
	}
	if updated.RowsAffected() != int64(len(referenceIDs)) {
		return ErrReferenceBundleImportLeaseLost
	}
	if _, err := queueProjectRAGRebuildAfterMutation(ctx, tx, projectID); err != nil {
		return fmt.Errorf("queue RAG repair after failed reference replacement: %w", err)
	}
	if _, err := queueProjectGraphSyncLocked(ctx, tx, projectID); err != nil {
		return fmt.Errorf("queue graph repair after failed reference replacement: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit failed reference replacement finalization: %w", err)
	}
	return nil
}

func (s *ReferenceService) finishFailedReferenceBundleCleanup(
	ctx context.Context,
	projectID, cleanupToken string,
	referenceIDs []string,
) error {
	for _, referenceID := range referenceIDs {
		lease := referenceContentCleanupLease{
			ProjectID: projectID, ReferenceID: referenceID,
			ExpectedStatus: "import_failed", ContentCleanupToken: cleanupToken,
		}
		if err := s.clearReferenceContentInBatches(ctx, lease); err != nil {
			return fmt.Errorf("clear failed reference replacement %s: %w", referenceID, err)
		}
	}
	return s.finalizeFailedReferenceBundleCleanup(ctx, projectID, cleanupToken, referenceIDs)
}

func (s *ReferenceService) failReferenceBundleImport(
	ctx context.Context,
	projectID string,
	plan referenceBundleImportPlan,
) error {
	if len(plan.Items) == 0 {
		return nil
	}
	creating, replacing := splitReferenceBundleImportItems(plan.Items)
	cleanupToken := uuid.NewString()

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin reference bundle failure settlement: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return err
	}
	claimed, err := claimFailedReferenceBundleReplacementsTx(
		ctx, tx, projectID, cleanupToken, replacing,
	)
	if err != nil {
		return err
	}
	if err := failCreatedReferenceBundleItemsTx(ctx, tx, projectID, creating); err != nil {
		return err
	}
	if err := deleteStagedReferenceBundleAnalysisJobsTx(ctx, tx, projectID, plan.Items); err != nil {
		return err
	}
	if len(claimed) > 0 {
		// A rebuild queued during preparation can finish before bounded derived
		// cleanup. Advance the source fence now and once more at finalization so
		// neither an old nor an in-cleanup snapshot can become authoritative.
		if _, err := queueProjectRAGRebuildAfterMutation(ctx, tx, projectID); err != nil {
			return fmt.Errorf("fence RAG for failed reference replacement: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit reference bundle failure settlement: %w", err)
	}
	return s.finishFailedReferenceBundleCleanup(ctx, projectID, cleanupToken, claimed)
}
