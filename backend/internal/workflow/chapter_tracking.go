package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
)

// TrackGeneratedChapter records the chapter-facing workflow state in one short
// transaction. Queue-backed callers lock their execution lease before any
// workflow row, so a cancelled or superseded worker cannot partially advance a
// newer run.
func (e *Engine) TrackGeneratedChapter(
	ctx context.Context,
	projectID, chapterID string,
	chapterNum int,
	params, outputPayload, qualityPayload json.RawMessage,
) error {
	projectID = strings.TrimSpace(projectID)
	chapterID = strings.TrimSpace(chapterID)
	if projectID == "" || chapterID == "" || chapterNum <= 0 {
		return fmt.Errorf("project, chapter, and positive chapter number are required")
	}
	contextPayload, err := json.Marshal(map[string]interface{}{
		"project_id": projectID, "chapter_id": chapterID, "chapter_num": chapterNum,
	})
	if err != nil {
		return fmt.Errorf("encode generated chapter workflow context: %w", err)
	}
	params, contextPayload, outputPayload, qualityPayload, err = normalizeWorkflowSnapshotPayloads(
		params, contextPayload, outputPayload, qualityPayload,
	)
	if err != nil {
		return err
	}

	tx, err := e.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin generated chapter workflow tracking: %w", err)
	}
	defer tx.Rollback(ctx)
	if e.mutationGuard != nil {
		if err := e.mutationGuard(ctx, tx, projectID); err != nil {
			return err
		}
	}

	var persistedProjectID string
	var persistedChapterNum int
	if err := tx.QueryRow(ctx,
		`SELECT project_id,chapter_num FROM chapters WHERE id=$1 FOR UPDATE`, chapterID,
	).Scan(&persistedProjectID, &persistedChapterNum); err != nil {
		return fmt.Errorf("lock generated chapter for workflow tracking: %w", err)
	}
	if persistedProjectID != projectID || persistedChapterNum != chapterNum {
		return ErrOptimisticLock
	}

	runID, err := e.resumeOrCreateRunTx(ctx, tx, projectID)
	if err != nil {
		return err
	}
	stepKey := fmt.Sprintf("chapter_%d", chapterNum)
	stepID, err := ensureStepTx(ctx, tx, runID, stepKey, "chapter_gate", chapterNum+1)
	if err != nil {
		return err
	}
	if err := markStepGeneratedTx(ctx, tx, stepID, chapterID); err != nil {
		return err
	}
	if err := saveSnapshotTx(
		ctx, tx, runID, stepKey, params, contextPayload, outputPayload, qualityPayload,
	); err != nil {
		return err
	}
	result, err := tx.Exec(ctx,
		`UPDATE workflow_runs SET current_step='chapter_generate', updated_at=NOW()
		 WHERE id=$1 AND status='running'`, runID)
	if err != nil {
		return fmt.Errorf("advance workflow run: %w", err)
	}
	if result.RowsAffected() == 0 {
		return ErrOptimisticLock
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit generated chapter workflow tracking: %w", err)
	}
	return nil
}

// TrackGeneratedStepTx writes an artifact step and snapshot inside a
// caller-owned business transaction. The caller must acquire its queue lease
// before project or artifact rows.
func (e *Engine) TrackGeneratedStepTx(
	ctx context.Context,
	tx *database.Tx,
	projectID, runID, stepKey, gateLevel string,
	stepOrder int,
	outputRef string,
	params, contextPayload, outputPayload, qualityPayload json.RawMessage,
) error {
	params, contextPayload, outputPayload, qualityPayload, err := normalizeWorkflowSnapshotPayloads(
		params, contextPayload, outputPayload, qualityPayload,
	)
	if err != nil {
		return err
	}
	var persistedProjectID string
	if err := tx.QueryRow(ctx,
		`SELECT project_id FROM workflow_runs WHERE id=$1 AND status='running' FOR UPDATE`, runID,
	).Scan(&persistedProjectID); err != nil {
		return fmt.Errorf("lock workflow run for generated artifact: %w", err)
	}
	if persistedProjectID != projectID {
		return ErrOptimisticLock
	}
	stepID, err := ensureStepTx(ctx, tx, runID, stepKey, gateLevel, stepOrder)
	if err != nil {
		return err
	}
	if err := markStepGeneratedTx(ctx, tx, stepID, outputRef); err != nil {
		return err
	}
	return saveSnapshotTx(
		ctx, tx, runID, stepKey, params, contextPayload, outputPayload, qualityPayload,
	)
}

func (e *Engine) resumeOrCreateRunTx(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
) (string, error) {
	strictReview := true
	strictErr := tx.QueryRow(ctx,
		`SELECT strict_review FROM workflow_runs
		 WHERE project_id=$1 ORDER BY created_at DESC LIMIT 1`, projectID,
	).Scan(&strictReview)
	if strictErr != nil && !errors.Is(strictErr, database.ErrNoRows) {
		return "", fmt.Errorf("load workflow review mode: %w", strictErr)
	}

	candidateID := uuid.NewString()
	var runID string
	insertErr := tx.QueryRow(ctx,
		`INSERT INTO workflow_runs
		 (id,project_id,strict_review,current_step,status,created_at,updated_at)
		 VALUES ($1,$2,$3,'blueprint','running',NOW(),NOW())
		 ON CONFLICT (project_id) WHERE status='running' DO NOTHING
		 RETURNING id`, candidateID, projectID, strictReview,
	).Scan(&runID)
	if insertErr == nil {
		return runID, nil
	}
	if !errors.Is(insertErr, database.ErrNoRows) {
		return "", fmt.Errorf("create generated chapter workflow run: %w", insertErr)
	}
	if err := tx.QueryRow(ctx,
		`SELECT id FROM workflow_runs
		 WHERE project_id=$1 AND status='running'
		 ORDER BY created_at DESC LIMIT 1 FOR UPDATE`, projectID,
	).Scan(&runID); err != nil {
		return "", fmt.Errorf("lock active generated chapter workflow run: %w", err)
	}
	return runID, nil
}

func ensureStepTx(
	ctx context.Context,
	tx *database.Tx,
	runID, stepKey, gateLevel string,
	stepOrder int,
) (string, error) {
	var stepID string
	if err := tx.QueryRow(ctx,
		`INSERT INTO workflow_steps
		 (id,run_id,step_key,step_order,gate_level,status,version,created_at)
		 VALUES ($1,$2,$3,$4,$5,'pending',0,NOW())
		 ON CONFLICT (run_id,step_key) DO UPDATE SET
		   step_order=EXCLUDED.step_order, gate_level=EXCLUDED.gate_level
		 RETURNING id`, uuid.NewString(), runID, stepKey, stepOrder, gateLevel,
	).Scan(&stepID); err != nil {
		return "", fmt.Errorf("ensure generated chapter workflow step: %w", err)
	}
	return stepID, nil
}

func markStepGeneratedTx(
	ctx context.Context,
	tx *database.Tx,
	stepID, chapterID string,
) error {
	result, err := tx.Exec(ctx,
		`UPDATE workflow_steps
		 SET status=CASE WHEN status='pending' THEN 'generated' ELSE status END,
		     output_ref=$1, generated_at=COALESCE(generated_at,NOW())
		 WHERE id=$2
		   AND status IN ('pending','generated','pending_review','approved','needs_recheck')
		   AND EXISTS (
		     SELECT 1 FROM workflow_runs wr
		      WHERE wr.id=workflow_steps.run_id AND wr.status='running'
		   )`, chapterID, stepID)
	if err != nil {
		return fmt.Errorf("mark generated chapter workflow step: %w", err)
	}
	if result.RowsAffected() == 0 {
		return ErrOptimisticLock
	}
	return nil
}

func normalizeWorkflowSnapshotPayloads(
	params, contextPayload, outputPayload, qualityPayload json.RawMessage,
) (json.RawMessage, json.RawMessage, json.RawMessage, json.RawMessage, error) {
	payloads := []*json.RawMessage{&params, &contextPayload, &outputPayload, &qualityPayload}
	names := []string{"params", "context_payload", "output_payload", "quality_payload"}
	for index, payload := range payloads {
		if len(*payload) == 0 {
			*payload = json.RawMessage(`{}`)
		}
		if len(*payload) > 20<<20 || !json.Valid(*payload) {
			return nil, nil, nil, nil, fmt.Errorf(
				"workflow snapshot %s must be valid JSON up to 20 MiB", names[index],
			)
		}
	}
	return params, contextPayload, outputPayload, qualityPayload, nil
}

func saveSnapshotTx(
	ctx context.Context,
	tx *database.Tx,
	runID, stepKey string,
	params, contextPayload, outputPayload, qualityPayload json.RawMessage,
) error {
	var latestID string
	var latestParams, latestContext, latestOutput, latestQuality json.RawMessage
	latestErr := tx.QueryRow(ctx,
		`SELECT id,params,context_payload,output_payload,quality_payload
		 FROM workflow_snapshots
		 WHERE run_id=$1 AND step_key=$2
		 ORDER BY created_at DESC LIMIT 1`, runID, stepKey,
	).Scan(
		&latestID, rawJSONScanner{dst: &latestParams}, rawJSONScanner{dst: &latestContext},
		rawJSONScanner{dst: &latestOutput}, rawJSONScanner{dst: &latestQuality},
	)
	if latestErr != nil && !errors.Is(latestErr, database.ErrNoRows) {
		return fmt.Errorf("load latest generated chapter workflow snapshot: %w", latestErr)
	}
	snapshotID := latestID
	if latestErr != nil || !jsonPayloadEqual(latestParams, params) ||
		!jsonPayloadEqual(latestContext, contextPayload) ||
		!jsonPayloadEqual(latestOutput, outputPayload) ||
		!jsonPayloadEqual(latestQuality, qualityPayload) {
		snapshotID = uuid.NewString()
		if _, err := tx.Exec(ctx,
			`INSERT INTO workflow_snapshots
			 (id,run_id,step_key,params,context_payload,output_payload,quality_payload,created_at)
			 VALUES ($1,$2,$3,$4,$5,$6,$7,NOW())`,
			snapshotID, runID, stepKey, params, contextPayload, outputPayload, qualityPayload,
		); err != nil {
			return fmt.Errorf("save generated chapter workflow snapshot: %w", err)
		}
	}
	result, err := tx.Exec(ctx,
		`UPDATE workflow_steps SET snapshot_ref=$1
		 WHERE run_id=$2 AND step_key=$3
		   AND EXISTS (
		     SELECT 1 FROM workflow_runs wr
		      WHERE wr.id=workflow_steps.run_id AND wr.status='running'
		   )`, snapshotID, runID, stepKey)
	if err != nil {
		return fmt.Errorf("link generated chapter workflow snapshot: %w", err)
	}
	if result.RowsAffected() == 0 {
		return fmt.Errorf("workflow step %q does not exist in run", stepKey)
	}
	return nil
}

// TrackVolumePlanTx replaces only the blueprint gate. Existing chapter steps,
// their review evidence and the project's chosen review mode remain intact.
func (e *Engine) TrackVolumePlanTx(ctx context.Context, tx *database.Tx, projectID, blueprintID string, params, output json.RawMessage) error {
	runID, err := e.resumeOrCreateRunTx(ctx, tx, projectID)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `UPDATE workflow_steps SET status='pending',reviewed_at=NULL,
		review_comment='',generated_at=NULL,version=version+1 WHERE run_id=$1 AND step_key='blueprint'`, runID); err != nil {
		return err
	}
	if err = e.TrackGeneratedStepTx(ctx, tx, projectID, runID, "blueprint", "blueprint_gate", 1, blueprintID, params, nil, output, nil); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE workflow_runs SET current_step='blueprint',updated_at=NOW() WHERE id=$1 AND status='running'`, runID)
	return err
}
