package services

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
)

func sanitizeLongTermReviewPromptText(value string, limit int) string {
	if limit <= 0 {
		return ""
	}
	// Preserve the underlying unfinished promise while removing review jargon.
	// Other polluted sentences still go through strict sentence quarantine.
	value = strings.ReplaceAll(value, "仍未闭环", "尚未兑现")
	value = strings.ReplaceAll(value, "未闭环", "尚未兑现")
	return truncatePromptRunesBalanced(
		sanitizeChapterMemoryFactForPrompt(value, chapterMemoryTemplateTerms), limit,
	)
}

func (s *ChapterService) appendLongTermReviewGuidance(
	ctx context.Context,
	sb *strings.Builder,
	projectID string,
	chapterNum int,
	budget int,
) error {
	if chapterNum <= 1 || budget <= 0 {
		return nil
	}
	type memory struct {
		scope        string
		scopeKey     string
		chapterStart int
		chapterEnd   int
		summary      string
		issues       []models.NarrativeReviewIssue
		resolvedIDs  []string
		carryForward []string
	}
	rows, err := s.db.Query(ctx,
		`WITH ranked AS (
		   SELECT scope, scope_key, chapter_start, chapter_end, summary, issues,
		          resolved_tracking_ids, carry_forward,
		          ROW_NUMBER() OVER (
		            PARTITION BY scope_key
		            ORDER BY chapter_end DESC, updated_at DESC, id DESC
		          ) AS scope_rank
	   FROM narrative_reviews
	   WHERE project_id=$1 AND chapter_end<$2
	     AND `+narrativeReviewEvidenceCurrentSQL("narrative_reviews")+`
		 )
		 SELECT scope, scope_key, chapter_start, chapter_end, summary, issues,
		        resolved_tracking_ids, carry_forward
		 FROM ranked WHERE scope_rank=1
		 ORDER BY chapter_end DESC, scope_key
		 LIMIT 16`, projectID, chapterNum)
	if err != nil {
		return fmt.Errorf("load current long-term review guidance: %w", err)
	}
	defer rows.Close()
	items := make([]memory, 0, 12)
	for rows.Next() {
		var item memory
		var issuesRaw, resolvedIDsRaw, carryRaw json.RawMessage
		if err := rows.Scan(
			&item.scope, &item.scopeKey, &item.chapterStart, &item.chapterEnd, &item.summary,
			rawJSONScanner{dst: &issuesRaw}, rawJSONScanner{dst: &resolvedIDsRaw},
			rawJSONScanner{dst: &carryRaw},
		); err != nil {
			return fmt.Errorf("scan current long-term review guidance: %w", err)
		}
		if err := json.Unmarshal(issuesRaw, &item.issues); err != nil {
			return fmt.Errorf("decode %s long-term review issues: %w", item.scopeKey, err)
		}
		if err := json.Unmarshal(resolvedIDsRaw, &item.resolvedIDs); err != nil {
			return fmt.Errorf("decode %s resolved long-term issue IDs: %w", item.scopeKey, err)
		}
		if err := json.Unmarshal(carryRaw, &item.carryForward); err != nil {
			return fmt.Errorf("decode %s long-term review carry-forward: %w", item.scopeKey, err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate current long-term review guidance: %w", err)
	}
	seen := make(map[string]struct{})
	seenIssueIDs := make(map[string]struct{})
	resolvedIDs := make(map[string]struct{})
	for _, item := range items {
		for _, trackingID := range item.resolvedIDs {
			resolvedIDs[trackingID] = struct{}{}
		}
	}
	rendered := make([]string, 0, len(items))
	for _, item := range items {
		key := fmt.Sprintf("%s:%d", item.scopeKey, item.chapterEnd)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		var block strings.Builder
		cleanSummary := sanitizeLongTermReviewPromptText(item.summary, 800)
		wroteGuidance := cleanSummary != ""
		block.WriteString(fmt.Sprintf("- %s审查[%s]（第%d-%d章）", item.scope, item.scopeKey, item.chapterStart, item.chapterEnd))
		if cleanSummary != "" {
			block.WriteString("：" + cleanSummary)
		}
		block.WriteByte('\n')
		for index, instruction := range item.carryForward {
			if index == 6 {
				break
			}
			if instruction = sanitizeLongTermReviewPromptText(instruction, 350); instruction != "" {
				block.WriteString("  后续约束：" + instruction + "\n")
				wroteGuidance = true
			}
		}
		issueCount := 0
		for _, issue := range item.issues {
			if !issue.CanFixForward || (issue.Severity != "critical" && issue.Severity != "warning") {
				continue
			}
			if _, resolved := resolvedIDs[issue.TrackingID]; issue.TrackingID != "" && resolved {
				continue
			}
			if _, duplicate := seenIssueIDs[issue.TrackingID]; issue.TrackingID != "" && duplicate {
				continue
			}
			message := sanitizeLongTermReviewPromptText(issue.Message, 300)
			suggestion := sanitizeLongTermReviewPromptText(issue.Suggestion, 300)
			if message == "" && suggestion == "" {
				continue
			}
			if issue.TrackingID != "" {
				seenIssueIDs[issue.TrackingID] = struct{}{}
			}
			block.WriteString(fmt.Sprintf("  待修复[%s]：%s", issue.Severity, message))
			if suggestion != "" {
				block.WriteString("；执行：" + suggestion)
			}
			block.WriteByte('\n')
			wroteGuidance = true
			issueCount++
			if issueCount == 6 {
				break
			}
		}
		if wroteGuidance {
			rendered = append(rendered, strings.TrimSpace(block.String()))
		}
	}
	if len(rendered) == 0 {
		return nil
	}
	sb.WriteString("\n=== 长期审查反馈（只做向前修复，不篡改既定事实）===\n")
	perReviewBudget := budget / len(rendered)
	for _, block := range rendered {
		sb.WriteString(truncatePromptRunesBalanced(block, perReviewBudget))
		sb.WriteByte('\n')
	}
	sb.WriteString("\n长期反馈不得覆盖世界宪法、角色当前状态或本章大纲；无法向前自然修复时保留问题，禁止用旁白强行解释。\n")
	return nil
}

// currentLongTermRewriteGuidance returns only failed checkpoint findings that
// explicitly require changing the chapter being regenerated. Normal chapter
// generation consumes prior carry-forward memory instead; this path closes the
// otherwise terminal loop where a volume-end review rejects an already
// approved chapter and every task retry only rereads the same failed report.
func (s *ChapterService) currentLongTermRewriteGuidance(
	ctx context.Context,
	projectID string,
	chapterNum int,
	budget int,
) (string, error) {
	return currentLongTermRewriteGuidance(ctx, s.db, projectID, chapterNum, budget)
}

func (s *QualityService) CurrentLongTermRewriteGuidance(
	ctx context.Context,
	projectID string,
	chapterNum int,
	budget int,
) (string, error) {
	return currentLongTermRewriteGuidance(ctx, s.db, projectID, chapterNum, budget)
}

func currentLongTermRewriteGuidance(
	ctx context.Context,
	db *database.DB,
	projectID string,
	chapterNum int,
	budget int,
) (string, error) {
	if projectID == "" || chapterNum <= 0 || budget <= 0 {
		return "", nil
	}
	rows, err := db.Query(ctx,
		`SELECT scope, chapter_start, chapter_end, summary, issues, carry_forward
	 FROM narrative_reviews
	 WHERE project_id=$1 AND chapter_end=$2 AND passed=false
	   AND `+narrativeReviewEvidenceCurrentSQL("narrative_reviews")+`
		 ORDER BY CASE WHEN scope='volume' THEN 0 ELSE 1 END, updated_at DESC, id`,
		projectID, chapterNum)
	if err != nil {
		return "", fmt.Errorf("load current long-term rewrite guidance: %w", err)
	}
	defer rows.Close()

	var guidance strings.Builder
	guidance.WriteString("【当前检查点长期审查修订合同】\n")
	guidance.WriteString("以下结论只用于修订当前章已发生的硬缺陷。必须以正文、大纲和世界宪法为准；不得照抄审查措辞，不得为了消除评分而篡改既定事实。\n")
	blocks := 0
	for rows.Next() {
		var scope, summary string
		var chapterStart, chapterEnd int
		var issuesRaw, carryRaw json.RawMessage
		if err := rows.Scan(
			&scope, &chapterStart, &chapterEnd, &summary,
			rawJSONScanner{dst: &issuesRaw}, rawJSONScanner{dst: &carryRaw},
		); err != nil {
			return "", fmt.Errorf("scan current long-term rewrite guidance: %w", err)
		}
		var issues []models.NarrativeReviewIssue
		if err := json.Unmarshal(issuesRaw, &issues); err != nil {
			return "", fmt.Errorf("decode current long-term rewrite issues: %w", err)
		}
		var carry []string
		if err := json.Unmarshal(carryRaw, &carry); err != nil {
			return "", fmt.Errorf("decode current long-term rewrite constraints: %w", err)
		}
		var block strings.Builder
		cleanSummary := sanitizeLongTermReviewPromptText(summary, 600)
		fmt.Fprintf(&block, "\n%s检查点（第%d-%d章）", scope, chapterStart, chapterEnd)
		if cleanSummary != "" {
			block.WriteString("：" + cleanSummary)
		}
		block.WriteByte('\n')
		issueCount := 0
		for _, issue := range issues {
			if issue.CanFixForward || (issue.Severity != "critical" && issue.Severity != "warning") {
				continue
			}
			if issue.ChapterStart > chapterNum || issue.ChapterEnd < chapterNum {
				continue
			}
			evidence := sanitizeLongTermReviewPromptText(issue.Evidence, 350)
			message := sanitizeLongTermReviewPromptText(issue.Message, 500)
			suggestion := sanitizeLongTermReviewPromptText(issue.Suggestion, 500)
			if evidence == "" && message == "" && suggestion == "" {
				continue
			}
			fmt.Fprintf(&block, "- [%s/%s]", issue.Severity, issue.Type)
			if evidence != "" {
				block.WriteString(" 证据：" + evidence)
			}
			if message != "" {
				block.WriteString("；问题：" + message)
			}
			if suggestion != "" {
				block.WriteString("；必须修复：" + suggestion)
			}
			block.WriteByte('\n')
			issueCount++
			if issueCount == 8 {
				break
			}
		}
		if issueCount == 0 {
			continue
		}
		for index, instruction := range carry {
			if index == 6 {
				break
			}
			if instruction = sanitizeLongTermReviewPromptText(instruction, 350); instruction != "" {
				block.WriteString("- 验收约束：" + instruction + "\n")
			}
		}
		guidance.WriteString(block.String())
		blocks++
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("iterate current long-term rewrite guidance: %w", err)
	}
	if blocks == 0 {
		return "", nil
	}
	return truncatePromptRunesBalanced(guidance.String(), budget), nil
}
