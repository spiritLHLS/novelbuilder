package services

import (
	"context"
	"fmt"

	"github.com/novelbuilder/backend/internal/database"
)

type preserveDownstreamShortReviewsContextKey struct{}

func withPreservedDownstreamShortReviews(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, preserveDownstreamShortReviewsContextKey{}, true)
}

func shouldPreserveDownstreamShortReviews(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	preserve, _ := ctx.Value(preserveDownstreamShortReviewsContextKey{}).(bool)
	return preserve
}

type narrativeReviewExecutor interface {
	Exec(context.Context, string, ...interface{}) (database.CommandTag, error)
	QueryRow(context.Context, string, ...interface{}) *database.Row
}

const (
	reviewEvidenceKindNarrative = "narrative"
	reviewEvidenceKindQuality   = "quality"
)

// shortReviewEvidenceMinimumRevisionSQL returns the newest invalidation that
// reaches a chapter. A report at that revision or newer remains current; older
// reports remain stored but cannot approve or feed a later review.
func shortReviewEvidenceMinimumRevisionSQL(chapterAlias string) string {
	return fmt.Sprintf(`COALESCE((
		SELECT MAX(invalidation.revision)
		FROM review_evidence_invalidations invalidation
		WHERE invalidation.project_id=%s.project_id
		  AND invalidation.evidence_kind='%s'
		  AND invalidation.chapter_start<=%s.chapter_num
	),0)`, chapterAlias, reviewEvidenceKindQuality, chapterAlias)
}

// narrativeReviewEvidenceCurrentSQL keeps a checkpoint visible only when no
// newer range invalidation reaches its final chapter. It is intentionally a
// single indexed SQL predicate rather than a per-review existence query.
func narrativeReviewEvidenceCurrentSQL(reviewAlias string) string {
	return fmt.Sprintf(`NOT EXISTS (
		SELECT 1 FROM review_evidence_invalidations invalidation
		WHERE invalidation.project_id=%s.project_id
		  AND invalidation.evidence_kind='%s'
		  AND invalidation.chapter_start<=%s.chapter_end
		  AND invalidation.revision>%s.evidence_revision
	)`, reviewAlias, reviewEvidenceKindNarrative, reviewAlias, reviewAlias)
}

// auditReportEvidenceCurrentSQL applies the same range fences to sidecar audit
// output. Audits are chapter-scoped, so both their quality and narrative
// revisions are compared against invalidations that reach that chapter.
func auditReportEvidenceCurrentSQL(auditAlias, chapterAlias string) string {
	return fmt.Sprintf(`NOT EXISTS (
		SELECT 1 FROM review_evidence_invalidations invalidation
		WHERE invalidation.project_id=%s.project_id
		  AND invalidation.evidence_kind='%s'
		  AND invalidation.chapter_start<=%s.chapter_num
		  AND invalidation.revision>%s.evidence_revision
	) AND NOT EXISTS (
		SELECT 1 FROM review_evidence_invalidations invalidation
		WHERE invalidation.project_id=%s.project_id
		  AND invalidation.evidence_kind='%s'
		  AND invalidation.chapter_start<=%s.chapter_num
		  AND invalidation.revision>%s.narrative_revision
	)`, auditAlias, reviewEvidenceKindQuality, chapterAlias, auditAlias,
		auditAlias, reviewEvidenceKindNarrative, chapterAlias, auditAlias)
}

// withReviewEvidenceInvalidationTx keeps standalone callers atomic while
// allowing normal business mutations to share their already-open transaction.
// A revision counter without its corresponding range event would be unsafe: it
// could accidentally make a stale report appear current after a restart.
func withReviewEvidenceInvalidationTx(
	ctx context.Context,
	executor narrativeReviewExecutor,
	fn func(*database.Tx) error,
) error {
	switch value := executor.(type) {
	case *database.Tx:
		return fn(value)
	case *database.DB:
		tx, err := value.Begin(ctx)
		if err != nil {
			return err
		}
		defer tx.Rollback(ctx)
		if err := fn(tx); err != nil {
			return err
		}
		return tx.Commit(ctx)
	default:
		return fmt.Errorf("unsupported review invalidation executor %T", executor)
	}
}

func lockProjectForReviewMutation(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
) error {
	if projectID == "" {
		return nil
	}
	var lockedID string
	if err := tx.QueryRow(ctx,
		`SELECT id FROM projects WHERE id=$1 FOR UPDATE`, projectID,
	).Scan(&lockedID); err != nil {
		return fmt.Errorf("lock project review state: %w", err)
	}
	return nil
}

// prepareChapterInsertionReviewState serializes chapter-number inserts per
// project and invalidates review evidence only when a chapter is inserted
// before already persisted narrative content. A normal tail append cannot
// change the evidence used by earlier checkpoints, so it must not make every
// existing chapter audit stale.
func prepareChapterInsertionReviewState(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
	chapterNum int,
) error {
	if projectID == "" || chapterNum <= 0 {
		return nil
	}
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return err
	}
	var hasDownstreamChapter bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(
		   SELECT 1 FROM chapters WHERE project_id=$1 AND chapter_num>$2
		 )`, projectID, chapterNum,
	).Scan(&hasDownstreamChapter); err != nil {
		return fmt.Errorf("inspect downstream chapter evidence: %w", err)
	}
	if !hasDownstreamChapter {
		return nil
	}
	return invalidateNarrativeAndQualityReviewsFromChapter(
		ctx, tx, projectID, chapterNum,
	)
}

func bumpNarrativeReviewRevision(
	ctx context.Context,
	executor narrativeReviewExecutor,
	projectID string,
) error {
	return advanceProjectReviewRevisionsFromChapter(ctx, executor, projectID, 1, 0)
}

func bumpDerivedReviewRevision(
	ctx context.Context,
	executor narrativeReviewExecutor,
	projectID string,
) error {
	if projectID == "" {
		return nil
	}
	result, err := executor.Exec(ctx,
		`UPDATE projects
		 SET derived_review_revision=derived_review_revision+1
		 WHERE id=$1`, projectID)
	if err != nil {
		return fmt.Errorf("advance derived review revision: %w", err)
	}
	if result.RowsAffected() == 0 {
		return fmt.Errorf("advance derived review revision: project %s not found", projectID)
	}
	return nil
}

func invalidateProjectNarrativeReviews(
	ctx context.Context,
	executor narrativeReviewExecutor,
	projectID string,
) error {
	if projectID == "" {
		return nil
	}
	return withReviewEvidenceInvalidationTx(ctx, executor, func(tx *database.Tx) error {
		// A project-wide canon or input change may touch thousands of chapters.
		// Advance compact range fences instead of rewriting every report while the
		// caller still holds its business transaction. Old evidence stays auditable.
		if err := advanceProjectReviewRevisionsFromChapterTx(ctx, tx, projectID, 1, 1); err != nil {
			return err
		}
		return invalidateProjectVolumeAICleanup(ctx, tx, projectID)
	})
}

// advanceProjectReviewRevisions atomically fences all existing review evidence
// behind a new project revision. It deliberately performs no chapter or review
// table sweep so ordinary canon mutations remain a short transaction.
func advanceProjectReviewRevisions(
	ctx context.Context,
	executor narrativeReviewExecutor,
	projectID string,
) error {
	return advanceProjectReviewRevisionsFromChapter(ctx, executor, projectID, 1, 1)
}

// advanceProjectReviewRevisionsFromChapter records independent narrative and
// short-review suffix fences. Zero means that evidence layer is unaffected.
func advanceProjectReviewRevisionsFromChapter(
	ctx context.Context,
	executor narrativeReviewExecutor,
	projectID string,
	narrativeStart, qualityStart int,
) error {
	if projectID == "" || (narrativeStart <= 0 && qualityStart <= 0) {
		return nil
	}
	return withReviewEvidenceInvalidationTx(ctx, executor, func(tx *database.Tx) error {
		return advanceProjectReviewRevisionsFromChapterTx(
			ctx, tx, projectID, narrativeStart, qualityStart,
		)
	})
}

func advanceProjectReviewRevisionsFromChapterTx(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
	narrativeStart, qualityStart int,
) error {
	if projectID == "" || (narrativeStart <= 0 && qualityStart <= 0) {
		return nil
	}
	narrativeDelta := 0
	qualityDelta := 0
	if narrativeStart > 0 {
		narrativeDelta = 1
	}
	if qualityStart > 0 {
		qualityDelta = 1
	}
	var narrativeRevision, qualityRevision int64
	if err := tx.QueryRow(ctx,
		`UPDATE projects
		 SET narrative_review_revision=narrative_review_revision+$2,
		     quality_review_revision=quality_review_revision+$3
		 WHERE id=$1
		 RETURNING narrative_review_revision, quality_review_revision`,
		projectID, narrativeDelta, qualityDelta,
	).Scan(&narrativeRevision, &qualityRevision); err != nil {
		if err == database.ErrNoRows {
			return fmt.Errorf("advance project review revisions: project %s not found", projectID)
		}
		return fmt.Errorf("advance project review revisions: %w", err)
	}
	if narrativeStart > 0 {
		if err := recordReviewEvidenceInvalidationTx(
			ctx, tx, projectID, reviewEvidenceKindNarrative, narrativeRevision, narrativeStart,
		); err != nil {
			return err
		}
	}
	if qualityStart > 0 {
		if err := recordReviewEvidenceInvalidationTx(
			ctx, tx, projectID, reviewEvidenceKindQuality, qualityRevision, qualityStart,
		); err != nil {
			return err
		}
	}
	return nil
}

func recordReviewEvidenceInvalidationTx(
	ctx context.Context,
	tx *database.Tx,
	projectID, evidenceKind string,
	revision int64,
	chapterStart int,
) error {
	if _, err := tx.Exec(ctx,
		`INSERT INTO review_evidence_invalidations
		 (project_id,evidence_kind,revision,chapter_start,created_at)
		 VALUES ($1,$2,$3,$4,NOW())
		 ON CONFLICT (project_id,evidence_kind,revision) DO NOTHING`,
		projectID, evidenceKind, revision, max(1, chapterStart),
	); err != nil {
		return fmt.Errorf("record %s review invalidation: %w", evidenceKind, err)
	}
	return nil
}

func invalidateProjectVolumeAICleanup(
	ctx context.Context,
	executor narrativeReviewExecutor,
	projectID string,
) error {
	if projectID == "" {
		return nil
	}
	if _, err := executor.Exec(ctx,
		`UPDATE volumes
		 SET ai_cleanup_status='pending', ai_cleanup_task_id=NULL,
		     ai_cleanup_completed_at=NULL, ai_cleanup_stats='{}', updated_at=NOW()
		 WHERE project_id=$1`, projectID,
	); err != nil {
		return fmt.Errorf("invalidate project volume AI cleanup state: %w", err)
	}
	return nil
}

func invalidateNarrativeReviewsFromChapter(
	ctx context.Context,
	executor narrativeReviewExecutor,
	projectID string,
	chapterNum int,
) error {
	if projectID == "" || chapterNum <= 0 {
		return nil
	}
	// A derived short/audit report changes only long-term evidence at and after
	// its chapter. Preserve earlier checkpoints and historical rows.
	return advanceProjectReviewRevisionsFromChapter(ctx, executor, projectID, chapterNum, 0)
}

func invalidateNarrativeAndQualityReviewsFromChapter(
	ctx context.Context,
	executor narrativeReviewExecutor,
	projectID string,
	chapterNum int,
) error {
	return invalidateNarrativeAndQualityReviewsFromChapterWithCleanupState(
		ctx, executor, projectID, chapterNum, true, true,
	)
}

// Volume-end cleanup edits only programmatically located sentences under a
// contract that preserves events, causality, knowledge boundaries, and direct
// outcomes. The changed chapter clears its own report in the same transaction;
// unchanged successors can retain their current short-review evidence while
// their derived state is replayed. The cleanup ownership fence must also remain
// in place until the next durable checkpoint. Canon, rule, import, and manual
// chapter mutations use the regular helper above and invalidate both.
func invalidateNarrativeAndQualityReviewsFromChapterPreservingVolumeCleanup(
	ctx context.Context,
	executor narrativeReviewExecutor,
	projectID string,
	chapterNum int,
) error {
	return invalidateNarrativeAndQualityReviewsFromChapterWithCleanupState(
		ctx, executor, projectID, chapterNum, false, false,
	)
}

func invalidateNarrativeAndQualityReviewsFromChapterWithCleanupState(
	ctx context.Context,
	executor narrativeReviewExecutor,
	projectID string,
	chapterNum int,
	invalidateVolumeCleanup bool,
	invalidateShortReviews bool,
) error {
	if projectID == "" || chapterNum <= 0 {
		return nil
	}
	return withReviewEvidenceInvalidationTx(ctx, executor, func(tx *database.Tx) error {
		// A canonical chapter insertion or rewrite changes the current chapter and
		// every suffix, without synchronously rewriting large JSON report columns.
		qualityStart := 0
		if invalidateShortReviews {
			qualityStart = chapterNum
		}
		if err := advanceProjectReviewRevisionsFromChapterTx(
			ctx, tx, projectID, chapterNum, qualityStart,
		); err != nil {
			return err
		}
		if invalidateVolumeCleanup {
			if _, err := tx.Exec(ctx,
				`UPDATE volumes
				 SET ai_cleanup_status='pending', ai_cleanup_task_id=NULL,
				     ai_cleanup_completed_at=NULL, ai_cleanup_stats='{}', updated_at=NOW()
				 WHERE project_id=$1 AND chapter_end>=$2`, projectID, chapterNum,
			); err != nil {
				return fmt.Errorf("invalidate volume AI cleanup state: %w", err)
			}
		}
		return nil
	})
}

// invalidateNarrativeAndQualityReviewsAfterChapter is used while settling an
// already-reviewed chapter. The chapter's own short-term report is evidence
// for the content being settled and must survive; only later chapter reports
// and long-term reports spanning this boundary become stale.
func invalidateNarrativeAndQualityReviewsAfterChapter(
	ctx context.Context,
	executor narrativeReviewExecutor,
	projectID string,
	chapterNum int,
) error {
	return invalidateNarrativeAndQualityReviewsAfterChapterWithOptions(
		ctx, executor, projectID, chapterNum, true,
	)
}

func invalidateNarrativeReviewsAfterChapterPreservingShortReviews(
	ctx context.Context,
	executor narrativeReviewExecutor,
	projectID string,
	chapterNum int,
) error {
	return invalidateNarrativeAndQualityReviewsAfterChapterWithOptions(
		ctx, executor, projectID, chapterNum, false,
	)
}

func invalidateNarrativeAndQualityReviewsAfterChapterWithOptions(
	ctx context.Context,
	executor narrativeReviewExecutor,
	projectID string,
	chapterNum int,
	invalidateShortReviews bool,
) error {
	if projectID == "" || chapterNum <= 0 {
		return nil
	}
	return withReviewEvidenceInvalidationTx(ctx, executor, func(tx *database.Tx) error {
		qualityStart := 0
		if invalidateShortReviews {
			// The settled chapter's report is evidence for itself. State settlement
			// can affect only future chapter reviews, starting at the next chapter.
			qualityStart = chapterNum + 1
		}
		return advanceProjectReviewRevisionsFromChapterTx(
			ctx, tx, projectID, chapterNum, qualityStart,
		)
	})
}

func invalidateGenreNarrativeReviews(
	ctx context.Context,
	executor narrativeReviewExecutor,
	genre string,
) error {
	if genre == "" {
		return nil
	}
	return withReviewEvidenceInvalidationTx(ctx, executor, func(tx *database.Tx) error {
		if _, err := tx.Exec(ctx,
			`UPDATE projects
			 SET narrative_review_revision=narrative_review_revision+1,
			     quality_review_revision=quality_review_revision+1
			 WHERE genre=$1`, genre,
		); err != nil {
			return fmt.Errorf("advance genre narrative review revisions: %w", err)
		}
		for _, evidence := range []struct {
			kind     string
			revision string
		}{
			{reviewEvidenceKindNarrative, "narrative_review_revision"},
			{reviewEvidenceKindQuality, "quality_review_revision"},
		} {
			if _, err := tx.Exec(ctx,
				`INSERT INTO review_evidence_invalidations
				 (project_id,evidence_kind,revision,chapter_start,created_at)
				 SELECT id,$1,`+evidence.revision+`,1,NOW() FROM projects WHERE genre=$2
				 ON CONFLICT (project_id,evidence_kind,revision) DO NOTHING`,
				evidence.kind, genre,
			); err != nil {
				return fmt.Errorf("record genre %s review invalidations: %w", evidence.kind, err)
			}
		}
		if _, err := tx.Exec(ctx,
			`UPDATE volumes
			 SET ai_cleanup_status='pending', ai_cleanup_task_id=NULL,
			     ai_cleanup_completed_at=NULL, ai_cleanup_stats='{}', updated_at=NOW()
			 WHERE project_id IN (SELECT id FROM projects WHERE genre=$1)`, genre,
		); err != nil {
			return fmt.Errorf("invalidate genre volume AI cleanup state: %w", err)
		}
		return nil
	})
}

func invalidateAllProjectReviews(
	ctx context.Context,
	executor narrativeReviewExecutor,
) error {
	return withReviewEvidenceInvalidationTx(ctx, executor, func(tx *database.Tx) error {
		if _, err := tx.Exec(ctx,
			`UPDATE projects
			 SET narrative_review_revision=narrative_review_revision+1,
			     quality_review_revision=quality_review_revision+1`,
		); err != nil {
			return fmt.Errorf("advance all project review revisions: %w", err)
		}
		for _, evidence := range []struct {
			kind     string
			revision string
		}{
			{reviewEvidenceKindNarrative, "narrative_review_revision"},
			{reviewEvidenceKindQuality, "quality_review_revision"},
		} {
			if _, err := tx.Exec(ctx,
				`INSERT INTO review_evidence_invalidations
				 (project_id,evidence_kind,revision,chapter_start,created_at)
					 SELECT id,$1,`+evidence.revision+`,1,NOW() FROM projects WHERE TRUE
				 ON CONFLICT (project_id,evidence_kind,revision) DO NOTHING`, evidence.kind,
			); err != nil {
				return fmt.Errorf("record all-project %s review invalidations: %w", evidence.kind, err)
			}
		}
		if _, err := tx.Exec(ctx,
			`UPDATE volumes
			 SET ai_cleanup_status='pending', ai_cleanup_task_id=NULL,
			     ai_cleanup_completed_at=NULL, ai_cleanup_stats='{}', updated_at=NOW()`,
		); err != nil {
			return fmt.Errorf("invalidate all volume AI cleanup state: %w", err)
		}
		return nil
	})
}
