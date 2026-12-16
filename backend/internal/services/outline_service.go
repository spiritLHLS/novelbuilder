package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/gateway"
	"github.com/novelbuilder/backend/internal/models"
	"go.uber.org/zap"
)

var (
	ErrOutlineNotFound         = errors.New("outline not found")
	ErrInvalidOutlineLevel     = errors.New("invalid outline level")
	ErrInvalidOutlineParent    = errors.New("invalid outline parent")
	ErrOutlineCycle            = errors.New("outline parent would create a cycle")
	ErrOutlinePositionConflict = errors.New("outline position is already occupied")
	ErrOutlineHasChildren      = errors.New("outline has child nodes")
)

var manualOutlineLevels = map[string]int{"macro": 1, "meso": 2, "micro": 3}

const maxManualOutlineReorderNodes = 2_000

type OutlineService struct {
	db     *database.DB
	ai     *gateway.AIGateway
	logger *zap.Logger
}

type outlinePosition struct {
	ID        string
	ProjectID string
	Level     string
	ParentID  *string
	OrderNum  int
}

func NewOutlineService(db *database.DB, ai *gateway.AIGateway, logger *zap.Logger) *OutlineService {
	return &OutlineService{db: db, ai: ai, logger: logger}
}

func (s *OutlineService) List(ctx context.Context, projectID string) ([]models.Outline, error) {
	return s.list(ctx, projectID, "")
}

func (s *OutlineService) ListManual(ctx context.Context, projectID string) ([]models.Outline, error) {
	return s.list(ctx, projectID, "manual")
}

func (s *OutlineService) ListProject(ctx context.Context, projectID string) ([]models.Outline, error) {
	return s.list(ctx, projectID, "project")
}

func (s *OutlineService) list(ctx context.Context, projectID, scope string) ([]models.Outline, error) {
	where := "project_id = $1"
	switch scope {
	case "manual":
		where += " AND source_ref_id IS NULL AND level IN ('macro', 'meso', 'micro')"
	case "project":
		where += " AND source_ref_id IS NULL"
	}
	rows, err := s.db.Query(ctx,
		`SELECT id, project_id, level, parent_id, order_num, title, content, tension_target, created_at, updated_at
		 FROM outlines WHERE `+where+`
		 ORDER BY CASE level WHEN 'macro' THEN 1 WHEN 'meso' THEN 2 WHEN 'micro' THEN 3 WHEN 'chapter' THEN 4 ELSE 5 END,
		          order_num, created_at, id`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	outlines := make([]models.Outline, 0)
	for rows.Next() {
		var o models.Outline
		if err := rows.Scan(&o.ID, &o.ProjectID, &o.Level, &o.ParentID, &o.OrderNum,
			&o.Title, rawJSONScanner{dst: &o.Content}, &o.TensionTarget, &o.CreatedAt, &o.UpdatedAt); err != nil {
			return nil, err
		}
		if o.Level == "chapter" {
			o.Title = CanonicalChapterOutlineTitle(o.Title, o.OrderNum)
		}
		outlines = append(outlines, o)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list outlines rows: %w", err)
	}
	rows.Close()
	if err := s.canonicalizeListedChapterOutlines(ctx, projectID, outlines); err != nil {
		return nil, err
	}
	return outlines, nil
}

// ListChapterOutlines returns chapter-level outlines, optionally filtered by volume number.
func (s *OutlineService) ListChapterOutlines(ctx context.Context, projectID string, volumeNum *int) ([]models.Outline, error) {
	args := []interface{}{projectID}
	where := "project_id = $1 AND level = 'chapter' AND source_ref_id IS NULL"
	if volumeNum != nil {
		var chapterStart, chapterEnd int
		if err := s.db.QueryRow(ctx,
			`SELECT chapter_start, chapter_end FROM volumes WHERE project_id = $1 AND volume_num = $2`,
			projectID, *volumeNum).Scan(&chapterStart, &chapterEnd); err != nil {
			return nil, fmt.Errorf("get volume range: %w", err)
		}
		where += " AND order_num >= $2 AND order_num <= $3"
		args = append(args, chapterStart, chapterEnd)
	}
	rows, err := s.db.Query(ctx,
		`SELECT id, project_id, level, parent_id, order_num, title, content, tension_target, created_at, updated_at
		 FROM outlines WHERE `+where+` ORDER BY order_num`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	outlines := make([]models.Outline, 0)
	for rows.Next() {
		var o models.Outline
		if err := rows.Scan(&o.ID, &o.ProjectID, &o.Level, &o.ParentID, &o.OrderNum,
			&o.Title, rawJSONScanner{dst: &o.Content}, &o.TensionTarget, &o.CreatedAt, &o.UpdatedAt); err != nil {
			return nil, err
		}
		o.Title = CanonicalChapterOutlineTitle(o.Title, o.OrderNum)
		outlines = append(outlines, o)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list chapter outlines rows: %w", err)
	}
	rows.Close()
	if err := s.canonicalizeListedChapterOutlines(ctx, projectID, outlines); err != nil {
		return nil, err
	}
	return outlines, nil
}

func (s *OutlineService) canonicalizeListedChapterOutlines(
	ctx context.Context,
	projectID string,
	outlines []models.Outline,
) error {
	hasChapter := false
	for _, outline := range outlines {
		if outline.Level == "chapter" {
			hasChapter = true
			break
		}
	}
	if !hasChapter {
		return nil
	}
	rows, err := s.db.Query(ctx,
		`SELECT volume_num, chapter_start, chapter_end
		 FROM volumes WHERE project_id=$1 ORDER BY volume_num`, projectID)
	if err != nil {
		return fmt.Errorf("load chapter outline volume ranges: %w", err)
	}
	defer rows.Close()
	volumes := make([]models.Volume, 0)
	for rows.Next() {
		var volume models.Volume
		if err := rows.Scan(&volume.VolumeNum, &volume.ChapterStart, &volume.ChapterEnd); err != nil {
			return fmt.Errorf("scan chapter outline volume range: %w", err)
		}
		volumes = append(volumes, volume)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read chapter outline volume ranges: %w", err)
	}
	canonicalizeChapterOutlineTitles(outlines, volumes)
	return nil
}

func (s *OutlineService) GetChapterOutline(
	ctx context.Context,
	projectID string,
	chapterNum int,
) (*models.Outline, error) {
	var outline models.Outline
	err := s.db.QueryRow(ctx,
		`SELECT id, project_id, level, parent_id, order_num, title, content,
		        tension_target, created_at, updated_at
		 FROM outlines
		 WHERE project_id=$1 AND level='chapter' AND order_num=$2
		   AND source_ref_id IS NULL
		 ORDER BY updated_at DESC, id DESC LIMIT 1`, projectID, chapterNum,
	).Scan(
		&outline.ID, &outline.ProjectID, &outline.Level, &outline.ParentID,
		&outline.OrderNum, &outline.Title, rawJSONScanner{dst: &outline.Content},
		&outline.TensionTarget, &outline.CreatedAt, &outline.UpdatedAt,
	)
	if errors.Is(err, database.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get chapter outline: %w", err)
	}
	outline.Title = CanonicalChapterOutlineTitle(outline.Title, outline.OrderNum)
	return &outline, nil
}

func (s *OutlineService) Create(
	ctx context.Context,
	projectID, level string,
	parentID *string,
	orderNum int,
	title string,
	content json.RawMessage,
	tension float64,
) (*models.Outline, error) {
	level, parentID, title, content, err := normalizeManualOutlineInput(level, parentID, title, content, tension)
	if err != nil {
		return nil, err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if err := lockOutlineProject(ctx, tx, projectID); err != nil {
		return nil, err
	}
	positions, err := loadManualOutlinePositions(ctx, tx, projectID)
	if err != nil {
		return nil, err
	}
	if err := validateOutlineParent(positions, "", level, parentID); err != nil {
		return nil, err
	}
	if orderNum <= 0 {
		orderNum = nextOutlineOrder(positions, level, parentID, "", "")
	}
	if outlinePositionOccupied(positions, level, parentID, orderNum, "") {
		return nil, ErrOutlinePositionConflict
	}

	var o models.Outline
	if err := tx.QueryRow(ctx,
		`INSERT INTO outlines (id, project_id, level, parent_id, order_num, title, content, tension_target, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, NOW(), NOW())
		 RETURNING id, project_id, level, parent_id, order_num, title, content, tension_target, created_at, updated_at`,
		uuid.New().String(), projectID, level, parentID, orderNum, title, content, tension).Scan(
		&o.ID, &o.ProjectID, &o.Level, &o.ParentID, &o.OrderNum,
		&o.Title, rawJSONScanner{dst: &o.Content}, &o.TensionTarget, &o.CreatedAt, &o.UpdatedAt); err != nil {
		return nil, mapOutlineConstraintError(err)
	}
	if err := invalidateProjectNarrativeReviews(ctx, tx, projectID); err != nil {
		return nil, fmt.Errorf("invalidate long-term reviews: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, mapOutlineConstraintError(err)
	}
	return &o, nil
}

func (s *OutlineService) Update(
	ctx context.Context,
	id, title string,
	content json.RawMessage,
	tension float64,
) (*models.Outline, error) {
	title, content, err := normalizeOutlineContent(title, content, tension)
	if err != nil {
		return nil, err
	}
	var projectID string
	if err := s.db.QueryRow(ctx, `SELECT project_id FROM outlines WHERE id=$1`, id).Scan(&projectID); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return nil, ErrOutlineNotFound
		}
		return nil, err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if err := lockOutlineProject(ctx, tx, projectID); err != nil {
		return nil, err
	}
	var o models.Outline
	if err := tx.QueryRow(ctx,
		`UPDATE outlines SET title = $1, content = $2, tension_target = $3, updated_at = NOW()
		 WHERE id = $4 AND project_id=$5
		 RETURNING id, project_id, level, parent_id, order_num, title, content, tension_target, created_at, updated_at`,
		title, content, tension, id, projectID).Scan(
		&o.ID, &o.ProjectID, &o.Level, &o.ParentID, &o.OrderNum,
		&o.Title, rawJSONScanner{dst: &o.Content}, &o.TensionTarget, &o.CreatedAt, &o.UpdatedAt); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return nil, ErrOutlineNotFound
		}
		return nil, err
	}
	if err := invalidateProjectNarrativeReviews(ctx, tx, o.ProjectID); err != nil {
		return nil, fmt.Errorf("invalidate long-term reviews: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &o, nil
}

func (s *OutlineService) UpdateWithMeta(
	ctx context.Context,
	id, level string,
	parentID *string,
	orderNum int,
	title string,
	content json.RawMessage,
	tension float64,
) (*models.Outline, error) {
	level, parentID, title, content, err := normalizeManualOutlineInput(level, parentID, title, content, tension)
	if err != nil {
		return nil, err
	}
	if orderNum <= 0 {
		return nil, fmt.Errorf("%w: order_num must be positive", ErrOutlinePositionConflict)
	}
	var projectID string
	if err := s.db.QueryRow(ctx, `SELECT project_id FROM outlines WHERE id=$1`, id).Scan(&projectID); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return nil, ErrOutlineNotFound
		}
		return nil, err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if err := lockOutlineProject(ctx, tx, projectID); err != nil {
		return nil, err
	}

	var oldLevel string
	var oldParentID, sourceRefID *string
	var oldOrder int
	if err := tx.QueryRow(ctx,
		`SELECT level, parent_id, order_num, source_ref_id
		 FROM outlines WHERE id=$1 AND project_id=$2 FOR UPDATE`, id, projectID).
		Scan(&oldLevel, &oldParentID, &oldOrder, &sourceRefID); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return nil, ErrOutlineNotFound
		}
		return nil, err
	}
	if sourceRefID != nil || manualOutlineLevels[oldLevel] == 0 {
		return nil, fmt.Errorf("%w: generated and reference outlines cannot be moved here", ErrInvalidOutlineLevel)
	}
	positions, err := loadManualOutlinePositions(ctx, tx, projectID)
	if err != nil {
		return nil, err
	}
	if err := validateOutlineParent(positions, id, level, parentID); err != nil {
		return nil, err
	}

	var occupied *outlinePosition
	for i := range positions {
		pos := &positions[i]
		if pos.ID != id && pos.Level == level && sameOutlineParent(pos.ParentID, parentID) && pos.OrderNum == orderNum {
			occupied = pos
			break
		}
	}
	if occupied != nil {
		if _, err := tx.Exec(ctx, `UPDATE outlines SET order_num=-1, updated_at=NOW() WHERE id=$1`, occupied.ID); err != nil {
			return nil, mapOutlineConstraintError(err)
		}
	}

	var o models.Outline
	if err := tx.QueryRow(ctx,
		`UPDATE outlines SET level=$1, parent_id=$2, order_num=$3, title=$4, content=$5, tension_target=$6, updated_at=NOW()
		 WHERE id=$7
		 RETURNING id, project_id, level, parent_id, order_num, title, content, tension_target, created_at, updated_at`,
		level, parentID, orderNum, title, content, tension, id).Scan(
		&o.ID, &o.ProjectID, &o.Level, &o.ParentID, &o.OrderNum,
		&o.Title, rawJSONScanner{dst: &o.Content}, &o.TensionTarget, &o.CreatedAt, &o.UpdatedAt); err != nil {
		return nil, mapOutlineConstraintError(err)
	}
	if occupied != nil {
		replacement := oldOrder
		if oldLevel != level || !sameOutlineParent(oldParentID, parentID) {
			replacement = nextOutlineOrder(positions, level, parentID, id, occupied.ID)
			if replacement == orderNum {
				replacement += 10
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE outlines SET order_num=$1, updated_at=NOW() WHERE id=$2`, replacement, occupied.ID); err != nil {
			return nil, mapOutlineConstraintError(err)
		}
	}
	if err := invalidateProjectNarrativeReviews(ctx, tx, projectID); err != nil {
		return nil, fmt.Errorf("invalidate long-term reviews: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, mapOutlineConstraintError(err)
	}
	return &o, nil
}

// Reorder atomically replaces one sibling order. The client must submit the full
// target sibling list, preventing a failed multi-request drag operation from
// leaving duplicate or partially updated positions.
func (s *OutlineService) Reorder(
	ctx context.Context,
	projectID, level string,
	parentID *string,
	orderedIDs []string,
) error {
	level = strings.TrimSpace(level)
	parentID = normalizeOutlineParent(parentID)
	if manualOutlineLevels[level] == 0 {
		return ErrInvalidOutlineLevel
	}
	if len(orderedIDs) == 0 || len(orderedIDs) > maxManualOutlineReorderNodes {
		return fmt.Errorf("ordered_ids must contain 1 to %d nodes", maxManualOutlineReorderNodes)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := lockOutlineProject(ctx, tx, projectID); err != nil {
		return err
	}
	positions, err := loadManualOutlinePositions(ctx, tx, projectID)
	if err != nil {
		return err
	}
	byID := make(map[string]outlinePosition, len(positions))
	expected := make(map[string]bool)
	for _, pos := range positions {
		byID[pos.ID] = pos
		if pos.Level == level && sameOutlineParent(pos.ParentID, parentID) {
			expected[pos.ID] = true
		}
	}
	seen := make(map[string]bool, len(orderedIDs))
	movedID := ""
	for _, id := range orderedIDs {
		if seen[id] {
			return fmt.Errorf("ordered_ids contains duplicate node %q", id)
		}
		seen[id] = true
		pos, ok := byID[id]
		if !ok || pos.Level != level {
			return ErrInvalidOutlineParent
		}
		if !expected[id] {
			if movedID != "" {
				return fmt.Errorf("only one node may move between parents at a time")
			}
			movedID = id
			expected[id] = true
		}
	}
	if len(seen) != len(expected) {
		return fmt.Errorf("ordered_ids must contain every target sibling")
	}
	for id := range expected {
		if !seen[id] {
			return fmt.Errorf("ordered_ids is missing target sibling %q", id)
		}
	}
	if err := validateOutlineParent(positions, movedID, level, parentID); err != nil {
		return err
	}
	temporary := make([]int, len(orderedIDs))
	final := make([]int, len(orderedIDs))
	for i := range orderedIDs {
		temporary[i] = -(i + 1)
		final[i] = (i + 1) * 10
	}
	if err := bulkSetOutlineOrder(ctx, tx, projectID, level, parentID, orderedIDs, temporary); err != nil {
		return mapOutlineConstraintError(err)
	}
	if err := bulkSetOutlineOrder(ctx, tx, projectID, level, parentID, orderedIDs, final); err != nil {
		return mapOutlineConstraintError(err)
	}
	if err := invalidateProjectNarrativeReviews(ctx, tx, projectID); err != nil {
		return fmt.Errorf("invalidate long-term reviews: %w", err)
	}
	return mapOutlineConstraintError(tx.Commit(ctx))
}

func (s *OutlineService) Delete(ctx context.Context, id string) error {
	var projectID string
	if err := s.db.QueryRow(ctx, `SELECT project_id FROM outlines WHERE id=$1`, id).Scan(&projectID); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return ErrOutlineNotFound
		}
		return err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := lockOutlineProject(ctx, tx, projectID); err != nil {
		return err
	}
	var lockedID string
	if err := tx.QueryRow(ctx,
		`SELECT id FROM outlines WHERE id=$1 AND project_id=$2 FOR UPDATE`, id, projectID,
	).Scan(&lockedID); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return ErrOutlineNotFound
		}
		return err
	}
	var childCount int
	if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM outlines WHERE parent_id=$1`, id).Scan(&childCount); err != nil {
		return err
	}
	if childCount > 0 {
		return ErrOutlineHasChildren
	}
	if _, err := tx.Exec(ctx, `DELETE FROM outlines WHERE id=$1 AND project_id=$2`, id, projectID); err != nil {
		return err
	}
	if err := invalidateProjectNarrativeReviews(ctx, tx, projectID); err != nil {
		return fmt.Errorf("invalidate long-term reviews: %w", err)
	}
	return tx.Commit(ctx)
}

func normalizeManualOutlineInput(
	level string,
	parentID *string,
	title string,
	content json.RawMessage,
	tension float64,
) (string, *string, string, json.RawMessage, error) {
	level = strings.TrimSpace(level)
	if manualOutlineLevels[level] == 0 {
		return "", nil, "", nil, ErrInvalidOutlineLevel
	}
	title, content, err := normalizeOutlineContent(title, content, tension)
	if err != nil {
		return "", nil, "", nil, err
	}
	return level, normalizeOutlineParent(parentID), title, content, nil
}

func normalizeOutlineContent(title string, content json.RawMessage, tension float64) (string, json.RawMessage, error) {
	title = strings.TrimSpace(title)
	if title == "" || len([]rune(title)) > 300 {
		return "", nil, fmt.Errorf("title must contain 1 to 300 characters")
	}
	if len(content) == 0 {
		content = json.RawMessage(`{}`)
	}
	if !json.Valid(content) {
		return "", nil, fmt.Errorf("content must be valid JSON")
	}
	if math.IsNaN(tension) || math.IsInf(tension, 0) || tension < 0 || tension > 10 {
		return "", nil, fmt.Errorf("tension_target must be between 0 and 10")
	}
	return title, content, nil
}

func normalizeOutlineParent(parentID *string) *string {
	if parentID == nil {
		return nil
	}
	trimmed := strings.TrimSpace(*parentID)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

func lockOutlineProject(ctx context.Context, tx *database.Tx, projectID string) error {
	var id string
	if err := tx.QueryRow(ctx, `SELECT id FROM projects WHERE id=$1 FOR UPDATE`, projectID).Scan(&id); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return ErrProjectNotFound
		}
		return err
	}
	return nil
}

func loadManualOutlinePositions(ctx context.Context, tx *database.Tx, projectID string) ([]outlinePosition, error) {
	rows, err := tx.Query(ctx,
		`SELECT id, project_id, level, parent_id, order_num
		 FROM outlines
		 WHERE project_id=$1 AND source_ref_id IS NULL AND level IN ('macro','meso','micro')
		 ORDER BY level, order_num FOR UPDATE`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	positions := make([]outlinePosition, 0)
	for rows.Next() {
		var pos outlinePosition
		if err := rows.Scan(&pos.ID, &pos.ProjectID, &pos.Level, &pos.ParentID, &pos.OrderNum); err != nil {
			return nil, err
		}
		positions = append(positions, pos)
	}
	return positions, rows.Err()
}

func validateOutlineParent(positions []outlinePosition, nodeID, level string, parentID *string) error {
	if parentID == nil {
		return nil
	}
	if *parentID == nodeID {
		return ErrOutlineCycle
	}
	byID := make(map[string]outlinePosition, len(positions))
	for _, pos := range positions {
		byID[pos.ID] = pos
	}
	parent, ok := byID[*parentID]
	if !ok || parent.ProjectID == "" {
		return ErrInvalidOutlineParent
	}
	if manualOutlineLevels[parent.Level] >= manualOutlineLevels[level] {
		return fmt.Errorf("%w: parent must be at a broader level", ErrInvalidOutlineParent)
	}
	visited := map[string]bool{}
	current := parent
	for {
		if current.ID == nodeID {
			return ErrOutlineCycle
		}
		if visited[current.ID] {
			return ErrOutlineCycle
		}
		visited[current.ID] = true
		if current.ParentID == nil {
			break
		}
		next, ok := byID[*current.ParentID]
		if !ok {
			return ErrInvalidOutlineParent
		}
		current = next
	}
	return nil
}

func outlinePositionOccupied(positions []outlinePosition, level string, parentID *string, orderNum int, excludedID string) bool {
	for _, pos := range positions {
		if pos.ID != excludedID && pos.Level == level && sameOutlineParent(pos.ParentID, parentID) && pos.OrderNum == orderNum {
			return true
		}
	}
	return false
}

func nextOutlineOrder(positions []outlinePosition, level string, parentID *string, excluded ...string) int {
	excludedIDs := make(map[string]bool, len(excluded))
	for _, id := range excluded {
		excludedIDs[id] = true
	}
	maxOrder := 0
	for _, pos := range positions {
		if !excludedIDs[pos.ID] && pos.Level == level && sameOutlineParent(pos.ParentID, parentID) && pos.OrderNum > maxOrder {
			maxOrder = pos.OrderNum
		}
	}
	return ((maxOrder / 10) + 1) * 10
}

func sameOutlineParent(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func bulkSetOutlineOrder(
	ctx context.Context,
	tx *database.Tx,
	projectID, level string,
	parentID *string,
	ids []string,
	orders []int,
) error {
	if len(ids) != len(orders) {
		return errors.New("outline reorder length mismatch")
	}
	// Each row uses its id in CASE and IN plus one order parameter. Reserve the
	// three fixed parameters so every statement stays below the shared
	// SQLite/PostgreSQL parameter budget.
	rowsPerStatement := max(1, (bulkWriteParameterLimit-3)/3)
	for start := 0; start < len(ids); start += rowsPerStatement {
		end := min(len(ids), start+rowsPerStatement)
		args := make([]interface{}, 0, 3*(end-start)+3)
		args = append(args, parentID)
		var cases strings.Builder
		for index, id := range ids[start:end] {
			idArg := len(args) + 1
			args = append(args, id)
			orderArg := len(args) + 1
			args = append(args, orders[start+index])
			fmt.Fprintf(&cases, " WHEN $%d THEN $%d", idArg, orderArg)
		}
		projectArg := len(args) + 1
		args = append(args, projectID)
		levelArg := len(args) + 1
		args = append(args, level)
		in := make([]string, 0, end-start)
		for _, id := range ids[start:end] {
			arg := len(args) + 1
			args = append(args, id)
			in = append(in, fmt.Sprintf("$%d", arg))
		}
		query := fmt.Sprintf(
			`UPDATE outlines SET parent_id=$1, order_num=CASE id%s END, updated_at=NOW()
			 WHERE project_id=$%d AND level=$%d AND source_ref_id IS NULL AND id IN (%s)`,
			cases.String(), projectArg, levelArg, strings.Join(in, ","))
		tag, err := tx.Exec(ctx, query, args...)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != int64(end-start) {
			return ErrInvalidOutlineParent
		}
	}
	return nil
}

func mapOutlineConstraintError(err error) error {
	if err == nil {
		return nil
	}
	message := strings.ToLower(err.Error())
	if strings.Contains(message, "unique constraint") || strings.Contains(message, "duplicate key") {
		return fmt.Errorf("%w: %v", ErrOutlinePositionConflict, err)
	}
	return err
}
