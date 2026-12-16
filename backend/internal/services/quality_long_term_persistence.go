package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
)

func (s *QualityService) saveNarrativeReview(ctx context.Context, report *models.NarrativeReviewReport) error {
	revision, derivedRevision, err := s.narrativeReviewRevisions(ctx, report.ProjectID)
	if err != nil {
		return err
	}
	return s.saveNarrativeReviewAtRevisions(ctx, report, revision, derivedRevision)
}

func (s *QualityService) saveNarrativeReviewAtRevision(
	ctx context.Context,
	report *models.NarrativeReviewReport,
	evidenceRevision int64,
) error {
	_, derivedRevision, err := s.narrativeReviewRevisions(ctx, report.ProjectID)
	if err != nil {
		return err
	}
	return s.saveNarrativeReviewAtRevisions(ctx, report, evidenceRevision, derivedRevision)
}

func (s *QualityService) saveNarrativeReviewAtRevisions(
	ctx context.Context,
	report *models.NarrativeReviewReport,
	evidenceRevision, derivedRevision int64,
) error {
	prepareNarrativeIssueTracking(report.Issues, report.ChapterEnd)
	dimensions, err := json.Marshal(report.Dimensions)
	if err != nil {
		return fmt.Errorf("encode narrative review dimensions: %w", err)
	}
	issues, err := json.Marshal(report.Issues)
	if err != nil {
		return fmt.Errorf("encode narrative review issues: %w", err)
	}
	resolvedIssues, err := json.Marshal(report.ResolvedIssues)
	if err != nil {
		return fmt.Errorf("encode resolved narrative review issues: %w", err)
	}
	resolvedTrackingIDs, err := json.Marshal(report.ResolvedTrackingIDs)
	if err != nil {
		return fmt.Errorf("encode resolved narrative review tracking IDs: %w", err)
	}
	carryForward, err := json.Marshal(report.CarryForward)
	if err != nil {
		return fmt.Errorf("encode narrative review carry-forward: %w", err)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin narrative review persistence: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockOperationTaskLease(ctx, tx, report.ProjectID); err != nil {
		return err
	}
	var currentRevision, currentDerivedRevision int64
	if err := tx.QueryRow(ctx,
		`SELECT narrative_review_revision, derived_review_revision
		 FROM projects WHERE id=$1 FOR UPDATE`,
		report.ProjectID,
	).Scan(&currentRevision, &currentDerivedRevision); err != nil {
		return fmt.Errorf("lock narrative review revisions: %w", err)
	}
	if currentRevision != evidenceRevision {
		return fmt.Errorf("%w: project %s review revision advanced from %d to %d",
			ErrNarrativeReviewEvidenceChanged, report.ProjectID, evidenceRevision, currentRevision)
	}
	if currentDerivedRevision != derivedRevision {
		return fmt.Errorf("%w: project %s derived review revision advanced from %d to %d",
			ErrNarrativeReviewEvidenceChanged, report.ProjectID, derivedRevision, currentDerivedRevision)
	}
	var persistedID string
	var createdAt, updatedAt time.Time
	err = tx.QueryRow(ctx,
		`INSERT INTO narrative_reviews
		 (id, project_id, scope, scope_key, volume_id, chapter_start, chapter_end, trigger,
		  overall_score, passed, dimensions, issues, resolved_issues, resolved_tracking_ids,
		  carry_forward, summary, evidence_digest,
		  evidence_revision, created_at, updated_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,NOW(),NOW())
			 ON CONFLICT (project_id, scope_key, chapter_end, evidence_revision) DO UPDATE SET
		   overall_score=EXCLUDED.overall_score, passed=EXCLUDED.passed,
		   dimensions=EXCLUDED.dimensions, issues=EXCLUDED.issues,
		   resolved_issues=EXCLUDED.resolved_issues,
		   resolved_tracking_ids=EXCLUDED.resolved_tracking_ids,
		   carry_forward=EXCLUDED.carry_forward, summary=EXCLUDED.summary,
		   evidence_digest=EXCLUDED.evidence_digest, evidence_revision=EXCLUDED.evidence_revision,
		   trigger=EXCLUDED.trigger, updated_at=NOW()
		 RETURNING id, created_at, updated_at`,
		report.ID, report.ProjectID, report.Scope, report.ScopeKey, report.VolumeID,
		report.ChapterStart, report.ChapterEnd, report.Trigger, report.OverallScore, report.Passed,
		dimensions, issues, resolvedIssues, resolvedTrackingIDs, carryForward,
		report.Summary, report.EvidenceDigest, evidenceRevision,
	).Scan(&persistedID, &createdAt, &updatedAt)
	if err != nil {
		return fmt.Errorf("save narrative review: %w", err)
	}
	if err := bumpDerivedReviewRevision(ctx, tx, report.ProjectID); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit narrative review: %w", err)
	}
	report.ID = persistedID
	report.EvidenceRevision = evidenceRevision
	report.CreatedAt = createdAt
	report.UpdatedAt = updatedAt
	return nil
}

func (s *QualityService) getNarrativeReviewCheckpoint(
	ctx context.Context,
	projectID, scopeKey string,
	chapterEnd int,
) (*models.NarrativeReviewReport, error) {
	row := s.db.QueryRow(ctx,
		`SELECT id, project_id, scope, scope_key, volume_id, chapter_start, chapter_end, trigger,
		        overall_score, passed, dimensions, issues, resolved_issues, resolved_tracking_ids,
		        carry_forward, summary, evidence_digest,
		        evidence_revision, created_at, updated_at
		 FROM narrative_reviews
		 WHERE project_id=$1 AND scope_key=$2 AND chapter_end=$3
			   AND `+narrativeReviewEvidenceCurrentSQL("narrative_reviews")+``,
		projectID, scopeKey, chapterEnd)
	report, err := scanNarrativeReview(row)
	if errors.Is(err, database.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load narrative review checkpoint: %w", err)
	}
	return report, nil
}

type narrativeReviewScanner interface {
	Scan(...interface{}) error
}

func scanNarrativeReview(scanner narrativeReviewScanner) (*models.NarrativeReviewReport, error) {
	var report models.NarrativeReviewReport
	var dimensions, issues, resolvedIssues, resolvedTrackingIDs, carryForward json.RawMessage
	if err := scanner.Scan(
		&report.ID, &report.ProjectID, &report.Scope, &report.ScopeKey, &report.VolumeID,
		&report.ChapterStart, &report.ChapterEnd, &report.Trigger, &report.OverallScore, &report.Passed,
		rawJSONScanner{dst: &dimensions}, rawJSONScanner{dst: &issues}, rawJSONScanner{dst: &resolvedIssues},
		rawJSONScanner{dst: &resolvedTrackingIDs}, rawJSONScanner{dst: &carryForward},
		&report.Summary, &report.EvidenceDigest, &report.EvidenceRevision, &report.CreatedAt, &report.UpdatedAt,
	); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(dimensions, &report.Dimensions); err != nil {
		return nil, fmt.Errorf("decode narrative review dimensions: %w", err)
	}
	if err := json.Unmarshal(issues, &report.Issues); err != nil {
		return nil, fmt.Errorf("decode narrative review issues: %w", err)
	}
	if err := json.Unmarshal(resolvedIssues, &report.ResolvedIssues); err != nil {
		return nil, fmt.Errorf("decode resolved narrative review issues: %w", err)
	}
	if err := json.Unmarshal(resolvedTrackingIDs, &report.ResolvedTrackingIDs); err != nil {
		return nil, fmt.Errorf("decode resolved narrative review tracking IDs: %w", err)
	}
	if err := json.Unmarshal(carryForward, &report.CarryForward); err != nil {
		return nil, fmt.Errorf("decode narrative review carry-forward: %w", err)
	}
	return &report, nil
}

func (s *QualityService) ListLongTermReviews(
	ctx context.Context,
	projectID, scope string,
	limit int,
) ([]models.NarrativeReviewReport, error) {
	if limit <= 0 {
		limit = 20
	}
	limit = min(limit, 500)
	scope = strings.ToLower(strings.TrimSpace(scope))
	var rows *database.Rows
	var err error
	query := `SELECT id, project_id, scope, scope_key, volume_id, chapter_start, chapter_end, trigger,
	                 overall_score, passed, dimensions, issues, resolved_issues, resolved_tracking_ids,
	                 carry_forward, summary, evidence_digest,
	                 evidence_revision, created_at, updated_at
	          FROM narrative_reviews
	          WHERE project_id=$1
		            AND ` + narrativeReviewEvidenceCurrentSQL("narrative_reviews")
	if scope == "" {
		rows, err = s.db.Query(ctx, query+` ORDER BY chapter_end DESC, updated_at DESC LIMIT $2`, projectID, limit)
	} else if scope == "global" || scope == "volume" {
		rows, err = s.db.Query(ctx, query+` AND scope=$2 ORDER BY chapter_end DESC, updated_at DESC LIMIT $3`, projectID, scope, limit)
	} else {
		return nil, fmt.Errorf("%w: scope must be global or volume", ErrInvalidNarrativeReviewRequest)
	}
	if err != nil {
		return nil, fmt.Errorf("list narrative reviews: %w", err)
	}
	defer rows.Close()
	reports := make([]models.NarrativeReviewReport, 0, limit)
	for rows.Next() {
		report, scanErr := scanNarrativeReview(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		reports = append(reports, *report)
	}
	return reports, rows.Err()
}

func (s *QualityService) InvalidateLongTermReviewsFromChapter(
	ctx context.Context,
	projectID string,
	chapterNum int,
) error {
	if projectID == "" || chapterNum <= 0 {
		return nil
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin long-term review invalidation: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockOperationTaskLease(ctx, tx, projectID); err != nil {
		return err
	}
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return err
	}
	if err := invalidateNarrativeReviewsFromChapter(ctx, tx, projectID, chapterNum); err != nil {
		return err
	}
	// Full rechecks invalidate any in-flight long review built from the deleted
	// checkpoints, even when no short-term report has been rewritten yet.
	if err := bumpDerivedReviewRevision(ctx, tx, projectID); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit long-term review invalidation: %w", err)
	}
	return nil
}
