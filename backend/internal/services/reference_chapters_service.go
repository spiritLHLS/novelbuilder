package services

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
)

var (
	ErrReferenceAnalysisBusy            = errors.New("another analysis is already running for this reference")
	ErrInvalidReferenceBundle           = errors.New("invalid reference bundle")
	ErrReferenceImportConflict          = errors.New("reference import conflict")
	ErrReferenceProjectMissing          = errors.New("target project not found")
	ErrInvalidReferenceChapterSelection = errors.New("invalid reference chapter selection")
)

const (
	defaultReferenceImportMaxBytes        int64 = 50 << 20
	defaultReferenceImportMaxChapterBytes int64 = 1 << 20
	minReferenceImportMaxChapterBytes     int64 = 4
	maxReferenceImportMaxChapterBytes     int64 = 4 << 20
	minReferenceStyleChapterRunes               = 500
	maxReferenceTitleRunes                      = 500
	maxReferenceAuthorRunes                     = 500
	maxReferenceGenreRunes                      = 200
	maxReferenceSourceURLRunes                  = 4_096
	maxReferenceStyleCollectionRunes            = 500
	maxReferenceChapterTitleRunes               = 1_000
	maxReferenceChapterIDRunes                  = 1_000
)

func referenceImportByteLimit(envKey string, fallback int64) int64 {
	raw := strings.TrimSpace(os.Getenv(envKey))
	if raw == "" {
		return fallback
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || value <= 0 {
		return fallback
	}
	return value
}

// ReferenceImportMaxBytes is shared by the HTTP handler and service validator
// so direct service callers cannot bypass the configured bundle-size policy.
func ReferenceImportMaxBytes() int64 {
	return referenceImportByteLimit("REFERENCE_IMPORT_MAX_BYTES", defaultReferenceImportMaxBytes)
}

func referenceImportMaxChapterBytes() int64 {
	value := referenceImportByteLimit("REFERENCE_IMPORT_MAX_CHAPTER_BYTES", defaultReferenceImportMaxChapterBytes)
	// A limit below one UTF-8 rune can never produce a valid portable chapter.
	// The upper bound also keeps the short per-batch database transactions below
	// the payload budget used by bundle and source materialization writes.
	if value < minReferenceImportMaxChapterBytes {
		return minReferenceImportMaxChapterBytes
	}
	if value > maxReferenceImportMaxChapterBytes {
		return maxReferenceImportMaxChapterBytes
	}
	return value
}

func referenceChapterEligibleForStyle(title, content string) bool {
	content = strings.TrimSpace(content)
	if len([]rune(content)) < minReferenceStyleChapterRunes {
		return false
	}
	shortTitle := strings.ToLower(strings.TrimSpace(title))
	for _, marker := range []string{"请假", "停更", "更新通知", "作者的话", "章节被审核", "不熬夜", "明天更新"} {
		if strings.Contains(shortTitle, marker) && len([]rune(content)) < 1_500 {
			return false
		}
	}
	return true
}

func splitParagraphs(text string, maxRunes int) []string {
	var chunks []string
	paragraphs := strings.Split(text, "\n")
	var buf strings.Builder
	for _, p := range paragraphs {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if buf.Len() > 0 && len([]rune(buf.String()))+len([]rune(p))+1 > maxRunes {
			chunks = append(chunks, strings.TrimSpace(buf.String()))
			buf.Reset()
		}
		if buf.Len() > 0 {
			buf.WriteByte('\n')
		}
		buf.WriteString(p)
	}
	if buf.Len() > 0 {
		chunks = append(chunks, strings.TrimSpace(buf.String()))
	}
	// If a single paragraph exceeds maxRunes, split it by runes directly.
	var result []string
	runes := []rune(text)
	for _, chunk := range chunks {
		cr := []rune(chunk)
		if len(cr) <= maxRunes {
			result = append(result, chunk)
			continue
		}
		for i := 0; i < len(cr); i += maxRunes {
			end := i + maxRunes
			if end > len(cr) {
				end = len(cr)
			}
			result = append(result, string(cr[i:end]))
		}
	}
	// Fallback: if original text produced no chunks
	if len(result) == 0 {
		for i := 0; i < len(runes); i += maxRunes {
			end := i + maxRunes
			if end > len(runes) {
				end = len(runes)
			}
			result = append(result, string(runes[i:end]))
		}
	}
	return result
}

// sampleSentences extracts up to maxSamples evenly-spaced sentences from text for RAG indexing.
func sampleSentences(text string, maxSamples int) []string {
	// Split on common Chinese/English sentence terminators
	var sentences []string
	start := 0
	for i, r := range text {
		if r == '。' || r == '！' || r == '？' || r == '\n' || r == '.' || r == '!' || r == '?' {
			chunk := strings.TrimSpace(text[start : i+len(string(r))])
			if len([]rune(chunk)) >= 15 && len([]rune(chunk)) <= 150 {
				sentences = append(sentences, chunk)
			}
			start = i + len(string(r))
		}
	}
	if len(sentences) <= maxSamples {
		return sentences
	}
	// Evenly sample
	step := len(sentences) / maxSamples
	result := make([]string, 0, maxSamples)
	for i := 0; i < len(sentences) && len(result) < maxSamples; i += step {
		result = append(result, sentences[i])
	}
	return result
}

const ReferenceDownloadBatchSize = 20

var ErrInvalidReferenceDownloadBatch = errors.New("invalid reference download batch")

// SaveDownloadedChapterBatch stores a bounded batch and advances visible
// progress in the same short transaction. Counting persisted rows inside the
// transaction keeps retries idempotent and prevents progress from getting
// ahead of durable chapter content.
func (s *ReferenceService) SaveDownloadedChapterBatch(
	ctx context.Context,
	refID string,
	chapters []models.ReferenceChapter,
) (int, error) {
	if _, err := uuid.Parse(refID); err != nil {
		return 0, fmt.Errorf("%w: invalid reference id", ErrInvalidReferenceDownloadBatch)
	}
	if len(chapters) == 0 || len(chapters) > ReferenceDownloadBatchSize {
		return 0, fmt.Errorf("%w: batch must contain 1-%d chapters", ErrInvalidReferenceDownloadBatch, ReferenceDownloadBatchSize)
	}

	normalized := make([]models.ReferenceChapter, len(chapters))
	seenNumbers := make(map[int]struct{}, len(chapters))
	seenIDs := make(map[string]struct{}, len(chapters))
	for index, chapter := range chapters {
		chapter.ChapterID = strings.TrimSpace(chapter.ChapterID)
		if chapter.ChapterNo <= 0 {
			return 0, fmt.Errorf("%w: chapter number must be positive", ErrInvalidReferenceDownloadBatch)
		}
		if err := validateReferenceString("chapter_id", chapter.ChapterID, maxReferenceChapterIDRunes, true); err != nil {
			return 0, fmt.Errorf("%w: %v", ErrInvalidReferenceDownloadBatch, err)
		}
		if err := validateReferenceString("title", chapter.Title, maxReferenceChapterTitleRunes, false); err != nil {
			return 0, fmt.Errorf("%w: %v", ErrInvalidReferenceDownloadBatch, err)
		}
		if strings.TrimSpace(chapter.Content) == "" {
			return 0, fmt.Errorf("%w: chapter content must not be empty", ErrInvalidReferenceDownloadBatch)
		}
		if int64(len(chapter.Content)) > referenceImportMaxChapterBytes() {
			return 0, fmt.Errorf("%w: chapter %q exceeds the content size limit", ErrInvalidReferenceDownloadBatch, chapter.ChapterID)
		}
		if _, duplicate := seenNumbers[chapter.ChapterNo]; duplicate {
			return 0, fmt.Errorf("%w: duplicate chapter number %d", ErrInvalidReferenceDownloadBatch, chapter.ChapterNo)
		}
		if _, duplicate := seenIDs[chapter.ChapterID]; duplicate {
			return 0, fmt.Errorf("%w: duplicate chapter id %q", ErrInvalidReferenceDownloadBatch, chapter.ChapterID)
		}
		seenNumbers[chapter.ChapterNo] = struct{}{}
		seenIDs[chapter.ChapterID] = struct{}{}
		normalized[index] = chapter
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin reference chapter batch: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockReferenceFetchLease(ctx, tx, refID); err != nil {
		return 0, err
	}
	if _, err := lockReferenceProjectByReference(ctx, tx, refID); err != nil {
		return 0, fmt.Errorf("lock reference chapter batch: %w", err)
	}
	var fetchTotal int
	var fetchStatus, materialStatus string
	if err := tx.QueryRow(ctx,
		`SELECT fetch_total, fetch_status, status FROM reference_materials WHERE id=$1`, refID,
	).Scan(&fetchTotal, &fetchStatus, &materialStatus); err != nil {
		return 0, fmt.Errorf("load reference chapter batch state: %w", err)
	}
	if materialStatus != "pending" || fetchStatus != "downloading" {
		return 0, fmt.Errorf("%w: reference is not actively downloading", ErrInvalidReferenceDownloadBatch)
	}
	for _, chapter := range normalized {
		if chapter.ChapterNo > fetchTotal {
			return 0, fmt.Errorf("%w: chapter number %d exceeds fetch total %d", ErrInvalidReferenceDownloadBatch, chapter.ChapterNo, fetchTotal)
		}
	}

	var values strings.Builder
	args := make([]interface{}, 0, len(normalized)*8)
	for index, chapter := range normalized {
		if index > 0 {
			values.WriteByte(',')
		}
		base := index*8 + 1
		fmt.Fprintf(&values, "($%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d)",
			base, base+1, base+2, base+3, base+4, base+5, base+6, base+7)
		args = append(args,
			uuid.New().String(), refID, chapter.ChapterNo, chapter.ChapterID,
			chapter.Title, chapter.Content, len([]rune(chapter.Content)), time.Now().UTC(),
		)
	}
	query := `INSERT INTO reference_book_chapters
		(id, ref_id, chapter_no, chapter_id, title, content, word_count, created_at)
		VALUES ` + values.String() + `
		ON CONFLICT (ref_id, chapter_no) DO UPDATE SET
		  chapter_id=EXCLUDED.chapter_id,
		  title=EXCLUDED.title,
		  content=EXCLUDED.content,
		  word_count=EXCLUDED.word_count,
		  is_deleted=FALSE`
	if _, err := tx.Exec(ctx, query, args...); err != nil {
		return 0, fmt.Errorf("store reference chapter batch: %w", err)
	}

	var storedCount int
	if err := tx.QueryRow(ctx,
		`SELECT COUNT(*) FROM reference_book_chapters WHERE ref_id=$1 AND NOT is_deleted`, refID,
	).Scan(&storedCount); err != nil {
		return 0, fmt.Errorf("count stored reference chapter batch: %w", err)
	}
	if storedCount > fetchTotal {
		return 0, fmt.Errorf("%w: stored chapter count %d exceeds fetch total %d", ErrInvalidReferenceDownloadBatch, storedCount, fetchTotal)
	}
	updated, err := tx.Exec(ctx,
		`UPDATE reference_materials SET fetch_done=$2,content_revision=$3
		 WHERE id=$1 AND fetch_status='downloading' AND status='pending'`,
		refID, storedCount, newReferenceContentRevision())
	if err != nil {
		return 0, fmt.Errorf("advance reference download progress: %w", err)
	}
	if updated.RowsAffected() == 0 {
		return 0, fmt.Errorf("%w: reference download state changed", ErrInvalidReferenceDownloadBatch)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit reference chapter batch: %w", err)
	}
	return storedCount, nil
}

// GetChaptersContent returns the full text content of all readable, non-deleted
// chapters of a reference book, concatenated in chapter order. Used by
// AnalyzeReference when the reference has no file on disk (i.e. was imported via
// the fetch-download flow). A bundle replacement may commit chapter chunks before
// publication, so the material state must be checked in this same query rather
// than by a preceding status lookup.
func (s *ReferenceService) GetChaptersContent(ctx context.Context, refID string) (string, error) {
	rows, err := s.db.Query(ctx,
		`SELECT chapter.title, chapter.content
		 FROM reference_book_chapters chapter
		 JOIN reference_materials reference ON reference.id=chapter.ref_id
		 WHERE chapter.ref_id=$1 AND NOT chapter.is_deleted
		   AND reference.status NOT IN ('deleting','importing','import_failed')
		 ORDER BY chapter.chapter_no`, refID)
	if err != nil {
		return "", err
	}
	defer rows.Close()

	var sb strings.Builder
	for rows.Next() {
		var title, content string
		if err := rows.Scan(&title, &content); err != nil {
			return "", err
		}
		sb.WriteString(title)
		sb.WriteRune('\n')
		sb.WriteString(content)
		sb.WriteString("\n\n")
	}
	return sb.String(), rows.Err()
}

// ListChapters returns readable, non-deleted chapters of a reference book, ordered
// by chapter_no. Content is excluded to keep the payload small. Download progress
// remains readable for resume validation, while staged and failed bundle imports
// never expose their partially committed content.
func (s *ReferenceService) ListChapters(ctx context.Context, refID string) ([]models.ReferenceChapter, error) {
	rows, err := s.db.Query(ctx,
		`SELECT chapter.id, chapter.ref_id, chapter.chapter_no, chapter.chapter_id,
		        chapter.title, chapter.word_count, chapter.is_deleted, chapter.created_at
		 FROM reference_book_chapters chapter
		 JOIN reference_materials reference ON reference.id=chapter.ref_id
		 WHERE chapter.ref_id=$1 AND NOT chapter.is_deleted
		   AND reference.status NOT IN ('deleting','importing','import_failed')
		 ORDER BY chapter.chapter_no`, refID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	chapters := make([]models.ReferenceChapter, 0)
	for rows.Next() {
		var ch models.ReferenceChapter
		if err := rows.Scan(&ch.ID, &ch.RefID, &ch.ChapterNo, &ch.ChapterID,
			&ch.Title, &ch.WordCount, &ch.IsDeleted, &ch.CreatedAt); err != nil {
			return nil, err
		}
		chapters = append(chapters, ch)
	}
	return chapters, rows.Err()
}

// SoftDeleteChapter soft-deletes a chapter by ID.
func (s *ReferenceService) SoftDeleteChapter(ctx context.Context, chapterID string) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	projectID, err := lockReferenceProjectByChapter(ctx, tx, chapterID)
	if errors.Is(err, database.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var refID string
	if err := tx.QueryRow(ctx,
		`SELECT ref_id FROM reference_book_chapters WHERE id=$1`, chapterID,
	).Scan(&refID); err != nil {
		return err
	}
	if err := assertReferenceContentMutableTx(ctx, tx, refID); err != nil {
		return err
	}
	updated, err := tx.Exec(ctx,
		`UPDATE reference_book_chapters SET is_deleted=TRUE
		 WHERE id=$1 AND NOT is_deleted`, chapterID)
	if err != nil {
		return err
	}
	var lease referenceContentCleanupLease
	if updated.RowsAffected() > 0 {
		lease, err = claimReferenceContentMutationTx(ctx, tx, projectID, refID)
		if err != nil {
			return err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if updated.RowsAffected() == 0 {
		return nil
	}
	if err := s.finishReferenceContentMutation(ctx, lease); err != nil {
		return s.recoverReferenceContentMutationCleanup(ctx, lease, err)
	}
	return nil
}

// BatchSoftDeleteChapters soft-deletes all specified chapter IDs that belong to refID.
func (s *ReferenceService) BatchSoftDeleteChapters(ctx context.Context, refID string, chapterIDs []string) (int64, error) {
	if len(chapterIDs) == 0 {
		return 0, nil
	}
	if len(chapterIDs) > 5_000 {
		return 0, fmt.Errorf("%w: at most 5000 chapter IDs are allowed", ErrInvalidReferenceChapterSelection)
	}
	seen := make(map[string]struct{}, len(chapterIDs))
	for _, chapterID := range chapterIDs {
		if _, err := uuid.Parse(chapterID); err != nil {
			return 0, fmt.Errorf("%w: invalid chapter ID %q", ErrInvalidReferenceChapterSelection, chapterID)
		}
		if _, duplicate := seen[chapterID]; duplicate {
			return 0, fmt.Errorf("%w: duplicate chapter ID %q", ErrInvalidReferenceChapterSelection, chapterID)
		}
		seen[chapterID] = struct{}{}
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	projectID, err := lockReferenceProjectByReference(ctx, tx, refID)
	if errors.Is(err, database.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if err := assertReferenceContentMutableTx(ctx, tx, refID); err != nil {
		return 0, err
	}
	updated, err := tx.Exec(ctx,
		`UPDATE reference_book_chapters SET is_deleted=TRUE
		 WHERE ref_id=$1 AND id = ANY($2::uuid[]) AND NOT is_deleted`,
		refID, chapterIDs)
	if err != nil {
		return 0, err
	}
	var lease referenceContentCleanupLease
	if updated.RowsAffected() > 0 {
		lease, err = claimReferenceContentMutationTx(ctx, tx, projectID, refID)
		if err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	if updated.RowsAffected() > 0 {
		if err := s.finishReferenceContentMutation(ctx, lease); err != nil {
			return 0, s.recoverReferenceContentMutationCleanup(ctx, lease, err)
		}
	}
	return updated.RowsAffected(), nil
}

// GetChapterFull returns one readable, non-deleted chapter with full content.
func (s *ReferenceService) GetChapterFull(ctx context.Context, chapterID string) (*models.ReferenceChapter, error) {
	var ch models.ReferenceChapter
	err := s.db.QueryRow(ctx,
		`SELECT chapter.id, chapter.ref_id, chapter.chapter_no, chapter.chapter_id,
		        chapter.title, chapter.content, chapter.word_count, chapter.is_deleted, chapter.created_at
		 FROM reference_book_chapters chapter
		 JOIN reference_materials reference ON reference.id=chapter.ref_id
		 WHERE chapter.id=$1 AND NOT chapter.is_deleted
		   AND reference.status NOT IN ('deleting','importing','import_failed')`, chapterID).
		Scan(&ch.ID, &ch.RefID, &ch.ChapterNo, &ch.ChapterID,
			&ch.Title, &ch.Content, &ch.WordCount, &ch.IsDeleted, &ch.CreatedAt)
	if err != nil {
		return nil, err
	}
	return &ch, nil
}

// ExportBundle builds the exportable JSON bundle for one or more references.
// Materials, chapters, and completed analysis results are each fetched in one
// batch query, avoiding per-reference database lookups.
func (s *ReferenceService) ExportBundle(ctx context.Context, refIDs []string) (*models.ReferenceExportBundle, error) {
	return s.exportBundle(ctx, "", refIDs)
}

var ErrReferenceExportScope = errors.New("one or more references do not belong to the requested project")

// ExportProjectBundle requires every requested reference to belong to projectID.
// It is used by project-scoped batch export endpoints to prevent cross-project reads.
func (s *ReferenceService) ExportProjectBundle(
	ctx context.Context,
	projectID string,
	refIDs []string,
) (*models.ReferenceExportBundle, error) {
	if strings.TrimSpace(projectID) == "" {
		return nil, ErrReferenceExportScope
	}
	return s.exportBundle(ctx, projectID, refIDs)
}

func (s *ReferenceService) exportBundle(
	ctx context.Context,
	projectID string,
	refIDs []string,
) (*models.ReferenceExportBundle, error) {
	bundle := &models.ReferenceExportBundle{
		Version:    1,
		ExportedAt: time.Now().UTC(),
	}
	if len(refIDs) == 0 {
		return bundle, nil
	}

	// ── 1. Fetch all reference materials in a single query ────────────────────
	materialQuery :=
		`SELECT r.id, r.project_id, r.title, r.author, r.genre, COALESCE(r.file_path, ''),
		        COALESCE(r.source_url, ''),
		        COALESCE(r.style_layer, '{}'), COALESCE(r.narrative_layer, '{}'), COALESCE(r.atmosphere_layer, '{}'),
		        COALESCE(r.migration_config, '{}'), COALESCE(r.style_collection, ''), r.status, r.created_at,
		        r.sample_texts,
		        COALESCE(r.fetch_status,'none'), COALESCE(r.fetch_done,0), COALESCE(r.fetch_total,0),
		        COALESCE(r.fetch_error,''), COALESCE(r.fetch_site,''), COALESCE(r.fetch_book_id,''),
		        COALESCE(r.fetch_chapter_ids,'[]'::jsonb)
		 FROM reference_materials r
		 WHERE r.id = ANY($1::uuid[])
		   -- Never turn a partial chapter download into a portable completed source.
		   AND ` + completedReferenceSourcePredicate + `
		   -- Bundle imports publish in bounded batches; staged, failed, and deleting
		   -- records must remain invisible until the owning lease settles.
		   -- Ordinary pending local-file references remain exportable through the
		   -- file fallback below.
		   AND r.status NOT IN ('deleting', 'importing', 'import_failed')
		   AND NOT (r.status = 'analyzing' AND r.analysis_task_id IS NOT NULL)`
	materialArgs := []interface{}{refIDs}
	if projectID != "" {
		materialQuery += ` AND project_id = $2`
		materialArgs = append(materialArgs, projectID)
	}
	matRows, err := s.db.Query(ctx, materialQuery, materialArgs...)
	if err != nil {
		return nil, err
	}
	defer matRows.Close()

	refMap := make(map[string]*models.ReferenceMaterial, len(refIDs))
	for matRows.Next() {
		var ref models.ReferenceMaterial
		if err := matRows.Scan(
			&ref.ID, &ref.ProjectID, &ref.Title, &ref.Author, &ref.Genre, &ref.FilePath,
			&ref.SourceURL,
			rawJSONScanner{dst: &ref.StyleLayer},
			rawJSONScanner{dst: &ref.NarrativeLayer},
			rawJSONScanner{dst: &ref.AtmosphereLayer},
			rawJSONScanner{dst: &ref.MigrationConfig},
			&ref.StyleCollection, &ref.Status, &ref.CreatedAt,
			rawJSONScanner{dst: &ref.SampleTexts},
			&ref.FetchStatus, &ref.FetchDone, &ref.FetchTotal,
			&ref.FetchError, &ref.FetchSite, &ref.FetchBookID, rawJSONScanner{dst: &ref.FetchChapterIDs},
		); err != nil {
			return nil, err
		}
		r := ref
		refMap[ref.ID] = &r
	}
	if err := matRows.Err(); err != nil {
		return nil, err
	}
	matRows.Close()
	if projectID != "" {
		requested := make(map[string]struct{}, len(refIDs))
		for _, id := range refIDs {
			requested[id] = struct{}{}
		}
		if len(refMap) != len(requested) {
			return nil, ErrReferenceExportScope
		}
	}

	eligibleIDs := make([]string, 0, len(refMap))
	for _, id := range refIDs {
		if _, ok := refMap[id]; ok {
			eligibleIDs = append(eligibleIDs, id)
		}
	}
	if len(eligibleIDs) == 0 {
		return bundle, nil
	}

	// ── 2. Fetch all chapters for all refs in a single query ──────────────────
	chapRows, err := s.db.Query(ctx,
		`SELECT id, ref_id, chapter_no, chapter_id, title, content, word_count, is_deleted, created_at
		 FROM reference_book_chapters
		 WHERE ref_id = ANY($1::uuid[]) AND NOT is_deleted
		 ORDER BY ref_id, chapter_no`, eligibleIDs)
	if err != nil {
		return nil, err
	}
	defer chapRows.Close()

	chapMap := make(map[string][]models.ReferenceChapter)
	for chapRows.Next() {
		var ch models.ReferenceChapter
		if err := chapRows.Scan(&ch.ID, &ch.RefID, &ch.ChapterNo, &ch.ChapterID,
			&ch.Title, &ch.Content, &ch.WordCount, &ch.IsDeleted, &ch.CreatedAt); err != nil {
			return nil, err
		}
		chapMap[ch.RefID] = append(chapMap[ch.RefID], ch)
	}
	if err := chapRows.Err(); err != nil {
		return nil, err
	}

	// ── 3. Assemble bundle preserving the requested order ─────────────────────
	// Fetch the latest completed analysis job for each reference in one query.
	analysisMap := make(map[string]*models.ReferenceAnalysisExport, len(refIDs))
	analysisQuery := `SELECT DISTINCT ON (job.ref_id)
		        job.ref_id,
		        extracted_characters, extracted_world, extracted_outline,
		        extracted_glossary, extracted_foreshadowings
		 FROM reference_analysis_jobs job
		 JOIN reference_materials reference
		   ON reference.id=job.ref_id AND reference.analysis_job_id=job.id
		 WHERE job.ref_id = ANY($1::uuid[]) AND job.status = 'completed'
		 ORDER BY job.ref_id, job.updated_at DESC`
	if s.db.DriverName() == "sqlite" {
		analysisQuery = `SELECT ref_id,
		        extracted_characters, extracted_world, extracted_outline,
		        extracted_glossary, extracted_foreshadowings
		 FROM (
		     SELECT ref_id,
		            extracted_characters, extracted_world, extracted_outline,
		            extracted_glossary, extracted_foreshadowings,
		            ROW_NUMBER() OVER (PARTITION BY ref_id ORDER BY updated_at DESC) AS rn
		     FROM reference_analysis_jobs job
		     JOIN reference_materials reference
		       ON reference.id=job.ref_id AND reference.analysis_job_id=job.id
		     WHERE job.ref_id = ANY($1::uuid[]) AND job.status = 'completed'
		 ) latest
		 WHERE rn = 1`
	}
	anaRows, err := s.db.Query(ctx, analysisQuery, eligibleIDs)
	if err != nil {
		return nil, fmt.Errorf("load reference analysis exports: %w", err)
	}
	defer anaRows.Close()
	for anaRows.Next() {
		var refID string
		var ae models.ReferenceAnalysisExport
		if err := anaRows.Scan(&refID,
			rawJSONScanner{dst: &ae.ExtractedCharacters},
			rawJSONScanner{dst: &ae.ExtractedWorld},
			rawJSONScanner{dst: &ae.ExtractedOutline},
			rawJSONScanner{dst: &ae.ExtractedGlossary},
			rawJSONScanner{dst: &ae.ExtractedForeshadowings},
		); err != nil {
			return nil, fmt.Errorf("scan reference analysis export: %w", err)
		}
		cp := ae
		analysisMap[refID] = &cp
	}
	if err := anaRows.Err(); err != nil {
		return nil, fmt.Errorf("iterate reference analysis exports: %w", err)
	}

	for _, id := range refIDs {
		ref, ok := refMap[id]
		if !ok {
			continue
		}
		chapters := chapMap[id]
		// If no DB chapters, fall back to reading the file (backward compatibility)
		if len(chapters) == 0 && ref.FilePath != "" {
			chapters, err = s.parseFileIntoChapters(ref.FilePath, id)
			if err != nil {
				return nil, fmt.Errorf("read fallback chapters for reference %s: %w", id, err)
			}
		}
		portableMaterial := *ref
		portableMaterial.ID = ""
		portableMaterial.ProjectID = ""
		portableMaterial.FilePath = ""
		portableMaterial.FetchError = ""
		for index := range chapters {
			chapters[index].ID = ""
			chapters[index].RefID = ""
		}
		bundle.References = append(bundle.References, models.ReferenceExportItem{
			Material:     portableMaterial,
			Chapters:     chapters,
			AnalysisData: analysisMap[id],
		})
	}
	if err := validateReferenceImportBundle(bundle, "create"); err != nil {
		return nil, fmt.Errorf("build portable reference export: %w", err)
	}
	return bundle, nil
}

// parseFileIntoChapters parses a UTF-8 text file into the portable chapter
// representation used by reference exports. PDF and EPUB inputs are extracted
// by the sidecar before reaching the shared text parser.
func (s *ReferenceService) parseFileIntoChapters(filePath, refID string) ([]models.ReferenceChapter, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil, err
	}
	if !utf8.Valid(data) || bytesContainNUL(data) {
		return nil, fmt.Errorf("reference file %s is not valid UTF-8 text", filePath)
	}
	return parseReferenceTextIntoChapters(string(data), refID), nil
}

func validateReferenceString(field, value string, maxRunes int, required bool) error {
	trimmed := strings.TrimSpace(value)
	if required && trimmed == "" {
		return fmt.Errorf("%w: %s is required", ErrInvalidReferenceBundle, field)
	}
	if len([]rune(value)) > maxRunes {
		return fmt.Errorf("%w: %s exceeds %d characters", ErrInvalidReferenceBundle, field, maxRunes)
	}
	for _, r := range value {
		if unicode.IsControl(r) {
			return fmt.Errorf("%w: %s contains control characters", ErrInvalidReferenceBundle, field)
		}
	}
	return nil
}

func normalizeReferenceMaterialMetadata(title, author, genre, sourceURL string) (string, string, string, string, error) {
	title = strings.TrimSpace(title)
	author = strings.TrimSpace(author)
	genre = strings.TrimSpace(genre)
	sourceURL = strings.TrimSpace(sourceURL)
	checks := []struct {
		field    string
		value    string
		maxRunes int
		required bool
	}{
		{"title", title, maxReferenceTitleRunes, true},
		{"author", author, maxReferenceAuthorRunes, false},
		{"genre", genre, maxReferenceGenreRunes, false},
		{"source_url", sourceURL, maxReferenceSourceURLRunes, false},
	}
	for _, check := range checks {
		if err := validateReferenceString(check.field, check.value, check.maxRunes, check.required); err != nil {
			return "", "", "", "", err
		}
	}
	return title, author, genre, sourceURL, nil
}

func validateReferenceRawJSON(field string, raw json.RawMessage, expected byte) error {
	value := bytes.TrimSpace(raw)
	if len(value) == 0 || bytes.Equal(value, []byte("null")) {
		return nil
	}
	if !json.Valid(value) {
		return fmt.Errorf("%w: %s must be valid JSON", ErrInvalidReferenceBundle, field)
	}
	if value[0] != expected {
		kind := "object"
		if expected == '[' {
			kind = "array"
		}
		return fmt.Errorf("%w: %s must be a JSON %s", ErrInvalidReferenceBundle, field, kind)
	}
	return nil
}

func addReferenceImportBytes(total *int64, values ...string) {
	for _, value := range values {
		*total += int64(len(value))
	}
}

func addReferenceImportJSONBytes(total *int64, values ...json.RawMessage) {
	for _, value := range values {
		*total += int64(len(value))
	}
}

func validateReferenceImportBundle(bundle *models.ReferenceExportBundle, mode string) error {
	if bundle == nil {
		return fmt.Errorf("%w: bundle is required", ErrInvalidReferenceBundle)
	}
	if bundle.Version != 0 && bundle.Version != 1 {
		return fmt.Errorf("%w: unsupported version %d", ErrInvalidReferenceBundle, bundle.Version)
	}
	if len(bundle.References) > 100 {
		return fmt.Errorf("%w: too many materials", ErrInvalidReferenceBundle)
	}

	maxBundleBytes := ReferenceImportMaxBytes()
	maxChapterBytes := referenceImportMaxChapterBytes()
	var totalBytes int64
	totalChapters := 0
	incomingKeys := make(map[string]struct{}, len(bundle.References))
	for i, item := range bundle.References {
		prefix := fmt.Sprintf("reference %d", i+1)
		m := item.Material
		for _, check := range []struct {
			field    string
			value    string
			maxRunes int
			required bool
		}{
			{prefix + ".title", m.Title, maxReferenceTitleRunes, true},
			{prefix + ".author", m.Author, maxReferenceAuthorRunes, false},
			{prefix + ".genre", m.Genre, maxReferenceGenreRunes, false},
			{prefix + ".source_url", m.SourceURL, maxReferenceSourceURLRunes, false},
			{prefix + ".style_collection", m.StyleCollection, maxReferenceStyleCollectionRunes, false},
		} {
			if err := validateReferenceString(check.field, check.value, check.maxRunes, check.required); err != nil {
				return err
			}
		}
		for _, check := range []struct {
			field    string
			value    json.RawMessage
			expected byte
		}{
			{prefix + ".style_layer", m.StyleLayer, '{'},
			{prefix + ".narrative_layer", m.NarrativeLayer, '{'},
			{prefix + ".atmosphere_layer", m.AtmosphereLayer, '{'},
			{prefix + ".migration_config", m.MigrationConfig, '{'},
			{prefix + ".fetch_chapter_ids", m.FetchChapterIDs, '['},
		} {
			if err := validateReferenceRawJSON(check.field, check.value, check.expected); err != nil {
				return err
			}
		}
		if len(bytes.TrimSpace(m.SampleTexts)) > 0 && !bytes.Equal(bytes.TrimSpace(m.SampleTexts), []byte("null")) {
			value := bytes.TrimSpace(m.SampleTexts)
			if !json.Valid(value) || (value[0] != '{' && value[0] != '[') {
				return fmt.Errorf("%w: %s.sample_texts must be a JSON object or array", ErrInvalidReferenceBundle, prefix)
			}
		}
		if mode == "replace" {
			key := referenceImportKey(m.Title, m.Author)
			if _, duplicate := incomingKeys[key]; duplicate {
				return fmt.Errorf("%w: duplicate title+author at item %d", ErrInvalidReferenceBundle, i+1)
			}
			incomingKeys[key] = struct{}{}
		}
		addReferenceImportBytes(&totalBytes, m.Title, m.Author, m.Genre, m.SourceURL, m.StyleCollection)
		addReferenceImportJSONBytes(&totalBytes, m.StyleLayer, m.NarrativeLayer, m.AtmosphereLayer,
			m.MigrationConfig, m.SampleTexts, m.FetchChapterIDs)

		totalChapters += len(item.Chapters)
		seenChapterNumbers := make(map[int]struct{}, len(item.Chapters))
		previousChapterNo := 0
		for j, chapter := range item.Chapters {
			chapterPrefix := fmt.Sprintf("%s chapter %d", prefix, j+1)
			if chapter.ChapterNo <= 0 {
				return fmt.Errorf("%w: %s has an invalid chapter number", ErrInvalidReferenceBundle, chapterPrefix)
			}
			if _, duplicate := seenChapterNumbers[chapter.ChapterNo]; duplicate {
				return fmt.Errorf("%w: %s contains duplicate chapter number %d", ErrInvalidReferenceBundle, prefix, chapter.ChapterNo)
			}
			if previousChapterNo > 0 && chapter.ChapterNo <= previousChapterNo {
				return fmt.Errorf("%w: %s chapter numbers must be strictly increasing", ErrInvalidReferenceBundle, prefix)
			}
			previousChapterNo = chapter.ChapterNo
			seenChapterNumbers[chapter.ChapterNo] = struct{}{}
			if err := validateReferenceString(chapterPrefix+".title", chapter.Title, maxReferenceChapterTitleRunes, true); err != nil {
				return err
			}
			if err := validateReferenceString(chapterPrefix+".chapter_id", chapter.ChapterID, maxReferenceChapterIDRunes, false); err != nil {
				return err
			}
			if strings.TrimSpace(chapter.Content) == "" {
				return fmt.Errorf("%w: %s has empty content", ErrInvalidReferenceBundle, chapterPrefix)
			}
			contentBytes := int64(len(chapter.Content))
			if contentBytes > maxChapterBytes {
				return fmt.Errorf("%w: %s content exceeds %d bytes", ErrInvalidReferenceBundle, chapterPrefix, maxChapterBytes)
			}
			addReferenceImportBytes(&totalBytes, chapter.ChapterID, chapter.Title, chapter.Content)
		}
		if ad := item.AnalysisData; ad != nil {
			for _, check := range []struct {
				field    string
				value    json.RawMessage
				expected byte
			}{
				{prefix + ".analysis_data.extracted_characters", ad.ExtractedCharacters, '['},
				{prefix + ".analysis_data.extracted_world", ad.ExtractedWorld, '{'},
				{prefix + ".analysis_data.extracted_outline", ad.ExtractedOutline, '['},
				{prefix + ".analysis_data.extracted_glossary", ad.ExtractedGlossary, '['},
				{prefix + ".analysis_data.extracted_foreshadowings", ad.ExtractedForeshadowings, '['},
			} {
				if err := validateReferenceRawJSON(check.field, check.value, check.expected); err != nil {
					return err
				}
			}
			addReferenceImportJSONBytes(&totalBytes, ad.ExtractedCharacters, ad.ExtractedWorld,
				ad.ExtractedOutline, ad.ExtractedGlossary, ad.ExtractedForeshadowings)
			if analysisBytes := int64(len(ad.ExtractedCharacters) + len(ad.ExtractedWorld) + len(ad.ExtractedOutline) +
				len(ad.ExtractedGlossary) + len(ad.ExtractedForeshadowings)); analysisBytes > referenceAnalysisImportMaxItemBytes {
				return fmt.Errorf("%w: %s.analysis_data exceeds %d bytes", ErrInvalidReferenceBundle, prefix, referenceAnalysisImportMaxItemBytes)
			}
		}
		if totalBytes > maxBundleBytes {
			return fmt.Errorf("%w: bundle content exceeds %d bytes", ErrInvalidReferenceBundle, maxBundleBytes)
		}
	}
	if totalChapters > 10_000 {
		return fmt.Errorf("%w: too many chapters", ErrInvalidReferenceBundle)
	}
	return nil
}

func sanitizeImportedStyleLayer(raw json.RawMessage, analysisJobID *string) json.RawMessage {
	value := bytes.TrimSpace(raw)
	if len(value) == 0 || bytes.Equal(value, []byte("null")) {
		return nil
	}
	var layer map[string]interface{}
	if json.Unmarshal(value, &layer) != nil || layer == nil {
		return raw
	}
	if analysisJobID == nil {
		delete(layer, "job_id")
	} else {
		layer["job_id"] = *analysisJobID
	}
	normalized, err := json.Marshal(layer)
	if err != nil {
		return raw
	}
	return normalized
}

// ListDownloadingRefs returns all reference_materials currently in 'downloading' or 'failed' state.
func (s *ReferenceService) ListDownloadingRefs(ctx context.Context, projectID string) ([]models.ReferenceMaterial, error) {
	rows, err := s.db.Query(ctx,
		`SELECT id, project_id, title, author, genre,
		        COALESCE(file_path,''), COALESCE(source_url,''),
		        COALESCE(style_layer,'{}'), COALESCE(narrative_layer,'{}'), COALESCE(atmosphere_layer,'{}'),
		        COALESCE(migration_config,'{}'), COALESCE(style_collection,''), status, created_at,
		        sample_texts,
		        COALESCE(fetch_status,'none'), COALESCE(fetch_done,0), COALESCE(fetch_total,0),
		        COALESCE(fetch_error,''), COALESCE(fetch_site,''), COALESCE(fetch_book_id,''),
		        COALESCE(fetch_chapter_ids,'[]'::jsonb)
		 FROM reference_materials
		 WHERE project_id=$1 AND fetch_status IN ('downloading','failed')
		 ORDER BY created_at DESC`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var refs []models.ReferenceMaterial
	for rows.Next() {
		var ref models.ReferenceMaterial
		if err := rows.Scan(
			&ref.ID, &ref.ProjectID, &ref.Title, &ref.Author, &ref.Genre,
			&ref.FilePath, &ref.SourceURL,
			rawJSONScanner{dst: &ref.StyleLayer},
			rawJSONScanner{dst: &ref.NarrativeLayer},
			rawJSONScanner{dst: &ref.AtmosphereLayer},
			rawJSONScanner{dst: &ref.MigrationConfig},
			&ref.StyleCollection, &ref.Status, &ref.CreatedAt,
			rawJSONScanner{dst: &ref.SampleTexts},
			&ref.FetchStatus, &ref.FetchDone, &ref.FetchTotal,
			&ref.FetchError, &ref.FetchSite, &ref.FetchBookID, rawJSONScanner{dst: &ref.FetchChapterIDs},
		); err != nil {
			return nil, err
		}
		refs = append(refs, ref)
	}
	return refs, rows.Err()
}

// nullableJSON returns nil when the raw message is empty or a JSON null,
// so it is stored as SQL NULL rather than an empty JSON object.
func nullableJSON(raw json.RawMessage) any {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	return raw
}
