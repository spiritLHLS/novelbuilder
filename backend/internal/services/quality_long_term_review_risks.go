package services

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/novelbuilder/backend/internal/models"
)

func (s *QualityService) loadNarrativeReviewQualityRisks(
	ctx context.Context,
	projectID string,
	chapterStart, chapterEnd int,
) (string, error) {
	rows, err := s.db.Query(ctx,
		`SELECT chapter.chapter_num, chapter.version, COALESCE(chapter.quality_report,'{}'),
		        `+shortReviewEvidenceMinimumRevisionSQL("chapter")+`
		 FROM chapters chapter
		 JOIN projects project ON project.id=chapter.project_id
		 WHERE chapter.project_id=$1 AND chapter.chapter_num BETWEEN $2 AND $3
		   AND chapter.status='approved' AND chapter.post_process_status='completed'
		 ORDER BY chapter.chapter_num DESC LIMIT 60`, projectID, chapterStart, chapterEnd)
	if err != nil {
		return "", fmt.Errorf("load short-term review risks: %w", err)
	}
	defer rows.Close()
	lines := make([]string, 0, 30)
	for rows.Next() {
		var chapterNum, chapterVersion int
		var qualityRevision int64
		var qualityRaw json.RawMessage
		if err := rows.Scan(&chapterNum, &chapterVersion, rawJSONScanner{dst: &qualityRaw}, &qualityRevision); err != nil {
			return "", fmt.Errorf("scan short-term review risks: %w", err)
		}
		var report models.QualityReport
		if err := json.Unmarshal(qualityRaw, &report); err != nil {
			return "", fmt.Errorf("decode short-term review risks for chapter %d: %w", chapterNum, err)
		}
		if !qualityReportReviewedForVersionAtRevision(&report, chapterVersion, qualityRevision) {
			return "", fmt.Errorf("approved chapter %d lacks a current complete short-term review", chapterNum)
		}
		finalizable := qualityReportPassesApprovalAtRevision(&report, chapterVersion, qualityRevision)
		if !finalizable {
			lines = append(lines, fmt.Sprintf(
				"第%d章[短审门禁失败] 总分%.2f，通过%t；必须修订并重新短审",
				chapterNum, report.OverallScore, report.Pass,
			))
			if len(lines) == 30 {
				return strings.Join(lines, "\n"), nil
			}
		} else if !report.Pass {
			lines = append(lines, fmt.Sprintf(
				"第%d章[有界终稿] 总分%.2f；已停止整章重写，必须核验遗留问题是否影响跨章逻辑",
				chapterNum, report.OverallScore,
			))
			if len(lines) == 30 {
				return strings.Join(lines, "\n"), nil
			}
		}
		for _, issue := range report.Issues {
			if issue.Severity != "critical" && issue.Severity != "warning" {
				continue
			}
			lines = append(lines, fmt.Sprintf("第%d章[%s/%s] %s；短审建议：%s",
				chapterNum, issue.Severity, issue.Type, issue.Message, issue.Suggestion))
			if len(lines) == 30 {
				return strings.Join(lines, "\n"), nil
			}
		}
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("iterate short-term review risks: %w", err)
	}
	return strings.Join(lines, "\n"), nil
}

func (s *QualityService) loadNarrativeReviewAuditRisks(
	ctx context.Context,
	projectID string,
	chapterStart, chapterEnd int,
) (string, error) {
	rows, err := s.db.Query(ctx,
		`WITH ranked AS (
		   SELECT chapter.chapter_num, audit.overall_score, audit.passed,
		          audit.ai_probability, audit.issues, audit.dimensions,
		          ROW_NUMBER() OVER (
		            PARTITION BY audit.chapter_id
		            ORDER BY audit.revision_count DESC, audit.created_at DESC, audit.id
		          ) AS audit_rank
		   FROM audit_reports audit
		   JOIN chapters chapter
		     ON chapter.id=audit.chapter_id AND chapter.version=audit.chapter_version
		   JOIN projects project
		     ON project.id=audit.project_id
		    AND `+auditReportEvidenceCurrentSQL("audit", "chapter")+`
		   WHERE audit.project_id=$1
		     AND chapter.chapter_num BETWEEN $2 AND $3
		     AND chapter.status='approved' AND chapter.post_process_status='completed'
		 )
		 SELECT chapter_num, overall_score, passed, ai_probability, issues, dimensions
		 FROM ranked WHERE audit_rank=1
		 ORDER BY chapter_num DESC LIMIT 60`, projectID, chapterStart, chapterEnd)
	if err != nil {
		return "", fmt.Errorf("load multi-dimension audit risks: %w", err)
	}
	defer rows.Close()
	lines := make([]string, 0, 30)
	for rows.Next() {
		var chapterNum int
		var overall, aiProbability float64
		var passed bool
		var issuesRaw, dimensionsRaw json.RawMessage
		if err := rows.Scan(
			&chapterNum, &overall, &passed, &aiProbability,
			rawJSONScanner{dst: &issuesRaw}, rawJSONScanner{dst: &dimensionsRaw},
		); err != nil {
			return "", fmt.Errorf("scan multi-dimension audit risks: %w", err)
		}
		var issues []string
		if err := json.Unmarshal(issuesRaw, &issues); err != nil {
			return "", fmt.Errorf("decode multi-dimension audit issues for chapter %d: %w", chapterNum, err)
		}
		var dimensions map[string]models.AuditDimension
		if err := json.Unmarshal(dimensionsRaw, &dimensions); err != nil {
			return "", fmt.Errorf("decode multi-dimension audit dimensions for chapter %d: %w", chapterNum, err)
		}
		lowDimensions := make([]string, 0)
		for name, dimension := range dimensions {
			if !dimension.Passed || dimension.Score < 0.7 {
				lowDimensions = append(lowDimensions, fmt.Sprintf("%s=%.2f", name, dimension.Score))
			}
		}
		sort.Strings(lowDimensions)
		if passed && len(issues) == 0 && len(lowDimensions) == 0 {
			continue
		}
		lines = append(lines, fmt.Sprintf(
			"第%d章：总分%.2f，通过%t，AI概率%.2f；低分维度：%s；问题：%s",
			chapterNum, overall, passed, aiProbability,
			truncatePromptRunes(strings.Join(lowDimensions, "、"), 600),
			truncatePromptRunes(strings.Join(issues, "；"), 900),
		))
		if len(lines) == 30 {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("iterate multi-dimension audit risks: %w", err)
	}
	return strings.Join(lines, "\n"), nil
}
