package services

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/novelbuilder/backend/internal/models"
)

// QualityReviewTarget is the stable identity needed by a project-wide short
// review. Related narrative context is loaded by RunFullCheck for each chapter.
type QualityReviewTarget struct {
	ID         string
	ChapterNum int
}

// QualityReviewSnapshot counts current targets and reports without loading
// chapter bodies. It is used between the short and long layers to detect edits
// that invalidated an already-processed report.
func (s *QualityService) QualityReviewSnapshot(
	ctx context.Context,
	projectID string,
	endChapter int,
) (total, reviewed int, err error) {
	rows, err := s.db.Query(ctx,
		`SELECT chapter.version, COALESCE(chapter.quality_report, '{}'),
		        `+shortReviewEvidenceMinimumRevisionSQL("chapter")+`
		 FROM chapters chapter
		 JOIN projects project ON project.id=chapter.project_id
		 WHERE chapter.project_id=$1 AND chapter.chapter_num<=$2
		   AND TRIM(COALESCE(chapter.content, ''))<>''`,
		projectID, endChapter)
	if err != nil {
		return 0, 0, fmt.Errorf("load quality review snapshot: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		total++
		var chapterVersion int
		var qualityRevision int64
		var raw json.RawMessage
		if err := rows.Scan(&chapterVersion, rawJSONScanner{dst: &raw}, &qualityRevision); err != nil {
			return 0, 0, fmt.Errorf("scan quality review snapshot: %w", err)
		}
		var report models.QualityReport
		if err := json.Unmarshal(raw, &report); err != nil {
			return 0, 0, fmt.Errorf("decode quality review snapshot: %w", err)
		}
		if qualityReportReviewedForVersionAtRevision(&report, chapterVersion, qualityRevision) {
			reviewed++
		}
	}
	if err := rows.Err(); err != nil {
		return 0, 0, fmt.Errorf("iterate quality review snapshot: %w", err)
	}
	return total, reviewed, nil
}

// QualityReviewBounds captures the chapter range at enqueue time. Chapters
// generated later belong to a subsequent audit instead of silently extending a
// task that may already have been running for hours.
func (s *QualityService) QualityReviewBounds(ctx context.Context, projectID string) (count, endChapter int, err error) {
	err = s.db.QueryRow(ctx,
		`SELECT COUNT(*), COALESCE(MAX(chapter_num), 0)
		 FROM chapters
		 WHERE project_id=$1 AND TRIM(COALESCE(content, ''))<>''`,
		projectID,
	).Scan(&count, &endChapter)
	if err != nil {
		return 0, 0, fmt.Errorf("load quality review bounds: %w", err)
	}
	return count, endChapter, nil
}

// QualityReviewTargets loads a resumable slice in one ordered query. The
// expensive per-chapter work is the intentional review itself, not row-by-row
// relationship hydration.
func (s *QualityService) QualityReviewTargets(
	ctx context.Context,
	projectID string,
	startChapter, endChapter int,
) ([]QualityReviewTarget, error) {
	if startChapter <= 0 {
		startChapter = 1
	}
	if endChapter < startChapter {
		return []QualityReviewTarget{}, nil
	}
	rows, err := s.db.Query(ctx,
		`SELECT id, chapter_num
		 FROM chapters
		 WHERE project_id=$1 AND chapter_num>=$2 AND chapter_num<=$3
		   AND TRIM(COALESCE(content, ''))<>''
		 ORDER BY chapter_num, id`,
		projectID, startChapter, endChapter,
	)
	if err != nil {
		return nil, fmt.Errorf("load quality review targets: %w", err)
	}
	defer rows.Close()

	targets := make([]QualityReviewTarget, 0)
	for rows.Next() {
		var target QualityReviewTarget
		if err := rows.Scan(&target.ID, &target.ChapterNum); err != nil {
			return nil, fmt.Errorf("scan quality review target: %w", err)
		}
		targets = append(targets, target)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate quality review targets: %w", err)
	}
	return targets, nil
}

// LongTermReviewCheckpointPlan reconstructs the normal bounded checkpoints and
// always closes the current full-recheck boundary with a global report. All
// approved chapter and volume relationships are obtained in one query. A
// chapter whose volume_id is absent is associated by its planned range, which
// also keeps imported chapters covered.
func (s *QualityService) LongTermReviewCheckpointPlan(
	ctx context.Context,
	projectID string,
	endChapter int,
) ([]models.RunNarrativeReviewRequest, error) {
	rows, err := s.db.Query(ctx,
		`WITH approved AS (
		   SELECT id, project_id, volume_id, chapter_num
		   FROM chapters
		   WHERE project_id=$1 AND status='approved' AND chapter_num<=$2
		 ), volume_matches AS (
		   SELECT approved.id AS chapter_id, approved.chapter_num,
		          volume.id AS matched_volume_id, volume.chapter_end AS matched_volume_end,
		          ROW_NUMBER() OVER (
		            PARTITION BY approved.id
		            ORDER BY CASE WHEN volume.id=approved.volume_id THEN 0 ELSE 1 END,
		                     volume.volume_num, volume.id
		          ) AS match_rank
		   FROM approved
		   LEFT JOIN volumes volume
		     ON volume.project_id=approved.project_id
		    AND (volume.id=approved.volume_id
		         OR approved.chapter_num BETWEEN volume.chapter_start AND volume.chapter_end)
		 ), project_bounds AS (
		   SELECT CASE WHEN EXISTS(SELECT 1 FROM book_blueprints WHERE project_id=$1 AND plan_mode='serial') THEN 0
		   ELSE COALESCE(MAX(chapter_end),0) END AS planned_end
		   FROM volumes WHERE project_id=$1
		 )
		 SELECT match.chapter_num,
		        COALESCE(CAST(match.matched_volume_id AS TEXT),''),
		        COALESCE(match.matched_volume_end,match.chapter_num),
		        bounds.planned_end
		 FROM volume_matches match
		 CROSS JOIN project_bounds bounds
		 WHERE match.match_rank=1
		 ORDER BY match.chapter_num, match.chapter_id`,
		projectID, endChapter,
	)
	if err != nil {
		return nil, fmt.Errorf("load long-term review checkpoint plan: %w", err)
	}
	defer rows.Close()

	requests := make([]models.RunNarrativeReviewRequest, 0)
	globalEnds := make(map[int]struct{})
	lastApproved := 0
	for rows.Next() {
		var chapterNum, volumeEnd, finalChapter int
		var volumeID string
		if err := rows.Scan(&chapterNum, &volumeID, &volumeEnd, &finalChapter); err != nil {
			return nil, fmt.Errorf("scan long-term review checkpoint plan: %w", err)
		}
		chapterRequests := longTermReviewRequestsForChapter(
			chapterNum, volumeEnd, finalChapter, volumeID,
		)
		for _, request := range chapterRequests {
			if request.Scope == "global" {
				globalEnds[request.ChapterEnd] = struct{}{}
			}
			requests = append(requests, request)
		}
		lastApproved = chapterNum
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate long-term review checkpoint plan: %w", err)
	}
	if lastApproved > 0 {
		if _, exists := globalEnds[lastApproved]; !exists {
			requests = append(requests, models.RunNarrativeReviewRequest{
				Scope: "global", ChapterEnd: lastApproved, Trigger: "full_recheck_boundary",
			})
		}
	}
	return requests, nil
}
