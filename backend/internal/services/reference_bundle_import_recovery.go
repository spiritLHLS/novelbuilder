package services

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
)

// Keep restart recovery bounded. A failed bulk import must not turn startup
// into a long transaction or block unrelated projects behind one source book.
const referenceBundleImportRecoveryBatchSize = 64

type referenceBundleImportRecoveryLease struct {
	ProjectID   string
	ReferenceID string
	ImportToken string
	Replacing   bool
}

// RecoverReferenceBundleImports marks imports whose heartbeat has expired as
// failed. Partial create-only uploads retain their hidden chapter evidence for
// overwrite retries. Replacements finish removing old and partially staged
// source data under a durable cleanup lease before project generation resumes.
func (s *ReferenceService) RecoverReferenceBundleImports(ctx context.Context) error {
	if err := s.recoverFailedReferenceBundleCleanups(ctx); err != nil {
		return err
	}
	lastReferenceID := ""
	for {
		nextReferenceID, count, err := s.recoverReferenceBundleImportBatch(ctx, lastReferenceID)
		if err != nil {
			return err
		}
		if count == 0 {
			return nil
		}
		lastReferenceID = nextReferenceID
	}
}

func (s *ReferenceService) recoverReferenceBundleImportBatch(
	ctx context.Context,
	afterReferenceID string,
) (string, int, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return "", 0, fmt.Errorf("begin reference bundle import recovery batch: %w", err)
	}
	defer tx.Rollback(ctx)

	cutoff := time.Now().UTC().Add(-referenceBundleImportLease)
	statement := `SELECT reference.id,reference.project_id,reference.import_token,reference.import_replacing
		 FROM reference_materials reference
		 WHERE reference.project_id IS NOT NULL
		   AND reference.status='importing'
		   AND reference.import_token IS NOT NULL
		   AND (reference.import_started_at IS NULL OR reference.import_started_at < $1)`
	args := []interface{}{cutoff}
	if afterReferenceID != "" {
		args = append(args, afterReferenceID)
		statement += fmt.Sprintf(" AND reference.id>$%d", len(args))
	}
	args = append(args, referenceBundleImportRecoveryBatchSize)
	statement += fmt.Sprintf(" ORDER BY reference.id LIMIT $%d", len(args))
	rows, err := tx.Query(ctx, statement, args...)
	if err != nil {
		return "", 0, fmt.Errorf("list expired reference bundle imports: %w", err)
	}
	defer rows.Close()

	candidates := make([]referenceBundleImportRecoveryLease, 0, referenceBundleImportRecoveryBatchSize)
	for rows.Next() {
		var lease referenceBundleImportRecoveryLease
		if err := rows.Scan(&lease.ReferenceID, &lease.ProjectID, &lease.ImportToken, &lease.Replacing); err != nil {
			return "", 0, fmt.Errorf("scan expired reference bundle import: %w", err)
		}
		candidates = append(candidates, lease)
	}
	if err := rows.Err(); err != nil {
		return "", 0, fmt.Errorf("iterate expired reference bundle imports: %w", err)
	}
	if len(candidates) == 0 {
		if err := tx.Commit(ctx); err != nil {
			return "", 0, fmt.Errorf("commit empty reference bundle import recovery batch: %w", err)
		}
		return "", 0, nil
	}
	rows.Close()

	// The candidate read is only a snapshot. Reacquire the normal project lock
	// before locking sources so a concurrent project lifecycle transition or new
	// import cannot be overwritten by the recovery pass.
	projectIDs := referenceBundleRecoveryProjectIDs(candidates)
	allowedProjects, err := lockReferenceBundleRecoveryProjectsTx(ctx, tx, projectIDs)
	if err != nil {
		return "", 0, err
	}
	recoverable := make([]referenceBundleImportRecoveryLease, 0, len(candidates))
	for _, candidate := range candidates {
		if _, allowed := allowedProjects[candidate.ProjectID]; allowed {
			recoverable = append(recoverable, candidate)
		}
	}
	locked, err := lockExpiredReferenceBundleImportLeasesTx(ctx, tx, recoverable, cutoff)
	if err != nil {
		return "", 0, err
	}
	cleanupClaims, err := failExpiredReferenceBundleImportsTx(ctx, tx, locked)
	if err != nil {
		return "", 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", 0, fmt.Errorf("commit reference bundle import recovery batch: %w", err)
	}
	if err := s.finishReferenceBundleFailureCleanupClaims(ctx, cleanupClaims); err != nil {
		return "", 0, err
	}
	return candidates[len(candidates)-1].ReferenceID, len(candidates), nil
}

// Recovery is lifecycle-independent: a terminated, archived, or cancelled
// project can later be resumed and must not retain an invisible importing row
// forever. Only a project actively being deleted is skipped. Project lifecycle
// transitions use the same row lock, so this decision remains stable until the
// recovery batch commits.
func lockReferenceBundleRecoveryProjectsTx(
	ctx context.Context,
	tx *database.Tx,
	projectIDs []string,
) (map[string]struct{}, error) {
	allowed := make(map[string]struct{}, len(projectIDs))
	if len(projectIDs) == 0 {
		return allowed, nil
	}
	rows, err := tx.Query(ctx,
		`SELECT CAST(id AS TEXT),COALESCE(status,'draft')
		 FROM projects WHERE id=ANY($1::uuid[]) ORDER BY id FOR UPDATE`, projectIDs,
	)
	if err != nil {
		return nil, fmt.Errorf("lock reference bundle recovery projects: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var projectID, status string
		if err := rows.Scan(&projectID, &status); err != nil {
			return nil, fmt.Errorf("scan reference bundle recovery project: %w", err)
		}
		if status != "deleting" {
			allowed[projectID] = struct{}{}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate reference bundle recovery projects: %w", err)
	}
	return allowed, nil
}

func referenceBundleRecoveryProjectIDs(leases []referenceBundleImportRecoveryLease) []string {
	unique := make(map[string]struct{}, len(leases))
	for _, lease := range leases {
		if lease.ProjectID != "" {
			unique[lease.ProjectID] = struct{}{}
		}
	}
	ids := make([]string, 0, len(unique))
	for id := range unique {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func lockExpiredReferenceBundleImportLeasesTx(
	ctx context.Context,
	tx *database.Tx,
	candidates []referenceBundleImportRecoveryLease,
	cutoff time.Time,
) ([]referenceBundleImportRecoveryLease, error) {
	if len(candidates) == 0 {
		return nil, nil
	}
	expected := make(map[string]referenceBundleImportRecoveryLease, len(candidates))
	args := make([]interface{}, 0, len(candidates)+1)
	placeholders := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		expected[candidate.ReferenceID] = candidate
		args = append(args, candidate.ReferenceID)
		placeholders = append(placeholders, fmt.Sprintf("$%d", len(args)))
	}
	args = append(args, cutoff)
	rows, err := tx.Query(ctx,
		`SELECT id,project_id,import_token,import_replacing FROM reference_materials
		 WHERE id IN (`+strings.Join(placeholders, ",")+`)
		   AND status='importing' AND import_token IS NOT NULL
		   AND (import_started_at IS NULL OR import_started_at < $`+fmt.Sprintf("%d", len(args))+`)
		 ORDER BY id FOR UPDATE`, args...)
	if err != nil {
		return nil, fmt.Errorf("lock expired reference bundle imports: %w", err)
	}
	defer rows.Close()
	locked := make([]referenceBundleImportRecoveryLease, 0, len(candidates))
	for rows.Next() {
		var lease referenceBundleImportRecoveryLease
		if err := rows.Scan(&lease.ReferenceID, &lease.ProjectID, &lease.ImportToken, &lease.Replacing); err != nil {
			return nil, fmt.Errorf("scan locked reference bundle import: %w", err)
		}
		if expectedLease, ok := expected[lease.ReferenceID]; ok &&
			expectedLease.ProjectID == lease.ProjectID && expectedLease.ImportToken == lease.ImportToken {
			locked = append(locked, lease)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate locked reference bundle imports: %w", err)
	}
	return locked, nil
}

func failExpiredReferenceBundleImportsTx(
	ctx context.Context,
	tx *database.Tx,
	leases []referenceBundleImportRecoveryLease,
) ([]referenceBundleFailureCleanupClaim, error) {
	if len(leases) == 0 {
		return nil, nil
	}
	byProject := make(map[string][]referenceBundleImportRecoveryLease)
	for _, lease := range leases {
		byProject[lease.ProjectID] = append(byProject[lease.ProjectID], lease)
	}
	projectIDs := make([]string, 0, len(byProject))
	for projectID := range byProject {
		projectIDs = append(projectIDs, projectID)
	}
	sort.Strings(projectIDs)

	claims := make([]referenceBundleFailureCleanupClaim, 0, len(leases))
	for _, projectID := range projectIDs {
		projectLeases := byProject[projectID]
		items := make([]referenceBundleImportItem, 0, len(projectLeases))
		for _, lease := range projectLeases {
			items = append(items, referenceBundleImportItem{
				RefID: lease.ReferenceID, Token: lease.ImportToken, Replacing: lease.Replacing,
			})
		}
		creating, replacing := splitReferenceBundleImportItems(items)
		cleanupToken := uuid.NewString()
		claimedIDs, err := claimFailedReferenceBundleReplacementsTx(
			ctx, tx, projectID, cleanupToken, replacing,
		)
		if err != nil {
			return nil, err
		}
		if err := failCreatedReferenceBundleItemsTx(ctx, tx, projectID, creating); err != nil {
			return nil, err
		}
		if err := deleteExpiredReferenceBundleAnalysisJobsTx(ctx, tx, projectID, projectLeases); err != nil {
			return nil, err
		}
		if len(claimedIDs) > 0 {
			if _, err := queueProjectRAGRebuildAfterMutation(ctx, tx, projectID); err != nil {
				return nil, fmt.Errorf("fence RAG during expired reference replacement recovery: %w", err)
			}
		}
		for _, referenceID := range claimedIDs {
			claims = append(claims, referenceBundleFailureCleanupClaim{
				ProjectID: projectID, ReferenceID: referenceID, CleanupToken: cleanupToken,
			})
		}
	}
	return claims, nil
}

func deleteExpiredReferenceBundleAnalysisJobsTx(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
	leases []referenceBundleImportRecoveryLease,
) error {
	const batchSize = (bulkWriteParameterLimit - 1) / 2
	for start := 0; start < len(leases); start += batchSize {
		end := min(len(leases), start+batchSize)
		clauses := make([]string, 0, end-start)
		args := []interface{}{projectID}
		for _, lease := range leases[start:end] {
			refParameter := len(args) + 1
			tokenParameter := refParameter + 1
			clauses = append(clauses, fmt.Sprintf(
				"(ref_id=$%d AND import_token=$%d)", refParameter, tokenParameter,
			))
			args = append(args, lease.ReferenceID, lease.ImportToken)
		}
		if _, err := tx.Exec(ctx,
			`DELETE FROM reference_analysis_jobs
			 WHERE project_id=$1 AND (`+strings.Join(clauses, " OR ")+`)`, args...,
		); err != nil {
			return fmt.Errorf("delete expired staged reference analyses: %w", err)
		}
	}
	return nil
}

func (s *ReferenceService) finishReferenceBundleFailureCleanupClaims(
	ctx context.Context,
	claims []referenceBundleFailureCleanupClaim,
) error {
	type groupKey struct {
		ProjectID    string
		CleanupToken string
	}
	grouped := make(map[groupKey][]string)
	for _, claim := range claims {
		key := groupKey{ProjectID: claim.ProjectID, CleanupToken: claim.CleanupToken}
		grouped[key] = append(grouped[key], claim.ReferenceID)
	}
	keys := make([]groupKey, 0, len(grouped))
	for key := range grouped {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].ProjectID == keys[j].ProjectID {
			return keys[i].CleanupToken < keys[j].CleanupToken
		}
		return keys[i].ProjectID < keys[j].ProjectID
	})
	for _, key := range keys {
		if err := s.finishFailedReferenceBundleCleanup(
			ctx, key.ProjectID, key.CleanupToken, grouped[key],
		); err != nil {
			return err
		}
	}
	return nil
}

func (s *ReferenceService) recoverFailedReferenceBundleCleanups(ctx context.Context) error {
	lastReferenceID := ""
	for {
		statement := `SELECT reference.id,reference.project_id,reference.content_cleanup_token
			 FROM reference_materials reference
			 JOIN projects project ON project.id=reference.project_id
			 WHERE reference.status='import_failed' AND reference.import_replacing=TRUE
			   AND reference.content_cleanup_token IS NOT NULL
			   AND COALESCE(project.status,'draft')<>'deleting'`
		args := make([]interface{}, 0, 2)
		if lastReferenceID != "" {
			args = append(args, lastReferenceID)
			statement += fmt.Sprintf(" AND reference.id>$%d", len(args))
		}
		args = append(args, referenceBundleImportRecoveryBatchSize)
		statement += fmt.Sprintf(" ORDER BY reference.id LIMIT $%d", len(args))
		rows, err := s.db.Query(ctx, statement, args...)
		if err != nil {
			return fmt.Errorf("list failed reference replacement cleanups: %w", err)
		}
		claims := make([]referenceBundleFailureCleanupClaim, 0, referenceBundleImportRecoveryBatchSize)
		for rows.Next() {
			var claim referenceBundleFailureCleanupClaim
			if err := rows.Scan(&claim.ReferenceID, &claim.ProjectID, &claim.CleanupToken); err != nil {
				rows.Close()
				return fmt.Errorf("scan failed reference replacement cleanup: %w", err)
			}
			claims = append(claims, claim)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("iterate failed reference replacement cleanups: %w", err)
		}
		rows.Close()
		if len(claims) == 0 {
			return nil
		}
		if err := s.finishReferenceBundleFailureCleanupClaims(ctx, claims); err != nil {
			return err
		}
		lastReferenceID = claims[len(claims)-1].ReferenceID
	}
}
