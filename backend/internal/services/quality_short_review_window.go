package services

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/novelbuilder/backend/internal/models"
)

// loadShortReviewWindow supplies a bounded near-term horizon to every short
// reviewer. It is one query for at most four chapters, independent of book size.
func (s *QualityService) loadShortReviewWindow(
	ctx context.Context,
	projectID string,
	chapterNum int,
) (string, error) {
	if chapterNum <= 1 {
		return "", nil
	}
	rows, err := s.db.Query(ctx,
		`SELECT chapter.chapter_num, chapter.version, COALESCE(chapter.title,''),
		        COALESCE(chapter.summary,''), COALESCE(chapter.content,''),
		        COALESCE(chapter.status,''), COALESCE(chapter.quality_report,'{}'),
		        `+shortReviewEvidenceMinimumRevisionSQL("chapter")+`
		 FROM chapters chapter
		 JOIN projects project ON project.id=chapter.project_id
		 WHERE chapter.project_id=$1 AND chapter.chapter_num<$2 AND chapter.status<>'rejected'
		 ORDER BY chapter.chapter_num DESC LIMIT 4`, projectID, chapterNum)
	if err != nil {
		return "", fmt.Errorf("load short-review rolling window: %w", err)
	}
	defer rows.Close()
	items := make([]string, 0, 4)
	for rows.Next() {
		var number, version int
		var qualityRevision int64
		var title, summary, content, status string
		var qualityRaw json.RawMessage
		if err := rows.Scan(
			&number, &version, &title, &summary, &content, &status,
			rawJSONScanner{dst: &qualityRaw}, &qualityRevision,
		); err != nil {
			return "", fmt.Errorf("scan short-review rolling window: %w", err)
		}
		var report models.QualityReport
		if err := json.Unmarshal(qualityRaw, &report); err != nil {
			return "", fmt.Errorf("decode short-review rolling report for chapter %d: %w", number, err)
		}
		currentReviewed := qualityReportReviewedForVersionAtRevision(&report, version, qualityRevision)
		historicallyReviewed := models.ShortTermQualityReportStructurallyReviewed(&report) &&
			report.ChapterVersion == version && report.QualityReviewRevision >= qualityRevision
		if status == "approved" && !historicallyReviewed {
			return "", fmt.Errorf("approved chapter %d lacks a complete short-term review for its current prose version", number)
		}
		if strings.TrimSpace(summary) == "" {
			summary = compactNarrativeExcerpt(content, 420)
		}
		var item strings.Builder
		item.WriteString(fmt.Sprintf("第%d章《%s》（%s）\n摘要：%s\n章首/章末证据：%s",
			number, title, status, truncatePromptRunes(summary, 650),
			compactNarrativeExcerpt(content, 720)))
		if currentReviewed {
			item.WriteString(fmt.Sprintf("\n当前短审：总分%.1f，通过%t，节奏回报%.2f，钩子%.2f，AI概率%.2f",
				report.OverallScore, report.Pass, report.RewardDensity,
				report.HookStrength, report.AIProbability))
		} else if historicallyReviewed {
			item.WriteString(fmt.Sprintf("\n历史短审（策略%d，待最终复核）：总分%.1f，通过%t，节奏回报%.2f，钩子%.2f，AI概率%.2f",
				report.PolicyVersion, report.OverallScore, report.Pass, report.RewardDensity,
				report.HookStrength, report.AIProbability))
		}
		items = append(items, item.String())
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("iterate short-review rolling window: %w", err)
	}
	for left, right := 0, len(items)-1; left < right; left, right = left+1, right-1 {
		items[left], items[right] = items[right], items[left]
	}
	return strings.Join(items, "\n\n"), nil
}
