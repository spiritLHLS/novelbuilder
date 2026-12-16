package services

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/novelbuilder/backend/internal/database"
)

type projectSettlementRollbackPlan struct {
	narrativeRevision int64
	settlementCount   int
	characterBefore   map[string]json.RawMessage
	foreshadowBefore  map[string]foreshadowingBeforeState
}

type worldMutationOptions struct {
	skipBlueprintInvalidation bool
}

// loadProjectSettlementRollbackPlan performs the potentially whole-book JSON
// scan before a transaction starts. prepareWorldMutationTx verifies the project
// revision and settlement count after taking the project lock, so a concurrent
// settlement makes this plan stale instead of restoring mixed evidence.
func loadProjectSettlementRollbackPlan(
	ctx context.Context,
	db *database.DB,
	projectID string,
) (*projectSettlementRollbackPlan, error) {
	plan := &projectSettlementRollbackPlan{
		characterBefore:  make(map[string]json.RawMessage),
		foreshadowBefore: make(map[string]foreshadowingBeforeState),
	}
	if err := db.QueryRow(ctx,
		`SELECT narrative_review_revision FROM projects WHERE id=$1`, projectID,
	).Scan(&plan.narrativeRevision); err != nil {
		return nil, fmt.Errorf("load project settlement revision: %w", err)
	}

	rows, err := db.Query(ctx,
		`SELECT settlement.character_before, settlement.foreshadowing_before
		 FROM chapter_state_settlements settlement
		 JOIN chapters chapter ON chapter.id=settlement.chapter_id
		 WHERE chapter.project_id=$1
		 ORDER BY chapter.chapter_num`, projectID)
	if err != nil {
		return nil, fmt.Errorf("load project settlement snapshots: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		plan.settlementCount++
		var characterRaw, foreshadowRaw json.RawMessage
		if err := rows.Scan(
			rawJSONScanner{dst: &characterRaw},
			rawJSONScanner{dst: &foreshadowRaw},
		); err != nil {
			return nil, fmt.Errorf("scan project settlement snapshot: %w", err)
		}
		var characters map[string]json.RawMessage
		if len(characterRaw) > 0 {
			if err := json.Unmarshal(characterRaw, &characters); err != nil {
				return nil, fmt.Errorf("parse project character settlement: %w", err)
			}
		}
		for id, state := range characters {
			if _, exists := plan.characterBefore[id]; exists {
				continue
			}
			if len(state) == 0 || !json.Valid(state) {
				return nil, fmt.Errorf("character settlement snapshot for %s is invalid", id)
			}
			plan.characterBefore[id] = append(json.RawMessage(nil), state...)
		}

		var foreshadowings map[string]foreshadowingBeforeState
		if len(foreshadowRaw) > 0 {
			if err := json.Unmarshal(foreshadowRaw, &foreshadowings); err != nil {
				return nil, fmt.Errorf("parse project foreshadowing settlement: %w", err)
			}
		}
		for id, state := range foreshadowings {
			if _, exists := plan.foreshadowBefore[id]; !exists {
				plan.foreshadowBefore[id] = state
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate project settlement snapshots: %w", err)
	}
	return plan, nil
}

// prepareWorldMutationTx serializes a canon change with other project writers
// and removes durable state derived from the previous canon. It never performs
// external graph or vector I/O while the transaction is open.
func prepareWorldMutationTx(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
	plan *projectSettlementRollbackPlan,
) error {
	return prepareWorldMutationTxWithOptions(
		ctx, tx, projectID, plan, worldMutationOptions{},
	)
}

func prepareWorldMutationTxWithOptions(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
	plan *projectSettlementRollbackPlan,
	options worldMutationOptions,
) error {
	if plan == nil {
		return fmt.Errorf("project settlement rollback plan is required")
	}
	var lockedProject string
	var narrativeRevision int64
	if err := tx.QueryRow(ctx,
		`SELECT id, narrative_review_revision FROM projects WHERE id=$1 FOR UPDATE`, projectID,
	).Scan(&lockedProject, &narrativeRevision); err != nil {
		return fmt.Errorf("lock project for world mutation: %w", err)
	}
	if narrativeRevision != plan.narrativeRevision {
		return fmt.Errorf("%w: project changed while preparing world reset", ErrWorldDataBusy)
	}

	var busy bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(
		   SELECT 1 FROM task_queue
		   WHERE project_id=$1
		     AND status IN ('pending','running','paused')
		     AND task_type IN (
		       'blueprint_generate','blueprint_discuss','generate_chapter_outlines','chapter_generate',
		       'chapter_batch_generate','chapter_regenerate','generate_next_chapter',
		       'chapter_import_process'
		     )
		 ) OR EXISTS(
		   SELECT 1 FROM agent_sessions
		    WHERE project_id=$1 AND status IN ('starting','queued','running','syncing')
		 )`, projectID).Scan(&busy); err != nil {
		return fmt.Errorf("check active project writers: %w", err)
	}
	if busy {
		return fmt.Errorf("%w: pause or finish active generation before changing the world bible", ErrWorldDataBusy)
	}

	if err := rollbackProjectSettlementsTx(ctx, tx, projectID, plan); err != nil {
		return fmt.Errorf("%w: %v", ErrWorldDataConflict, err)
	}
	if err := invalidateProjectNarrativeReviews(ctx, tx, projectID); err != nil {
		return fmt.Errorf("invalidate world-dependent long-term reviews: %w", err)
	}

	statements := []string{
		`DELETE FROM chapter_summaries WHERE project_id=$1`,
		`DELETE FROM volume_arc_summaries WHERE project_id=$1`,
		`DELETE FROM chapter_similarity_log WHERE project_id=$1`,
		`DELETE FROM originality_audits
		 WHERE chapter_id IN (SELECT id FROM chapters WHERE project_id=$1)`,
		`DELETE FROM plot_graph_snapshots
		 WHERE chapter_id IN (SELECT id FROM chapters WHERE project_id=$1)`,
		`DELETE FROM content_dependencies WHERE project_id=$1 AND dependent_type='chapter'`,
		`DELETE FROM graph_sync_log WHERE project_id=$1`,
		`DELETE FROM vector_store WHERE project_id=$1`,
		`UPDATE chapters
		 SET summary='', quality_report='{}', originality_score=0,
		     status=CASE WHEN content<>'' THEN 'needs_recheck' ELSE status END,
		     post_process_status=CASE WHEN content<>'' THEN 'pending' ELSE post_process_status END,
		     post_process_attempt_id=NULL, post_process_task_id=NULL,
		     post_process_started_at=NULL, post_processed_at=NULL,
		     version=version+1, updated_at=NOW()
		 WHERE project_id=$1`,
		`UPDATE volumes SET status='draft', review_comment='', updated_at=NOW()
		 WHERE project_id=$1 AND status<>'draft'`,
		`UPDATE workflow_steps
		 SET status='needs_recheck', version=version+1, reviewed_at=NULL
		 WHERE run_id IN (SELECT id FROM workflow_runs WHERE project_id=$1 AND status='running')
		   AND status IN ('generated','pending_review','approved','rejected')`,
	}
	if !options.skipBlueprintInvalidation {
		statements = append(statements,
			`UPDATE book_blueprints
			 SET status='draft', review_comment='', version=version+1, updated_at=NOW()
			 WHERE project_id=$1 AND status NOT IN ('generating','paused')`,
		)
	}
	for _, statement := range statements {
		if _, err := tx.Exec(ctx, statement, projectID); err != nil {
			return fmt.Errorf("invalidate world-dependent state: %w", err)
		}
	}
	return nil
}

// rollbackProjectSettlementsTx restores each entity from its earliest project
// snapshot and then clears the settlement chain with set-based statements. This
// keeps a whole-book canon reset bounded by entity count rather than chapter count.
func rollbackProjectSettlementsTx(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
	plan *projectSettlementRollbackPlan,
) error {
	var hasPublication, hasProcessing, missingSettlement bool
	var settlementCount int
	if err := tx.QueryRow(ctx,
		`SELECT
		   EXISTS(
		     SELECT 1 FROM chapters c
		     JOIN fanqie_uploads upload ON upload.chapter_id=c.id
		     WHERE c.project_id=$1 AND upload.status IN ('uploading','success','uncertain')
		   ),
		   EXISTS(
		     SELECT 1 FROM chapters WHERE project_id=$1 AND post_process_status='processing'
		   ),
			   EXISTS(
			     SELECT 1 FROM chapters c
			     LEFT JOIN chapter_state_settlements settlement ON settlement.chapter_id=c.id
			     WHERE c.project_id=$1 AND c.post_process_status='completed' AND settlement.id IS NULL
			       AND NOT `+deferredCompletionSettlementCommentSQL("c.review_comment")+`
			   ),
		   (SELECT COUNT(*) FROM chapter_state_settlements settlement
		     JOIN chapters chapter ON chapter.id=settlement.chapter_id
		     WHERE chapter.project_id=$1)`, projectID).Scan(
		&hasPublication, &hasProcessing, &missingSettlement, &settlementCount,
	); err != nil {
		return fmt.Errorf("check project settlement state: %w", err)
	}
	if hasPublication {
		return ErrChapterPublishedExternally
	}
	if hasProcessing {
		return ErrChapterMutationBusy
	}
	if missingSettlement {
		return fmt.Errorf("completed chapter settlement record is missing")
	}
	if settlementCount != plan.settlementCount {
		return fmt.Errorf("%w: settlement chain changed while preparing world reset", ErrWorldDataBusy)
	}

	if err := restoreProjectSettlementEntitiesTx(ctx, tx, projectID, plan); err != nil {
		return err
	}

	if _, err := tx.Exec(ctx,
		`DELETE FROM foreshadowings
		 WHERE origin='auto_extracted'
		   AND embed_chapter_id IN (SELECT id FROM chapters WHERE project_id=$1)`, projectID); err != nil {
		return fmt.Errorf("clear project auto foreshadowings: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`UPDATE foreshadowings SET status='planned', embed_chapter_id=NULL, resolve_chapter_id=NULL, updated_at=NOW()
		 WHERE project_id=$1 AND origin='manual' AND embed_chapter_id IN (
		 SELECT chapter.id FROM chapters chapter JOIN chapter_state_settlements s ON s.chapter_id=chapter.id
		 WHERE chapter.project_id=$1)`, projectID); err != nil {
		return fmt.Errorf("release invalidated manual foreshadowing links: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`DELETE FROM chapter_state_settlements
		 WHERE chapter_id IN (SELECT id FROM chapters WHERE project_id=$1)`, projectID); err != nil {
		return fmt.Errorf("clear project chapter settlements: %w", err)
	}
	return nil
}
