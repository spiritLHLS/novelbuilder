package services

// reference_deep_analysis_service.go — chunked, background analysis of large
// reference novels.  Dispatched as a TaskQueueItem (type "reference_analysis")
// so progress is persisted in the DB and survives restarts.
//
// Flow
// ────
//  1. Handler calls StartDeepAnalysis → inserts reference_analysis_jobs row + task_queue row.
//  2. TaskQueueService worker picks it up and calls the registered handler here.
//  3. For each text chunk the handler calls the Python sidecar /deep-analyze/chunk
//     with exponential back-off.  Progress is written after every chunk.
//  4. After all chunks are done the handler calls /deep-analyze/merge and writes
//     the aggregated result back to reference_analysis_jobs.
//  5. Handler optionally imports extracted entities into world_bibles / characters /
//     outlines tables when ImportResult is called.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"go.uber.org/zap"
)

// ── Deep Analysis Service ─────────────────────────────────────────────────────

type ReferenceDeepAnalysisService struct {
	db         *database.DB
	sidecarURL string
	references *ReferenceService
	characters *CharacterService
	outlines   *OutlineService
	worldBible *WorldBibleService
	taskQueue  *TaskQueueService
	agentRoute *AgentRoutingService
	logger     *zap.Logger

	// HTTP client reused for all sidecar calls. Each request has a bounded
	// timeout; the task itself may run for days across many chunks.
	httpClient *http.Client
}

func NewReferenceDeepAnalysisService(
	db *database.DB,
	sidecarURL string,
	references *ReferenceService,
	characters *CharacterService,
	outlines *OutlineService,
	worldBible *WorldBibleService,
	taskQueue *TaskQueueService,
	agentRoute *AgentRoutingService,
	logger *zap.Logger,
) *ReferenceDeepAnalysisService {
	s := &ReferenceDeepAnalysisService{
		db:         db,
		sidecarURL: sidecarURL,
		references: references,
		characters: characters,
		outlines:   outlines,
		worldBible: worldBible,
		taskQueue:  taskQueue,
		agentRoute: agentRoute,
		logger:     logger,
		httpClient: &http.Client{Timeout: 15 * time.Minute},
	}
	taskQueue.RegisterHandler(taskTypeRefAnalysis, s.runAnalysisTask)
	return s
}

// ── Public API ────────────────────────────────────────────────────────────────

// GetJob returns the current state of an analysis job.
func (s *ReferenceDeepAnalysisService) GetJob(ctx context.Context, jobID string) (*AnalysisJob, error) {
	var job AnalysisJob
	err := s.db.QueryRow(ctx,
		`SELECT job.id, job.ref_id, job.project_id, COALESCE(job.task_id::text, ''), job.status, job.total_chunks, job.done_chunks,
		        COALESCE(job.error_message,''),
		        COALESCE(job.extracted_characters, '[]'::jsonb),
		        COALESCE(job.extracted_world, '{}'::jsonb),
		        COALESCE(job.extracted_outline, '[]'::jsonb),
		        COALESCE(job.extracted_glossary, '[]'::jsonb),
		        COALESCE(job.extracted_foreshadowings, '[]'::jsonb),
		        COALESCE(job.import_status, 'pending'), COALESCE(job.import_error, ''), job.imported_at,
		        job.created_at, job.updated_at
		 FROM reference_analysis_jobs job WHERE job.id = $1`, jobID).Scan(
		&job.ID, &job.RefID, &job.ProjectID, &job.TaskID, &job.Status,
		&job.TotalChunks, &job.DoneChunks, &job.ErrorMessage,
		rawJSONScanner{dst: &job.ExtractedCharacters},
		rawJSONScanner{dst: &job.ExtractedWorld},
		rawJSONScanner{dst: &job.ExtractedOutline},
		rawJSONScanner{dst: &job.ExtractedGlossary},
		rawJSONScanner{dst: &job.ExtractedForeshadowings},
		&job.ImportStatus, &job.ImportError, &job.ImportedAt,
		&job.CreatedAt, &job.UpdatedAt)
	if err != nil {
		return nil, fmt.Errorf("get analysis job: %w", err)
	}
	return &job, nil
}

// GetJobByRef returns the latest analysis job for a reference material (may be nil).
func (s *ReferenceDeepAnalysisService) GetJobByRef(ctx context.Context, refID string) (*AnalysisJob, error) {
	var job AnalysisJob
	err := s.db.QueryRow(ctx,
		`SELECT job.id, job.ref_id, job.project_id, COALESCE(job.task_id::text, ''), job.status, job.total_chunks, job.done_chunks,
		        COALESCE(job.error_message,''),
		        COALESCE(job.extracted_characters, '[]'::jsonb),
		        COALESCE(job.extracted_world, '{}'::jsonb),
		        COALESCE(job.extracted_outline, '[]'::jsonb),
		        COALESCE(job.extracted_glossary, '[]'::jsonb),
		        COALESCE(job.extracted_foreshadowings, '[]'::jsonb),
		        COALESCE(job.import_status, 'pending'), COALESCE(job.import_error, ''), job.imported_at,
		        job.created_at, job.updated_at
		 FROM reference_analysis_jobs job
		 JOIN reference_materials reference
		   ON reference.id=job.ref_id AND reference.analysis_job_id=job.id
		 WHERE job.ref_id = $1
		 ORDER BY job.created_at DESC LIMIT 1`, refID).Scan(
		&job.ID, &job.RefID, &job.ProjectID, &job.TaskID, &job.Status,
		&job.TotalChunks, &job.DoneChunks, &job.ErrorMessage,
		rawJSONScanner{dst: &job.ExtractedCharacters},
		rawJSONScanner{dst: &job.ExtractedWorld},
		rawJSONScanner{dst: &job.ExtractedOutline},
		rawJSONScanner{dst: &job.ExtractedGlossary},
		rawJSONScanner{dst: &job.ExtractedForeshadowings},
		&job.ImportStatus, &job.ImportError, &job.ImportedAt,
		&job.CreatedAt, &job.UpdatedAt)
	if err == database.ErrNoRows {
		return nil, nil // no job yet is not an error
	}
	if err != nil {
		return nil, fmt.Errorf("get analysis job for reference: %w", err)
	}
	return &job, nil
}

// CancelJob cancels a pending or running job.
func (s *ReferenceDeepAnalysisService) CancelJob(ctx context.Context, jobID string) error {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return fmt.Errorf("analysis job id is required")
	}

	// Keep the durable state transition atomic. The queue task is deliberately
	// interrupted after commit: holding a task row lock while calling the queue
	// control path would invert the project/reference -> task order used by
	// analysis workers and can deadlock under cancellation pressure.
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin analysis cancellation: %w", err)
	}
	defer tx.Rollback(ctx)

	var projectID string
	if err := tx.QueryRow(ctx,
		`SELECT COALESCE(project_id::text, '') FROM reference_analysis_jobs WHERE id=$1`, jobID,
	).Scan(&projectID); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return fmt.Errorf("job %s not found", jobID)
		}
		return fmt.Errorf("load analysis job project for cancellation: %w", err)
	}
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return err
	}

	var taskID, status, refID, referenceStatus string
	if err := tx.QueryRow(ctx,
		`SELECT COALESCE(task_id::text, ''), status, ref_id::text
		 FROM reference_analysis_jobs
		 WHERE id=$1 AND project_id=$2 FOR UPDATE`, jobID, projectID,
	).Scan(&taskID, &status, &refID); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return fmt.Errorf("job %s not found", jobID)
		}
		return fmt.Errorf("lock analysis job for cancellation: %w", err)
	}
	if err := tx.QueryRow(ctx,
		`SELECT status FROM reference_materials
		 WHERE id=$1 AND project_id=$2 AND analysis_job_id=$3 FOR UPDATE`,
		refID, projectID, jobID,
	).Scan(&referenceStatus); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return fmt.Errorf("analysis job reference ownership changed")
		}
		return fmt.Errorf("lock reference analysis state for cancellation: %w", err)
	}

	switch status {
	case "pending", "running", "paused":
		if _, err := tx.Exec(ctx,
			`UPDATE reference_analysis_jobs SET status='cancelled', updated_at=NOW()
			 WHERE id=$1 AND project_id=$2 AND status IN ('pending','running','paused')`,
			jobID, projectID); err != nil {
			return fmt.Errorf("cancel reference analysis job: %w", err)
		}
	case "cancelled":
		// Idempotent cancellation still repairs a reference row left in an
		// analyzing/paused state by an interrupted older implementation.
	default:
		return fmt.Errorf("job %s is %s and cannot be cancelled", jobID, status)
	}
	if referenceStatus == "analyzing" || referenceStatus == "paused" {
		if _, err := tx.Exec(ctx,
			`UPDATE reference_materials SET status='failed'
			 WHERE id=$1 AND project_id=$2 AND analysis_job_id=$3
			   AND status IN ('analyzing','paused')`, refID, projectID, jobID); err != nil {
			return fmt.Errorf("mark cancelled reference analysis failed: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit analysis cancellation: %w", err)
	}

	if taskID != "" && s.taskQueue != nil {
		queueCtx, cancel := backgroundWriteContextFrom(ctx)
		defer cancel()
		if err := s.taskQueue.Cancel(queueCtx, taskID); err != nil && s.logger != nil {
			s.logger.Warn("analysis job cancelled but queue task was already terminal",
				zap.String("job_id", jobID), zap.String("task_id", taskID), zap.Error(err))
		}
	}
	return nil
}

// ResetAnalysis cancels any running/pending job for the reference, then deletes all
// analysis job records so the next StartDeepAnalysis begins completely from scratch.
func (s *ReferenceDeepAnalysisService) ResetAnalysis(ctx context.Context, refID string) error {
	resetToken := uuid.New().String()
	claimTx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin analysis reset claim: %w", err)
	}
	defer claimTx.Rollback(ctx)
	var projectID string
	if err := claimTx.QueryRow(ctx,
		`SELECT COALESCE(project_id::text, '') FROM reference_materials WHERE id=$1`, refID,
	).Scan(&projectID); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return database.ErrNoRows
		}
		return fmt.Errorf("load reference project for analysis reset: %w", err)
	}
	if projectID == "" {
		return database.ErrNoRows
	}
	if err := lockProjectForTaskEnqueue(ctx, claimTx, projectID); err != nil {
		return err
	}
	if err := ensureProjectReferenceCanonMutationIdleTx(ctx, claimTx, projectID, ""); err != nil {
		return err
	}
	var claimed int
	claimErr := claimTx.QueryRow(ctx,
		`UPDATE reference_materials
		 SET analysis_reset_token=$2, analysis_reset_started_at=NOW()
		 WHERE id=$1 AND project_id=$5 AND status NOT IN ('deleting','importing','import_failed')
		   AND content_cleanup_token IS NULL
		   AND (
		     analysis_reset_token IS NULL
		     OR analysis_reset_started_at IS NULL
		     OR analysis_reset_started_at < $3
		   )
		   AND NOT EXISTS (
		     SELECT 1 FROM reference_analysis_jobs job
			   WHERE job.ref_id=reference_materials.id
			     AND (
			       job.import_status='failed'
			       OR (job.import_status='processing' AND job.updated_at >= $4)
			     )
		   )
		 RETURNING 1`, refID, resetToken,
		time.Now().UTC().Add(-analysisResetLease), time.Now().UTC().Add(-analysisImportLease),
		projectID,
	).Scan(&claimed)
	if errors.Is(claimErr, database.ErrNoRows) {
		var status string
		if loadErr := claimTx.QueryRow(ctx,
			`SELECT status FROM reference_materials WHERE id=$1`, refID,
		).Scan(&status); errors.Is(loadErr, database.ErrNoRows) {
			return database.ErrNoRows
		} else if loadErr != nil {
			return fmt.Errorf("load reference reset state: %w", loadErr)
		}
		if status == "deleting" || status == "importing" || status == "import_failed" {
			return ErrReferenceBusy
		}
		return ErrReferenceAnalysisBusy
	}
	if claimErr != nil {
		return fmt.Errorf("claim analysis reset: %w", claimErr)
	}
	if err := claimTx.Commit(ctx); err != nil {
		return fmt.Errorf("commit analysis reset claim: %w", err)
	}
	defer s.releaseAnalysisResetClaim(refID, resetToken)

	rows, err := s.db.Query(ctx,
		`SELECT COALESCE(task_id::text, '') FROM reference_analysis_jobs
		 WHERE ref_id=$1 AND status IN ('pending','running','paused')`, refID)
	if err != nil {
		return fmt.Errorf("load analysis tasks for reset: %w", err)
	}
	var taskIDs []string
	for rows.Next() {
		var taskID string
		if err := rows.Scan(&taskID); err != nil {
			rows.Close()
			return fmt.Errorf("scan analysis task for reset: %w", err)
		}
		if taskID != "" {
			taskIDs = append(taskIDs, taskID)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate analysis tasks for reset: %w", err)
	}
	rows.Close()

	if err := s.taskQueue.CancelManyForCleanup(ctx, taskIDs); err != nil {
		return fmt.Errorf("cancel analysis tasks for reset: %w", err)
	}
	if len(taskIDs) > 0 {
		waitCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		if err := s.taskQueue.WaitTasksStopped(waitCtx, taskIDs); err != nil {
			return fmt.Errorf("wait for analysis tasks before reset: %w", err)
		}
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin analysis reset: %w", err)
	}
	defer tx.Rollback(ctx)
	cleared, err := tx.Exec(ctx,
		`UPDATE reference_materials
		 SET analysis_job_id=NULL, analysis_reset_token=NULL, analysis_reset_started_at=NULL
		 WHERE id=$1 AND project_id=$2 AND status NOT IN ('deleting','importing','import_failed') AND analysis_reset_token=$3`,
		refID, projectID, resetToken)
	if err != nil {
		return fmt.Errorf("clear reference analysis pointer: %w", err)
	}
	if cleared.RowsAffected() != 1 {
		return fmt.Errorf("analysis reset claim was lost")
	}
	if _, err := tx.Exec(ctx, `DELETE FROM reference_analysis_jobs WHERE ref_id=$1`, refID); err != nil {
		return fmt.Errorf("reset analysis jobs: %w", err)
	}
	return tx.Commit(ctx)
}

func (s *ReferenceDeepAnalysisService) releaseAnalysisResetClaim(refID, resetToken string) {
	writeCtx, cancel := backgroundWriteContext()
	defer cancel()
	if _, err := s.db.Exec(writeCtx,
		`UPDATE reference_materials
		 SET analysis_reset_token=NULL, analysis_reset_started_at=NULL
		 WHERE id=$1 AND analysis_reset_token=$2`, refID, resetToken,
	); err != nil && s.logger != nil {
		s.logger.Warn("release reference analysis reset claim",
			zap.String("ref_id", refID), zap.Error(err))
	}
}

// ImportResult writes the extracted entities from a completed job into the project's
// world_bibles / characters / outlines tables.  Only call after job is 'completed'.
func (s *ReferenceDeepAnalysisService) ImportResult(ctx context.Context, jobID, projectID string) (returnErr error) {
	job, err := s.GetJob(ctx, jobID)
	if err != nil {
		return err
	}
	if job.Status != "completed" {
		return fmt.Errorf("job %s is not completed (status: %s)", jobID, job.Status)
	}
	if job.ProjectID != projectID {
		return fmt.Errorf("analysis job does not belong to project")
	}
	if job.ImportStatus == "completed" {
		return nil
	}
	prepared, err := prepareReferenceAnalysisImport(job)
	if err != nil {
		return err
	}
	importToken := uuid.New().String()
	claimTx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin reference analysis import claim: %w", err)
	}
	defer claimTx.Rollback(ctx)
	if err := lockProjectForReferenceAnalysisImport(ctx, claimTx, projectID, jobID); err != nil {
		return err
	}
	// Read the creation policy only after the project row is locked. The import
	// must publish against the same project mode that its ownership claim fences;
	// reading it before the claim could mix a concurrent mode update with the
	// wrong reference/world/character promotion policy.
	var creationMode string
	if err := claimTx.QueryRow(ctx,
		`SELECT COALESCE(creation_mode, 'prompt_only') FROM projects WHERE id=$1`, projectID,
	).Scan(&creationMode); err != nil {
		return fmt.Errorf("load project creation mode for reference import: %w", err)
	}
	usesReferenceCanon := creationModeUsesReferenceStoryCanon(creationMode)
	importsReferenceCharacters := creationModeImportsReferenceCharacters(creationMode)
	var currentJobID, referenceStatus string
	var resetToken, contentCleanupToken *string
	if err := claimTx.QueryRow(ctx,
		`SELECT COALESCE(analysis_job_id::text, ''), status, analysis_reset_token, content_cleanup_token
		 FROM reference_materials WHERE id=$1 AND project_id=$2 FOR UPDATE`, job.RefID, projectID,
	).Scan(&currentJobID, &referenceStatus, &resetToken, &contentCleanupToken); err != nil {
		return fmt.Errorf("lock reference analysis import: %w", err)
	}
	if referenceStatus == "deleting" || resetToken != nil || contentCleanupToken != nil || currentJobID != jobID {
		return ErrReferenceAnalysisBusy
	}
	if err := validateReferenceAnalysisSourceTx(ctx, claimTx, projectID, job.RefID); err != nil {
		return err
	}
	claimed, err := claimTx.Exec(ctx,
		`UPDATE reference_analysis_jobs
		 SET import_status='processing', import_token=$3, import_error='', updated_at=NOW()
		 WHERE id=$1 AND project_id=$2 AND status='completed'
		   AND (
		     import_status IN ('pending','failed')
		     OR (import_status='processing' AND updated_at < $4)
		   )`,
		jobID, projectID, importToken, time.Now().UTC().Add(-analysisImportLease))
	if err != nil {
		return fmt.Errorf("claim reference analysis import: %w", err)
	}
	if claimed.RowsAffected() == 0 {
		return fmt.Errorf("%w: analysis result import is already in progress", ErrReferenceAnalysisBusy)
	}
	if err := claimTx.Commit(ctx); err != nil {
		return fmt.Errorf("commit reference analysis import claim: %w", err)
	}
	owner := &referenceAnalysisImportOwner{
		JobID: jobID, ProjectID: projectID, RefID: job.RefID, Token: importToken,
	}
	// The import is deliberately split into short database batches to avoid a
	// long transaction. Keep its lease alive separately so a large reference
	// cannot be imported concurrently after the stale-lease window elapses.
	importCtx, stopImportHeartbeat := s.startImportLeaseHeartbeat(ctx, jobID, importToken)
	defer stopImportHeartbeat()
	ctx = importCtx
	defer func() {
		if returnErr == nil {
			return
		}
		message := referenceAnalysisFailureMessage(returnErr.Error())
		writeCtx, cancel := backgroundWriteContext()
		_, stateErr := s.db.Exec(writeCtx,
			`UPDATE reference_analysis_jobs
			 SET import_status='failed', import_error=$1, updated_at=NOW()
			 WHERE id=$2 AND import_status='processing' AND import_token=$3`, message, jobID, importToken)
		cancel()
		if stateErr != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("mark reference analysis import failed: %w", stateErr))
		}
	}()
	if err := s.references.invalidateProjectReviewEvidenceInBatches(ctx, projectID, owner); err != nil {
		return fmt.Errorf("invalidate reviews before reference import: %w", err)
	}

	outlineNodes := prepared.outlineNodes
	firstAppearanceByName := prepared.firstAppearances
	chars := prepared.characters

	if err := s.replaceReferenceAnalysisCharactersForImport(
		ctx, owner, projectID, job.RefID, importsReferenceCharacters, chars, firstAppearanceByName,
	); err != nil {
		return err
	}

	if importsReferenceCharacters && len(chars) > 0 {
		charRows, listErr := s.characters.List(ctx, projectID)
		if listErr != nil {
			return fmt.Errorf("list characters after reference import: %w", listErr)
		}
		nameToID := make(map[string]string, len(charRows))
		for _, ch := range charRows {
			if referenceCharacterSourceID(ch.Profile) == job.RefID {
				nameToID[referenceImportNameKey(ch.Name)] = ch.ID
			}
		}

		relationSeeds := map[string]referenceAnalysisInteractionImport{}
		for _, ch := range chars {
			sourceName, _ := ch["name"].(string)
			sourceName = strings.TrimSpace(sourceName)
			sourceID := nameToID[referenceImportNameKey(sourceName)]
			if sourceID == "" {
				continue
			}
			rels, _ := ch["relationships"].([]interface{})
			for _, relItem := range rels {
				relMap, ok := relItem.(map[string]interface{})
				if !ok {
					continue
				}
				targetName := strings.TrimSpace(fmt.Sprint(relMap["name"]))
				relText := strings.TrimSpace(fmt.Sprint(relMap["description"]))
				targetID := nameToID[referenceImportNameKey(targetName)]
				if targetID == "" || targetID == sourceID {
					continue
				}
				charA, charB := sourceID, targetID
				if charA > charB {
					charA, charB = charB, charA
				}
				key := charA + ":" + charB
				firstChapter := 1
				if sourceFirst, ok := firstAppearanceByName[referenceImportNameKey(sourceName)]; ok && sourceFirst > 0 {
					firstChapter = sourceFirst
				}
				if targetFirst, ok := firstAppearanceByName[referenceImportNameKey(targetName)]; ok && targetFirst > 0 && targetFirst < firstChapter {
					firstChapter = targetFirst
				}
				seed := relationSeeds[key]
				if seed.CharA == "" {
					seed = referenceAnalysisInteractionImport{
						CharA: charA, CharB: charB, Relationship: relText, FirstChapter: firstChapter,
					}
				} else {
					if relText != "" && !strings.Contains(seed.Relationship, relText) {
						if seed.Relationship == "" {
							seed.Relationship = relText
						} else {
							seed.Relationship = seed.Relationship + " / " + relText
						}
					}
					if seed.FirstChapter <= 0 || firstChapter < seed.FirstChapter {
						seed.FirstChapter = firstChapter
					}
				}
				relationSeeds[key] = seed
			}
		}

		if len(relationSeeds) > 0 {
			interactions := make([]referenceAnalysisInteractionImport, 0, len(relationSeeds))
			for _, seed := range relationSeeds {
				interactions = append(interactions, seed)
			}
			if err := s.replaceReferenceAnalysisInteractionsForImport(ctx, owner, projectID, interactions); err != nil {
				return err
			}
		}
	}

	if usesReferenceCanon && len(job.ExtractedWorld) > 2 {
		worldData := prepared.world
		setting, _ := worldData["setting"].(string)
		timePeriod, _ := worldData["time_period"].(string)
		socialStructure, _ := worldData["social_structure"].(string)
		coreConflict, _ := worldData["core_conflict"].(string)
		locStrs := referenceImportStringSlice(worldData["locations"])
		sysStrs := referenceImportStringSlice(worldData["systems"])
		factionStrs := referenceImportStringSlice(worldData["factions"])
		forbiddenAnchors := referenceImportStringSlice(worldData["forbidden_anchors"])

		mappedWorld := map[string]interface{}{
			"world_view":       setting,
			"era_background":   timePeriod,
			"geography":        strings.Join(locStrs, "、"),
			"social_structure": socialStructure,
			"power_system":     strings.Join(sysStrs, "、"),
			"core_conflict":    coreConflict,
			"factions":         factionStrs,
			"source_ref_id":    job.RefID,
			"imported_from":    "reference_analysis",
		}
		worldJSON, err := json.Marshal(mappedWorld)
		if err != nil {
			return fmt.Errorf("encode imported reference world: %w", err)
		}
		if err := s.mergeExtractedWorldForImport(ctx, owner, projectID, job.RefID, worldJSON); err != nil {
			return err
		}

		immutableRules, mutableRules, err := parseReferenceImportConstitutions(worldData["constitutions"])
		if err != nil {
			return err
		}
		forbiddenJSON, err := json.Marshal(forbiddenAnchors)
		if err != nil {
			return fmt.Errorf("encode imported forbidden anchors: %w", err)
		}
		var constitution *referenceConstitutionSnapshot
		if len(immutableRules) > 2 || len(mutableRules) > 2 || len(forbiddenAnchors) > 0 {
			constitution = &referenceConstitutionSnapshot{
				ImmutableRules: immutableRules, MutableRules: mutableRules, ForbiddenAnchors: forbiddenJSON,
			}
		}
		if err := s.replaceReferenceConstitutionForImport(ctx, owner, projectID, job.RefID, constitution); err != nil {
			return fmt.Errorf("import world constitution: %w", err)
		}
	} else if err := s.cleanupReferenceDerivedWorldForImport(ctx, owner, projectID, job.RefID); err != nil {
		return err
	}

	if err := s.replaceReferenceAnalysisOutlinesForImport(ctx, owner, projectID, job.RefID, outlineNodes); err != nil {
		return err
	}

	if usesReferenceCanon {
		if err := s.replaceReferenceGlossaryForImport(ctx, owner, projectID, job.RefID, prepared.glossary); err != nil {
			return err
		}
	}

	// Reference hooks describe the source book's event chain. They remain in
	// reference_analysis_jobs.extracted_foreshadowings as evidence and must not
	// become actionable hooks in the new book. Remove rows written by older
	// versions while preserving every manual, blueprint, and accepted auto hook.
	if err := s.withReferenceAnalysisImportMutation(ctx, projectID, owner, "clear legacy reference foreshadowings", func(tx *database.Tx) error {
		if _, err := tx.Exec(ctx,
			`DELETE FROM foreshadowings WHERE project_id=$1 AND origin='reference_analysis'`, projectID,
		); err != nil {
			return fmt.Errorf("remove legacy reference foreshadowings: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin reference import completion: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return err
	}
	if err := ensureProjectReferenceCanonMutationIdleTx(ctx, tx, projectID, jobID); err != nil {
		return err
	}
	if err := owner.verify(ctx, tx); err != nil {
		return err
	}
	refUpdated, err := tx.Exec(ctx,
		`UPDATE reference_materials SET status = 'completed'
		 WHERE id = $1 AND project_id = $2 AND status NOT IN ('deleting','importing','import_failed')
		   AND analysis_job_id=$3 AND analysis_reset_token IS NULL AND content_cleanup_token IS NULL`, job.RefID, projectID, jobID)
	if err != nil {
		return fmt.Errorf("mark imported reference completed: %w", err)
	}
	if refUpdated.RowsAffected() == 0 {
		return fmt.Errorf("reference does not belong to project")
	}
	jobUpdated, err := tx.Exec(ctx,
		`UPDATE reference_analysis_jobs
		 SET import_status='completed', import_token=NULL, import_error='', imported_at=NOW(), updated_at=NOW()
		 WHERE id=$1 AND project_id=$2 AND import_status='processing' AND import_token=$3`, jobID, projectID, importToken)
	if err != nil {
		return fmt.Errorf("complete reference analysis import: %w", err)
	}
	if jobUpdated.RowsAffected() == 0 {
		return fmt.Errorf("analysis import state changed before completion")
	}
	if _, err := queueProjectRAGRebuildAfterMutation(ctx, tx, projectID); err != nil {
		return fmt.Errorf("queue RAG rebuild after reference analysis import: %w", err)
	}
	if _, err := queueProjectGraphSyncLocked(ctx, tx, projectID); err != nil {
		return fmt.Errorf("queue graph sync after reference analysis import: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit reference import completion: %w", err)
	}

	return nil
}

func (s *ReferenceDeepAnalysisService) startImportLeaseHeartbeat(
	parent context.Context,
	jobID, importToken string,
) (context.Context, func()) {
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(analysisImportHeartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				writeCtx, writeCancel := context.WithTimeout(context.Background(), 10*time.Second)
				owned, err := s.renewImportLease(writeCtx, jobID, importToken)
				writeCancel()
				if err != nil || !owned {
					if s.logger != nil {
						s.logger.Warn("reference analysis import lease lost",
							zap.String("job_id", jobID), zap.Error(err))
					}
					cancel()
					return
				}
			}
		}
	}()
	return ctx, func() {
		cancel()
		<-done
	}
}

func (s *ReferenceDeepAnalysisService) renewImportLease(
	ctx context.Context,
	jobID, importToken string,
) (bool, error) {
	tag, err := s.db.Exec(ctx,
		`UPDATE reference_analysis_jobs
		 SET updated_at=NOW()
		 WHERE id=$1 AND import_status='processing' AND import_token=$2`,
		jobID, importToken)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// ── TaskQueue handler (runs as goroutine) ─────────────────────────────────────
