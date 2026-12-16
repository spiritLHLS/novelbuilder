package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/workflow"
)

var ErrChapterHasSettledSuccessors = errors.New("chapter has later settled chapters")

type foreshadowingBeforeState struct {
	Status           string  `json:"status"`
	EmbedChapterID   *string `json:"embed_chapter_id,omitempty"`
	ResolveChapterID *string `json:"resolve_chapter_id,omitempty"`
}

type settledChapterSnapshot struct {
	id                string
	num               int
	postProcessStatus string
	volumeID          string
	reviewComment     string
	settlementID      *string
	characterRaw      json.RawMessage
	foreshadowRaw     json.RawMessage
}

// CheckChapterMutable is a cheap, non-mutating preflight for operations that
// perform expensive LLM work before their final optimistic transaction.
func (s *ChapterService) CheckChapterMutable(ctx context.Context, chapterID string) error {
	return checkChapterMutable(ctx, s.db, chapterID)
}

func checkChapterMutable(ctx context.Context, db *database.DB, chapterID string) error {
	var status, postProcessStatus string
	var hasExternalPublication, hasProcessingSuccessor bool
	err := db.QueryRow(ctx,
		`SELECT current_chapter.status, current_chapter.post_process_status,
		        EXISTS(
		          SELECT 1
		          FROM chapters affected
		          JOIN fanqie_uploads upload ON upload.chapter_id=affected.id
		          WHERE affected.project_id=current_chapter.project_id
		            AND affected.chapter_num>=current_chapter.chapter_num
		            AND upload.status IN ('uploading','success','uncertain')
		        ),
		        EXISTS(
		          SELECT 1 FROM chapters later
		          WHERE later.project_id=current_chapter.project_id
		            AND later.chapter_num>=current_chapter.chapter_num
		            AND later.post_process_status='processing'
		        )
		 FROM chapters current_chapter WHERE current_chapter.id=$1`, chapterID).Scan(
		&status, &postProcessStatus, &hasExternalPublication, &hasProcessingSuccessor)
	if err != nil {
		return err
	}
	if hasExternalPublication {
		return mapChapterMutationError(ErrChapterPublishedExternally)
	}
	if status == "deleting" || postProcessStatus == "processing" || hasProcessingSuccessor {
		return ErrChapterMutationBusy
	}
	return nil
}

// rollbackChapterSettlementTx reverses the requested chapter and every later
// completed settlement in descending chapter order. Review invalidation is the
// caller's responsibility so one canonical mutation advances the project review
// revisions exactly once.
func rollbackChapterSettlementTx(ctx context.Context, tx *database.Tx, chapterID string) (bool, error) {
	var projectID string
	var chapterNum int
	if err := tx.QueryRow(ctx,
		`SELECT project_id::text, chapter_num FROM chapters WHERE id=$1 FOR UPDATE`, chapterID).
		Scan(&projectID, &chapterNum); err != nil {
		return false, err
	}

	var hasExternalPublication bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(
		   SELECT 1
		   FROM chapters affected
		   JOIN fanqie_uploads upload ON upload.chapter_id=affected.id
		   WHERE affected.project_id=$1
		     AND affected.chapter_num>=$2
		     AND upload.status IN ('uploading','success','uncertain')
		 )`, projectID, chapterNum).Scan(&hasExternalPublication); err != nil {
		return false, fmt.Errorf("check chapter publication state: %w", err)
	}
	if hasExternalPublication {
		return false, ErrChapterPublishedExternally
	}

	var hasProcessingSuccessor bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(
		   SELECT 1 FROM chapters affected
		   WHERE affected.project_id=$1
		     AND affected.chapter_num>=$2
		     AND affected.post_process_status='processing'
		 )`, projectID, chapterNum).Scan(&hasProcessingSuccessor); err != nil {
		return false, fmt.Errorf("check downstream chapter processing: %w", err)
	}
	if hasProcessingSuccessor {
		return false, ErrChapterMutationBusy
	}

	rows, err := tx.Query(ctx,
		`SELECT chapter.id, chapter.chapter_num, chapter.post_process_status,
		        COALESCE(chapter.volume_id::text, ''),
		        COALESCE(chapter.review_comment, ''),
		        settlement.id, settlement.character_before, settlement.foreshadowing_before
		 FROM chapters chapter
		 LEFT JOIN chapter_state_settlements settlement ON settlement.chapter_id=chapter.id
		 WHERE chapter.project_id=$1
		   AND chapter.chapter_num>=$2
		   AND (
		     chapter.post_process_status='completed'
		     OR settlement.id IS NOT NULL
		   )
			 ORDER BY chapter.chapter_num DESC
			 FOR UPDATE OF chapter`, projectID, chapterNum)
	if err != nil {
		return false, fmt.Errorf("load chapter settlement chain: %w", err)
	}
	var chain []settledChapterSnapshot
	for rows.Next() {
		var chapter settledChapterSnapshot
		if err := rows.Scan(
			&chapter.id, &chapter.num, &chapter.postProcessStatus, &chapter.volumeID,
			&chapter.reviewComment,
			&chapter.settlementID,
			rawJSONScanner{dst: &chapter.characterRaw}, rawJSONScanner{dst: &chapter.foreshadowRaw},
		); err != nil {
			rows.Close()
			return false, fmt.Errorf("scan chapter settlement chain: %w", err)
		}
		chain = append(chain, chapter)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return false, fmt.Errorf("iterate chapter settlement chain: %w", err)
	}
	rows.Close()

	plan, affectedVolumeIDs, settlementCount, err := aggregateChapterSettlementRollback(chain)
	if err != nil {
		return false, err
	}
	deferredCount := 0
	for _, chapter := range chain {
		if completionPrioritySettlementDeferred(chapter) {
			deferredCount++
		}
	}
	if settlementCount == 0 && deferredCount == 0 {
		return false, nil
	}
	chapterIDs := make([]string, 0, len(chain))
	for _, chapter := range chain {
		chapterIDs = append(chapterIDs, chapter.id)
	}
	if settlementCount > 0 {
		if err := reverseChapterResourceChangesForIDsTx(ctx, tx, projectID, chapterIDs); err != nil {
			return false, fmt.Errorf("reverse chapter settlement resources: %w", err)
		}
		if err := restoreProjectSettlementEntitiesTx(ctx, tx, projectID, plan); err != nil {
			return false, fmt.Errorf("restore chapter settlement entities: %w", err)
		}
		if err := clearChapterSettlementSuffixTx(ctx, tx, projectID, chapterNum); err != nil {
			return false, err
		}
		if err := rebuildVolumeArcSummariesWithExecutor(ctx, tx, projectID, affectedVolumeIDs); err != nil {
			return false, fmt.Errorf("rebuild volume memory after settlement rollback: %w", err)
		}
	}
	if deferredCount > 0 {
		if err := invalidateCompletionPrioritySettlementSuffixTx(ctx, tx, projectID, chapterNum); err != nil {
			return false, err
		}
	}
	return true, nil
}

func completionPrioritySettlementDeferred(chapter settledChapterSnapshot) bool {
	return chapter.settlementID == nil && chapter.postProcessStatus == "completed" &&
		IsDeferredCompletionReviewComment(chapter.reviewComment)
}

// IsDeferredCompletionReviewComment identifies comments written by the
// completion-first pipeline before derived story state is settled. These
// markers are deliberately narrow: an ordinary completed chapter with a
// missing settlement row must still fail closed.
func IsDeferredCompletionReviewComment(comment string) bool {
	normalized := strings.ToLower(strings.TrimSpace(comment))
	for _, prefix := range []string{
		"completion priority:",
		"auto-approved after passing generation quality gate",
		"auto-approved after passing unified agent quality gate",
	} {
		if strings.HasPrefix(normalized, prefix) {
			return true
		}
	}
	return false
}

// deferredCompletionSettlementCommentSQL mirrors
// IsDeferredCompletionReviewComment for set-based SQL checks.
func deferredCompletionSettlementCommentSQL(column string) string {
	return fmt.Sprintf(
		"(LOWER(TRIM(COALESCE(%s,''))) LIKE 'completion priority:%%' OR "+
			"LOWER(TRIM(COALESCE(%s,''))) LIKE 'auto-approved after passing generation quality gate%%' OR "+
			"LOWER(TRIM(COALESCE(%s,''))) LIKE 'auto-approved after passing unified agent quality gate%%')",
		column, column, column,
	)
}

// aggregateChapterSettlementRollback receives the snapshots in descending
// chapter order. Overwriting an entity as earlier chapters are visited leaves
// its earliest before-state, which is equivalent to replaying every rollback
// update but requires only one write per distinct entity.
func aggregateChapterSettlementRollback(
	chain []settledChapterSnapshot,
) (*projectSettlementRollbackPlan, []string, int, error) {
	plan := &projectSettlementRollbackPlan{
		characterBefore:  make(map[string]json.RawMessage),
		foreshadowBefore: make(map[string]foreshadowingBeforeState),
	}
	affectedVolumes := make(map[string]struct{})
	settlementCount := 0
	for _, chapter := range chain {
		if chapter.settlementID == nil {
			if chapter.postProcessStatus == "completed" {
				// Completion-priority generation deliberately defers state
				// settlement while preserving finished prose. Those chapters have no
				// reversible state row and must not block a later repair pass.
				if completionPrioritySettlementDeferred(chapter) {
					continue
				}
				return nil, nil, 0, fmt.Errorf(
					"rollback chapter %d settlement: completed chapter settlement record is missing", chapter.num,
				)
			}
			continue
		}
		settlementCount++

		characters := map[string]json.RawMessage{}
		if len(chapter.characterRaw) > 0 {
			if err := json.Unmarshal(chapter.characterRaw, &characters); err != nil {
				return nil, nil, 0, fmt.Errorf("rollback chapter %d settlement: parse character settlement snapshot: %w", chapter.num, err)
			}
		}
		for characterID, state := range characters {
			if len(state) == 0 || !json.Valid(state) {
				return nil, nil, 0, fmt.Errorf(
					"rollback chapter %d settlement: character settlement snapshot for %s is invalid",
					chapter.num, characterID,
				)
			}
			plan.characterBefore[characterID] = append(json.RawMessage(nil), state...)
		}

		foreshadowings := map[string]foreshadowingBeforeState{}
		if len(chapter.foreshadowRaw) > 0 {
			if err := json.Unmarshal(chapter.foreshadowRaw, &foreshadowings); err != nil {
				return nil, nil, 0, fmt.Errorf("rollback chapter %d settlement: parse foreshadowing settlement snapshot: %w", chapter.num, err)
			}
		}
		for foreshadowingID, state := range foreshadowings {
			plan.foreshadowBefore[foreshadowingID] = state
		}
		if chapter.volumeID != "" {
			affectedVolumes[chapter.volumeID] = struct{}{}
		}
	}

	volumeIDs := make([]string, 0, len(affectedVolumes))
	for volumeID := range affectedVolumes {
		volumeIDs = append(volumeIDs, volumeID)
	}
	return plan, volumeIDs, settlementCount, nil
}

func invalidateCompletionPrioritySettlementSuffixTx(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
	chapterNum int,
) error {
	deferredSuffix := `SELECT id FROM chapters
		WHERE project_id=$1 AND chapter_num>=$2
		  AND post_process_status='completed'
		  AND ` + deferredCompletionSettlementCommentSQL("review_comment")
	batch := &database.Batch{}
	batch.Queue(
		`UPDATE volumes SET status='draft', review_comment='', updated_at=NOW()
		 WHERE project_id=$1 AND status IN ('pending_review','approved','rejected')
		   AND id IN (
		     SELECT DISTINCT volume_id FROM chapters
		     WHERE id IN (`+deferredSuffix+`) AND volume_id IS NOT NULL
		   )`, projectID, chapterNum,
	)
	batch.Queue(
		`UPDATE chapters
		 SET status=CASE WHEN status='approved' THEN 'needs_recheck' ELSE status END,
		     post_process_status='pending', post_process_attempt_id=NULL, post_process_task_id=NULL,
		     post_process_started_at=NULL, post_processed_at=NULL, updated_at=NOW()
		 WHERE id IN (`+deferredSuffix+`)`, projectID, chapterNum,
	)
	batch.Queue(
		`UPDATE workflow_steps SET status='needs_recheck', version=version+1, reviewed_at=NULL
		 WHERE output_ref IN (`+deferredSuffix+`) AND status<>'needs_recheck'
		   AND run_id IN (
		     SELECT id FROM workflow_runs WHERE project_id=$1 AND status='running'
		   )`, projectID, chapterNum,
	)
	results := tx.SendBatch(ctx, batch)
	for index := 0; index < batch.Len(); index++ {
		if _, err := results.Exec(); err != nil {
			_ = results.Close()
			return fmt.Errorf("invalidate deferred completion-priority settlement %d: %w", index+1, err)
		}
	}
	if err := results.Close(); err != nil {
		return fmt.Errorf("close deferred completion-priority settlement invalidation: %w", err)
	}
	return nil
}

// clearChapterSettlementSuffixTx clears settlement-derived state with a fixed
// number of set-based statements. The subquery intentionally selects only
// chapters that still own settlement rows, preserving the previous behavior
// for an unsettled boundary chapter while avoiding per-chapter writes.
func clearChapterSettlementSuffixTx(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
	chapterNum int,
) error {
	settledSuffix := `SELECT settlement.chapter_id
		FROM chapter_state_settlements settlement
		JOIN chapters affected ON affected.id=settlement.chapter_id
		WHERE affected.project_id=$1 AND affected.chapter_num>=$2`
	settledSuffixText := `SELECT CAST(settlement.chapter_id AS TEXT)
		FROM chapter_state_settlements settlement
		JOIN chapters affected ON affected.id=settlement.chapter_id
		WHERE affected.project_id=$1 AND affected.chapter_num>=$2`
	statements := []struct {
		label string
		query string
	}{
		{
			label: "clear auto-extracted foreshadowings",
			query: `DELETE FROM foreshadowings
				WHERE project_id=$1 AND origin='auto_extracted'
				  AND embed_chapter_id IN (` + settledSuffix + `)`,
		},
		{
			// The original auto-extraction never had a prior ledger entry. If
			// the user adopted it, retain the plan but release the stale link.
			label: "detach manual clues from rolled-back chapters",
			query: `UPDATE foreshadowings
				SET status='planned', embed_chapter_id=NULL, resolve_chapter_id=NULL, updated_at=NOW()
				WHERE project_id=$1 AND origin='manual'
				  AND embed_chapter_id IN (` + settledSuffix + `)`,
		},
		{
			label: "clear chapter dependencies",
			query: `DELETE FROM content_dependencies
				WHERE project_id=$1 AND dependent_type='chapter'
				  AND dependent_id IN (` + settledSuffix + `)`,
		},
		{
			label: "clear chapter summaries",
			query: `DELETE FROM chapter_summaries
				WHERE project_id=$1 AND chapter_id IN (` + settledSuffix + `)`,
		},
		{
			label: "clear chapter similarity",
			query: `DELETE FROM chapter_similarity_log
				WHERE project_id=$1 AND (
				  chapter_id IN (` + settledSuffix + `)
				  OR similar_chapter_id IN (` + settledSuffix + `)
				)`,
		},
		{
			label: "clear chapter graph sync",
			query: `DELETE FROM graph_sync_log
				WHERE project_id=$1 AND entity_type='chapter'
				  AND entity_id IN (` + settledSuffix + `)`,
		},
		{
			label: "clear chapter vectors",
			query: `DELETE FROM vector_store
				WHERE project_id=$1 AND source_id IN (` + settledSuffixText + `)`,
		},
		{
			label: "invalidate affected volumes",
			query: `UPDATE volumes SET status='draft', review_comment='', updated_at=NOW()
				WHERE project_id=$1 AND status IN ('pending_review','approved','rejected')
				  AND id IN (
				    SELECT DISTINCT affected.volume_id
				    FROM chapter_state_settlements settlement
				    JOIN chapters affected ON affected.id=settlement.chapter_id
				    WHERE affected.project_id=$1 AND affected.chapter_num>=$2
				      AND affected.volume_id IS NOT NULL
				  )`,
		},
		{
			label: "invalidate settled chapters",
			query: `UPDATE chapters
				SET status=CASE WHEN status='approved' THEN 'needs_recheck' ELSE status END,
				    post_process_status='pending', post_process_attempt_id=NULL, post_process_task_id=NULL,
				    post_process_started_at=NULL, post_processed_at=NULL, updated_at=NOW()
				WHERE project_id=$1 AND id IN (` + settledSuffix + `)`,
		},
		{
			label: "invalidate workflow steps",
			query: `UPDATE workflow_steps SET status='needs_recheck', version=version+1, reviewed_at=NULL
				WHERE output_ref IN (` + settledSuffix + `) AND status<>'needs_recheck'
				  AND run_id IN (
				    SELECT id FROM workflow_runs WHERE project_id=$1 AND status='running'
				  )`,
		},
		{
			label: "clear chapter settlements",
			query: `DELETE FROM chapter_state_settlements
				WHERE chapter_id IN (` + settledSuffix + `)`,
		},
	}
	for _, statement := range statements {
		if _, err := tx.Exec(ctx, statement.query, projectID, chapterNum); err != nil {
			return fmt.Errorf("%s: %w", statement.label, err)
		}
	}
	return nil
}

func (s *ChapterService) RollbackChapterSettlementsForImport(ctx context.Context, tx *database.Tx, projectID string, chapterNums []int) error {
	if len(chapterNums) == 0 {
		return nil
	}
	firstRequested := 0
	for _, chapterNum := range chapterNums {
		if chapterNum > 0 && (firstRequested == 0 || chapterNum < firstRequested) {
			firstRequested = chapterNum
		}
	}
	if firstRequested == 0 {
		return fmt.Errorf("chapter import contains no positive chapter number")
	}
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return err
	}

	var firstExistingRequested int
	if err := tx.QueryRow(ctx,
		`SELECT COALESCE(MIN(chapter_num), 0)
		 FROM chapters WHERE project_id=$1 AND chapter_num=ANY($2::int[])`,
		projectID, chapterNums,
	).Scan(&firstExistingRequested); err != nil {
		return fmt.Errorf("resolve overwritten chapter boundary: %w", err)
	}
	var hasDownstream bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(
		   SELECT 1 FROM chapters WHERE project_id=$1 AND chapter_num>$2
		 )`, projectID, firstRequested,
	).Scan(&hasDownstream); err != nil {
		return fmt.Errorf("resolve imported chapter downstream boundary: %w", err)
	}
	boundary := firstExistingRequested
	if hasDownstream && (boundary == 0 || firstRequested < boundary) {
		boundary = firstRequested
	}
	if boundary == 0 {
		return nil
	}
	if err := invalidateNarrativeAndQualityReviewsFromChapter(
		ctx, tx, projectID, boundary,
	); err != nil {
		return err
	}

	var rollbackStartID string
	if err := tx.QueryRow(ctx,
		`SELECT id FROM chapters
		 WHERE project_id=$1 AND chapter_num>=$2
		 ORDER BY chapter_num LIMIT 1`, projectID, boundary,
	).Scan(&rollbackStartID); err != nil && !errors.Is(err, database.ErrNoRows) {
		return fmt.Errorf("resolve settlement rollback start: %w", err)
	}
	if rollbackStartID != "" {
		// One reverse walk covers the entire affected suffix, including the case
		// where the imported chapter fills a gap before settled successors.
		if _, err := rollbackChapterSettlementTx(ctx, tx, rollbackStartID); err != nil {
			return mapChapterMutationError(err)
		}
	}
	return clearImportedChapterDerivedStateTx(ctx, tx, projectID, chapterNums, true)
}

// RollbackWorkflow atomically reverses relational chapter side effects and the
// active workflow's step state. Cache and external graph refreshes happen only
// after the database commit.
func (s *ChapterService) RollbackWorkflow(ctx context.Context, runID, targetStepID, reason string) (string, int, error) {
	if s.wf == nil {
		return "", 0, fmt.Errorf("workflow engine is not configured")
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return "", 0, fmt.Errorf("begin workflow rollback: %w", err)
	}
	defer tx.Rollback(ctx)

	var projectID, stepKey string
	var snapshotExists bool
	if err := tx.QueryRow(ctx,
		`SELECT wr.project_id, ws.step_key,
		        EXISTS(SELECT 1 FROM workflow_snapshots snap
		               WHERE snap.id=ws.snapshot_ref
		                 AND snap.run_id=wr.id
		                 AND snap.step_key=ws.step_key)
		 FROM workflow_steps ws JOIN workflow_runs wr ON wr.id=ws.run_id
		 WHERE ws.id=$1 AND wr.id=$2 AND wr.status='running'
		 FOR UPDATE`, targetStepID, runID).
		Scan(&projectID, &stepKey, &snapshotExists); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return "", 0, workflow.ErrInvalidTransition
		}
		return "", 0, fmt.Errorf("load workflow rollback target: %w", err)
	}
	if !snapshotExists {
		return "", 0, workflow.ErrSnapshotNotFound
	}

	var earliestID string
	if stepKey == "blueprint" {
		if err := tx.QueryRow(ctx,
			`SELECT id FROM chapters WHERE project_id=$1 ORDER BY chapter_num LIMIT 1`, projectID).
			Scan(&earliestID); errors.Is(err, database.ErrNoRows) {
			if _, updateErr := tx.Exec(ctx,
				`UPDATE book_blueprints SET status='draft', review_comment='', updated_at=NOW()
				 WHERE project_id=$1`, projectID); updateErr != nil {
				return "", 0, updateErr
			}
			affected, rollbackErr := s.wf.RollbackTx(ctx, tx, runID, targetStepID, reason)
			if rollbackErr != nil {
				return "", 0, rollbackErr
			}
			if commitErr := tx.Commit(ctx); commitErr != nil {
				return "", 0, fmt.Errorf("commit workflow rollback: %w", commitErr)
			}
			return projectID, affected, nil
		} else if err != nil {
			return "", 0, fmt.Errorf("load first chapter for workflow rollback: %w", err)
		}
	} else {
		if err := tx.QueryRow(ctx,
			`SELECT c.id FROM workflow_steps ws JOIN chapters c ON c.id=ws.output_ref
			 WHERE ws.id=$1 AND ws.run_id=$2 AND c.project_id=$3`, targetStepID, runID, projectID).
			Scan(&earliestID); err != nil {
			return "", 0, fmt.Errorf("workflow target does not reference a chapter: %w", err)
		}
	}

	rows, err := tx.Query(ctx,
		`SELECT affected.id, affected.chapter_num
		 FROM chapters affected
		 WHERE affected.project_id=$1
		   AND affected.chapter_num >= (SELECT chapter_num FROM chapters WHERE id=$2)
		 ORDER BY affected.chapter_num`, projectID, earliestID)
	if err != nil {
		return "", 0, fmt.Errorf("load workflow rollback chapters: %w", err)
	}
	var chapterNums []int
	for rows.Next() {
		var id string
		var chapterNum int
		if err := rows.Scan(&id, &chapterNum); err != nil {
			rows.Close()
			return "", 0, fmt.Errorf("scan workflow rollback chapter: %w", err)
		}
		chapterNums = append(chapterNums, chapterNum)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return "", 0, fmt.Errorf("iterate workflow rollback chapters: %w", err)
	}
	rows.Close()
	if len(chapterNums) == 0 {
		return "", 0, fmt.Errorf("workflow rollback chapter range is empty")
	}
	if _, err := rollbackChapterSettlementTx(ctx, tx, earliestID); err != nil {
		return "", 0, mapChapterMutationError(err)
	}
	if stepKey == "blueprint" {
		if _, err := tx.Exec(ctx,
			`UPDATE book_blueprints SET status='draft', review_comment='', updated_at=NOW()
			 WHERE project_id=$1`, projectID); err != nil {
			return "", 0, fmt.Errorf("invalidate blueprint for workflow rollback: %w", err)
		}
	}
	if err := clearImportedChapterDerivedStateTx(ctx, tx, projectID, chapterNums, false); err != nil {
		return "", 0, err
	}
	if _, err := tx.Exec(ctx,
		`UPDATE chapters
		 SET status=CASE WHEN status='draft' THEN status ELSE 'needs_recheck' END,
		     post_process_status='pending', post_process_attempt_id=NULL, post_process_task_id=NULL,
		     post_process_started_at=NULL, post_processed_at=NULL,
		     updated_at=NOW()
		 WHERE project_id=$1 AND chapter_num=ANY($2::int[])`, projectID, chapterNums); err != nil {
		return "", 0, fmt.Errorf("invalidate workflow rollback chapters: %w", err)
	}
	affected, err := s.wf.RollbackTx(ctx, tx, runID, targetStepID, reason)
	if err != nil {
		return "", 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", 0, fmt.Errorf("commit workflow chapter rollback: %w", err)
	}
	s.InvalidateProjectChapterCachesForReprocessing(ctx, projectID, chapterNums)
	return projectID, affected, nil
}

func clearImportedChapterDerivedStateTx(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
	chapterNums []int,
	syncWorkflow bool,
) error {
	firstChapter := 0
	for _, chapterNum := range chapterNums {
		if chapterNum > 0 && (firstChapter == 0 || chapterNum < firstChapter) {
			firstChapter = chapterNum
		}
	}
	if firstChapter == 0 {
		return fmt.Errorf("imported chapter cleanup contains no positive chapter number")
	}
	if firstChapter > 0 && !syncWorkflow {
		if err := invalidateNarrativeAndQualityReviewsFromChapter(ctx, tx, projectID, firstChapter); err != nil {
			return err
		}
	}
	if err := reverseImportedChapterResourceChangesTx(ctx, tx, projectID, chapterNums); err != nil {
		return err
	}
	batch := &database.Batch{}
	chapterIDs := `SELECT id FROM chapters WHERE project_id=$1 AND chapter_num=ANY($2::int[])`
	batch.Queue(`DELETE FROM volume_arc_summaries
		WHERE project_id=$1 AND volume_id IN (
		  SELECT id FROM volumes WHERE project_id=$1 AND chapter_end>=$2
		)`, projectID, firstChapter)
	batch.Queue(`UPDATE volumes SET status='draft', review_comment='', updated_at=NOW()
		WHERE project_id=$1 AND chapter_end>=$2
		  AND status IN ('pending_review','approved','rejected')`, projectID, firstChapter)
	batch.Queue(`DELETE FROM content_dependencies WHERE dependent_type='chapter'
		AND dependent_id IN (`+chapterIDs+`)`, projectID, chapterNums)
	batch.Queue(`DELETE FROM chapter_summaries WHERE chapter_id IN (`+chapterIDs+`)`, projectID, chapterNums)
	batch.Queue(`DELETE FROM chapter_similarity_log WHERE chapter_id IN (`+chapterIDs+`)
		OR similar_chapter_id IN (`+chapterIDs+`)`, projectID, chapterNums)
	batch.Queue(`DELETE FROM graph_sync_log WHERE entity_type='chapter' AND entity_id IN (`+chapterIDs+`)`, projectID, chapterNums)
	batch.Queue(`DELETE FROM vector_store WHERE project_id=$1 AND source_id IN (
		SELECT CAST(id AS TEXT) FROM chapters WHERE project_id=$1 AND chapter_num=ANY($2::int[])
	)`, projectID, chapterNums)
	batch.Queue(`DELETE FROM foreshadowings WHERE origin='auto_extracted' AND embed_chapter_id IN (`+chapterIDs+`)`, projectID, chapterNums)
	if syncWorkflow {
		batch.Queue(`UPDATE workflow_steps SET status='needs_recheck', version=version+1, reviewed_at=NULL
			WHERE output_ref IN (`+chapterIDs+`) AND status<>'needs_recheck'
			  AND run_id=(SELECT id FROM workflow_runs WHERE project_id=$1 AND status='running' LIMIT 1)`, projectID, chapterNums)
	}
	results := tx.SendBatch(ctx, batch)
	for i := 0; i < batch.Len(); i++ {
		if _, err := results.Exec(); err != nil {
			_ = results.Close()
			return fmt.Errorf("clear imported chapter derived state %d: %w", i+1, err)
		}
	}
	return results.Close()
}

func mapChapterMutationError(err error) error {
	if errors.Is(err, ErrChapterPublishedExternally) {
		return fmt.Errorf("%w: external publication must be reconciled before changing local content", ErrChapterPublishedExternally)
	}
	if errors.Is(err, ErrChapterHasSettledSuccessors) {
		return fmt.Errorf("%w: revise later chapters first or roll back them in reverse order", ErrChapterHasSettledSuccessors)
	}
	if errors.Is(err, workflow.ErrOptimisticLock) {
		return workflow.ErrOptimisticLock
	}
	return err
}
