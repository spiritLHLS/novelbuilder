package services

import (
	"context"
	"fmt"
	"sort"

	"github.com/novelbuilder/backend/internal/database"
)

// clearChapterDerivedStateTx is the single-chapter compatibility wrapper. The
// batch implementation below is used by project stop/recovery paths so a large
// chapter batch never turns cleanup into one transaction per chapter.
func clearChapterDerivedStateTx(ctx context.Context, tx *database.Tx, chapterID string) error {
	var projectID string
	var chapterNum int
	if err := tx.QueryRow(ctx,
		`SELECT project_id, chapter_num FROM chapters WHERE id=$1`, chapterID,
	).Scan(&projectID, &chapterNum); err != nil {
		return fmt.Errorf("resolve chapter review boundary: %w", err)
	}
	return clearChapterDerivedStatesTx(ctx, tx, projectID, []string{chapterID}, chapterNum)
}

// clearChapterDerivedStatesTx clears all relational artifacts for a bounded set
// of chapters with a fixed number of set-based statements. Remote vector/cache
// cleanup is deliberately queued by the caller after the transaction commits.
func clearChapterDerivedStatesTx(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
	chapterIDs []string,
	chapterStart int,
) error {
	ids := uniqueChapterIDs(chapterIDs)
	if len(ids) == 0 {
		return nil
	}
	if projectID == "" || chapterStart <= 0 {
		return fmt.Errorf("clear chapter derived state: project and positive chapter boundary are required")
	}
	if err := invalidateNarrativeAndQualityReviewsFromChapter(ctx, tx, projectID, chapterStart); err != nil {
		return err
	}
	if err := reverseChapterResourceChangesForIDsTx(ctx, tx, projectID, ids); err != nil {
		return err
	}

	chapterIDsQuery := `SELECT id FROM chapters WHERE project_id=$1 AND id=ANY($2::uuid[])`
	chapterTextIDsQuery := `SELECT CAST(id AS TEXT) FROM chapters WHERE project_id=$1 AND id=ANY($2::uuid[])`
	batch := &database.Batch{}
	batch.Queue(
		`UPDATE volumes SET status='draft', review_comment='', updated_at=NOW()
		 WHERE project_id=$1 AND status IN ('pending_review','approved','rejected')
		   AND id IN (SELECT volume_id FROM chapters WHERE project_id=$1 AND id=ANY($2::uuid[]))`,
		projectID, ids)
	batch.Queue(
		`DELETE FROM content_dependencies
		 WHERE project_id=$1 AND dependent_type='chapter'
		   AND dependent_id IN (`+chapterIDsQuery+`)`, projectID, ids)
	batch.Queue(
		`DELETE FROM chapter_summaries
		 WHERE chapter_id IN (`+chapterIDsQuery+`)`, projectID, ids)
	batch.Queue(
		`DELETE FROM chapter_similarity_log
		 WHERE project_id=$1 AND (chapter_id IN (`+chapterIDsQuery+`)
		   OR similar_chapter_id IN (`+chapterIDsQuery+`))`, projectID, ids)
	batch.Queue(
		`DELETE FROM graph_sync_log
		 WHERE project_id=$1 AND entity_type='chapter'
		   AND entity_id IN (`+chapterIDsQuery+`)`, projectID, ids)
	batch.Queue(
		`DELETE FROM vector_store
		 WHERE project_id=$1 AND source_id IN (`+chapterTextIDsQuery+`)`, projectID, ids)
	batch.Queue(
		`DELETE FROM foreshadowings
		 WHERE project_id=$1 AND origin='auto_extracted'
		   AND embed_chapter_id IN (`+chapterIDsQuery+`)`, projectID, ids)
	batch.Queue(
		`UPDATE workflow_steps SET status='needs_recheck', version=version+1, reviewed_at=NULL
		 WHERE output_ref IN (`+chapterIDsQuery+`) AND status<>'needs_recheck'
		   AND run_id IN (SELECT id FROM workflow_runs WHERE project_id=$1 AND status='running')`,
		projectID, ids)
	results := tx.SendBatch(ctx, batch)
	for index := 0; index < batch.Len(); index++ {
		if _, err := results.Exec(); err != nil {
			_ = results.Close()
			return fmt.Errorf("clear chapter derived state batch %d: %w", index+1, err)
		}
	}
	if err := results.Close(); err != nil {
		return fmt.Errorf("close chapter derived state cleanup: %w", err)
	}
	if err := advanceProjectRAGSourceRevisionForDirectWrite(ctx, tx, projectID); err != nil {
		return fmt.Errorf("advance RAG source revision after chapter derived cleanup: %w", err)
	}
	return nil
}

func uniqueChapterIDs(chapterIDs []string) []string {
	seen := make(map[string]struct{}, len(chapterIDs))
	ids := make([]string, 0, len(chapterIDs))
	for _, id := range chapterIDs {
		if id == "" {
			continue
		}
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func reverseChapterResourceChangesTx(ctx context.Context, tx *database.Tx, chapterID string) error {
	return reverseChapterResourceChangesForIDsTx(ctx, tx, "", []string{chapterID})
}

func reverseChapterResourceChangesForIDsTx(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
	chapterIDs []string,
) error {
	ids := uniqueChapterIDs(chapterIDs)
	if len(ids) == 0 {
		return nil
	}
	resourceFilter := ""
	args := []interface{}{ids}
	if projectID != "" {
		resourceFilter = " AND project_id=$2"
		args = append(args, projectID)
	}
	if _, err := tx.Exec(ctx,
		`UPDATE story_resources
		 SET quantity=quantity-COALESCE((
		   SELECT SUM(change.delta) FROM story_resource_changes change
		   WHERE change.resource_id=story_resources.id
		     AND change.chapter_id=ANY($1::uuid[])
		 ),0), updated_at=NOW()
		 WHERE id IN (
		   SELECT resource_id FROM story_resource_changes WHERE chapter_id=ANY($1::uuid[])
		 )`+resourceFilter, args...,
	); err != nil {
		return fmt.Errorf("reverse chapter resource changes: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`DELETE FROM story_resource_changes WHERE chapter_id=ANY($1::uuid[])`, ids,
	); err != nil {
		return fmt.Errorf("delete reversed chapter resource changes: %w", err)
	}
	return nil
}

func reverseImportedChapterResourceChangesTx(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
	chapterNums []int,
) error {
	if len(chapterNums) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx,
		`UPDATE story_resources
		 SET quantity=quantity-COALESCE((
		   SELECT SUM(change.delta)
		   FROM story_resource_changes change
		   JOIN chapters chapter ON chapter.id=change.chapter_id
		   WHERE change.resource_id=story_resources.id
		     AND chapter.project_id=$1 AND chapter.chapter_num=ANY($2::int[])
		 ),0), updated_at=NOW()
		 WHERE project_id=$1 AND id IN (
		   SELECT change.resource_id
		   FROM story_resource_changes change
		   JOIN chapters chapter ON chapter.id=change.chapter_id
		   WHERE chapter.project_id=$1 AND chapter.chapter_num=ANY($2::int[])
		 )`, projectID, chapterNums,
	); err != nil {
		return fmt.Errorf("reverse imported chapter resource changes: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`DELETE FROM story_resource_changes
		 WHERE chapter_id IN (
		   SELECT id FROM chapters WHERE project_id=$1 AND chapter_num=ANY($2::int[])
		 )`, projectID, chapterNums,
	); err != nil {
		return fmt.Errorf("delete reversed imported chapter resource changes: %w", err)
	}
	return nil
}
