package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
	"go.uber.org/zap"
)

// ImportBundle preserves the original create-only behavior for API callers that
// do not request conflict handling explicitly.
func (s *ReferenceService) ImportBundle(ctx context.Context, projectID string, bundle *models.ReferenceExportBundle) ([]string, error) {
	return s.ImportBundleWithMode(ctx, projectID, bundle, "create")
}

func referenceImportKey(title, author string) string {
	return strings.ToLower(strings.TrimSpace(title)) + "\x00" + strings.ToLower(strings.TrimSpace(author))
}

// Keep each reference chapter insert below the shared cross-dialect bind limit:
// a row has nine parameters, so 55 rows consume 495 bind slots. This matters
// for the SQLite minimal profile as well as PostgreSQL deployments.
const referenceChapterImportBatchSize = bulkWriteParameterLimit / 9

// Bind parameters alone are not enough to bound a write transaction: an import
// can contain several near-limit chapter bodies. Keep each commit small enough
// for SQLite WAL writers and PostgreSQL lock holders while still batching work.
const referenceChapterImportBatchMaxBytes int64 = 5 << 20

// Imported deep-analysis fields can be much larger than ordinary reference
// metadata. Stage them before publication in bounded transactions, then keep
// the final publication transaction limited to ownership checks and state
// changes. A single item is capped below the batch budget so one JSON payload
// cannot recreate a project-sized write transaction by itself.
const (
	referenceAnalysisImportBatchMaxBytes int64 = 5 << 20
	referenceAnalysisImportMaxItemBytes  int64 = 4 << 20
	// Imported analysis rows use thirteen bind parameters. Keep one transaction
	// below the shared SQLite/PostgreSQL ceiling even when every JSON field is
	// tiny and the byte budget alone would otherwise select all references.
	referenceAnalysisImportBatchSize = bulkWriteParameterLimit / 13
)

// A bundle can contain thousands of chapters.  Its lease is refreshed after
// every committed chunk so an interrupted import can be safely replaced, while
// no request can mistake a partial reference for a completed source.
const referenceBundleImportLease = 20 * time.Minute

var ErrReferenceBundleImportLeaseLost = errors.New("reference bundle import lease was lost")

type referenceImportExisting struct {
	ID       string
	FilePath string
	Busy     bool
}

type referenceBundleImportItem struct {
	RefID            string
	Token            string
	ContentRevision  string
	Item             models.ReferenceExportItem
	Replacing        bool
	AnalysisJobID    *string
	RefreshTaskID    *string
	PreviousFilePath string
}

type referenceBundleImportPlan struct {
	Items         []referenceBundleImportItem
	FilesToRemove []string
}

func (plan referenceBundleImportPlan) replacesExisting() bool {
	for _, item := range plan.Items {
		if item.Replacing {
			return true
		}
	}
	return false
}

func queueReferenceChapterInserts(
	batch *database.Batch,
	refID string,
	chapters []models.ReferenceChapter,
	now time.Time,
) {
	for start := 0; start < len(chapters); {
		end := referenceChapterImportBatchEnd(chapters, start)
		args := make([]interface{}, 0, (end-start)*9)
		values := make([]string, 0, end-start)
		for _, chapter := range chapters[start:end] {
			base := len(args) + 1
			values = append(values, fmt.Sprintf(
				"($%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d)",
				base, base+1, base+2, base+3, base+4, base+5, base+6, base+7, base+8,
			))
			args = append(args,
				uuid.New().String(), refID, chapter.ChapterNo, chapter.ChapterID,
				chapter.Title, chapter.Content, len([]rune(chapter.Content)), false, now,
			)
		}
		batch.Queue(
			`INSERT INTO reference_book_chapters
			 (id, ref_id, chapter_no, chapter_id, title, content, word_count, is_deleted, created_at)
			 VALUES `+strings.Join(values, ","),
			args...,
		)
		start = end
	}
}

func referenceChapterImportBatchEnd(chapters []models.ReferenceChapter, start int) int {
	if start < 0 || start >= len(chapters) {
		return len(chapters)
	}

	end := start
	var payloadBytes int64
	for end < len(chapters) && end-start < referenceChapterImportBatchSize {
		chapter := chapters[end]
		// Include a small statement/parameter margin so this remains a useful
		// transaction-size guard rather than merely a content-size threshold.
		chapterBytes := int64(len(chapter.ChapterID)+len(chapter.Title)+len(chapter.Content)) + 512
		if end > start && payloadBytes+chapterBytes > referenceChapterImportBatchMaxBytes {
			break
		}
		payloadBytes += chapterBytes
		end++
	}
	if end == start {
		return start + 1
	}
	return end
}

// ImportBundleWithMode imports an exported bundle into a target project.
// mode=create always creates new reference records. mode=replace reuses an exact
// title+author match. Metadata is first moved into an importing state, chapter
// chunks are committed independently, and completion is published in one final
// short transaction. A partially written book is therefore never usable by
// generation, continuation, or RAG.
func (s *ReferenceService) ImportBundleWithMode(ctx context.Context, projectID string, bundle *models.ReferenceExportBundle, mode string) (importedIDs []string, returnErr error) {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" {
		mode = "create"
	}
	if mode != "create" && mode != "replace" {
		return nil, fmt.Errorf("%w: unsupported mode %q", ErrInvalidReferenceBundle, mode)
	}
	if err := validateReferenceImportBundle(bundle, mode); err != nil {
		return nil, err
	}

	plan, err := s.prepareReferenceBundleImport(ctx, projectID, bundle, mode)
	if err != nil {
		return nil, err
	}
	completed := false
	defer func() {
		if completed || len(plan.Items) == 0 {
			return
		}
		writeCtx, cancel := backgroundWriteContext()
		defer cancel()
		if err := s.failReferenceBundleImport(writeCtx, projectID, plan); err != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("mark incomplete reference import failed: %w", err))
		}
		// A replacement has already moved the old record into an unavailable
		// state. Keep its managed source file until a later successful replacement
		// deletes it, so a failed bundle cannot also destroy the only recoverable
		// user upload.
	}()
	importCtx, stopImportHeartbeat := s.startReferenceBundleImportLeaseHeartbeat(ctx, projectID, plan.Items)
	defer stopImportHeartbeat()
	ctx = importCtx
	if err := s.clearReplacedReferenceBundleContent(ctx, projectID, plan); err != nil {
		return nil, err
	}

	importedIDs = make([]string, 0, len(plan.Items))
	for _, item := range plan.Items {
		importedIDs = append(importedIDs, item.RefID)
		for start := 0; start < len(item.Item.Chapters); {
			end := referenceChapterImportBatchEnd(item.Item.Chapters, start)
			if err := s.writeReferenceImportChapterBatch(ctx, projectID, item.RefID, item.Token, item.Item.Chapters[start:end]); err != nil {
				return nil, fmt.Errorf("write reference %q chapter batch %d: %w", item.Item.Material.Title, start/referenceChapterImportBatchSize+1, err)
			}
			start = end
		}
	}
	if err := s.stageReferenceBundleAnalysisJobs(ctx, projectID, plan); err != nil {
		return nil, err
	}
	if len(plan.Items) > 0 {
		lease := referenceContentCleanupLease{
			ProjectID: projectID, ReferenceID: plan.Items[0].RefID,
			ExpectedStatus: "importing", ImportToken: plan.Items[0].Token,
		}
		// Replacements publish the compact review fence during preparation, at
		// the same moment the old source becomes unavailable. A create-only
		// bundle first changes project evidence at publication, so it advances
		// the fence here instead.
		if plan.replacesExisting() {
			if err := s.clearProjectReviewEvidenceInBatches(ctx, projectID, lease); err != nil {
				return nil, fmt.Errorf("clear review lifecycle before reference import publication: %w", err)
			}
		} else if err := s.invalidateProjectReviewEvidenceInBatches(ctx, projectID, lease); err != nil {
			return nil, fmt.Errorf("invalidate reviews before reference import publication: %w", err)
		}
	}

	if err := s.completeReferenceBundleImport(ctx, projectID, plan); err != nil {
		return nil, err
	}
	completed = true
	for _, filePath := range plan.FilesToRemove {
		if err := removeManagedUploadFile(filePath); err != nil && s.logger != nil {
			s.logger.Warn("failed to remove replaced reference upload", zap.String("path", filePath), zap.Error(err))
		}
	}
	return importedIDs, nil
}

// A replacement keeps the original reference identity, but old books can have
// thousands of chapters. The staged importing lease makes the old material
// invisible first; cleanup then commits bounded batches before the new content
// is inserted. This avoids a project-sized delete transaction and still leaves
// a failed import in an explicit, non-readable state.
func (s *ReferenceService) clearReplacedReferenceBundleContent(
	ctx context.Context,
	projectID string,
	plan referenceBundleImportPlan,
) error {
	for _, item := range plan.Items {
		if !item.Replacing {
			continue
		}
		lease := referenceContentCleanupLease{
			ProjectID:      projectID,
			ReferenceID:    item.RefID,
			ExpectedStatus: "importing",
			ImportToken:    item.Token,
		}
		if err := s.clearReferenceContentInBatches(ctx, lease); err != nil {
			return fmt.Errorf("clear replacement reference %q: %w", item.Item.Material.Title, err)
		}
	}
	return nil
}

func (s *ReferenceService) prepareReferenceBundleImport(
	ctx context.Context,
	projectID string,
	bundle *models.ReferenceExportBundle,
	mode string,
) (referenceBundleImportPlan, error) {
	// Scan legacy narrative samples before acquiring project and reference locks.
	staleNarrative := make([]bool, len(bundle.References))
	for i, item := range bundle.References {
		if err := ctx.Err(); err != nil {
			return referenceBundleImportPlan{}, err
		}
		staleNarrative[i] = referenceNarrativeLayerNeedsRefresh(item.Material.NarrativeLayer, item.Chapters)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return referenceBundleImportPlan{}, fmt.Errorf("begin reference bundle import preparation: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockProjectForTaskEnqueue(ctx, tx, projectID); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return referenceBundleImportPlan{}, fmt.Errorf("%w: %s", ErrReferenceProjectMissing, projectID)
		}
		return referenceBundleImportPlan{}, err
	}
	if err := ensureProjectReferenceCanonMutationIdleTx(ctx, tx, projectID, ""); err != nil {
		return referenceBundleImportPlan{}, err
	}

	existingByKey := make(map[string]referenceImportExisting)
	if mode == "replace" {
		rows, err := tx.Query(ctx,
			`SELECT rm.id, rm.title, COALESCE(rm.author, ''), COALESCE(rm.file_path, ''),
			        rm.status='deleting' OR
			        (rm.status='importing' AND (rm.import_started_at IS NULL OR rm.import_started_at >= $4)) OR
			        EXISTS(SELECT 1 FROM projects project WHERE project.continuation_ref_id=rm.id) OR
		        rm.content_cleanup_token IS NOT NULL OR
		        (rm.analysis_reset_token IS NOT NULL AND rm.analysis_reset_started_at >= $2) OR
			        EXISTS(
			          SELECT 1 FROM task_queue tq
			          WHERE tq.status IN ('pending','running','paused') AND (
			            tq.id=rm.fetch_task_id OR tq.id=rm.analysis_task_id OR tq.id IN (
			              SELECT task_id FROM reference_analysis_jobs
			              WHERE ref_id=rm.id AND task_id IS NOT NULL
			            )
			          )
			        ) OR EXISTS(
			          SELECT 1 FROM reference_analysis_jobs job
			          WHERE job.ref_id=rm.id AND (
			            job.status IN ('pending','running','paused') OR
			            job.import_status='failed' OR
			            (job.import_status='processing' AND job.updated_at >= $3)
			          )
			        ) AS busy
			 FROM reference_materials rm
			 WHERE rm.project_id=$1
			 FOR UPDATE`, projectID,
			time.Now().UTC().Add(-analysisResetLease), time.Now().UTC().Add(-analysisImportLease),
			time.Now().UTC().Add(-referenceBundleImportLease))
		if err != nil {
			return referenceBundleImportPlan{}, fmt.Errorf("load existing references for replacement: %w", err)
		}
		for rows.Next() {
			var existing referenceImportExisting
			var title, author string
			if err := rows.Scan(&existing.ID, &title, &author, &existing.FilePath, &existing.Busy); err != nil {
				rows.Close()
				return referenceBundleImportPlan{}, err
			}
			key := referenceImportKey(title, author)
			if _, duplicate := existingByKey[key]; duplicate {
				rows.Close()
				return referenceBundleImportPlan{}, fmt.Errorf("%w: multiple existing references named %q by %q", ErrReferenceImportConflict, title, author)
			}
			existingByKey[key] = existing
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return referenceBundleImportPlan{}, err
		}
		rows.Close()
	}

	plan := referenceBundleImportPlan{Items: make([]referenceBundleImportItem, 0, len(bundle.References))}
	for i, sourceItem := range bundle.References {
		item := sourceItem
		item.Material.Title = strings.TrimSpace(item.Material.Title)
		existing, replacing := existingByKey[referenceImportKey(item.Material.Title, item.Material.Author)]
		if replacing && existing.Busy {
			return referenceBundleImportPlan{}, fmt.Errorf("%w: reference %q has an active download, analysis, or import",
				ErrReferenceBusy, item.Material.Title)
		}
		refID := uuid.NewString()
		previousFilePath := ""
		if replacing {
			refID = existing.ID
			previousFilePath = existing.FilePath
			if existing.FilePath != "" {
				plan.FilesToRemove = append(plan.FilesToRemove, existing.FilePath)
			}
		}
		var analysisJobID *string
		if item.AnalysisData != nil {
			jobID := uuid.NewString()
			analysisJobID = &jobID
		}

		var refreshTaskID *string
		if staleNarrative[i] {
			taskID := uuid.NewString()
			refreshTaskID = &taskID
		}
		item.Material.StyleLayer = sanitizeImportedStyleLayer(item.Material.StyleLayer, analysisJobID)
		plan.Items = append(plan.Items, referenceBundleImportItem{
			RefID:            refID,
			Token:            uuid.NewString(),
			ContentRevision:  newReferenceContentRevision(),
			Item:             item,
			Replacing:        replacing,
			AnalysisJobID:    analysisJobID,
			RefreshTaskID:    refreshTaskID,
			PreviousFilePath: previousFilePath,
		})
	}

	now := time.Now().UTC()
	hasReplacement := plan.replacesExisting()
	var inserts [][]interface{}
	for _, planned := range plan.Items {
		m := planned.Item.Material
		if planned.Replacing {
			updated, err := tx.Exec(ctx,
				`UPDATE reference_materials SET
				 title=$3, author=$4, genre=$5, file_path='', source_url=$6,
					 style_layer=$7, narrative_layer=$8, atmosphere_layer=$9,
					 migration_config=$10, style_collection=$11, sample_texts=$12, content_revision=$13,
					 status='importing', fetch_status='importing', fetch_done=0, fetch_total=$14,
					 fetch_error='', fetch_site='', fetch_book_id='', fetch_chapter_ids='[]',
					 fetch_task_id=NULL, analysis_job_id=NULL, analysis_task_id=NULL,
					 analysis_reset_token=NULL, analysis_reset_started_at=NULL,
					 content_cleanup_token=NULL, content_cleanup_started_at=NULL,
					 import_previous_file_path=$15, import_replacing=TRUE,
					 import_token=$16, import_started_at=$17
				 WHERE id=$1 AND project_id=$2`,
				planned.RefID, projectID, m.Title, m.Author, m.Genre, m.SourceURL,
				nullableJSON(m.StyleLayer), nullableJSON(m.NarrativeLayer), nullableJSON(m.AtmosphereLayer),
				nullableJSON(m.MigrationConfig), m.StyleCollection, nullableJSON(m.SampleTexts),
				planned.ContentRevision, len(planned.Item.Chapters), planned.PreviousFilePath, planned.Token, now,
			)
			if err != nil {
				return referenceBundleImportPlan{}, fmt.Errorf("stage replaced reference import: %w", err)
			}
			if updated.RowsAffected() != 1 {
				return referenceBundleImportPlan{}, fmt.Errorf("%w: replacement reference changed during import preparation", ErrReferenceBundleImportLeaseLost)
			}
			continue
		}
		inserts = append(inserts, []interface{}{
			planned.RefID, projectID, m.Title, m.Author, m.Genre, m.SourceURL,
			nullableJSON(m.StyleLayer), nullableJSON(m.NarrativeLayer), nullableJSON(m.AtmosphereLayer),
			nullableJSON(m.MigrationConfig), m.StyleCollection, nullableJSON(m.SampleTexts),
			planned.ContentRevision, len(planned.Item.Chapters), planned.Token, now, now,
		})
	}
	if err := executeBulkValues(ctx, tx, `INSERT INTO reference_materials
 (id, project_id, title, author, genre, source_url, style_layer, narrative_layer,
 atmosphere_layer, migration_config, style_collection, sample_texts, content_revision,
 fetch_total, import_token, import_started_at, created_at, file_path, status, fetch_status, fetch_done, import_replacing)`,
		inserts, ", '', 'importing', 'importing', 0, FALSE", ""); err != nil {
		return referenceBundleImportPlan{}, fmt.Errorf("stage new reference import: %w", err)
	}
	if hasReplacement {
		// Make the old review and vector snapshots stale in the same short
		// transaction that hides the replaced source. A rebuild which started
		// before this point can no longer activate after the transaction commits.
		if err := advanceProjectReviewRevisions(ctx, tx, projectID); err != nil {
			return referenceBundleImportPlan{}, fmt.Errorf("fence reviews before reference replacement: %w", err)
		}
		if err := invalidateProjectVolumeAICleanup(ctx, tx, projectID); err != nil {
			return referenceBundleImportPlan{}, err
		}
		if _, err := queueProjectRAGRebuildAfterMutation(ctx, tx, projectID); err != nil {
			return referenceBundleImportPlan{}, fmt.Errorf("fence RAG before reference replacement: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return referenceBundleImportPlan{}, fmt.Errorf("commit reference bundle import preparation: %w", err)
	}
	return plan, nil
}

func (s *ReferenceService) writeReferenceImportChapterBatch(
	ctx context.Context,
	projectID, refID, token string,
	chapters []models.ReferenceChapter,
) error {
	if len(chapters) == 0 {
		return nil
	}
	if len(chapters) > referenceChapterImportBatchSize {
		return fmt.Errorf("reference import batch exceeds %d chapters", referenceChapterImportBatchSize)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin reference chapter import batch: %w", err)
	}
	defer tx.Rollback(ctx)
	// Each independently committed source batch must fence the project state.
	// Import preparation can finish before a user deletes the project; without
	// this project-first lock a later batch could recreate chapters after project
	// cleanup had passed the reference chapter table.
	if err := lockProjectForTaskEnqueue(ctx, tx, projectID); err != nil {
		return err
	}
	var status string
	var activeToken *string
	if err := tx.QueryRow(ctx,
		`SELECT status, import_token FROM reference_materials
		 WHERE id=$1 AND project_id=$2 FOR UPDATE`, refID, projectID,
	).Scan(&status, &activeToken); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return fmt.Errorf("%w: reference no longer exists", ErrReferenceBundleImportLeaseLost)
		}
		return fmt.Errorf("lock reference import batch: %w", err)
	}
	if status != "importing" || activeToken == nil || *activeToken != token {
		return ErrReferenceBundleImportLeaseLost
	}

	batch := &database.Batch{}
	now := time.Now().UTC()
	queueReferenceChapterInserts(batch, refID, chapters, now)
	results := tx.SendBatch(ctx, batch)
	for i := 0; i < batch.Len(); i++ {
		if _, err := results.Exec(); err != nil {
			_ = results.Close()
			return fmt.Errorf("insert reference chapter batch: %w", err)
		}
	}
	if err := results.Close(); err != nil {
		return fmt.Errorf("close reference chapter batch: %w", err)
	}
	updated, err := tx.Exec(ctx,
		`UPDATE reference_materials
		 SET fetch_done=fetch_done+$4, import_started_at=$5
		 WHERE id=$1 AND project_id=$2 AND status='importing' AND import_token=$3`,
		refID, projectID, token, len(chapters), now,
	)
	if err != nil {
		return fmt.Errorf("advance reference import progress: %w", err)
	}
	if updated.RowsAffected() != 1 {
		return ErrReferenceBundleImportLeaseLost
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit reference chapter import batch: %w", err)
	}
	return nil
}

func (s *ReferenceService) completeReferenceBundleImport(
	ctx context.Context,
	projectID string,
	plan referenceBundleImportPlan,
) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin reference import completion: %w", err)
	}
	defer tx.Rollback(ctx)
	// Keep the same project -> reference lock order as preparation and
	// continuation configuration. This prevents a replacement from deadlocking
	// against its own final publication transaction.
	if err := lockProjectForTaskEnqueue(ctx, tx, projectID); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return fmt.Errorf("%w: %s", ErrReferenceProjectMissing, projectID)
		}
		return err
	}
	ids := make([]string, 0, len(plan.Items))
	for _, item := range plan.Items {
		ids = append(ids, item.RefID)
	}
	rows, err := tx.Query(ctx,
		`SELECT id, status, import_token FROM reference_materials
		 WHERE project_id=$1 AND id=ANY($2::uuid[])
		 FOR UPDATE`, projectID, ids)
	if err != nil {
		return fmt.Errorf("lock completed reference imports: %w", err)
	}
	state := make(map[string]struct {
		Status string
		Token  *string
	}, len(plan.Items))
	for rows.Next() {
		var id, status string
		var token *string
		if err := rows.Scan(&id, &status, &token); err != nil {
			rows.Close()
			return fmt.Errorf("scan reference import state: %w", err)
		}
		state[id] = struct {
			Status string
			Token  *string
		}{Status: status, Token: token}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate reference import states: %w", err)
	}
	rows.Close()
	for _, item := range plan.Items {
		current, ok := state[item.RefID]
		if !ok || current.Status != "importing" || current.Token == nil || *current.Token != item.Token {
			return ErrReferenceBundleImportLeaseLost
		}
	}

	now := time.Now().UTC()
	batch := &database.Batch{}
	updatePositions := make(map[int]struct{}, len(plan.Items))
	analysisTasks := make([][]interface{}, 0)
	for _, item := range plan.Items {
		publishedStatus := "completed"
		if item.RefreshTaskID != nil {
			publishedStatus = "analyzing"
		}
		batch.Queue(
			`UPDATE reference_materials
			 SET status=$4,
			     fetch_status=CASE WHEN fetch_total > 0 THEN 'completed' ELSE 'none' END,
			     fetch_done=fetch_total, fetch_error='', analysis_job_id=$5, analysis_task_id=$6,
			     import_previous_file_path='', import_replacing=FALSE,
			     import_token=NULL, import_started_at=NULL
			 WHERE id=$1 AND project_id=$2 AND status='importing' AND import_token=$3`,
			item.RefID, projectID, item.Token, publishedStatus, item.AnalysisJobID, item.RefreshTaskID,
		)
		updatePositions[batch.Len()-1] = struct{}{}
		if item.AnalysisJobID != nil {
			// Imported analysis data is staged with the bundle-import token.
			// Clear that temporary ownership before publishing the reference so a
			// later deep-analysis import can establish its own lease normally.
			batch.Queue(
				`UPDATE reference_analysis_jobs SET import_token=NULL
					 WHERE id=$1 AND ref_id=$2 AND project_id=$3 AND import_token=$4`,
				*item.AnalysisJobID, item.RefID, projectID, item.Token,
			)
			updatePositions[batch.Len()-1] = struct{}{}
		}
		if item.RefreshTaskID != nil {
			payload, err := json.Marshal(map[string]string{"ref_id": item.RefID})
			if err != nil {
				return fmt.Errorf("encode imported reference analysis task: %w", err)
			}
			if err := validateTaskPayloadForPersistence(payload); err != nil {
				return err
			}
			analysisTasks = append(analysisTasks, []interface{}{
				*item.RefreshTaskID, projectID, string(payload), "reference_analyze", "pending", 5, 0, 3, now, now, now,
			})
		}
	}
	results := tx.SendBatch(ctx, batch)
	for i := 0; i < batch.Len(); i++ {
		tag, err := results.Exec()
		if err != nil {
			_ = results.Close()
			return fmt.Errorf("complete reference import batch item %d: %w", i+1, err)
		}
		if _, isReferenceUpdate := updatePositions[i]; isReferenceUpdate && tag.RowsAffected() != 1 {
			_ = results.Close()
			return ErrReferenceBundleImportLeaseLost
		}
	}
	if err := results.Close(); err != nil {
		return fmt.Errorf("close reference import completion batch: %w", err)
	}
	if err := executeBulkValues(ctx, tx,
		`INSERT INTO task_queue
		 (id,project_id,payload,task_type,status,priority,attempts,max_attempts,scheduled_at,created_at,updated_at)`,
		analysisTasks, "", ""); err != nil {
		return fmt.Errorf("queue imported reference analyses: %w", err)
	}
	// A full staged rebuild writes every current source before deleting old
	// revisions. Lock/reuse a pending rebuild so a worker cannot snapshot the
	// project before this import commits; if one is already running, queue a
	// second pass behind it. Source-only cleanup could otherwise race with a
	// rebuild and delete the newly imported reference vectors.
	if _, err := queueProjectRAGRebuildAfterMutation(ctx, tx, projectID); err != nil {
		return err
	}
	if plan.replacesExisting() {
		if _, err := queueProjectGraphSyncLocked(ctx, tx, projectID); err != nil {
			return fmt.Errorf("queue graph sync after reference replacement: %w", err)
		}
	}
	if err := queueManagedUploadCleanup(ctx, tx, projectID, plan.FilesToRemove); err != nil {
		return fmt.Errorf("queue replaced reference upload cleanup: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit reference import completion: %w", err)
	}
	return nil
}

func referenceAnalysisImportPayloadBytes(item referenceBundleImportItem) int64 {
	if item.Item.AnalysisData == nil {
		return 0
	}
	ad := item.Item.AnalysisData
	return int64(len(ad.ExtractedCharacters) + len(ad.ExtractedWorld) + len(ad.ExtractedOutline) +
		len(ad.ExtractedGlossary) + len(ad.ExtractedForeshadowings))
}

func referenceAnalysisImportBatchEnd(items []referenceBundleImportItem, start int) int {
	if start < 0 || start >= len(items) {
		return len(items)
	}

	end := start
	var payloadBytes int64
	for end < len(items) && end-start < referenceAnalysisImportBatchSize {
		itemBytes := referenceAnalysisImportPayloadBytes(items[end])
		if end > start && payloadBytes+itemBytes > referenceAnalysisImportBatchMaxBytes {
			break
		}
		payloadBytes += itemBytes
		end++
	}
	if end == start {
		return start + 1
	}
	return end
}

// stageReferenceBundleAnalysisJobs persists imported analysis JSON before the
// references become visible. It never links the jobs to reference_materials;
// that link is part of completeReferenceBundleImport, so callers cannot read a
// partial bundle through normal reference or analysis APIs.
func (s *ReferenceService) stageReferenceBundleAnalysisJobs(
	ctx context.Context,
	projectID string,
	plan referenceBundleImportPlan,
) error {
	items := make([]referenceBundleImportItem, 0, len(plan.Items))
	for _, item := range plan.Items {
		if item.Item.AnalysisData != nil && item.AnalysisJobID != nil {
			items = append(items, item)
		}
	}
	for start := 0; start < len(items); {
		end := referenceAnalysisImportBatchEnd(items, start)
		if err := s.writeReferenceAnalysisImportBatch(ctx, projectID, items[start:end]); err != nil {
			return fmt.Errorf("stage imported reference analysis batch %d: %w", start+1, err)
		}
		start = end
	}
	return nil
}

func (s *ReferenceService) writeReferenceAnalysisImportBatch(
	ctx context.Context,
	projectID string,
	items []referenceBundleImportItem,
) error {
	if len(items) == 0 {
		return nil
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin imported reference analysis batch: %w", err)
	}
	defer tx.Rollback(ctx)
	// Analysis payloads are staged outside the chapter write transaction. They
	// need the same lifecycle fence so project deletion cannot leave analysis
	// rows after its bounded cleanup has already removed earlier batches.
	if err := lockProjectForTaskEnqueue(ctx, tx, projectID); err != nil {
		return err
	}

	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.RefID)
	}
	rows, err := tx.Query(ctx,
		`SELECT id,status,import_token FROM reference_materials
		 WHERE project_id=$1 AND id=ANY($2::uuid[])
		 FOR UPDATE`, projectID, ids)
	if err != nil {
		return fmt.Errorf("lock imported reference analyses: %w", err)
	}
	state := make(map[string]struct {
		Status string
		Token  *string
	}, len(items))
	for rows.Next() {
		var id, status string
		var token *string
		if err := rows.Scan(&id, &status, &token); err != nil {
			rows.Close()
			return fmt.Errorf("scan imported reference analysis state: %w", err)
		}
		state[id] = struct {
			Status string
			Token  *string
		}{Status: status, Token: token}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate imported reference analysis states: %w", err)
	}
	rows.Close()
	for _, item := range items {
		current, ok := state[item.RefID]
		if !ok || current.Status != "importing" || current.Token == nil || *current.Token != item.Token {
			return ErrReferenceBundleImportLeaseLost
		}
	}
	refreshed, err := tx.Exec(ctx,
		`UPDATE reference_materials SET import_started_at=NOW()
		 WHERE project_id=$1 AND id=ANY($2::uuid[]) AND status='importing'`, projectID, ids,
	)
	if err != nil {
		return fmt.Errorf("refresh imported reference analysis leases: %w", err)
	}
	if refreshed.RowsAffected() != int64(len(items)) {
		return ErrReferenceBundleImportLeaseLost
	}

	now := time.Now().UTC()
	values := make([][]interface{}, 0, len(items))
	for _, item := range items {
		ad := item.Item.AnalysisData
		values = append(values, []interface{}{
			*item.AnalysisJobID, item.RefID, projectID, "completed", 0, 0,
			nullableJSON(ad.ExtractedCharacters), nullableJSON(ad.ExtractedWorld),
			nullableJSON(ad.ExtractedOutline), nullableJSON(ad.ExtractedGlossary),
			nullableJSON(ad.ExtractedForeshadowings), item.Token, now, now,
		})
	}
	if err := executeBulkValues(ctx, tx,
		`INSERT INTO reference_analysis_jobs
			 (id,ref_id,project_id,status,total_chunks,done_chunks,
			  extracted_characters,extracted_world,extracted_outline,
			  extracted_glossary,extracted_foreshadowings,import_token,created_at,updated_at)`,
		values, "", ""); err != nil {
		return fmt.Errorf("insert imported reference analyses: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit imported reference analysis batch: %w", err)
	}
	return nil
}

func referenceNarrativeLayerNeedsRefresh(raw json.RawMessage, chapters []models.ReferenceChapter) bool {
	var layer struct {
		DialogueRatio struct {
			DialogueCount *int `json:"dialogue_count"`
		} `json:"dialogue_ratio"`
	}
	if json.Unmarshal(raw, &layer) != nil || layer.DialogueRatio.DialogueCount == nil ||
		*layer.DialogueRatio.DialogueCount != 0 {
		return false
	}
	// A few quoted names or cited terms should not force a complete re-analysis.
	// Three paired utterances are sufficient to prove the legacy zero-dialogue
	// profile is internally inconsistent.
	dialogueCount := 0
	for _, chapter := range chapters {
		dialogueCount += len(dialogueSpanPattern.FindAllStringIndex(chapter.Content, 3-dialogueCount))
		if dialogueCount >= 3 {
			return true
		}
	}
	return false
}

func advanceProjectRAGSourceRevision(ctx context.Context, tx *database.Tx, projectID string) error {
	updated, err := tx.Exec(ctx,
		`UPDATE projects
		 SET rag_source_revision=rag_source_revision+1,updated_at=NOW()
		 WHERE id=$1`, projectID,
	)
	if err != nil {
		return fmt.Errorf("advance RAG source revision: %w", err)
	}
	if updated.RowsAffected() != 1 {
		return database.ErrNoRows
	}
	return nil
}

// advanceProjectRAGSourceRevisionForDirectWrite fences a full rebuild around a
// canonical source change that is followed by a targeted vector write. It
// intentionally does not enqueue a second full rebuild for normal chapter
// generation and post-processing flows.
func advanceProjectRAGSourceRevisionForDirectWrite(ctx context.Context, tx *database.Tx, projectID string) error {
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return fmt.Errorf("lock project for direct RAG source write: %w", err)
	}
	return advanceProjectRAGSourceRevision(ctx, tx, projectID)
}

// queueProjectRAGRebuildAfterMutation advances the project-wide source fence
// in the same short transaction as a canonical RAG source mutation. The queue
// task therefore cannot observe the mutation without also observing its new
// revision.
func queueProjectRAGRebuildAfterMutation(ctx context.Context, tx *database.Tx, projectID string) (string, error) {
	if err := lockProjectForTaskEnqueue(ctx, tx, projectID); err != nil {
		return "", err
	}
	if err := advanceProjectRAGSourceRevision(ctx, tx, projectID); err != nil {
		return "", err
	}
	return queueProjectRAGRebuildLocked(ctx, tx, projectID)
}

// queueProjectRAGRebuild queues a maintenance pass without claiming a source
// mutation. It is used for repairs after an already-versioned write.
func queueProjectRAGRebuild(ctx context.Context, tx *database.Tx, projectID string) (string, error) {
	if err := lockProjectForTaskEnqueue(ctx, tx, projectID); err != nil {
		return "", err
	}
	return queueProjectRAGRebuildLocked(ctx, tx, projectID)
}

func queueProjectRAGRebuildLocked(ctx context.Context, tx *database.Tx, projectID string) (string, error) {
	var rebuildID, rebuildStatus string
	err := tx.QueryRow(ctx,
		`SELECT id,status FROM task_queue
		 WHERE project_id=$1 AND task_type='rag_rebuild' AND status IN ('pending','paused')
		 ORDER BY CASE status WHEN 'pending' THEN 0 ELSE 1 END, created_at DESC
		 LIMIT 1 FOR UPDATE`, projectID,
	).Scan(&rebuildID, &rebuildStatus)
	if err == nil {
		// A pending task can absorb the mutation immediately. A paused task is
		// equally authoritative, but it belongs to an explicit user pause and
		// must remain paused until the user resumes it.
		if rebuildStatus == "pending" {
			if _, err := tx.Exec(ctx,
				`UPDATE task_queue SET scheduled_at=NOW(), updated_at=NOW()
				 WHERE id=$1 AND status='pending'`, rebuildID); err != nil {
				return "", fmt.Errorf("refresh pending reference RAG rebuild: %w", err)
			}
		}
		return rebuildID, nil
	}
	if !errors.Is(err, database.ErrNoRows) {
		return "", fmt.Errorf("inspect active reference RAG rebuild: %w", err)
	}

	taskID := uuid.NewString()
	now := time.Now().UTC()
	if _, err := tx.Exec(ctx,
		`INSERT INTO task_queue
		    (id,project_id,task_type,payload,status,priority,attempts,max_attempts,
		     scheduled_at,created_at,updated_at)
		 VALUES ($1,$2,'rag_rebuild','{}','pending',3,0,3,$3,$3,$3)`,
		taskID, projectID, now,
	); err != nil {
		return "", fmt.Errorf("queue reference RAG rebuild: %w", err)
	}
	return taskID, nil
}

func queueProjectRAGRebuildDurably(ctx context.Context, db *database.DB, projectID string) error {
	if db == nil || strings.TrimSpace(projectID) == "" {
		return fmt.Errorf("queue RAG rebuild: database and project_id are required")
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin RAG rebuild enqueue: %w", err)
	}
	defer tx.Rollback(ctx)
	if _, err := queueProjectRAGRebuild(ctx, tx, projectID); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit RAG rebuild enqueue: %w", err)
	}
	return nil
}
