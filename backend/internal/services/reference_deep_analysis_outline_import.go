package services

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
)

func (s *ReferenceDeepAnalysisService) replaceReferenceAnalysisOutlines(
	ctx context.Context,
	projectID, refID string,
	nodes []map[string]interface{},
) error {
	return s.replaceReferenceAnalysisOutlinesForImport(ctx, nil, projectID, refID, nodes)
}

type referenceAnalysisOutlineImport struct {
	Level    string
	OrderNum int
	Title    string
	Content  json.RawMessage
}

func (s *ReferenceDeepAnalysisService) replaceReferenceAnalysisOutlinesForImport(
	ctx context.Context,
	owner *referenceAnalysisImportOwner,
	projectID, refID string,
	nodes []map[string]interface{},
) error {
	pending := make([]referenceAnalysisOutlineImport, 0, len(nodes))
	orderNum := 0
	for _, node := range nodes {
		title, _ := node["title"].(string)
		title = strings.TrimSpace(title)
		if title == "" {
			continue
		}
		orderNum++
		summary, _ := node["summary"].(string)
		level := "meso"
		if value, ok := node["level"].(string); ok {
			switch value = strings.ToLower(strings.TrimSpace(value)); value {
			case "macro", "meso", "micro":
				level = value
			}
		} else if value, ok := node["level"].(float64); ok {
			switch int(value) {
			case 1:
				level = "macro"
			case 3:
				level = "micro"
			}
		}
		content, err := json.Marshal(map[string]interface{}{
			"content":             summary,
			"key_events":          summary,
			"involved_characters": referenceImportStringSlice(node["involved_characters"]),
			"source":              "reference_analysis",
			"ref_id":              refID,
		})
		if err != nil {
			return fmt.Errorf("encode imported outline %q: %w", title, err)
		}
		pending = append(pending, referenceAnalysisOutlineImport{
			Level: level, OrderNum: orderNum, Title: title, Content: content,
		})
	}
	if err := s.withReferenceAnalysisImportMutation(ctx, projectID, owner, "clear stale reference outlines", func(tx *database.Tx) error {
		if _, err := tx.Exec(ctx,
			`DELETE FROM outlines WHERE project_id=$1 AND source_ref_id=$2`, projectID, refID,
		); err != nil {
			return fmt.Errorf("clear stale reference outlines: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}
	for start := 0; start < len(pending); start += referenceAnalysisImportWriteBatchSize {
		end := min(len(pending), start+referenceAnalysisImportWriteBatchSize)
		batchRows := pending[start:end]
		if err := s.withReferenceAnalysisImportMutation(ctx, projectID, owner, "import reference outline batch", func(tx *database.Tx) error {
			batch := &database.Batch{}
			for _, item := range batchRows {
				batch.Queue(
					`INSERT INTO outlines
					 (id,project_id,source_ref_id,level,order_num,title,content,created_at,updated_at)
					 VALUES ($1,$2,$3,$4,$5,$6,$7,NOW(),NOW())`,
					uuid.NewString(), projectID, refID, item.Level, item.OrderNum, item.Title, item.Content,
				)
			}
			return executeReferenceImportBatch(ctx, tx, batch, "import outlines")
		}); err != nil {
			return err
		}
	}
	return nil
}
