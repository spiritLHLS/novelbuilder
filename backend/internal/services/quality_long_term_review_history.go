package services

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/novelbuilder/backend/internal/models"
)

// loadPreviousNarrativeReviewEvidence preserves both the compressed conclusion
// and concrete unresolved findings. Carry-forward alone is not sufficient for
// a later reviewer to distinguish a global defect from a local style warning.
func (s *QualityService) loadPreviousNarrativeReviewEvidence(
	ctx context.Context,
	projectID string,
	chapterEnd int,
) (string, error) {
	rows, err := s.db.Query(ctx,
		`WITH ranked AS (
		   SELECT scope, scope_key, chapter_start, chapter_end, summary, carry_forward, issues,
		          resolved_issues, resolved_tracking_ids,
		          ROW_NUMBER() OVER (
		            PARTITION BY scope_key ORDER BY chapter_end DESC, updated_at DESC, id DESC
		          ) AS scope_rank
	   FROM narrative_reviews
	   WHERE project_id=$1 AND chapter_end<$2
	     AND `+narrativeReviewEvidenceCurrentSQL("narrative_reviews")+`
		 )
		 SELECT scope, scope_key, chapter_start, chapter_end, summary, carry_forward, issues,
		        resolved_issues, resolved_tracking_ids
		 FROM ranked
		 WHERE (scope='global' AND scope_rank<=4)
		    OR (scope='volume' AND scope_rank=1)
		 ORDER BY chapter_end DESC, scope_key
		 LIMIT 20`, projectID, chapterEnd)
	if err != nil {
		return "", fmt.Errorf("load previous long-term reviews: %w", err)
	}
	defer rows.Close()
	type previousReview struct {
		scope       string
		scopeKey    string
		summary     string
		start       int
		end         int
		carry       []string
		issues      []models.NarrativeReviewIssue
		resolved    []models.NarrativeReviewResolution
		resolvedIDs []string
	}
	records := make([]previousReview, 0, 8)
	resolvedIDs := make(map[string]struct{})
	for rows.Next() {
		var record previousReview
		var carryRaw, issuesRaw, resolvedRaw, resolvedIDsRaw json.RawMessage
		if err := rows.Scan(
			&record.scope, &record.scopeKey, &record.start, &record.end, &record.summary,
			rawJSONScanner{dst: &carryRaw}, rawJSONScanner{dst: &issuesRaw},
			rawJSONScanner{dst: &resolvedRaw}, rawJSONScanner{dst: &resolvedIDsRaw},
		); err != nil {
			return "", fmt.Errorf("scan previous long-term review: %w", err)
		}
		if err := json.Unmarshal(carryRaw, &record.carry); err != nil {
			return "", fmt.Errorf("decode previous long-term review carry-forward: %w", err)
		}
		if err := json.Unmarshal(issuesRaw, &record.issues); err != nil {
			return "", fmt.Errorf("decode previous long-term review issues: %w", err)
		}
		if err := json.Unmarshal(resolvedRaw, &record.resolved); err != nil {
			return "", fmt.Errorf("decode previous long-term review resolutions: %w", err)
		}
		if err := json.Unmarshal(resolvedIDsRaw, &record.resolvedIDs); err != nil {
			return "", fmt.Errorf("decode previous long-term review resolved IDs: %w", err)
		}
		for _, resolution := range record.resolved {
			if trackingID := strings.TrimSpace(resolution.TrackingID); trackingID != "" {
				resolvedIDs[trackingID] = struct{}{}
			}
		}
		for _, trackingID := range record.resolvedIDs {
			if trackingID = strings.TrimSpace(trackingID); trackingID != "" {
				resolvedIDs[trackingID] = struct{}{}
			}
		}
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("iterate previous long-term reviews: %w", err)
	}

	blocks := make([]string, 0, len(records))
	seenIssues := make(map[string]struct{})
	seenResolutions := make(map[string]struct{})
	for _, record := range records {
		var block strings.Builder
		block.WriteString(fmt.Sprintf("%s[%s] %d-%d：%s；遗留约束：%s",
			record.scope, record.scopeKey, record.start, record.end, truncatePromptRunesBalanced(record.summary, 900),
			truncatePromptRunes(strings.Join(record.carry, "；"), 900)))
		issueCount := 0
		for _, issue := range record.issues {
			if issue.Severity != "critical" && issue.Severity != "warning" {
				continue
			}
			trackingID := strings.TrimSpace(issue.TrackingID)
			if _, resolved := resolvedIDs[trackingID]; trackingID != "" && resolved {
				continue
			}
			key := trackingID
			if key == "" {
				key = issue.Type + "\x00" + issue.Message
			}
			if _, duplicate := seenIssues[key]; duplicate {
				continue
			}
			seenIssues[key] = struct{}{}
			block.WriteString(fmt.Sprintf(
				"\n  历史问题[%s/%s，第%d-%d章] 证据：%s；问题：%s；建议：%s；可向前修复：%t",
				issue.Severity, issue.Type, issue.ChapterStart, issue.ChapterEnd,
				truncatePromptRunes(issue.Evidence, 350), truncatePromptRunes(issue.Message, 500),
				truncatePromptRunes(issue.Suggestion, 500), issue.CanFixForward,
			))
			issueCount++
			if issueCount == 2 {
				break
			}
		}
		resolutionCount := 0
		for _, resolution := range record.resolved {
			trackingID := strings.TrimSpace(resolution.TrackingID)
			if trackingID == "" {
				continue
			}
			if _, duplicate := seenResolutions[trackingID]; duplicate {
				continue
			}
			seenResolutions[trackingID] = struct{}{}
			if resolutionCount == 2 {
				break
			}
			block.WriteString(fmt.Sprintf(
				"\n  已解决[%s，第%d章] 证据：%s",
				resolution.TrackingID, resolution.ResolvedAtChapter,
				truncatePromptRunes(resolution.Evidence, 500),
			))
			resolutionCount++
		}
		blocks = append(blocks, block.String())
	}
	return strings.Join(blocks, "\n"), nil
}
