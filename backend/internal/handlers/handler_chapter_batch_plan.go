package handlers

import (
	"context"
	"fmt"

	"github.com/novelbuilder/backend/internal/models"
)

// contiguousVolumePlanEnd verifies all volume ranges after the next writable
// chapter in one query. Overlaps are harmless, but gaps are ambiguous.
func (h *Handler) contiguousVolumePlanEnd(ctx context.Context, projectID string, nextChapter int) (int, bool, error) {
	rows, err := h.projects.DB().Query(ctx,
		`SELECT chapter_start, chapter_end FROM volumes
		 WHERE project_id=$1 ORDER BY chapter_start, chapter_end`, projectID)
	if err != nil {
		return 0, false, fmt.Errorf("load volume plan: %w", err)
	}
	defer rows.Close()

	hasPlan := false
	started := false
	volumeCount := 0
	cursor := nextChapter
	for rows.Next() {
		var start, end int
		if err := rows.Scan(&start, &end); err != nil {
			return 0, false, fmt.Errorf("scan volume plan: %w", err)
		}
		hasPlan = true
		volumeCount++
		if volumeCount > models.MaxSerialVolumes {
			return 0, true, fmt.Errorf("volume plan exceeds the %d-volume limit", models.MaxSerialVolumes)
		}
		if start <= 0 || end < start {
			return 0, true, fmt.Errorf("volume plan contains an invalid chapter range")
		}
		if end < cursor {
			continue
		}
		if start > cursor {
			if started {
				return 0, true, fmt.Errorf("volume plan has a gap before chapter %d", start)
			}
			return cursor - 1, true, nil
		}
		started = true
		if end >= cursor {
			cursor = end + 1
		}
	}
	if err := rows.Err(); err != nil {
		return 0, hasPlan, fmt.Errorf("iterate volume plan: %w", err)
	}
	return cursor - 1, hasPlan, nil
}

func (h *Handler) countChapterOutlines(ctx context.Context, projectID string, startChapter, endChapter int) (int, error) {
	var count int
	err := h.projects.DB().QueryRow(ctx,
		`SELECT COUNT(DISTINCT order_num) FROM outlines
		 WHERE project_id=$1 AND level='chapter' AND source_ref_id IS NULL
		   AND order_num BETWEEN $2 AND $3`,
		projectID, startChapter, endChapter).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("count chapter outlines: %w", err)
	}
	return count, nil
}
