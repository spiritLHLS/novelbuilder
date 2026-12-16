package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
	"github.com/novelbuilder/backend/internal/workflow"
)

func (p WorkshopPlan) section(num, start, end int) string {
	line := func(value string) string { return strings.Join(strings.Fields(value), " ") }
	return fmt.Sprintf("第%d卷《%s》（第%d-%d章）：卷首状态：%s；本卷承诺：%s；因果推进：%s；卷内高潮：%s；卷末状态：%s",
		num, p.Title, start, end, line(p.Opening), line(p.Mission), line(p.Turns), line(p.Payoff), line(p.Handoff))
}

// Keep the original string or the importer's raw_content wrapper intact.
// Refuse lossy flattening of a custom structured master outline.
func appendWorkshopSection(master json.RawMessage, section string) (json.RawMessage, error) {
	var text string
	if json.Unmarshal(master, &text) == nil {
		return json.Marshal(text + "\n\n" + section)
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(master, &fields) == nil && fields != nil {
		if len(fields) == 0 {
			return json.Marshal(section)
		}
		if raw, ok := fields["raw_content"]; ok && json.Unmarshal(raw, &text) == nil {
			var nested map[string]json.RawMessage
			if json.Unmarshal([]byte(text), &nested) == nil && nested != nil {
				for _, key := range []string{"master_outline", "global_timeline", "content", "text", "summary", "description"} {
					var old string
					if json.Unmarshal(nested[key], &old) == nil && strings.TrimSpace(old) != "" {
						nested[key], _ = json.Marshal(old + "\n\n" + section)
						updated, _ := json.Marshal(nested)
						fields["raw_content"], _ = json.Marshal(string(updated))
						return json.Marshal(fields)
					}
				}
			} else {
				fields["raw_content"], _ = json.Marshal(text + "\n\n" + section)
				return json.Marshal(fields)
			}
		}
	}
	return nil, fmt.Errorf("%w：现有总纲是自定义结构，无法无损追加。请先将总纲整理为文本格式", ErrWorkshopInput)
}

func (s *BlueprintService) PublishWorkshopVolume(ctx context.Context, projectID string, req WorkshopRequest) (*models.Volume, error) {
	if err := req.Draft.validate(); err != nil {
		return nil, err
	}
	p := req.Draft.Plan
	if req.RemoveRound != "" || req.Checkpoint || p.Title == "" || p.Opening == "" || p.Mission == "" || p.Turns == "" || p.Payoff == "" || p.Handoff == "" {
		return nil, fmt.Errorf("%w：请补齐卷名、开局、目标、因果转折、高潮与卷末状态", ErrWorkshopInput)
	}
	// Parse potentially large reference analyses before locking. The scope
	// digest includes the completed source identities and their revisions.
	base, err := loadWorkshopScope(ctx, s.db, projectID)
	if err != nil {
		return nil, err
	}
	if base.Key != req.ScopeKey {
		return nil, ErrWorkshopConflict
	}
	var refNames []string
	if base.CreationMode == "same_world_new_story" {
		analyses, err := s.loadBlueprintReferenceAnalyses(ctx, projectID)
		if err != nil {
			return nil, err
		}
		refNames = referenceCharacterNamesFromAnalyses(analyses)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	w, err := s.editableWorkshop(ctx, tx, projectID, req)
	if err != nil {
		return nil, err
	}
	scope := w.Scope
	if scope.Blocker != "" {
		return nil, fmt.Errorf("%w：%s", ErrWorkshopConflict, scope.Blocker)
	}
	if err := ensureProjectReferenceCanonMutationIdleTx(ctx, tx, projectID, ""); err != nil {
		return nil, err
	}
	var busy bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM agent_sessions WHERE project_id=$1 AND status IN ('starting','queued','running','syncing'))
		OR EXISTS(SELECT 1 FROM task_queue WHERE project_id=$1 AND task_type='chapter_quality_check' AND status IN ('pending','running','paused'))`, projectID).Scan(&busy); err != nil {
		return nil, err
	}
	if busy {
		return nil, fmt.Errorf("%w：请等当前写作或审查结束", ErrWorkshopConflict)
	}
	vol := &models.Volume{ID: uuid.NewString(), ProjectID: projectID, VolumeNum: scope.VolumeNum, Title: p.Title,
		ChapterStart: scope.ChapterStart, ChapterEnd: scope.ChapterStart + w.Draft.ChapterCount - 1, Status: "draft"}
	if vol.ChapterEnd > maxImportChapterNum {
		return nil, fmt.Errorf("%w：超出最大章号", ErrWorkshopInput)
	}
	if scope.Protagonist != "" {
		if p.Protagonist != "" && p.Protagonist != scope.Protagonist {
			return nil, fmt.Errorf("%w：现有主角为%s，不能通过追加卷改名", ErrWorkshopInput, scope.Protagonist)
		}
		p.Protagonist = scope.Protagonist
	}
	if p.Protagonist == "" && (vol.VolumeNum == 1 || scope.CreationMode == "same_world_new_story") {
		return nil, fmt.Errorf("%w：请指定原创主角或先完善角色档案", ErrWorkshopInput)
	}
	if vol.VolumeNum > 1 && scope.Protagonist == "" && p.Protagonist != "" {
		return nil, fmt.Errorf("%w：请先在角色页核对已有主角，追加卷不会改动角色库", ErrWorkshopInput)
	}
	section := p.section(vol.VolumeNum, vol.ChapterStart, vol.ChapterEnd)
	if scope.CreationMode == "same_world_new_story" {
		for _, refName := range refNames {
			if strings.EqualFold(p.Protagonist, refName) {
				return nil, fmt.Errorf("%w：同世界新故事不能把参考书人物设为主角", ErrWorkshopInput)
			}
		}
		if !strings.Contains(section, p.Protagonist) {
			return nil, fmt.Errorf("%w：请在本卷情节中明确写出原创主角姓名", ErrWorkshopInput)
		}
	}
	if vol.VolumeNum == 1 && p.Protagonist != "" {
		section = "实体锚点：唯一主角" + p.Protagonist + "。\n" + section
		if scope.Protagonist == "" {
			if err := createWorkshopProtagonist(ctx, tx, projectID, p.Protagonist); err != nil {
				return nil, err
			}
		}
	}
	w.Draft.Plan = p
	mode := models.PlanSerial
	if w.Draft.Final {
		mode = models.PlanSerialFinal
	}
	bpID := scope.BlueprintID
	var existing json.RawMessage
	if bpID != "" {
		err := tx.QueryRow(ctx, `SELECT master_outline FROM book_blueprints WHERE id=$1 AND project_id=$2 AND version=$3 AND status=$4 FOR UPDATE`,
			bpID, projectID, scope.BlueprintVersion, scope.BlueprintStatus).Scan(rawJSONScanner{dst: &existing})
		if errors.Is(err, database.ErrNoRows) {
			return nil, workflow.ErrOptimisticLock
		}
		if err != nil {
			return nil, err
		}
		if vol.VolumeNum == 1 && string(existing) != "{}" && string(existing) != "\"\"" {
			return nil, fmt.Errorf("%w：已有总纲不能作为空白蓝图覆盖", ErrWorkshopConflict)
		}
	}
	master, err := json.Marshal(section)
	if err != nil {
		return nil, err
	}
	if vol.VolumeNum > 1 {
		master, err = appendWorkshopSection(existing, section)
		if err != nil {
			return nil, err
		}
	}
	if len(master) > maxBlueprintJSONBytes {
		return nil, fmt.Errorf("%w：总纲超过容量限制", ErrWorkshopInput)
	}
	if bpID == "" {
		bpID = uuid.NewString()
		result, err := tx.Exec(ctx, `INSERT INTO book_blueprints
			(id,project_id,world_bible_ref,master_outline,relation_graph,global_timeline,plan_mode,status,version,created_at,updated_at)
			VALUES ($1,$2,(SELECT id FROM world_bibles WHERE project_id=$2),$3,'{}','[]',$4,'draft',1,NOW(),NOW())
			ON CONFLICT(project_id) DO NOTHING`, bpID, projectID, master, mode)
		if err != nil {
			return nil, err
		}
		if result.RowsAffected() != 1 {
			return nil, workflow.ErrOptimisticLock
		}
	} else {
		result, err := tx.Exec(ctx, `UPDATE book_blueprints SET master_outline=$1,plan_mode=$2,status='draft',
			world_bible_ref=COALESCE(world_bible_ref,(SELECT id FROM world_bibles WHERE project_id=$4)),
			version=version+1,review_comment='',error_message=NULL,updated_at=NOW()
			WHERE id=$3 AND project_id=$4 AND version=$5 AND status=$6`, master, mode, bpID, projectID, scope.BlueprintVersion, scope.BlueprintStatus)
		if err != nil {
			return nil, err
		}
		if result.RowsAffected() != 1 {
			return nil, workflow.ErrOptimisticLock
		}
	}
	vol.BlueprintID = &bpID
	if _, err := tx.Exec(ctx, `INSERT INTO volumes (id,project_id,volume_num,title,blueprint_id,chapter_start,chapter_end,status,created_at,updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,'draft',NOW(),NOW())`, vol.ID, projectID, vol.VolumeNum, vol.Title, bpID, vol.ChapterStart, vol.ChapterEnd); err != nil {
		return nil, err
	}
	// Tail-only change: never invalidate already settled chapters, approvals,
	// volume summaries, cleanup results, character state or earlier outlines.
	if err := advanceProjectReviewRevisionsFromChapterTx(ctx, tx, projectID, vol.ChapterStart, vol.ChapterStart); err != nil {
		return nil, err
	}
	params, _ := json.Marshal(map[string]any{"plan_mode": mode, "volume_num": vol.VolumeNum})
	output, _ := json.Marshal(map[string]any{"master_outline": json.RawMessage(master), "appended_volume": vol, "plan_mode": mode})
	if err := s.wf.TrackVolumePlanTx(ctx, tx, projectID, bpID, params, output); err != nil {
		return nil, err
	}
	w.addRound(scope, "published", WorkshopReply{})
	w.Draft = newWorkshopDraft()
	w.Draft.ChapterCount = req.Draft.ChapterCount
	w.Draft.Constraints = req.Draft.Constraints
	w.BaseKey = ""
	if err := w.persist(ctx, tx, projectID); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return vol, nil
}

func createWorkshopProtagonist(ctx context.Context, tx *database.Tx, projectID, name string) error {
	name, role, profile, err := normalizeCharacterInput(name, "protagonist", json.RawMessage(`{}`))
	if err != nil {
		return fmt.Errorf("%w：主角姓名无效", ErrWorkshopInput)
	}
	// No outcomes, prospective decisions or character state from the last
	// scene may become true for the protagonist at chapter one.
	result, err := tx.Exec(ctx, `INSERT INTO characters (id,project_id,name,role_type,profile,current_state,created_at,updated_at)
		SELECT $1,$2,$3,$4,$5,'{}',NOW(),NOW() WHERE NOT EXISTS
		(SELECT 1 FROM characters WHERE project_id=$2 AND LOWER(name)=LOWER($3)) ON CONFLICT(project_id,name) DO NOTHING`,
		uuid.NewString(), projectID, name, role, profile)
	if err != nil {
		return err
	}
	if result.RowsAffected() != 1 {
		return fmt.Errorf("%w：角色库中已有同名角色，请先核对其身份", ErrWorkshopInput)
	}
	_, err = queueProjectRAGRebuildAfterMutation(ctx, tx, projectID)
	return err
}
