package services

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/novelbuilder/backend/internal/database"
)

// SQLite expands every repeated numbered placeholder. Character IDs occur in
// both CASE and IN (three binds per row); foreshadowing IDs occur in three CASE
// expressions plus IN (seven binds per row). These bounds stay below the shared
// conservative parameter limit on both supported databases.
const (
	characterSettlementRestoreRows  = (bulkWriteParameterLimit - 1) / 3
	foreshadowSettlementRestoreRows = (bulkWriteParameterLimit - 1) / 7
)

func restoreProjectSettlementEntitiesTx(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
	plan *projectSettlementRollbackPlan,
) error {
	if err := restoreCharacterSettlementStatesTx(ctx, tx, projectID, plan.characterBefore); err != nil {
		return err
	}
	return restoreForeshadowingSettlementStatesTx(ctx, tx, projectID, plan.foreshadowBefore)
}

func restoreCharacterSettlementStatesTx(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
	states map[string]json.RawMessage,
) error {
	ids := sortedStringKeys(states)
	for offset := 0; offset < len(ids); offset += characterSettlementRestoreRows {
		end := min(len(ids), offset+characterSettlementRestoreRows)
		var stateCase, idList strings.Builder
		args := make([]interface{}, 0, (end-offset)*2+1)
		for index, id := range ids[offset:end] {
			idParam := len(args) + 1
			stateParam := idParam + 1
			fmt.Fprintf(&stateCase, " WHEN $%d THEN $%d::jsonb", idParam, stateParam)
			if index > 0 {
				idList.WriteByte(',')
			}
			fmt.Fprintf(&idList, "$%d", idParam)
			args = append(args, id, states[id])
		}
		projectParam := len(args) + 1
		args = append(args, projectID)
		query := fmt.Sprintf(
			`UPDATE characters
			 SET current_state=CASE id%s ELSE current_state END, updated_at=NOW()
			 WHERE project_id=$%d AND id IN (%s)`,
			stateCase.String(), projectParam, idList.String(),
		)
		tag, err := tx.Exec(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("restore character settlement rows %d-%d: %w", offset+1, end, err)
		}
		if tag.RowsAffected() != int64(end-offset) {
			if err := verifySurvivingSettlementRows(ctx, tx, "characters", ids[offset:end], tag.RowsAffected()); err != nil {
				return err
			}
		}
	}
	return nil
}

func restoreForeshadowingSettlementStatesTx(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
	states map[string]foreshadowingBeforeState,
) error {
	ids := sortedStringKeys(states)
	for offset := 0; offset < len(ids); offset += foreshadowSettlementRestoreRows {
		end := min(len(ids), offset+foreshadowSettlementRestoreRows)
		var statusCase, embedCase, resolveCase, idList strings.Builder
		args := make([]interface{}, 0, (end-offset)*4+1)
		for index, id := range ids[offset:end] {
			state := states[id]
			idParam := len(args) + 1
			statusParam := idParam + 1
			embedParam := idParam + 2
			resolveParam := idParam + 3
			fmt.Fprintf(&statusCase, " WHEN $%d THEN $%d", idParam, statusParam)
			fmt.Fprintf(&embedCase, " WHEN $%d THEN $%d", idParam, embedParam)
			fmt.Fprintf(&resolveCase, " WHEN $%d THEN $%d", idParam, resolveParam)
			if index > 0 {
				idList.WriteByte(',')
			}
			fmt.Fprintf(&idList, "$%d", idParam)
			args = append(args, id, state.Status, state.EmbedChapterID, state.ResolveChapterID)
		}
		projectParam := len(args) + 1
		args = append(args, projectID)
		query := fmt.Sprintf(
			`UPDATE foreshadowings
			 SET status=CASE id%s ELSE status END,
			     embed_chapter_id=CASE id%s ELSE embed_chapter_id END,
			     resolve_chapter_id=CASE id%s ELSE resolve_chapter_id END,
			     updated_at=NOW()
			 WHERE project_id=$%d AND id IN (%s)`,
			statusCase.String(), embedCase.String(), resolveCase.String(), projectParam, idList.String(),
		)
		tag, err := tx.Exec(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("restore foreshadowing settlement rows %d-%d: %w", offset+1, end, err)
		}
		if tag.RowsAffected() != int64(end-offset) {
			if err := verifySurvivingSettlementRows(ctx, tx, "foreshadowings", ids[offset:end], tag.RowsAffected()); err != nil {
				return err
			}
		}
	}
	return nil
}

// The reversible ledger predates manual deletions and derived cleanup can
// remove an automatic clue before a later chapter's resolution is undone.
// Ignore only IDs that no longer exist. Foreign-project or skipped rows must
// still abort the entire rollback. The normal path needs no extra query.
func verifySurvivingSettlementRows(ctx context.Context, tx *database.Tx, table string, ids []string, restored int64) error {
	var query string
	switch table {
	case "characters":
		query = `SELECT COUNT(*) FROM characters WHERE id=ANY($1::uuid[])`
	case "foreshadowings":
		query = `SELECT COUNT(*) FROM foreshadowings WHERE id=ANY($1::uuid[])`
	default:
		return fmt.Errorf("invalid settlement table %q", table)
	}
	var remaining int64
	if err := tx.QueryRow(ctx, query, ids).Scan(&remaining); err != nil {
		return fmt.Errorf("verify surviving %s settlement rows: %w", table, err)
	}
	if remaining != restored {
		return fmt.Errorf("%w: %s settlement rows changed during world reset", ErrWorldDataBusy, table)
	}
	return nil
}

func sortedStringKeys[T any](values map[string]T) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
