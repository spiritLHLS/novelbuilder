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
	"go.uber.org/zap"
)

// CharacterInteractionService tracks which characters have met and what they know.
type CharacterInteractionService struct {
	db     *database.DB
	logger *zap.Logger
}

func NewCharacterInteractionService(db *database.DB, logger *zap.Logger) *CharacterInteractionService {
	return &CharacterInteractionService{db: db, logger: logger}
}

type CharacterInteraction struct {
	ID                  string          `json:"id"`
	ProjectID           string          `json:"project_id"`
	CharAID             string          `json:"char_a_id"`
	CharBID             string          `json:"char_b_id"`
	CharAName           string          `json:"char_a_name,omitempty"`
	CharBName           string          `json:"char_b_name,omitempty"`
	FirstMeetChapter    *int            `json:"first_meet_chapter"`
	LastInteractChapter *int            `json:"last_interact_chapter"`
	Relationship        string          `json:"relationship"`
	InfoKnownByA        json.RawMessage `json:"info_known_by_a"`
	InfoKnownByB        json.RawMessage `json:"info_known_by_b"`
	InteractionCount    int             `json:"interaction_count"`
	Notes               string          `json:"notes"`
	CreatedAt           time.Time       `json:"created_at"`
	UpdatedAt           time.Time       `json:"updated_at"`
}

type UpsertInteractionRequest struct {
	CharAID             string          `json:"char_a_id" binding:"required"`
	CharBID             string          `json:"char_b_id" binding:"required"`
	FirstMeetChapter    *int            `json:"first_meet_chapter"`
	LastInteractChapter *int            `json:"last_interact_chapter"`
	Relationship        string          `json:"relationship"`
	InfoKnownByA        json.RawMessage `json:"info_known_by_a"`
	InfoKnownByB        json.RawMessage `json:"info_known_by_b"`
	Notes               string          `json:"notes"`
	BumpCount           bool            `json:"bump_count"` // increment interaction_count
}

// canonical ordering: char_a_id < char_b_id
func canonical(a, b string) (string, string) {
	if a < b {
		return a, b
	}
	return b, a
}

func (s *CharacterInteractionService) List(ctx context.Context, projectID string) ([]CharacterInteraction, error) {
	return s.ListRange(ctx, projectID, 0, 0)
}

func (s *CharacterInteractionService) ListRange(ctx context.Context, projectID string, fromChapter int, toChapter int) ([]CharacterInteraction, error) {
	args := []interface{}{projectID}
	filter := ""
	if fromChapter > 0 {
		args = append(args, fromChapter)
		filter += fmt.Sprintf(" AND COALESCE(ci.last_interact_chapter, ci.first_meet_chapter, 1) >= $%d", len(args))
	}
	if toChapter > 0 {
		args = append(args, toChapter)
		filter += fmt.Sprintf(" AND COALESCE(ci.first_meet_chapter, 1) <= $%d", len(args))
	}
	rows, err := s.db.Query(ctx,
		`SELECT ci.id, ci.project_id, ci.char_a_id, ci.char_b_id,
		        COALESCE(ca.name,''), COALESCE(cb.name,''),
		        ci.first_meet_chapter, ci.last_interact_chapter, ci.relationship,
		        ci.info_known_by_a, ci.info_known_by_b, ci.interaction_count,
		        ci.notes, ci.created_at, ci.updated_at
		 FROM character_interactions ci
		 LEFT JOIN characters ca ON ca.id = ci.char_a_id
		 LEFT JOIN characters cb ON cb.id = ci.char_b_id
		 WHERE ci.project_id = $1`+filter+`
		 ORDER BY ca.name, cb.name`, args...)
	if err != nil {
		return nil, fmt.Errorf("list character interactions: %w", err)
	}
	defer rows.Close()
	var out []CharacterInteraction
	for rows.Next() {
		var ci CharacterInteraction
		if err := rows.Scan(
			&ci.ID, &ci.ProjectID, &ci.CharAID, &ci.CharBID,
			&ci.CharAName, &ci.CharBName,
			&ci.FirstMeetChapter, &ci.LastInteractChapter, &ci.Relationship,
			&ci.InfoKnownByA, &ci.InfoKnownByB, &ci.InteractionCount,
			&ci.Notes, &ci.CreatedAt, &ci.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, ci)
	}
	return out, rows.Err()
}

func (s *CharacterInteractionService) Upsert(ctx context.Context, projectID string, req UpsertInteractionRequest) (*CharacterInteraction, error) {
	req.CharAID = strings.TrimSpace(req.CharAID)
	req.CharBID = strings.TrimSpace(req.CharBID)
	if req.CharAID == "" || req.CharBID == "" {
		return nil, fmt.Errorf("%w: two character IDs are required", ErrInvalidStoryData)
	}
	if req.CharAID == req.CharBID {
		return nil, fmt.Errorf("%w: character interaction requires two different characters", ErrInvalidStoryData)
	}
	if req.FirstMeetChapter != nil && (*req.FirstMeetChapter <= 0 || *req.FirstMeetChapter > maxImportChapterNum) {
		return nil, fmt.Errorf("%w: first_meet_chapter is out of range", ErrInvalidStoryData)
	}
	if req.LastInteractChapter != nil && (*req.LastInteractChapter <= 0 || *req.LastInteractChapter > maxImportChapterNum) {
		return nil, fmt.Errorf("%w: last_interact_chapter is out of range", ErrInvalidStoryData)
	}
	if req.FirstMeetChapter != nil && req.LastInteractChapter != nil && *req.LastInteractChapter < *req.FirstMeetChapter {
		return nil, fmt.Errorf("%w: last interaction cannot precede first meeting", ErrInvalidStoryData)
	}
	req.Relationship = strings.TrimSpace(req.Relationship)
	req.Notes = strings.TrimSpace(req.Notes)
	if len([]rune(req.Relationship)) > 100 || len([]rune(req.Notes)) > 10_000 {
		return nil, fmt.Errorf("%w: relationship or notes exceeds its limit", ErrInvalidStoryData)
	}
	var err error
	if req.InfoKnownByA, err = normalizeInteractionKnowledge(req.InfoKnownByA, "info_known_by_a"); err != nil {
		return nil, err
	}
	if req.InfoKnownByB, err = normalizeInteractionKnowledge(req.InfoKnownByB, "info_known_by_b"); err != nil {
		return nil, err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin character interaction upsert: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return nil, err
	}
	var characterCount int
	if err := tx.QueryRow(ctx,
		`SELECT COUNT(*) FROM characters WHERE project_id = $1 AND id IN ($2, $3)`,
		projectID, req.CharAID, req.CharBID).Scan(&characterCount); err != nil {
		return nil, fmt.Errorf("validate interaction characters: %w", err)
	}
	if characterCount != 2 {
		return nil, fmt.Errorf("%w: both characters must belong to the project", ErrInvalidStoryData)
	}

	charA, charB := canonical(req.CharAID, req.CharBID)
	// Reflect info fields if IDs were swapped
	infoA, infoB := req.InfoKnownByA, req.InfoKnownByB
	if req.CharAID != charA {
		infoA, infoB = req.InfoKnownByB, req.InfoKnownByA
	}
	rel := req.Relationship
	if rel == "" {
		rel = "acquaintance"
	}

	var ci CharacterInteraction
	err = tx.QueryRow(ctx,
		`INSERT INTO character_interactions
		    (id, project_id, char_a_id, char_b_id, first_meet_chapter, last_interact_chapter,
		     relationship, info_known_by_a, info_known_by_b, notes, created_at, updated_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,NOW(),NOW())
		 ON CONFLICT (project_id, char_a_id, char_b_id) DO UPDATE SET
		   first_meet_chapter    = COALESCE($5, character_interactions.first_meet_chapter),
		   last_interact_chapter = COALESCE($6, character_interactions.last_interact_chapter),
		   relationship          = $7,
		   info_known_by_a       = $8,
		   info_known_by_b       = $9,
		   notes                 = $10,
		   interaction_count     = CASE WHEN $11 THEN character_interactions.interaction_count + 1
		                               ELSE character_interactions.interaction_count END,
		   updated_at            = NOW()
		 RETURNING id, project_id, char_a_id, char_b_id,
		           first_meet_chapter, last_interact_chapter, relationship,
		           info_known_by_a, info_known_by_b, interaction_count,
		           notes, created_at, updated_at`,
		uuid.New().String(), projectID, charA, charB, req.FirstMeetChapter, req.LastInteractChapter,
		rel, infoA, infoB, req.Notes, req.BumpCount).
		Scan(&ci.ID, &ci.ProjectID, &ci.CharAID, &ci.CharBID,
			&ci.FirstMeetChapter, &ci.LastInteractChapter, &ci.Relationship,
			&ci.InfoKnownByA, &ci.InfoKnownByB, &ci.InteractionCount,
			&ci.Notes, &ci.CreatedAt, &ci.UpdatedAt)
	if err != nil {
		return nil, fmt.Errorf("upsert character interaction: %w", err)
	}
	if err := invalidateProjectNarrativeReviews(ctx, tx, projectID); err != nil {
		return nil, fmt.Errorf("invalidate long-term reviews: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit character interaction upsert: %w", err)
	}
	return &ci, nil
}

func (s *CharacterInteractionService) Delete(ctx context.Context, id string) error {
	_, err := s.DeleteAndReturnProject(ctx, id)
	return err
}

func (s *CharacterInteractionService) DeleteAndReturnProject(ctx context.Context, id string) (string, error) {
	var projectID string
	if err := s.db.QueryRow(ctx,
		`SELECT project_id FROM character_interactions WHERE id=$1`, id,
	).Scan(&projectID); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return "", ErrStoryDataNotFound
		}
		return "", err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return "", fmt.Errorf("begin character interaction delete: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return "", err
	}
	deleted, err := tx.Exec(ctx,
		`DELETE FROM character_interactions WHERE id=$1 AND project_id=$2`, id, projectID)
	if err != nil {
		return "", err
	}
	if deleted.RowsAffected() == 0 {
		return "", ErrStoryDataNotFound
	}
	if err := invalidateProjectNarrativeReviews(ctx, tx, projectID); err != nil {
		return "", fmt.Errorf("invalidate long-term reviews: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return "", fmt.Errorf("commit character interaction delete: %w", err)
	}
	return projectID, nil
}

func normalizeInteractionKnowledge(value json.RawMessage, field string) (json.RawMessage, error) {
	if len(value) == 0 {
		return json.RawMessage(`[]`), nil
	}
	if len(value) > 1<<20 {
		return nil, fmt.Errorf("%w: %s exceeds 1 MiB", ErrInvalidStoryData, field)
	}
	var entries []interface{}
	if err := json.Unmarshal(value, &entries); err != nil || entries == nil {
		return nil, fmt.Errorf("%w: %s must be a JSON array", ErrInvalidStoryData, field)
	}
	if len(entries) > 10_000 {
		return nil, fmt.Errorf("%w: %s exceeds 10000 entries", ErrInvalidStoryData, field)
	}
	return value, nil
}
