package services

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
)

// CurrentShortTermQualityPolicyVersion changes whenever a persisted short
// review would not have executed the current hard gates. Reports from an older
// policy remain useful rewrite evidence, but they cannot approve or skip a
// chapter under newer code.
const CurrentShortTermQualityPolicyVersion = models.CurrentShortTermQualityPolicyVersion

// OutdatedQualityPolicyBoundary returns the earliest approved chapter that
// cannot be trusted under the current hard-gate policy. It performs one ordered
// read and does not mutate project state.
func (s *ChapterService) OutdatedQualityPolicyBoundary(
	ctx context.Context,
	projectID string,
	endChapter int,
) (int, error) {
	if projectID == "" || endChapter <= 0 {
		return 0, nil
	}
	rows, err := s.db.Query(ctx,
		`SELECT chapter.chapter_num, chapter.version, COALESCE(chapter.quality_report,'{}'),
		        `+shortReviewEvidenceMinimumRevisionSQL("chapter")+`
		 FROM chapters chapter
		 JOIN projects project ON project.id=chapter.project_id
		 WHERE chapter.project_id=$1 AND chapter.chapter_num<=$2 AND chapter.status='approved'
		 ORDER BY chapter.chapter_num`, projectID, endChapter)
	if err != nil {
		return 0, fmt.Errorf("load approved chapter quality policies: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var chapterNum, chapterVersion int
		var qualityRevision int64
		var raw json.RawMessage
		if err := rows.Scan(&chapterNum, &chapterVersion, rawJSONScanner{dst: &raw}, &qualityRevision); err != nil {
			return 0, fmt.Errorf("scan approved chapter quality policy: %w", err)
		}
		var report models.QualityReport
		if json.Unmarshal(raw, &report) != nil || report.ChapterVersion != chapterVersion ||
			!qualityReportPassesApprovalAtRevision(&report, chapterVersion, qualityRevision) {
			return chapterNum, nil
		}
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("iterate approved chapter quality policies: %w", err)
	}
	return 0, nil
}

// InvalidateOutdatedQualityPolicy atomically reverses the settled suffix from
// the first approved chapter whose report predates the current policy. The
// transaction contains database work only; model review and rewriting happen
// later, one chapter at a time, after the canonical story state is restored.
func (s *ChapterService) InvalidateOutdatedQualityPolicy(
	ctx context.Context,
	projectID string,
	endChapter int,
) (int, error) {
	if projectID == "" || endChapter <= 0 {
		return 0, nil
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin quality policy invalidation: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockOperationTaskLease(ctx, tx, projectID); err != nil {
		return 0, err
	}
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return 0, err
	}

	rows, err := tx.Query(ctx,
		`SELECT chapter.id, chapter.chapter_num, chapter.version, COALESCE(chapter.quality_report,'{}'),
		        `+shortReviewEvidenceMinimumRevisionSQL("chapter")+`
		 FROM chapters chapter
		 JOIN projects project ON project.id=chapter.project_id
		 WHERE chapter.project_id=$1 AND chapter.chapter_num<=$2 AND chapter.status='approved'
		 ORDER BY chapter.chapter_num`, projectID, endChapter)
	if err != nil {
		return 0, fmt.Errorf("load approved chapter quality policies: %w", err)
	}
	var boundaryID string
	boundaryChapter := 0
	for rows.Next() {
		var chapterID string
		var chapterNum, chapterVersion int
		var qualityRevision int64
		var raw json.RawMessage
		if err := rows.Scan(
			&chapterID, &chapterNum, &chapterVersion, rawJSONScanner{dst: &raw}, &qualityRevision,
		); err != nil {
			rows.Close()
			return 0, fmt.Errorf("scan approved chapter quality policy: %w", err)
		}
		var report models.QualityReport
		decodeErr := json.Unmarshal(raw, &report)
		current := decodeErr == nil && report.ChapterVersion == chapterVersion &&
			qualityReportPassesApprovalAtRevision(&report, chapterVersion, qualityRevision)
		if !current {
			boundaryID = chapterID
			boundaryChapter = chapterNum
			break
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, fmt.Errorf("iterate approved chapter quality policies: %w", err)
	}
	rows.Close()
	if boundaryChapter == 0 {
		return 0, nil
	}

	if _, err := rollbackChapterSettlementTx(ctx, tx, boundaryID); err != nil {
		return 0, mapChapterMutationError(err)
	}
	if _, err := tx.Exec(ctx,
		`UPDATE chapters
		 SET status=CASE WHEN status='approved' THEN 'needs_recheck' ELSE status END,
		     post_process_status=CASE WHEN status='approved' THEN 'pending' ELSE post_process_status END,
		     post_process_attempt_id=CASE WHEN status='approved' THEN NULL ELSE post_process_attempt_id END,
		     post_process_started_at=CASE WHEN status='approved' THEN NULL ELSE post_process_started_at END,
		     post_processed_at=CASE WHEN status='approved' THEN NULL ELSE post_processed_at END,
		     updated_at=NOW()
		 WHERE project_id=$1 AND chapter_num>=$2`, projectID, boundaryChapter,
	); err != nil {
		return 0, fmt.Errorf("mark outdated quality suffix for recheck: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`UPDATE workflow_steps
		 SET status='needs_recheck', version=version+1, reviewed_at=NULL
		 WHERE output_ref IN (
		   SELECT id FROM chapters WHERE project_id=$1 AND chapter_num>=$2
		 ) AND status<>'needs_recheck'`, projectID, boundaryChapter,
	); err != nil {
		return 0, fmt.Errorf("mark outdated workflow suffix for recheck: %w", err)
	}
	if err := invalidateReviewsForQualityPolicy(ctx, tx, projectID, boundaryChapter); err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit quality policy invalidation: %w", err)
	}
	s.invalidateChapterCachesForReprocessing(ctx, &models.Chapter{
		ID: boundaryID, ProjectID: projectID, ChapterNum: boundaryChapter,
	})
	return boundaryChapter, nil
}

func invalidateReviewsForQualityPolicy(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
	boundaryChapter int,
) error {
	return advanceProjectReviewRevisionsFromChapterTx(
		ctx, tx, projectID, boundaryChapter, boundaryChapter,
	)
}
