package services

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/models"
	"go.uber.org/zap"
)

const (
	chapterImportStageMaxChapters = 64
	chapterImportStageMaxBytes    = 1 << 20
	chapterImportCleanupBatchSize = 8
)

type chapterImportStageItem struct {
	Ordinal   int
	ChapterID string
	Title     string
	Content   string
	WordCount int
}

func buildChapterImportStageItems(chapters []map[string]interface{}) ([]chapterImportStageItem, string, error) {
	if err := validateAnalyzedImportChapters(chapters); err != nil {
		return nil, "", err
	}
	digest := sha256.New()
	items := make([]chapterImportStageItem, 0, len(chapters))
	for index, chapter := range chapters {
		title, _ := chapter["title"].(string)
		title = strings.TrimSpace(title)
		content, _ := chapter["content"].(string)
		writeChapterImportDigestPart(digest, title)
		writeChapterImportDigestPart(digest, content)
		items = append(items, chapterImportStageItem{
			Ordinal:   index + 1,
			ChapterID: uuid.New().String(),
			Title:     title,
			Content:   content,
			WordCount: utf8.RuneCountInString(content),
		})
	}
	return items, hex.EncodeToString(digest.Sum(nil)), nil
}

func writeChapterImportDigestPart(digest hash.Hash, value string) {
	var size [8]byte
	binary.BigEndian.PutUint64(size[:], uint64(len(value)))
	_, _ = digest.Write(size[:])
	_, _ = digest.Write([]byte(value))
}

func chapterImportStageChunkEnd(items []chapterImportStageItem, start int) int {
	end := start
	bytesInChunk := 0
	for end < len(items) && end-start < chapterImportStageMaxChapters {
		itemBytes := len(items[end].Title) + len(items[end].Content)
		if end > start && bytesInChunk+itemBytes > chapterImportStageMaxBytes {
			break
		}
		bytesInChunk += itemBytes
		end++
	}
	return end
}

func (s *ImportService) prepareChapterImportStage(
	ctx context.Context,
	imp *models.ChapterImport,
	total int,
	resultHash string,
	reJSON json.RawMessage,
) (string, int, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return "", 0, fmt.Errorf("begin chapter import staging: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockChapterImportLease(ctx, tx, imp.ID); err != nil {
		return "", 0, err
	}

	var status, storedHash string
	var stageToken *string
	var storedTotal, processed int
	if err := tx.QueryRow(ctx,
		`SELECT status,stage_token,result_hash,total_chapters,processed_chapters
		 FROM chapter_imports WHERE id=$1 AND project_id=$2 FOR UPDATE`, imp.ID, imp.ProjectID,
	).Scan(&status, &stageToken, &storedHash, &storedTotal, &processed); err != nil {
		return "", 0, fmt.Errorf("lock chapter import staging state: %w", err)
	}
	if status != "processing" {
		return "", 0, ErrChapterImportStateChanged
	}

	resume := stageToken != nil && *stageToken != "" && storedHash == resultHash && storedTotal == total && processed >= 0 && processed <= total
	if resume {
		var count, minOrdinal, maxOrdinal int
		if err := tx.QueryRow(ctx,
			`SELECT COUNT(*),COALESCE(MIN(ordinal),0),COALESCE(MAX(ordinal),0)
			 FROM chapter_import_staging WHERE import_id=$1 AND stage_token=$2`, imp.ID, *stageToken,
		).Scan(&count, &minOrdinal, &maxOrdinal); err != nil {
			return "", 0, fmt.Errorf("inspect chapter import stage: %w", err)
		}
		resume = count == processed && ((processed == 0 && minOrdinal == 0 && maxOrdinal == 0) || (minOrdinal == 1 && maxOrdinal == processed))
	}

	token := ""
	if resume {
		token = *stageToken
	} else {
		token = uuid.New().String()
		processed = 0
	}
	updated, err := tx.Exec(ctx,
		`UPDATE chapter_imports
		 SET stage_token=$3,result_hash=$4,total_chapters=$5,processed_chapters=$6,
		     reverse_engineered=$7,error_message='',updated_at=NOW()
		 WHERE id=$1 AND project_id=$2 AND status='processing'`,
		imp.ID, imp.ProjectID, token, resultHash, total, processed, reJSON)
	if err != nil {
		return "", 0, fmt.Errorf("prepare chapter import stage: %w", err)
	}
	if updated.RowsAffected() != 1 {
		return "", 0, ErrChapterImportStateChanged
	}
	if err := tx.Commit(ctx); err != nil {
		return "", 0, fmt.Errorf("commit chapter import staging state: %w", err)
	}
	return token, processed, nil
}

func (s *ImportService) writeChapterImportStageChunk(
	ctx context.Context,
	imp *models.ChapterImport,
	stageToken string,
	items []chapterImportStageItem,
	start int,
	end int,
) error {
	if len(items) == 0 || end <= start {
		return fmt.Errorf("invalid empty chapter import stage chunk")
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin chapter import stage chunk: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockChapterImportLease(ctx, tx, imp.ID); err != nil {
		return err
	}

	rows := make([][]interface{}, 0, len(items))
	chunkNum := items[0].Ordinal
	for _, item := range items {
		rows = append(rows, []interface{}{
			imp.ID, stageToken, item.Ordinal, chunkNum, item.ChapterID, item.Title, item.Content, item.WordCount,
		})
	}
	if err := executeBulkValues(ctx, tx,
		`INSERT INTO chapter_import_staging
		 (import_id,stage_token,ordinal,chunk_num,chapter_id,title,content,word_count,created_at)`,
		rows, `,NOW()`, `ON CONFLICT (import_id,stage_token,ordinal) DO NOTHING`,
	); err != nil {
		return fmt.Errorf("write chapter import stage chunk: %w", err)
	}
	var staged int
	if err := tx.QueryRow(ctx,
		`SELECT COUNT(*) FROM chapter_import_staging
		 WHERE import_id=$1 AND stage_token=$2 AND ordinal BETWEEN $3 AND $4`,
		imp.ID, stageToken, start+1, end,
	).Scan(&staged); err != nil {
		return fmt.Errorf("verify chapter import stage chunk: %w", err)
	}
	if staged != len(items) {
		return fmt.Errorf("chapter import stage chunk contains %d rows, want %d", staged, len(items))
	}
	updated, err := tx.Exec(ctx,
		`UPDATE chapter_imports SET processed_chapters=$5,updated_at=NOW()
		 WHERE id=$1 AND project_id=$2 AND status='processing' AND stage_token=$3 AND processed_chapters=$4`,
		imp.ID, imp.ProjectID, stageToken, start, end)
	if err != nil {
		return fmt.Errorf("advance chapter import stage progress: %w", err)
	}
	if updated.RowsAffected() != 1 {
		return ErrChapterImportStateChanged
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit chapter import stage chunk: %w", err)
	}
	return nil
}

func (s *ImportService) tryFinalizeStagedImport(ctx context.Context, imp *models.ChapterImport) (bool, error) {
	var status string
	var stageToken *string
	var total, processed, count, minOrdinal, maxOrdinal int
	if err := s.db.QueryRow(ctx,
		`SELECT chapter_import.status,chapter_import.stage_token,
		        chapter_import.total_chapters,chapter_import.processed_chapters,
		        COUNT(stage.ordinal),COALESCE(MIN(stage.ordinal),0),COALESCE(MAX(stage.ordinal),0)
		 FROM chapter_imports chapter_import
		 LEFT JOIN chapter_import_staging stage
		   ON stage.import_id=chapter_import.id AND stage.stage_token=chapter_import.stage_token
		 WHERE chapter_import.id=$1 AND chapter_import.project_id=$2
		 GROUP BY chapter_import.status,chapter_import.stage_token,
		          chapter_import.total_chapters,chapter_import.processed_chapters`,
		imp.ID, imp.ProjectID,
	).Scan(&status, &stageToken, &total, &processed, &count, &minOrdinal, &maxOrdinal); err != nil {
		return false, fmt.Errorf("inspect resumable chapter import stage: %w", err)
	}
	ready := status == "processing" && stageToken != nil && *stageToken != "" && total > 0 &&
		processed == total && count == total && minOrdinal == 1 && maxOrdinal == total
	if !ready {
		return false, nil
	}
	if err := s.finalizeChapterImportStage(ctx, imp.ID, imp.ProjectID); err != nil {
		return false, err
	}
	return true, nil
}

func (s *ImportService) finalizeChapterImportStage(ctx context.Context, importID, projectID string) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin chapter import finalization: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockChapterImportLease(ctx, tx, importID); err != nil {
		return err
	}
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return err
	}
	if err := rejectActiveChapterWritersForJSONImport(ctx, tx, projectID); err != nil {
		return err
	}

	var status, stageToken string
	var total, processed int
	var reJSON json.RawMessage
	if err := tx.QueryRow(ctx,
		`SELECT status,COALESCE(stage_token::text,''),total_chapters,processed_chapters,reverse_engineered
		 FROM chapter_imports WHERE id=$1 AND project_id=$2 FOR UPDATE`, importID, projectID,
	).Scan(&status, &stageToken, &total, &processed, rawJSONScanner{dst: &reJSON}); err != nil {
		return fmt.Errorf("lock staged chapter import: %w", err)
	}
	if status != "processing" || stageToken == "" || total <= 0 || processed != total {
		return ErrChapterImportStateChanged
	}
	var count, minOrdinal, maxOrdinal int
	if err := tx.QueryRow(ctx,
		`SELECT COUNT(*),COALESCE(MIN(ordinal),0),COALESCE(MAX(ordinal),0)
		 FROM chapter_import_staging WHERE import_id=$1 AND stage_token=$2`, importID, stageToken,
	).Scan(&count, &minOrdinal, &maxOrdinal); err != nil {
		return fmt.Errorf("verify completed chapter import stage: %w", err)
	}
	if count != total || minOrdinal != 1 || maxOrdinal != total {
		return fmt.Errorf("chapter import stage is incomplete: rows=%d range=%d-%d total=%d", count, minOrdinal, maxOrdinal, total)
	}

	// Imported chapters intentionally bypass generation-order guards. All large
	// bodies are already staged, so this transaction contains only the shortest
	// atomic promotion needed to keep partially imported chapters invisible.
	if _, err := tx.Exec(ctx, "SET LOCAL app.bypass_sequence_guard = 'true'"); err != nil {
		return fmt.Errorf("set chapter import sequence bypass: %w", err)
	}
	var maxSeq int
	if err := tx.QueryRow(ctx,
		`SELECT COALESCE(MAX(chapter_num),0) FROM chapters WHERE project_id=$1`, projectID,
	).Scan(&maxSeq); err != nil {
		return fmt.Errorf("query current chapter sequence: %w", err)
	}
	if len(reJSON) > 2 {
		if err := invalidateProjectNarrativeReviews(ctx, tx, projectID); err != nil {
			return err
		}
	} else if err := invalidateNarrativeAndQualityReviewsFromChapter(ctx, tx, projectID, maxSeq+1); err != nil {
		return err
	}

	inserted, err := tx.Exec(ctx,
		`INSERT INTO chapters
		 (id,project_id,title,content,chapter_num,word_count,status,post_process_status,created_at,updated_at)
		 SELECT chapter_id,$3,
		        CASE WHEN title='' THEN '未命名' ELSE title END,
		        content,$4 + ordinal,word_count,'draft','pending',NOW(),NOW()
		 FROM chapter_import_staging
		 WHERE import_id=$1 AND stage_token=$2
		 ORDER BY ordinal`,
		importID, stageToken, projectID, maxSeq)
	if err != nil {
		return fmt.Errorf("promote staged import chapters: %w", err)
	}
	if inserted.RowsAffected() != int64(total) {
		return fmt.Errorf("promoted %d chapter rows, want %d", inserted.RowsAffected(), total)
	}
	if len(reJSON) > 2 {
		if err := writeReverseEngineeredImport(ctx, tx, projectID, reJSON); err != nil {
			return err
		}
	}
	completed, err := tx.Exec(ctx,
		`UPDATE chapter_imports
		 SET status='completed',error_message='',updated_at=NOW()
		 WHERE id=$1 AND project_id=$2 AND status='processing' AND stage_token=$3
		   AND total_chapters=$4 AND processed_chapters=$4`,
		importID, projectID, stageToken, total)
	if err != nil {
		return fmt.Errorf("complete staged chapter import: %w", err)
	}
	if completed.RowsAffected() != 1 {
		return ErrChapterImportStateChanged
	}
	if _, err := queueProjectRAGRebuildAfterMutation(ctx, tx, projectID); err != nil {
		return fmt.Errorf("queue RAG rebuild after staged chapter import: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit staged chapter import: %w", err)
	}

	cleanupCtx, cancel := backgroundWriteContextFrom(ctx)
	defer cancel()
	if err := s.cleanupChapterImportStage(cleanupCtx, importID); err != nil && s.logger != nil {
		s.logger.Warn("completed chapter import staging cleanup failed",
			zap.String("import_id", importID), zap.Error(err))
	}
	return nil
}

func (s *ImportService) cleanupChapterImportStage(ctx context.Context, importID string) error {
	rows, err := s.db.Query(ctx,
		`SELECT stage_token::text,chunk_num
		 FROM chapter_import_staging WHERE import_id=$1
		 GROUP BY stage_token,chunk_num ORDER BY stage_token,chunk_num`, importID)
	if err != nil {
		return fmt.Errorf("list chapter import staging chunks: %w", err)
	}
	type chunkKey struct {
		token string
		chunk int
	}
	chunks := make([]chunkKey, 0)
	for rows.Next() {
		var key chunkKey
		if err := rows.Scan(&key.token, &key.chunk); err != nil {
			rows.Close()
			return fmt.Errorf("scan chapter import staging chunk: %w", err)
		}
		chunks = append(chunks, key)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate chapter import staging chunks: %w", err)
	}
	rows.Close()
	for offset := 0; offset < len(chunks); offset += chapterImportCleanupBatchSize {
		end := min(offset+chapterImportCleanupBatchSize, len(chunks))
		var query strings.Builder
		query.WriteString(`DELETE FROM chapter_import_staging WHERE import_id=$1 AND (`)
		args := make([]interface{}, 0, 1+(end-offset)*2)
		args = append(args, importID)
		for index, key := range chunks[offset:end] {
			if index > 0 {
				query.WriteString(" OR ")
			}
			tokenParam := len(args) + 1
			args = append(args, key.token)
			chunkParam := len(args) + 1
			args = append(args, key.chunk)
			fmt.Fprintf(&query, "(stage_token=$%d AND chunk_num=$%d)", tokenParam, chunkParam)
		}
		query.WriteByte(')')
		if _, err := s.db.Exec(ctx, query.String(), args...); err != nil {
			return fmt.Errorf("delete chapter import staging chunks %d-%d: %w", offset+1, end, err)
		}
	}
	return nil
}
