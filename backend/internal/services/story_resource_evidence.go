package services

import (
	"context"
	"fmt"
	"strings"

	"github.com/novelbuilder/backend/internal/database"
)

const storyResourceEvidenceLimit = 100
const storyResourceChangeEvidenceLimit = 120

// loadStoryResourceEvidence uses two bounded queries and reconstructs resource
// quantities as of a chapter checkpoint, excluding changes recorded in later
// chapters while retaining chapterless manual corrections as canonical state.
func loadStoryResourceEvidence(
	ctx context.Context,
	db *database.DB,
	projectID string,
	chapterEnd int,
) (string, error) {
	rows, err := db.Query(ctx,
		`WITH future_changes AS (
		   SELECT resource_change.resource_id, SUM(resource_change.delta) AS delta
		   FROM story_resource_changes resource_change
		   JOIN chapters chapter ON chapter.id=resource_change.chapter_id
		   WHERE chapter.project_id=$1 AND chapter.chapter_num>$2
		   GROUP BY resource_change.resource_id
		 )
		 SELECT resource.name, resource.category,
		        resource.quantity-COALESCE(future_changes.delta,0),
		        resource.unit, resource.description, resource.holder
		 FROM story_resources resource
		 LEFT JOIN future_changes ON future_changes.resource_id=resource.id
		 WHERE resource.project_id=$1
		 ORDER BY resource.category, resource.name, resource.id LIMIT $3`,
		projectID, max(0, chapterEnd), storyResourceEvidenceLimit+1,
	)
	if err != nil {
		return "", fmt.Errorf("load story resource evidence: %w", err)
	}
	var evidence strings.Builder
	count := 0
	for rows.Next() {
		var name, category, unit, description, holder string
		var quantity float64
		if err := rows.Scan(&name, &category, &quantity, &unit, &description, &holder); err != nil {
			rows.Close()
			return "", fmt.Errorf("scan story resource evidence: %w", err)
		}
		if count == storyResourceEvidenceLimit {
			evidence.WriteString("……（资源列表已按稳定顺序截断）\n")
			break
		}
		evidence.WriteString(fmt.Sprintf("[%s] %s：%.2f%s；持有者：%s；%s\n",
			category, name, quantity, unit, holder, truncatePromptRunes(description, 300)))
		count++
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return "", fmt.Errorf("iterate story resource evidence: %w", err)
	}
	rows.Close()
	if count == 0 {
		return "", nil
	}

	changeRows, err := db.Query(ctx,
		`SELECT resource.name, COALESCE(chapter.chapter_num,0), resource_change.delta, resource_change.reason
		 FROM story_resource_changes resource_change
		 JOIN story_resources resource ON resource.id=resource_change.resource_id
		 LEFT JOIN chapters chapter ON chapter.id=resource_change.chapter_id
		 WHERE resource.project_id=$1
		   AND (resource_change.chapter_id IS NULL OR chapter.chapter_num<=$2)
		 ORDER BY CASE WHEN resource_change.chapter_id IS NULL THEN 1 ELSE 0 END,
		          chapter.chapter_num DESC, resource_change.created_at DESC, resource_change.id
		 LIMIT $3`,
		projectID, max(0, chapterEnd), storyResourceChangeEvidenceLimit,
	)
	if err != nil {
		return "", fmt.Errorf("load story resource change evidence: %w", err)
	}
	defer changeRows.Close()
	var changes strings.Builder
	for changeRows.Next() {
		var name, reason string
		var chapterNum int
		var delta float64
		if err := changeRows.Scan(&name, &chapterNum, &delta, &reason); err != nil {
			return "", fmt.Errorf("scan story resource change evidence: %w", err)
		}
		checkpoint := "手工校正"
		if chapterNum > 0 {
			checkpoint = fmt.Sprintf("第%d章", chapterNum)
		}
		changes.WriteString(fmt.Sprintf("%s %s %+.2f：%s\n",
			checkpoint, name, delta, truncatePromptRunes(reason, 300)))
	}
	if err := changeRows.Err(); err != nil {
		return "", fmt.Errorf("iterate story resource change evidence: %w", err)
	}
	if changes.Len() > 0 {
		evidence.WriteString("\n近期变动：\n")
		evidence.WriteString(changes.String())
	}
	return evidence.String(), nil
}

func (s *ChapterService) appendStoryResourceEvidence(
	ctx context.Context,
	prompt *strings.Builder,
	projectID string,
	chapterNum int,
	budget int,
) error {
	evidence, err := loadStoryResourceEvidence(ctx, s.db, projectID, chapterNum-1)
	if err != nil {
		return err
	}
	if strings.TrimSpace(evidence) == "" {
		return nil
	}
	prompt.WriteString("=== 资源账本（写作前状态）===\n")
	prompt.WriteString(truncatePromptRunes(evidence, budget))
	prompt.WriteString("\n本章只能消费账本中已有资源。新增、转移或消耗要通过动作、交易、损耗或后果留下可核对证据；已有归属不重复解释，只有精确数量会影响选择或后续连续性时才写进正文。\n\n")
	return nil
}
