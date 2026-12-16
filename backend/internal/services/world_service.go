package services

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/gateway"
	"github.com/novelbuilder/backend/internal/models"
	"go.uber.org/zap"
)

// ============================================================
// World Bible Service
// ============================================================

var (
	ErrInvalidWorldData  = errors.New("invalid world data")
	ErrWorldDataNotFound = errors.New("world data not found")
	ErrWorldDataConflict = errors.New("world data already exists")
	ErrWorldDataBusy     = errors.New("world data mutation is busy")
)

const maxWorldJSONBytes = 10 << 20

// WorldBibleImportMaxBytes covers the world object plus all three independent
// constitution arrays, each of which may legitimately approach 10 MiB.
func WorldBibleImportMaxBytes() int64 {
	return 48 << 20
}

type WorldBibleService struct {
	db     *database.DB
	ai     *gateway.AIGateway
	logger *zap.Logger
}

func NewWorldBibleService(db *database.DB, ai *gateway.AIGateway, logger *zap.Logger) *WorldBibleService {
	return &WorldBibleService{db: db, ai: ai, logger: logger}
}

func (s *WorldBibleService) Get(ctx context.Context, projectID string) (*models.WorldBible, error) {
	var wb models.WorldBible
	err := s.db.QueryRow(ctx,
		`SELECT id, project_id, content, migration_source, version, created_at, updated_at
		 FROM world_bibles WHERE project_id = $1 ORDER BY created_at DESC LIMIT 1`,
		projectID).Scan(&wb.ID, &wb.ProjectID, rawJSONScanner{dst: &wb.Content}, &wb.MigrationSource,
		&wb.Version, &wb.CreatedAt, &wb.UpdatedAt)
	if errors.Is(err, database.ErrNoRows) {
		return nil, nil
	}
	return &wb, err
}

func (s *WorldBibleService) Update(ctx context.Context, projectID string, content json.RawMessage) (*models.WorldBible, error) {
	content, err := normalizeWorldJSONObject(content, "world bible")
	if err != nil {
		return nil, err
	}
	rollbackPlan, err := loadProjectSettlementRollbackPlan(ctx, s.db, projectID)
	if err != nil {
		return nil, err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin world bible update: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := prepareWorldMutationTx(ctx, tx, projectID, rollbackPlan); err != nil {
		return nil, err
	}
	var wb models.WorldBible
	err = tx.QueryRow(ctx,
		`INSERT INTO world_bibles (id, project_id, content, version, created_at, updated_at)
		 VALUES ($1, $2, $3, 1, NOW(), NOW())
		 ON CONFLICT (project_id) DO UPDATE
		     SET content = EXCLUDED.content,
		         migration_source = NULL,
		         reference_sources = '{}',
		         version = world_bibles.version + 1,
		         updated_at = NOW()
		 RETURNING id, project_id, content, migration_source, version, created_at, updated_at`,
		uuid.New().String(), projectID, content).Scan(&wb.ID, &wb.ProjectID, rawJSONScanner{dst: &wb.Content}, &wb.MigrationSource,
		&wb.Version, &wb.CreatedAt, &wb.UpdatedAt)
	if err != nil {
		return nil, err
	}
	if _, err := queueProjectRAGRebuildAfterMutation(ctx, tx, projectID); err != nil {
		return nil, fmt.Errorf("queue RAG rebuild after world bible update: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit world bible update: %w", err)
	}
	return &wb, nil
}

// WorldBibleBundle is the JSON structure used for import/export.
type WorldBibleBundle struct {
	Version      string              `json:"version"`
	Type         string              `json:"type"`
	ExportedAt   time.Time           `json:"exported_at"`
	WorldBible   json.RawMessage     `json:"world_bible,omitempty"`
	Constitution *ConstitutionBundle `json:"constitution,omitempty"`
}

type ConstitutionBundle struct {
	ImmutableRules   json.RawMessage `json:"immutable_rules"`
	MutableRules     json.RawMessage `json:"mutable_rules"`
	ForbiddenAnchors json.RawMessage `json:"forbidden_anchors"`
}

// Export returns a JSON bundle containing the world bible and constitution for the project.
func (s *WorldBibleService) Export(ctx context.Context, projectID string) (*WorldBibleBundle, error) {
	wb, err := s.Get(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("export world bible: %w", err)
	}
	wbc, err := s.GetConstitution(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("export world constitution: %w", err)
	}

	bundle := &WorldBibleBundle{
		Version:    "1.0",
		Type:       "world_bible_bundle",
		ExportedAt: time.Now(),
	}
	if wb != nil {
		bundle.WorldBible = wb.Content
	}
	if wbc != nil {
		bundle.Constitution = &ConstitutionBundle{
			ImmutableRules:   wbc.ImmutableRules,
			MutableRules:     wbc.MutableRules,
			ForbiddenAnchors: wbc.ForbiddenAnchors,
		}
	}
	return bundle, nil
}

// Import overwrites the project's world bible and constitution with the given bundle.
// World bible content: fully replaced by the imported data.
// Constitution: fully replaced if present in the bundle.
func (s *WorldBibleService) Import(ctx context.Context, projectID string, bundle *WorldBibleBundle) error {
	if bundle == nil {
		return fmt.Errorf("%w: world bible bundle is required", ErrInvalidWorldData)
	}
	bundle.Version = strings.TrimSpace(bundle.Version)
	if bundle.Version != "1.0" {
		return fmt.Errorf("%w: unsupported bundle version %q", ErrInvalidWorldData, bundle.Version)
	}
	if bundle.Type != "world_bible_bundle" {
		return fmt.Errorf("%w: invalid bundle type %q", ErrInvalidWorldData, bundle.Type)
	}

	hasWorldBible := len(bytes.TrimSpace(bundle.WorldBible)) > 0
	if hasWorldBible {
		var err error
		bundle.WorldBible, err = normalizeWorldJSONObject(bundle.WorldBible, "world_bible")
		if err != nil {
			return err
		}
	}

	var immutable, mutable, forbidden json.RawMessage
	if bundle.Constitution != nil {
		immutable = bundle.Constitution.ImmutableRules
		if len(immutable) == 0 {
			immutable = json.RawMessage(`[]`)
		}
		mutable = bundle.Constitution.MutableRules
		if len(mutable) == 0 {
			mutable = json.RawMessage(`[]`)
		}
		forbidden = bundle.Constitution.ForbiddenAnchors
		if len(forbidden) == 0 {
			forbidden = json.RawMessage(`[]`)
		}
		var err error
		if immutable, err = normalizeConstitutionRules(immutable, "immutable_rules"); err != nil {
			return err
		}
		if mutable, err = normalizeConstitutionRules(mutable, "mutable_rules"); err != nil {
			return err
		}
		if forbidden, err = normalizeForbiddenAnchors(forbidden); err != nil {
			return err
		}
	}
	if !hasWorldBible && bundle.Constitution == nil {
		return fmt.Errorf("%w: world bible bundle contains no importable state", ErrInvalidWorldData)
	}
	rollbackPlan, err := loadProjectSettlementRollbackPlan(ctx, s.db, projectID)
	if err != nil {
		return err
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin world bible import: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := prepareWorldMutationTx(ctx, tx, projectID, rollbackPlan); err != nil {
		return err
	}
	if hasWorldBible {
		if _, err := tx.Exec(ctx,
			`INSERT INTO world_bibles (id, project_id, content, version, created_at, updated_at)
			 VALUES ($1,$2,$3,1,NOW(),NOW())
			 ON CONFLICT (project_id) DO UPDATE SET
			   content=EXCLUDED.content, migration_source=NULL, reference_sources='{}',
			   version=world_bibles.version+1, updated_at=NOW()`,
			uuid.New().String(), projectID, bundle.WorldBible); err != nil {
			return fmt.Errorf("import world bible: %w", err)
		}
	}
	if bundle.Constitution != nil {
		if _, err := tx.Exec(ctx,
			`INSERT INTO world_bible_constitutions
			 (id, project_id, immutable_rules, mutable_rules, forbidden_anchors, version, created_at, updated_at)
			 VALUES ($1,$2,$3,$4,$5,1,NOW(),NOW())
			 ON CONFLICT (project_id) DO UPDATE SET
			   immutable_rules=EXCLUDED.immutable_rules,
			   mutable_rules=EXCLUDED.mutable_rules,
			   forbidden_anchors=EXCLUDED.forbidden_anchors,
			   reference_sources='{}',
			   version=world_bible_constitutions.version+1,
			   updated_at=NOW()`,
			uuid.New().String(), projectID, immutable, mutable, forbidden); err != nil {
			return fmt.Errorf("import constitution: %w", err)
		}
	}
	if _, err := queueProjectRAGRebuildAfterMutation(ctx, tx, projectID); err != nil {
		return fmt.Errorf("queue RAG rebuild after world bible import: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit world bible import: %w", err)
	}
	return nil
}

func (s *WorldBibleService) GetConstitution(ctx context.Context, projectID string) (*models.WorldBibleConstitution, error) {
	var wbc models.WorldBibleConstitution
	err := s.db.QueryRow(ctx,
		`SELECT id, project_id, immutable_rules, mutable_rules, forbidden_anchors, version, created_at, updated_at
		 FROM world_bible_constitutions WHERE project_id = $1 ORDER BY created_at DESC LIMIT 1`,
		projectID).Scan(&wbc.ID, &wbc.ProjectID,
		rawJSONScanner{dst: &wbc.ImmutableRules},
		rawJSONScanner{dst: &wbc.MutableRules},
		rawJSONScanner{dst: &wbc.ForbiddenAnchors},
		&wbc.Version, &wbc.CreatedAt, &wbc.UpdatedAt)
	if errors.Is(err, database.ErrNoRows) {
		return nil, nil
	}
	return &wbc, err
}

func (s *WorldBibleService) UpdateConstitution(ctx context.Context, projectID string, immutable, mutable, forbidden json.RawMessage) (*models.WorldBibleConstitution, error) {
	var err error
	if immutable, err = normalizeConstitutionRules(immutable, "immutable_rules"); err != nil {
		return nil, err
	}
	if mutable, err = normalizeConstitutionRules(mutable, "mutable_rules"); err != nil {
		return nil, err
	}
	if forbidden, err = normalizeForbiddenAnchors(forbidden); err != nil {
		return nil, err
	}
	rollbackPlan, err := loadProjectSettlementRollbackPlan(ctx, s.db, projectID)
	if err != nil {
		return nil, err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin constitution update: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := prepareWorldMutationTx(ctx, tx, projectID, rollbackPlan); err != nil {
		return nil, err
	}
	var wbc models.WorldBibleConstitution
	// Atomic UPSERT: relies on the project_id unique index created by GORM AutoMigrate.
	err = tx.QueryRow(ctx,
		`INSERT INTO world_bible_constitutions (id, project_id, immutable_rules, mutable_rules, forbidden_anchors, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, NOW(), NOW())
		 ON CONFLICT (project_id) DO UPDATE SET
		     immutable_rules  = EXCLUDED.immutable_rules,
		     mutable_rules    = EXCLUDED.mutable_rules,
		     forbidden_anchors = EXCLUDED.forbidden_anchors,
		     reference_sources = '{}',
		     version          = world_bible_constitutions.version + 1,
		     updated_at       = NOW()
		 RETURNING id, project_id, immutable_rules, mutable_rules, forbidden_anchors, version, created_at, updated_at`,
		uuid.New().String(), projectID, immutable, mutable, forbidden).Scan(&wbc.ID, &wbc.ProjectID,
		rawJSONScanner{dst: &wbc.ImmutableRules},
		rawJSONScanner{dst: &wbc.MutableRules},
		rawJSONScanner{dst: &wbc.ForbiddenAnchors},
		&wbc.Version, &wbc.CreatedAt, &wbc.UpdatedAt)
	if err != nil {
		return nil, err
	}
	if _, err := queueProjectRAGRebuildAfterMutation(ctx, tx, projectID); err != nil {
		return nil, fmt.Errorf("queue RAG rebuild after constitution update: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit constitution update: %w", err)
	}
	return &wbc, nil
}

// ============================================================
// Character Service
// ============================================================

type CharacterService struct {
	db     *database.DB
	ai     *gateway.AIGateway
	logger *zap.Logger
}

func NewCharacterService(db *database.DB, ai *gateway.AIGateway, logger *zap.Logger) *CharacterService {
	return &CharacterService{db: db, ai: ai, logger: logger}
}

func (s *CharacterService) List(ctx context.Context, projectID string) ([]models.Character, error) {
	rows, err := s.db.Query(ctx,
		`SELECT id, project_id, name, role_type, profile, COALESCE(current_state, '{}'), COALESCE(voice_collection, ''), created_at, updated_at
		 FROM characters WHERE project_id = $1 ORDER BY created_at, id`,
		projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	chars := make([]models.Character, 0)
	for rows.Next() {
		var c models.Character
		if err := rows.Scan(&c.ID, &c.ProjectID, &c.Name, &c.RoleType,
			rawJSONScanner{dst: &c.Profile},
			rawJSONScanner{dst: &c.CurrentState},
			&c.VoiceCollection, &c.CreatedAt, &c.UpdatedAt); err != nil {
			return nil, err
		}
		chars = append(chars, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list characters rows: %w", err)
	}
	return chars, nil
}

func (s *CharacterService) Get(ctx context.Context, id string) (*models.Character, error) {
	var c models.Character
	err := s.db.QueryRow(ctx,
		`SELECT id, project_id, name, role_type, profile, COALESCE(current_state, '{}'), COALESCE(voice_collection, ''), created_at, updated_at
		 FROM characters WHERE id = $1`, id).Scan(
		&c.ID, &c.ProjectID, &c.Name, &c.RoleType,
		rawJSONScanner{dst: &c.Profile},
		rawJSONScanner{dst: &c.CurrentState},
		&c.VoiceCollection, &c.CreatedAt, &c.UpdatedAt)
	if err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &c, nil
}

func (s *CharacterService) Create(ctx context.Context, projectID string, name, roleType string, profile json.RawMessage) (*models.Character, error) {
	name, roleType, profile, err := normalizeCharacterInput(name, roleType, profile)
	if err != nil {
		return nil, err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return nil, err
	}
	var c models.Character
	err = tx.QueryRow(ctx,
		`INSERT INTO characters (id, project_id, name, role_type, profile, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, NOW(), NOW())
		 RETURNING id, project_id, name, role_type, profile, current_state, COALESCE(voice_collection, ''), created_at, updated_at`,
		uuid.New().String(), projectID, name, roleType, profile).Scan(
		&c.ID, &c.ProjectID, &c.Name, &c.RoleType,
		rawJSONScanner{dst: &c.Profile},
		rawJSONScanner{dst: &c.CurrentState},
		&c.VoiceCollection, &c.CreatedAt, &c.UpdatedAt)
	if err != nil {
		return nil, normalizeWorldWriteError(err)
	}
	if err := invalidateProjectNarrativeReviews(ctx, tx, projectID); err != nil {
		return nil, fmt.Errorf("invalidate long-term reviews: %w", err)
	}
	if _, err := queueProjectRAGRebuildAfterMutation(ctx, tx, projectID); err != nil {
		return nil, fmt.Errorf("queue RAG rebuild after character creation: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, normalizeWorldWriteError(err)
	}
	return &c, nil
}

func (s *CharacterService) Update(ctx context.Context, id string, name, roleType string, profile json.RawMessage) (*models.Character, error) {
	name, roleType, profile, err := normalizeCharacterInput(name, roleType, profile)
	if err != nil {
		return nil, err
	}
	var projectID string
	if err := s.db.QueryRow(ctx, `SELECT project_id FROM characters WHERE id=$1`, id).Scan(&projectID); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return nil, ErrWorldDataNotFound
		}
		return nil, err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return nil, err
	}
	var c models.Character
	err = tx.QueryRow(ctx,
		`UPDATE characters SET name = $1, role_type = $2, profile = $3, updated_at=NOW()
		 WHERE id = $4 AND project_id=$5
		 RETURNING id, project_id, name, role_type, profile, COALESCE(current_state, '{}'), COALESCE(voice_collection, ''), created_at, updated_at`,
		name, roleType, profile, id, projectID).Scan(
		&c.ID, &c.ProjectID, &c.Name, &c.RoleType,
		rawJSONScanner{dst: &c.Profile},
		rawJSONScanner{dst: &c.CurrentState},
		&c.VoiceCollection, &c.CreatedAt, &c.UpdatedAt)
	if errors.Is(err, database.ErrNoRows) {
		return nil, ErrWorldDataNotFound
	}
	if err != nil {
		return nil, normalizeWorldWriteError(err)
	}
	if err := invalidateProjectNarrativeReviews(ctx, tx, c.ProjectID); err != nil {
		return nil, fmt.Errorf("invalidate long-term reviews: %w", err)
	}
	if _, err := queueProjectRAGRebuildAfterMutation(ctx, tx, c.ProjectID); err != nil {
		return nil, fmt.Errorf("queue RAG rebuild after character update: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, normalizeWorldWriteError(err)
	}
	return &c, nil
}

func (s *CharacterService) Delete(ctx context.Context, id string) (string, error) {
	var projectID string
	if err := s.db.QueryRow(ctx, `SELECT project_id FROM characters WHERE id=$1`, id).Scan(&projectID); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return "", ErrWorldDataNotFound
		}
		return "", err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return "", err
	}
	var name string
	if err := tx.QueryRow(ctx,
		`SELECT name FROM characters WHERE id=$1 AND project_id=$2 FOR UPDATE`, id, projectID,
	).Scan(&name); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return "", ErrWorldDataNotFound
		}
		return "", err
	}
	batch := &database.Batch{}
	batch.Queue(`DELETE FROM emotional_arc_entries WHERE character_id=$1`, id)
	batch.Queue(`DELETE FROM character_interactions WHERE char_a_id=$1 OR char_b_id=$1`, id)
	batch.Queue(`DELETE FROM content_dependencies WHERE source_type='character' AND source_id=$1`, id)
	batch.Queue(`DELETE FROM graph_sync_log WHERE entity_type='character' AND entity_id=$1`, id)
	batch.Queue(`DELETE FROM entity_provenance WHERE project_id=$1 AND entity_type='character' AND entity_name=$2`, projectID, name)
	batch.Queue(`DELETE FROM characters WHERE id=$1`, id)
	results := tx.SendBatch(ctx, batch)
	for i := 0; i < batch.Len(); i++ {
		if _, err := results.Exec(); err != nil {
			_ = results.Close()
			return "", fmt.Errorf("delete character dependency %d: %w", i+1, err)
		}
	}
	if err := results.Close(); err != nil {
		return "", err
	}
	if err := invalidateProjectNarrativeReviews(ctx, tx, projectID); err != nil {
		return "", fmt.Errorf("invalidate long-term reviews: %w", err)
	}
	if _, err := queueProjectRAGRebuildAfterMutation(ctx, tx, projectID); err != nil {
		return "", fmt.Errorf("queue RAG rebuild after character deletion: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	return projectID, nil
}

// ============================================================
// Foreshadowing Service
// ============================================================

type ForeshadowingService struct {
	db     *database.DB
	logger *zap.Logger
}

func NewForeshadowingService(db *database.DB, logger *zap.Logger) *ForeshadowingService {
	return &ForeshadowingService{db: db, logger: logger}
}

func (s *ForeshadowingService) List(ctx context.Context, projectID string) ([]models.Foreshadowing, error) {
	rows, err := s.db.Query(ctx,
		`SELECT id, project_id, content, embed_chapter_id, resolve_chapter_id,
		        COALESCE(embed_method, ''), COALESCE(resolve_method, ''),
		        COALESCE(planned_embed_chapter, 0), COALESCE(planned_resolve_chapter, 0),
		        priority, status, COALESCE(tags, '{}'),
		        COALESCE(origin, 'manual'), COALESCE(cross_volume, false),
		        created_at, updated_at
			 FROM foreshadowings WHERE project_id = $1
			   AND COALESCE(origin, 'manual') <> 'reference_analysis'
		 ORDER BY priority DESC, planned_embed_chapter, planned_resolve_chapter, content, id`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	list := make([]models.Foreshadowing, 0)
	for rows.Next() {
		var f models.Foreshadowing
		var tags database.TextArray
		if err := rows.Scan(&f.ID, &f.ProjectID, &f.Content, &f.EmbedChapterID, &f.ResolveChapterID,
			&f.EmbedMethod, &f.ResolveMethod, &f.PlannedEmbedChapter, &f.PlannedResolveChapter,
			&f.Priority, &f.Status, &tags,
			&f.Origin, &f.CrossVolume,
			&f.CreatedAt, &f.UpdatedAt); err != nil {
			return nil, err
		}
		f.Tags = append([]string(nil), tags...)
		list = append(list, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list foreshadowings rows: %w", err)
	}
	return list, nil
}

func (s *ForeshadowingService) Create(ctx context.Context, projectID, content, embedMethod string, tags []string, priority, plannedEmbedChapter, plannedResolveChapter int) (*models.Foreshadowing, error) {
	content, embedMethod, tags, priority, err := normalizeForeshadowingInput(
		content, embedMethod, tags, priority, plannedEmbedChapter, plannedResolveChapter,
	)
	if err != nil {
		return nil, err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return nil, err
	}
	var f models.Foreshadowing
	var scannedTags database.TextArray
	err = tx.QueryRow(ctx,
		`INSERT INTO foreshadowings (id, project_id, content, embed_method, tags, priority, planned_embed_chapter, planned_resolve_chapter, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, NOW(), NOW())
		 RETURNING id, project_id, content, embed_chapter_id, resolve_chapter_id,
		           COALESCE(embed_method, ''), COALESCE(resolve_method, ''),
		           COALESCE(planned_embed_chapter, 0), COALESCE(planned_resolve_chapter, 0),
		           priority, status, COALESCE(tags, '{}'),
		           COALESCE(origin, 'manual'), COALESCE(cross_volume, false),
		           created_at, updated_at`,
		uuid.New().String(), projectID, content, embedMethod, database.TextArray(tags), priority, plannedEmbedChapter, plannedResolveChapter).Scan(
		&f.ID, &f.ProjectID, &f.Content, &f.EmbedChapterID, &f.ResolveChapterID,
		&f.EmbedMethod, &f.ResolveMethod, &f.PlannedEmbedChapter, &f.PlannedResolveChapter,
		&f.Priority, &f.Status, &scannedTags,
		&f.Origin, &f.CrossVolume,
		&f.CreatedAt, &f.UpdatedAt)
	if err != nil {
		return nil, normalizeWorldWriteError(err)
	}
	if err := invalidateProjectNarrativeReviews(ctx, tx, projectID); err != nil {
		return nil, fmt.Errorf("invalidate long-term reviews: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, normalizeWorldWriteError(err)
	}
	f.Tags = append([]string(nil), scannedTags...)
	return &f, nil
}

func (s *ForeshadowingService) UpdateStatus(ctx context.Context, id, status string) (string, error) {
	status, err := normalizeForeshadowingStatus(status)
	if err != nil {
		return "", err
	}
	var projectID string
	if err := s.db.QueryRow(ctx, `SELECT project_id FROM foreshadowings WHERE id=$1`, id).Scan(&projectID); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return "", ErrWorldDataNotFound
		}
		return "", err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return "", err
	}
	err = tx.QueryRow(ctx,
		`UPDATE foreshadowings
		 SET status=$1::text,
		     origin=CASE WHEN origin='auto_extracted' THEN 'manual' ELSE origin END,
		     embed_chapter_id=CASE WHEN $1::text='planned' THEN NULL ELSE embed_chapter_id END,
		     resolve_chapter_id=CASE WHEN $1::text='resolved' THEN resolve_chapter_id ELSE NULL END,
		     updated_at=NOW()
		 WHERE id=$2 AND project_id=$3
		 RETURNING project_id`, status, id, projectID).Scan(&projectID)
	if errors.Is(err, database.ErrNoRows) {
		return "", ErrWorldDataNotFound
	}
	if err != nil {
		return "", err
	}
	if err := invalidateProjectNarrativeReviews(ctx, tx, projectID); err != nil {
		return "", fmt.Errorf("invalidate long-term reviews: %w", err)
	}
	return projectID, tx.Commit(ctx)
}

func (s *ForeshadowingService) Update(ctx context.Context, id, content, embedMethod string, tags []string, priority, plannedEmbedChapter, plannedResolveChapter int, status *string) (*models.Foreshadowing, error) {
	content, embedMethod, tags, priority, err := normalizeForeshadowingInput(
		content, embedMethod, tags, priority, plannedEmbedChapter, plannedResolveChapter,
	)
	if err != nil {
		return nil, err
	}
	var normalizedStatus *string
	if status != nil {
		value, statusErr := normalizeForeshadowingStatus(*status)
		if statusErr != nil {
			return nil, statusErr
		}
		normalizedStatus = &value
	}
	var projectID string
	if err := s.db.QueryRow(ctx, `SELECT project_id FROM foreshadowings WHERE id=$1`, id).Scan(&projectID); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return nil, ErrWorldDataNotFound
		}
		return nil, err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return nil, err
	}
	var f models.Foreshadowing
	var scannedTags database.TextArray
	err = tx.QueryRow(ctx,
		`UPDATE foreshadowings
		 SET content=$1, embed_method=$2, tags=$3, priority=$4,
		     origin=CASE WHEN origin='auto_extracted' THEN 'manual' ELSE origin END,
		     planned_embed_chapter=$5, planned_resolve_chapter=$6,
		     status=COALESCE($7,status),
		     embed_chapter_id=CASE WHEN $7='planned' THEN NULL ELSE embed_chapter_id END,
		     resolve_chapter_id=CASE WHEN $7 IS NULL OR $7='resolved' THEN resolve_chapter_id ELSE NULL END,
		     updated_at=NOW()
		 WHERE id = $8 AND project_id=$9
		 RETURNING id, project_id, content, embed_chapter_id, resolve_chapter_id,
		           COALESCE(embed_method, ''), COALESCE(resolve_method, ''),
		           COALESCE(planned_embed_chapter, 0), COALESCE(planned_resolve_chapter, 0),
		           priority, status, COALESCE(tags, '{}'),
		           COALESCE(origin, 'manual'), COALESCE(cross_volume, false),
		           created_at, updated_at`,
		content, embedMethod, database.TextArray(tags), priority, plannedEmbedChapter, plannedResolveChapter, normalizedStatus, id, projectID).Scan(
		&f.ID, &f.ProjectID, &f.Content, &f.EmbedChapterID, &f.ResolveChapterID,
		&f.EmbedMethod, &f.ResolveMethod, &f.PlannedEmbedChapter, &f.PlannedResolveChapter,
		&f.Priority, &f.Status, &scannedTags,
		&f.Origin, &f.CrossVolume,
		&f.CreatedAt, &f.UpdatedAt)
	if errors.Is(err, database.ErrNoRows) {
		return nil, ErrWorldDataNotFound
	}
	if err != nil {
		return nil, normalizeWorldWriteError(err)
	}
	if err := invalidateProjectNarrativeReviews(ctx, tx, f.ProjectID); err != nil {
		return nil, fmt.Errorf("invalidate long-term reviews: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, normalizeWorldWriteError(err)
	}
	f.Tags = append([]string(nil), scannedTags...)
	return &f, nil
}

func (s *ForeshadowingService) Delete(ctx context.Context, id string) (string, error) {
	var projectID string
	if err := s.db.QueryRow(ctx, `SELECT project_id FROM foreshadowings WHERE id=$1`, id).Scan(&projectID); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return "", ErrWorldDataNotFound
		}
		return "", err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return "", err
	}
	var content string
	if err := tx.QueryRow(ctx,
		`SELECT content FROM foreshadowings WHERE id=$1 AND project_id=$2 FOR UPDATE`, id, projectID,
	).Scan(&content); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return "", ErrWorldDataNotFound
		}
		return "", err
	}
	batch := &database.Batch{}
	batch.Queue(`DELETE FROM content_dependencies WHERE source_type='foreshadowing' AND source_id=$1`, id)
	batch.Queue(`DELETE FROM graph_sync_log WHERE entity_type='foreshadowing' AND entity_id=$1`, id)
	batch.Queue(`DELETE FROM entity_provenance WHERE project_id=$1 AND entity_type='foreshadowing' AND entity_name=$2`, projectID, content)
	batch.Queue(`DELETE FROM foreshadowings WHERE id=$1`, id)
	results := tx.SendBatch(ctx, batch)
	for i := 0; i < batch.Len(); i++ {
		if _, err := results.Exec(); err != nil {
			_ = results.Close()
			return "", fmt.Errorf("delete foreshadowing dependency %d: %w", i+1, err)
		}
	}
	if err := results.Close(); err != nil {
		return "", err
	}
	if err := invalidateProjectNarrativeReviews(ctx, tx, projectID); err != nil {
		return "", fmt.Errorf("invalidate long-term reviews: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	return projectID, nil
}

func normalizeWorldJSONObject(value json.RawMessage, field string) (json.RawMessage, error) {
	value = bytes.TrimSpace(value)
	if len(value) == 0 {
		value = json.RawMessage(`{}`)
	}
	if len(value) > maxWorldJSONBytes {
		return nil, fmt.Errorf("%w: %s exceeds %d bytes", ErrInvalidWorldData, field, maxWorldJSONBytes)
	}
	var object map[string]interface{}
	if err := json.Unmarshal(value, &object); err != nil || object == nil {
		return nil, fmt.Errorf("%w: %s must be a JSON object", ErrInvalidWorldData, field)
	}
	return value, nil
}

func normalizeWorldJSONArray(value json.RawMessage, field string) (json.RawMessage, error) {
	value = bytes.TrimSpace(value)
	if len(value) == 0 {
		value = json.RawMessage(`[]`)
	}
	if len(value) > maxWorldJSONBytes {
		return nil, fmt.Errorf("%w: %s exceeds %d bytes", ErrInvalidWorldData, field, maxWorldJSONBytes)
	}
	var entries []interface{}
	if err := json.Unmarshal(value, &entries); err != nil || entries == nil {
		return nil, fmt.Errorf("%w: %s must be a JSON array", ErrInvalidWorldData, field)
	}
	if len(entries) > 10_000 {
		return nil, fmt.Errorf("%w: %s exceeds 10000 entries", ErrInvalidWorldData, field)
	}
	return value, nil
}

func normalizeConstitutionRules(value json.RawMessage, field string) (json.RawMessage, error) {
	value, err := normalizeWorldJSONArray(value, field)
	if err != nil {
		return nil, err
	}
	var rawRules []json.RawMessage
	if err := json.Unmarshal(value, &rawRules); err != nil {
		return nil, fmt.Errorf("%w: %s must be a JSON array", ErrInvalidWorldData, field)
	}
	if len(rawRules) > 1_000 {
		return nil, fmt.Errorf("%w: %s exceeds 1000 entries", ErrInvalidWorldData, field)
	}
	rules := make([]constitutionRuleEntry, 0, len(rawRules))
	seen := make(map[string]struct{}, len(rawRules))
	for index, rawRule := range rawRules {
		var rule constitutionRuleEntry
		decoder := json.NewDecoder(bytes.NewReader(rawRule))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&rule); err != nil {
			return nil, fmt.Errorf("%w: %s[%d] must contain only rule and reason strings", ErrInvalidWorldData, field, index)
		}
		rule.Rule = strings.TrimSpace(rule.Rule)
		rule.Reason = strings.TrimSpace(rule.Reason)
		if rule.Rule == "" || len([]rune(rule.Rule)) > 2_000 {
			return nil, fmt.Errorf("%w: %s[%d].rule must contain 1 to 2000 characters", ErrInvalidWorldData, field, index)
		}
		if len([]rune(rule.Reason)) > 10_000 {
			return nil, fmt.Errorf("%w: %s[%d].reason exceeds 10000 characters", ErrInvalidWorldData, field, index)
		}
		key := strings.ToLower(rule.Rule)
		if _, exists := seen[key]; exists {
			return nil, fmt.Errorf("%w: %s contains duplicate rule %q", ErrInvalidWorldData, field, rule.Rule)
		}
		seen[key] = struct{}{}
		rules = append(rules, rule)
	}
	normalized, err := json.Marshal(rules)
	if err != nil {
		return nil, fmt.Errorf("%w: encode normalized %s: %v", ErrInvalidWorldData, field, err)
	}
	return normalized, nil
}

func normalizeForbiddenAnchors(value json.RawMessage) (json.RawMessage, error) {
	value, err := normalizeWorldJSONArray(value, "forbidden_anchors")
	if err != nil {
		return nil, err
	}
	var anchors []string
	if err := json.Unmarshal(value, &anchors); err != nil {
		return nil, fmt.Errorf("%w: forbidden_anchors must contain only strings", ErrInvalidWorldData)
	}
	if len(anchors) > 1_000 {
		return nil, fmt.Errorf("%w: forbidden_anchors exceeds 1000 entries", ErrInvalidWorldData)
	}
	seen := make(map[string]struct{}, len(anchors))
	for index, anchor := range anchors {
		anchor = strings.TrimSpace(anchor)
		if anchor == "" || len([]rune(anchor)) > 2_000 {
			return nil, fmt.Errorf("%w: forbidden_anchors[%d] must contain 1 to 2000 characters", ErrInvalidWorldData, index)
		}
		key := strings.ToLower(anchor)
		if _, exists := seen[key]; exists {
			return nil, fmt.Errorf("%w: forbidden_anchors contains duplicate %q", ErrInvalidWorldData, anchor)
		}
		seen[key] = struct{}{}
		anchors[index] = anchor
	}
	normalized, err := json.Marshal(anchors)
	if err != nil {
		return nil, fmt.Errorf("%w: encode normalized forbidden_anchors: %v", ErrInvalidWorldData, err)
	}
	return normalized, nil
}

func normalizeCharacterInput(name, roleType string, profile json.RawMessage) (string, string, json.RawMessage, error) {
	name = strings.TrimSpace(name)
	if name == "" || len([]rune(name)) > 100 {
		return "", "", nil, fmt.Errorf("%w: character name must contain 1 to 100 characters", ErrInvalidWorldData)
	}
	roleType = strings.TrimSpace(roleType)
	if roleType == "" {
		roleType = "supporting"
	}
	if len([]rune(roleType)) > 30 {
		return "", "", nil, fmt.Errorf("%w: character role_type exceeds 30 characters", ErrInvalidWorldData)
	}
	profile, err := normalizeWorldJSONObject(profile, "character profile")
	if err != nil {
		return "", "", nil, err
	}
	return name, roleType, profile, nil
}

func normalizeForeshadowingInput(content, embedMethod string, tags []string, priority, plannedEmbedChapter, plannedResolveChapter int) (string, string, []string, int, error) {
	content = strings.TrimSpace(content)
	if content == "" || len([]rune(content)) > 10_000 {
		return "", "", nil, 0, fmt.Errorf("%w: foreshadowing content must contain 1 to 10000 characters", ErrInvalidWorldData)
	}
	embedMethod = strings.TrimSpace(embedMethod)
	if embedMethod == "" {
		embedMethod = "implicit"
	}
	if len([]rune(embedMethod)) > 100 {
		return "", "", nil, 0, fmt.Errorf("%w: embed_method exceeds 100 characters", ErrInvalidWorldData)
	}
	if priority == 0 {
		priority = 3
	}
	if priority < 1 || priority > 10 {
		return "", "", nil, 0, fmt.Errorf("%w: priority must be between 1 and 10", ErrInvalidWorldData)
	}
	if plannedEmbedChapter < 0 || plannedResolveChapter < 0 || plannedEmbedChapter > maxImportChapterNum || plannedResolveChapter > maxImportChapterNum {
		return "", "", nil, 0, fmt.Errorf("%w: planned chapter is out of range", ErrInvalidWorldData)
	}
	if plannedEmbedChapter > 0 && plannedResolveChapter > 0 && plannedResolveChapter <= plannedEmbedChapter+4 {
		return "", "", nil, 0, fmt.Errorf("%w: planned resolve chapter must be at least 5 chapters after planned embed chapter", ErrInvalidWorldData)
	}
	if len(tags) > 50 {
		return "", "", nil, 0, fmt.Errorf("%w: tags exceeds 50 entries", ErrInvalidWorldData)
	}
	normalizedTags := make([]string, 0, len(tags))
	seen := make(map[string]struct{}, len(tags))
	for _, tag := range tags {
		tag = strings.TrimSpace(tag)
		if tag == "" {
			continue
		}
		if len([]rune(tag)) > 100 {
			return "", "", nil, 0, fmt.Errorf("%w: tag exceeds 100 characters", ErrInvalidWorldData)
		}
		key := strings.ToLower(tag)
		if _, exists := seen[key]; !exists {
			seen[key] = struct{}{}
			normalizedTags = append(normalizedTags, tag)
		}
	}
	return content, embedMethod, normalizedTags, priority, nil
}

func normalizeForeshadowingStatus(status string) (string, error) {
	status = strings.TrimSpace(status)
	switch status {
	case "planned", "planted", "triggered", "resolved":
		return status, nil
	default:
		return "", fmt.Errorf("%w: unsupported foreshadowing status %q", ErrInvalidWorldData, status)
	}
}

func normalizeWorldWriteError(err error) error {
	if err == nil {
		return nil
	}
	message := strings.ToLower(err.Error())
	if strings.Contains(message, "unique constraint") || strings.Contains(message, "duplicate key") {
		return fmt.Errorf("%w: %v", ErrWorldDataConflict, err)
	}
	return err
}
