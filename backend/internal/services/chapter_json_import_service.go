package services

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
	"github.com/novelbuilder/backend/internal/workflow"
	"go.uber.org/zap"
)

var ErrInvalidChapterJSONImport = errors.New("invalid chapter JSON import")

const (
	maxChapterJSONImportItems        = 10_000
	maxChapterJSONImportChapterNum   = 10_000_000
	maxChapterJSONImportTitleRunes   = 200
	maxChapterJSONImportContentRunes = 5_000_000
	maxChapterJSONImportSummaryRunes = 100_000
	maxChapterJSONImportContentBytes = 64 << 20
)

type ChapterJSONImportItem struct {
	ChapterNum int
	Title      string
	Content    string
	Summary    string
	Status     string
}

// ChapterImportRevision describes the destination, not the versions carried
// by a portable export. Both callers traverse chapters in chapter_num order.
func ChapterImportRevision(projectID string, from int, chapters []models.Chapter) string {
	h := newChapterRevision(projectID, from)
	for i := range chapters {
		if chapters[i].ChapterNum >= from {
			hashChapterRevision(h, &chapters[i])
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func newChapterRevision(projectID string, from int) hash.Hash {
	h := sha256.New()
	fmt.Fprintf(h, "chapters-v1:%s:%d\n", projectID, from)
	return h
}

func hashChapterRevision(h hash.Hash, ch *models.Chapter) {
	fmt.Fprintf(h, "%d:%s:%d:%s:%s:%d\n", ch.ChapterNum, ch.ID, ch.Version,
		ch.Status, ch.PostProcessStatus, ch.UpdatedAt.UnixNano())
}

// ImportJSONChapters atomically replaces or inserts a portable chapter set.
// The LLM/vector work is deliberately outside this transaction; SQL writes are
// grouped into bounded multi-row statements so a full novel import does not
// issue one database round trip per chapter.
func (s *ChapterService) ImportJSONChapters(
	ctx context.Context,
	projectID string,
	items []ChapterJSONImportItem,
) error {
	return s.ImportJSONChaptersAtRevision(ctx, projectID, items, "")
}

// ImportJSONChaptersAtRevision checks the confirmation snapshot under the
// project lock. Existing API clients can still import a standalone v1 bundle.
func (s *ChapterService) ImportJSONChaptersAtRevision(
	ctx context.Context,
	projectID string,
	items []ChapterJSONImportItem,
	expectedRevision string,
) error {
	if strings.TrimSpace(projectID) == "" || len(items) == 0 {
		return fmt.Errorf("%w: project_id and chapters are required", ErrInvalidChapterJSONImport)
	}
	items, err := normalizeChapterJSONImportItems(items)
	if err != nil {
		return err
	}
	chapterNums := make([]int, 0, len(items))
	seen := make(map[int]struct{}, len(items))
	for _, item := range items {
		if _, duplicate := seen[item.ChapterNum]; duplicate {
			return fmt.Errorf("%w: duplicate chapter_num %d", ErrInvalidChapterJSONImport, item.ChapterNum)
		}
		seen[item.ChapterNum] = struct{}{}
		chapterNums = append(chapterNums, item.ChapterNum)
	}
	sort.Ints(chapterNums)
	genParams, err := json.Marshal(map[string]string{"source": "chapter_json_import"})
	if err != nil {
		return fmt.Errorf("encode chapter JSON import metadata: %w", err)
	}
	stage, err := s.stageChapterJSONImport(ctx, projectID, items)
	if err != nil {
		return err
	}
	defer func() {
		cleanupCtx, cancel := backgroundWriteContextFrom(ctx)
		defer cancel()
		if cleanupErr := s.cleanupChapterJSONImportStage(cleanupCtx, stage); cleanupErr != nil && s.logger != nil {
			s.logger.Warn("chapter JSON import staging cleanup failed", zap.Error(cleanupErr))
		}
	}()

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin chapter JSON import: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return err
	}
	if err := rejectActiveChapterWritersForJSONImport(ctx, tx, projectID); err != nil {
		return err
	}
	if err := verifyChapterJSONImportStage(ctx, tx, stage); err != nil {
		return err
	}
	existingDownstream, err := chapterNumsAtOrAfterTx(ctx, tx, projectID, chapterNums[0], expectedRevision)
	if err != nil {
		return err
	}
	impactedChapterNums := mergeChapterNums(chapterNums, existingDownstream)
	nonImportedDownstream := excludeChapterNums(existingDownstream, chapterNums)
	if err := snapshotStagedJSONImportChapters(ctx, tx, stage, false); err != nil {
		return err
	}
	if err := s.RollbackChapterSettlementsForImport(ctx, tx, projectID, impactedChapterNums); err != nil {
		return err
	}
	if err := publishStagedJSONImportChapters(ctx, tx, stage, genParams); err != nil {
		return err
	}
	if len(nonImportedDownstream) > 0 {
		if _, err := tx.Exec(ctx,
			`UPDATE chapters
			 SET summary='',
			     status=CASE WHEN content<>'' THEN 'needs_recheck' ELSE status END,
			     post_process_status='pending',
			     post_process_attempt_id=NULL,post_process_task_id=NULL,
			     post_process_started_at=NULL,post_processed_at=NULL,updated_at=NOW()
			 WHERE project_id=$1 AND chapter_num=ANY($2::int[])`,
			projectID, nonImportedDownstream,
		); err != nil {
			return fmt.Errorf("invalidate downstream chapters after JSON import: %w", err)
		}
	}
	if _, err := tx.Exec(ctx,
		`UPDATE chapters
		 SET volume_id=(
		   SELECT volume.id FROM volumes volume
		   WHERE volume.project_id=chapters.project_id
		     AND chapters.chapter_num BETWEEN volume.chapter_start AND volume.chapter_end
		   ORDER BY volume.volume_num, volume.id LIMIT 1
		 )
		 WHERE project_id=$2 AND chapter_num IN (
		   SELECT chapter_num FROM chapter_json_import_staging
		   WHERE stage_token=$1 AND project_id=$2
		 )`,
		stage.token, projectID,
	); err != nil {
		return fmt.Errorf("bind imported chapters to volumes: %w", err)
	}
	if err := snapshotStagedJSONImportChapters(ctx, tx, stage, true); err != nil {
		return err
	}
	if _, err := queueProjectRAGRebuildAfterMutation(ctx, tx, projectID); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit chapter JSON import: %w", err)
	}

	s.InvalidateProjectChapterCaches(ctx, projectID, chapterNums)
	s.InvalidateProjectChapterCachesForReprocessing(ctx, projectID, nonImportedDownstream)
	return nil
}

func chapterNumsAtOrAfterTx(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
	chapterStart int,
	expectedRevision string,
) ([]int, error) {
	// Compare in the existing ordered scan, before saving any snapshots or
	// invalidating work. Never load chapter bodies or make a query per item.
	rows, err := tx.Query(ctx,
		`SELECT chapter_num,id,version,status,COALESCE(post_process_status,'not_required'),updated_at
		 FROM chapters WHERE project_id=$1 AND chapter_num>=$2 ORDER BY chapter_num FOR UPDATE`,
		projectID, chapterStart,
	)
	if err != nil {
		return nil, fmt.Errorf("load downstream chapters for JSON import: %w", err)
	}
	defer rows.Close()
	h := newChapterRevision(projectID, chapterStart)
	chapterNums := make([]int, 0)
	for rows.Next() {
		var ch models.Chapter
		if err := rows.Scan(&ch.ChapterNum, &ch.ID, &ch.Version, &ch.Status, &ch.PostProcessStatus, &ch.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan downstream chapter for JSON import: %w", err)
		}
		if expectedRevision != "" {
			hashChapterRevision(h, &ch)
		}
		chapterNums = append(chapterNums, ch.ChapterNum)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate downstream chapters for JSON import: %w", err)
	}
	if expectedRevision != "" && hex.EncodeToString(h.Sum(nil)) != expectedRevision {
		return nil, workflow.ErrOptimisticLock
	}
	return chapterNums, nil
}

func mergeChapterNums(groups ...[]int) []int {
	seen := make(map[int]struct{})
	for _, group := range groups {
		for _, chapterNum := range group {
			if chapterNum > 0 {
				seen[chapterNum] = struct{}{}
			}
		}
	}
	merged := make([]int, 0, len(seen))
	for chapterNum := range seen {
		merged = append(merged, chapterNum)
	}
	sort.Ints(merged)
	return merged
}

func excludeChapterNums(candidates, excluded []int) []int {
	blocked := make(map[int]struct{}, len(excluded))
	for _, chapterNum := range excluded {
		blocked[chapterNum] = struct{}{}
	}
	result := make([]int, 0, len(candidates))
	for _, chapterNum := range candidates {
		if _, exists := blocked[chapterNum]; !exists {
			result = append(result, chapterNum)
		}
	}
	return result
}

func normalizeChapterJSONImportItems(items []ChapterJSONImportItem) ([]ChapterJSONImportItem, error) {
	if len(items) == 0 || len(items) > maxChapterJSONImportItems {
		return nil, fmt.Errorf("%w: chapters must contain 1-%d items", ErrInvalidChapterJSONImport, maxChapterJSONImportItems)
	}
	allowedStatuses := map[string]bool{
		"draft": true, "needs_recheck": true, "pending_review": true,
		"rejected": true, "approved": true,
	}
	normalized := make([]ChapterJSONImportItem, len(items))
	totalContentBytes := 0
	for index, item := range items {
		if item.ChapterNum <= 0 || item.ChapterNum > maxChapterJSONImportChapterNum {
			return nil, fmt.Errorf("%w: chapter_num must be between 1 and %d", ErrInvalidChapterJSONImport, maxChapterJSONImportChapterNum)
		}
		item.Title = CanonicalChapterTitle(item.Title, item.ChapterNum)
		if item.Title == "" {
			item.Title = untitledChapterTitle("")
		}
		if utf8.RuneCountInString(item.Title) > maxChapterJSONImportTitleRunes {
			return nil, fmt.Errorf("%w: chapter %d title exceeds %d characters", ErrInvalidChapterJSONImport, index+1, maxChapterJSONImportTitleRunes)
		}
		item.Content = strings.TrimSpace(item.Content)
		if item.Content == "" {
			return nil, fmt.Errorf("%w: chapter %d content is empty", ErrInvalidChapterJSONImport, index+1)
		}
		if utf8.RuneCountInString(item.Content) > maxChapterJSONImportContentRunes {
			return nil, fmt.Errorf("%w: chapter %d content exceeds %d characters", ErrInvalidChapterJSONImport, index+1, maxChapterJSONImportContentRunes)
		}
		totalContentBytes += len(item.Content)
		if totalContentBytes > maxChapterJSONImportContentBytes {
			return nil, fmt.Errorf("%w: total chapter content exceeds %d bytes", ErrInvalidChapterJSONImport, maxChapterJSONImportContentBytes)
		}
		item.Summary = strings.TrimSpace(item.Summary)
		if utf8.RuneCountInString(item.Summary) > maxChapterJSONImportSummaryRunes {
			return nil, fmt.Errorf("%w: chapter %d summary exceeds %d characters", ErrInvalidChapterJSONImport, index+1, maxChapterJSONImportSummaryRunes)
		}
		item.Status = strings.ToLower(strings.TrimSpace(item.Status))
		if item.Status == "" {
			item.Status = "draft"
		}
		if !allowedStatuses[item.Status] {
			return nil, fmt.Errorf("%w: unsupported chapter status %q", ErrInvalidChapterJSONImport, item.Status)
		}
		if item.Status == "approved" || item.Status == "pending_review" {
			item.Status = "needs_recheck"
		}
		normalized[index] = item
	}
	return normalized, nil
}

func rejectActiveChapterWritersForJSONImport(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
) error {
	currentTaskID := operationTaskFromContext(ctx).ID
	args := []interface{}{projectID}
	currentTaskFilter := ""
	if currentTaskID != "" {
		// A parameter compared to '' is inferred as TEXT by PostgreSQL and
		// cannot also be compared with the UUID task ID. Omit the exclusion
		// for manual imports; queue imports exclude their own UUID only.
		currentTaskFilter = " AND id<>$2"
		args = append(args, currentTaskID)
	}
	var busy bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(
		   SELECT 1 FROM task_queue
		   WHERE project_id=$1`+currentTaskFilter+`
		     AND status IN ('pending','running','paused')
		     AND task_type IN (
		       'chapter_generate','chapter_batch_generate','chapter_regenerate',
		       'generate_next_chapter','chapter_import_process'
		     )
		 ) OR EXISTS(
		   SELECT 1 FROM agent_sessions
		   WHERE project_id=$1
		     AND task_type IN ('generate_chapter','batch_generate_chapter')
		     AND status IN ('starting','queued','running','syncing')
		 )`, args...,
	).Scan(&busy); err != nil {
		return fmt.Errorf("check active chapter writers before JSON import: %w", err)
	}
	if busy {
		return fmt.Errorf("%w: pause, cancel, or finish active chapter writing before importing JSON", ErrChapterMutationBusy)
	}
	return nil
}
