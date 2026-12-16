package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
	"go.uber.org/zap"
)

var (
	ErrBlueprintNotApproved   = errors.New("WF_001: 整书资产包必须审核通过")
	ErrPrevChapterNotApproved = errors.New("WF_002: 上一章尚未审核通过")
	ErrVolumeGateClosed       = errors.New("WF_003: 当前卷尚未通过卷级审核")
	ErrInvalidTransition      = errors.New("WF_004: 无效状态转换")
	ErrSnapshotNotFound       = errors.New("WF_005: 未找到可回退快照")
	ErrOptimisticLock         = errors.New("WF_006: 并发修改冲突")
	ErrStrictReviewRequired   = errors.New("WF_007: 严格审核模式需要人工审核")
	ErrRunAlreadyActive       = errors.New("WF_008: 该项目已有运行中的管线")
	ErrVolumePlanExhausted    = errors.New("WF_010: 已到规划卷末，请先在互动构思中追加下一卷")
	ErrPrevChapterQualityGate = errors.New("WF_009: 上一章短期审查已失效或未通过")
)

type Engine struct {
	db            *database.DB
	logger        *zap.Logger
	mutationGuard func(context.Context, *database.Tx, string) error
}

type rawJSONScanner struct {
	dst *json.RawMessage
}

func (s rawJSONScanner) Scan(src interface{}) error {
	if s.dst == nil {
		return nil
	}
	switch v := src.(type) {
	case nil:
		*s.dst = nil
	case []byte:
		*s.dst = append((*s.dst)[:0], v...)
	case string:
		*s.dst = append((*s.dst)[:0], v...)
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		*s.dst = append((*s.dst)[:0], b...)
	}
	if len(*s.dst) == 0 {
		*s.dst = json.RawMessage(`null`)
	}
	return nil
}

func NewEngine(
	db *database.DB,
	logger *zap.Logger,
	mutationGuards ...func(context.Context, *database.Tx, string) error,
) *Engine {
	engine := &Engine{db: db, logger: logger}
	if len(mutationGuards) > 0 {
		engine.mutationGuard = mutationGuards[0]
	}
	return engine
}

func (e *Engine) CreateRun(ctx context.Context, projectID string, strictReview bool) (string, error) {
	runID := uuid.New().String()
	_, err := e.db.Exec(ctx,
		`INSERT INTO workflow_runs (id, project_id, strict_review, current_step, status, created_at, updated_at)
		 VALUES ($1, $2, $3, 'blueprint', 'running', NOW(), NOW())`,
		runID, projectID, strictReview)
	if err != nil {
		return "", fmt.Errorf("create run: %w", err)
	}
	return runID, nil
}

// ResumeOrCreateRun returns an existing active (running) workflow run for the project,
// or creates a new one if none exists. This prevents duplicate active runs and supports
// mid-pipeline resume (e.g. after the user manually finalises a blueprint).
func (e *Engine) ResumeOrCreateRun(ctx context.Context, projectID string, strictReview bool) (runID string, resumed bool, err error) {
	candidateID := uuid.New().String()
	insertErr := e.db.QueryRow(ctx,
		`INSERT INTO workflow_runs (id, project_id, strict_review, current_step, status, created_at, updated_at)
		 VALUES ($1, $2, $3, 'blueprint', 'running', NOW(), NOW())
		 ON CONFLICT (project_id) WHERE status = 'running' DO NOTHING
		 RETURNING id`,
		candidateID, projectID, strictReview).Scan(&runID)
	if insertErr == nil {
		return runID, false, nil
	}
	if !errors.Is(insertErr, database.ErrNoRows) {
		return "", false, fmt.Errorf("create or resume workflow run: %w", insertErr)
	}
	if err := e.db.QueryRow(ctx,
		`SELECT id FROM workflow_runs
		 WHERE project_id = $1 AND status = 'running'
		 ORDER BY created_at DESC LIMIT 1`, projectID).Scan(&runID); err != nil {
		return "", false, fmt.Errorf("load active workflow run: %w", err)
	}
	e.logger.Info("resuming existing workflow run",
		zap.String("project_id", projectID),
		zap.String("run_id", runID))
	return runID, true, nil
}

func (e *Engine) CanGenerateNextChapter(ctx context.Context, projectID string) error {
	return e.CanGenerateThroughChapter(ctx, projectID, 0)
}

// CanGenerateThroughChapter fences a whole batch before its first model call.
// Legacy continuation projects without a serial plan retain their bypass.
func (e *Engine) CanGenerateThroughChapter(ctx context.Context, projectID string, requestedEnd int) error {
	// For continuation projects (imported reference books), skip the blueprint gate
	// when there are reference book chapters to use as prior context.
	var isContinuation bool
	var planMode string
	var continuationRefID *string
	if err := e.db.QueryRow(ctx,
		`SELECT COALESCE(project_type, 'original') = 'continuation', continuation_ref_id,
		        COALESCE((SELECT plan_mode FROM book_blueprints WHERE project_id=$1),'')
		 FROM projects WHERE id = $1`, projectID,
	).Scan(&isContinuation, &continuationRefID, &planMode); err != nil {
		return fmt.Errorf("load project continuation mode: %w", err)
	}
	if isContinuation && continuationRefID != nil && planMode == "" {
		// Continuation mode: verify that the reference book has at least one chapter.
		var refChapterCount int
		if err := e.db.QueryRow(ctx,
			`SELECT COUNT(*) FROM reference_book_chapters WHERE ref_id = $1 AND is_deleted = FALSE`,
			*continuationRefID).Scan(&refChapterCount); err != nil {
			return fmt.Errorf("count continuation reference chapters: %w", err)
		}
		if refChapterCount > 0 {
			// Blueprint gate bypassed — reference chapters serve as prior context.
			// Still check the prev AI-generated chapter approval.
			goto checkPrevChapter
		}
	}

	{
		// The blueprint row is the business authority. Historical workflow runs must
		// never keep the gate open after the blueprint is edited or imported again.
		var bpApproved bool
		err := e.db.QueryRow(ctx,
			`SELECT EXISTS(
					SELECT 1 FROM book_blueprints
					WHERE project_id = $1 AND status = 'approved'
				)`, projectID).Scan(&bpApproved)
		if err != nil {
			return fmt.Errorf("check blueprint: %w", err)
		}
		if !bpApproved {
			return ErrBlueprintNotApproved
		}
	}

checkPrevChapter:
	var lastChapterNum int
	err := e.db.QueryRow(ctx,
		`SELECT COALESCE(MAX(chapter_num), 0) FROM chapters WHERE project_id = $1`, projectID).Scan(&lastChapterNum)
	if err != nil {
		return fmt.Errorf("check chapters: %w", err)
	}

	if planMode != "" {
		var first, last int
		if err := e.db.QueryRow(ctx, `SELECT COALESCE(MIN(chapter_start),0),COALESCE(MAX(chapter_end),0)
			FROM volumes WHERE project_id=$1`, projectID).Scan(&first, &last); err != nil {
			return fmt.Errorf("check serial plan: %w", err)
		}
		next := lastChapterNum + 1
		if lastChapterNum == 0 && isContinuation {
			next = first
		}
		if first <= 0 || next < first || next > last || requestedEnd > last {
			return ErrVolumePlanExhausted
		}
	}
	if lastChapterNum == 0 {
		return nil
	}

	// Auto-review changes who approves the chapter, not the ordering contract.
	// A failed automatic settlement must stop the queue before a later chapter
	// can observe incomplete character or foreshadowing state.
	var prevVersion int
	var qualityReviewRevision int64
	var prevQuality json.RawMessage
	err = e.db.QueryRow(ctx,
		`SELECT chapter.version, COALESCE(chapter.quality_report, '{}'),
		        COALESCE((
		          SELECT MAX(invalidation.revision)
		          FROM review_evidence_invalidations invalidation
		          WHERE invalidation.project_id=chapter.project_id
		            AND invalidation.evidence_kind='quality'
		            AND invalidation.chapter_start<=chapter.chapter_num
		        ),0)
		 FROM chapters chapter
		 JOIN projects project ON project.id=chapter.project_id
		 WHERE chapter.project_id=$1 AND chapter.chapter_num=$2
		   AND chapter.status='approved' AND chapter.post_process_status='completed'`,
		projectID, lastChapterNum,
	).Scan(&prevVersion, rawJSONScanner{dst: &prevQuality}, &qualityReviewRevision)
	if errors.Is(err, database.ErrNoRows) {
		return ErrPrevChapterNotApproved
	}
	if err != nil {
		return fmt.Errorf("check prev chapter: %w", err)
	}
	if !workflowQualityReportPasses(prevQuality, prevVersion, qualityReviewRevision) {
		return ErrPrevChapterQualityGate
	}

	return nil
}

func workflowQualityReportPasses(raw json.RawMessage, chapterVersion int, qualityReviewRevision ...int64) bool {
	if chapterVersion <= 0 || len(raw) == 0 {
		return false
	}
	var report models.QualityReport
	if err := json.Unmarshal(raw, &report); err != nil {
		return false
	}
	if len(qualityReviewRevision) == 0 {
		return models.ShortTermQualityReportPassesFinalization(&report, chapterVersion)
	}
	return models.ShortTermQualityReportPassesFinalizationAtRevision(
		&report, chapterVersion, qualityReviewRevision[0],
	)
}

// IsStrictReview returns true if the latest workflow run for the project has
// strict_review enabled (i.e. chapters require manual human approval).
func (e *Engine) IsStrictReview(ctx context.Context, projectID string) bool {
	var strict bool
	if err := e.db.QueryRow(ctx,
		`SELECT COALESCE(strict_review, true)
		 FROM workflow_runs
		 WHERE project_id = $1
		 ORDER BY created_at DESC LIMIT 1`, projectID).Scan(&strict); err != nil {
		return true // safe default
	}
	return strict
}

func (e *Engine) TransitStep(ctx context.Context, stepID string, toStatus string, version int) error {
	return e.ReviewStep(ctx, stepID, toStatus, "", version)
}

func (e *Engine) ReviewStep(ctx context.Context, stepID, toStatus, comment string, version int) error {
	if toStatus != "approved" && toStatus != "rejected" {
		return ErrInvalidTransition
	}
	if version < 0 {
		return ErrInvalidTransition
	}
	result, err := e.db.Exec(ctx,
		`UPDATE workflow_steps
		 SET status = $1, review_comment = $2, version = version + 1, reviewed_at = NOW()
		 WHERE id = $3 AND version = $4
		   AND status IN ('generated', 'pending_review', 'needs_recheck')
		   AND EXISTS (
		     SELECT 1 FROM workflow_runs wr
		      WHERE wr.id=workflow_steps.run_id AND wr.status='running'
		   )`,
		toStatus, comment, stepID, version)
	if err != nil {
		return fmt.Errorf("transit step: %w", err)
	}
	if result.RowsAffected() == 0 {
		return ErrOptimisticLock
	}
	return nil
}

func (e *Engine) EnsureStep(ctx context.Context, runID, stepKey, gateLevel string, stepOrder int) (string, error) {
	stepID := uuid.New().String()
	var persistedID string
	err := e.db.QueryRow(ctx,
		`INSERT INTO workflow_steps (id, run_id, step_key, step_order, gate_level, status, version, created_at)
		 VALUES ($1, $2, $3, $4, $5, 'pending', 0, NOW())
		 ON CONFLICT (run_id, step_key) DO UPDATE SET
		   step_order = EXCLUDED.step_order,
		   gate_level = EXCLUDED.gate_level
		 RETURNING id`,
		stepID, runID, stepKey, stepOrder, gateLevel).Scan(&persistedID)
	if err != nil {
		return "", fmt.Errorf("ensure workflow step: %w", err)
	}
	return persistedID, nil
}

func (e *Engine) CreateStep(ctx context.Context, runID, stepKey, gateLevel string, stepOrder int) (string, error) {
	stepID := uuid.New().String()
	_, err := e.db.Exec(ctx,
		`INSERT INTO workflow_steps (id, run_id, step_key, step_order, gate_level, status, version, created_at)
		 VALUES ($1, $2, $3, $4, $5, 'pending', 0, NOW())`,
		stepID, runID, stepKey, stepOrder, gateLevel)
	if err != nil {
		return "", fmt.Errorf("create step: %w", err)
	}
	return stepID, nil
}

func (e *Engine) MarkStepGenerated(ctx context.Context, stepID, outputRef string) error {
	if strings.TrimSpace(outputRef) == "" {
		return ErrInvalidTransition
	}
	result, err := e.db.Exec(ctx,
		`UPDATE workflow_steps
		 SET status = CASE WHEN status = 'pending' THEN 'generated' ELSE status END,
		     output_ref = $1,
		     generated_at = COALESCE(generated_at, NOW())
		 WHERE id = $2
		   AND status IN ('pending', 'generated', 'pending_review', 'approved', 'needs_recheck')
		   AND EXISTS (
		     SELECT 1 FROM workflow_runs wr
		      WHERE wr.id=workflow_steps.run_id AND wr.status='running'
		   )`,
		outputRef, stepID)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return ErrOptimisticLock
	}
	return nil
}

type RunHistory struct {
	ID           string       `json:"id"`
	ProjectID    string       `json:"project_id"`
	StrictReview bool         `json:"strict_review"`
	CurrentStep  string       `json:"current_step"`
	Status       string       `json:"status"`
	CreatedAt    time.Time    `json:"created_at"`
	Steps        []StepDetail `json:"steps"`
}

type StepDetail struct {
	ID            string     `json:"id"`
	StepKey       string     `json:"step_key"`
	StepOrder     int        `json:"step_order"`
	GateLevel     string     `json:"gate_level"`
	Status        string     `json:"status"`
	OutputRef     *string    `json:"output_ref"`
	SnapshotRef   *string    `json:"snapshot_ref"`
	ReviewComment string     `json:"review_comment"`
	Version       int        `json:"version"`
	GeneratedAt   *time.Time `json:"generated_at"`
	ReviewedAt    *time.Time `json:"reviewed_at"`
	CreatedAt     time.Time  `json:"created_at"`
}

func (e *Engine) GetRunHistory(ctx context.Context, projectID string) ([]RunHistory, error) {
	// A generation task can finish after its final chapter transaction without a
	// separate workflow transition. Reconcile that durable state before serving
	// the dashboard so a fully approved plan is never reported as still running.
	if _, err := e.CompleteProjectRunIfGenerationComplete(ctx, projectID); err != nil {
		return nil, fmt.Errorf("reconcile completed workflow run: %w", err)
	}
	// Single JOIN query eliminates the N+1 pattern.
	rows, err := e.db.Query(ctx,
		`SELECT wr.id, wr.project_id, wr.strict_review, wr.current_step, wr.status, wr.created_at,
		        ws.id, ws.step_key, ws.step_order, ws.gate_level, ws.status,
		        ws.output_ref, ws.snapshot_ref, ws.review_comment, ws.version,
		        ws.generated_at, ws.reviewed_at, ws.created_at
		 FROM workflow_runs wr
		 LEFT JOIN workflow_steps ws ON ws.run_id = wr.id
		 WHERE wr.project_id = $1
		 ORDER BY wr.created_at DESC, ws.step_order`, projectID)
	if err != nil {
		return nil, fmt.Errorf("query run history: %w", err)
	}
	defer rows.Close()

	runMap := make(map[string]*RunHistory)
	var runOrder []string

	for rows.Next() {
		var (
			runID, runProjectID, currentStep, runStatus string
			strictReview                                bool
			runCreatedAt                                time.Time
			// step columns are nullable due to LEFT JOIN
			stepID        *string
			stepKey       *string
			stepOrder     *int
			gateLevel     *string
			stepStatus    *string
			outputRef     *string
			snapshotRef   *string
			reviewComment *string
			version       *int
			generatedAt   *time.Time
			reviewedAt    *time.Time
			stepCreatedAt *time.Time
		)
		if err := rows.Scan(
			&runID, &runProjectID, &strictReview, &currentStep, &runStatus, &runCreatedAt,
			&stepID, &stepKey, &stepOrder, &gateLevel, &stepStatus,
			&outputRef, &snapshotRef, &reviewComment, &version, &generatedAt, &reviewedAt, &stepCreatedAt,
		); err != nil {
			return nil, err
		}

		if _, exists := runMap[runID]; !exists {
			runMap[runID] = &RunHistory{
				ID:           runID,
				ProjectID:    runProjectID,
				StrictReview: strictReview,
				CurrentStep:  currentStep,
				Status:       runStatus,
				CreatedAt:    runCreatedAt,
			}
			runOrder = append(runOrder, runID)
		}

		if stepID != nil {
			rc := ""
			if reviewComment != nil {
				rc = *reviewComment
			}
			runMap[runID].Steps = append(runMap[runID].Steps, StepDetail{
				ID:            *stepID,
				StepKey:       *stepKey,
				StepOrder:     *stepOrder,
				GateLevel:     *gateLevel,
				Status:        *stepStatus,
				OutputRef:     outputRef,
				SnapshotRef:   snapshotRef,
				ReviewComment: rc,
				Version:       *version,
				GeneratedAt:   generatedAt,
				ReviewedAt:    reviewedAt,
				CreatedAt:     *stepCreatedAt,
			})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate run history: %w", err)
	}

	result := make([]RunHistory, 0, len(runOrder))
	for _, id := range runOrder {
		result = append(result, *runMap[id])
	}
	return result, nil
}

func (e *Engine) Rollback(ctx context.Context, runID, targetStepID, reason string) (int, error) {
	tx, err := e.db.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback(ctx)
	affected, err := e.RollbackTx(ctx, tx, runID, targetStepID, reason)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit rollback: %w", err)
	}
	e.logger.Info("workflow rolled back",
		zap.String("run_id", runID),
		zap.String("target_step_id", targetStepID),
		zap.Int("affected", affected))
	return affected, nil
}

// RollbackTx applies workflow state changes inside a caller-owned transaction so
// chapter state and workflow state can be rewound atomically.
func (e *Engine) RollbackTx(ctx context.Context, tx *database.Tx, runID, targetStepID, reason string) (int, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" || len(reason) > 5000 {
		return 0, ErrInvalidTransition
	}
	var targetOrder int
	var snapshotExists bool
	err := tx.QueryRow(ctx,
		`SELECT ws.step_order,
		        EXISTS(SELECT 1 FROM workflow_snapshots snap
		               WHERE snap.id=ws.snapshot_ref
		                 AND snap.run_id=ws.run_id
		                 AND snap.step_key=ws.step_key)
		 FROM workflow_steps ws
		 JOIN workflow_runs wr ON wr.id=ws.run_id
		 WHERE ws.id=$1 AND ws.run_id=$2 AND wr.status='running'
		 FOR UPDATE`, targetStepID, runID).Scan(&targetOrder, &snapshotExists)
	if errors.Is(err, database.ErrNoRows) {
		return 0, ErrInvalidTransition
	}
	if err != nil {
		return 0, fmt.Errorf("query target step: %w", err)
	}
	if !snapshotExists {
		return 0, ErrSnapshotNotFound
	}

	result, err := tx.Exec(ctx,
		`UPDATE workflow_steps
		 SET status='needs_recheck', version=version+1,
		     review_comment='', reviewed_at=NULL
		 WHERE run_id = $1 AND step_order > $2`,
		runID, targetOrder)
	if err != nil {
		return 0, fmt.Errorf("rollback steps: %w", err)
	}
	affected := int(result.RowsAffected())

	result, err = tx.Exec(ctx,
		`UPDATE workflow_steps
		 SET status='pending', version=version+1,
		     review_comment='', reviewed_at=NULL
		 WHERE id=$1 AND run_id=$2`,
		targetStepID, runID)
	if err != nil {
		return 0, fmt.Errorf("reset target: %w", err)
	}
	if result.RowsAffected() == 0 {
		return 0, ErrOptimisticLock
	}
	if _, err := tx.Exec(ctx,
		`UPDATE workflow_runs
		 SET current_step=(SELECT step_key FROM workflow_steps WHERE id=$2), updated_at=NOW()
		 WHERE id=$1 AND status='running'`, runID, targetStepID); err != nil {
		return 0, fmt.Errorf("rewind workflow run: %w", err)
	}

	reviewID := uuid.New().String()
	_, err = tx.Exec(ctx,
		`INSERT INTO workflow_reviews (id, step_id, action, operator, reason, from_step_order, to_step_order, created_at)
		 VALUES ($1, $2, 'rollback', 'user', $3, $4, $5, NOW())`,
		reviewID, targetStepID, reason, targetOrder, targetOrder)
	if err != nil {
		return 0, fmt.Errorf("record review: %w", err)
	}

	return affected, nil
}

func (e *Engine) SaveSnapshot(ctx context.Context, runID, stepKey string, params, contextPayload, outputPayload, qualityPayload json.RawMessage) error {
	for name, payload := range map[string]*json.RawMessage{
		"params": &params, "context_payload": &contextPayload,
		"output_payload": &outputPayload, "quality_payload": &qualityPayload,
	} {
		if len(*payload) == 0 {
			*payload = json.RawMessage(`{}`)
		}
		if len(*payload) > 20<<20 || !json.Valid(*payload) {
			return fmt.Errorf("workflow snapshot %s must be valid JSON up to 20 MiB", name)
		}
	}
	snapshotID := uuid.New().String()
	tx, err := e.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin workflow snapshot: %w", err)
	}
	defer tx.Rollback(ctx)
	var latestID string
	var latestParams, latestContext, latestOutput, latestQuality json.RawMessage
	latestErr := tx.QueryRow(ctx,
		`SELECT id, params, context_payload, output_payload, quality_payload
		 FROM workflow_snapshots
		 WHERE run_id=$1 AND step_key=$2
		 ORDER BY created_at DESC LIMIT 1`, runID, stepKey).Scan(
		&latestID,
		rawJSONScanner{dst: &latestParams},
		rawJSONScanner{dst: &latestContext},
		rawJSONScanner{dst: &latestOutput},
		rawJSONScanner{dst: &latestQuality},
	)
	if latestErr != nil && !errors.Is(latestErr, database.ErrNoRows) {
		return fmt.Errorf("load latest workflow snapshot: %w", latestErr)
	}
	if latestErr == nil && jsonPayloadEqual(latestParams, params) &&
		jsonPayloadEqual(latestContext, contextPayload) &&
		jsonPayloadEqual(latestOutput, outputPayload) &&
		jsonPayloadEqual(latestQuality, qualityPayload) {
		updated, err := tx.Exec(ctx,
			`UPDATE workflow_steps
			 SET snapshot_ref=$1
			 WHERE run_id=$2 AND step_key=$3
			   AND EXISTS (
			     SELECT 1 FROM workflow_runs wr
			      WHERE wr.id=workflow_steps.run_id AND wr.status='running'
			   )`,
			latestID, runID, stepKey)
		if err != nil {
			return fmt.Errorf("link existing workflow snapshot: %w", err)
		}
		if updated.RowsAffected() == 0 {
			return fmt.Errorf("workflow step %q does not exist in run", stepKey)
		}
		return tx.Commit(ctx)
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO workflow_snapshots (id, run_id, step_key, params, context_payload, output_payload, quality_payload, created_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, NOW())`,
		snapshotID, runID, stepKey, params, contextPayload, outputPayload, qualityPayload); err != nil {
		return fmt.Errorf("save snapshot: %w", err)
	}
	updated, err := tx.Exec(ctx,
		`UPDATE workflow_steps SET snapshot_ref=$1
		 WHERE run_id=$2 AND step_key=$3
		   AND EXISTS (
		     SELECT 1 FROM workflow_runs wr
		      WHERE wr.id=workflow_steps.run_id AND wr.status='running'
		   )`, snapshotID, runID, stepKey)
	if err != nil {
		return fmt.Errorf("link workflow snapshot: %w", err)
	}
	if updated.RowsAffected() == 0 {
		return fmt.Errorf("workflow step %q does not exist in run", stepKey)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit workflow snapshot: %w", err)
	}
	return nil
}

func jsonPayloadEqual(a, b json.RawMessage) bool {
	if bytes.Equal(bytes.TrimSpace(a), bytes.TrimSpace(b)) {
		return true
	}
	var left, right interface{}
	if json.Unmarshal(a, &left) != nil || json.Unmarshal(b, &right) != nil {
		return false
	}
	return reflect.DeepEqual(left, right)
}

func SetChapterStepStatusTx(
	ctx context.Context,
	tx *database.Tx,
	chapterID, status string,
) error {
	switch status {
	case "generated", "pending_review", "approved", "rejected", "needs_recheck":
	default:
		return ErrInvalidTransition
	}
	_, err := tx.Exec(ctx,
		`UPDATE workflow_steps
		 SET status=$2, version=version+1,
		     reviewed_at=CASE WHEN $2 IN ('approved','rejected') THEN NOW() ELSE NULL END
		 WHERE output_ref=$1 AND status<>$2
		   AND run_id=(
		     SELECT wr.id FROM workflow_runs wr
		     JOIN chapters c ON c.project_id=wr.project_id
		     WHERE c.id=$1 AND wr.status='running'
		     LIMIT 1
		   )`, chapterID, status)
	if err != nil {
		return fmt.Errorf("sync chapter workflow step: %w", err)
	}
	return nil
}

// InitRunSteps creates the standard initial workflow steps for a new run and syncs
// their status with the current blueprint state of the project.
func (e *Engine) InitRunSteps(ctx context.Context, runID, projectID string) error {
	// Always create the blueprint step as the first tracked step.
	stepID, err := e.EnsureStep(ctx, runID, "blueprint", "strict", 1)
	if err != nil {
		return fmt.Errorf("create blueprint step: %w", err)
	}

	// Sync the blueprint step with whatever state the blueprint is already in.
	var bpID, bpStatus string
	var masterOutline, relationGraph, globalTimeline json.RawMessage
	qErr := e.db.QueryRow(ctx,
		`SELECT id, status, master_outline, relation_graph, global_timeline
		 FROM book_blueprints
		 WHERE project_id = $1
		 ORDER BY created_at DESC LIMIT 1`, projectID).Scan(
		&bpID, &bpStatus,
		rawJSONScanner{dst: &masterOutline},
		rawJSONScanner{dst: &relationGraph},
		rawJSONScanner{dst: &globalTimeline},
	)
	if qErr == nil {
		var hasSnapshot bool
		if err := e.db.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM workflow_snapshots WHERE run_id=$1 AND step_key='blueprint')`,
			runID).Scan(&hasSnapshot); err != nil {
			return fmt.Errorf("check blueprint workflow snapshot: %w", err)
		}
		var contextPayload, outputPayload json.RawMessage
		if !hasSnapshot {
			contextPayload, err = json.Marshal(map[string]interface{}{
				"project_id":   projectID,
				"blueprint_id": bpID,
			})
			if err != nil {
				return fmt.Errorf("encode current blueprint workflow context: %w", err)
			}
			outputPayload, err = json.Marshal(map[string]interface{}{
				"id":              bpID,
				"status":          bpStatus,
				"master_outline":  masterOutline,
				"relation_graph":  relationGraph,
				"global_timeline": globalTimeline,
			})
			if err != nil {
				return fmt.Errorf("encode current blueprint workflow output: %w", err)
			}
		}
		switch bpStatus {
		case "approved":
			// Blueprint already fully approved: mark step generated then approve it.
			if err := e.MarkStepGenerated(ctx, stepID, bpID); err != nil {
				return fmt.Errorf("mark blueprint step generated: %w", err)
			}
			var status string
			var version int
			if err := e.db.QueryRow(ctx, `SELECT status, version FROM workflow_steps WHERE id = $1`, stepID).Scan(&status, &version); err != nil {
				return fmt.Errorf("load blueprint step version: %w", err)
			}
			if status != "approved" {
				if err := e.TransitStep(ctx, stepID, "approved", version); err != nil {
					return fmt.Errorf("approve blueprint step: %w", err)
				}
			}
		case "pending_review", "generated":
			// Blueprint exists but awaiting review: mark as generated.
			if err := e.MarkStepGenerated(ctx, stepID, bpID); err != nil {
				return fmt.Errorf("mark blueprint step generated: %w", err)
			}
		}
		// "draft" or other states: step stays in 'pending'.
		if !hasSnapshot {
			if err := e.SaveSnapshot(
				ctx, runID, "blueprint", json.RawMessage(`{}`), contextPayload, outputPayload, json.RawMessage(`{}`),
			); err != nil {
				return fmt.Errorf("snapshot current blueprint: %w", err)
			}
		}
	} else if !errors.Is(qErr, database.ErrNoRows) {
		return fmt.Errorf("load current blueprint: %w", qErr)
	}

	return e.initExistingChapterSteps(ctx, runID, projectID)
}

type existingChapterStep struct {
	id               string
	chapterNum       int
	title            string
	content          string
	wordCount        int
	status           string
	version          int
	qualityReport    json.RawMessage
	originalityScore float64
	stepID           *string
	snapshotRef      *string
}

// initExistingChapterSteps repairs a newly started workflow from one joined
// chapter read and one batch transaction. It intentionally does not overwrite
// existing step statuses, preserving an explicit rollback or review decision.
func (e *Engine) initExistingChapterSteps(ctx context.Context, runID, projectID string) error {
	rows, err := e.db.Query(ctx,
		`SELECT c.id, c.chapter_num, c.title, c.content, c.word_count, c.status, c.version,
		        COALESCE(c.quality_report, '{}'), COALESCE(c.originality_score, 0),
		        ws.id, ws.snapshot_ref
		 FROM chapters c
		 LEFT JOIN workflow_steps ws
		   ON ws.run_id=$2 AND ws.step_key=('chapter_' || CAST(c.chapter_num AS TEXT))
		 WHERE c.project_id=$1
		 ORDER BY c.chapter_num`, projectID, runID)
	if err != nil {
		return fmt.Errorf("load existing chapters for workflow: %w", err)
	}
	defer rows.Close()
	chapters := make([]existingChapterStep, 0)
	for rows.Next() {
		var chapter existingChapterStep
		if err := rows.Scan(
			&chapter.id, &chapter.chapterNum, &chapter.title, &chapter.content,
			&chapter.wordCount, &chapter.status, &chapter.version,
			rawJSONScanner{dst: &chapter.qualityReport}, &chapter.originalityScore,
			&chapter.stepID, &chapter.snapshotRef,
		); err != nil {
			return fmt.Errorf("scan existing chapter workflow state: %w", err)
		}
		chapters = append(chapters, chapter)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate existing chapter workflow state: %w", err)
	}
	rows.Close()
	if len(chapters) == 0 {
		return nil
	}

	batch := &database.Batch{}
	for _, chapter := range chapters {
		stepID := uuid.New().String()
		if chapter.stepID != nil {
			stepID = *chapter.stepID
		}
		stepKey := fmt.Sprintf("chapter_%d", chapter.chapterNum)
		stepStatus := chapterWorkflowStatus(chapter.status, chapter.content)
		batch.Queue(
			`INSERT INTO workflow_steps
			    (id, run_id, step_key, step_order, gate_level, status, output_ref, version,
			     generated_at, reviewed_at, created_at)
			 VALUES ($1,$2,$3,$4,'chapter_gate',$5,$6,$7,
			         CASE WHEN $5='pending' THEN NULL ELSE NOW() END,
			         CASE WHEN $5 IN ('approved','rejected') THEN NOW() ELSE NULL END,
			         NOW())
			 ON CONFLICT (run_id, step_key) DO UPDATE SET
			   step_order=EXCLUDED.step_order,
			   gate_level=EXCLUDED.gate_level,
			   output_ref=EXCLUDED.output_ref`,
			stepID, runID, stepKey, chapter.chapterNum+1, stepStatus, chapter.id, max(chapter.version, 1))
		if chapter.snapshotRef != nil {
			continue
		}
		contextPayload, err := json.Marshal(map[string]interface{}{
			"project_id": projectID, "chapter_id": chapter.id, "chapter_num": chapter.chapterNum,
		})
		if err != nil {
			return fmt.Errorf("encode chapter %d workflow context: %w", chapter.chapterNum, err)
		}
		outputPayload, err := json.Marshal(map[string]interface{}{
			"id": chapter.id, "chapter_num": chapter.chapterNum,
			"title": chapter.title, "content": chapter.content, "word_count": chapter.wordCount,
			"status": chapter.status, "version": chapter.version,
			"originality_score": chapter.originalityScore,
		})
		if err != nil {
			return fmt.Errorf("encode chapter %d workflow output: %w", chapter.chapterNum, err)
		}
		if len(outputPayload) > 20<<20 {
			return fmt.Errorf("chapter %d is too large for a workflow snapshot", chapter.chapterNum)
		}
		snapshotID := uuid.New().String()
		batch.Queue(
			`INSERT INTO workflow_snapshots
			    (id, run_id, step_key, params, context_payload, output_payload, quality_payload, created_at)
			 VALUES ($1,$2,$3,$4,$5,$6,$7,NOW())`,
			snapshotID, runID, stepKey, json.RawMessage(`{}`), contextPayload, outputPayload, chapter.qualityReport)
		batch.Queue(
			`UPDATE workflow_steps SET snapshot_ref=$1 WHERE run_id=$2 AND step_key=$3`,
			snapshotID, runID, stepKey)
	}
	tx, err := e.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin existing chapter workflow sync: %w", err)
	}
	defer tx.Rollback(ctx)
	results := tx.SendBatch(ctx, batch)
	for i := 0; i < batch.Len(); i++ {
		if _, err := results.Exec(); err != nil {
			_ = results.Close()
			return fmt.Errorf("sync existing chapter workflow item %d: %w", i+1, err)
		}
	}
	if err := results.Close(); err != nil {
		return fmt.Errorf("close existing chapter workflow batch: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit existing chapter workflow sync: %w", err)
	}
	return nil
}

func chapterWorkflowStatus(chapterStatus, content string) string {
	if strings.TrimSpace(content) == "" {
		return "pending"
	}
	switch chapterStatus {
	case "pending_review", "approved", "rejected", "needs_recheck":
		return chapterStatus
	default:
		return "generated"
	}
}

func (e *Engine) CompleteRun(ctx context.Context, runID, status string) error {
	switch status {
	case "completed", "failed", "cancelled":
	default:
		return ErrInvalidTransition
	}
	result, err := e.db.Exec(ctx,
		`UPDATE workflow_runs SET status = $1, updated_at = NOW()
		 WHERE id = $2 AND status = 'running'`,
		status, runID)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return ErrInvalidTransition
	}
	return nil
}

// CompleteProjectRunIfGenerationComplete closes the active run only when the
// project has every planned chapter, meets its word target, and every tracked
// workflow step is approved. It is idempotent and leaves partial projects
// untouched.
func (e *Engine) CompleteProjectRunIfGenerationComplete(
	ctx context.Context,
	projectID string,
) (bool, error) {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return false, nil
	}
	tx, err := e.db.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin workflow completion reconciliation: %w", err)
	}
	defer tx.Rollback(ctx)

	var runID string
	if err := tx.QueryRow(ctx,
		`SELECT id FROM workflow_runs
		 WHERE project_id=$1 AND status='running'
		 ORDER BY created_at DESC LIMIT 1 FOR UPDATE`, projectID,
	).Scan(&runID); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("lock active workflow run: %w", err)
	}

	var targetWords, plannedFirst, plannedLast, completedLast, completedChapters, completedWords int
	var planMode string
	if err := tx.QueryRow(ctx,
		`SELECT COALESCE(project.target_words,0),
		        COALESCE((SELECT plan_mode FROM book_blueprints WHERE project_id=project.id),''),
		        COALESCE((SELECT MIN(volume.chapter_start) FROM volumes volume WHERE volume.project_id=project.id),1),
		        COALESCE((SELECT MAX(volume.chapter_end) FROM volumes volume WHERE volume.project_id=project.id),0),
		        COALESCE((SELECT MAX(chapter.chapter_num) FROM chapters chapter
		                  WHERE chapter.project_id=project.id AND chapter.status='approved'
		                    AND chapter.post_process_status='completed'),0),
		        COALESCE((SELECT COUNT(*) FROM chapters chapter
		                  WHERE chapter.project_id=project.id AND chapter.status='approved'
		                    AND chapter.post_process_status='completed'),0),
		        COALESCE((SELECT SUM(chapter.word_count) FROM chapters chapter
		                  WHERE chapter.project_id=project.id AND chapter.status='approved'
		                    AND chapter.post_process_status='completed'),0)
		 FROM projects project WHERE project.id=$1`, projectID,
	).Scan(&targetWords, &planMode, &plannedFirst, &plannedLast, &completedLast, &completedChapters, &completedWords); err != nil {
		return false, fmt.Errorf("load project workflow completion state: %w", err)
	}
	requiredCount := plannedLast
	if planMode == models.PlanSerialFinal {
		requiredCount = plannedLast - plannedFirst + 1
	}
	if planMode == models.PlanSerial || plannedLast <= 0 || completedLast < plannedLast || completedChapters < requiredCount ||
		(planMode != models.PlanSerialFinal && targetWords > 0 && completedWords < targetWords) {
		return false, nil
	}

	var stepCount, unapprovedSteps int
	if err := tx.QueryRow(ctx,
		`SELECT COUNT(*), COALESCE(SUM(CASE WHEN status<>'approved' THEN 1 ELSE 0 END),0)
		 FROM workflow_steps WHERE run_id=$1`, runID,
	).Scan(&stepCount, &unapprovedSteps); err != nil {
		return false, fmt.Errorf("load workflow step completion state: %w", err)
	}
	if stepCount < completedChapters || unapprovedSteps > 0 {
		return false, nil
	}

	result, err := tx.Exec(ctx,
		`UPDATE workflow_runs
		 SET status='completed', current_step='completed', updated_at=NOW()
		 WHERE id=$1 AND status='running'`, runID)
	if err != nil {
		return false, fmt.Errorf("complete workflow run: %w", err)
	}
	if result.RowsAffected() == 0 {
		return false, nil
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit workflow completion reconciliation: %w", err)
	}
	return true, nil
}

func (e *Engine) SetStrictReview(ctx context.Context, runID string, strict bool) error {
	result, err := e.db.Exec(ctx,
		`UPDATE workflow_runs SET strict_review = $2, updated_at = NOW() WHERE id = $1 AND status = 'running'`,
		runID, strict)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return fmt.Errorf("active workflow run not found")
	}
	return nil
}

// SnapshotPayload is returned by GetSnapshot.
type SnapshotPayload struct {
	StepKey        string          `json:"step_key"`
	Params         json.RawMessage `json:"params"`
	ContextPayload json.RawMessage `json:"context_payload"`
	OutputPayload  json.RawMessage `json:"output_payload"`
	QualityPayload json.RawMessage `json:"quality_payload"`
}

// GetSnapshot retrieves the most-recent snapshot for a given run + step key.
func (e *Engine) GetSnapshot(ctx context.Context, runID, stepKey string) (*SnapshotPayload, error) {
	var s SnapshotPayload
	err := e.db.QueryRow(ctx,
		`SELECT step_key, params, context_payload, output_payload, quality_payload
		 FROM workflow_snapshots WHERE run_id = $1 AND step_key = $2
		 ORDER BY created_at DESC LIMIT 1`,
		runID, stepKey).Scan(
		&s.StepKey,
		rawJSONScanner{dst: &s.Params},
		rawJSONScanner{dst: &s.ContextPayload},
		rawJSONScanner{dst: &s.OutputPayload},
		rawJSONScanner{dst: &s.QualityPayload},
	)
	if errors.Is(err, database.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get snapshot: %w", err)
	}
	return &s, nil
}
