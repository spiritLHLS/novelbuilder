package services

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
)

type blueprintImportStage struct {
	token          string
	projectID      string
	characters     int
	volumes        int
	outlines       int
	foreshadowings int
}

func (s *BlueprintService) stageBlueprintImport(
	ctx context.Context,
	projectID string,
	data *BlueprintExport,
) (*blueprintImportStage, error) {
	stage := &blueprintImportStage{
		token:          uuid.New().String(),
		projectID:      projectID,
		characters:     len(data.Characters),
		volumes:        len(data.Volumes),
		outlines:       len(data.ChapterOutlines),
		foreshadowings: len(data.Foreshadowings),
	}
	cleanupOnFailure := true
	defer func() {
		if cleanupOnFailure {
			cleanupCtx, cancel := backgroundWriteContextFrom(ctx)
			defer cancel()
			_ = s.cleanupBlueprintImportStage(cleanupCtx, stage)
		}
	}()

	characterRows := make([][]interface{}, 0, len(data.Characters))
	for index, character := range data.Characters {
		characterRows = append(characterRows, []interface{}{
			stage.token, index + 1, projectID, uuid.New().String(), character.Name,
			character.RoleType, character.Profile, character.CurrentState, character.VoiceCollection,
		})
	}
	if err := executeBulkValues(ctx, s.db,
		`INSERT INTO blueprint_import_character_staging
		 (stage_token,ordinal,project_id,character_id,name,role_type,profile,current_state,
		  voice_collection,created_at)`,
		characterRows, `,NOW()`, ``,
	); err != nil {
		return nil, fmt.Errorf("stage blueprint characters: %w", err)
	}

	volumeRows := make([][]interface{}, 0, len(data.Volumes))
	for index, volume := range data.Volumes {
		volumeRows = append(volumeRows, []interface{}{
			stage.token, index + 1, projectID, uuid.New().String(), volume.VolumeNum,
			volume.Title, volume.ChapterStart, volume.ChapterEnd,
		})
	}
	if err := executeBulkValues(ctx, s.db,
		`INSERT INTO blueprint_import_volume_staging
		 (stage_token,ordinal,project_id,volume_id,volume_num,title,chapter_start,chapter_end,created_at)`,
		volumeRows, `,NOW()`, ``,
	); err != nil {
		return nil, fmt.Errorf("stage blueprint volumes: %w", err)
	}

	outlineRows := make([][]interface{}, 0, len(data.ChapterOutlines))
	for index, outline := range data.ChapterOutlines {
		outlineRows = append(outlineRows, []interface{}{
			stage.token, index + 1, projectID, uuid.New().String(), outline.OrderNum,
			outline.Title, outline.Content, outline.TensionTarget,
		})
	}
	if err := executeBulkValues(ctx, s.db,
		`INSERT INTO blueprint_import_outline_staging
		 (stage_token,ordinal,project_id,outline_id,order_num,title,content,tension_target,created_at)`,
		outlineRows, `,NOW()`, ``,
	); err != nil {
		return nil, fmt.Errorf("stage blueprint chapter outlines: %w", err)
	}

	foreshadowRows := make([][]interface{}, 0, len(data.Foreshadowings))
	for index, item := range data.Foreshadowings {
		foreshadowRows = append(foreshadowRows, []interface{}{
			stage.token, index + 1, projectID, uuid.New().String(), item.Content,
			item.EmbedMethod, item.ResolveMethod, item.PlannedEmbedChapter,
			item.PlannedResolveChapter, item.Priority, database.TextArray(item.Tags),
			item.Origin, item.CrossVolume,
		})
	}
	if err := executeBulkValues(ctx, s.db,
		`INSERT INTO blueprint_import_foreshadowing_staging
		 (stage_token,ordinal,project_id,foreshadowing_id,content,embed_method,resolve_method,
		  planned_embed_chapter,planned_resolve_chapter,priority,tags,origin,cross_volume,created_at)`,
		foreshadowRows, `,NOW()`, ``,
	); err != nil {
		return nil, fmt.Errorf("stage blueprint foreshadowings: %w", err)
	}

	cleanupOnFailure = false
	return stage, nil
}

func verifyBlueprintImportStage(
	ctx context.Context,
	tx *database.Tx,
	stage *blueprintImportStage,
) error {
	if stage == nil || stage.token == "" || stage.projectID == "" {
		return fmt.Errorf("blueprint import stage is missing")
	}
	var characters, volumes, outlines, foreshadowings int
	if err := tx.QueryRow(ctx,
		`SELECT
		   (SELECT COUNT(*) FROM blueprint_import_character_staging
		     WHERE stage_token=$1 AND project_id=$2),
		   (SELECT COUNT(*) FROM blueprint_import_volume_staging
		     WHERE stage_token=$1 AND project_id=$2),
		   (SELECT COUNT(*) FROM blueprint_import_outline_staging
		     WHERE stage_token=$1 AND project_id=$2),
		   (SELECT COUNT(*) FROM blueprint_import_foreshadowing_staging
		     WHERE stage_token=$1 AND project_id=$2)`,
		stage.token, stage.projectID,
	).Scan(&characters, &volumes, &outlines, &foreshadowings); err != nil {
		return fmt.Errorf("verify blueprint import stage: %w", err)
	}
	if characters != stage.characters || volumes != stage.volumes ||
		outlines != stage.outlines || foreshadowings != stage.foreshadowings {
		return fmt.Errorf(
			"blueprint import stage is incomplete: characters=%d/%d volumes=%d/%d outlines=%d/%d foreshadowings=%d/%d",
			characters, stage.characters, volumes, stage.volumes,
			outlines, stage.outlines, foreshadowings, stage.foreshadowings,
		)
	}
	return nil
}

func publishBlueprintCharacters(
	ctx context.Context,
	tx *database.Tx,
	stage *blueprintImportStage,
) error {
	result, err := tx.Exec(ctx,
		`INSERT INTO characters
		 (id,project_id,name,role_type,profile,current_state,voice_collection,created_at,updated_at)
		 SELECT character_id,project_id,name,role_type,profile,current_state,voice_collection,NOW(),NOW()
		 FROM blueprint_import_character_staging
		 WHERE stage_token=$1 AND project_id=$2 ORDER BY ordinal`,
		stage.token, stage.projectID,
	)
	if err != nil {
		return fmt.Errorf("publish blueprint characters: %w", err)
	}
	if result.RowsAffected() != int64(stage.characters) {
		return fmt.Errorf("published %d blueprint characters, want %d", result.RowsAffected(), stage.characters)
	}
	return nil
}

func publishBlueprintVolumes(
	ctx context.Context,
	tx *database.Tx,
	stage *blueprintImportStage,
	blueprintID string,
) error {
	result, err := tx.Exec(ctx,
		`INSERT INTO volumes
		 (id,project_id,volume_num,title,blueprint_id,chapter_start,chapter_end,status,created_at,updated_at)
		 SELECT volume_id,project_id,volume_num,title,$3,chapter_start,chapter_end,'draft',NOW(),NOW()
		 FROM blueprint_import_volume_staging
		 WHERE stage_token=$1 AND project_id=$2 ORDER BY ordinal`,
		stage.token, stage.projectID, blueprintID,
	)
	if err != nil {
		return fmt.Errorf("publish blueprint volumes: %w", err)
	}
	if result.RowsAffected() != int64(stage.volumes) {
		return fmt.Errorf("published %d blueprint volumes, want %d", result.RowsAffected(), stage.volumes)
	}
	return nil
}

func publishBlueprintOutlines(
	ctx context.Context,
	tx *database.Tx,
	stage *blueprintImportStage,
) error {
	result, err := tx.Exec(ctx,
		`INSERT INTO outlines
		 (id,project_id,level,parent_id,source_ref_id,order_num,title,content,tension_target,created_at,updated_at)
		 SELECT outline_id,project_id,'chapter',NULL,NULL,order_num,title,content,tension_target,NOW(),NOW()
		 FROM blueprint_import_outline_staging
		 WHERE stage_token=$1 AND project_id=$2 ORDER BY ordinal`,
		stage.token, stage.projectID,
	)
	if err != nil {
		return fmt.Errorf("publish blueprint chapter outlines: %w", err)
	}
	if result.RowsAffected() != int64(stage.outlines) {
		return fmt.Errorf("published %d blueprint outlines, want %d", result.RowsAffected(), stage.outlines)
	}
	return nil
}

func publishBlueprintForeshadowings(
	ctx context.Context,
	tx *database.Tx,
	stage *blueprintImportStage,
) error {
	result, err := tx.Exec(ctx,
		`INSERT INTO foreshadowings
		 (id,project_id,content,embed_chapter_id,resolve_chapter_id,embed_method,resolve_method,
		  planned_embed_chapter,planned_resolve_chapter,priority,status,tags,origin,cross_volume,
		  created_at,updated_at)
		 SELECT foreshadowing_id,project_id,content,NULL,NULL,embed_method,resolve_method,
		        planned_embed_chapter,planned_resolve_chapter,priority,'planned',tags,origin,cross_volume,
		        NOW(),NOW()
		 FROM blueprint_import_foreshadowing_staging
		 WHERE stage_token=$1 AND project_id=$2 ORDER BY ordinal`,
		stage.token, stage.projectID,
	)
	if err != nil {
		return fmt.Errorf("publish blueprint foreshadowings: %w", err)
	}
	if result.RowsAffected() != int64(stage.foreshadowings) {
		return fmt.Errorf("published %d blueprint foreshadowings, want %d", result.RowsAffected(), stage.foreshadowings)
	}
	return nil
}

func (s *BlueprintService) cleanupBlueprintImportStage(
	ctx context.Context,
	stage *blueprintImportStage,
) error {
	if stage == nil || stage.token == "" || stage.projectID == "" {
		return nil
	}
	tables := []string{
		"blueprint_import_character_staging",
		"blueprint_import_volume_staging",
		"blueprint_import_outline_staging",
		"blueprint_import_foreshadowing_staging",
	}
	var cleanupErr error
	for _, table := range tables {
		if _, err := s.db.Exec(ctx,
			"DELETE FROM "+table+" WHERE stage_token=$1 AND project_id=$2",
			stage.token, stage.projectID,
		); err != nil {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("cleanup %s: %w", table, err))
		}
	}
	return cleanupErr
}

func clearBlueprintReplacementDependenciesTx(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
) error {
	statements := []string{
		`DELETE FROM subplot_checkpoints WHERE subplot_id IN (
		   SELECT id FROM subplots WHERE project_id=$1
		 )`,
		`DELETE FROM subplots WHERE project_id=$1`,
		`DELETE FROM emotional_arc_entries WHERE project_id=$1`,
		`DELETE FROM character_interactions WHERE project_id=$1`,
		`DELETE FROM content_dependencies WHERE project_id=$1`,
		`DELETE FROM entity_provenance
		 WHERE project_id=$1 AND entity_type IN ('character','foreshadowing','outline','subplot')`,
		`DELETE FROM blueprint_generation_checkpoints WHERE project_id=$1`,
	}
	for _, statement := range statements {
		if _, err := tx.Exec(ctx, statement, projectID); err != nil {
			return fmt.Errorf("clear blueprint replacement dependencies: %w", err)
		}
	}
	return nil
}
