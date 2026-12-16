package services

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/novelbuilder/backend/internal/database"
)

// Project deletion can include every chapter, checkpoint, audit, and imported
// reference of a five-million-word book. Keep writes bounded so SQLite's
// single writer and PostgreSQL row locks are not held for the whole project.
const projectContentCleanupBatchSize = 64

var errProjectDeletionLeaseLost = errors.New("project deletion cleanup lease was lost")

type projectContentCleanupLease struct {
	ProjectID string
}

func (lease projectContentCleanupLease) verify(ctx context.Context, tx *database.Tx) error {
	if strings.TrimSpace(lease.ProjectID) == "" {
		return fmt.Errorf("project cleanup lease is incomplete")
	}
	var status string
	if err := tx.QueryRow(ctx, `SELECT status FROM projects WHERE id=$1 FOR UPDATE`, lease.ProjectID).Scan(&status); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return errProjectDeletionLeaseLost
		}
		return fmt.Errorf("lock project cleanup lease: %w", err)
	}
	if status != "deleting" {
		return fmt.Errorf("%w: project status is %q", errProjectDeletionLeaseLost, status)
	}
	return nil
}

type projectContentCleanupTarget struct {
	Table      string
	Predicate  string
	KeyColumns []string
}

func (target projectContentCleanupTarget) keyExpressions() (string, string, error) {
	keys := target.KeyColumns
	if len(keys) == 0 {
		keys = []string{"id"}
	}
	for _, key := range keys {
		if strings.TrimSpace(key) == "" {
			return "", "", fmt.Errorf("project cleanup target %q has an empty key column", target.Table)
		}
	}
	if len(keys) == 1 {
		return keys[0], keys[0], nil
	}
	return "(" + strings.Join(keys, ",") + ")", strings.Join(keys, ","), nil
}

func (s *ProjectService) deleteProjectRowsInBatches(
	ctx context.Context,
	lease projectContentCleanupLease,
	target projectContentCleanupTarget,
) error {
	if target.Table == "" || target.Predicate == "" {
		return fmt.Errorf("project cleanup target is incomplete")
	}
	deleteKeyExpression, selectKeyExpression, err := target.keyExpressions()
	if err != nil {
		return err
	}
	for {
		tx, err := s.db.Begin(ctx)
		if err != nil {
			return fmt.Errorf("begin %s project cleanup batch: %w", target.Table, err)
		}
		if err := lease.verify(ctx, tx); err != nil {
			_ = tx.Rollback(ctx)
			return err
		}
		deleted, err := tx.Exec(ctx, fmt.Sprintf(
			`DELETE FROM %s WHERE %s IN (
			   SELECT %s FROM %s WHERE %s LIMIT $2
			 )`,
			target.Table, deleteKeyExpression, selectKeyExpression, target.Table, target.Predicate,
		), lease.ProjectID, projectContentCleanupBatchSize)
		if err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("delete %s project cleanup batch: %w", target.Table, err)
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("commit %s project cleanup batch: %w", target.Table, err)
		}
		if deleted.RowsAffected() == 0 {
			return nil
		}
	}
}

func projectContentCleanupTargets(driver string) []projectContentCleanupTarget {
	plotTable := "plot_elements"
	if driver == "postgres" {
		plotTable = "quarantine_zone.plot_elements"
	}
	return []projectContentCleanupTarget{
		{Table: "workflow_reviews", Predicate: `step_id IN (
			SELECT ws.id FROM workflow_steps ws JOIN workflow_runs wr ON wr.id=ws.run_id WHERE wr.project_id=$1
		)`},
		{Table: "workflow_steps", Predicate: "run_id IN (SELECT id FROM workflow_runs WHERE project_id=$1)"},
		{Table: "workflow_snapshots", Predicate: "run_id IN (SELECT id FROM workflow_runs WHERE project_id=$1)"},
		{Table: "workflow_runs", Predicate: "project_id=$1"},
		{Table: "idempotency_keys", Predicate: "project_id=$1"},
		{Table: "chapter_state_settlements", Predicate: "chapter_id IN (SELECT id FROM chapters WHERE project_id=$1)"},
		{Table: "chapter_branch_commits", Predicate: `branch_id IN (
			SELECT b.id FROM chapter_branches b JOIN chapters c ON c.id=b.chapter_id WHERE c.project_id=$1
		)`},
		{Table: "chapter_branches", Predicate: "chapter_id IN (SELECT id FROM chapters WHERE project_id=$1)"},
		{Table: "chapter_snapshots", Predicate: "chapter_id IN (SELECT id FROM chapters WHERE project_id=$1)"},
		{Table: "plot_graph_snapshots", Predicate: "project_id=$1"},
		{Table: "originality_audits", Predicate: "chapter_id IN (SELECT id FROM chapters WHERE project_id=$1)"},
		{Table: "audit_reports", Predicate: "project_id=$1"},
		{Table: "review_evidence_invalidations", Predicate: "project_id=$1", KeyColumns: []string{"project_id", "evidence_kind", "revision"}},
		{Table: "narrative_reviews", Predicate: "project_id=$1"},
		{Table: "chapter_similarity_log", Predicate: "project_id=$1"},
		{Table: "chapter_summaries", Predicate: "project_id=$1 OR chapter_id IN (SELECT id FROM chapters WHERE project_id=$1)"},
		{Table: "subplot_checkpoints", Predicate: "subplot_id IN (SELECT id FROM subplots WHERE project_id=$1)"},
		{Table: "emotional_arc_entries", Predicate: "project_id=$1"},
		{Table: "story_resource_changes", Predicate: "resource_id IN (SELECT id FROM story_resources WHERE project_id=$1)"},
		{Table: "reference_book_chapters", Predicate: "ref_id IN (SELECT id FROM reference_materials WHERE project_id=$1)"},
		{Table: plotTable, Predicate: "material_id IN (SELECT id FROM reference_materials WHERE project_id=$1)"},
		{Table: "reference_analysis_jobs", Predicate: "project_id=$1"},
		{Table: "agent_review_messages", Predicate: "session_id IN (SELECT id FROM agent_review_sessions WHERE project_id=$1)"},
		{Table: "patch_items", Predicate: "plan_id IN (SELECT id FROM patch_plans WHERE project_id=$1)"},
		{Table: "patch_plans", Predicate: "project_id=$1"},
		{Table: "change_events", Predicate: "project_id=$1"},
		{Table: "content_dependencies", Predicate: "project_id=$1"},
		{Table: "graph_sync_log", Predicate: "project_id=$1"},
		{Table: "vector_store", Predicate: "project_id=$1"},
		{Table: "operation_timings", Predicate: "project_id=$1"},
		{Table: "task_queue", Predicate: "project_id=$1"},
		{Table: "agent_sessions", Predicate: "project_id=$1"},
		{Table: "agent_review_sessions", Predicate: "project_id=$1"},
		{Table: "agent_model_routes", Predicate: "project_id=$1"},
		{Table: "prompt_presets", Predicate: "project_id=$1"},
		{Table: "glossary_terms", Predicate: "project_id=$1"},
		{Table: "book_rules", Predicate: "project_id=$1"},
		{Table: "chapter_import_staging", Predicate: "import_id IN (SELECT id FROM chapter_imports WHERE project_id=$1)", KeyColumns: []string{"import_id", "stage_token", "ordinal"}},
		{Table: "chapter_json_import_staging", Predicate: "project_id=$1", KeyColumns: []string{"stage_token", "ordinal"}},
		{Table: "chapter_imports", Predicate: "project_id=$1"},
		{Table: "blueprint_import_character_staging", Predicate: "project_id=$1", KeyColumns: []string{"stage_token", "ordinal"}},
		{Table: "blueprint_import_volume_staging", Predicate: "project_id=$1", KeyColumns: []string{"stage_token", "ordinal"}},
		{Table: "blueprint_import_outline_staging", Predicate: "project_id=$1", KeyColumns: []string{"stage_token", "ordinal"}},
		{Table: "blueprint_import_foreshadowing_staging", Predicate: "project_id=$1", KeyColumns: []string{"stage_token", "ordinal"}},
		{Table: "story_resources", Predicate: "project_id=$1"},
		{Table: "notification_webhooks", Predicate: "project_id=$1"},
		{Table: "reference_materials", Predicate: "project_id=$1"},
		{Table: "world_bible_constitutions", Predicate: "project_id=$1"},
		{Table: "world_bibles", Predicate: "project_id=$1"},
		{Table: "character_interactions", Predicate: "project_id=$1"},
		{Table: "characters", Predicate: "project_id=$1"},
		{Table: "outlines", Predicate: "project_id=$1"},
		{Table: "foreshadowings", Predicate: "project_id=$1"},
		{Table: "chapters", Predicate: "project_id=$1"},
		{Table: "volume_arc_summaries", Predicate: "project_id=$1"},
		{Table: "volumes", Predicate: "project_id=$1"},
		{Table: "blueprint_generation_checkpoints", Predicate: "project_id=$1"},
		{Table: "blueprint_workshops", Predicate: "project_id=$1", KeyColumns: []string{"project_id"}},
		{Table: "book_blueprints", Predicate: "project_id=$1"},
		{Table: "subplots", Predicate: "project_id=$1"},
		{Table: "radar_scan_results", Predicate: "project_id=$1"},
		{Table: "entity_provenance", Predicate: "project_id=$1"},
		{Table: "fanqie_accounts", Predicate: "project_id=$1"},
	}
}

func (s *ProjectService) clearProjectContentInBatches(ctx context.Context, lease projectContentCleanupLease) error {
	for _, target := range projectContentCleanupTargets(s.db.DriverName()) {
		if err := s.deleteProjectRowsInBatches(ctx, lease, target); err != nil {
			return err
		}
	}
	return nil
}

func (s *ProjectService) finalizeProjectDeletion(ctx context.Context, lease projectContentCleanupLease) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin project deletion finalization: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lease.verify(ctx, tx); err != nil {
		return err
	}
	var hasExternalPublication bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(
		   SELECT 1 FROM fanqie_uploads
		   WHERE project_id=$1 AND status IN ('uploading','success','uncertain')
		 )`, lease.ProjectID,
	).Scan(&hasExternalPublication); err != nil {
		return fmt.Errorf("check project publication before final deletion: %w", err)
	}
	if hasExternalPublication {
		return ErrProjectHasExternalPublication
	}
	// Keep publication rows through every bounded cleanup batch. A delayed
	// publication result can arrive after the initial deletion claim; deleting
	// these records earlier would erase the evidence before this final fence can
	// reject a local deletion that cannot undo the remote chapter.
	if _, err := tx.Exec(ctx, `DELETE FROM fanqie_uploads WHERE project_id=$1`, lease.ProjectID); err != nil {
		return fmt.Errorf("clear terminal project publication records: %w", err)
	}
	deleted, err := tx.Exec(ctx, `DELETE FROM projects WHERE id=$1 AND status='deleting'`, lease.ProjectID)
	if err != nil {
		return fmt.Errorf("delete project record: %w", err)
	}
	if deleted.RowsAffected() != 1 {
		return errProjectDeletionLeaseLost
	}
	if _, err := queueExternalDataCleanup(ctx, tx, externalDataCleanupPayload{
		ProjectID: lease.ProjectID, DeleteGraph: true, DeleteVector: true, DeleteMemory: true,
	}); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit project deletion finalization: %w", err)
	}
	return nil
}

func (s *ProjectService) listProjectReferenceUploadFiles(ctx context.Context, projectID string) ([]string, error) {
	rows, err := s.db.Query(ctx,
		`SELECT COALESCE(file_path, ''), COALESCE(import_previous_file_path, '')
		 FROM reference_materials WHERE project_id=$1`, projectID)
	if err != nil {
		return nil, fmt.Errorf("list project upload files: %w", err)
	}
	defer rows.Close()
	filePaths := make([]string, 0)
	seen := make(map[string]struct{})
	for rows.Next() {
		var currentPath, previousPath string
		if err := rows.Scan(&currentPath, &previousPath); err != nil {
			return nil, err
		}
		for _, filePath := range []string{currentPath, previousPath} {
			if filePath == "" {
				continue
			}
			if _, exists := seen[filePath]; exists {
				continue
			}
			seen[filePath] = struct{}{}
			filePaths = append(filePaths, filePath)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return filePaths, nil
}
