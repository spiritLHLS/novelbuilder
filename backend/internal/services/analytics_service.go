package services

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
	"go.uber.org/zap"
)

// AnalyticsService aggregates project statistics for the analytics dashboard.
type AnalyticsService struct {
	db     *database.DB
	logger *zap.Logger
}

func NewAnalyticsService(db *database.DB, logger *zap.Logger) *AnalyticsService {
	return &AnalyticsService{db: db, logger: logger}
}

func (s *AnalyticsService) GetOperationTimingAnalytics(
	ctx context.Context,
	projectID string,
	query OperationTimingQuery,
) (*OperationTimingAnalytics, error) {
	return NewOperationTimingService(s.db, s.logger).Analytics(ctx, projectID, query)
}

// ChapterStat is one row of per-chapter metrics.
type ChapterStat struct {
	ChapterNum    int      `json:"chapter_num"`
	Title         string   `json:"title"`
	WordCount     int      `json:"word_count"`
	Status        string   `json:"status"`
	AuditPassed   *bool    `json:"audit_passed"` // nil if no audit yet
	AuditScore    *float64 `json:"audit_score"`
	AIProbability *float64 `json:"ai_probability"`
}

// AuditIssueStat groups recurrent audit dimension failures.
type AuditIssueStat struct {
	Dimension string `json:"dimension"`
	Count     int    `json:"count"`
}

// ProjectAnalytics is the full payload returned by GetProjectAnalytics.
type ProjectAnalytics struct {
	ProjectID string `json:"project_id"`

	// Overall counters
	TotalChapters                        int `json:"total_chapters"`
	ApprovedChapters                     int `json:"approved_chapters"`
	FinalizedChapters                    int `json:"finalized_chapters"`
	DraftChapters                        int `json:"draft_chapters"`
	PendingReviewChapters                int `json:"pending_review_chapters"`
	NeedsRecheckChapters                 int `json:"needs_recheck_chapters"`
	RejectedChapters                     int `json:"rejected_chapters"`
	QualityApprovedChapters              int `json:"quality_approved_chapters"`
	QualityHardPassChapters              int `json:"quality_hard_pass_chapters"`
	QualityBoundedAcceptedChapters       int `json:"quality_bounded_accepted_chapters"`
	QualityVolumeCleanupAcceptedChapters int `json:"quality_volume_cleanup_accepted_chapters"`
	QualityDeferredChapters              int `json:"quality_deferred_chapters"`
	TotalWords                           int `json:"total_words"`

	// Audit pass/fail rates
	AuditedChapters  int      `json:"audited_chapters"`
	AuditPassCount   int      `json:"audit_pass_count"`
	AuditPassRate    *float64 `json:"audit_pass_rate"` // 0-1; nil without independent audits
	AvgAuditScore    *float64 `json:"avg_audit_score"`
	AvgAIProbability *float64 `json:"avg_ai_probability"`

	// Foreshadowing
	OpenForeshadowings     int `json:"open_foreshadowings"`
	ResolvedForeshadowings int `json:"resolved_foreshadowings"`

	// Resource ledger
	ResourceCount int `json:"resource_count"`

	// Per-chapter breakdown (ordered)
	ChapterStats []ChapterStat `json:"chapter_stats"`

	// Top audit issues across all chapters
	TopIssues []AuditIssueStat `json:"top_issues"`

	// AIGC (AI detection) distribution buckets
	AIGCBuckets map[string]int `json:"aigc_buckets"` // low/medium/high

	// Token usage (summed across all chapters)
	TotalInputTokens  int64   `json:"total_input_tokens"`
	TotalOutputTokens int64   `json:"total_output_tokens"`
	EstimatedCostUSD  float64 `json:"estimated_cost_usd"` // rough estimate at $0.002/1K tokens
}

func (s *AnalyticsService) GetProjectAnalytics(ctx context.Context, projectID string) (*ProjectAnalytics, error) {
	out := &ProjectAnalytics{ProjectID: projectID}

	// ── Overall chapter counters ──────────────────────────────────────────────
	if err := s.db.QueryRow(ctx,
		`SELECT
			COUNT(chapter.id),
			COUNT(chapter.id) FILTER (WHERE chapter.status = 'approved'),
			COUNT(chapter.id) FILTER (WHERE chapter.status = 'draft'),
			COUNT(chapter.id) FILTER (WHERE chapter.status = 'pending_review'),
			COUNT(chapter.id) FILTER (WHERE chapter.status = 'needs_recheck'),
			COUNT(chapter.id) FILTER (WHERE chapter.status = 'rejected'),
			COALESCE(SUM(chapter.word_count),0)
		 FROM projects project
		 LEFT JOIN chapters chapter ON chapter.project_id = project.id
		 WHERE project.id = $1
		 GROUP BY project.id`, projectID).
		Scan(
			&out.TotalChapters,
			&out.ApprovedChapters,
			&out.DraftChapters,
			&out.PendingReviewChapters,
			&out.NeedsRecheckChapters,
			&out.RejectedChapters,
			&out.TotalWords,
		); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return nil, ErrProjectNotFound
		}
		return nil, fmt.Errorf("chapter counters: %w", err)
	}
	qualityRows, err := s.db.Query(ctx,
		`SELECT chapter.version, COALESCE(chapter.quality_report,'{}'), COALESCE(chapter.post_process_status,'not_required'),
		        `+shortReviewEvidenceMinimumRevisionSQL("chapter")+`
		 FROM chapters chapter
		 JOIN projects project ON project.id=chapter.project_id
		 WHERE chapter.project_id=$1 AND chapter.status='approved'`, projectID)
	if err != nil {
		return nil, fmt.Errorf("quality-approved chapter counters: %w", err)
	}
	for qualityRows.Next() {
		var version int
		var qualityReviewRevision int64
		var raw json.RawMessage
		var postProcess string
		if err := qualityRows.Scan(&version, rawJSONScanner{dst: &raw}, &postProcess, &qualityReviewRevision); err != nil {
			qualityRows.Close()
			return nil, fmt.Errorf("scan quality-approved chapter counter: %w", err)
		}
		if postProcess == "completed" && chapterReviewAllowsPublication(raw, version, qualityReviewRevision) {
			out.FinalizedChapters++
		}
		var report models.QualityReport
		if json.Unmarshal(raw, &report) != nil {
			continue
		}
		if models.ShortTermQualityReportDefersReview(&report) {
			out.QualityDeferredChapters++
			continue
		}
		finalizationKind, finalizable := models.ShortTermQualityReportFinalizationKindAtRevision(
			&report, version, qualityReviewRevision,
		)
		if finalizable {
			out.QualityApprovedChapters++
			switch finalizationKind {
			case models.ShortTermQualityFinalizationHardPass:
				out.QualityHardPassChapters++
			case models.ShortTermQualityFinalizationBoundedAcceptance:
				out.QualityBoundedAcceptedChapters++
			case models.ShortTermQualityFinalizationVolumeCleanupAccept:
				out.QualityVolumeCleanupAcceptedChapters++
			}
		}
	}
	if err := qualityRows.Err(); err != nil {
		qualityRows.Close()
		return nil, fmt.Errorf("iterate quality-approved chapter counters: %w", err)
	}
	qualityRows.Close()

	// ── Audit aggregates ──────────────────────────────────────────────────────
	var avgAuditScore, avgAIProbability sql.NullFloat64
	if err := s.db.QueryRow(ctx,
		`WITH ranked AS (
		   SELECT ar.*,
		          ROW_NUMBER() OVER (PARTITION BY ar.chapter_id ORDER BY ar.revision_count DESC, ar.created_at DESC) AS rn
		   FROM audit_reports ar
		   JOIN chapters ch ON ch.id=ar.chapter_id AND ch.version=ar.chapter_version
			   JOIN projects project
			     ON project.id=ar.project_id
			    AND `+auditReportEvidenceCurrentSQL("ar", "ch")+`
		   WHERE ar.project_id=$1
		 )
		 SELECT
			COUNT(*),
			COUNT(*) FILTER (WHERE passed),
			AVG(overall_score),
			AVG(ai_probability)
		 FROM ranked WHERE rn=1`, projectID).
		Scan(&out.AuditedChapters, &out.AuditPassCount, &avgAuditScore, &avgAIProbability); err != nil {
		return nil, fmt.Errorf("audit aggregates: %w", err)
	}
	if out.AuditedChapters > 0 {
		passRate := float64(out.AuditPassCount) / float64(out.AuditedChapters)
		out.AuditPassRate = &passRate
		if avgAuditScore.Valid {
			out.AvgAuditScore = &avgAuditScore.Float64
		}
		if avgAIProbability.Valid {
			out.AvgAIProbability = &avgAIProbability.Float64
		}
	}

	// ── Foreshadowing status ──────────────────────────────────────────────────
	if err := s.db.QueryRow(ctx,
		`SELECT
			COUNT(*) FILTER (WHERE status IN ('planned','planted')),
			COUNT(*) FILTER (WHERE status = 'resolved')
		 FROM foreshadowings WHERE project_id = $1`, projectID).
		Scan(&out.OpenForeshadowings, &out.ResolvedForeshadowings); err != nil {
		return nil, fmt.Errorf("foreshadowing stats: %w", err)
	}

	// ── Resource ledger count ─────────────────────────────────────────────────
	if err := s.db.QueryRow(ctx,
		`SELECT COUNT(*) FROM story_resources WHERE project_id = $1`, projectID).
		Scan(&out.ResourceCount); err != nil {
		return nil, fmt.Errorf("resource count: %w", err)
	}

	// ── Per-chapter stats ─────────────────────────────────────────────────────
	rows, err := s.db.Query(ctx,
		`SELECT c.chapter_num, c.title, c.word_count, c.status,
		        ar.passed, ar.overall_score, ar.ai_probability
		 FROM chapters c
		 LEFT JOIN (
		   SELECT ar.chapter_id, ar.chapter_version, ar.passed, ar.overall_score, ar.ai_probability,
		          ROW_NUMBER() OVER (
		            PARTITION BY ar.chapter_id
		            ORDER BY ar.revision_count DESC, ar.created_at DESC
		          ) AS rn
		   FROM audit_reports ar
			   JOIN chapters chapter
			     ON chapter.id=ar.chapter_id AND chapter.version=ar.chapter_version
			   JOIN projects project
			     ON project.id=ar.project_id
			    AND `+auditReportEvidenceCurrentSQL("ar", "chapter")+`
		   WHERE ar.project_id=$1
		 ) ar ON ar.chapter_id=c.id AND ar.chapter_version=c.version AND ar.rn=1
		 WHERE c.project_id = $1
		 ORDER BY c.chapter_num`, projectID)
	if err != nil {
		return nil, fmt.Errorf("chapter stats: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var cs ChapterStat
		if err := rows.Scan(&cs.ChapterNum, &cs.Title, &cs.WordCount, &cs.Status,
			&cs.AuditPassed, &cs.AuditScore, &cs.AIProbability); err != nil {
			return nil, err
		}
		out.ChapterStats = append(out.ChapterStats, cs)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// ── Top failing audit dimensions ──────────────────────────────────────────
	// PostgreSQL exposes jsonb_each while SQLite exposes json_each. Reading each
	// current report once and aggregating here keeps all container profiles equal.
	dimRows, err := s.db.Query(ctx,
		`WITH ranked AS (
		   SELECT source.dimensions,
		          ROW_NUMBER() OVER (PARTITION BY source.chapter_id ORDER BY source.revision_count DESC, source.created_at DESC) AS rn
		   FROM audit_reports source
		   JOIN chapters chapter ON chapter.id=source.chapter_id AND chapter.version=source.chapter_version
			   JOIN projects project
			     ON project.id=source.project_id
			    AND `+auditReportEvidenceCurrentSQL("source", "chapter")+`
		   WHERE source.project_id=$1
		 )
		 SELECT dimensions FROM ranked WHERE rn=1`, projectID)
	if err != nil {
		return nil, fmt.Errorf("top audit issues: %w", err)
	}
	dimensionCounts := make(map[string]int)
	for dimRows.Next() {
		var raw json.RawMessage
		if err := dimRows.Scan(rawJSONScanner{dst: &raw}); err != nil {
			dimRows.Close()
			return nil, fmt.Errorf("scan top audit issues: %w", err)
		}
		var dimensions map[string]models.AuditDimension
		if err := json.Unmarshal(raw, &dimensions); err != nil {
			dimRows.Close()
			return nil, fmt.Errorf("decode audit dimensions: %w", err)
		}
		for name, dimension := range dimensions {
			if !dimension.Passed {
				dimensionCounts[name]++
			}
		}
	}
	if err := dimRows.Err(); err != nil {
		dimRows.Close()
		return nil, fmt.Errorf("iterate top audit issues: %w", err)
	}
	dimRows.Close()
	for dimension, count := range dimensionCounts {
		out.TopIssues = append(out.TopIssues, AuditIssueStat{Dimension: dimension, Count: count})
	}
	sort.Slice(out.TopIssues, func(i, j int) bool {
		if out.TopIssues[i].Count == out.TopIssues[j].Count {
			return out.TopIssues[i].Dimension < out.TopIssues[j].Dimension
		}
		return out.TopIssues[i].Count > out.TopIssues[j].Count
	})
	if len(out.TopIssues) > 10 {
		out.TopIssues = out.TopIssues[:10]
	}

	// ── AIGC buckets ──────────────────────────────────────────────────────────
	out.AIGCBuckets = map[string]int{"low": 0, "medium": 0, "high": 0}
	bucketRows, err := s.db.Query(ctx,
		`WITH ranked AS (
		   SELECT ar.*,
		          ROW_NUMBER() OVER (PARTITION BY ar.chapter_id ORDER BY ar.revision_count DESC, ar.created_at DESC) AS rn
		   FROM audit_reports ar
		   JOIN chapters ch ON ch.id=ar.chapter_id AND ch.version=ar.chapter_version
			   JOIN projects project
			     ON project.id=ar.project_id
			    AND `+auditReportEvidenceCurrentSQL("ar", "ch")+`
		   WHERE ar.project_id=$1
		 )
		 SELECT
		   CASE
		     WHEN ai_probability < 0.33 THEN 'low'
		     WHEN ai_probability < 0.67 THEN 'medium'
		     ELSE 'high'
		   END AS bucket,
		   COUNT(*) AS cnt
		 FROM ranked
		 WHERE rn=1
		 GROUP BY 1`, projectID)
	if err != nil {
		return nil, fmt.Errorf("AI probability buckets: %w", err)
	}
	for bucketRows.Next() {
		var bucket string
		var cnt int
		if err := bucketRows.Scan(&bucket, &cnt); err != nil {
			bucketRows.Close()
			return nil, fmt.Errorf("scan AI probability bucket: %w", err)
		}
		out.AIGCBuckets[bucket] = cnt
	}
	if err := bucketRows.Err(); err != nil {
		bucketRows.Close()
		return nil, fmt.Errorf("iterate AI probability buckets: %w", err)
	}
	bucketRows.Close()

	// ── Token usage aggregates ────────────────────────────────────────────────
	if err := s.db.QueryRow(ctx,
		`SELECT COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0)
		 FROM chapters WHERE project_id = $1`, projectID).
		Scan(&out.TotalInputTokens, &out.TotalOutputTokens); err != nil {
		return nil, fmt.Errorf("token usage: %w", err)
	}
	// Rough cost estimate: $0.002 per 1K tokens (blended average)
	out.EstimatedCostUSD = float64(out.TotalInputTokens+out.TotalOutputTokens) * 0.000002

	return out, nil
}
