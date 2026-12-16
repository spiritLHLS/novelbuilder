package services

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"go.uber.org/zap"
)

// SubplotService manages subplot (A/B/C plot-line) tracking.
var (
	ErrInvalidStoryData  = errors.New("invalid story tracking data")
	ErrStoryDataNotFound = errors.New("story tracking data not found")
)

type SubplotService struct {
	db     *database.DB
	logger *zap.Logger
}

func NewSubplotService(db *database.DB, logger *zap.Logger) *SubplotService {
	return &SubplotService{db: db, logger: logger}
}

type Subplot struct {
	ID             string    `json:"id"`
	ProjectID      string    `json:"project_id"`
	Title          string    `json:"title"`
	LineLabel      string    `json:"line_label"`
	Description    string    `json:"description"`
	Status         string    `json:"status"`
	Priority       int       `json:"priority"`
	StartChapter   *int      `json:"start_chapter"`
	ResolveChapter *int      `json:"resolve_chapter"`
	Tags           []string  `json:"tags"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

type SubplotCheckpoint struct {
	ID         string    `json:"id"`
	SubplotID  string    `json:"subplot_id"`
	ChapterID  *string   `json:"chapter_id"`
	ChapterNum *int      `json:"chapter_num"`
	Note       string    `json:"note"`
	Progress   int       `json:"progress"`
	CreatedAt  time.Time `json:"created_at"`
}

type CreateSubplotRequest struct {
	Title        string   `json:"title" binding:"required"`
	LineLabel    string   `json:"line_label"`
	Description  string   `json:"description"`
	Priority     int      `json:"priority"`
	StartChapter *int     `json:"start_chapter"`
	Tags         []string `json:"tags"`
}

type UpdateSubplotRequest struct {
	Title          string   `json:"title"`
	LineLabel      string   `json:"line_label"`
	Description    string   `json:"description"`
	Status         string   `json:"status"`
	Priority       int      `json:"priority"`
	ResolveChapter *int     `json:"resolve_chapter"`
	Tags           []string `json:"tags"`
}

type CreateCheckpointRequest struct {
	ChapterID  *string `json:"chapter_id"`
	ChapterNum *int    `json:"chapter_num"`
	Note       string  `json:"note"`
	Progress   int     `json:"progress"`
}

func (s *SubplotService) List(ctx context.Context, projectID string) ([]Subplot, error) {
	rows, err := s.db.Query(ctx,
		`SELECT id, project_id, title, line_label, description, status, priority,
		        start_chapter, resolve_chapter, COALESCE(tags, '{}'), created_at, updated_at
		 FROM subplots WHERE project_id = $1 ORDER BY line_label, priority`, projectID)
	if err != nil {
		return nil, fmt.Errorf("list subplots: %w", err)
	}
	defer rows.Close()
	var out []Subplot
	for rows.Next() {
		var sp Subplot
		var tags database.TextArray
		if err := rows.Scan(&sp.ID, &sp.ProjectID, &sp.Title, &sp.LineLabel,
			&sp.Description, &sp.Status, &sp.Priority,
			&sp.StartChapter, &sp.ResolveChapter, &tags,
			&sp.CreatedAt, &sp.UpdatedAt); err != nil {
			return nil, err
		}
		sp.Tags = append([]string(nil), tags...)
		out = append(out, sp)
	}
	return out, rows.Err()
}

func (s *SubplotService) Create(ctx context.Context, projectID string, req CreateSubplotRequest) (*Subplot, error) {
	if err := normalizeCreateSubplotRequest(&req); err != nil {
		return nil, err
	}
	id := uuid.New().String()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return nil, err
	}
	var sp Subplot
	var scannedTags database.TextArray
	err = tx.QueryRow(ctx,
		`INSERT INTO subplots (id, project_id, title, line_label, description, priority, start_chapter, tags, created_at, updated_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,NOW(),NOW())
		 RETURNING id, project_id, title, line_label, description, status, priority,
		           start_chapter, resolve_chapter, COALESCE(tags,'{}'), created_at, updated_at`,
		id, projectID, req.Title, req.LineLabel, req.Description, req.Priority, req.StartChapter, database.TextArray(req.Tags)).
		Scan(&sp.ID, &sp.ProjectID, &sp.Title, &sp.LineLabel, &sp.Description,
			&sp.Status, &sp.Priority, &sp.StartChapter, &sp.ResolveChapter,
			&scannedTags, &sp.CreatedAt, &sp.UpdatedAt)
	if err != nil {
		return nil, fmt.Errorf("create subplot: %w", err)
	}
	if err := invalidateProjectNarrativeReviews(ctx, tx, projectID); err != nil {
		return nil, fmt.Errorf("invalidate long-term reviews: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit subplot create: %w", err)
	}
	sp.Tags = append([]string(nil), scannedTags...)
	return &sp, nil
}

func (s *SubplotService) Update(ctx context.Context, id string, req UpdateSubplotRequest) (*Subplot, error) {
	if err := normalizeUpdateSubplotRequest(&req); err != nil {
		return nil, err
	}
	var projectID string
	if err := s.db.QueryRow(ctx, `SELECT project_id FROM subplots WHERE id=$1`, id).Scan(&projectID); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return nil, ErrStoryDataNotFound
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
	var sp Subplot
	var scannedTags database.TextArray
	err = tx.QueryRow(ctx,
		`UPDATE subplots SET
		   title           = COALESCE(NULLIF($1,''), title),
		   line_label      = COALESCE(NULLIF($2,''), line_label),
		   description     = COALESCE(NULLIF($3,''), description),
		   status          = COALESCE(NULLIF($4,''), status),
		   priority        = CASE WHEN $5 > 0 THEN $5 ELSE priority END,
		   resolve_chapter = COALESCE($6, resolve_chapter),
		   tags            = COALESCE($7, tags),
		   updated_at      = NOW()
		 WHERE id = $8 AND project_id=$9
		 RETURNING id, project_id, title, line_label, description, status, priority,
		           start_chapter, resolve_chapter, COALESCE(tags,'{}'), created_at, updated_at`,
		req.Title, req.LineLabel, req.Description, req.Status, req.Priority,
		req.ResolveChapter, nullableTextArray(req.Tags), id, projectID).
		Scan(&sp.ID, &sp.ProjectID, &sp.Title, &sp.LineLabel, &sp.Description,
			&sp.Status, &sp.Priority, &sp.StartChapter, &sp.ResolveChapter,
			&scannedTags, &sp.CreatedAt, &sp.UpdatedAt)
	if err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return nil, ErrStoryDataNotFound
		}
		return nil, fmt.Errorf("update subplot: %w", err)
	}
	if err := invalidateProjectNarrativeReviews(ctx, tx, sp.ProjectID); err != nil {
		return nil, fmt.Errorf("invalidate long-term reviews: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit subplot update: %w", err)
	}
	sp.Tags = append([]string(nil), scannedTags...)
	return &sp, nil
}

func (s *SubplotService) Delete(ctx context.Context, id string) error {
	var projectID string
	if err := s.db.QueryRow(ctx, `SELECT project_id FROM subplots WHERE id=$1`, id).Scan(&projectID); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return ErrStoryDataNotFound
		}
		return err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return err
	}
	var lockedID string
	if err := tx.QueryRow(ctx,
		`SELECT id FROM subplots WHERE id=$1 AND project_id=$2 FOR UPDATE`, id, projectID,
	).Scan(&lockedID); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return ErrStoryDataNotFound
		}
		return err
	}
	batch := &database.Batch{}
	batch.Queue(`DELETE FROM subplot_checkpoints WHERE subplot_id=$1`, id)
	batch.Queue(`DELETE FROM subplots WHERE id=$1`, id)
	results := tx.SendBatch(ctx, batch)
	for i := 0; i < batch.Len(); i++ {
		if _, err := results.Exec(); err != nil {
			_ = results.Close()
			return fmt.Errorf("delete subplot dependency %d: %w", i+1, err)
		}
	}
	if err := results.Close(); err != nil {
		return err
	}
	if err := invalidateProjectNarrativeReviews(ctx, tx, projectID); err != nil {
		return fmt.Errorf("invalidate long-term reviews: %w", err)
	}
	return tx.Commit(ctx)
}

func (s *SubplotService) ListCheckpoints(ctx context.Context, subplotID string) ([]SubplotCheckpoint, error) {
	rows, err := s.db.Query(ctx,
		`SELECT id, subplot_id, chapter_id, chapter_num, note, progress, created_at
		 FROM subplot_checkpoints WHERE subplot_id = $1 ORDER BY chapter_num`, subplotID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SubplotCheckpoint
	for rows.Next() {
		var cp SubplotCheckpoint
		if err := rows.Scan(&cp.ID, &cp.SubplotID, &cp.ChapterID, &cp.ChapterNum,
			&cp.Note, &cp.Progress, &cp.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, cp)
	}
	return out, rows.Err()
}

func (s *SubplotService) AddCheckpoint(ctx context.Context, subplotID string, req CreateCheckpointRequest) (*SubplotCheckpoint, error) {
	if req.ChapterNum == nil || *req.ChapterNum <= 0 || *req.ChapterNum > maxImportChapterNum {
		return nil, fmt.Errorf("%w: chapter_num must be between 1 and %d", ErrInvalidStoryData, maxImportChapterNum)
	}
	if req.Progress < 0 || req.Progress > 100 {
		return nil, fmt.Errorf("%w: progress must be between 0 and 100", ErrInvalidStoryData)
	}
	req.Note = strings.TrimSpace(req.Note)
	if len([]rune(req.Note)) > 5_000 {
		return nil, fmt.Errorf("%w: checkpoint note exceeds 5000 characters", ErrInvalidStoryData)
	}
	var projectID string
	if err := s.db.QueryRow(ctx, `SELECT project_id FROM subplots WHERE id=$1`, subplotID).Scan(&projectID); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return nil, ErrStoryDataNotFound
		}
		return nil, err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin subplot checkpoint create: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return nil, err
	}
	var lockedSubplotID string
	if err := tx.QueryRow(ctx,
		`SELECT id FROM subplots WHERE id=$1 AND project_id=$2 FOR UPDATE`, subplotID, projectID,
	).Scan(&lockedSubplotID); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return nil, ErrStoryDataNotFound
		}
		return nil, err
	}
	if req.ChapterID != nil {
		chapterID := strings.TrimSpace(*req.ChapterID)
		if chapterID == "" {
			req.ChapterID = nil
		} else {
			var actualChapterNum int
			if err := tx.QueryRow(ctx,
				`SELECT chapter_num FROM chapters WHERE id=$1 AND project_id=$2`, chapterID, projectID).
				Scan(&actualChapterNum); err != nil {
				return nil, fmt.Errorf("%w: checkpoint chapter does not belong to subplot project", ErrInvalidStoryData)
			}
			if actualChapterNum != *req.ChapterNum {
				return nil, fmt.Errorf("%w: chapter_id and chapter_num do not match", ErrInvalidStoryData)
			}
			req.ChapterID = &chapterID
		}
	}
	id := uuid.New().String()
	var cp SubplotCheckpoint
	err = tx.QueryRow(ctx,
		`INSERT INTO subplot_checkpoints (id, subplot_id, chapter_id, chapter_num, note, progress, created_at)
		 VALUES ($1,$2,$3,$4,$5,$6,NOW())
		 RETURNING id, subplot_id, chapter_id, chapter_num, note, progress, created_at`,
		id, subplotID, req.ChapterID, req.ChapterNum, req.Note, req.Progress).
		Scan(&cp.ID, &cp.SubplotID, &cp.ChapterID, &cp.ChapterNum, &cp.Note, &cp.Progress, &cp.CreatedAt)
	if err != nil {
		return nil, fmt.Errorf("add checkpoint: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE subplots SET updated_at=NOW() WHERE id=$1`, subplotID); err != nil {
		return nil, fmt.Errorf("touch subplot after checkpoint: %w", err)
	}
	if err := invalidateNarrativeAndQualityReviewsFromChapter(ctx, tx, projectID, *req.ChapterNum); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit subplot checkpoint create: %w", err)
	}
	return &cp, nil
}

func normalizeCreateSubplotRequest(req *CreateSubplotRequest) error {
	req.Title = strings.TrimSpace(req.Title)
	req.LineLabel = strings.ToUpper(strings.TrimSpace(req.LineLabel))
	req.Description = strings.TrimSpace(req.Description)
	if req.Title == "" || len([]rune(req.Title)) > 200 {
		return fmt.Errorf("%w: subplot title must contain 1 to 200 characters", ErrInvalidStoryData)
	}
	if req.LineLabel == "" {
		req.LineLabel = "A"
	}
	if len([]rune(req.LineLabel)) > 10 {
		return fmt.Errorf("%w: line_label exceeds 10 characters", ErrInvalidStoryData)
	}
	if len([]rune(req.Description)) > 20_000 {
		return fmt.Errorf("%w: description exceeds 20000 characters", ErrInvalidStoryData)
	}
	if req.Priority == 0 {
		req.Priority = 3
	}
	if req.Priority < 1 || req.Priority > 10 {
		return fmt.Errorf("%w: priority must be between 1 and 10", ErrInvalidStoryData)
	}
	if req.StartChapter != nil && (*req.StartChapter <= 0 || *req.StartChapter > maxImportChapterNum) {
		return fmt.Errorf("%w: start_chapter is out of range", ErrInvalidStoryData)
	}
	tags, err := normalizeStoryTags(req.Tags)
	if err != nil {
		return err
	}
	req.Tags = tags
	return nil
}

func normalizeUpdateSubplotRequest(req *UpdateSubplotRequest) error {
	req.Title = strings.TrimSpace(req.Title)
	req.LineLabel = strings.ToUpper(strings.TrimSpace(req.LineLabel))
	req.Description = strings.TrimSpace(req.Description)
	req.Status = strings.TrimSpace(req.Status)
	if len([]rune(req.Title)) > 200 || len([]rune(req.LineLabel)) > 10 || len([]rune(req.Description)) > 20_000 {
		return fmt.Errorf("%w: subplot text field exceeds its limit", ErrInvalidStoryData)
	}
	if req.Status != "" {
		switch req.Status {
		case "active", "paused", "stalled", "resolved":
		default:
			return fmt.Errorf("%w: unsupported subplot status %q", ErrInvalidStoryData, req.Status)
		}
	}
	if req.Priority < 0 || req.Priority > 10 {
		return fmt.Errorf("%w: priority must be between 1 and 10 when provided", ErrInvalidStoryData)
	}
	if req.ResolveChapter != nil && (*req.ResolveChapter <= 0 || *req.ResolveChapter > maxImportChapterNum) {
		return fmt.Errorf("%w: resolve_chapter is out of range", ErrInvalidStoryData)
	}
	if req.Tags != nil {
		tags, err := normalizeStoryTags(req.Tags)
		if err != nil {
			return err
		}
		req.Tags = tags
	}
	return nil
}

func normalizeStoryTags(tags []string) ([]string, error) {
	if len(tags) > 50 {
		return nil, fmt.Errorf("%w: tags exceeds 50 entries", ErrInvalidStoryData)
	}
	out := make([]string, 0, len(tags))
	seen := make(map[string]struct{}, len(tags))
	for _, tag := range tags {
		tag = strings.TrimSpace(tag)
		if tag == "" {
			continue
		}
		if len([]rune(tag)) > 100 {
			return nil, fmt.Errorf("%w: tag exceeds 100 characters", ErrInvalidStoryData)
		}
		key := strings.ToLower(tag)
		if _, exists := seen[key]; !exists {
			seen[key] = struct{}{}
			out = append(out, tag)
		}
	}
	return out, nil
}

func nullableTextArray(tags []string) interface{} {
	if tags == nil {
		return nil
	}
	return database.TextArray(tags)
}
