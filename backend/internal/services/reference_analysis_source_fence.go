package services

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/novelbuilder/backend/internal/database"
)

// ErrReferenceSourceIncomplete means a downloaded reference cannot yet be
// treated as a complete source of canon. A local uploaded file is authoritative
// on its own; downloaded sources must prove that every requested chapter is
// present before they can enter analysis or retrieval.
var ErrReferenceSourceIncomplete = errors.New("reference source is incomplete")

type referenceAnalysisSourceState struct {
	filePath     string
	fetchStatus  string
	fetchDone    int
	fetchTotal   int
	fetchSite    string
	fetchBookID  string
	chapterCount int
}

// ValidateReferenceAnalysisSource performs the same short, locked check used by
// analysis enqueue and execution paths. It intentionally does not read a local
// file: callers can run in a different container namespace, and getFullText
// performs the actual file read immediately before analysis.
func (s *ReferenceService) ValidateReferenceAnalysisSource(ctx context.Context, projectID, refID string) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("reference service is not configured")
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin reference source validation: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := validateReferenceAnalysisSourceTx(ctx, tx, projectID, refID); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit reference source validation: %w", err)
	}
	return nil
}

// validateReferenceAnalysisSourceTx is deliberately one material row read plus
// one correlated count. It is safe to use while a project/reference mutation is
// already locked and avoids an application-level N+1 over source chapters.
func validateReferenceAnalysisSourceTx(ctx context.Context, tx *database.Tx, projectID, refID string) error {
	var state referenceAnalysisSourceState
	if err := tx.QueryRow(ctx,
		`SELECT COALESCE(TRIM(reference.file_path), ''),
		        COALESCE(reference.fetch_status, 'none'),
		        COALESCE(reference.fetch_done, 0),
		        COALESCE(reference.fetch_total, 0),
		        COALESCE(TRIM(reference.fetch_site), ''),
		        COALESCE(TRIM(reference.fetch_book_id), ''),
		        (SELECT COUNT(*)
		           FROM reference_book_chapters chapter
		          WHERE chapter.ref_id=reference.id AND NOT chapter.is_deleted)
		 FROM reference_materials reference
		 WHERE reference.id=$1 AND reference.project_id=$2
		 FOR UPDATE`, refID, projectID,
	).Scan(&state.filePath, &state.fetchStatus, &state.fetchDone, &state.fetchTotal,
		&state.fetchSite, &state.fetchBookID, &state.chapterCount); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return fmt.Errorf("reference does not belong to project")
		}
		return fmt.Errorf("load reference source state: %w", err)
	}

	state.fetchStatus = strings.ToLower(strings.TrimSpace(state.fetchStatus))
	// Local uploads and imported chapter bundles do not carry downloader
	// progress. Either a materialized file or at least one durable chapter is a
	// valid source for analysis. Download flows carry progress/source identity
	// and must prove the complete chapter set below.
	if !referenceSourceUsesDurableChapters(state) {
		if state.filePath != "" || state.chapterCount > 0 {
			return nil
		}
		return fmt.Errorf("%w: no local file or durable chapters", ErrReferenceSourceIncomplete)
	}
	if state.fetchStatus != "completed" || state.fetchTotal <= 0 || state.fetchDone != state.fetchTotal || state.chapterCount != state.fetchTotal {
		return fmt.Errorf("%w: status=%q, durable chapters=%d, progress=%d/%d",
			ErrReferenceSourceIncomplete, state.fetchStatus, state.chapterCount, state.fetchDone, state.fetchTotal)
	}
	return nil
}

func referenceSourceUsesDurableChapters(state referenceAnalysisSourceState) bool {
	status := strings.ToLower(strings.TrimSpace(state.fetchStatus))
	return state.fetchTotal > 0 || state.fetchDone > 0 ||
		state.fetchSite != "" || state.fetchBookID != "" ||
		(status != "" && status != "none")
}

// referenceSourceIncompleteTaskError keeps a deep-analysis task paused instead
// of spending finite retries on a source that must be completed or repaired by
// a separate download/import operation.
type referenceSourceIncompleteTaskError struct{ cause error }

func (e referenceSourceIncompleteTaskError) Error() string          { return e.cause.Error() }
func (e referenceSourceIncompleteTaskError) Unwrap() error          { return e.cause }
func (referenceSourceIncompleteTaskError) PauseTaskOnFailure() bool { return true }

func pauseForReferenceSource(err error) error {
	if err == nil || !errors.Is(err, ErrReferenceSourceIncomplete) {
		return err
	}
	return referenceSourceIncompleteTaskError{cause: err}
}

// completedReferenceSourcePredicate is shared by all RAG read paths. The
// `r` alias is intentionally fixed so finished-but-corrupt downloaded sources
// cannot publish or remain visible merely because their material status says
// completed. This is one SQL predicate, not a query per reference.
const completedReferenceSourcePredicate = `(
	(
		COALESCE(r.fetch_status, 'none') IN ('', 'none')
		AND COALESCE(r.fetch_done, 0) = 0
		AND COALESCE(r.fetch_total, 0) = 0
		AND TRIM(COALESCE(r.fetch_site, '')) = ''
		AND TRIM(COALESCE(r.fetch_book_id, '')) = ''
	)
	OR (
		COALESCE(r.fetch_status, 'none')='completed'
		AND COALESCE(r.fetch_total, 0)>0
		AND COALESCE(r.fetch_done, 0)=COALESCE(r.fetch_total, 0)
		AND (SELECT COUNT(*) FROM reference_book_chapters source_chapter
		     WHERE source_chapter.ref_id=r.id AND NOT source_chapter.is_deleted)=COALESCE(r.fetch_total, 0)
	)
)`

// CompletedReferenceSourceIDs returns the source identities that are safe to
// use as project canon. Callers that already loaded a larger material list can
// filter it in memory with this one bounded query instead of validating each
// reference separately.
func (s *ReferenceService) CompletedReferenceSourceIDs(ctx context.Context, projectID string) (map[string]struct{}, error) {
	visible := make(map[string]struct{})
	if s == nil || s.db == nil || strings.TrimSpace(projectID) == "" {
		return visible, nil
	}
	rows, err := s.db.Query(ctx,
		`SELECT r.id::text
		 FROM reference_materials r
		 WHERE r.project_id=$1 AND r.status='completed'
		   AND `+completedReferenceSourcePredicate+`
		 ORDER BY r.id`, projectID)
	if err != nil {
		return nil, fmt.Errorf("load complete reference sources: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan complete reference source: %w", err)
		}
		visible[strings.TrimSpace(id)] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate complete reference sources: %w", err)
	}
	return visible, nil
}
