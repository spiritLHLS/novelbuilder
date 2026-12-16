package services

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/novelbuilder/backend/internal/models"
)

func (s *QualityService) loadNarrativeReviewSummaries(
	ctx context.Context,
	projectID string,
	chapterStart, chapterEnd int,
) ([]string, error) {
	rows, err := s.db.Query(ctx,
		`WITH ranked AS (
		   SELECT chapter_num,
		          COALESCE(NULLIF(summary,''), SUBSTR(content,1,600), '') AS summary,
		          ROW_NUMBER() OVER (ORDER BY chapter_num) AS row_num,
		          COUNT(*) OVER () AS total
		   FROM chapters
		   WHERE project_id=$1 AND chapter_num BETWEEN $2 AND $3
		     AND status='approved' AND post_process_status='completed'
		 )
		 SELECT chapter_num, summary
		 FROM ranked
		 WHERE total<=80 OR row_num<=20 OR row_num>total-40
		    OR ((row_num-1) % CASE WHEN total<=20 THEN 1 ELSE (total+19)/20 END)=0
		 ORDER BY chapter_num`,
		projectID, chapterStart, chapterEnd)
	if err != nil {
		return nil, fmt.Errorf("load stratified narrative review summaries: %w", err)
	}
	defer rows.Close()
	lines := make([]string, 0, 81)
	last := chapterStart - 1
	for rows.Next() {
		var chapterNum int
		var summary string
		if err := rows.Scan(&chapterNum, &summary); err != nil {
			return nil, fmt.Errorf("scan stratified narrative review summary: %w", err)
		}
		if last > 0 && chapterNum > last+1 {
			lines = append(lines, fmt.Sprintf("……第%d-%d章由卷摘要承载……", last+1, chapterNum-1))
		}
		lines = append(lines, fmt.Sprintf("第%d章：%s", chapterNum, strings.TrimSpace(summary)))
		last = chapterNum
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate stratified narrative review summaries: %w", err)
	}
	if last >= chapterStart && last < chapterEnd {
		lines = append(lines, fmt.Sprintf("……第%d-%d章由卷摘要承载……", last+1, chapterEnd))
	}
	return lines, nil
}

func (s *QualityService) loadNarrativeReviewPlans(
	ctx context.Context,
	projectID string,
	chapterStart, chapterEnd int,
) ([]string, error) {
	rows, err := s.db.Query(ctx,
		`WITH ranked AS (
		   SELECT order_num, COALESCE(title,'') AS title, content,
		          ROW_NUMBER() OVER (ORDER BY order_num) AS row_num,
		          COUNT(*) OVER () AS total
		   FROM outlines
		   WHERE project_id=$1 AND level='chapter' AND source_ref_id IS NULL
		     AND order_num BETWEEN $2 AND $3
		 )
		 SELECT order_num, title, content
		 FROM ranked
		 WHERE total<=80 OR row_num<=20 OR row_num>total-40
		    OR ((row_num-1) % CASE WHEN total<=20 THEN 1 ELSE (total+19)/20 END)=0
		 ORDER BY order_num`,
		projectID, chapterStart, chapterEnd)
	if err != nil {
		return nil, fmt.Errorf("load stratified narrative review plans: %w", err)
	}
	defer rows.Close()
	lines := make([]string, 0, 81)
	last := chapterStart - 1
	for rows.Next() {
		var chapterNum int
		var title string
		var contentRaw json.RawMessage
		if err := rows.Scan(&chapterNum, &title, rawJSONScanner{dst: &contentRaw}); err != nil {
			return nil, fmt.Errorf("scan stratified narrative review plan: %w", err)
		}
		title = CanonicalChapterTitle(title, chapterNum)
		content := narrativeReviewPlanContent(contentRaw)
		if last > 0 && chapterNum > last+1 {
			lines = append(lines, fmt.Sprintf("……第%d-%d章计划由分卷蓝图承载……", last+1, chapterNum-1))
		}
		lines = append(lines, fmt.Sprintf("第%d章《%s》计划：%s",
			chapterNum, title, truncatePromptRunes(content, 800)))
		last = chapterNum
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate stratified narrative review plans: %w", err)
	}
	if last >= chapterStart && last < chapterEnd {
		lines = append(lines, fmt.Sprintf("……第%d-%d章计划由分卷蓝图承载……", last+1, chapterEnd))
	}
	return lines, nil
}

func narrativeReviewPlanContent(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return strings.TrimSpace(text)
	}
	return strings.TrimSpace(string(raw))
}

func (s *QualityService) loadNarrativeReviewChapterEvidence(
	ctx context.Context,
	projectID string,
	chapterStart, chapterEnd int,
) (string, error) {
	rows, err := s.db.Query(ctx,
		`WITH ranked AS (
		   SELECT id, chapter_num,
		          ROW_NUMBER() OVER (ORDER BY chapter_num ASC) AS row_num,
		          COUNT(*) OVER () AS total
		   FROM chapters
		   WHERE project_id=$1 AND chapter_num BETWEEN $2 AND $3
		     AND status='approved' AND post_process_status='completed'
		 )
		 SELECT ranked.chapter_num, chapter.version, COALESCE(chapter.title,''), COALESCE(chapter.content,''),
		        COALESCE(chapter.quality_report,'{}'), `+shortReviewEvidenceMinimumRevisionSQL("chapter")+`
		 FROM ranked
		 JOIN chapters chapter ON chapter.id=ranked.id
		 JOIN projects project ON project.id=chapter.project_id
		 WHERE ranked.total<=16 OR ranked.row_num<=3 OR ranked.row_num>ranked.total-5
		    OR ((ranked.row_num-1) % CASE WHEN ranked.total<=8 THEN 1 ELSE (ranked.total+7)/8 END)=0
		 ORDER BY ranked.chapter_num`, projectID, chapterStart, chapterEnd)
	if err != nil {
		return "", fmt.Errorf("load long-term chapter evidence: %w", err)
	}
	defer rows.Close()
	var evidence strings.Builder
	for rows.Next() {
		var chapterNum, chapterVersion int
		var qualityRevision int64
		var title, content string
		var qualityRaw json.RawMessage
		if err := rows.Scan(&chapterNum, &chapterVersion, &title, &content,
			rawJSONScanner{dst: &qualityRaw}, &qualityRevision); err != nil {
			return "", fmt.Errorf("scan long-term chapter evidence: %w", err)
		}
		evidence.WriteString(fmt.Sprintf("第%d章《%s》\n%s", chapterNum, title, stratifiedNarrativeExcerpt(content, 650)))
		var report models.QualityReport
		if err := json.Unmarshal(qualityRaw, &report); err != nil {
			return "", fmt.Errorf("decode short-review detail for chapter %d: %w", chapterNum, err)
		}
		if !qualityReportReviewedForVersionAtRevision(&report, chapterVersion, qualityRevision) {
			return "", fmt.Errorf("approved chapter %d lacks a current complete short-term review", chapterNum)
		}
		if report.OverallScore > 0 {
			evidence.WriteString(fmt.Sprintf("\n短审：总分%.1f，通过%t，AI估计%.1f，突发度%.2f",
				report.OverallScore, report.Pass, report.AIScoreEstimate, report.EstimatedBurstiness))
		}
		evidence.WriteString("\n\n")
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("iterate long-term chapter evidence: %w", err)
	}
	return strings.TrimSpace(evidence.String()), nil
}

func compactNarrativeExcerpt(content string, limit int) string {
	content = strings.TrimSpace(content)
	if content == "" || limit <= 0 {
		return ""
	}
	runes := []rune(content)
	if len(runes) <= limit {
		return content
	}
	start := limit * 2 / 3
	end := limit - start
	return strings.TrimSpace(string(runes[:start])) + "\n……中段省略……\n" + strings.TrimSpace(string(runes[len(runes)-end:]))
}

// stratifiedNarrativeExcerpt preserves local evidence from the opening,
// interior, and ending of a long chapter. Cross-chapter sampling alone cannot
// expose a flattened middle scene or an unclear dialogue chain inside a sampled
// chapter.
func stratifiedNarrativeExcerpt(content string, limit int) string {
	content = strings.TrimSpace(content)
	if content == "" || limit <= 0 {
		return ""
	}
	runes := []rune(content)
	if len(runes) <= limit {
		return content
	}
	opening := max(1, limit*2/5)
	middle := max(1, limit*3/10)
	ending := max(1, limit-opening-middle)
	middleStart := max(opening, (len(runes)-middle)/2)
	endingStart := max(middleStart+middle, len(runes)-ending)
	return strings.TrimSpace(string(runes[:opening])) +
		"\n……中段抽样……\n" + strings.TrimSpace(string(runes[middleStart:middleStart+middle])) +
		"\n……后段抽样……\n" + strings.TrimSpace(string(runes[endingStart:]))
}
