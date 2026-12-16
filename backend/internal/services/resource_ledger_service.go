package services

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
	"go.uber.org/zap"
)

var (
	ErrInvalidStoryResource    = errors.New("invalid story resource")
	ErrStoryResourceNotFound   = errors.New("story resource not found")
	ErrResourceChapterMismatch = errors.New("resource and chapter belong to different projects")
)

const maxStoryResourceQuantity = 1_000_000_000_000.0

var storyResourceCategories = map[string]struct{}{
	"item": {}, "currency": {}, "skill": {}, "weapon": {}, "misc": {},
}

// ResourceLedgerService manages the story resource ledger inspired by InkOS particle_ledger.
// It tracks named resources (items, currency, relationships, etc.) and their per-chapter deltas.
type ResourceLedgerService struct {
	db     *database.DB
	logger *zap.Logger
}

func NewResourceLedgerService(db *database.DB, logger *zap.Logger) *ResourceLedgerService {
	return &ResourceLedgerService{db: db, logger: logger}
}

func (s *ResourceLedgerService) List(ctx context.Context, projectID string) ([]models.StoryResource, error) {
	rows, err := s.db.Query(ctx,
		`SELECT id, project_id, name, category, quantity, unit, description, holder, created_at, updated_at
		 FROM story_resources WHERE project_id = $1 ORDER BY category, name`, projectID)
	if err != nil {
		return nil, fmt.Errorf("list story_resources: %w", err)
	}
	defer rows.Close()

	var resources []models.StoryResource
	for rows.Next() {
		var r models.StoryResource
		if err := rows.Scan(&r.ID, &r.ProjectID, &r.Name, &r.Category,
			&r.Quantity, &r.Unit, &r.Description, &r.Holder, &r.CreatedAt, &r.UpdatedAt); err != nil {
			return nil, err
		}
		resources = append(resources, r)
	}
	return resources, rows.Err()
}

func (s *ResourceLedgerService) Get(ctx context.Context, id string) (*models.StoryResource, error) {
	var r models.StoryResource
	err := s.db.QueryRow(ctx,
		`SELECT id, project_id, name, category, quantity, unit, description, holder, created_at, updated_at
		 FROM story_resources WHERE id = $1`, id).Scan(
		&r.ID, &r.ProjectID, &r.Name, &r.Category,
		&r.Quantity, &r.Unit, &r.Description, &r.Holder, &r.CreatedAt, &r.UpdatedAt)
	if errors.Is(err, database.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get story_resource: %w", err)
	}
	return &r, nil
}

func (s *ResourceLedgerService) Create(ctx context.Context, projectID string, req models.CreateStoryResourceRequest) (*models.StoryResource, error) {
	if err := normalizeCreateStoryResourceRequest(&req); err != nil {
		return nil, err
	}
	id := uuid.New().String()
	now := time.Now()

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin story resource create: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return nil, err
	}
	_, err = tx.Exec(ctx,
		`INSERT INTO story_resources (id, project_id, name, category, quantity, unit, description, holder, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $9)`,
		id, projectID, req.Name, req.Category, req.Quantity, req.Unit, req.Description, req.Holder, now)
	if err != nil {
		return nil, fmt.Errorf("create story_resource: %w", err)
	}
	if err := invalidateProjectNarrativeReviews(ctx, tx, projectID); err != nil {
		return nil, fmt.Errorf("invalidate story resource reviews: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit story resource create: %w", err)
	}

	return &models.StoryResource{
		ID: id, ProjectID: projectID, Name: req.Name,
		Category: req.Category, Quantity: req.Quantity,
		Unit: req.Unit, Description: req.Description, Holder: req.Holder,
		CreatedAt: now, UpdatedAt: now,
	}, nil
}

func (s *ResourceLedgerService) Update(ctx context.Context, id string, req models.UpdateStoryResourceRequest) (*models.StoryResource, error) {
	var projectID string
	if err := s.db.QueryRow(ctx, `SELECT project_id FROM story_resources WHERE id=$1`, id).Scan(&projectID); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return nil, ErrStoryResourceNotFound
		}
		return nil, fmt.Errorf("load story resource project: %w", err)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin story resource update: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return nil, err
	}
	var current models.StoryResource
	if err := tx.QueryRow(ctx,
		`SELECT id, project_id, name, category, quantity, unit, description, holder, created_at, updated_at
		 FROM story_resources WHERE id=$1 AND project_id=$2 FOR UPDATE`, id, projectID,
	).Scan(&current.ID, &current.ProjectID, &current.Name, &current.Category, &current.Quantity,
		&current.Unit, &current.Description, &current.Holder, &current.CreatedAt, &current.UpdatedAt); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return nil, ErrStoryResourceNotFound
		}
		return nil, fmt.Errorf("load story resource for update: %w", err)
	}
	updated, err := mergeStoryResourceUpdate(current, req)
	if err != nil {
		return nil, err
	}
	if err := tx.QueryRow(ctx,
		`UPDATE story_resources SET name=$1, category=$2, quantity=$3, unit=$4,
		        description=$5, holder=$6, updated_at=NOW()
		 WHERE id=$7
		 RETURNING id, project_id, name, category, quantity, unit, description, holder, created_at, updated_at`,
		updated.Name, updated.Category, updated.Quantity, updated.Unit,
		updated.Description, updated.Holder, id,
	).Scan(&updated.ID, &updated.ProjectID, &updated.Name, &updated.Category, &updated.Quantity,
		&updated.Unit, &updated.Description, &updated.Holder, &updated.CreatedAt, &updated.UpdatedAt); err != nil {
		return nil, fmt.Errorf("update story resource: %w", err)
	}
	if delta := updated.Quantity - current.Quantity; delta != 0 {
		if _, err := tx.Exec(ctx,
			`INSERT INTO story_resource_changes (id, resource_id, chapter_id, delta, reason, created_at)
			 VALUES ($1,$2,NULL,$3,$4,NOW())`,
			uuid.New().String(), id, delta, "manual quantity correction"); err != nil {
			return nil, fmt.Errorf("record manual resource correction: %w", err)
		}
	}
	if err := invalidateProjectNarrativeReviews(ctx, tx, updated.ProjectID); err != nil {
		return nil, fmt.Errorf("invalidate story resource reviews: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit story resource update: %w", err)
	}
	return &updated, nil
}

func (s *ResourceLedgerService) Delete(ctx context.Context, id string) error {
	var projectID string
	if err := s.db.QueryRow(ctx, `SELECT project_id FROM story_resources WHERE id=$1`, id).Scan(&projectID); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return ErrStoryResourceNotFound
		}
		return fmt.Errorf("load story resource project: %w", err)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin story resource delete: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return err
	}
	var lockedID string
	if err := tx.QueryRow(ctx,
		`SELECT id FROM story_resources WHERE id=$1 AND project_id=$2 FOR UPDATE`, id, projectID,
	).Scan(&lockedID); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return ErrStoryResourceNotFound
		}
		return fmt.Errorf("load story resource for delete: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM story_resource_changes WHERE resource_id=$1`, id); err != nil {
		return fmt.Errorf("delete story resource changes: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM story_resources WHERE id=$1`, id); err != nil {
		return fmt.Errorf("delete story resource: %w", err)
	}
	if err := invalidateProjectNarrativeReviews(ctx, tx, projectID); err != nil {
		return fmt.Errorf("invalidate story resource reviews: %w", err)
	}
	return tx.Commit(ctx)
}

// RecordChange records a delta for a resource in a chapter and updates quantity atomically.
func (s *ResourceLedgerService) RecordChange(ctx context.Context, resourceID string, req models.RecordResourceChangeRequest) (*models.ResourceChange, error) {
	req.Reason = strings.TrimSpace(req.Reason)
	if !validStoryResourceQuantity(req.Delta) || req.Delta == 0 || len([]rune(req.Reason)) == 0 || len([]rune(req.Reason)) > 2_000 {
		return nil, fmt.Errorf("%w: delta must be finite and non-zero; reason is required and limited to 2000 characters", ErrInvalidStoryResource)
	}
	changeID := uuid.New().String()
	now := time.Now()

	// Convert empty string to nil for nullable FK
	var chapterID *string
	if req.ChapterID != "" {
		chapterID = &req.ChapterID
	}
	var projectID string
	if err := s.db.QueryRow(ctx,
		`SELECT project_id FROM story_resources WHERE id=$1`, resourceID,
	).Scan(&projectID); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return nil, ErrStoryResourceNotFound
		}
		return nil, fmt.Errorf("load story resource project: %w", err)
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return nil, err
	}

	var currentQuantity float64
	if err := tx.QueryRow(ctx,
		`SELECT quantity FROM story_resources WHERE id=$1 AND project_id=$2 FOR UPDATE`, resourceID, projectID,
	).Scan(&currentQuantity); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return nil, ErrStoryResourceNotFound
		}
		return nil, fmt.Errorf("load story resource for change: %w", err)
	}
	newQuantity := currentQuantity + req.Delta
	if !validStoryResourceQuantity(newQuantity) || newQuantity < 0 {
		return nil, fmt.Errorf("%w: resulting quantity must be between 0 and %.0f", ErrInvalidStoryResource, maxStoryResourceQuantity)
	}
	chapterNum := 0
	if chapterID != nil {
		var chapterProjectID string
		if err := tx.QueryRow(ctx,
			`SELECT project_id, chapter_num FROM chapters WHERE id=$1`, *chapterID,
		).Scan(&chapterProjectID, &chapterNum); err != nil {
			if errors.Is(err, database.ErrNoRows) {
				return nil, fmt.Errorf("%w: chapter was not found", ErrInvalidStoryResource)
			}
			return nil, fmt.Errorf("load resource change chapter: %w", err)
		}
		if chapterProjectID != projectID {
			return nil, ErrResourceChapterMismatch
		}
	}
	_, err = tx.Exec(ctx,
		`UPDATE story_resources SET quantity = quantity + $1, updated_at = $2 WHERE id = $3`,
		req.Delta, now, resourceID)
	if err != nil {
		return nil, fmt.Errorf("update resource quantity: %w", err)
	}

	_, err = tx.Exec(ctx,
		`INSERT INTO story_resource_changes (id, resource_id, chapter_id, delta, reason, created_at)
		 VALUES ($1, $2, $3, $4, $5, $6)`,
		changeID, resourceID, chapterID, req.Delta, req.Reason, now)
	if err != nil {
		return nil, fmt.Errorf("insert resource_change: %w", err)
	}
	if chapterNum > 0 {
		if err := invalidateNarrativeAndQualityReviewsFromChapter(ctx, tx, projectID, chapterNum); err != nil {
			return nil, err
		}
	} else if err := invalidateProjectNarrativeReviews(ctx, tx, projectID); err != nil {
		return nil, fmt.Errorf("invalidate story resource reviews: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}

	return &models.ResourceChange{
		ID: changeID, ResourceID: resourceID, ChapterID: chapterID,
		Delta: req.Delta, Reason: req.Reason, CreatedAt: now,
	}, nil
}

func normalizeCreateStoryResourceRequest(req *models.CreateStoryResourceRequest) error {
	if req == nil {
		return ErrInvalidStoryResource
	}
	req.Name = strings.TrimSpace(req.Name)
	req.Category = strings.ToLower(strings.TrimSpace(req.Category))
	if req.Category == "" {
		req.Category = "item"
	}
	req.Unit = strings.TrimSpace(req.Unit)
	req.Description = strings.TrimSpace(req.Description)
	req.Holder = strings.TrimSpace(req.Holder)
	if len([]rune(req.Name)) == 0 || len([]rune(req.Name)) > 200 ||
		len([]rune(req.Category)) > 50 || len([]rune(req.Unit)) > 50 ||
		len([]rune(req.Description)) > 5_000 || len([]rune(req.Holder)) > 200 ||
		!validStoryResourceQuantity(req.Quantity) || req.Quantity < 0 {
		return fmt.Errorf("%w: invalid name, quantity, unit, holder, or description", ErrInvalidStoryResource)
	}
	if _, ok := storyResourceCategories[req.Category]; !ok {
		return fmt.Errorf("%w: unsupported category %q", ErrInvalidStoryResource, req.Category)
	}
	return nil
}

func mergeStoryResourceUpdate(current models.StoryResource, req models.UpdateStoryResourceRequest) (models.StoryResource, error) {
	create := models.CreateStoryResourceRequest{
		Name: current.Name, Category: current.Category, Quantity: current.Quantity,
		Unit: current.Unit, Description: current.Description, Holder: current.Holder,
	}
	if req.Name != nil {
		create.Name = *req.Name
	}
	if req.Category != nil {
		create.Category = *req.Category
	}
	if req.Quantity != nil {
		create.Quantity = *req.Quantity
	}
	if req.Unit != nil {
		create.Unit = *req.Unit
	}
	if req.Description != nil {
		create.Description = *req.Description
	}
	if req.Holder != nil {
		create.Holder = *req.Holder
	}
	if err := normalizeCreateStoryResourceRequest(&create); err != nil {
		return models.StoryResource{}, err
	}
	current.Name, current.Category, current.Quantity = create.Name, create.Category, create.Quantity
	current.Unit, current.Description, current.Holder = create.Unit, create.Description, create.Holder
	return current, nil
}

func validStoryResourceQuantity(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0) && math.Abs(value) <= maxStoryResourceQuantity
}

func (s *ResourceLedgerService) ListChanges(ctx context.Context, resourceID string) ([]models.ResourceChange, error) {
	rows, err := s.db.Query(ctx,
		`SELECT id, resource_id, chapter_id, delta, reason, created_at
		 FROM story_resource_changes WHERE resource_id = $1
		 ORDER BY created_at DESC`, resourceID)
	if err != nil {
		return nil, fmt.Errorf("list resource_changes: %w", err)
	}
	defer rows.Close()

	var changes []models.ResourceChange
	for rows.Next() {
		var c models.ResourceChange
		if err := rows.Scan(&c.ID, &c.ResourceID, &c.ChapterID, &c.Delta, &c.Reason, &c.CreatedAt); err != nil {
			return nil, err
		}
		changes = append(changes, c)
	}
	return changes, rows.Err()
}
