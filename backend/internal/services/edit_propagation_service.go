package services

// EditPropagationService implements a cascade-edit propagation pipeline for
// maintaining narrative consistency across a novel.
//
// High-level flow:
//  1. When a chapter is generated, RecordChapterDependencies asynchronously records
//     which world_bible/blueprint/characters it was built from.
//  2. When the user edits any entity they call CreateChangeEventWithAnalysis, which:
//     a. Persists the change event (old/new snapshot + summary) in a short TX.
//     b. Finds affected chapters via the dependency graph (falling back to all
//        chapters for the project if no deps are tracked yet).
//     c. Issues ONE LLM call OUTSIDE any open transaction to determine which of
//        those chapters are actually impacted and what the patch instruction is.
//     d. Persists the resulting PatchPlan + PatchItems in a short TX.
//  3. The user reviews the plan (approve / skip each item).
//  4. ExecutePatchItem performs a targeted LLM rewrite for every approved chapter
//     item OUTSIDE a transaction, then commits the new content in a short TX.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/gateway"
	"github.com/novelbuilder/backend/internal/models"
	"github.com/novelbuilder/backend/internal/workflow"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

// EditPropagationService manages the change propagation pipeline.
type EditPropagationService struct {
	db     *database.DB
	ai     *gateway.AIGateway
	rdb    *redis.Client
	rag    *RAGService
	logger *zap.Logger
}

// NewEditPropagationService constructs the service.
func NewEditPropagationService(db *database.DB, ai *gateway.AIGateway, rdb *redis.Client, rag *RAGService, logger *zap.Logger) *EditPropagationService {
	return &EditPropagationService{db: db, ai: ai, rdb: rdb, rag: rag, logger: logger}
}

var (
	ErrInvalidPatchItemTransition = errors.New("invalid patch item status transition")
	ErrPatchExecutionLeaseLost    = errors.New("patch item execution lease was lost")
	ErrInvalidChangeEvent         = errors.New("invalid change event")
	ErrChangeEventEntityNotFound  = errors.New("change event entity not found")
)

const patchExecutionLease = 30 * time.Minute

// ─── internal types ───────────────────────────────────────────────────────────

type impactCandidate struct {
	ID         string
	ChapterNum int
	Title      string
	Summary    string
}

// impactResult matches the JSON the LLM is asked to return.
type impactResult struct {
	ItemID            string `json:"item_id"`
	ItemType          string `json:"item_type"`
	Affected          bool   `json:"affected"`
	ImpactDescription string `json:"impact_description"`
	PatchInstruction  string `json:"patch_instruction"`
}

// ─── public API ───────────────────────────────────────────────────────────────

// RecordChapterDependencies records which world_bible/blueprint/characters a
// freshly generated chapter used as context. Reads happen before the short
// write transaction, and the unique dependency key makes retries idempotent.
func (s *EditPropagationService) RecordChapterDependencies(ctx context.Context, projectID, chapterID string) error {
	return s.recordChapterDependencies(ctx, projectID, chapterID, 0, "")
}

func (s *EditPropagationService) recordChapterDependencies(ctx context.Context, projectID, chapterID string, version int, attemptID string) error {
	dependencies := make([][]interface{}, 0)
	add := func(sourceType, sourceID string) {
		dependencies = append(dependencies, []interface{}{uuid.NewString(), projectID, "chapter", chapterID, sourceType, sourceID})
	}

	var wbID string
	if err := s.db.QueryRow(ctx,
		`SELECT id FROM world_bibles WHERE project_id = $1 ORDER BY created_at DESC LIMIT 1`,
		projectID).Scan(&wbID); err == nil {
		add("world_bible", wbID)
	} else if !errors.Is(err, database.ErrNoRows) {
		return fmt.Errorf("load chapter world-bible dependency: %w", err)
	}

	var bpID string
	if err := s.db.QueryRow(ctx,
		`SELECT id FROM book_blueprints WHERE project_id = $1 AND status = 'approved'
		 ORDER BY created_at DESC LIMIT 1`,
		projectID).Scan(&bpID); err == nil {
		add("blueprint", bpID)
	} else if !errors.Is(err, database.ErrNoRows) {
		return fmt.Errorf("load chapter blueprint dependency: %w", err)
	}

	rows, err := s.db.Query(ctx,
		`SELECT id FROM characters WHERE project_id = $1`, projectID)
	if err != nil {
		return fmt.Errorf("load chapter character dependencies: %w", err)
	}
	for rows.Next() {
		var cid string
		if err := rows.Scan(&cid); err != nil {
			rows.Close()
			return fmt.Errorf("scan chapter character dependency: %w", err)
		}
		add("character", cid)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate chapter character dependencies: %w", err)
	}
	rows.Close()

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin chapter dependency transaction: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return err
	}
	var currentVersion int
	var currentAttempt, status string
	if err := tx.QueryRow(ctx,
		`SELECT version, COALESCE(post_process_attempt_id::text,''), post_process_status
		 FROM chapters WHERE id=$1 AND project_id=$2 FOR UPDATE`, chapterID, projectID,
	).Scan(&currentVersion, &currentAttempt, &status); err != nil {
		return fmt.Errorf("lock chapter dependencies: %w", err)
	}
	if version > 0 && (version != currentVersion || currentAttempt != attemptID || status != "processing") {
		return workflow.ErrOptimisticLock
	}
	if err := executeBulkValues(ctx, tx,
		`INSERT INTO content_dependencies (id,project_id,dependent_type,dependent_id,source_type,source_id,created_at)`,
		dependencies, ",NOW()",
		`ON CONFLICT (dependent_type,dependent_id,source_type,source_id) DO NOTHING`); err != nil {
		return fmt.Errorf("record chapter dependencies: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit chapter dependencies: %w", err)
	}
	return nil
}

// CreateChangeEventWithAnalysis persists a change event and produces an
// AI-backed PatchPlan. The LLM call runs OUTSIDE any database transaction.
func (s *EditPropagationService) CreateChangeEventWithAnalysis(
	ctx context.Context,
	projectID string,
	req models.CreateChangeEventRequest,
) (_ *models.PatchPlan, retErr error) {
	var err error
	ctx, _, err = EnsureProjectGenerationSettings(ctx, s.db, projectID)
	if err != nil {
		return nil, fmt.Errorf("load project generation settings: %w", err)
	}
	if err := normalizeChangeEventRequest(&req); err != nil {
		return nil, err
	}
	if err := s.validateChangeEventEntity(ctx, projectID, req.EntityType, req.EntityID); err != nil {
		return nil, err
	}
	// ── 1. Persist change event (short tx) ───────────────────────────────────
	eventID := uuid.New().String()
	eventTx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer eventTx.Rollback(ctx)
	if err := lockProjectForReviewMutation(ctx, eventTx, projectID); err != nil {
		return nil, err
	}
	if _, err := eventTx.Exec(ctx,
		`INSERT INTO change_events
		     (id, project_id, entity_type, entity_id, change_summary, old_snapshot, new_snapshot, created_at, updated_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,NOW(),NOW())`,
		eventID, projectID,
		req.EntityType, req.EntityID, req.ChangeSummary,
		nullJSON(req.OldSnapshot), nullJSON(req.NewSnapshot),
	); err != nil {
		return nil, fmt.Errorf("insert change_event: %w", err)
	}
	if err := eventTx.Commit(ctx); err != nil {
		return nil, err
	}

	// HTTP cancellation and every failure after insertion must finish the
	// durable event. A disconnected request cannot use its cancelled context.
	defer func() {
		if retErr == nil {
			return
		}
		status := "failed"
		if errors.Is(ctx.Err(), context.Canceled) {
			status = "cancelled"
		}
		writeCtx, cancel := backgroundWriteContext()
		defer cancel()
		_, stateErr := s.db.Exec(writeCtx,
			`UPDATE change_events SET status=$2,updated_at=NOW() WHERE id=$1 AND status='pending'`, eventID, status)
		if stateErr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("finish failed change event: %w", stateErr))
		}
	}()

	// ── 2. Find candidate chapters (two-phase: dep graph → all chapters) ─────
	candidates, err := s.findCandidates(ctx, projectID, req.EntityType, req.EntityID)
	if err != nil {
		return nil, fmt.Errorf("find propagation candidates: %w", err)
	}
	if len(candidates) == 0 {
		return s.createEmptyPlan(ctx, eventID, projectID, "项目中暂无章节需要更新")
	}

	// ── 3. LLM impact analysis (NO open transaction) ─────────────────────────
	impactItems, summary, err := s.analyzeImpact(ctx, projectID, req, candidates)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		s.logger.Warn("impact analysis failed; falling back to mark-all",
			zap.Error(err))
		for _, c := range candidates {
			impactItems = append(impactItems, impactResult{
				ItemID:            c.ID,
				ItemType:          "chapter",
				Affected:          true,
				ImpactDescription: "自动分析失败，请人工审核",
				PatchInstruction:  req.ChangeSummary,
			})
		}
		summary = "自动分析失败，已将所有相关章节标记为待检查"
	}

	// Keep only actually-affected items; sort by chapter order.
	affected := normalizeImpactResults(impactItems, candidates, req.ChangeSummary)
	chapterOrder := make(map[string]int, len(candidates))
	for _, candidate := range candidates {
		chapterOrder[candidate.ID] = candidate.ChapterNum
	}
	sort.Slice(affected, func(i, j int) bool {
		return chapterOrder[affected[i].ItemID] < chapterOrder[affected[j].ItemID]
	})

	// ── 4. Persist plan + items (short tx) ───────────────────────────────────
	planID := uuid.New().String()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback(ctx)

	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return nil, err
	}
	planStatus := "ready"
	eventStatus := "analyzed"
	if len(affected) == 0 {
		planStatus = "done"
		eventStatus = "done"
	}
	if _, err = tx.Exec(ctx,
		`INSERT INTO patch_plans
		     (id, change_event_id, project_id, impact_summary, total_items, done_items, status, created_at, updated_at)
		 VALUES ($1,$2,$3,$4,$5,0,$6,NOW(),NOW())`,
		planID, eventID, projectID, summary, len(affected), planStatus,
	); err != nil {
		return nil, fmt.Errorf("insert patch_plan: %w", err)
	}

	itemRows := make([][]interface{}, 0, len(affected))
	for i, it := range affected {
		itemRows = append(itemRows, []interface{}{uuid.NewString(), planID, it.ItemType, it.ItemID, i + 1, it.ImpactDescription, it.PatchInstruction})
	}
	if err := executeBulkValues(ctx, tx,
		`INSERT INTO patch_items (id,plan_id,item_type,item_id,item_order,impact_description,patch_instruction,created_at,updated_at)`,
		itemRows, ",NOW(),NOW()", ""); err != nil {
		return nil, fmt.Errorf("insert patch items: %w", err)
	}

	if _, err = tx.Exec(ctx,
		`UPDATE change_events SET status = $2, updated_at = NOW() WHERE id = $1`,
		eventID, eventStatus,
	); err != nil {
		return nil, fmt.Errorf("update event status: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit: %w", err)
	}
	return s.GetPlan(ctx, planID)
}

// GetPlan reads items and counters under the same short plan lock used by all
// review/completion mutations, so a response cannot mix two committed versions.
func (s *EditPropagationService) GetPlan(ctx context.Context, planID string) (*models.PatchPlan, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if err := lockPatchPlan(ctx, tx, planID); err != nil {
		return nil, err
	}
	p := models.PatchPlan{Items: make([]models.PatchItem, 0)}
	if err := tx.QueryRow(ctx,
		`SELECT id, change_event_id, project_id, impact_summary,
		        total_items, done_items, status, COALESCE(created_at,updated_at,NOW()), COALESCE(updated_at,created_at,NOW())
		 FROM patch_plans WHERE id = $1`, planID,
	).Scan(&p.ID, &p.ChangeEventID, &p.ProjectID, &p.ImpactSummary,
		&p.TotalItems, &p.DoneItems, &p.Status, &p.CreatedAt, &p.UpdatedAt,
	); err != nil {
		return nil, fmt.Errorf("get plan: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`UPDATE patch_items
		 SET status='failed', execution_token=NULL, updated_at=NOW()
		 WHERE plan_id=$1 AND status='executing' AND updated_at < $2`,
		planID, time.Now().UTC().Add(-patchExecutionLease)); err != nil {
		return nil, fmt.Errorf("recover stale patch executions: %w", err)
	}

	rows, err := tx.Query(ctx,
		`SELECT id, plan_id, item_type, item_id, item_order,
		        impact_description, patch_instruction,
		        status, result_snapshot, COALESCE(created_at,updated_at,NOW()), COALESCE(updated_at,created_at,NOW())
		 FROM patch_items WHERE plan_id = $1 ORDER BY item_order`, planID)
	if err != nil {
		return nil, fmt.Errorf("get items: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var it models.PatchItem
		var rs []byte
		if err := rows.Scan(
			&it.ID, &it.PlanID, &it.ItemType, &it.ItemID, &it.ItemOrder,
			&it.ImpactDescription, &it.PatchInstruction,
			&it.Status, &rs, &it.CreatedAt, &it.UpdatedAt,
		); err != nil {
			return nil, err
		}
		it.ResultSnapshot = json.RawMessage(rs)
		p.Items = append(p.Items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("get plan items rows: %w", err)
	}
	rows.Close()
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &p, nil
}

// ListChangeEvents returns change events for a project, newest-first.
func (s *EditPropagationService) ListChangeEvents(ctx context.Context, projectID string) ([]models.ChangeEvent, error) {
	rows, err := s.db.Query(ctx,
		`SELECT event.id, event.project_id,
		        (SELECT plan.id FROM patch_plans plan
		          WHERE plan.change_event_id=event.id
		          ORDER BY plan.created_at DESC, plan.id DESC LIMIT 1),
		        event.entity_type, event.entity_id, event.change_summary,
		        event.old_snapshot, event.new_snapshot, event.status,
		        COALESCE(event.created_at,event.updated_at,NOW()), COALESCE(event.updated_at,event.created_at,NOW())
		 FROM change_events event WHERE event.project_id = $1
		 ORDER BY event.created_at DESC, event.id DESC`, projectID)
	if err != nil {
		return nil, fmt.Errorf("list events: %w", err)
	}
	defer rows.Close()

	var out []models.ChangeEvent
	for rows.Next() {
		var ev models.ChangeEvent
		var old, newSnap []byte
		if err := rows.Scan(
			&ev.ID, &ev.ProjectID, &ev.PlanID, &ev.EntityType, &ev.EntityID, &ev.ChangeSummary,
			&old, &newSnap, &ev.Status, &ev.CreatedAt, &ev.UpdatedAt,
		); err != nil {
			return nil, err
		}
		ev.OldSnapshot = json.RawMessage(old)
		ev.NewSnapshot = json.RawMessage(newSnap)
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list change events rows: %w", err)
	}
	return out, nil
}

func normalizeChangeEventRequest(req *models.CreateChangeEventRequest) error {
	req.EntityType = strings.ToLower(strings.TrimSpace(req.EntityType))
	req.EntityID = strings.TrimSpace(req.EntityID)
	req.ChangeSummary = strings.TrimSpace(req.ChangeSummary)
	if _, err := uuid.Parse(req.EntityID); err != nil {
		return fmt.Errorf("%w: entity_id must be a UUID", ErrInvalidChangeEvent)
	}
	if req.ChangeSummary == "" || utf8.RuneCountInString(req.ChangeSummary) > 10_000 {
		return fmt.Errorf("%w: change_summary must contain 1 to 10000 characters", ErrInvalidChangeEvent)
	}
	for name, snapshot := range map[string]json.RawMessage{
		"old_snapshot": req.OldSnapshot,
		"new_snapshot": req.NewSnapshot,
	} {
		if len(snapshot) == 0 {
			continue
		}
		if len(snapshot) > 64*1024 {
			return fmt.Errorf("%w: %s exceeds 64 KiB", ErrInvalidChangeEvent, name)
		}
		if !json.Valid(snapshot) {
			return fmt.Errorf("%w: %s must be valid JSON", ErrInvalidChangeEvent, name)
		}
	}
	return nil
}

func (s *EditPropagationService) validateChangeEventEntity(
	ctx context.Context,
	projectID, entityType, entityID string,
) error {
	tables := map[string]string{
		"character":     "characters",
		"world_bible":   "world_bibles",
		"outline":       "outlines",
		"foreshadowing": "foreshadowings",
		"blueprint":     "book_blueprints",
	}
	table, ok := tables[entityType]
	if !ok {
		return fmt.Errorf("%w: unsupported entity_type %q", ErrInvalidChangeEvent, entityType)
	}
	var exists bool
	query := "SELECT EXISTS(SELECT 1 FROM " + table + " WHERE id=$1 AND project_id=$2)"
	if err := s.db.QueryRow(ctx, query, entityID, projectID).Scan(&exists); err != nil {
		return fmt.Errorf("validate change event entity: %w", err)
	}
	if !exists {
		return fmt.Errorf("%w: %s", ErrChangeEventEntityNotFound, entityType)
	}
	return nil
}

// UpdatePatchItemStatus sets the status of a single patch item (approve/skip).
func (s *EditPropagationService) UpdatePatchItemStatus(ctx context.Context, itemID, status string) error {
	if status != "approved" && status != "skipped" && status != "pending" {
		return fmt.Errorf("%w: unsupported target status %q", ErrInvalidPatchItemTransition, status)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var planID, currentStatus string
	if err := tx.QueryRow(ctx, `SELECT plan_id FROM patch_items WHERE id=$1`, itemID).Scan(&planID); err != nil {
		return err
	}
	if err := lockPatchPlan(ctx, tx, planID); err != nil {
		return err
	}
	if err := tx.QueryRow(ctx,
		`SELECT status FROM patch_items WHERE id=$1 AND plan_id=$2 FOR UPDATE`, itemID, planID).
		Scan(&currentStatus); err != nil {
		return err
	}
	if currentStatus == status {
		return tx.Commit(ctx)
	}
	if currentStatus == "executing" || currentStatus == "done" {
		return fmt.Errorf("%w: cannot change %s item to %s", ErrInvalidPatchItemTransition, currentStatus, status)
	}
	if currentStatus != "pending" && currentStatus != "approved" && currentStatus != "skipped" && currentStatus != "failed" {
		return fmt.Errorf("%w: unknown current status %q", ErrInvalidPatchItemTransition, currentStatus)
	}
	updated, err := tx.Exec(ctx,
		`UPDATE patch_items
		 SET status=$1::text,
		     execution_token=NULL,
		     result_snapshot=CASE WHEN $1 IN ('pending','approved') THEN NULL ELSE result_snapshot END,
		     updated_at=NOW()
		 WHERE id=$2 AND status=$3`, status, itemID, currentStatus)
	if err != nil {
		return err
	}
	if updated.RowsAffected() == 0 {
		return fmt.Errorf("%w: item changed concurrently", ErrInvalidPatchItemTransition)
	}
	if err := s.refreshPatchPlanState(ctx, tx, planID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// UpdatePatchItemsStatus updates a plan's matching review items atomically.
// It replaces the frontend's previous one-request-per-item approval loop.
func (s *EditPropagationService) UpdatePatchItemsStatus(
	ctx context.Context,
	planID, fromStatus, status string,
) (int64, error) {
	allowedSource := fromStatus == "pending" || fromStatus == "approved" ||
		fromStatus == "skipped" || fromStatus == "failed"
	allowedTarget := status == "pending" || status == "approved" || status == "skipped"
	if !allowedSource || !allowedTarget || fromStatus == status {
		return 0, fmt.Errorf("%w: unsupported bulk transition %s to %s",
			ErrInvalidPatchItemTransition, fromStatus, status)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	if err := lockPatchPlan(ctx, tx, planID); err != nil {
		return 0, err
	}
	updated, err := tx.Exec(ctx,
		`UPDATE patch_items
		 SET status=$1::text,
		     execution_token=NULL,
		     result_snapshot=CASE WHEN $1 IN ('pending','approved') THEN NULL ELSE result_snapshot END,
		     updated_at=NOW()
		 WHERE plan_id=$2 AND status=$3`,
		status, planID, fromStatus)
	if err != nil {
		return 0, err
	}
	if err := s.refreshPatchPlanState(ctx, tx, planID); err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return updated.RowsAffected(), nil
}

func (s *EditPropagationService) refreshPatchPlanState(ctx context.Context, tx *database.Tx, planID string) error {
	if _, err := tx.Exec(ctx,
		`UPDATE patch_plans
		 SET done_items=(
		       SELECT COUNT(*) FROM patch_items
		       WHERE plan_id=$1 AND status IN ('done','skipped')
		     ),
		     status=CASE WHEN EXISTS(
		       SELECT 1 FROM patch_items WHERE plan_id=$1 AND status NOT IN ('done','skipped')
		     ) THEN 'ready' ELSE 'done' END,
		     updated_at=NOW()
		 WHERE id=$1`, planID); err != nil {
		return fmt.Errorf("refresh patch plan state: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`UPDATE change_events
		 SET status=CASE WHEN EXISTS(
		       SELECT 1 FROM patch_plans WHERE id=$1 AND status='done'
		     ) THEN 'done' ELSE 'analyzed' END,
		     updated_at=NOW()
		 WHERE id=(SELECT change_event_id FROM patch_plans WHERE id=$1)`, planID); err != nil {
		return fmt.Errorf("refresh change event state: %w", err)
	}
	return nil
}

// Use project -> plan -> item everywhere, including single-item review. Taking
// an item first deadlocks with bulk review, and refreshing an aggregate without
// first serializing plan writers can commit a count from an old SQL snapshot.
func lockPatchPlan(ctx context.Context, tx *database.Tx, planID string) error {
	var projectID, lockedID string
	if err := tx.QueryRow(ctx, `SELECT project_id FROM patch_plans WHERE id=$1`, planID).Scan(&projectID); err != nil {
		return err
	}
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return err
	}
	return tx.QueryRow(ctx, `SELECT id FROM patch_plans WHERE id=$1 FOR UPDATE`, planID).Scan(&lockedID)
}

func completePatchItemExecution(
	ctx context.Context,
	tx *database.Tx,
	itemID, executionToken string,
	resultSnapshot json.RawMessage,
) error {
	updated, err := tx.Exec(ctx,
		`UPDATE patch_items
		 SET status='done', execution_token=NULL, result_snapshot=$1, updated_at=NOW()
		 WHERE id=$2 AND status='executing' AND execution_token=$3`,
		resultSnapshot, itemID, executionToken)
	if err != nil {
		return fmt.Errorf("update patch item: %w", err)
	}
	if updated.RowsAffected() == 0 {
		return ErrPatchExecutionLeaseLost
	}
	return nil
}

// A propagation patch must contain the full manuscript. Reject unrelated
// responses before taking any review locks or invalidating dependent chapters.
func validatePropagationRewrite(source, candidate string) error {
	source = strings.TrimSpace(source)
	candidate = strings.TrimSpace(candidate)
	if candidate == "" {
		return fmt.Errorf("LLM rewrite returned empty chapter content")
	}
	lower := strings.ToLower(candidate)
	for _, prefix := range []string{"抱歉，我无法", "对不起，我无法", "作为一个ai", "作为一个人工智能", "as an ai", "i'm sorry, but i", "i cannot fulfill", "i can’t assist"} {
		if strings.HasPrefix(lower, prefix) {
			return fmt.Errorf("LLM rewrite returned a refusal")
		}
	}
	if hasProseRevisionWrapper(candidate) && !hasProseRevisionWrapper(source) {
		return fmt.Errorf("LLM rewrite returned editorial markup")
	}
	// Allow existing unconventional formatting. A targeted edit must not add
	// malformed paragraphs, unclosed quotes or instructions to the manuscript.
	existing := map[string]int{}
	for _, v := range detectChapterManuscriptContractIssues(source, nil) {
		existing[v.Type]++
	}
	for _, v := range detectChapterManuscriptContractIssues(candidate, nil) {
		if existing[v.Type] == 0 {
			return fmt.Errorf("LLM rewrite failed manuscript validation: %s", v.Type)
		}
		existing[v.Type]--
	}
	if n := utf8.RuneCountInString(source); n >= 128 && (utf8.RuneCountInString(candidate)*100 < n*minimumStructuralProseRevisionSourcePercent || proseNgramOverlap(source, candidate, 4) < minimumProseRevisionNgramOverlap) {
		return fmt.Errorf("LLM rewrite did not preserve the full chapter")
	}
	return nil
}

// ExecutePatchItem runs the targeted LLM rewrite for an approved chapter item.
// The LLM call runs OUTSIDE any transaction; the DB write is a short atomic TX.
func (s *EditPropagationService) ExecutePatchItem(ctx context.Context, itemID string) (retErr error) {
	// Load item metadata
	var item models.PatchItem
	var projectID string
	if err := s.db.QueryRow(ctx,
		`SELECT pi.id, pi.plan_id, pi.item_type, pi.item_id, pi.patch_instruction, pi.status,
		        pi.updated_at, pp.project_id
		 FROM patch_items pi
		 JOIN patch_plans pp ON pp.id = pi.plan_id
		 WHERE pi.id = $1`, itemID,
	).Scan(&item.ID, &item.PlanID, &item.ItemType, &item.ItemID, &item.PatchInstruction,
		&item.Status, &item.UpdatedAt, &projectID); err != nil {
		return fmt.Errorf("get item: %w", err)
	}
	if item.Status == "done" {
		return nil
	}
	settingsCtx, _, err := EnsureProjectGenerationSettings(ctx, s.db, projectID)
	if err != nil {
		return fmt.Errorf("load project generation settings: %w", err)
	}
	ctx = settingsCtx
	staleExecution := item.Status == "executing" && item.UpdatedAt.Before(time.Now().UTC().Add(-patchExecutionLease))
	if item.Status != "approved" && !staleExecution {
		return fmt.Errorf("%w: patch item must be approved before execution", ErrInvalidPatchItemTransition)
	}

	// Non-chapter items (outline/foreshadowing) have no auto-rewrite; just mark done.
	if item.ItemType != "chapter" {
		tx, err := s.db.Begin(ctx)
		if err != nil {
			return err
		}
		defer tx.Rollback(ctx)
		if err := lockPatchPlan(ctx, tx, item.PlanID); err != nil {
			return err
		}
		updated, err := tx.Exec(ctx,
			`UPDATE patch_items
			 SET status='done', execution_token=NULL, updated_at=NOW()
			 WHERE id=$1 AND (
			   status='approved'
			   OR (status='executing' AND updated_at < $2)
			 )`, itemID, time.Now().UTC().Add(-patchExecutionLease))
		if err != nil {
			return err
		}
		if updated.RowsAffected() == 0 {
			return fmt.Errorf("%w: patch item state changed before execution", ErrInvalidPatchItemTransition)
		}
		if err := s.refreshPatchPlanState(ctx, tx, item.PlanID); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	if err := checkChapterMutable(ctx, s.db, item.ItemID); err != nil {
		return err
	}

	// Fetch the exact chapter version that the rewrite is based on. The final
	// update uses the same version as an optimistic guard.
	var content, volumeID string
	var chapterVersion, chapterNum int
	if err := s.db.QueryRow(ctx,
		`SELECT content, version, chapter_num, COALESCE(volume_id::text, '')
		 FROM chapters WHERE id=$1 AND project_id=$2`, item.ItemID, projectID,
	).Scan(&content, &chapterVersion, &chapterNum, &volumeID); err != nil {
		return fmt.Errorf("get chapter content: %w", err)
	}
	projectLanguage, err := loadProjectWritingLanguage(ctx, s.db, projectID)
	if err != nil {
		return err
	}

	// Mark as executing so the UI can show progress. A stale execution can be
	// reclaimed, but the owner token fences its late result from the final TX.
	executionToken := uuid.NewString()
	claimed, err := s.db.Exec(ctx,
		`UPDATE patch_items
		 SET status='executing', execution_token=$2, updated_at=NOW()
		 WHERE id=$1 AND (
		   status='approved'
		   OR (status='executing' AND updated_at < $3)
		 )`, itemID, executionToken, time.Now().UTC().Add(-patchExecutionLease))
	if err != nil {
		return fmt.Errorf("claim patch item: %w", err)
	}
	if claimed.RowsAffected() == 0 {
		return fmt.Errorf("%w: patch item state changed before execution", ErrInvalidPatchItemTransition)
	}
	defer func() {
		if retErr != nil {
			writeCtx, cancel := backgroundWriteContext()
			_, stateErr := s.db.Exec(writeCtx,
				`UPDATE patch_items
				 SET status='failed', execution_token=NULL, updated_at=NOW()
				 WHERE id=$1 AND status='executing' AND execution_token=$2`, itemID, executionToken)
			cancel()
			if stateErr != nil {
				retErr = errors.Join(retErr, fmt.Errorf("mark patch item failed: %w", stateErr))
			}
		}
	}()

	// ── Targeted LLM rewrite (NO open DB transaction) ────────────────────────
	userMsg := writingLanguageInstruction(projectLanguage) + "\n\n" + fmt.Sprintf(
		"请根据以下修改说明，对章节内容中涉及的段落进行精确修改，其余内容保持不变。返回完整章节内容。\n\n"+
			"修改说明：\n%s\n\n原章节内容：\n%s",
		item.PatchInstruction, content)

	resp, err := s.ai.Chat(ctx, gateway.ChatRequest{
		Task:      "propagation_patch",
		ProjectID: projectID,
		AgentType: "reviser",
		Messages: []gateway.ChatMessage{
			{
				Role:    "system",
				Content: writingLanguageInstruction(projectLanguage) + "\n你是专业小说编辑，请精准完成指定段落的修改，保持其余内容原封不动，返回完整章节。",
			},
			{Role: "user", Content: userMsg},
		},
	})
	if err != nil {
		return fmt.Errorf("LLM rewrite: %w", err)
	}
	newContent := strings.TrimSpace(resp.Content)
	if err := validatePropagationRewrite(content, newContent); err != nil {
		return err
	}

	previewRunes := []rune(newContent)
	if len(previewRunes) > 200 {
		previewRunes = previewRunes[:200]
	}
	resultSnap, err := json.Marshal(map[string]interface{}{
		"preview":      string(previewRunes),
		"from_version": chapterVersion,
		"to_version":   chapterVersion + 1,
	})
	if err != nil {
		return fmt.Errorf("encode propagation result snapshot: %w", err)
	}
	newSummary := summarizeManualChapterContent(newContent)
	newWordCount := utf8.RuneCountInString(newContent)

	// ── Short TX: update chapter + item + plan counter ───────────────────────
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockPatchPlan(ctx, tx, item.PlanID); err != nil {
		return err
	}

	snapshotResult, err := tx.Exec(ctx,
		`INSERT INTO chapter_snapshots
		    (id, chapter_id, version, title, content, word_count, summary, gen_params, quality_report, originality_score, source, note, created_at)
		 SELECT $1, id, version, title, content, word_count, summary, gen_params, quality_report, originality_score,
		        'before_propagation_patch', $4, NOW()
		 FROM chapters WHERE id = $2 AND version = $3
		 ON CONFLICT (chapter_id, version, source) DO NOTHING`,
		uuid.New().String(), item.ItemID, chapterVersion, fmt.Sprintf("patch item %s", itemID))
	if err != nil {
		return fmt.Errorf("snapshot chapter before patch: %w", err)
	}
	if snapshotResult.RowsAffected() == 0 {
		return fmt.Errorf("chapter changed before propagation patch: %w", workflow.ErrOptimisticLock)
	}
	// Invalidate and lock project review state before taking the chapter row
	// lock. Review persistence uses the same order, avoiding a PostgreSQL
	// project/chapter lock inversion under concurrent patching and review.
	if err := clearChapterDerivedStateTx(ctx, tx, item.ItemID); err != nil {
		return err
	}
	if _, err := rollbackChapterSettlementTx(ctx, tx, item.ItemID); err != nil {
		return mapChapterMutationError(err)
	}

	chapterUpdate, err := tx.Exec(ctx,
		`UPDATE chapters
		 SET content = $1,
		     word_count = $2,
		     summary = $3,
		     status = 'needs_recheck',
		     quality_report = '{}',
		     originality_score = 0,
		     genre_compliance_score = 1.0,
		     genre_violations = '[]',
		     post_process_status = 'pending',
		     post_process_attempt_id = NULL,
		     post_process_task_id = NULL,
		     post_process_started_at = NULL,
		     post_processed_at = NULL,
		     input_tokens = input_tokens + $4,
		     output_tokens = output_tokens + $5,
		     version = version + 1,
		     updated_at = NOW()
		 WHERE id = $6 AND version = $7`,
		newContent, newWordCount, newSummary, resp.InputTokens, resp.OutputTokens, item.ItemID, chapterVersion,
	)
	if err != nil {
		return fmt.Errorf("update chapter: %w", err)
	}
	if chapterUpdate.RowsAffected() == 0 {
		return fmt.Errorf("chapter changed before propagation patch: %w", workflow.ErrOptimisticLock)
	}
	if volumeID != "" {
		if err := rebuildVolumeArcSummaryWithExecutor(ctx, tx, projectID, volumeID); err != nil {
			return err
		}
	}

	if err := completePatchItemExecution(ctx, tx, itemID, executionToken, resultSnap); err != nil {
		return err
	}

	if err := s.refreshPatchPlanState(ctx, tx, item.PlanID); err != nil {
		return err
	}
	if _, err := queueExternalDataCleanup(ctx, tx, externalDataCleanupPayload{
		ProjectID:          projectID,
		SourceID:           item.ItemID,
		KeepSourceRevision: map[string]string{item.ItemID: fmt.Sprintf("v:%d", chapterVersion+1)},
		DeleteVector:       true,
	}); err != nil {
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit patch: %w", err)
	}
	if s.rdb != nil {
		_ = s.rdb.Del(ctx,
			fmt.Sprintf("chapter_summary:%s:%d", projectID, chapterNum),
			fmt.Sprintf("chapter_content:%s:%d", projectID, chapterNum)).Err()
	}
	return nil
}
