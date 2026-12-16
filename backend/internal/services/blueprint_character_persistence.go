package services

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
)

// persistGeneratedBlueprintCharacters preserves user-owned canonical rows but
// promotes same-name reference-analysis placeholders to canonical blueprint
// characters. The existing set is loaded once and all writes stay bounded.
func persistGeneratedBlueprintCharacters(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
	characters []generatedBlueprintCharacter,
) error {
	rows, err := tx.Query(ctx,
		`SELECT name, COALESCE(profile,'{}') FROM characters WHERE project_id=$1`, projectID)
	if err != nil {
		return fmt.Errorf("load existing characters: %w", err)
	}
	type existingCharacter struct {
		name    string
		profile json.RawMessage
	}
	existing := make(map[string]existingCharacter, len(characters))
	for rows.Next() {
		var name string
		var profile json.RawMessage
		if err := rows.Scan(&name, rawJSONScanner{dst: &profile}); err != nil {
			rows.Close()
			return fmt.Errorf("scan existing character: %w", err)
		}
		existing[strings.ToLower(strings.TrimSpace(name))] = existingCharacter{
			name: name, profile: profile,
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate existing characters: %w", err)
	}
	rows.Close()

	writeRows := make([][]interface{}, 0, len(characters))
	promotedNames := make([]string, 0, len(characters))
	for _, character := range characters {
		key := strings.ToLower(strings.TrimSpace(character.Name))
		if current, found := existing[key]; found {
			if !characterImportedFromReference(current.profile) {
				continue
			}
			character.Name = current.name
			promotedNames = append(promotedNames, current.name)
		}
		writeRows = append(writeRows, []interface{}{
			uuid.NewString(), projectID, character.Name, character.RoleType, character.Profile,
		})
	}

	if len(promotedNames) > 0 {
		args := make([]interface{}, 0, len(promotedNames)+1)
		args = append(args, projectID)
		placeholders := make([]string, 0, len(promotedNames))
		for _, name := range promotedNames {
			args = append(args, name)
			placeholders = append(placeholders, fmt.Sprintf("$%d", len(args)))
		}
		nameList := strings.Join(placeholders, ",")
		if _, err := tx.Exec(ctx, fmt.Sprintf(
			`DELETE FROM character_interactions
			 WHERE project_id=$1 AND (
			   char_a_id IN (SELECT id FROM characters WHERE project_id=$1 AND name IN (%s))
			   OR char_b_id IN (SELECT id FROM characters WHERE project_id=$1 AND name IN (%s))
			 )`, nameList, nameList), args...); err != nil {
			return fmt.Errorf("clear promoted reference relationships: %w", err)
		}
	}

	if err := executeBulkValues(ctx, tx,
		`INSERT INTO characters (id,project_id,name,role_type,profile,created_at,updated_at)`,
		writeRows, `,NOW(),NOW()`, `ON CONFLICT (project_id,name) DO UPDATE SET
		 role_type=EXCLUDED.role_type,
		 profile=EXCLUDED.profile,
		 current_state='{}',
		 voice_collection='',
		 updated_at=NOW()`,
	); err != nil {
		return err
	}
	return nil
}
