package services

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

const (
	narrativeCharacterLimit   = 80
	narrativeInteractionLimit = 100
	narrativeEmotionLimit     = 160
	narrativeForeshadowLimit  = 100
	narrativeSubplotLimit     = 50
)

type narrativeCharacterState struct {
	id      string
	name    string
	role    string
	profile json.RawMessage
	state   json.RawMessage
}

// BuildChapterAuditStoryStateContext exposes the same checkpoint-scoped story
// state used by long-term reviews to the independent chapter audit pipeline.
// It returns bounded text blocks so callers cannot accidentally replace the
// as-of reconstruction with current/future aggregate rows.
func (s *QualityService) BuildChapterAuditStoryStateContext(
	ctx context.Context,
	projectID string,
	chapterNum int,
) (map[string]string, error) {
	if chapterNum <= 0 {
		return map[string]string{}, nil
	}
	sections, err := s.loadNarrativeReviewStoryStateEvidence(
		ctx, projectID, max(1, chapterNum-20), chapterNum,
	)
	if err != nil {
		return nil, err
	}
	keyByTitle := map[string]string{
		"角色档案与检查点状态":  "characters",
		"人物关系与知情边界":   "character_interactions",
		"人物情绪弧线":      "emotional_arcs",
		"资源账本与流转":     "resources",
		"伏笔账本（截至检查点）": "foreshadowings",
		"支线进度（截至检查点）": "subplots",
	}
	result := make(map[string]string, len(sections))
	for _, section := range sections {
		if key := keyByTitle[section.title]; key != "" && strings.TrimSpace(section.value) != "" {
			result[key] = section.value
		}
	}
	return result, nil
}

// loadNarrativeReviewStoryStateEvidence builds checkpoint-scoped state with a
// fixed number of bounded queries. Character settlement snapshots are applied
// backwards so a full-book recheck cannot leak final character state into an
// earlier checkpoint.
func (s *QualityService) loadNarrativeReviewStoryStateEvidence(
	ctx context.Context,
	projectID string,
	chapterStart, chapterEnd int,
) ([]narrativeReviewContractSection, error) {
	sections := make([]narrativeReviewContractSection, 0, 6)
	var creationMode string
	if err := s.db.QueryRow(ctx,
		`SELECT COALESCE(creation_mode,'prompt_only') FROM projects WHERE id=$1`, projectID,
	).Scan(&creationMode); err != nil {
		return nil, fmt.Errorf("load long-term review creation mode: %w", err)
	}
	allowReferenceCharacters := creationModeImportsReferenceCharacters(creationMode)
	characters, err := s.loadNarrativeCharacterStateAt(
		ctx, projectID, chapterEnd, allowReferenceCharacters,
	)
	if err != nil {
		return nil, err
	}
	if len(characters) > 0 {
		lines := make([]string, 0, len(characters))
		for _, character := range characters {
			lines = append(lines, fmt.Sprintf("%s（%s）\n初始档案：%s\n截至第%d章状态：%s",
				character.name, character.role,
				truncatePromptRunes(string(chapterCharacterProfile(character.profile)), 500), chapterEnd,
				truncatePromptRunes(string(character.state), 600)))
		}
		sections = append(sections, narrativeReviewContractSection{
			title: "角色档案与检查点状态", value: strings.Join(lines, "\n"), limit: 5_000,
		})
	}

	interactions, err := s.loadNarrativeInteractionEvidence(
		ctx, projectID, chapterEnd, allowReferenceCharacters,
	)
	if err != nil {
		return nil, err
	}
	if interactions != "" {
		sections = append(sections, narrativeReviewContractSection{
			title: "人物关系与知情边界", value: interactions, limit: 4_000,
		})
	}

	emotions, err := s.loadNarrativeEmotionEvidence(
		ctx, projectID, chapterEnd, allowReferenceCharacters,
	)
	if err != nil {
		return nil, err
	}
	if emotions != "" {
		sections = append(sections, narrativeReviewContractSection{
			title: "人物情绪弧线", value: emotions, limit: 4_000,
		})
	}

	resources, err := loadStoryResourceEvidence(ctx, s.db, projectID, chapterEnd)
	if err != nil {
		return nil, err
	}
	if resources != "" {
		sections = append(sections, narrativeReviewContractSection{
			title: "资源账本与流转", value: resources, limit: 4_000,
		})
	}

	foreshadowings, err := s.loadNarrativeForeshadowingEvidence(ctx, projectID, chapterEnd)
	if err != nil {
		return nil, err
	}
	if foreshadowings != "" {
		sections = append(sections, narrativeReviewContractSection{
			title: "伏笔账本（截至检查点）", value: foreshadowings, limit: 5_000,
		})
	}

	subplots, err := s.loadNarrativeSubplotEvidence(ctx, projectID, chapterStart, chapterEnd)
	if err != nil {
		return nil, err
	}
	if subplots != "" {
		sections = append(sections, narrativeReviewContractSection{
			title: "支线进度（截至检查点）", value: subplots, limit: 3_000,
		})
	}
	return sections, nil
}

func (s *QualityService) loadNarrativeCharacterStateAt(
	ctx context.Context,
	projectID string,
	chapterEnd int,
	allowReferenceCharacters bool,
) ([]narrativeCharacterState, error) {
	rows, err := s.db.Query(ctx,
		`SELECT id, name, COALESCE(role_type,''), COALESCE(profile,'{}'), COALESCE(current_state,'{}')
		 FROM characters WHERE project_id=$1
		 ORDER BY CASE WHEN LOWER(COALESCE(role_type,'')) IN ('protagonist','main','main_character','antagonist') THEN 0 ELSE 1 END,
		          name, id LIMIT $2`, projectID, 5_000)
	if err != nil {
		return nil, fmt.Errorf("load long-term character state: %w", err)
	}
	characters := make([]narrativeCharacterState, 0, narrativeCharacterLimit)
	indexByID := make(map[string]int, narrativeCharacterLimit)
	for rows.Next() && len(characters) < narrativeCharacterLimit {
		var character narrativeCharacterState
		if err := rows.Scan(&character.id, &character.name, &character.role,
			rawJSONScanner{dst: &character.profile}, rawJSONScanner{dst: &character.state}); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan long-term character state: %w", err)
		}
		if !allowReferenceCharacters && characterImportedFromReference(character.profile) {
			continue
		}
		characters = append(characters, character)
		indexByID[character.id] = len(characters) - 1
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("iterate long-term character state: %w", err)
	}
	rows.Close()

	settlementRows, err := s.db.Query(ctx,
		`SELECT settlement.character_before
		 FROM chapter_state_settlements settlement
		 JOIN chapters chapter ON chapter.id=settlement.chapter_id
		 WHERE chapter.project_id=$1 AND chapter.chapter_num>$2
		 ORDER BY chapter.chapter_num DESC, settlement.created_at DESC, settlement.id`,
		projectID, chapterEnd)
	if err != nil {
		return nil, fmt.Errorf("load later character settlements: %w", err)
	}
	defer settlementRows.Close()
	for settlementRows.Next() {
		var raw json.RawMessage
		if err := settlementRows.Scan(rawJSONScanner{dst: &raw}); err != nil {
			return nil, fmt.Errorf("scan later character settlement: %w", err)
		}
		before := make(map[string]json.RawMessage)
		if err := json.Unmarshal(raw, &before); err != nil {
			return nil, fmt.Errorf("decode later character settlement: %w", err)
		}
		for id, state := range before {
			if index, ok := indexByID[id]; ok {
				characters[index].state = append(json.RawMessage(nil), state...)
			}
		}
	}
	if err := settlementRows.Err(); err != nil {
		return nil, fmt.Errorf("iterate later character settlements: %w", err)
	}
	return characters, nil
}

func (s *QualityService) loadNarrativeInteractionEvidence(
	ctx context.Context,
	projectID string,
	chapterEnd int,
	allowReferenceCharacters bool,
) (string, error) {
	rows, err := s.db.Query(ctx,
		`SELECT ca.name, cb.name, COALESCE(ca.profile,'{}'), COALESCE(cb.profile,'{}'),
		        COALESCE(ci.first_meet_chapter,0),
		        COALESCE(ci.last_interact_chapter,0), ci.relationship,
		        COALESCE(ci.info_known_by_a,'[]'), COALESCE(ci.info_known_by_b,'[]'),
		        ci.interaction_count, COALESCE(ci.notes,'')
		 FROM character_interactions ci
		 JOIN characters ca ON ca.id=ci.char_a_id AND ca.project_id=ci.project_id
		 JOIN characters cb ON cb.id=ci.char_b_id AND cb.project_id=ci.project_id
		 WHERE ci.project_id=$1
		   AND COALESCE(ci.first_meet_chapter,ci.last_interact_chapter,1)<=$2
		 ORDER BY ci.interaction_count DESC, ca.name, cb.name, ci.id LIMIT $3`,
		projectID, chapterEnd, 5_000)
	if err != nil {
		return "", fmt.Errorf("load long-term character interactions: %w", err)
	}
	defer rows.Close()
	var evidence strings.Builder
	count := 0
	for rows.Next() {
		var a, b, relationship, notes string
		var firstMeet, lastInteract, interactionCount int
		var knownA, knownB, profileA, profileB json.RawMessage
		if err := rows.Scan(&a, &b, rawJSONScanner{dst: &profileA}, rawJSONScanner{dst: &profileB},
			&firstMeet, &lastInteract, &relationship,
			rawJSONScanner{dst: &knownA}, rawJSONScanner{dst: &knownB},
			&interactionCount, &notes); err != nil {
			return "", fmt.Errorf("scan long-term character interaction: %w", err)
		}
		if !allowReferenceCharacters &&
			(characterImportedFromReference(profileA) || characterImportedFromReference(profileB)) {
			continue
		}
		if count == narrativeInteractionLimit {
			evidence.WriteString("……（人物关系已按稳定顺序截断）\n")
			break
		}
		if lastInteract > chapterEnd {
			meeting := "检查点前已相识"
			if firstMeet > 0 {
				meeting = fmt.Sprintf("第%d章相识", firstMeet)
			}
			evidence.WriteString(fmt.Sprintf("%s ↔ %s：%s；聚合关系在第%d章后仍有更新，未来状态未作为本检查点证据。\n",
				a, b, meeting, chapterEnd))
		} else {
			evidence.WriteString(fmt.Sprintf("%s ↔ %s：%s；初见%d，最近互动%d，共%d次；%s已知%s；%s已知%s；备注：%s\n",
				a, b, relationship, firstMeet, lastInteract, interactionCount,
				a, truncatePromptRunes(string(knownA), 300), b, truncatePromptRunes(string(knownB), 300),
				truncatePromptRunes(notes, 400)))
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("iterate long-term character interactions: %w", err)
	}
	return strings.TrimSpace(evidence.String()), nil
}

func (s *QualityService) loadNarrativeEmotionEvidence(
	ctx context.Context,
	projectID string,
	chapterEnd int,
	allowReferenceCharacters bool,
) (string, error) {
	rows, err := s.db.Query(ctx,
		`WITH ranked AS (
		   SELECT character.name, COALESCE(character.role_type,'') AS role_type,
		          COALESCE(character.profile,'{}') AS profile, arc.chapter_num,
		          arc.emotion, arc.intensity, COALESCE(arc.note,'') AS note, arc.id,
		          ROW_NUMBER() OVER (PARTITION BY arc.character_id ORDER BY arc.chapter_num, arc.id) AS first_rank,
		          ROW_NUMBER() OVER (PARTITION BY arc.character_id ORDER BY arc.chapter_num DESC, arc.id DESC) AS recent_rank
		   FROM emotional_arc_entries arc
		   JOIN characters character ON character.id=arc.character_id AND character.project_id=arc.project_id
		   WHERE arc.project_id=$1 AND arc.chapter_num<=$2
		 )
		 SELECT name, role_type, profile, chapter_num, emotion, intensity, note
		 FROM ranked WHERE first_rank<=2 OR recent_rank<=6
		 ORDER BY CASE WHEN LOWER(role_type) IN ('protagonist','main','main_character','antagonist') THEN 0 ELSE 1 END,
		          name, chapter_num, id LIMIT $3`, projectID, chapterEnd, 5_000)
	if err != nil {
		return "", fmt.Errorf("load long-term emotional arcs: %w", err)
	}
	defer rows.Close()
	var evidence strings.Builder
	count := 0
	for rows.Next() {
		var name, role, emotion, note string
		var profile json.RawMessage
		var chapterNum int
		var intensity float64
		if err := rows.Scan(&name, &role, rawJSONScanner{dst: &profile},
			&chapterNum, &emotion, &intensity, &note); err != nil {
			return "", fmt.Errorf("scan long-term emotional arc: %w", err)
		}
		if !allowReferenceCharacters && characterImportedFromReference(profile) {
			continue
		}
		if count == narrativeEmotionLimit {
			evidence.WriteString("……（情绪节点已按角色优先级截断）\n")
			break
		}
		evidence.WriteString(fmt.Sprintf("%s（%s）第%d章：%s %.2f；%s\n",
			name, role, chapterNum, emotion, intensity, truncatePromptRunes(note, 300)))
		count++
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("iterate long-term emotional arcs: %w", err)
	}
	return strings.TrimSpace(evidence.String()), nil
}

func (s *QualityService) loadNarrativeForeshadowingEvidence(
	ctx context.Context,
	projectID string,
	chapterEnd int,
) (string, error) {
	rows, err := s.db.Query(ctx,
		`SELECT foreshadow.content, COALESCE(foreshadow.status,''),
		        COALESCE(foreshadow.planned_embed_chapter,0), COALESCE(foreshadow.planned_resolve_chapter,0),
		        COALESCE(foreshadow.priority,0), COALESCE(foreshadow.cross_volume,FALSE),
		        COALESCE(embed_chapter.chapter_num,0), COALESCE(resolve_chapter.chapter_num,0),
		        COALESCE(foreshadow.origin,'manual')
		 FROM foreshadowings foreshadow
		 LEFT JOIN chapters embed_chapter ON embed_chapter.id=foreshadow.embed_chapter_id AND embed_chapter.project_id=foreshadow.project_id
		 LEFT JOIN chapters resolve_chapter ON resolve_chapter.id=foreshadow.resolve_chapter_id AND resolve_chapter.project_id=foreshadow.project_id
			 WHERE foreshadow.project_id=$1
			   AND COALESCE(foreshadow.origin,'manual')<>'reference_analysis'
			   AND (COALESCE(foreshadow.origin,'manual')<>'auto_extracted'
			        OR (foreshadow.embed_chapter_id IS NOT NULL
			            AND embed_chapter.chapter_num<=$2
			            AND EXISTS (SELECT 1 FROM chapter_state_settlements settlement
			                        WHERE settlement.chapter_id=foreshadow.embed_chapter_id)))
		   AND (foreshadow.planned_embed_chapter<=$2 OR foreshadow.planned_resolve_chapter<=$2
		        OR embed_chapter.chapter_num<=$2 OR foreshadow.cross_volume=TRUE)
		 ORDER BY foreshadow.priority DESC, foreshadow.planned_resolve_chapter, foreshadow.created_at, foreshadow.id
		 LIMIT $3`, projectID, chapterEnd, narrativeForeshadowLimit+1)
	if err != nil {
		return "", fmt.Errorf("load long-term foreshadowing ledger: %w", err)
	}
	defer rows.Close()
	var evidence strings.Builder
	count := 0
	for rows.Next() {
		var content, currentStatus, origin string
		var plannedEmbed, plannedResolve, priority, actualEmbed, actualResolve int
		var crossVolume bool
		if err := rows.Scan(&content, &currentStatus, &plannedEmbed, &plannedResolve,
			&priority, &crossVolume, &actualEmbed, &actualResolve, &origin); err != nil {
			return "", fmt.Errorf("scan long-term foreshadowing ledger: %w", err)
		}
		if count == narrativeForeshadowLimit {
			evidence.WriteString("……（伏笔账本已按稳定顺序截断）\n")
			break
		}
		statusAtCheckpoint := currentStatus
		switch {
		case actualResolve > 0 && actualResolve <= chapterEnd:
			statusAtCheckpoint = "resolved"
		case actualEmbed > 0 && actualEmbed <= chapterEnd:
			statusAtCheckpoint = "planted"
		case actualEmbed > chapterEnd || actualResolve > chapterEnd:
			statusAtCheckpoint = "planned"
		}
		// Review only what was known at this checkpoint. The schedule is
		// visible as a plan, but later chapter results must not become facts.
		if actualEmbed > chapterEnd {
			actualEmbed = 0
		}
		if actualResolve > chapterEnd {
			actualResolve = 0
		}
		if statusAtCheckpoint != "resolved" {
			content = chapterForeshadowingText(content, chapterEnd, plannedResolve)
		}
		if origin == "auto_extracted" {
			fmt.Fprintf(&evidence, "[P%d/%s/auto_extracted] 第%d章自动摘录，仅供核对，不设回收期限：%s\n",
				priority, statusAtCheckpoint, actualEmbed, truncatePromptRunes(content, 500))
			count++
			continue
		}
		evidence.WriteString(fmt.Sprintf("[P%d/%s/%s/跨卷%t] 计划埋设%d、回收%d；实际埋设%d、回收%d：%s\n",
			priority, statusAtCheckpoint, origin, crossVolume, plannedEmbed, plannedResolve,
			actualEmbed, actualResolve, truncatePromptRunes(content, 500)))
		count++
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("iterate long-term foreshadowing ledger: %w", err)
	}
	return strings.TrimSpace(evidence.String()), nil
}

func (s *QualityService) loadNarrativeSubplotEvidence(
	ctx context.Context,
	projectID string,
	chapterStart, chapterEnd int,
) (string, error) {
	rows, err := s.db.Query(ctx,
		`WITH ranked_checkpoints AS (
		   SELECT checkpoint.subplot_id, checkpoint.chapter_num, checkpoint.progress,
		          checkpoint.note, checkpoint.id,
		          ROW_NUMBER() OVER (
		            PARTITION BY checkpoint.subplot_id
		            ORDER BY checkpoint.chapter_num DESC, checkpoint.created_at DESC, checkpoint.id
		          ) AS checkpoint_rank
		   FROM subplot_checkpoints checkpoint
		   WHERE checkpoint.chapter_num<=$2
		 )
		 SELECT subplot.title, subplot.line_label, subplot.description, subplot.status,
		        subplot.priority, COALESCE(subplot.start_chapter,0), COALESCE(subplot.resolve_chapter,0),
		        COALESCE(checkpoint.chapter_num,0), COALESCE(checkpoint.progress,0), COALESCE(checkpoint.note,'')
		 FROM subplots subplot
		 LEFT JOIN ranked_checkpoints checkpoint
		   ON checkpoint.subplot_id=subplot.id AND checkpoint.checkpoint_rank=1
		 WHERE subplot.project_id=$1 AND COALESCE(subplot.start_chapter,1)<=$2
		 ORDER BY subplot.priority DESC, subplot.created_at, subplot.id LIMIT $3`,
		projectID, chapterEnd, narrativeSubplotLimit+1)
	if err != nil {
		return "", fmt.Errorf("load long-term subplot state: %w", err)
	}
	defer rows.Close()
	var evidence strings.Builder
	count := 0
	for rows.Next() {
		var title, label, description, status, note string
		var priority, start, resolve, last, progress int
		if err := rows.Scan(&title, &label, &description, &status, &priority,
			&start, &resolve, &last, &progress, &note); err != nil {
			return "", fmt.Errorf("scan long-term subplot state: %w", err)
		}
		if count == narrativeSubplotLimit {
			evidence.WriteString("……（支线已按优先级截断）\n")
			break
		}
		statusAtCheckpoint := status
		if status == "resolved" && resolve > chapterEnd {
			statusAtCheckpoint = "active"
		}
		rangeLabel := fmt.Sprintf("计划%d-%d", start, resolve)
		if start < chapterStart && chapterStart > 1 {
			rangeLabel += fmt.Sprintf("，本次范围从第%d章起", chapterStart)
		}
		evidence.WriteString(fmt.Sprintf("%s线 %s [%s/P%d] %s；截至第%d章进度%d%%：%s；最近节点：%s\n",
			label, title, statusAtCheckpoint, priority, rangeLabel, last, progress,
			truncatePromptRunes(description, 500), truncatePromptRunes(note, 300)))
		count++
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("iterate long-term subplot state: %w", err)
	}
	return strings.TrimSpace(evidence.String()), nil
}
