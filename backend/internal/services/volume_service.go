package services

import (
	"context"
	"errors"
	"fmt"

	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
	"go.uber.org/zap"
)

type VolumeService struct {
	db     *database.DB
	logger *zap.Logger
}

var ErrInvalidVolumeTransition = errors.New("invalid volume status transition")

func NewVolumeService(db *database.DB, logger *zap.Logger) *VolumeService {
	return &VolumeService{db: db, logger: logger}
}

func (s *VolumeService) List(ctx context.Context, projectID string) ([]models.Volume, error) {
	rows, err := s.db.Query(ctx,
		`SELECT id, project_id, volume_num, COALESCE(title, ''), blueprint_id, status,
		        COALESCE(chapter_start, 0), COALESCE(chapter_end, 0), COALESCE(review_comment, ''),
		        COALESCE(ai_cleanup_status, 'pending'), ai_cleanup_task_id,
		        COALESCE(ai_cleanup_stats, '{}'), ai_cleanup_completed_at,
		        COALESCE(chapter_start, 0)>0 AND COALESCE(chapter_end, 0)>=chapter_start
		          AND (SELECT COUNT(*) FROM chapters chapter
		               WHERE chapter.project_id=volumes.project_id
		                 AND (chapter.volume_id IS NULL OR chapter.volume_id=volumes.id)
		                 AND chapter.chapter_num BETWEEN volumes.chapter_start AND volumes.chapter_end
		                 AND chapter.status='approved' AND chapter.post_process_status='completed')
		              = chapter_end-chapter_start+1,
		        created_at, updated_at
		 FROM volumes WHERE project_id = $1 ORDER BY volume_num`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	vols := make([]models.Volume, 0)
	for rows.Next() {
		var v models.Volume
		if err := rows.Scan(&v.ID, &v.ProjectID, &v.VolumeNum, &v.Title, &v.BlueprintID,
			&v.Status, &v.ChapterStart, &v.ChapterEnd, &v.ReviewComment,
			&v.AICleanupStatus, &v.AICleanupTaskID, rawJSONScanner{dst: &v.AICleanupStats},
			&v.AICleanupCompletedAt, &v.AICleanupReady, &v.CreatedAt, &v.UpdatedAt); err != nil {
			return nil, err
		}
		vols = append(vols, v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list volumes rows: %w", err)
	}
	return vols, nil
}

func (s *VolumeService) Get(ctx context.Context, id string) (*models.Volume, error) {
	var v models.Volume
	err := s.db.QueryRow(ctx,
		`SELECT id, project_id, volume_num, COALESCE(title, ''), blueprint_id, status,
		        COALESCE(chapter_start, 0), COALESCE(chapter_end, 0), COALESCE(review_comment, ''),
		        COALESCE(ai_cleanup_status, 'pending'), ai_cleanup_task_id,
		        COALESCE(ai_cleanup_stats, '{}'), ai_cleanup_completed_at,
		        COALESCE(chapter_start, 0)>0 AND COALESCE(chapter_end, 0)>=chapter_start
		          AND (SELECT COUNT(*) FROM chapters chapter
		               WHERE chapter.project_id=volumes.project_id
		                 AND (chapter.volume_id IS NULL OR chapter.volume_id=volumes.id)
		                 AND chapter.chapter_num BETWEEN volumes.chapter_start AND volumes.chapter_end
		                 AND chapter.status='approved' AND chapter.post_process_status='completed')
		              = chapter_end-chapter_start+1,
		        created_at, updated_at
		 FROM volumes WHERE id = $1`, id,
	).Scan(&v.ID, &v.ProjectID, &v.VolumeNum, &v.Title, &v.BlueprintID,
		&v.Status, &v.ChapterStart, &v.ChapterEnd, &v.ReviewComment,
		&v.AICleanupStatus, &v.AICleanupTaskID, rawJSONScanner{dst: &v.AICleanupStats},
		&v.AICleanupCompletedAt, &v.AICleanupReady, &v.CreatedAt, &v.UpdatedAt)
	if errors.Is(err, database.ErrNoRows) {
		return nil, nil
	}
	return &v, err
}

// Keep the state precondition, previous volumes and coverage check in the
// same write. A chapter number is unique within a project, so a full count
// of in-range, settled chapters belonging to this volume proves no gaps.
// Only older volumes with neither bound may use explicit membership alone.
const volumeReviewGuard = `
 AND NOT EXISTS (
   SELECT 1 FROM volumes previous
   WHERE previous.project_id=volumes.project_id
     AND previous.volume_num<volumes.volume_num AND COALESCE(previous.status,'')<>'approved'
 )
 AND EXISTS (
   SELECT 1 FROM chapters ch
   WHERE ch.project_id=volumes.project_id AND ch.volume_id=volumes.id
   GROUP BY ch.volume_id
   HAVING COUNT(*) = SUM(CASE WHEN ch.status='approved' AND ch.post_process_status='completed' THEN 1 ELSE 0 END)
     AND (
       (COALESCE(volumes.chapter_start,0)=0 AND COALESCE(volumes.chapter_end,0)=0)
       OR (volumes.chapter_start>0 AND volumes.chapter_end>=volumes.chapter_start
         AND MIN(ch.chapter_num)=volumes.chapter_start AND MAX(ch.chapter_num)=volumes.chapter_end
         AND COUNT(*)=volumes.chapter_end-volumes.chapter_start+1)
     )
 )`

func (s *VolumeService) SubmitReview(ctx context.Context, id string) error {
	result, err := s.db.Exec(ctx,
		`UPDATE volumes SET status='pending_review', review_comment='', updated_at=NOW()
		 WHERE id=$1 AND status IN ('draft','rejected')`+volumeReviewGuard, id)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return fmt.Errorf("%w: 请确认卷状态、前卷已批准且本卷章节齐全并已审核结算", ErrInvalidVolumeTransition)
	}
	return nil
}

func (s *VolumeService) Approve(ctx context.Context, id, comment string) error {
	result, err := s.db.Exec(ctx,
		`UPDATE volumes SET status='approved', review_comment=$1, updated_at=NOW()
		 WHERE id=$2 AND status='pending_review'`+volumeReviewGuard, comment, id)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return ErrInvalidVolumeTransition
	}
	return nil
}

func (s *VolumeService) Reject(ctx context.Context, id, comment string) error {
	result, err := s.db.Exec(ctx,
		`UPDATE volumes SET status='rejected', review_comment=$1, updated_at=NOW()
		 WHERE id=$2 AND status='pending_review'`,
		comment, id)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return ErrInvalidVolumeTransition
	}
	return nil
}
