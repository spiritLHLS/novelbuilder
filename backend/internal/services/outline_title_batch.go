package services

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
)

const (
	maxChapterOutlineTitleUpdates = 10_000
	chapterTitleUpdateChunkSize   = 150
)

var ErrInvalidChapterOutlineTitleBatch = errors.New("invalid chapter outline title batch")

type ChapterOutlineTitleUpdate struct {
	OrderNum      int      `json:"order_num"`
	Title         string   `json:"title"`
	TensionTarget *float64 `json:"tension_target,omitempty"`
}

// BatchUpdateChapterTitles applies validated title and optional tension-plan
// replacements without rebuilding outlines or changing IDs, events, or
// hierarchy. Provider work must be completed before calling this method.
func (s *OutlineService) BatchUpdateChapterTitles(
	ctx context.Context,
	projectID string,
	updates []ChapterOutlineTitleUpdate,
) (int, error) {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return 0, invalidChapterOutlineTitleBatch("project id is required")
	}
	if len(updates) == 0 || len(updates) > maxChapterOutlineTitleUpdates {
		return 0, invalidChapterOutlineTitleBatch(
			"titles must contain between 1 and %d items", maxChapterOutlineTitleUpdates,
		)
	}

	normalized := make([]ChapterOutlineTitleUpdate, len(updates))
	seen := make(map[int]struct{}, len(updates))
	for index, update := range updates {
		if update.OrderNum <= 0 {
			return 0, invalidChapterOutlineTitleBatch("titles[%d].order_num must be positive", index)
		}
		if _, exists := seen[update.OrderNum]; exists {
			return 0, invalidChapterOutlineTitleBatch("duplicate order_num %d", update.OrderNum)
		}
		seen[update.OrderNum] = struct{}{}
		title := CanonicalChapterOutlineTitle(update.Title, update.OrderNum)
		if title == "" {
			return 0, invalidChapterOutlineTitleBatch("titles[%d].title is required", index)
		}
		if len([]rune(title)) > maxCanonicalChapterTitleRunes {
			return 0, invalidChapterOutlineTitleBatch(
				"titles[%d].title exceeds %d characters", index, maxCanonicalChapterTitleRunes,
			)
		}
		if update.TensionTarget != nil && (math.IsNaN(*update.TensionTarget) ||
			math.IsInf(*update.TensionTarget, 0) || *update.TensionTarget < 0 || *update.TensionTarget > 10) {
			return 0, invalidChapterOutlineTitleBatch(
				"titles[%d].tension_target must be between 0 and 10", index,
			)
		}
		normalized[index] = ChapterOutlineTitleUpdate{
			OrderNum: update.OrderNum, Title: title, TensionTarget: update.TensionTarget,
		}
	}
	sort.Slice(normalized, func(i, j int) bool { return normalized[i].OrderNum < normalized[j].OrderNum })

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin chapter outline title update: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockOutlineProject(ctx, tx, projectID); err != nil {
		return 0, err
	}

	rows, err := tx.Query(ctx,
		`SELECT order_num, title, tension_target
		 FROM outlines
		 WHERE project_id=$1 AND level='chapter' AND source_ref_id IS NULL
		 ORDER BY order_num FOR UPDATE`, projectID)
	if err != nil {
		return 0, fmt.Errorf("load chapter outlines for title update: %w", err)
	}
	type existingChapterOutlinePlan struct {
		title   string
		tension float64
	}
	existing := make(map[int]existingChapterOutlinePlan)
	for rows.Next() {
		var orderNum int
		var plan existingChapterOutlinePlan
		if err := rows.Scan(&orderNum, &plan.title, &plan.tension); err != nil {
			rows.Close()
			return 0, fmt.Errorf("scan chapter outline title: %w", err)
		}
		existing[orderNum] = plan
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, fmt.Errorf("read chapter outline titles: %w", err)
	}
	rows.Close()
	volumeRows, err := tx.Query(ctx,
		`SELECT volume_num, chapter_start, chapter_end
		 FROM volumes WHERE project_id=$1 ORDER BY volume_num`, projectID)
	if err != nil {
		return 0, fmt.Errorf("load volume ranges for title update: %w", err)
	}
	volumes := make([]models.Volume, 0)
	for volumeRows.Next() {
		var volume models.Volume
		if err := volumeRows.Scan(&volume.VolumeNum, &volume.ChapterStart, &volume.ChapterEnd); err != nil {
			volumeRows.Close()
			return 0, fmt.Errorf("scan volume range for title update: %w", err)
		}
		volumes = append(volumes, volume)
	}
	if err := volumeRows.Err(); err != nil {
		volumeRows.Close()
		return 0, fmt.Errorf("read volume ranges for title update: %w", err)
	}
	volumeRows.Close()

	changed := make([]ChapterOutlineTitleUpdate, 0, len(normalized))
	finalTitles := make(map[int]string, len(existing))
	for orderNum, plan := range existing {
		finalTitles[orderNum] = plan.title
	}
	for _, update := range normalized {
		current, exists := existing[update.OrderNum]
		if !exists {
			return 0, invalidChapterOutlineTitleBatch(
				"chapter outline %d does not exist in project", update.OrderNum,
			)
		}
		tensionChanged := update.TensionTarget != nil && current.tension != *update.TensionTarget
		if current.title != update.Title || tensionChanged {
			changed = append(changed, update)
		}
		finalTitles[update.OrderNum] = update.Title
	}
	orders := make([]int, 0, len(finalTitles))
	for orderNum := range finalTitles {
		orders = append(orders, orderNum)
	}
	sort.Ints(orders)
	usedByVolume := make(map[int]map[string]int)
	for _, orderNum := range orders {
		volumeNum := chapterOutlineVolumeNum(orderNum, volumes)
		used := usedByVolume[volumeNum]
		if used == nil {
			used = make(map[string]int)
			usedByVolume[volumeNum] = used
		}
		key := normalizeChapterOutlineTitle(finalTitles[orderNum])
		if previous, duplicate := used[key]; duplicate {
			return 0, invalidChapterOutlineTitleBatch(
				"chapter outlines %d and %d duplicate title %q in volume %d",
				previous, orderNum, finalTitles[orderNum], volumeNum,
			)
		}
		used[key] = orderNum
	}

	for offset := 0; offset < len(changed); offset += chapterTitleUpdateChunkSize {
		end := min(len(changed), offset+chapterTitleUpdateChunkSize)
		if err := bulkUpdateChapterOutlineTitles(ctx, tx, projectID, changed[offset:end]); err != nil {
			return 0, err
		}
	}
	if len(changed) > 0 {
		if err := invalidateProjectNarrativeReviews(ctx, tx, projectID); err != nil {
			return 0, fmt.Errorf("invalidate long-term reviews after title update: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit chapter outline title update: %w", err)
	}
	return len(changed), nil
}

func bulkUpdateChapterOutlineTitles(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
	updates []ChapterOutlineTitleUpdate,
) error {
	if len(updates) == 0 {
		return nil
	}
	args := make([]interface{}, 0, len(updates)*5+1)
	var titleCases, tensionCases strings.Builder
	for _, update := range updates {
		orderArg := len(args) + 1
		args = append(args, update.OrderNum)
		titleArg := len(args) + 1
		args = append(args, update.Title)
		tensionArg := len(args) + 1
		var tension interface{}
		if update.TensionTarget != nil {
			tension = *update.TensionTarget
		}
		args = append(args, tension)
		fmt.Fprintf(&titleCases, " WHEN $%d THEN $%d", orderArg, titleArg)
		fmt.Fprintf(&tensionCases, " WHEN $%d THEN COALESCE($%d,tension_target)", orderArg, tensionArg)
	}
	projectArg := len(args) + 1
	args = append(args, projectID)
	in := make([]string, 0, len(updates))
	for _, update := range updates {
		arg := len(args) + 1
		args = append(args, update.OrderNum)
		in = append(in, fmt.Sprintf("$%d", arg))
	}
	query := fmt.Sprintf(
		`UPDATE outlines
		 SET title=CASE order_num%s ELSE title END,
		     tension_target=CASE order_num%s ELSE tension_target END,
		     updated_at=NOW()
		 WHERE project_id=$%d AND level='chapter' AND source_ref_id IS NULL
		   AND order_num IN (%s)`,
		titleCases.String(), tensionCases.String(), projectArg, strings.Join(in, ","),
	)
	tag, err := tx.Exec(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("update chapter outline title batch: %w", err)
	}
	if tag.RowsAffected() != int64(len(updates)) {
		return invalidChapterOutlineTitleBatch(
			"updated %d chapter outlines, expected %d", tag.RowsAffected(), len(updates),
		)
	}
	return nil
}

func invalidChapterOutlineTitleBatch(format string, args ...interface{}) error {
	return fmt.Errorf("%w: %s", ErrInvalidChapterOutlineTitleBatch, fmt.Sprintf(format, args...))
}
