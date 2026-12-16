package services

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/novelbuilder/backend/internal/database"
)

type referenceDerivedCharacter struct {
	ID   string
	Name string
}

// Keep every dependency cleanup statement comfortably below the shared SQLite
// and PostgreSQL bind limit. A reference may contain a large cast, while the
// caller may be holding a broader mutation lease.
const referenceDerivedCharacterCleanupBatchSize = 48

type referenceDerivedCharacterReader interface {
	Query(context.Context, string, ...interface{}) (*database.Rows, error)
}

func collectReferenceDerivedCharacters(
	ctx context.Context,
	reader referenceDerivedCharacterReader,
	projectID string,
	refIDs ...string,
) ([]referenceDerivedCharacter, error) {
	wanted := make(map[string]struct{}, len(refIDs))
	for _, refID := range refIDs {
		if refID = strings.TrimSpace(refID); refID != "" {
			wanted[refID] = struct{}{}
		}
	}
	if len(wanted) == 0 {
		return nil, nil
	}

	rows, err := reader.Query(ctx,
		`SELECT id,name,COALESCE(profile,'{}') FROM characters WHERE project_id=$1`,
		projectID)
	if err != nil {
		return nil, fmt.Errorf("load reference-derived characters: %w", err)
	}
	defer rows.Close()

	deleting := make([]referenceDerivedCharacter, 0)
	for rows.Next() {
		var character referenceDerivedCharacter
		var profile json.RawMessage
		if err := rows.Scan(&character.ID, &character.Name, rawJSONScanner{dst: &profile}); err != nil {
			return nil, fmt.Errorf("scan reference-derived character: %w", err)
		}
		if _, ok := wanted[referenceCharacterSourceID(profile)]; ok {
			deleting = append(deleting, character)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate reference-derived characters: %w", err)
	}
	return deleting, nil
}

func deleteReferenceDerivedCharacterBatchTx(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
	deleting []referenceDerivedCharacter,
) error {
	if len(deleting) == 0 {
		return nil
	}

	idArgs := make([]interface{}, 0, len(deleting)+1)
	idArgs = append(idArgs, projectID)
	idPlaceholders := make([]string, 0, len(deleting))
	idOnlyArgs := make([]interface{}, 0, len(deleting))
	idOnlyPlaceholders := make([]string, 0, len(deleting))
	nameArgs := make([]interface{}, 0, len(deleting)+1)
	nameArgs = append(nameArgs, projectID)
	namePlaceholders := make([]string, 0, len(deleting))
	for _, character := range deleting {
		idArgs = append(idArgs, character.ID)
		idPlaceholders = append(idPlaceholders, fmt.Sprintf("$%d", len(idArgs)))
		idOnlyArgs = append(idOnlyArgs, character.ID)
		idOnlyPlaceholders = append(idOnlyPlaceholders, fmt.Sprintf("$%d", len(idOnlyArgs)))
		nameArgs = append(nameArgs, character.Name)
		namePlaceholders = append(namePlaceholders, fmt.Sprintf("$%d", len(nameArgs)))
	}
	ids := strings.Join(idPlaceholders, ",")
	idsOnly := strings.Join(idOnlyPlaceholders, ",")
	names := strings.Join(namePlaceholders, ",")

	batch := &database.Batch{}
	batch.Queue(`DELETE FROM emotional_arc_entries WHERE character_id IN (`+idsOnly+`)`, idOnlyArgs...)
	batch.Queue(
		`DELETE FROM character_interactions
		 WHERE project_id=$1 AND (char_a_id IN (`+ids+`) OR char_b_id IN (`+ids+`))`,
		idArgs...,
	)
	batch.Queue(
		`DELETE FROM content_dependencies
		 WHERE project_id=$1 AND source_type='character' AND source_id IN (`+ids+`)`,
		idArgs...,
	)
	batch.Queue(
		`DELETE FROM graph_sync_log
		 WHERE project_id=$1 AND entity_type='character' AND entity_id IN (`+ids+`)`,
		idArgs...,
	)
	batch.Queue(
		`DELETE FROM entity_provenance
		 WHERE project_id=$1 AND entity_type='character' AND entity_name IN (`+names+`)`,
		nameArgs...,
	)
	batch.Queue(`DELETE FROM characters WHERE project_id=$1 AND id IN (`+ids+`)`, idArgs...)
	results := tx.SendBatch(ctx, batch)
	for index := 0; index < batch.Len(); index++ {
		if _, err := results.Exec(); err != nil {
			_ = results.Close()
			return fmt.Errorf("delete reference-derived character dependency %d: %w", index+1, err)
		}
	}
	if err := results.Close(); err != nil {
		return fmt.Errorf("close reference-derived character cleanup: %w", err)
	}
	return nil
}

// deleteReferenceDerivedCharactersTx removes only reference-analysis
// placeholders. Characters promoted into the generated book no longer carry
// source_ref_id and therefore remain untouched.
func deleteReferenceDerivedCharactersTx(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
	refIDs ...string,
) ([]referenceDerivedCharacter, error) {
	deleting, err := collectReferenceDerivedCharacters(ctx, tx, projectID, refIDs...)
	if err != nil {
		return nil, err
	}
	for start := 0; start < len(deleting); start += referenceDerivedCharacterCleanupBatchSize {
		end := min(len(deleting), start+referenceDerivedCharacterCleanupBatchSize)
		if err := deleteReferenceDerivedCharacterBatchTx(ctx, tx, projectID, deleting[start:end]); err != nil {
			return nil, err
		}
	}
	return deleting, nil
}
