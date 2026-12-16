package services

import (
	"context"
	"crypto/sha256"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
)

var referenceSourceChapterHeading = regexp.MustCompile(`^第.{1,6}[章节回]`)

const referenceSourceMaterializationPrefix = "source-materialized:"

// EnsureReferenceSourceChapters stores the normalized source text used by a
// deep-analysis task when the reference does not already have durable chapters.
// Source writes are resumable and committed in bounded chunks; no model or
// sidecar operation runs while a database transaction is open.
func (s *ReferenceService) EnsureReferenceSourceChapters(
	ctx context.Context,
	projectID, refID, expectedAnalysisJobID, text string,
) error {
	text = strings.TrimSpace(text)
	if int64(len(text)) > ReferenceImportMaxBytes() {
		return fmt.Errorf("reference source exceeds the %d byte portable import limit", ReferenceImportMaxBytes())
	}
	chapters := parseReferenceTextIntoChapters(text, refID)
	if len(chapters) == 0 {
		return fmt.Errorf("reference source contains no text chapters")
	}
	if len(chapters) > 10_000 {
		return fmt.Errorf("reference source has too many chapters")
	}

	marker := referenceSourceMaterializationMarker(text)
	for index := range chapters {
		chapters[index].ChapterID = fmt.Sprintf("%s%d", marker, index+1)
	}
	if err := validateMaterializedReferenceBytes(chapters); err != nil {
		return err
	}

	ready, err := s.referenceSourceMaterializationReady(ctx, projectID, refID, expectedAnalysisJobID, marker, len(chapters))
	if err != nil || ready {
		return err
	}

	for start := 0; start < len(chapters); {
		end := referenceChapterImportBatchEnd(chapters, start)
		if err := s.writeReferenceSourceMaterializationBatch(
			ctx, projectID, refID, expectedAnalysisJobID, marker, len(chapters), chapters[start:end],
		); err != nil {
			return err
		}
		start = end
	}

	ready, err = s.referenceSourceMaterializationReady(ctx, projectID, refID, expectedAnalysisJobID, marker, len(chapters))
	if err != nil {
		return err
	}
	if !ready {
		return fmt.Errorf("reference source materialization did not persist every chapter")
	}
	return nil
}

func referenceSourceMaterializationMarker(text string) string {
	digest := sha256.Sum256([]byte(text))
	return fmt.Sprintf("%s%x:", referenceSourceMaterializationPrefix, digest[:12])
}

func validateMaterializedReferenceBytes(chapters []models.ReferenceChapter) error {
	var total int64
	for _, chapter := range chapters {
		total += int64(len(chapter.ChapterID) + len(chapter.Title) + len(chapter.Content))
		if total > ReferenceImportMaxBytes() {
			return fmt.Errorf("materialized reference exceeds the %d byte portable import limit", ReferenceImportMaxBytes())
		}
	}
	return nil
}

func (s *ReferenceService) referenceSourceMaterializationReady(
	ctx context.Context,
	projectID, refID, expectedAnalysisJobID, marker string,
	expectedChapterCount int,
) (bool, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin reference source materialization state check: %w", err)
	}
	defer tx.Rollback(ctx)
	ready, err := referenceSourceMaterializationState(
		ctx, tx, projectID, refID, expectedAnalysisJobID, marker, expectedChapterCount,
	)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit reference source materialization state check: %w", err)
	}
	return ready, nil
}

func referenceSourceMaterializationState(
	ctx context.Context,
	tx *database.Tx,
	projectID, refID, expectedAnalysisJobID, marker string,
	expectedChapterCount int,
) (bool, error) {
	if expectedAnalysisJobID != "" {
		if err := lockReferenceDeepAnalysisLease(ctx, tx, expectedAnalysisJobID); err != nil {
			return false, err
		}
	} else if err := lockReferenceAnalysisLease(ctx, tx, refID); err != nil {
		return false, err
	}
	cleanupActive, err := referenceContentMutationLeaseActiveTx(ctx, tx, projectID)
	if err != nil {
		return false, err
	}
	if cleanupActive {
		return false, fmt.Errorf("%w: reference content cleanup is rebuilding project canon", ErrReferenceAnalysisBusy)
	}

	var activeAnalysisJobID, status string
	if err := tx.QueryRow(ctx,
		`SELECT COALESCE(analysis_job_id::text, ''), status
		 FROM reference_materials
		 WHERE id=$1 AND project_id=$2
		 FOR UPDATE`, refID, projectID,
	).Scan(&activeAnalysisJobID, &status); err != nil {
		if err == database.ErrNoRows {
			return false, fmt.Errorf("reference does not belong to project")
		}
		return false, fmt.Errorf("lock reference source materialization: %w", err)
	}
	if status == "deleting" || status == "importing" || status == "import_failed" {
		return false, ErrReferenceBusy
	}
	if expectedAnalysisJobID != "" && activeAnalysisJobID != expectedAnalysisJobID {
		return false, ErrReferenceDeepAnalysisLeaseLost
	}

	var total, materialized int
	if err := tx.QueryRow(ctx,
		`SELECT COUNT(*),
		        COALESCE(SUM(CASE WHEN chapter_id LIKE $2 THEN 1 ELSE 0 END), 0)
		 FROM reference_book_chapters
		 WHERE ref_id=$1 AND NOT is_deleted`, refID, marker+"%",
	).Scan(&total, &materialized); err != nil {
		return false, fmt.Errorf("inspect materialized reference chapters: %w", err)
	}
	if total > 0 && total != materialized {
		// Existing non-materialized chapters may be user-edited or downloaded.
		// Never overwrite them merely because an analysis task was retried.
		return true, nil
	}
	if total > expectedChapterCount {
		return false, fmt.Errorf("reference source has more materialized chapters than expected")
	}
	return total == expectedChapterCount && materialized == expectedChapterCount, nil
}

func (s *ReferenceService) writeReferenceSourceMaterializationBatch(
	ctx context.Context,
	projectID, refID, expectedAnalysisJobID, marker string,
	expectedChapterCount int,
	chapters []models.ReferenceChapter,
) error {
	if len(chapters) == 0 {
		return nil
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin materialized reference chapter batch: %w", err)
	}
	defer tx.Rollback(ctx)
	if _, err := referenceSourceMaterializationState(ctx, tx, projectID, refID, expectedAnalysisJobID, marker, expectedChapterCount); err != nil {
		return err
	}

	values := make([]string, 0, len(chapters))
	args := make([]interface{}, 0, len(chapters)*9+1)
	now := time.Now().UTC()
	for _, chapter := range chapters {
		base := len(args) + 1
		values = append(values, fmt.Sprintf(
			"($%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d)",
			base, base+1, base+2, base+3, base+4, base+5, base+6, base+7, base+8,
		))
		args = append(args,
			uuid.NewString(), refID, chapter.ChapterNo, chapter.ChapterID,
			chapter.Title, chapter.Content, len([]rune(chapter.Content)), false, now,
		)
	}
	markerPosition := len(args) + 1
	args = append(args, marker+"%")
	updated, err := tx.Exec(ctx,
		`INSERT INTO reference_book_chapters
		 (id,ref_id,chapter_no,chapter_id,title,content,word_count,is_deleted,created_at)
		 VALUES `+strings.Join(values, ",")+`
		 ON CONFLICT (ref_id, chapter_no) DO UPDATE SET
		   chapter_id=EXCLUDED.chapter_id,
		   title=EXCLUDED.title,
		   content=EXCLUDED.content,
		   word_count=EXCLUDED.word_count,
		   is_deleted=FALSE
		 WHERE reference_book_chapters.chapter_id LIKE $`+fmt.Sprint(markerPosition),
		args...,
	)
	if err != nil {
		return fmt.Errorf("write materialized reference chapter batch: %w", err)
	}
	if updated.RowsAffected() != int64(len(chapters)) {
		return ErrReferenceBusy
	}
	if _, err := rotateReferenceContentRevisionTx(ctx, tx, refID, projectID); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit materialized reference chapter batch: %w", err)
	}
	return nil
}

func parseReferenceTextIntoChapters(text, refID string) []models.ReferenceChapter {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}

	var chapters []models.ReferenceChapter
	currentTitle := ""
	currentLines := make([]string, 0)
	seenHeading := false
	flush := func() {
		content := strings.TrimSpace(strings.Join(currentLines, "\n"))
		currentLines = currentLines[:0]
		if content == "" {
			return
		}
		title := strings.TrimSpace(currentTitle)
		if title == "" {
			if seenHeading {
				title = "前言"
			} else {
				title = "全文"
			}
		}
		parts := splitReferenceChapterContent(content, referenceImportMaxChapterBytes())
		for partIndex, part := range parts {
			if strings.TrimSpace(part) == "" {
				continue
			}
			chapters = append(chapters, models.ReferenceChapter{
				RefID:     refID,
				ChapterNo: len(chapters) + 1,
				Title:     referenceChapterPartTitle(title, partIndex+1, len(parts)),
				Content:   part,
				WordCount: len([]rune(part)),
			})
		}
	}

	for _, line := range strings.Split(text, "\n") {
		if referenceSourceChapterHeading.MatchString(strings.TrimSpace(line)) {
			flush()
			seenHeading = true
			currentTitle = strings.TrimSpace(line)
			continue
		}
		currentLines = append(currentLines, line)
	}
	flush()
	return chapters
}

func splitReferenceChapterContent(content string, maxBytes int64) []string {
	content = strings.TrimSpace(content)
	if content == "" {
		return nil
	}
	if maxBytes <= 0 || int64(len(content)) <= maxBytes {
		return []string{content}
	}

	limit := int(maxBytes)
	parts := make([]string, 0, int64(len(content))/maxBytes+1)
	var current strings.Builder
	flush := func() {
		part := strings.TrimSpace(current.String())
		current.Reset()
		if part != "" {
			parts = append(parts, part)
		}
	}
	for _, line := range strings.SplitAfter(content, "\n") {
		for len(line) > 0 {
			remaining := limit - current.Len()
			if remaining <= 0 {
				flush()
				continue
			}
			if len(line) <= remaining {
				current.WriteString(line)
				line = ""
				continue
			}
			prefix := utf8PrefixWithinBytes(line, remaining)
			if prefix == "" {
				flush()
				continue
			}
			current.WriteString(prefix)
			line = line[len(prefix):]
			flush()
		}
	}
	flush()
	return parts
}

func utf8PrefixWithinBytes(value string, maxBytes int) string {
	if maxBytes <= 0 || value == "" {
		return ""
	}
	if len(value) <= maxBytes {
		return value
	}
	end := maxBytes
	for end > 0 && !utf8.ValidString(value[:end]) {
		end--
	}
	if end > 0 {
		return value[:end]
	}
	_, size := utf8.DecodeRuneInString(value)
	if size <= 0 {
		return ""
	}
	return value[:size]
}

func referenceChapterPartTitle(title string, part, total int) string {
	title = strings.TrimSpace(title)
	if title == "" {
		title = "全文"
	}
	if total <= 1 {
		return truncateReferenceTitle(title, maxReferenceChapterTitleRunes)
	}
	suffix := fmt.Sprintf(" (%d/%d)", part, total)
	allowed := maxReferenceChapterTitleRunes - len([]rune(suffix))
	return truncateReferenceTitle(title, allowed) + suffix
}

func truncateReferenceTitle(value string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(value)
	if len(runes) <= maxRunes {
		return value
	}
	return string(runes[:maxRunes])
}
