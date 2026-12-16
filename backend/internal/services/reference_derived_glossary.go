package services

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/novelbuilder/backend/internal/database"
)

type referenceGlossarySnapshot struct {
	Definition string `json:"definition"`
	Category   string `json:"category"`
}

type referenceGlossaryRow struct {
	ID          string
	Term        string
	Definition  string
	Category    string
	SourceRefID *string
	Sources     map[string]referenceGlossarySnapshot
}

func decodeReferenceGlossarySources(raw json.RawMessage) (map[string]referenceGlossarySnapshot, error) {
	sources := map[string]referenceGlossarySnapshot{}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return sources, nil
	}
	if err := json.Unmarshal(raw, &sources); err != nil {
		return nil, fmt.Errorf("decode reference glossary sources: %w", err)
	}
	return sources, nil
}

func loadReferenceGlossaryRowsTx(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
) (map[string]referenceGlossaryRow, error) {
	rows, err := tx.Query(ctx,
		`SELECT id,term,definition,category,source_ref_id,COALESCE(reference_sources,'{}')
		 FROM glossary_terms WHERE project_id=$1 ORDER BY term FOR UPDATE`, projectID,
	)
	if err != nil {
		return nil, fmt.Errorf("load reference glossary sources: %w", err)
	}
	defer rows.Close()

	result := map[string]referenceGlossaryRow{}
	for rows.Next() {
		var row referenceGlossaryRow
		var raw json.RawMessage
		if err := rows.Scan(
			&row.ID, &row.Term, &row.Definition, &row.Category, &row.SourceRefID,
			rawJSONScanner{dst: &raw},
		); err != nil {
			return nil, fmt.Errorf("scan reference glossary source: %w", err)
		}
		row.Sources, err = decodeReferenceGlossarySources(raw)
		if err != nil {
			return nil, fmt.Errorf("decode sources for glossary term %q: %w", row.Term, err)
		}
		result[row.Term] = row
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate reference glossary sources: %w", err)
	}
	return result, nil
}

func cleanupReferenceGlossarySourcesTx(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
	removing map[string]struct{},
) error {
	if len(removing) == 0 {
		return nil
	}
	rows, err := loadReferenceGlossaryRowsTx(ctx, tx, projectID)
	if err != nil {
		return err
	}
	return cleanupReferenceGlossaryRowsTx(ctx, tx, projectID, rows, removing)
}

// cleanupReferenceGlossaryRowsTx removes selected reference snapshots while
// retaining manually-owned rows and deterministically selecting the remaining
// source. Callers can supply a bounded page to keep a cleanup transaction
// independent of the total glossary size.
func cleanupReferenceGlossaryRowsTx(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
	rows map[string]referenceGlossaryRow,
	removing map[string]struct{},
) error {
	if len(removing) == 0 || len(rows) == 0 {
		return nil
	}
	batch := &database.Batch{}
	for _, row := range rows {
		if row.SourceRefID == nil {
			continue
		}
		for refID := range removing {
			delete(row.Sources, refID)
		}
		if len(row.Sources) == 0 {
			batch.Queue(`DELETE FROM glossary_terms WHERE id=$1 AND project_id=$2`, row.ID, projectID)
			continue
		}
		selectedID := *row.SourceRefID
		if _, removed := removing[selectedID]; removed {
			selectedID = sortedReferenceSourceIDs(row.Sources)[0]
		}
		selected, ok := row.Sources[selectedID]
		if !ok {
			selectedID = sortedReferenceSourceIDs(row.Sources)[0]
			selected = row.Sources[selectedID]
		}
		sourcesJSON, err := json.Marshal(row.Sources)
		if err != nil {
			return fmt.Errorf("encode sources for glossary term %q: %w", row.Term, err)
		}
		batch.Queue(
			`UPDATE glossary_terms
			 SET definition=$1,category=$2,source_ref_id=$3,reference_sources=$4,updated_at=NOW()
			 WHERE id=$5 AND project_id=$6`,
			selected.Definition, selected.Category, selectedID, sourcesJSON, row.ID, projectID,
		)
	}
	return executeReferenceImportBatch(ctx, tx, batch, "clean reference glossary sources")
}
