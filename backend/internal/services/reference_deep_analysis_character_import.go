package services

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
)

func (s *ReferenceDeepAnalysisService) replaceReferenceAnalysisCharacters(
	ctx context.Context,
	projectID, refID string,
	importCharacters bool,
	characters []map[string]interface{},
	firstAppearances map[string]int,
) error {
	return s.replaceReferenceAnalysisCharactersForImport(
		ctx, nil, projectID, refID, importCharacters, characters, firstAppearances,
	)
}

type referenceAnalysisCharacterImport struct {
	Name     string
	RoleType string
	Profile  json.RawMessage
}

type referenceAnalysisInteractionImport struct {
	CharA        string
	CharB        string
	Relationship string
	FirstChapter int
}

func (s *ReferenceDeepAnalysisService) replaceReferenceAnalysisCharactersForImport(
	ctx context.Context,
	owner *referenceAnalysisImportOwner,
	projectID, refID string,
	importCharacters bool,
	characters []map[string]interface{},
	firstAppearances map[string]int,
) error {
	deleted, err := s.deleteReferenceAnalysisCharactersInBatches(ctx, owner, projectID, refID)
	if err != nil {
		return err
	}
	if !importCharacters || len(characters) == 0 {
		return nil
	}

	deletedDisplayNames := make(map[string]string, len(deleted))
	for _, character := range deleted {
		deletedDisplayNames[referenceImportNameKey(character.Name)] = character.Name
	}
	rows, err := s.db.Query(ctx, `SELECT name FROM characters WHERE project_id=$1`, projectID)
	if err != nil {
		return fmt.Errorf("load canonical characters before reference import: %w", err)
	}
	defer rows.Close()
	existingNames := make(map[string]struct{})
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return fmt.Errorf("scan canonical character before reference import: %w", err)
		}
		existingNames[referenceImportNameKey(name)] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate canonical characters before reference import: %w", err)
	}

	pending := make([]referenceAnalysisCharacterImport, 0, len(characters))
	seen := make(map[string]struct{}, len(characters))
	for _, character := range characters {
		name, _ := character["name"].(string)
		name = strings.TrimSpace(name)
		nameKey := referenceImportNameKey(name)
		if nameKey == "" {
			continue
		}
		if _, duplicate := seen[nameKey]; duplicate {
			continue
		}
		seen[nameKey] = struct{}{}
		if _, canonicalConflict := existingNames[nameKey]; canonicalConflict {
			// A current-book character or a placeholder owned by another
			// reference has authority over this shared display name.
			continue
		}
		if established := deletedDisplayNames[nameKey]; established != "" {
			name = established
		}

		roleType, _ := character["role"].(string)
		if strings.TrimSpace(roleType) == "" {
			roleType = "other"
		}
		description, _ := character["description"].(string)
		motivation, _ := character["motivation"].(string)
		growthArc, _ := character["growth_arc"].(string)
		relationships := map[string]string{}
		if items, ok := character["relationships"].([]interface{}); ok {
			for _, item := range items {
				relationship, ok := item.(map[string]interface{})
				if !ok {
					continue
				}
				target := strings.TrimSpace(fmt.Sprint(relationship["name"]))
				if target != "" {
					relationships[target] = strings.TrimSpace(fmt.Sprint(relationship["description"]))
				}
			}
		}
		profile, err := json.Marshal(map[string]interface{}{
			"backstory":                description,
			"personality_traits":       referenceImportStringSlice(character["traits"]),
			"motivation":               motivation,
			"growth_arc":               growthArc,
			"relationships":            relationships,
			"first_appearance_chapter": firstAppearances[nameKey],
			"source_ref_id":            refID,
			"imported_from":            "reference_analysis",
		})
		if err != nil {
			return fmt.Errorf("encode imported character %q profile: %w", name, err)
		}
		pending = append(pending, referenceAnalysisCharacterImport{
			Name: name, RoleType: normalizeRole(roleType), Profile: profile,
		})
	}
	for start := 0; start < len(pending); start += referenceAnalysisImportWriteBatchSize {
		end := min(len(pending), start+referenceAnalysisImportWriteBatchSize)
		batchRows := pending[start:end]
		if err := s.withReferenceAnalysisImportMutation(ctx, projectID, owner, "import reference character batch", func(tx *database.Tx) error {
			batch := &database.Batch{}
			for _, item := range batchRows {
				batch.Queue(
					`INSERT INTO characters (id,project_id,name,role_type,profile,created_at,updated_at)
					 VALUES ($1,$2,$3,$4,$5,NOW(),NOW())
					 ON CONFLICT (project_id,name) DO NOTHING`,
					uuid.NewString(), projectID, item.Name, item.RoleType, item.Profile,
				)
			}
			return executeReferenceImportBatch(ctx, tx, batch, "import characters")
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *ReferenceDeepAnalysisService) deleteReferenceAnalysisCharactersInBatches(
	ctx context.Context,
	owner *referenceAnalysisImportOwner,
	projectID, refID string,
) ([]referenceDerivedCharacter, error) {
	deleting, err := collectReferenceDerivedCharacters(ctx, s.db, projectID, refID)
	if err != nil {
		return nil, err
	}
	for start := 0; start < len(deleting); start += referenceDerivedCharacterCleanupBatchSize {
		end := min(len(deleting), start+referenceDerivedCharacterCleanupBatchSize)
		batchRows := deleting[start:end]
		if err := s.withReferenceAnalysisImportMutation(ctx, projectID, owner, "clear reference character batch", func(tx *database.Tx) error {
			return deleteReferenceDerivedCharacterBatchTx(ctx, tx, projectID, batchRows)
		}); err != nil {
			return nil, err
		}
	}
	return deleting, nil
}

func (s *ReferenceDeepAnalysisService) replaceReferenceAnalysisInteractionsForImport(
	ctx context.Context,
	owner *referenceAnalysisImportOwner,
	projectID string,
	interactions []referenceAnalysisInteractionImport,
) error {
	if len(interactions) == 0 {
		return nil
	}
	sort.Slice(interactions, func(i, j int) bool {
		if interactions[i].CharA == interactions[j].CharA {
			return interactions[i].CharB < interactions[j].CharB
		}
		return interactions[i].CharA < interactions[j].CharA
	})
	for start := 0; start < len(interactions); start += referenceAnalysisImportWriteBatchSize {
		end := min(len(interactions), start+referenceAnalysisImportWriteBatchSize)
		batchRows := interactions[start:end]
		if err := s.withReferenceAnalysisImportMutation(ctx, projectID, owner, "import reference interaction batch", func(tx *database.Tx) error {
			batch := &database.Batch{}
			emptyInfo := json.RawMessage(`[]`)
			for _, item := range batchRows {
				batch.Queue(
					`INSERT INTO character_interactions
						    (id, project_id, char_a_id, char_b_id, first_meet_chapter, relationship, info_known_by_a, info_known_by_b, notes, created_at, updated_at)
						 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, NOW(), NOW())
						 ON CONFLICT (project_id, char_a_id, char_b_id) DO UPDATE SET
						   first_meet_chapter = COALESCE(LEAST(character_interactions.first_meet_chapter, EXCLUDED.first_meet_chapter), character_interactions.first_meet_chapter, EXCLUDED.first_meet_chapter),
						   relationship = CASE
						       WHEN character_interactions.relationship = '' THEN EXCLUDED.relationship
						       WHEN EXCLUDED.relationship = '' OR position(EXCLUDED.relationship in character_interactions.relationship) > 0 THEN character_interactions.relationship
						       ELSE character_interactions.relationship || ' / ' || EXCLUDED.relationship
						   END,
						   notes = CASE WHEN character_interactions.notes = '' THEN EXCLUDED.notes ELSE character_interactions.notes END,
						   updated_at = NOW()`,
					uuid.NewString(), projectID, item.CharA, item.CharB, item.FirstChapter, item.Relationship,
					emptyInfo, emptyInfo, "reference_analysis",
				)
			}
			return executeReferenceImportBatch(ctx, tx, batch, "import character interactions")
		}); err != nil {
			return err
		}
	}
	return nil
}
