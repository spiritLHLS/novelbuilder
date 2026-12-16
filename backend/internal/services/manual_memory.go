package services

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/novelbuilder/backend/internal/database"
)

// buildManualMemoryBlock returns the durable, user-authored change ledger.
// Manual edits and new plot requests outrank model inference and are injected
// into every subsequent blueprint/chapter prompt until explicitly superseded.
// The query is bounded so the ledger cannot consume the whole context window.
func buildManualMemoryBlock(
	ctx context.Context,
	db *database.DB,
	projectID string,
	limit int,
	rewritingChapterNums ...int,
) (string, error) {
	if limit <= 0 {
		limit = 20
	}
	rewritingChapterNum := 0
	for _, chapterNum := range rewritingChapterNums {
		if chapterNum > 0 {
			rewritingChapterNum = chapterNum
			break
		}
	}
	rows, err := db.Query(ctx, `
		WITH ranked AS (
			SELECT entity_type, entity_id, change_summary,
			       CAST(new_snapshot AS TEXT) AS new_snapshot, status, created_at, id,
			       ROW_NUMBER() OVER (
				       PARTITION BY entity_type, entity_id, change_summary
				       ORDER BY created_at DESC, id DESC
			       ) AS row_num
			FROM change_events
			WHERE project_id=$1 AND status <> 'obsolete'
		)
		SELECT ranked.entity_type, ranked.entity_id, ranked.change_summary,
		       ranked.new_snapshot, ranked.status,
		       COALESCE(chapters.title, ''), COALESCE(chapters.summary, ''),
		       COALESCE(chapters.version, 0), COALESCE(chapters.chapter_num, 0)
		FROM ranked
		LEFT JOIN chapters
		  ON ranked.entity_type='chapter' AND chapters.id=ranked.entity_id
		WHERE ranked.row_num=1
		ORDER BY ranked.created_at DESC, ranked.id DESC LIMIT $2`, projectID, limit)
	if err != nil {
		return "", fmt.Errorf("load manual memory: %w", err)
	}
	defer rows.Close()
	var b strings.Builder
	count := 0
	for rows.Next() {
		var entityType, entityID, summary, status string
		var currentTitle, currentSummary string
		var currentVersion, currentChapterNum int
		var snapshotText string
		if err := rows.Scan(
			&entityType, &entityID, &summary, &snapshotText, &status,
			&currentTitle, &currentSummary, &currentVersion, &currentChapterNum,
		); err != nil {
			return "", fmt.Errorf("scan manual memory: %w", err)
		}
		snapshot := json.RawMessage(snapshotText)
		rewriteIntentOnly := entityType == "chapter" &&
			rewritingChapterNum > 0 && currentChapterNum == rewritingChapterNum
		if entityType == "chapter" {
			var err error
			if rewriteIntentOnly {
				snapshot, err = currentChapterRewriteIntentSnapshot(snapshot, currentTitle, currentVersion)
			} else {
				snapshot, err = currentChapterMemorySnapshot(
					snapshot, currentTitle, currentSummary, currentVersion,
				)
			}
			if err != nil {
				return "", fmt.Errorf("sanitize chapter memory snapshot for %s: %w", entityID, err)
			}
		}
		if strings.TrimSpace(summary) == "" && len(snapshot) == 0 {
			continue
		}
		if count == 0 {
			b.WriteString("=== 人工变更与剧情意图（最高优先级长期记忆）===\n")
			b.WriteString("以下内容来自用户对已生成内容的修改或新增剧情要求，必须影响后续蓝图、卷纲、伏笔、角色状态、资源账本和章节生成；与模型推断冲突时以人工内容为准。\n")
		}
		count++
		b.WriteString(fmt.Sprintf("[%d] %s/%s 状态=%s\n", count, entityType, entityID, status))
		b.WriteString("要求：")
		b.WriteString(deterministicBatchDigest(summary, 1200))
		if len(snapshot) > 0 && string(snapshot) != "null" {
			var compact interface{}
			if err := json.Unmarshal(snapshot, &compact); err != nil {
				return "", fmt.Errorf("decode manual memory snapshot for %s/%s: %w", entityType, entityID, err)
			}
			encoded, err := json.Marshal(compact)
			if err != nil {
				return "", fmt.Errorf("encode manual memory snapshot for %s/%s: %w", entityType, entityID, err)
			}
			if entityType == "chapter" {
				if rewriteIntentOnly {
					b.WriteString("\n当前章节重写意图（驳回稿派生记忆已隔离）：")
				} else {
					b.WriteString("\n当前章节事实快照：")
				}
			} else {
				b.WriteString("\n新事实快照：")
			}
			b.WriteString(deterministicBatchDigest(string(encoded), 1800))
		}
		b.WriteString("\n")
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("iterate manual memory: %w", err)
	}
	if count == 0 {
		return "", nil
	}
	b.WriteString("处理规则：先将人工变更纳入当前任务，再检查受影响的蓝图、伏笔、时间线、角色和资源；若旧产物已不再一致，标记为待重审而不是静默沿用。\n\n")
	return b.String(), nil
}

func currentChapterRewriteIntentSnapshot(
	raw json.RawMessage,
	currentTitle string,
	currentVersion int,
) (json.RawMessage, error) {
	var source map[string]interface{}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed != "" && trimmed != "null" {
		if err := json.Unmarshal(raw, &source); err != nil {
			return nil, err
		}
	}
	if source == nil {
		source = make(map[string]interface{})
	}

	// The chapter currently being rewritten must not cite its own rejected body
	// or derived summary as durable memory. Only explicit user constraints and
	// audit identity survive into the clean regeneration prompt.
	projected := make(map[string]interface{}, 7)
	for _, key := range []string{"chapter_num", "constraint", "constraints", "explicit_constraints", "user_intent"} {
		if value, ok := source[key]; ok {
			projected[key] = value
		}
	}
	if strings.TrimSpace(currentTitle) != "" {
		projected["title"] = strings.TrimSpace(currentTitle)
	}
	if currentVersion > 0 {
		projected["version"] = currentVersion
	}
	if len(projected) == 0 {
		return nil, nil
	}
	return json.Marshal(projected)
}

func currentChapterMemorySnapshot(
	raw json.RawMessage,
	currentTitle, currentSummary string,
	currentVersion int,
) (json.RawMessage, error) {
	var source map[string]interface{}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed != "" && trimmed != "null" {
		if err := json.Unmarshal(raw, &source); err != nil {
			return nil, err
		}
	}
	if source == nil {
		source = make(map[string]interface{})
	}

	// A chapter change event is an audit record, not a second chapter store.
	// Historical bodies remain available in old/new_snapshot for inspection,
	// while prompts only receive durable intent plus the chapter's current facts.
	projected := make(map[string]interface{}, 7)
	for _, key := range []string{"chapter_num", "constraint", "constraints", "explicit_constraints", "user_intent"} {
		if value, ok := source[key]; ok {
			projected[key] = value
		}
	}
	if strings.TrimSpace(currentTitle) != "" {
		projected["title"] = strings.TrimSpace(currentTitle)
	} else if value, ok := source["title"]; ok {
		projected["title"] = value
	}
	if strings.TrimSpace(currentSummary) != "" {
		projected["summary"] = strings.TrimSpace(currentSummary)
	} else if value, ok := source["summary"]; ok {
		projected["summary"] = value
	}
	if currentVersion > 0 {
		projected["version"] = currentVersion
	} else if value, ok := source["version"]; ok {
		projected["version"] = value
	}
	if len(projected) == 0 {
		return nil, nil
	}
	return json.Marshal(projected)
}
