package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
)

var (
	ErrInvalidReferenceDownload = errors.New("invalid reference download request")
	referenceDownloadSiteRE     = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
)

const (
	maxReferenceDownloadChapters       = 5_000
	maxReferenceDownloadChapterIDRunes = 500
	maxReferenceFetchSiteRunes         = 100
	maxReferenceFetchBookIDRunes       = 500
)

type referenceDownloadTaskInput struct {
	Title      string
	Author     string
	Genre      string
	Site       string
	BookID     string
	ChapterIDs []string
}

func normalizeReferenceDownloadTaskInput(
	title, author, genre, site, bookID string,
	chapterIDs []string,
) (referenceDownloadTaskInput, error) {
	input := referenceDownloadTaskInput{
		Title: strings.TrimSpace(title), Author: strings.TrimSpace(author),
		Genre: strings.TrimSpace(genre), Site: strings.TrimSpace(site),
		BookID: strings.TrimSpace(bookID),
	}
	checks := []struct {
		field    string
		value    string
		maxRunes int
		required bool
	}{
		{"title", input.Title, maxReferenceTitleRunes, true},
		{"author", input.Author, maxReferenceAuthorRunes, false},
		{"genre", input.Genre, maxReferenceGenreRunes, false},
		{"site", input.Site, maxReferenceFetchSiteRunes, true},
		{"book_id", input.BookID, maxReferenceFetchBookIDRunes, true},
	}
	for _, check := range checks {
		if err := validateReferenceString(check.field, check.value, check.maxRunes, check.required); err != nil {
			return referenceDownloadTaskInput{}, fmt.Errorf("%w: %v", ErrInvalidReferenceDownload, err)
		}
	}
	if !referenceDownloadSiteRE.MatchString(input.Site) {
		return referenceDownloadTaskInput{}, fmt.Errorf("%w: site contains unsupported characters", ErrInvalidReferenceDownload)
	}
	if len(chapterIDs) == 0 || len(chapterIDs) > maxReferenceDownloadChapters {
		return referenceDownloadTaskInput{}, fmt.Errorf("%w: chapter_ids must contain 1-%d entries", ErrInvalidReferenceDownload, maxReferenceDownloadChapters)
	}
	input.ChapterIDs = make([]string, len(chapterIDs))
	seen := make(map[string]struct{}, len(chapterIDs))
	for index, rawID := range chapterIDs {
		chapterID := strings.TrimSpace(rawID)
		if err := validateReferenceString("chapter_id", chapterID, maxReferenceDownloadChapterIDRunes, true); err != nil {
			return referenceDownloadTaskInput{}, fmt.Errorf("%w: %v", ErrInvalidReferenceDownload, err)
		}
		if _, duplicate := seen[chapterID]; duplicate {
			return referenceDownloadTaskInput{}, fmt.Errorf("%w: chapter_ids must not contain duplicates", ErrInvalidReferenceDownload)
		}
		seen[chapterID] = struct{}{}
		input.ChapterIDs[index] = chapterID
	}
	return input, nil
}

// CreateDownloadTask persists the reference and queue item atomically so a
// browser disconnect cannot leave an invisible download behind.
func (s *ReferenceService) CreateDownloadTask(ctx context.Context,
	projectID, title, author, genre, site, bookID string, chapterIDs []string,
) (*models.ReferenceMaterial, string, error) {
	input, err := normalizeReferenceDownloadTaskInput(title, author, genre, site, bookID, chapterIDs)
	if err != nil {
		return nil, "", err
	}
	title, author, genre = input.Title, input.Author, input.Genre
	site, bookID, chapterIDs = input.Site, input.BookID, input.ChapterIDs
	chapterIDsJSON, err := json.Marshal(chapterIDs)
	if err != nil {
		return nil, "", fmt.Errorf("encode reference chapter selection: %w", err)
	}
	refID := uuid.New().String()
	taskID := uuid.New().String()
	contentRevision := newReferenceContentRevision()
	payload, err := json.Marshal(map[string]interface{}{
		"ref_id": refID, "site": site, "book_id": bookID,
		"title": title, "author": author, "chapter_ids": chapterIDs,
	})
	if err != nil {
		return nil, "", fmt.Errorf("encode reference download task: %w", err)
	}
	if err := validateTaskPayloadForPersistence(payload); err != nil {
		return nil, "", err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("begin reference download task: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockProjectForTaskEnqueue(ctx, tx, projectID); err != nil {
		return nil, "", err
	}

	var ref models.ReferenceMaterial
	err = tx.QueryRow(ctx,
		`INSERT INTO reference_materials
			   (id, project_id, title, author, genre, fetch_status, fetch_total, fetch_done,
			    fetch_site, fetch_book_id, fetch_chapter_ids, fetch_task_id, content_revision, status, created_at)
			 VALUES ($1,$2,$3,$4,$5,'downloading',$6,0,$7,$8,$9,$10,$11,'pending',NOW())
		 RETURNING id, project_id, title, author, genre,
		           COALESCE(file_path,''), COALESCE(source_url,''), status,
		           fetch_status, fetch_done, fetch_total,
		           COALESCE(fetch_error,''), COALESCE(fetch_site,''), COALESCE(fetch_book_id,''),
		           COALESCE(fetch_chapter_ids,'[]'::jsonb), created_at`,
		refID, projectID, title, author, genre,
		len(chapterIDs), site, bookID, chapterIDsJSON, taskID, contentRevision,
	).Scan(
		&ref.ID, &ref.ProjectID, &ref.Title, &ref.Author, &ref.Genre,
		&ref.FilePath, &ref.SourceURL, &ref.Status,
		&ref.FetchStatus, &ref.FetchDone, &ref.FetchTotal,
		&ref.FetchError, &ref.FetchSite, &ref.FetchBookID,
		&ref.FetchChapterIDs, &ref.CreatedAt,
	)
	if err != nil {
		return nil, "", fmt.Errorf("create reference download: %w", err)
	}
	now := time.Now().UTC()
	if _, err := tx.Exec(ctx,
		`INSERT INTO task_queue
		    (id, project_id, task_type, payload, status, priority, attempts, max_attempts,
		     scheduled_at, created_at, updated_at)
		 VALUES ($1,$2,'reference_fetch_import',$3,'pending',6,0,3,$4,$4,$4)`,
		taskID, projectID, payload, now); err != nil {
		return nil, "", fmt.Errorf("enqueue reference download: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, "", fmt.Errorf("commit reference download task: %w", err)
	}
	return &ref, taskID, nil
}

// QueueDownloadResume atomically replaces a terminal download task. If the
// current task is still active it returns that task id without creating a
// duplicate queue item.
func (s *ReferenceService) QueueDownloadResume(ctx context.Context, ref *models.ReferenceMaterial, remaining []string, downloaded int) (string, bool, error) {
	if ref == nil || ref.ID == "" || ref.ProjectID == "" || len(remaining) == 0 {
		return "", false, fmt.Errorf("reference and remaining chapters are required")
	}
	input, err := normalizeReferenceDownloadTaskInput(
		ref.Title, ref.Author, ref.Genre, ref.FetchSite, ref.FetchBookID, remaining,
	)
	if err != nil {
		return "", false, err
	}
	if downloaded < 0 || downloaded+len(input.ChapterIDs) != ref.FetchTotal {
		return "", false, fmt.Errorf("%w: resume progress does not match the original chapter total", ErrInvalidReferenceDownload)
	}
	remaining = input.ChapterIDs
	taskID := uuid.New().String()
	payload, err := json.Marshal(map[string]interface{}{
		"ref_id": ref.ID, "site": ref.FetchSite, "book_id": ref.FetchBookID,
		"title": ref.Title, "author": ref.Author, "chapter_ids": remaining,
	})
	if err != nil {
		return "", false, fmt.Errorf("encode reference resume task: %w", err)
	}
	if err := validateTaskPayloadForPersistence(payload); err != nil {
		return "", false, err
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return "", false, fmt.Errorf("begin reference resume task: %w", err)
	}
	defer tx.Rollback(ctx)
	projectID, err := lockReferenceProjectByReference(ctx, tx, ref.ID)
	if err != nil {
		return "", false, fmt.Errorf("lock reference resume: %w", err)
	}
	if projectID != ref.ProjectID {
		return "", false, fmt.Errorf("reference project changed before download resume")
	}
	if err := lockProjectForTaskEnqueue(ctx, tx, projectID); err != nil {
		return "", false, err
	}
	var currentTaskID, referenceStatus string
	var currentTotal int
	if err := tx.QueryRow(ctx,
		`SELECT COALESCE(fetch_task_id::text, ''), status, fetch_total
		 FROM reference_materials WHERE id=$1`, ref.ID,
	).Scan(&currentTaskID, &referenceStatus, &currentTotal); err != nil {
		return "", false, fmt.Errorf("load reference resume state: %w", err)
	}
	if referenceStatus == "deleting" || referenceStatus == "importing" || referenceStatus == "import_failed" {
		return "", false, ErrReferenceBusy
	}
	if downloaded < 0 || downloaded+len(remaining) != currentTotal {
		return "", false, fmt.Errorf("%w: current resume progress does not match the original chapter total", ErrInvalidReferenceDownload)
	}
	if currentTaskID != "" {
		var currentTaskStatus string
		if err := tx.QueryRow(ctx,
			`SELECT status FROM task_queue WHERE id=$1`, currentTaskID,
		).Scan(&currentTaskStatus); err != nil && !errors.Is(err, database.ErrNoRows) {
			return "", false, fmt.Errorf("load current reference download task: %w", err)
		}
		if currentTaskStatus == "pending" || currentTaskStatus == "running" {
			if _, err := tx.Exec(ctx,
				`UPDATE reference_materials
				 SET fetch_status='downloading', fetch_error='', fetch_done=$2
				 WHERE id=$1 AND status NOT IN ('deleting','importing','import_failed')`, ref.ID, downloaded,
			); err != nil {
				return "", false, fmt.Errorf("refresh active reference download state: %w", err)
			}
			if err := tx.Commit(ctx); err != nil {
				return "", false, fmt.Errorf("commit active reference resume check: %w", err)
			}
			return currentTaskID, true, nil
		}
		if currentTaskStatus == "paused" {
			updated, err := tx.Exec(ctx,
				`UPDATE task_queue
				 SET status='cancelled', error_message='superseded by reference resume',
				     completed_at=NOW(), updated_at=NOW()
				 WHERE id=$1 AND status='paused'`, currentTaskID)
			if err != nil {
				return "", false, fmt.Errorf("retire paused reference download task: %w", err)
			}
			if updated.RowsAffected() == 0 {
				return "", false, fmt.Errorf("reference download task changed while resuming")
			}
		}
	}
	claimed, err := tx.Exec(ctx,
		`UPDATE reference_materials
		 SET fetch_task_id=$2, fetch_status='downloading', fetch_error='', fetch_done=$3
		 WHERE id=$1 AND status NOT IN ('deleting','importing','import_failed')`, ref.ID, taskID, downloaded)
	if err != nil {
		return "", false, fmt.Errorf("claim reference resume: %w", err)
	}
	if claimed.RowsAffected() == 0 {
		return "", false, ErrReferenceBusy
	}

	now := time.Now().UTC()
	if _, err := tx.Exec(ctx,
		`INSERT INTO task_queue
		    (id, project_id, task_type, payload, status, priority, attempts, max_attempts,
		     scheduled_at, created_at, updated_at)
		 VALUES ($1,$2,'reference_fetch_import',$3,'pending',6,0,3,$4,$4,$4)`,
		taskID, projectID, payload, now); err != nil {
		return "", false, fmt.Errorf("enqueue reference resume: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return "", false, fmt.Errorf("commit reference resume task: %w", err)
	}
	return taskID, false, nil
}

func (s *ReferenceService) CountChapters(ctx context.Context, refID string) (int, error) {
	var count int
	if err := s.db.QueryRow(ctx,
		`SELECT COUNT(*) FROM reference_book_chapters WHERE ref_id=$1 AND NOT is_deleted`, refID).
		Scan(&count); err != nil {
		return 0, err
	}
	return count, nil
}

func (s *ReferenceService) MarkFetchComplete(ctx context.Context, id, filePath string, totalDownloaded int) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin reference download completion: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockReferenceFetchLease(ctx, tx, id); err != nil {
		return err
	}
	projectID, err := lockReferenceProjectByReference(ctx, tx, id)
	if err != nil {
		return err
	}
	var fetchTotal, storedCount int
	if err := tx.QueryRow(ctx,
		`SELECT fetch_total FROM reference_materials WHERE id=$1 AND status NOT IN ('deleting','importing','import_failed')`, id,
	).Scan(&fetchTotal); err != nil {
		return fmt.Errorf("load reference download total: %w", err)
	}
	if err := tx.QueryRow(ctx,
		`SELECT COUNT(*) FROM reference_book_chapters WHERE ref_id=$1 AND NOT is_deleted`, id,
	).Scan(&storedCount); err != nil {
		return fmt.Errorf("count reference download completion: %w", err)
	}
	if totalDownloaded != fetchTotal || storedCount != fetchTotal {
		return fmt.Errorf("%w: stored=%d reported=%d expected=%d",
			ErrInvalidReferenceDownload, storedCount, totalDownloaded, fetchTotal)
	}
	updated, err := tx.Exec(ctx,
		`UPDATE reference_materials
		 SET fetch_status='completed', fetch_done=$2, fetch_error='',
		     file_path=CASE WHEN $3 <> '' THEN $3 ELSE file_path END
		 WHERE id = $1 AND status NOT IN ('deleting','importing','import_failed') AND fetch_status='downloading'`,
		id, storedCount, filePath)
	if err != nil {
		return err
	}
	if updated.RowsAffected() == 0 {
		return database.ErrNoRows
	}
	if err := invalidateProjectNarrativeReviews(ctx, tx, projectID); err != nil {
		return fmt.Errorf("invalidate reviews after reference download: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit reference download completion: %w", err)
	}
	return nil
}

func (s *ReferenceService) MarkFetchFailed(ctx context.Context, id, errMsg string) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin reference download failure: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockReferenceFetchLease(ctx, tx, id); err != nil {
		return err
	}
	if _, err := lockReferenceProjectByReference(ctx, tx, id); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx,
		`UPDATE reference_materials SET fetch_status='failed', fetch_error=$2
		 WHERE id=$1 AND status NOT IN ('deleting','importing','import_failed') AND fetch_status='downloading'`,
		id, errMsg); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *ReferenceService) SetFetchStatus(ctx context.Context, id, status string) error {
	if status != "downloading" {
		return fmt.Errorf("unsupported direct fetch status transition %q", status)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin reference download start: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockReferenceFetchLease(ctx, tx, id); err != nil {
		return err
	}
	if _, err := lockReferenceProjectByReference(ctx, tx, id); err != nil {
		return err
	}
	updated, err := tx.Exec(ctx,
		`UPDATE reference_materials
		 SET fetch_status=$2,
		     fetch_error=CASE WHEN $2='downloading' THEN '' ELSE fetch_error END
		 WHERE id=$1 AND status NOT IN ('deleting','importing','import_failed') AND fetch_status IN ('downloading','failed')`,
		id, status)
	if err != nil {
		return err
	}
	if updated.RowsAffected() == 0 {
		return fmt.Errorf("reference download is not runnable")
	}
	return tx.Commit(ctx)
}

func (s *ReferenceService) ClaimAnalysis(ctx context.Context, id, projectID string) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin reference analysis claim: %w", err)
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
	if err := validateReferenceAnalysisSourceTx(ctx, tx, projectID, id); err != nil {
		return err
	}
	updated, err := tx.Exec(ctx,
		`UPDATE reference_materials SET status='analyzing'
		 WHERE id=$1 AND project_id=$2 AND status IN ('analyzing','failed')`,
		id, projectID)
	if err != nil {
		return err
	}
	if updated.RowsAffected() == 0 {
		return fmt.Errorf("reference analysis is not runnable")
	}
	return tx.Commit(ctx)
}

func (s *ReferenceService) CompleteAnalysis(ctx context.Context, id, projectID string) error {
	return s.setAnalysisStatus(ctx, id, projectID, "completed")
}

func (s *ReferenceService) FailAnalysis(ctx context.Context, id, projectID string) error {
	return s.setAnalysisStatus(ctx, id, projectID, "failed")
}

func (s *ReferenceService) setAnalysisStatus(ctx context.Context, id, projectID, status string) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin reference analysis completion: %w", err)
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
	if status == "completed" {
		if err := validateReferenceAnalysisSourceTx(ctx, tx, projectID, id); err != nil {
			return err
		}
	}
	updated, err := tx.Exec(ctx,
		`UPDATE reference_materials SET status=$3
		 WHERE id=$1 AND project_id=$2 AND status='analyzing'`,
		id, projectID, status)
	if err != nil {
		return err
	}
	if updated.RowsAffected() == 0 {
		return fmt.Errorf("reference analysis state changed during processing")
	}
	if status == "completed" {
		// The live sample write happens while the reference is analyzing. Queue a
		// complete snapshot only once its completed state is committed so a
		// concurrent rebuild cannot activate an index that omits this reference.
		if _, err := queueProjectRAGRebuildAfterMutation(ctx, tx, projectID); err != nil {
			return fmt.Errorf("queue RAG rebuild after reference analysis: %w", err)
		}
	}
	return tx.Commit(ctx)
}

func (s *ReferenceService) SetStatus(ctx context.Context, id, status string) error {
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
	var previousStatus string
	if err := tx.QueryRow(ctx,
		`SELECT status FROM reference_materials WHERE id=$1`, id,
	).Scan(&previousStatus); err != nil {
		return err
	}
	if previousStatus == "deleting" || previousStatus == "importing" || previousStatus == "import_failed" {
		return ErrReferenceBusy
	}
	if previousStatus == status {
		return tx.Commit(ctx)
	}
	if status == "completed" {
		if err := validateReferenceAnalysisSourceTx(ctx, tx, projectID, id); err != nil {
			return err
		}
	}
	updated, err := tx.Exec(ctx,
		`UPDATE reference_materials SET status=$2
		 WHERE id=$1 AND status NOT IN ('deleting','importing','import_failed') AND status<>$2`, id, status)
	if err != nil {
		return err
	}
	if updated.RowsAffected() == 0 {
		return ErrReferenceBusy
	}
	if (previousStatus == "completed") != (status == "completed") {
		if err := invalidateProjectNarrativeReviews(ctx, tx, projectID); err != nil {
			return fmt.Errorf("invalidate reviews after reference status change: %w", err)
		}
		if _, err := queueProjectRAGRebuildAfterMutation(ctx, tx, projectID); err != nil {
			return fmt.Errorf("queue RAG rebuild after reference status change: %w", err)
		}
	}
	return tx.Commit(ctx)
}

// QueueReferenceAnalysis atomically sets the visible analysis state and
// creates one queue item. Repeated requests reuse an active task.
func (s *ReferenceService) QueueReferenceAnalysis(ctx context.Context, ref *models.ReferenceMaterial) (string, bool, error) {
	if ref == nil || ref.ID == "" || ref.ProjectID == "" {
		return "", false, fmt.Errorf("reference is required")
	}
	taskID := uuid.New().String()
	payload, err := json.Marshal(map[string]string{"ref_id": ref.ID})
	if err != nil {
		return "", false, fmt.Errorf("encode reference analysis task: %w", err)
	}
	if err := validateTaskPayloadForPersistence(payload); err != nil {
		return "", false, err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return "", false, fmt.Errorf("begin reference analysis task: %w", err)
	}
	defer tx.Rollback(ctx)
	projectID, err := lockReferenceProjectByReference(ctx, tx, ref.ID)
	if err != nil {
		return "", false, fmt.Errorf("lock reference analysis project: %w", err)
	}
	if projectID != ref.ProjectID {
		return "", false, fmt.Errorf("reference project changed before analysis was queued")
	}
	if err := lockProjectForTaskEnqueue(ctx, tx, projectID); err != nil {
		return "", false, err
	}
	var previousStatus string
	if err := tx.QueryRow(ctx,
		`SELECT status FROM reference_materials WHERE id=$1`, ref.ID,
	).Scan(&previousStatus); err != nil {
		return "", false, fmt.Errorf("load reference analysis status: %w", err)
	}
	if previousStatus == "deleting" || previousStatus == "importing" || previousStatus == "import_failed" {
		return "", false, ErrReferenceBusy
	}
	if err := validateReferenceAnalysisSourceTx(ctx, tx, projectID, ref.ID); err != nil {
		return "", false, err
	}
	var deepAnalysisActive bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(
		   SELECT 1 FROM reference_analysis_jobs
		   WHERE ref_id=$1 AND status IN ('pending','running','paused')
		 )`, ref.ID).Scan(&deepAnalysisActive); err != nil {
		return "", false, fmt.Errorf("check deep analysis state: %w", err)
	}
	if deepAnalysisActive {
		return "", false, ErrReferenceAnalysisBusy
	}
	claimed, err := tx.Exec(ctx,
		`UPDATE reference_materials
		 SET analysis_task_id=$2, status='analyzing'
		 WHERE id=$1 AND status NOT IN ('deleting','importing','import_failed')
		   AND (
		     analysis_task_id IS NULL
		     OR NOT EXISTS (
		       SELECT 1 FROM task_queue t
		       WHERE t.id=reference_materials.analysis_task_id
		         AND t.status IN ('pending','running','paused')
		     )
		   )`, ref.ID, taskID)
	if err != nil {
		return "", false, fmt.Errorf("claim reference analysis: %w", err)
	}
	if claimed.RowsAffected() == 0 {
		var activeTaskID, referenceStatus string
		if err := tx.QueryRow(ctx,
			`SELECT COALESCE(analysis_task_id::text, ''), status FROM reference_materials WHERE id=$1`, ref.ID).
			Scan(&activeTaskID, &referenceStatus); err != nil {
			return "", false, fmt.Errorf("load active reference analysis task: %w", err)
		}
		if referenceStatus == "deleting" || referenceStatus == "importing" || referenceStatus == "import_failed" {
			return "", false, ErrReferenceBusy
		}
		if _, err := tx.Exec(ctx, `UPDATE reference_materials SET status='analyzing' WHERE id=$1 AND status NOT IN ('deleting','importing','import_failed')`, ref.ID); err != nil {
			return "", false, err
		}
		if referenceStatus == "completed" {
			if err := invalidateProjectNarrativeReviews(ctx, tx, projectID); err != nil {
				return "", false, fmt.Errorf("invalidate reviews before reference analysis: %w", err)
			}
			if _, err := queueProjectRAGRebuildAfterMutation(ctx, tx, projectID); err != nil {
				return "", false, fmt.Errorf("queue RAG rebuild before reference analysis: %w", err)
			}
		}
		if err := tx.Commit(ctx); err != nil {
			return "", false, err
		}
		return activeTaskID, true, nil
	}
	now := time.Now().UTC()
	if _, err := tx.Exec(ctx,
		`INSERT INTO task_queue
		    (id, project_id, task_type, payload, status, priority, attempts, max_attempts,
		     scheduled_at, created_at, updated_at)
		 VALUES ($1,$2,'reference_analyze',$3,'pending',5,0,3,$4,$4,$4)`,
		taskID, projectID, payload, now); err != nil {
		return "", false, fmt.Errorf("enqueue reference analysis: %w", err)
	}
	if previousStatus == "completed" {
		if err := invalidateProjectNarrativeReviews(ctx, tx, projectID); err != nil {
			return "", false, fmt.Errorf("invalidate reviews before reference analysis: %w", err)
		}
		if _, err := queueProjectRAGRebuildAfterMutation(ctx, tx, projectID); err != nil {
			return "", false, fmt.Errorf("queue RAG rebuild before reference analysis: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return "", false, fmt.Errorf("commit reference analysis task: %w", err)
	}
	return taskID, false, nil
}
