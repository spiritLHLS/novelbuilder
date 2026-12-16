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
	"go.uber.org/zap"
)

// EmotionalArcService tracks per-character emotion states across chapters.
type EmotionalArcService struct {
	db     *database.DB
	logger *zap.Logger
}

func NewEmotionalArcService(db *database.DB, logger *zap.Logger) *EmotionalArcService {
	return &EmotionalArcService{db: db, logger: logger}
}

type EmotionalArcEntry struct {
	ID          string    `json:"id"`
	ProjectID   string    `json:"project_id"`
	CharacterID string    `json:"character_id"`
	ChapterID   *string   `json:"chapter_id"`
	ChapterNum  int       `json:"chapter_num"`
	Emotion     string    `json:"emotion"`
	Intensity   float64   `json:"intensity"`
	Note        string    `json:"note"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`

	// Populated on list
	CharacterName string `json:"character_name,omitempty"`
}

type UpsertEmotionalArcRequest struct {
	CharacterID string  `json:"character_id" binding:"required"`
	ChapterID   *string `json:"chapter_id"`
	ChapterNum  int     `json:"chapter_num" binding:"required"`
	Emotion     string  `json:"emotion" binding:"required"`
	Intensity   float64 `json:"intensity"`
	Note        string  `json:"note"`
}

// ListForProject returns all emotional arc entries ordered by character, then chapter.
func (s *EmotionalArcService) ListForProject(ctx context.Context, projectID string) ([]EmotionalArcEntry, error) {
	rows, err := s.db.Query(ctx,
		`SELECT e.id, e.project_id, e.character_id, e.chapter_id, e.chapter_num,
		        e.emotion, e.intensity, e.note, e.created_at, e.updated_at,
		        COALESCE(c.name,'')
		 FROM emotional_arc_entries e
		 LEFT JOIN characters c ON c.id = e.character_id
		 WHERE e.project_id = $1
		 ORDER BY c.name, e.chapter_num`, projectID)
	if err != nil {
		return nil, fmt.Errorf("list emotional arcs: %w", err)
	}
	defer rows.Close()
	var out []EmotionalArcEntry
	for rows.Next() {
		var e EmotionalArcEntry
		if err := rows.Scan(&e.ID, &e.ProjectID, &e.CharacterID, &e.ChapterID,
			&e.ChapterNum, &e.Emotion, &e.Intensity, &e.Note,
			&e.CreatedAt, &e.UpdatedAt, &e.CharacterName); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *EmotionalArcService) ListRecentForProject(
	ctx context.Context,
	projectID string,
	chapterEnd, limit int,
) ([]EmotionalArcEntry, error) {
	if chapterEnd <= 0 {
		return []EmotionalArcEntry{}, nil
	}
	if limit <= 0 || limit > 100 {
		limit = 40
	}
	rows, err := s.db.Query(ctx,
		`SELECT e.id, e.project_id, e.character_id, e.chapter_id, e.chapter_num,
		        e.emotion, e.intensity, e.note, e.created_at, e.updated_at,
		        COALESCE(c.name,'')
		 FROM emotional_arc_entries e
		 LEFT JOIN characters c ON c.id=e.character_id
		 WHERE e.project_id=$1 AND e.chapter_num<=$2
		 ORDER BY e.chapter_num DESC, c.name, e.id LIMIT $3`,
		projectID, chapterEnd, limit)
	if err != nil {
		return nil, fmt.Errorf("list recent emotional arcs: %w", err)
	}
	defer rows.Close()
	entries := make([]EmotionalArcEntry, 0, limit)
	for rows.Next() {
		var entry EmotionalArcEntry
		if err := rows.Scan(
			&entry.ID, &entry.ProjectID, &entry.CharacterID, &entry.ChapterID,
			&entry.ChapterNum, &entry.Emotion, &entry.Intensity, &entry.Note,
			&entry.CreatedAt, &entry.UpdatedAt, &entry.CharacterName,
		); err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	return entries, rows.Err()
}

// ListForCharacter returns arc entries for a single character.
func (s *EmotionalArcService) ListForCharacter(ctx context.Context, characterID string) ([]EmotionalArcEntry, error) {
	rows, err := s.db.Query(ctx,
		`SELECT id, project_id, character_id, chapter_id, chapter_num,
		        emotion, intensity, note, created_at, updated_at
		 FROM emotional_arc_entries
		 WHERE character_id = $1
		 ORDER BY chapter_num`, characterID)
	if err != nil {
		return nil, fmt.Errorf("list arc for character: %w", err)
	}
	defer rows.Close()
	var out []EmotionalArcEntry
	for rows.Next() {
		var e EmotionalArcEntry
		if err := rows.Scan(&e.ID, &e.ProjectID, &e.CharacterID, &e.ChapterID,
			&e.ChapterNum, &e.Emotion, &e.Intensity, &e.Note,
			&e.CreatedAt, &e.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// Upsert creates or updates an emotional arc entry for a given character+chapter.
func (s *EmotionalArcService) Upsert(ctx context.Context, projectID string, req UpsertEmotionalArcRequest) (*EmotionalArcEntry, error) {
	req.CharacterID = strings.TrimSpace(req.CharacterID)
	req.Emotion = strings.TrimSpace(req.Emotion)
	req.Note = strings.TrimSpace(req.Note)
	if req.CharacterID == "" || req.ChapterNum <= 0 || req.ChapterNum > maxImportChapterNum {
		return nil, fmt.Errorf("%w: character_id and a valid chapter_num are required", ErrInvalidStoryData)
	}
	if req.Emotion == "" || len([]rune(req.Emotion)) > 50 || len([]rune(req.Note)) > 5_000 {
		return nil, fmt.Errorf("%w: emotion or note exceeds its limit", ErrInvalidStoryData)
	}
	if math.IsNaN(req.Intensity) || math.IsInf(req.Intensity, 0) || req.Intensity < 0 || req.Intensity > 1 {
		return nil, fmt.Errorf("%w: intensity must be between 0 and 1", ErrInvalidStoryData)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin emotional arc upsert: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return nil, err
	}
	var characterExists bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM characters WHERE id=$1 AND project_id=$2)`, req.CharacterID, projectID).
		Scan(&characterExists); err != nil {
		return nil, err
	}
	if !characterExists {
		return nil, fmt.Errorf("%w: character does not belong to project", ErrInvalidStoryData)
	}
	if req.ChapterID != nil {
		chapterID := strings.TrimSpace(*req.ChapterID)
		var actualChapterNum int
		if chapterID == "" {
			req.ChapterID = nil
		} else if err := tx.QueryRow(ctx,
			`SELECT chapter_num FROM chapters WHERE id=$1 AND project_id=$2`, chapterID, projectID).
			Scan(&actualChapterNum); err != nil || actualChapterNum != req.ChapterNum {
			return nil, fmt.Errorf("%w: chapter_id does not match chapter_num in project", ErrInvalidStoryData)
		} else {
			req.ChapterID = &chapterID
		}
	}
	id := uuid.New().String()
	var e EmotionalArcEntry
	err = tx.QueryRow(ctx,
		`INSERT INTO emotional_arc_entries
		    (id, project_id, character_id, chapter_id, chapter_num, emotion, intensity, note, created_at, updated_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,NOW(),NOW())
		 ON CONFLICT (character_id, chapter_num)
		   DO UPDATE SET emotion=$6, intensity=$7, note=$8, chapter_id=$4, updated_at=NOW()
		 RETURNING id, project_id, character_id, chapter_id, chapter_num,
		           emotion, intensity, note, created_at, updated_at`,
		id, projectID, req.CharacterID, req.ChapterID, req.ChapterNum,
		req.Emotion, req.Intensity, req.Note).
		Scan(&e.ID, &e.ProjectID, &e.CharacterID, &e.ChapterID, &e.ChapterNum,
			&e.Emotion, &e.Intensity, &e.Note, &e.CreatedAt, &e.UpdatedAt)
	if err != nil {
		return nil, fmt.Errorf("upsert emotional arc: %w", err)
	}
	if err := invalidateNarrativeAndQualityReviewsFromChapter(ctx, tx, projectID, req.ChapterNum); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit emotional arc upsert: %w", err)
	}
	return &e, nil
}

func (s *EmotionalArcService) Delete(ctx context.Context, id string) error {
	var projectID string
	var chapterNum int
	if err := s.db.QueryRow(ctx,
		`SELECT project_id, chapter_num FROM emotional_arc_entries WHERE id=$1`, id,
	).Scan(&projectID, &chapterNum); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return ErrStoryDataNotFound
		}
		return fmt.Errorf("load emotional arc for deletion: %w", err)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin emotional arc delete: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return err
	}
	deleted, err := tx.Exec(ctx,
		`DELETE FROM emotional_arc_entries WHERE id=$1 AND project_id=$2`, id, projectID)
	if err != nil {
		return fmt.Errorf("delete emotional arc: %w", err)
	}
	if deleted.RowsAffected() == 0 {
		return ErrStoryDataNotFound
	}
	if err := invalidateNarrativeAndQualityReviewsFromChapter(ctx, tx, projectID, chapterNum); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit emotional arc delete: %w", err)
	}
	return nil
}
