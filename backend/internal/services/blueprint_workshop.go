package services

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
	"github.com/novelbuilder/backend/internal/workflow"
)

var (
	ErrWorkshopInput    = errors.New("构思内容有误")
	ErrWorkshopConflict = errors.New("构思或项目状态已变化")
)

const workshopHistoryLimit = 20

// Only Plan is eligible for publication. Draft questions, comparisons, rejected
// alternatives and checkpoints never become project evidence.
type WorkshopPlan struct {
	Title       string `json:"title"`
	Protagonist string `json:"protagonist"`
	Opening     string `json:"opening"`
	Mission     string `json:"mission"`
	Turns       string `json:"turns"`
	Payoff      string `json:"payoff"`
	Handoff     string `json:"handoff"`
}

type WorkshopDraft struct {
	Intent       string       `json:"intent"`
	Prompt       string       `json:"prompt"`
	Constraints  string       `json:"constraints"`
	ChapterCount int          `json:"chapter_count"`
	Final        bool         `json:"final"`
	Selected     []string     `json:"selected"`
	Plan         WorkshopPlan `json:"plan"`
}

type WorkshopOption struct {
	ID       string       `json:"id"`
	Pitch    string       `json:"pitch"`
	Tradeoff string       `json:"tradeoff"`
	Plan     WorkshopPlan `json:"plan"`
}

type WorkshopReply struct {
	Reply    string           `json:"reply"`
	Question string           `json:"question"`
	Options  []WorkshopOption `json:"options"`
}

type WorkshopRound struct {
	ID           string        `json:"id"`
	Kind         string        `json:"kind"`
	VolumeNum    int           `json:"volume_num"`
	ChapterStart int           `json:"chapter_start"`
	Draft        WorkshopDraft `json:"draft"`
	WorkshopReply
	CreatedAt time.Time `json:"created_at"`
}

type WorkshopState struct {
	Revision int64           `json:"revision"`
	BaseKey  string          `json:"base_key"`
	TaskID   string          `json:"task_id,omitempty"`
	Draft    WorkshopDraft   `json:"draft"`
	History  []WorkshopRound `json:"history"`
}

type WorkshopRequest struct {
	Revision    int64         `json:"revision"`
	ScopeKey    string        `json:"scope_key"`
	Draft       WorkshopDraft `json:"draft"`
	Checkpoint  bool          `json:"checkpoint"`
	RemoveRound string        `json:"remove_round"`
}

type WorkshopScope struct {
	Key              string `json:"key"`
	Title            string `json:"title"`
	ProjectStatus    string `json:"project_status"`
	CreationMode     string `json:"creation_mode"`
	BlueprintID      string `json:"blueprint_id"`
	BlueprintVersion int    `json:"blueprint_version"`
	BlueprintStatus  string `json:"blueprint_status"`
	PlanMode         string `json:"plan_mode"`
	VolumeNum        int    `json:"volume_num"`
	ChapterStart     int    `json:"chapter_start"`
	LatestChapter    int    `json:"latest_chapter"`
	LatestOutline    int    `json:"latest_outline"`
	PreviousTitle    string `json:"previous_title"`
	ReferenceCount   int    `json:"reference_count"`
	Protagonist      string `json:"protagonist"`
	Blocker          string `json:"blocker"`
}

type BlueprintWorkshop struct {
	WorkshopState
	Scope WorkshopScope `json:"scope"`
}

type workshopReader interface {
	QueryRow(context.Context, string, ...interface{}) *database.Row
	Query(context.Context, string, ...interface{}) (*database.Rows, error)
}

func newWorkshopDraft() WorkshopDraft {
	return WorkshopDraft{Intent: "explore", ChapterCount: 12, Selected: []string{}}
}

func loadWorkshopState(ctx context.Context, db workshopReader, projectID string) (WorkshopState, error) {
	var revision int64
	var raw json.RawMessage
	err := db.QueryRow(ctx, `SELECT revision,state FROM blueprint_workshops WHERE project_id=$1`, projectID).
		Scan(&revision, rawJSONScanner{dst: &raw})
	state := WorkshopState{Draft: newWorkshopDraft(), History: []WorkshopRound{}}
	if errors.Is(err, database.ErrNoRows) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	if err = json.Unmarshal(raw, &state); err != nil {
		return state, err
	}
	state.Revision = revision
	return state, nil
}

func (w *WorkshopState) persist(ctx context.Context, tx *database.Tx, projectID string) error {
	previous := w.Revision
	w.Revision++
	raw, err := json.Marshal(w)
	if err != nil {
		return err
	}
	result, err := tx.Exec(ctx, `INSERT INTO blueprint_workshops (project_id,revision,state,updated_at)
		VALUES ($1,$2,$3,NOW()) ON CONFLICT(project_id) DO UPDATE SET
		revision=EXCLUDED.revision,state=EXCLUDED.state,updated_at=NOW()
		WHERE blueprint_workshops.revision=$4`, projectID, w.Revision, raw, previous)
	if err != nil {
		return err
	}
	if result.RowsAffected() != 1 {
		return workflow.ErrOptimisticLock
	}
	return nil
}

// Scope is computed both on read and under the project lock at publication.
// A stale tab cannot attach an old draft to a different volume or chapter range.
func loadWorkshopScope(ctx context.Context, db workshopReader, projectID string) (WorkshopScope, error) {
	var s WorkshopScope
	var revision int64
	var latestID string
	var latestVersion int
	var latestStatus string
	var genre, description, style, language string
	err := db.QueryRow(ctx, `SELECT p.title,COALESCE(p.status,'draft'),COALESCE(p.creation_mode,'prompt_only'),
		p.narrative_review_revision,COALESCE(p.genre,''),COALESCE(p.description,''),COALESCE(p.style_description,''),p.language,COALESCE(CAST(b.id AS TEXT),''),COALESCE(b.version,0),COALESCE(b.status,''),COALESCE(b.plan_mode,''),
		COALESCE(c.chapter_num,0),COALESCE(CAST(c.id AS TEXT),''),COALESCE(c.version,0),COALESCE(c.status,''),
		COALESCE((SELECT MAX(order_num) FROM outlines WHERE project_id=p.id AND level='chapter' AND source_ref_id IS NULL),0)
		FROM projects p LEFT JOIN book_blueprints b ON b.project_id=p.id
		LEFT JOIN chapters c ON c.project_id=p.id AND c.chapter_num=(SELECT MAX(chapter_num) FROM chapters WHERE project_id=p.id)
		WHERE p.id=$1`, projectID).Scan(&s.Title, &s.ProjectStatus, &s.CreationMode, &revision, &genre, &description, &style, &language, &s.BlueprintID, &s.BlueprintVersion, &s.BlueprintStatus, &s.PlanMode,
		&s.LatestChapter, &latestID, &latestVersion, &latestStatus, &s.LatestOutline)
	if err != nil {
		return s, err
	}
	cc, err := loadContinuationContext(ctx, db, projectID)
	if err != nil {
		return s, err
	}
	s.ChapterStart, s.VolumeNum = 1, 1
	if cc.Enabled && cc.ReferenceChapterCount > 0 {
		s.ChapterStart = cc.StartChapter
	}
	rows, err := db.Query(ctx, `SELECT id,volume_num,COALESCE(title,''),COALESCE(chapter_start,0),COALESCE(chapter_end,0),COALESCE(CAST(blueprint_id AS TEXT),'')
		FROM volumes WHERE project_id=$1 ORDER BY volume_num LIMIT $2`, projectID, models.MaxSerialVolumes+1)
	if err != nil {
		return s, err
	}
	hash := sha256.New()
	details, _ := json.Marshal([]any{projectID, revision, genre, description, style, language, latestID, latestVersion, latestStatus, cc.RefID})
	hash.Write(details)
	for rows.Next() {
		var id, bp string
		var num, first, last int
		if err := rows.Scan(&id, &num, &s.PreviousTitle, &first, &last, &bp); err != nil {
			rows.Close()
			return s, err
		}
		if num != s.VolumeNum || first != s.ChapterStart || last < first || bp != s.BlueprintID {
			s.Blocker = "已有卷号或章节范围不连续，请先在蓝图中核对分卷。"
		}
		fmt.Fprintf(hash, "%s|%d|%d|%d|", id, num, first, last)
		s.ChapterStart, s.VolumeNum = last+1, num+1
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return s, err
	}
	roles, err := db.Query(ctx, `SELECT name,profile FROM characters WHERE project_id=$1
		AND LOWER(role_type) IN ('protagonist','main','main_character','主角') ORDER BY created_at,id LIMIT 100`, projectID)
	if err != nil {
		return s, err
	}
	for roles.Next() {
		var name string
		var profile json.RawMessage
		if err := roles.Scan(&name, rawJSONScanner{dst: &profile}); err != nil {
			roles.Close()
			return s, err
		}
		if characterImportedFromReference(profile) && !creationModeImportsReferenceCharacters(s.CreationMode) {
			continue
		}
		s.Protagonist = name
		break
	}
	roles.Close()
	if err := roles.Err(); err != nil {
		return s, err
	}
	switch {
	case s.VolumeNum > models.MaxSerialVolumes:
		s.Blocker = fmt.Sprintf("已达到 %d 卷的规划上限。", models.MaxSerialVolumes)
	case s.BlueprintStatus == "paused" || s.BlueprintStatus == "generating":
		s.Blocker = "整书蓝图任务尚未结束，请先处理该任务。"
	case s.BlueprintID != "" && s.VolumeNum == 1 && s.BlueprintStatus != "failed":
		s.Blocker = "现有蓝图缺少分卷，不能直接覆盖。请先处理原蓝图。"
	case s.VolumeNum > 1 && s.BlueprintStatus != "approved":
		s.Blocker = "请先在蓝图管理中审核通过已有蓝图，再追加下一卷。"
	case s.LatestChapter >= s.ChapterStart || s.LatestOutline >= s.ChapterStart:
		s.Blocker = "待规划范围内已有正文或章纲，不能直接追加。请先核对现有分卷范围。"
	}
	if creationModeRequiresReference(s.CreationMode) {
		refs, err := db.Query(ctx, `SELECT r.id,COALESCE(CAST(r.analysis_job_id AS TEXT),''),r.content_revision
			FROM reference_materials r WHERE r.project_id=$1 AND r.status='completed' AND `+completedReferenceSourcePredicate+` ORDER BY r.id`, projectID)
		if err != nil {
			return s, err
		}
		for refs.Next() {
			var id, job, content string
			if err := refs.Scan(&id, &job, &content); err != nil {
				refs.Close()
				return s, err
			}
			fmt.Fprintf(hash, "%s|%s|%s|", id, job, content)
			s.ReferenceCount++
		}
		refs.Close()
		if err := refs.Err(); err != nil {
			return s, err
		}
		if s.CreationMode == "continuation" && (!cc.Enabled || cc.ReferenceChapterCount == 0) {
			s.Blocker = "请先选定已导入章节的续写底本。"
		} else if s.CreationMode != "continuation" && s.ReferenceCount == 0 {
			s.Blocker = "此创作模式需要先完成参考书分析。"
		}
		if s.CreationMode == "same_world_new_story" {
			var hasWorld bool
			if err := db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM world_bibles WHERE project_id=$1 AND length(CAST(content AS TEXT))>4)`, projectID).Scan(&hasWorld); err != nil {
				return s, err
			}
			if !hasWorld {
				s.Blocker = "同世界新故事需要先导入世界观。"
			}
		}
	}
	// Pausing a project changes its lifecycle, not the facts of the story.
	story := s
	story.ProjectStatus = ""
	raw, _ := json.Marshal(story)
	hash.Write(raw)
	s.Key = fmt.Sprintf("%x", hash.Sum(nil))
	return s, nil
}

func (s *BlueprintService) GetWorkshop(ctx context.Context, projectID string) (*BlueprintWorkshop, error) {
	state, err := loadWorkshopState(ctx, s.db, projectID)
	if err != nil {
		return nil, err
	}
	scope, err := loadWorkshopScope(ctx, s.db, projectID)
	if err != nil {
		return nil, err
	}
	return &BlueprintWorkshop{WorkshopState: state, Scope: scope}, nil
}

func (plan *WorkshopPlan) normalize() error {
	for _, field := range []struct {
		name  string
		value *string
		limit int
	}{
		{"卷名", &plan.Title, 120}, {"主角", &plan.Protagonist, 100}, {"开局", &plan.Opening, 500},
		{"目标", &plan.Mission, 500}, {"转折", &plan.Turns, 1500}, {"兑现", &plan.Payoff, 600}, {"交接", &plan.Handoff, 500},
	} {
		*field.value = strings.TrimSpace(*field.value)
		if utf8.RuneCountInString(*field.value) > field.limit || strings.ContainsRune(*field.value, 0) {
			return fmt.Errorf("%w：%s限 %d 字", ErrWorkshopInput, field.name, field.limit)
		}
	}
	if strings.ContainsAny(plan.Protagonist+plan.Title, "\n\r") {
		return fmt.Errorf("%w：卷名和主角姓名不能换行", ErrWorkshopInput)
	}
	return nil
}

func (d *WorkshopDraft) validate() error {
	if !slices.Contains([]string{"explore", "develop", "converge"}, d.Intent) || d.ChapterCount < 1 || d.ChapterCount > 1000 {
		return fmt.Errorf("%w：请选择构思方式和 1–1000 章的卷长", ErrWorkshopInput)
	}
	if utf8.RuneCountInString(d.Prompt) > 4000 || utf8.RuneCountInString(d.Constraints) > 2000 || len(d.Selected) > 3 || strings.ContainsRune(d.Prompt+d.Constraints, 0) {
		return fmt.Errorf("%w：本轮输入限 4000 字，固定要求限 2000 字，最多同时选 3 个方向", ErrWorkshopInput)
	}
	if d.Selected == nil {
		d.Selected = []string{}
	}
	return d.Plan.normalize()
}

func (w *WorkshopState) selectedOptions() []WorkshopOption {
	var out []WorkshopOption
	for _, r := range w.History {
		for _, op := range r.Options {
			if slices.Contains(w.Draft.Selected, op.ID) {
				out = append(out, op)
			}
		}
	}
	return out
}

func (w *WorkshopState) addRound(scope WorkshopScope, kind string, reply WorkshopReply) {
	round := WorkshopRound{ID: uuid.NewString(), Kind: kind, VolumeNum: scope.VolumeNum, ChapterStart: scope.ChapterStart,
		Draft: w.Draft, WorkshopReply: reply, CreatedAt: time.Now().UTC()}
	w.History = append([]WorkshopRound{round}, w.History...)
	if len(w.History) > workshopHistoryLimit {
		w.History = w.History[:workshopHistoryLimit]
		filtered := []string{}
		for _, op := range w.selectedOptions() {
			filtered = append(filtered, op.ID)
		}
		w.Draft.Selected = filtered
	}
}

// The task carries only the exact revision. Its text is read from the project
// workspace, never from a caller-controlled task payload.
type workshopTask struct {
	Revision           int64                             `json:"revision"`
	GenerationSettings *models.ProjectGenerationSettings `json:"generation_settings,omitempty"`
}

func (s *BlueprintService) SaveWorkshop(ctx context.Context, projectID string, req WorkshopRequest, discuss bool) (*BlueprintWorkshop, error) {
	if err := req.Draft.validate(); err != nil {
		return nil, err
	}
	if discuss && (req.Checkpoint || req.RemoveRound != "") || req.Checkpoint && req.RemoveRound != "" {
		return nil, ErrWorkshopInput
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
	if req.RemoveRound != "" {
		idx := slices.IndexFunc(w.History, func(r WorkshopRound) bool { return r.ID == req.RemoveRound })
		if idx < 0 {
			return nil, workflow.ErrOptimisticLock
		}
		removed := w.History[idx]
		w.History = slices.Delete(w.History, idx, idx+1)
		for _, option := range removed.Options {
			w.Draft.Selected = slices.DeleteFunc(w.Draft.Selected, func(id string) bool { return id == option.ID })
		}
	}
	if req.Checkpoint {
		w.addRound(w.Scope, "checkpoint", WorkshopReply{})
	}
	if discuss {
		if w.Scope.ProjectStatus == "paused" {
			return nil, fmt.Errorf("%w：项目已暂停，请恢复项目后再讨论", ErrWorkshopConflict)
		}
		if w.Scope.VolumeNum > models.MaxSerialVolumes {
			return nil, ErrWorkshopInput
		}
		if strings.TrimSpace(w.Draft.Prompt+w.Draft.Constraints) == "" && len(w.Draft.Selected) == 0 && w.Draft.Plan == (WorkshopPlan{}) && w.Scope.LatestChapter == 0 {
			return nil, fmt.Errorf("%w：先写一个想法，或选择一个方向", ErrWorkshopInput)
		}
		payload, _ := json.Marshal(workshopTask{Revision: w.Revision + 1})
		taskReq := models.CreateTaskRequest{TaskType: "blueprint_discuss", ProjectID: projectID, Payload: payload, Priority: 6, MaxAttempts: 1}
		if err := s.taskQueue.validateTaskRequest(taskReq); err != nil {
			return nil, err
		}
		task, err := s.taskQueue.enqueueProjectTaskTx(ctx, tx, taskReq)
		if err != nil {
			return nil, err
		}
		w.TaskID = task.ID
	}
	if err := w.persist(ctx, tx, projectID); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return w, nil
}

func (s *BlueprintService) editableWorkshop(ctx context.Context, tx *database.Tx, projectID string, req WorkshopRequest) (*BlueprintWorkshop, error) {
	if err := lockProjectForTaskEnqueue(ctx, tx, projectID); err != nil {
		return nil, err
	}
	if err := s.taskQueue.ensureExclusiveProjectTaskGroupAvailableTx(ctx, tx, projectID, "blueprint_discuss", ""); err != nil {
		return nil, err
	}
	state, err := loadWorkshopState(ctx, tx, projectID)
	if err != nil {
		return nil, err
	}
	if state.Revision != req.Revision {
		return nil, workflow.ErrOptimisticLock
	}
	scope, err := loadWorkshopScope(ctx, tx, projectID)
	if err != nil {
		return nil, err
	}
	if scope.Key != req.ScopeKey {
		return nil, fmt.Errorf("%w：蓝图、章节或设定已更新，请刷新后核对本卷范围", ErrWorkshopConflict)
	}
	state.Draft = req.Draft
	available := make(map[string]bool)
	for _, round := range state.History {
		if round.VolumeNum != scope.VolumeNum {
			continue
		}
		for _, op := range round.Options {
			available[op.ID] = true
		}
	}
	for _, id := range req.Draft.Selected {
		if !available[id] {
			return nil, fmt.Errorf("%w：请选择当前卷的方向", ErrWorkshopInput)
		}
		delete(available, id)
	}
	state.BaseKey = scope.Key
	state.TaskID = ""
	return &BlueprintWorkshop{WorkshopState: state, Scope: scope}, nil
}

func (s *BlueprintService) RunWorkshopDiscussion(ctx context.Context, task models.TaskQueueItem) error {
	var payload workshopTask
	if task.ProjectID == nil || json.Unmarshal(task.Payload, &payload) != nil || payload.Revision <= 0 {
		return NonRetryableTaskError(ErrWorkshopInput)
	}
	projectID := *task.ProjectID
	if err := checkOperationTaskLease(ctx, s.db, projectID); err != nil {
		return err
	}
	w, err := s.GetWorkshop(ctx, projectID)
	if err != nil {
		return err
	}
	// A worker may restart after publishing the reply and before completing
	// the queue row. Do not pay for another response in that case.
	if w.TaskID == task.ID && w.Revision == payload.Revision+1 {
		return nil
	}
	if w.TaskID != task.ID || w.Revision != payload.Revision || w.BaseKey != w.Scope.Key {
		return NonRetryableTaskError(fmt.Errorf("%w：请重新发起本轮讨论", ErrWorkshopConflict))
	}
	ctx, _, _, err = ResolveProjectGenerationSettingsSnapshot(ctx, s.db, projectID, payload.GenerationSettings)
	if err != nil {
		return err
	}

	// Do not hold a database transaction while reading context or waiting on AI.
	reply, err := s.generateWorkshopReply(ctx, projectID, w)
	if err != nil {
		return err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = lockOperationTaskLease(ctx, tx, projectID); err != nil {
		return err
	}
	if err = lockProjectForTaskEnqueue(ctx, tx, projectID); err != nil {
		return err
	}
	scope, err := loadWorkshopScope(ctx, tx, projectID)
	if err != nil {
		return err
	}
	if scope.Key != w.BaseKey {
		return NonRetryableTaskError(fmt.Errorf("%w：本轮资料已过期，请重新发起讨论", ErrWorkshopConflict))
	}
	w.addRound(scope, "discussion", reply)
	w.Draft.Prompt = ""
	w.Draft.Selected = []string{}
	if err = w.persist(ctx, tx, projectID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
