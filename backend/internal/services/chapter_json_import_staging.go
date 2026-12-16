package services

import (
	"context"
	"encoding/json"
	"fmt"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
)

type chapterJSONImportStage struct {
	token     string
	projectID string
	count     int
}

func (s *ChapterService) stageChapterJSONImport(
	ctx context.Context,
	projectID string,
	items []ChapterJSONImportItem,
) (*chapterJSONImportStage, error) {
	stage := &chapterJSONImportStage{
		token: uuid.New().String(), projectID: projectID, count: len(items),
	}
	cleanupOnFailure := true
	defer func() {
		if cleanupOnFailure {
			cleanupCtx, cancel := backgroundWriteContextFrom(ctx)
			defer cancel()
			_ = s.cleanupChapterJSONImportStage(cleanupCtx, stage)
		}
	}()

	rows := make([][]interface{}, 0, len(items))
	for index, item := range items {
		rows = append(rows, []interface{}{
			stage.token, index + 1, projectID, uuid.New().String(),
			uuid.New().String(), uuid.New().String(), item.ChapterNum, item.Title,
			item.Content, utf8.RuneCountInString(item.Content), item.Summary, item.Status,
		})
	}
	if err := executeBulkValues(ctx, s.db,
		`INSERT INTO chapter_json_import_staging
		 (stage_token,ordinal,project_id,chapter_id,before_snapshot_id,after_snapshot_id,
		  chapter_num,title,content,word_count,summary,status,created_at)`,
		rows, `,NOW()`, ``,
	); err != nil {
		return nil, fmt.Errorf("stage chapter JSON import: %w", err)
	}
	cleanupOnFailure = false
	return stage, nil
}

func verifyChapterJSONImportStage(
	ctx context.Context,
	tx *database.Tx,
	stage *chapterJSONImportStage,
) error {
	if stage == nil || stage.token == "" || stage.projectID == "" || stage.count <= 0 {
		return fmt.Errorf("chapter JSON import stage is missing")
	}
	var count, minimum, maximum int
	if err := tx.QueryRow(ctx,
		`SELECT COUNT(*),COALESCE(MIN(ordinal),0),COALESCE(MAX(ordinal),0)
		 FROM chapter_json_import_staging WHERE stage_token=$1 AND project_id=$2`,
		stage.token, stage.projectID,
	).Scan(&count, &minimum, &maximum); err != nil {
		return fmt.Errorf("verify chapter JSON import stage: %w", err)
	}
	if count != stage.count || minimum != 1 || maximum != stage.count {
		return fmt.Errorf(
			"chapter JSON import stage is incomplete: rows=%d range=%d-%d want=%d",
			count, minimum, maximum, stage.count,
		)
	}
	return nil
}

func snapshotStagedJSONImportChapters(
	ctx context.Context,
	tx *database.Tx,
	stage *chapterJSONImportStage,
	after bool,
) error {
	snapshotID := "stage.before_snapshot_id"
	source := "before_json_import"
	note := "before chapter JSON import"
	if after {
		snapshotID = "stage.after_snapshot_id"
		source = "json_imported"
		note = "chapter JSON import result"
	}
	_, err := tx.Exec(ctx,
		`INSERT INTO chapter_snapshots
		 (id,chapter_id,version,title,content,word_count,summary,gen_params,quality_report,
		  originality_score,source,note,created_at)
		 SELECT `+snapshotID+`,chapter.id,chapter.version,chapter.title,chapter.content,
		        chapter.word_count,chapter.summary,chapter.gen_params,chapter.quality_report,
		        chapter.originality_score,$3,$4,NOW()
		 FROM chapter_json_import_staging stage
		 JOIN chapters chapter
		   ON chapter.project_id=stage.project_id AND chapter.chapter_num=stage.chapter_num
		 WHERE stage.stage_token=$1 AND stage.project_id=$2
		 ON CONFLICT (chapter_id,version,source) DO NOTHING`,
		stage.token, stage.projectID, source, note,
	)
	if err != nil {
		return fmt.Errorf("snapshot staged chapter JSON import: %w", err)
	}
	return nil
}

func publishStagedJSONImportChapters(
	ctx context.Context,
	tx *database.Tx,
	stage *chapterJSONImportStage,
	genParams json.RawMessage,
) error {
	result, err := tx.Exec(ctx,
		`INSERT INTO chapters
		 (id,project_id,chapter_num,title,content,word_count,summary,gen_params,status,
		  version,post_process_status,created_at,updated_at)
		 SELECT chapter_id,project_id,chapter_num,title,content,word_count,summary,$3::jsonb,status,
		        1,'pending',NOW(),NOW()
		 FROM chapter_json_import_staging
		 WHERE stage_token=$1 AND project_id=$2
		 ORDER BY ordinal
		 ON CONFLICT (project_id,chapter_num) DO UPDATE SET
		   title=EXCLUDED.title,
		   content=EXCLUDED.content,
		   word_count=EXCLUDED.word_count,
		   summary=EXCLUDED.summary,
		   gen_params=EXCLUDED.gen_params,
		   status=EXCLUDED.status,
		   quality_report='{}',
		   originality_score=0,
		   genre_compliance_score=1.0,
		   genre_violations='[]',
		   input_tokens=0,
		   output_tokens=0,
		   review_comment='',
		   post_process_status='pending',
		   post_process_attempt_id=NULL,
		   post_process_task_id=NULL,
		   post_process_started_at=NULL,
		   post_processed_at=NULL,
		   version=chapters.version+1,
		   updated_at=NOW()`,
		stage.token, stage.projectID, genParams,
	)
	if err != nil {
		return fmt.Errorf("publish staged chapter JSON import: %w", err)
	}
	if result.RowsAffected() != int64(stage.count) {
		return fmt.Errorf("published %d chapter JSON rows, want %d", result.RowsAffected(), stage.count)
	}
	return nil
}

func (s *ChapterService) cleanupChapterJSONImportStage(
	ctx context.Context,
	stage *chapterJSONImportStage,
) error {
	if stage == nil || stage.token == "" || stage.projectID == "" {
		return nil
	}
	if _, err := s.db.Exec(ctx,
		`DELETE FROM chapter_json_import_staging WHERE stage_token=$1 AND project_id=$2`,
		stage.token, stage.projectID,
	); err != nil {
		return fmt.Errorf("cleanup chapter JSON import stage: %w", err)
	}
	return nil
}
