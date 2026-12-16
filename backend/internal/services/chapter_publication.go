package services

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
	"github.com/novelbuilder/backend/internal/workflow"
)

// Historical status-only approvals at revision zero remain readable. Once a
// chapter has versioned evidence or a creative-input invalidation, publication
// requires a current, finalizable report.
func chapterReviewAllowsPublication(raw json.RawMessage, version int, revision int64) bool {
	var report models.QualityReport
	err := json.Unmarshal(raw, &report)
	if revision == 0 && report.ChapterVersion == 0 {
		return true
	}
	return err == nil && models.ShortTermQualityReportPassesFinalizationAtRevision(&report, version, revision)
}

// VerifyPublicationChapters fences the exact versions whose text will be sent
// remotely. The caller holds the project row and records its durable upload
// claims in this same transaction before releasing these chapter locks.
func (s *ChapterService) VerifyPublicationChapters(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
	expectedVersions map[string]int,
) error {
	if len(expectedVersions) == 0 {
		return fmt.Errorf("publication requires chapter versions")
	}
	ids := make([]string, 0, len(expectedVersions))
	for id, version := range expectedVersions {
		if id == "" || version <= 0 {
			return fmt.Errorf("publication requires positive chapter versions")
		}
		ids = append(ids, id)
	}
	rows, err := tx.Query(ctx, `SELECT chapter.id,chapter.version,chapter.status,
		COALESCE(chapter.post_process_status,'not_required'),COALESCE(chapter.quality_report,'{}'),
		`+shortReviewEvidenceMinimumRevisionSQL("chapter")+`
		FROM chapters chapter WHERE chapter.project_id=$1 AND chapter.id=ANY($2::uuid[])
		ORDER BY chapter.chapter_num FOR UPDATE`, projectID, ids)
	if err != nil {
		return fmt.Errorf("lock publication evidence: %w", err)
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var id, status, postProcess string
		var version int
		var revision int64
		var report json.RawMessage
		if err := rows.Scan(&id, &version, &status, &postProcess, rawJSONScanner{dst: &report}, &revision); err != nil {
			return err
		}
		if version != expectedVersions[id] {
			return fmt.Errorf("%w: publication text changed for chapter %s", workflow.ErrOptimisticLock, id)
		}
		if status != "approved" || postProcess != "completed" || !chapterReviewAllowsPublication(report, version, revision) {
			return fmt.Errorf("chapter %s requires current review and completed settlement before publication", id)
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if count != len(expectedVersions) {
		return fmt.Errorf("all publication chapters must belong to the project")
	}
	return nil
}
