package services

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/gateway"
	"github.com/novelbuilder/backend/internal/models"
)

const longTermReviewInterval = 20
const longTermReviewEvidenceMaxRunes = 96_000
const narrativeReviewDimensionPassFloor = 6.0

var ErrInvalidNarrativeReviewRequest = errors.New("invalid narrative review request")
var ErrNarrativeReviewEvidenceChanged = errors.New("narrative review evidence changed during review")
var ErrNarrativeReviewProjectMismatch = errors.New("narrative review chapter does not belong to project")
var ErrNarrativeReviewPrerequisiteIncomplete = errors.New("narrative review prerequisite is incomplete")
var ErrVolumeAICleanupRequired = errors.New("previous volume AI cleanup is required")

var narrativeReviewDimensionKeys = [...]string{
	"causal_continuity",
	"character_arcs",
	"foreshadowing",
	"timeline_state",
	"pacing_repetition",
	"volume_structure",
	"originality",
	"style_naturalness",
}

type narrativeReviewLLMResult struct {
	OverallScore   *float64                           `json:"overall_score"`
	Dimensions     map[string]float64                 `json:"dimensions"`
	Issues         []models.NarrativeReviewIssue      `json:"issues"`
	ResolvedIssues []models.NarrativeReviewResolution `json:"resolved_issues"`
	CarryForward   []string                           `json:"carry_forward"`
	Summary        string                             `json:"summary"`
}

func longTermReviewRequestsForChapter(
	chapterNum, volumeEnd, finalChapter int,
	volumeID string,
) []models.RunNarrativeReviewRequest {
	requests := make([]models.RunNarrativeReviewRequest, 0, 2)
	if volumeID != "" && chapterNum == volumeEnd {
		requests = append(requests, models.RunNarrativeReviewRequest{
			Scope: "volume", VolumeID: volumeID, ChapterEnd: chapterNum, Trigger: "volume_end",
		})
	}
	if chapterNum%longTermReviewInterval == 0 || (finalChapter > 0 && chapterNum == finalChapter) {
		trigger := "rolling_checkpoint"
		if finalChapter > 0 && chapterNum == finalChapter {
			trigger = "book_end"
		}
		requests = append(requests, models.RunNarrativeReviewRequest{
			Scope: "global", ChapterEnd: chapterNum, Trigger: trigger,
		})
	}
	return requests
}

// RunLongTermReviewsAfterChapter runs only at bounded narrative checkpoints.
// Chapter-level quality remains the short-term gate; these reports inspect
// cumulative arcs and feed forward actionable findings to later prompts.
func (s *QualityService) RunLongTermReviewsAfterChapter(
	ctx context.Context,
	chapterID string,
) ([]*models.NarrativeReviewReport, error) {
	projectID, requests, err := s.longTermReviewCheckpointForChapter(ctx, chapterID)
	if err != nil {
		return nil, err
	}
	return s.runLongTermReviewRequests(ctx, projectID, requests)
}

func (s *QualityService) RunLongTermReviewsAfterProjectChapter(
	ctx context.Context,
	projectID, chapterID string,
) ([]*models.NarrativeReviewReport, error) {
	actualProjectID, requests, err := s.longTermReviewCheckpointForChapter(ctx, chapterID)
	if err != nil {
		return nil, err
	}
	if actualProjectID != projectID {
		return nil, fmt.Errorf("%w: chapter project %q, task project %q",
			ErrNarrativeReviewProjectMismatch, actualProjectID, projectID)
	}
	return s.runLongTermReviewRequests(ctx, projectID, requests)
}

func (s *QualityService) runLongTermReviewRequests(
	ctx context.Context,
	projectID string,
	requests []models.RunNarrativeReviewRequest,
) ([]*models.NarrativeReviewReport, error) {
	reports := make([]*models.NarrativeReviewReport, 0, len(requests))
	for _, request := range requests {
		report, err := s.RunLongTermReview(ctx, projectID, request)
		if err != nil {
			return reports, err
		}
		reports = append(reports, report)
	}
	return reports, nil
}

// EnsureLongTermReviewBeforeChapter closes any due checkpoint on the previous
// chapter before a direct generation task starts. Batch generation performs the
// same check before advancing its durable checkpoint.
func (s *QualityService) EnsureLongTermReviewBeforeChapter(
	ctx context.Context,
	projectID string,
	chapterNum int,
) error {
	if chapterNum <= 1 {
		return nil
	}
	var pendingVolumeID string
	var pendingVolumeEnd int
	err := s.db.QueryRow(ctx,
		`SELECT volume.id,volume.chapter_end
		 FROM volumes volume
		 WHERE volume.project_id=$1 AND volume.chapter_end>0 AND volume.chapter_end<$2
		   AND COALESCE(volume.ai_cleanup_status,'pending')<>'done'
		   AND volume.chapter_end>=volume.chapter_start
		   AND (SELECT COUNT(*) FROM chapters chapter
		        WHERE chapter.project_id=volume.project_id
		          AND chapter.chapter_num BETWEEN volume.chapter_start AND volume.chapter_end)
		       = volume.chapter_end-volume.chapter_start+1
		   AND (SELECT COUNT(*) FROM chapters chapter
		        WHERE chapter.project_id=volume.project_id
		          AND chapter.chapter_num BETWEEN volume.chapter_start AND volume.chapter_end
		          AND chapter.status='approved' AND chapter.post_process_status='completed')
		       = volume.chapter_end-volume.chapter_start+1
		 ORDER BY volume.chapter_end,volume.volume_num,volume.id LIMIT 1`,
		projectID, chapterNum,
	).Scan(&pendingVolumeID, &pendingVolumeEnd)
	if err == nil {
		return fmt.Errorf("%w: volume %s ending at chapter %d", ErrVolumeAICleanupRequired, pendingVolumeID, pendingVolumeEnd)
	}
	if !errors.Is(err, database.ErrNoRows) {
		return fmt.Errorf("inspect previous volume cleanup gate: %w", err)
	}
	if err := s.runMissingLongTermReviewsThroughChapter(ctx, projectID, chapterNum-1); err != nil {
		return fmt.Errorf("complete due long-term reviews: %w", err)
	}
	latestReports, err := s.latestNarrativeReviewCheckpointsBefore(ctx, projectID, chapterNum-1)
	if err != nil {
		return fmt.Errorf("load long-term review gates: %w", err)
	}
	if err := RequireNarrativeReviewsPassed(latestReports); err != nil {
		return fmt.Errorf("previous long-term review gate: %w", err)
	}
	return nil
}

// LongTermRewriteBoundaryBefore returns the earliest latest-scope checkpoint
// that is a hard generation stop before chapterNum. Failed reports containing
// only forward-fixable findings are valid carry-forward memory and therefore
// are not rewrite boundaries.
func (s *QualityService) LongTermRewriteBoundaryBefore(
	ctx context.Context,
	projectID string,
	chapterNum int,
) (int, error) {
	if chapterNum <= 1 {
		return 0, nil
	}
	reports, err := s.latestNarrativeReviewCheckpointsBefore(ctx, projectID, chapterNum-1)
	if err != nil {
		return 0, fmt.Errorf("load prior long-term rewrite boundaries: %w", err)
	}
	boundary := 0
	for _, report := range reports {
		if err := RequireNarrativeReviewsPassed([]*models.NarrativeReviewReport{report}); err == nil {
			continue
		} else if !errors.Is(err, ErrNarrativeReviewFailed) {
			return 0, err
		}
		if boundary == 0 || report.ChapterEnd < boundary {
			boundary = report.ChapterEnd
		}
	}
	return boundary, nil
}

func (s *QualityService) runMissingLongTermReviewsThroughChapter(
	ctx context.Context,
	projectID string,
	chapterEnd int,
) error {
	requests, err := s.LongTermReviewCheckpointPlan(ctx, projectID, chapterEnd)
	if err != nil {
		return err
	}
	rows, err := s.db.Query(ctx,
		`SELECT scope_key, chapter_end FROM narrative_reviews
		 WHERE project_id=$1 AND chapter_end<=$2
			   AND `+narrativeReviewEvidenceCurrentSQL("narrative_reviews")+``,
		projectID, chapterEnd,
	)
	if err != nil {
		return fmt.Errorf("load completed long-term checkpoints: %w", err)
	}
	existing := make(map[string]struct{})
	for rows.Next() {
		var scopeKey string
		var end int
		if err := rows.Scan(&scopeKey, &end); err != nil {
			rows.Close()
			return fmt.Errorf("scan completed long-term checkpoint: %w", err)
		}
		existing[fmt.Sprintf("%s:%d", scopeKey, end)] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate completed long-term checkpoints: %w", err)
	}
	rows.Close()

	for _, request := range requests {
		// The full-recheck boundary is an explicit whole-book diagnostic, not a
		// normal generation checkpoint. Running it here would turn every chapter
		// into a cumulative long review.
		if request.Trigger == "full_recheck_boundary" {
			continue
		}
		scopeKey := "global"
		if request.Scope == "volume" {
			scopeKey = "volume:" + request.VolumeID
		}
		key := fmt.Sprintf("%s:%d", scopeKey, request.ChapterEnd)
		if _, ok := existing[key]; ok {
			continue
		}
		if _, err := s.RunLongTermReview(ctx, projectID, request); err != nil {
			return fmt.Errorf("run missing %s checkpoint ending at chapter %d: %w",
				request.Scope, request.ChapterEnd, err)
		}
		existing[key] = struct{}{}
	}
	return nil
}

// latestNarrativeReviewCheckpointsBefore returns one current report per durable
// scope. This keeps a hard failure active on every later chapter until the
// affected evidence is invalidated or that scope is reviewed again.
func (s *QualityService) latestNarrativeReviewCheckpointsBefore(
	ctx context.Context,
	projectID string,
	chapterEnd int,
) ([]*models.NarrativeReviewReport, error) {
	rows, err := s.db.Query(ctx,
		`SELECT id, project_id, scope, scope_key, volume_id, chapter_start, chapter_end, trigger,
		        overall_score, passed, dimensions, issues, resolved_issues, resolved_tracking_ids,
		        carry_forward, summary, evidence_digest,
		        evidence_revision, created_at, updated_at
		 FROM (
		   SELECT review.*,
		          ROW_NUMBER() OVER (
		            PARTITION BY scope_key ORDER BY chapter_end DESC, updated_at DESC, id DESC
		          ) AS review_rank
	   FROM narrative_reviews review
	   WHERE project_id=$1 AND chapter_end<=$2
		     AND `+narrativeReviewEvidenceCurrentSQL("review")+`
		 ) latest
		 WHERE review_rank=1
		 ORDER BY chapter_end DESC, scope_key`,
		projectID, chapterEnd,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	reports := make([]*models.NarrativeReviewReport, 0, 12)
	for rows.Next() {
		report, err := scanNarrativeReview(rows)
		if err != nil {
			return nil, err
		}
		reports = append(reports, report)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return reports, nil
}

// LongTermReviewCheckpointForChapter lets interactive approval queue only real
// checkpoints instead of creating one background task for every chapter.
func (s *QualityService) LongTermReviewCheckpointForChapter(
	ctx context.Context,
	chapterID string,
) (projectID string, needed bool, err error) {
	projectID, requests, err := s.longTermReviewCheckpointForChapter(ctx, chapterID)
	return projectID, len(requests) > 0, err
}

func (s *QualityService) longTermReviewCheckpointForChapter(
	ctx context.Context,
	chapterID string,
) (string, []models.RunNarrativeReviewRequest, error) {
	var projectID, volumeID, status, postProcessStatus string
	var chapterNum, volumeEnd, finalChapter int
	if err := s.db.QueryRow(ctx,
		`SELECT chapter.project_id,
		        COALESCE(CAST(chapter.volume_id AS TEXT),
		          (SELECT CAST(v.id AS TEXT) FROM volumes v
		           WHERE v.project_id=chapter.project_id
		             AND chapter.chapter_num BETWEEN v.chapter_start AND v.chapter_end
		           ORDER BY v.volume_num, v.id LIMIT 1), ''),
		        chapter.chapter_num, chapter.status, chapter.post_process_status,
		        COALESCE(
		          (SELECT v.chapter_end FROM volumes v
		           WHERE v.id=chapter.volume_id AND v.project_id=chapter.project_id LIMIT 1),
		          (SELECT v.chapter_end FROM volumes v
		           WHERE v.project_id=chapter.project_id
		             AND chapter.chapter_num BETWEEN v.chapter_start AND v.chapter_end
		           ORDER BY v.volume_num, v.id LIMIT 1),
		          chapter.chapter_num),
		        CASE WHEN EXISTS (SELECT 1 FROM book_blueprints WHERE project_id=chapter.project_id AND plan_mode='serial') THEN 0
		        ELSE COALESCE((SELECT MAX(v.chapter_end) FROM volumes v WHERE v.project_id=chapter.project_id), 0) END
		 FROM chapters chapter
		 WHERE chapter.id=$1`, chapterID).Scan(
		&projectID, &volumeID, &chapterNum, &status, &postProcessStatus, &volumeEnd, &finalChapter,
	); err != nil {
		return "", nil, fmt.Errorf("resolve long-term review checkpoint: %w", err)
	}
	if status != "approved" || postProcessStatus != "completed" {
		return projectID, nil, nil
	}

	requests := longTermReviewRequestsForChapter(
		chapterNum, volumeEnd, finalChapter, volumeID,
	)
	return projectID, requests, nil
}

func (s *QualityService) RunLongTermReview(
	ctx context.Context,
	projectID string,
	request models.RunNarrativeReviewRequest,
) (report *models.NarrativeReviewReport, err error) {
	return s.runLongTermReview(ctx, projectID, request, false)
}

func (s *QualityService) runLongTermReview(
	ctx context.Context,
	projectID string,
	request models.RunNarrativeReviewRequest,
	finalAfterVolumeCleanup bool,
) (report *models.NarrativeReviewReport, err error) {
	ctx, _, err = EnsureProjectGenerationSettings(ctx, s.db, projectID)
	if err != nil {
		return nil, err
	}
	scope, scopeKey, volumeID, chapterStart, chapterEnd, trigger, err :=
		s.resolveNarrativeReviewScope(ctx, projectID, request)
	if err != nil {
		return nil, err
	}
	if err := checkOperationTaskLease(ctx, s.db, projectID); err != nil {
		return nil, err
	}
	volumeValue := ""
	if volumeID != nil {
		volumeValue = *volumeID
	}
	timer := s.timings.Start(ctx, OperationTimingStart{
		ProjectID: projectID, VolumeID: volumeValue, ChapterNum: chapterEnd,
		ChapterStart: chapterStart, ChapterEnd: chapterEnd, Operation: OperationLongReview,
		Metadata: map[string]interface{}{"scope": scope, "trigger": trigger},
	})
	defer func() {
		message := ""
		if err != nil {
			message = err.Error()
		}
		timer.Finish(ctx, OperationTimingFinish{
			Status: OperationTimingStatus(err), VolumeID: volumeValue, ErrorMessage: message,
		})
	}()
	evidenceRevision, derivedRevision, err := s.narrativeReviewRevisions(ctx, projectID)
	if err != nil {
		return nil, err
	}
	baseEvidence, err := s.buildLongTermReviewEvidence(ctx, projectID, volumeID, chapterStart, chapterEnd)
	if err != nil {
		return nil, err
	}
	projectLanguage, err := s.loadQualityProjectLanguage(ctx, projectID)
	if err != nil {
		return nil, err
	}
	shortTermFailures, _, err := s.loadLongTermShortReviewGate(
		ctx, projectID, chapterStart, chapterEnd,
	)
	if err != nil {
		return nil, err
	}
	existing, err := s.getNarrativeReviewCheckpoint(ctx, projectID, scopeKey, chapterEnd)
	if err != nil {
		return nil, err
	}
	sourceResolvedTrackingIDs, err := s.loadPriorNarrativeResolvedTrackingIDs(
		ctx, projectID, scopeKey, chapterEnd, nil,
	)
	if err != nil {
		return nil, err
	}
	sourcePriorIssues, err := s.loadPriorNarrativeIssues(
		ctx, projectID, scopeKey, chapterEnd, nil, sourceResolvedTrackingIDs,
	)
	if err != nil {
		return nil, err
	}
	sourceModelPriorIssues := narrativeIssuesRequiringModelReview(
		sourcePriorIssues, shortTermFailures,
	)
	sourceEvidence := composeNarrativeReviewEvidence(baseEvidence, sourceModelPriorIssues)
	digest := sha256.Sum256([]byte(sourceEvidence))
	evidenceDigest := hex.EncodeToString(digest[:])
	if existing != nil && !request.Force && existing.EvidenceRevision == evidenceRevision &&
		existing.EvidenceDigest == evidenceDigest {
		if finalAfterVolumeCleanup && !existing.Passed &&
			narrativeReportPassesAfterVolumeCleanup(existing) {
			existing.Passed = true
			if err := s.saveNarrativeReviewAtRevisions(
				ctx, existing, evidenceRevision, derivedRevision,
			); err != nil {
				return nil, fmt.Errorf("finalize cached volume cleanup review: %w", err)
			}
		}
		return existing, nil
	}

	priorResolvedTrackingIDs := sourceResolvedTrackingIDs
	priorIssues := sourcePriorIssues
	if existing != nil {
		priorResolvedTrackingIDs, err = s.loadPriorNarrativeResolvedTrackingIDs(
			ctx, projectID, scopeKey, chapterEnd, existing,
		)
		if err != nil {
			return nil, err
		}
		priorIssues, err = s.loadPriorNarrativeIssues(
			ctx, projectID, scopeKey, chapterEnd, existing, priorResolvedTrackingIDs,
		)
		if err != nil {
			return nil, err
		}
	}
	modelPriorIssues := narrativeIssuesRequiringModelReview(priorIssues, shortTermFailures)
	evidence := composeNarrativeReviewEvidence(baseEvidence, modelPriorIssues)

	checkpointRule := "这是累计检查点；仅评价已经完成的内容，不得把未来计划误判为当前缺陷。"
	if scope == "volume" && trigger == "volume_end" {
		checkpointRule = "这是已经确定的卷末检查点，本卷到此结束，后续章节不再属于本卷；未兑现的本卷承诺必须如实记录，不得假设延长本卷。"
	}
	systemPrompt := qualityReviewPreamble(projectLanguage) + fmt.Sprintf(`你是长篇连载小说的长期审查主编。单章的句法、文风和局部逻辑已经由短期审稿链检查；本次只审查第%d章至第%d章在卷内或全书层面的累计质量。

审查范围：%s；触发方式：%s。%s

必须检查：
1. 因果链与时间线是否跨章连续，人物知情边界、位置、能力、资源是否一致；
2. 主角、反派和重要配角的动机、关系、能力与情绪弧是否有渐进变化，是否突变、停滞或遗忘；
3. 伏笔是否按计划埋设、升级和回收；尚未到计划回收章的伏笔不是问题，已逾期或与现状矛盾才是问题；
4. 主线、支线和卷目标是否持续推进，是否有连续重复桥段、空转、节奏塌陷或高潮提前透支；
5. 当前卷边界是否清楚，卷末是否完成本卷承诺并为下卷保留合理接口；
6. 已有长期报告中的遗留问题是否得到修复，是否出现新的全局矛盾；
7. 参考作品只能作为风格与结构参照，不能复制其专名、句子或独特事件组合。
8. 多章之间是否反复使用同构开头、转折、情绪表达和总结式结尾，角色声线是否趋同，人工风格要求是否持续稳定。
9. 连续章节的情绪曲线是否长期平坦，角色是否总在冷静交代事件；关键刺激是否引起可追踪的心理阻力、误判、态度位移、注意偏移或不合算的选择，或让拒绝改变造成的关系压力与选择代价显现，而非只靠形容词、情绪标签或加长内心独白。选择性注意、避开的念头、错误反应和后续选择也属于心理证据。检查相邻章节是否把上一章已经形成的情绪后果无故复位；不得要求每章都完成态度转折。不要只比较情绪强度数值，还要核对触发、方向和后续选择是否连续。
10. 是否跨章重复出现碎短段、问答式对白、说话者不清、解释过满、成对否定、“不是X，更像Y”式先否定后比拟、双重或高密度比喻和“这意味着/这说明/这很关键/终于意识到”式结论尾句；是否总在可感知异常之后继续穷举它没有什么、不是什么；是否把人物体验反复写成情绪百分比诊断，或连续多章用“随后/接着/之后”概述时间，把关键选择写成流水账；伏笔应留有可验证痕迹，但在计划揭示前保留合理信息差。
11. 是否在没有场景分隔时于同一段落跨人物感知中心跳切，或出现语法残缺、词语搭配断裂却在短审中长期漏过的问题；必须引用具体章节和连续原句，不能只凭同章出现多个人名判断视角错误。

校准规则：
- 每个问题必须引用证据包中的具体章节、摘要、状态或计划，禁止凭空推断。
- critical 仅用于已经发生的硬矛盾、逾期高优先级伏笔、不可解释的角色/资源状态冲突或会破坏后续主线的问题。
- 同一人物在不同年份“开始调查、见过物品、采取行动、失踪”可以构成连续经历；只有证据明确声称两个互斥日期对应同一个事件时，才能判定时间线矛盾，更不能仅凭年份不同标为 critical。
- 分卷证据中标有【当前审查卷】的卷才是本次范围。必须按其卷号、标题和章区间核对总纲；不得把当前卷误称为前一卷，也不得把后卷计划已在当前卷正常兑现误判为跨卷错位。
- 若总纲确实把后卷核心事件写进前卷承诺，或同一高潮被多个卷重复承诺，应判定为蓝图结构冲突并引用两个卷的原文；不能只凭题材相似或伏笔提前出现下结论。
	- 可在后续章节自然补救的问题标记 can_fix_forward=true，并给出不违背既定大纲的具体修复方向。
	- 要求修改、重写、插入或扩展第%d章及以前内容的问题，can_fix_forward 必须为 false；carry_forward 只能包含第%d章之后可执行的约束。
	- 只因故事尚未写到计划节点，不得判错；不得要求每卷平均章数、平均节奏或平均事件密度。
		- 长期问题账本中的每个 tracking_id 必须闭环：仍存在时原样返回该 tracking_id；已有明确新证据证明修复时放入 resolved_issues。关闭证据必须写明旧检查点之后的第N章，并摘录证据包中至少4个连续原文字；章节计划只能用于核对承诺，不能证明问题已经修复。不得为新问题编造 tracking_id，也不得同时保留和解决同一问题。

	只返回严格JSON对象：
{
  "overall_score": 0到10,
  "dimensions": {
    "causal_continuity": 0到10,
    "character_arcs": 0到10,
    "foreshadowing": 0到10,
    "timeline_state": 0到10,
    "pacing_repetition": 0到10,
    "volume_structure": 0到10,
    "originality": 0到10,
    "style_naturalness": 0到10
  },
	  "issues": [{
	    "tracking_id": "只填账本中已有ID；新问题必须为空字符串",
	    "type": "continuity|character_arc|foreshadowing|timeline|resource|pacing|repetition|volume_structure|originality|style_ai|short_term_gate",
    "severity": "critical|warning|info",
    "chapter_start": 1,
    "chapter_end": 1,
    "evidence": "具体证据",
    "message": "问题",
    "suggestion": "修复方案",
	    "can_fix_forward": true
	  }],
	  "resolved_issues": [{
	    "tracking_id": "账本中已有ID",
		    "evidence": "第N章 + 证明问题已经消失或兑现的当前章节或状态原文；不能使用未来计划"
	  }],
	  "carry_forward": ["下一阶段写作必须记住的、可向前执行的约束"],
  "summary": "本检查点的长期质量结论"
}`, chapterStart, chapterEnd, scope, trigger, checkpointRule, chapterEnd, chapterEnd)

	// The evidence packet already carries durable memory. A one-shot call avoids
	// leaking failed parser responses or another checkpoint's context into this review.
	response, err := s.ai.Chat(gateway.WithoutSession(ctx), gateway.ChatRequest{
		ProjectID: projectID,
		AgentType: "auditor",
		Task:      "long_term_review",
		TaskType:  "long_term_review",
		// Long-term reports carry issue lifecycle, evidence, resolutions and
		// forward constraints. Keep enough room for reasoning plus the full
		// structured report so a truncated report can never close a checkpoint.
		MaxTokens: 16_384,
		Messages: []gateway.ChatMessage{
			{Role: "system", Content: systemPrompt},
			{Role: "user", Content: evidence},
		},
		Temperature: 0.2,
	})
	if err != nil {
		return nil, fmt.Errorf("run %s long-term review: %w", scope, err)
	}
	result, err := parseNarrativeReviewResult(response.Content, chapterStart, chapterEnd)
	if err != nil {
		return nil, fmt.Errorf("parse %s long-term review: %w", scope, err)
	}
	if scope == "volume" && trigger == "volume_end" {
		normalizeVolumeEndNarrativeResult(result)
	}
	if err := reconcileNarrativeIssueLifecycle(
		result, modelPriorIssues, chapterStart, chapterEnd, baseEvidence,
	); err != nil {
		return nil, fmt.Errorf("reconcile %s long-term issue lifecycle: %w", scope, err)
	}
	reconcileShortTermGateInNarrativeResult(result, priorIssues, shortTermFailures, chapterEnd)
	resolvedTrackingIDs := mergeNarrativeResolvedTrackingIDs(
		priorResolvedTrackingIDs, result.ResolvedIssues,
	)
	resolvedTrackingIDs = excludeOpenNarrativeTrackingIDs(resolvedTrackingIDs, result.Issues)
	currentBaseEvidence, err := s.buildLongTermReviewEvidence(ctx, projectID, volumeID, chapterStart, chapterEnd)
	if err != nil {
		return nil, err
	}
	currentResolvedTrackingIDs, err := s.loadPriorNarrativeResolvedTrackingIDs(
		ctx, projectID, scopeKey, chapterEnd, nil,
	)
	if err != nil {
		return nil, err
	}
	currentPriorIssues, err := s.loadPriorNarrativeIssues(
		ctx, projectID, scopeKey, chapterEnd, nil, currentResolvedTrackingIDs,
	)
	if err != nil {
		return nil, err
	}
	currentShortTermFailures, _, err := s.loadLongTermShortReviewGate(
		ctx, projectID, chapterStart, chapterEnd,
	)
	if err != nil {
		return nil, err
	}
	currentModelPriorIssues := narrativeIssuesRequiringModelReview(
		currentPriorIssues, currentShortTermFailures,
	)
	currentEvidence := composeNarrativeReviewEvidence(currentBaseEvidence, currentModelPriorIssues)
	currentDigest := sha256.Sum256([]byte(currentEvidence))
	if hex.EncodeToString(currentDigest[:]) != evidenceDigest {
		return nil, fmt.Errorf("%w: project %s chapters %d-%d",
			ErrNarrativeReviewEvidenceChanged, projectID, chapterStart, chapterEnd)
	}

	report = &models.NarrativeReviewReport{
		ID:                  uuid.New().String(),
		ProjectID:           projectID,
		Scope:               scope,
		ScopeKey:            scopeKey,
		VolumeID:            volumeID,
		ChapterStart:        chapterStart,
		ChapterEnd:          chapterEnd,
		Trigger:             trigger,
		OverallScore:        *result.OverallScore,
		Dimensions:          result.Dimensions,
		Issues:              result.Issues,
		ResolvedIssues:      result.ResolvedIssues,
		ResolvedTrackingIDs: resolvedTrackingIDs,
		CarryForward:        result.CarryForward,
		Summary:             result.Summary,
		EvidenceDigest:      evidenceDigest,
		EvidenceRevision:    evidenceRevision,
	}
	report.Passed = report.OverallScore >= 7 &&
		narrativeDimensionsPass(report.Dimensions) &&
		!hasCriticalNarrativeIssue(report.Issues)
	if finalAfterVolumeCleanup && narrativeReportPassesAfterVolumeCleanup(report) {
		report.Passed = true
	}
	if err := s.saveNarrativeReviewAtRevisions(
		ctx, report, evidenceRevision, derivedRevision,
	); err != nil {
		return nil, err
	}
	return report, nil
}

func (s *QualityService) narrativeReviewRevision(ctx context.Context, projectID string) (int64, error) {
	revision, _, err := s.narrativeReviewRevisions(ctx, projectID)
	return revision, err
}

func (s *QualityService) narrativeReviewRevisions(
	ctx context.Context,
	projectID string,
) (narrative, derived int64, err error) {
	if err := s.db.QueryRow(ctx,
		`SELECT narrative_review_revision, derived_review_revision
		 FROM projects WHERE id=$1`, projectID,
	).Scan(&narrative, &derived); err != nil {
		return 0, 0, fmt.Errorf("load narrative review revisions: %w", err)
	}
	return narrative, derived, nil
}

func (s *QualityService) ValidateLongTermReviewRequest(
	ctx context.Context,
	projectID string,
	request models.RunNarrativeReviewRequest,
) error {
	_, err := s.PrepareLongTermReviewRequest(ctx, projectID, request)
	return err
}

// PrepareLongTermReviewRequest pins an asynchronous review to the approved
// chapter boundary visible when it was queued. Retries must not silently absorb
// chapters written after the user's request.
func (s *QualityService) PrepareLongTermReviewRequest(
	ctx context.Context,
	projectID string,
	request models.RunNarrativeReviewRequest,
) (models.RunNarrativeReviewRequest, error) {
	scope, _, volumeID, _, chapterEnd, trigger, err :=
		s.resolveNarrativeReviewScope(ctx, projectID, request)
	if err != nil {
		return models.RunNarrativeReviewRequest{}, err
	}
	request.Scope = scope
	request.ChapterEnd = chapterEnd
	request.Trigger = trigger
	request.VolumeID = ""
	if volumeID != nil {
		request.VolumeID = *volumeID
	}
	return request, nil
}

func (s *QualityService) resolveNarrativeReviewScope(
	ctx context.Context,
	projectID string,
	request models.RunNarrativeReviewRequest,
) (scope, scopeKey string, volumeID *string, chapterStart, chapterEnd int, trigger string, err error) {
	scope = strings.ToLower(strings.TrimSpace(request.Scope))
	if scope == "" {
		scope = "global"
	}
	trigger = strings.TrimSpace(request.Trigger)
	if trigger == "" {
		trigger = "manual"
	}
	if scope != "global" && scope != "volume" {
		err = fmt.Errorf("%w: scope must be global or volume", ErrInvalidNarrativeReviewRequest)
		return
	}
	var maxApproved int
	if err = s.db.QueryRow(ctx,
		`SELECT COALESCE(MAX(chapter_num), 0) FROM chapters
		 WHERE project_id=$1 AND status='approved' AND post_process_status='completed'`,
		projectID).Scan(&maxApproved); err != nil {
		err = fmt.Errorf("resolve narrative review end: %w", err)
		return
	}
	if maxApproved <= 0 {
		err = fmt.Errorf("%w: at least one approved chapter is required", ErrInvalidNarrativeReviewRequest)
		return
	}
	chapterEnd = request.ChapterEnd
	if chapterEnd <= 0 {
		chapterEnd = maxApproved
	}
	if chapterEnd > maxApproved {
		err = fmt.Errorf("%w: end %d exceeds latest approved chapter %d", ErrInvalidNarrativeReviewRequest, chapterEnd, maxApproved)
		return
	}

	chapterStart = 1
	scopeKey = "global"
	if scope == "volume" {
		var id string
		var plannedEnd int
		if strings.TrimSpace(request.VolumeID) != "" {
			id = strings.TrimSpace(request.VolumeID)
			err = s.db.QueryRow(ctx,
				`SELECT chapter_start, chapter_end FROM volumes WHERE id=$1 AND project_id=$2`,
				id, projectID).Scan(&chapterStart, &plannedEnd)
		} else {
			err = s.db.QueryRow(ctx,
				`SELECT id, chapter_start, chapter_end FROM volumes
				 WHERE project_id=$1 AND chapter_start<=$2 AND chapter_end>=$2
				 ORDER BY volume_num LIMIT 1`, projectID, chapterEnd).Scan(&id, &chapterStart, &plannedEnd)
		}
		if err != nil {
			if errors.Is(err, database.ErrNoRows) {
				err = fmt.Errorf("%w: volume was not found for this project and chapter", ErrInvalidNarrativeReviewRequest)
			} else {
				err = fmt.Errorf("resolve narrative review volume: %w", err)
			}
			return
		}
		if request.ChapterEnd <= 0 {
			chapterEnd = min(plannedEnd, maxApproved)
		}
		if chapterEnd < chapterStart || chapterEnd > plannedEnd {
			err = fmt.Errorf("%w: end %d is outside volume range %d-%d", ErrInvalidNarrativeReviewRequest, chapterEnd, chapterStart, plannedEnd)
			return
		}
		volumeID = &id
		scopeKey = "volume:" + id
	}
	expected := chapterEnd - chapterStart + 1
	var chapterCount, exportableCount, firstChapter, lastChapter int
	if err = s.db.QueryRow(ctx,
		`SELECT COUNT(*),
		        COALESCE(SUM(CASE WHEN status='approved' AND post_process_status='completed' THEN 1 ELSE 0 END),0),
		        COALESCE(MIN(chapter_num),0), COALESCE(MAX(chapter_num),0)
		 FROM chapters
		 WHERE project_id=$1 AND chapter_num BETWEEN $2 AND $3`,
		projectID, chapterStart, chapterEnd,
	).Scan(&chapterCount, &exportableCount, &firstChapter, &lastChapter); err != nil {
		err = fmt.Errorf("validate narrative review chapter coverage: %w", err)
		return
	}
	if expected <= 0 || chapterCount != expected || exportableCount != expected ||
		firstChapter != chapterStart || lastChapter != chapterEnd {
		err = fmt.Errorf(
			"%w: review range %d-%d must contain a contiguous set of approved, settled chapters (found %d chapters, %d exportable)",
			ErrInvalidNarrativeReviewRequest, chapterStart, chapterEnd, chapterCount, exportableCount,
		)
		return
	}
	return
}

func (s *QualityService) buildLongTermReviewEvidence(
	ctx context.Context,
	projectID string,
	volumeID *string,
	chapterStart, chapterEnd int,
) (string, error) {
	var evidence strings.Builder
	usedRunes := 0
	appendSection := func(title, value string, limit int) {
		appendNarrativeEvidenceSection(&evidence, &usedRunes, title, value, limit)
	}

	contractSections, err := s.loadNarrativeReviewContractEvidence(ctx, projectID)
	if err != nil {
		return "", err
	}
	for _, section := range contractSections {
		appendSection(section.title, section.value, section.limit)
	}
	if volumeID != nil {
		appendSection("本次范围", fmt.Sprintf("卷ID：%s；第%d-%d章", *volumeID, chapterStart, chapterEnd), 500)
	} else {
		appendSection("本次范围", fmt.Sprintf("全书累计第%d-%d章", chapterStart, chapterEnd), 500)
	}

	var master, relations, timeline json.RawMessage
	blueprintErr := s.db.QueryRow(ctx,
		`SELECT master_outline, relation_graph, global_timeline FROM book_blueprints
		 WHERE project_id=$1 ORDER BY updated_at DESC, id DESC LIMIT 1`, projectID).Scan(
		rawJSONScanner{dst: &master}, rawJSONScanner{dst: &relations}, rawJSONScanner{dst: &timeline},
	)
	if blueprintErr == nil {
		appendSection("全书蓝图与时间线", fmt.Sprintf(
			"主线：%s\n关系：%s\n时间线：%s", master, relations, timeline), 6_000)
	} else if !errors.Is(blueprintErr, database.ErrNoRows) {
		return "", fmt.Errorf("load long-term review blueprint: %w", blueprintErr)
	}

	volumeRows, err := s.db.Query(ctx,
		`SELECT v.id, v.volume_num, v.title, v.chapter_start, v.chapter_end,
		        CASE WHEN COALESCE(a.last_chapter_num,0)<=$2 THEN COALESCE(a.summary,'') ELSE '' END,
		        CASE WHEN COALESCE(a.last_chapter_num,0)<=$2 THEN COALESCE(a.key_events,'') ELSE '' END,
		        CASE WHEN COALESCE(a.last_chapter_num,0)<=$2 THEN COALESCE(a.unresolved_threads,'') ELSE '' END,
		        CASE WHEN COALESCE(a.last_chapter_num,0)<=$2 THEN COALESCE(a.last_chapter_num,0) ELSE $2 END
		 FROM volumes v
		 LEFT JOIN volume_arc_summaries a ON a.project_id=v.project_id AND a.volume_id=v.id
		 WHERE v.project_id=$1 AND v.chapter_start<=$2
		 ORDER BY v.volume_num DESC, v.id LIMIT 10`, projectID, chapterEnd)
	if err != nil {
		return "", fmt.Errorf("load long-term volume memory: %w", err)
	}
	var volumeMemory strings.Builder
	for volumeRows.Next() {
		var id, volumeTitle, summary, events, unresolved string
		var number, start, end, last int
		if scanErr := volumeRows.Scan(&id, &number, &volumeTitle, &start, &end, &summary, &events, &unresolved, &last); scanErr != nil {
			volumeRows.Close()
			return "", fmt.Errorf("scan long-term volume memory: %w", scanErr)
		}
		currentMarker := ""
		if volumeID != nil && id == *volumeID {
			currentMarker = "【当前审查卷】"
		}
		volumeMemory.WriteString(fmt.Sprintf("%s第%d卷《%s》（%d-%d，记忆至%d）\n",
			currentMarker, number, volumeTitle, start, end, last))
		volumeMemory.WriteString("脉络：" + truncatePromptRunes(summary, 3_000) + "\n")
		if events != "" {
			volumeMemory.WriteString("关键事件：" + truncatePromptRunes(events, 1_500) + "\n")
		}
		if unresolved != "" {
			volumeMemory.WriteString("未决线索：" + truncatePromptRunes(unresolved, 1_500) + "\n")
		}
	}
	if err := volumeRows.Err(); err != nil {
		volumeRows.Close()
		return "", fmt.Errorf("iterate long-term volume memory: %w", err)
	}
	volumeRows.Close()
	appendSection("分卷长期记忆", volumeMemory.String(), 8_000)

	summaries, err := s.loadNarrativeReviewSummaries(ctx, projectID, chapterStart, chapterEnd)
	if err != nil {
		return "", err
	}
	appendSection("检查范围章节摘要", strings.Join(summaries, "\n"), 8_000)

	plans, err := s.loadNarrativeReviewPlans(ctx, projectID, chapterStart, chapterEnd)
	if err != nil {
		return "", err
	}
	appendSection("章节计划核对", strings.Join(plans, "\n"), 7_000)

	chapterEvidence, err := s.loadNarrativeReviewChapterEvidence(ctx, projectID, chapterStart, chapterEnd)
	if err != nil {
		return "", err
	}
	appendSection("首段、中段抽样与最新章节局部证据", chapterEvidence, 12_000)

	qualityRisks, err := s.loadNarrativeReviewQualityRisks(ctx, projectID, chapterStart, chapterEnd)
	if err != nil {
		return "", err
	}
	appendSection("短期审查遗留", qualityRisks, 4_000)
	_, shortGateEvidence, err := s.loadLongTermShortReviewGate(
		ctx, projectID, chapterStart, chapterEnd,
	)
	if err != nil {
		return "", err
	}
	appendSection("短期审查确定性门禁", shortGateEvidence, 4_000)

	auditRisks, err := s.loadNarrativeReviewAuditRisks(ctx, projectID, chapterStart, chapterEnd)
	if err != nil {
		return "", err
	}
	appendSection("33维侧车审查遗留", auditRisks, 4_000)

	storyStateSections, err := s.loadNarrativeReviewStoryStateEvidence(
		ctx, projectID, chapterStart, chapterEnd,
	)
	if err != nil {
		return "", err
	}
	for _, section := range storyStateSections {
		appendSection(section.title, section.value, section.limit)
	}

	previousReviews, err := s.loadPreviousNarrativeReviewEvidence(ctx, projectID, chapterEnd)
	if err != nil {
		return "", err
	}
	appendSection("既有长期审查", previousReviews, 4_500)
	return evidence.String(), nil
}
