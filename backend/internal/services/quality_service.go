package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/gateway"
	"github.com/novelbuilder/backend/internal/models"
	"github.com/novelbuilder/backend/internal/workflow"
	"go.uber.org/zap"
	"math"
	"strconv"
	"strings"
	"time"
)

const minimumShortTermReadingRoleScore = models.MinimumShortTermReadingRoleScore

// ============================================================
// Quality Check Service (4-role review chain)
// ============================================================

type QualityService struct {
	db          *database.DB
	ai          *gateway.AIGateway
	originality *OriginalityService
	timings     *OperationTimingService
	logger      *zap.Logger
}

var ErrQualityReviewEvidenceChanged = errors.New("quality review evidence changed during review")

func NewQualityService(
	db *database.DB,
	ai *gateway.AIGateway,
	originality *OriginalityService,
	logger *zap.Logger,
	timings ...*OperationTimingService,
) *QualityService {
	service := &QualityService{db: db, ai: ai, originality: originality, logger: logger}
	if len(timings) > 0 {
		service.timings = timings[0]
	}
	return service
}

type qualityThresholds struct {
	aiProbability          float64
	originality            float64
	rewardDensityReference float64
	hookStrength           float64
}

// Short reviews return one bounded role contract at a time. Keeping their
// completion budget small avoids relay timeouts without reducing the reasoning
// policy used by creative generation or whole-book review.
const (
	qualityReviewMaxTokens    = 4_096
	qualityRoleReviewAttempts = models.DefaultLLMQualityEscalationFails +
		models.DefaultLLMAdvancedQualityTries
)

const qualityPOVReviewCalibration = `视角校准：单一POV和以空行或 *** 明确分隔的多POV都可以是稳定叙事。当章纲明确要求展示另一角色的行动、且正文使用场景分隔时，不得把这种叙事判为视角泄露。只有同一场景内无分隔跳切、同一段从甲的观察突然切到远处乙的内心/身体感受且没有可见转场，或角色把不可能知道的信息当作行动依据，才是视角问题。必须引用跳切前后的连续原句，不能只凭出现了两个人名下结论。`

func (s *QualityService) loadQualityThresholds(ctx context.Context) (qualityThresholds, error) {
	thresholds := qualityThresholds{
		aiProbability:          0.60,
		originality:            0.7,
		rewardDensityReference: 1.5,
		hookStrength:           0.55,
	}
	keys := []string{"ai_score_threshold", "originality_threshold", "reward_density_reference", "hook_strength_threshold"}
	rows, err := s.db.Query(ctx,
		`SELECT key, value FROM system_settings WHERE key=ANY($1::text[])`, keys)
	if err != nil {
		return thresholds, fmt.Errorf("load quality settings: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return thresholds, fmt.Errorf("scan quality setting: %w", err)
		}
		number, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil {
			return thresholds, fmt.Errorf("parse quality setting %s: %w", key, err)
		}
		switch key {
		case "ai_score_threshold":
			if number < 0 || number > 100 {
				return thresholds, fmt.Errorf("ai_score_threshold is outside 0-100")
			}
			thresholds.aiProbability = number / 100
		case "originality_threshold":
			if number < 0 || number > 1 {
				return thresholds, fmt.Errorf("originality_threshold is outside 0-1")
			}
			thresholds.originality = number
		case "reward_density_reference":
			if number < 0 || number > 10 {
				return thresholds, fmt.Errorf("reward_density_reference is outside 0-10")
			}
			thresholds.rewardDensityReference = number
		case "hook_strength_threshold":
			if number < 0 || number > 1 {
				return thresholds, fmt.Errorf("hook_strength_threshold is outside 0-1")
			}
			thresholds.hookStrength = number
		}
	}
	if err := rows.Err(); err != nil {
		return thresholds, fmt.Errorf("iterate quality settings: %w", err)
	}
	return thresholds, nil
}

func (s *QualityService) RunFullCheck(ctx context.Context, chapterID string) (*models.QualityReport, error) {
	return s.runFullCheck(ctx, chapterID, nil)
}

// runFullCheck evaluates one immutable chapter version and lets callers attach
// generation metadata before the report is persisted for that exact version.
func (s *QualityService) runFullCheck(
	ctx context.Context,
	chapterID string,
	beforeSave func(*models.QualityReport),
) (report *models.QualityReport, err error) {
	thresholds, err := s.loadQualityThresholds(ctx)
	if err != nil {
		return nil, err
	}

	// Get chapter content and the current-version originality state in one query.
	var content, projectID, volumeID, projectLanguage string
	var originalityScore float64
	var chapterVersion, chapterNum int
	var qualityReviewRevision int64
	var derivedReviewRevision int64
	var suspiciousJSON, generationMetadata json.RawMessage
	err = s.db.QueryRow(ctx,
		`SELECT ch.content, ch.project_id, ch.version, ch.chapter_num,
		        COALESCE(ch.volume_id::text, ''), COALESCE(ch.originality_score, 0),
		        COALESCE(oa.suspicious_segments, '[]'), COALESCE(project.language,'zh-CN'),
		        project.quality_review_revision,
		        project.derived_review_revision, COALESCE(ch.gen_params,'{}')
		 FROM chapters ch
		 JOIN projects project ON project.id=ch.project_id
		 LEFT JOIN originality_audits oa
		   ON oa.chapter_id = ch.id AND oa.chapter_version = ch.version
		 WHERE ch.id = $1`, chapterID).Scan(
		&content, &projectID, &chapterVersion, &chapterNum, &volumeID, &originalityScore,
		rawJSONScanner{dst: &suspiciousJSON}, &projectLanguage,
		&qualityReviewRevision, &derivedReviewRevision,
		rawJSONScanner{dst: &generationMetadata})
	if err != nil {
		return nil, err
	}
	generationRequest, err := decodeChapterGenerationRequest(generationMetadata)
	if err != nil {
		return nil, err
	}
	ctx, _, err = EnsureProjectGenerationSettings(ctx, s.db, projectID)
	if err != nil {
		return nil, err
	}
	if err := checkOperationTaskLease(ctx, s.db, projectID); err != nil {
		return nil, err
	}
	timer := s.timings.Start(ctx, OperationTimingStart{
		ProjectID: projectID, ChapterID: chapterID, VolumeID: volumeID,
		ChapterNum: chapterNum, ChapterStart: chapterNum, ChapterEnd: chapterNum,
		Operation: OperationShortReview,
	})
	defer func() {
		message := ""
		if err != nil {
			message = err.Error()
		}
		timer.Finish(ctx, OperationTimingFinish{
			Status: OperationTimingStatus(err), ChapterID: chapterID, VolumeID: volumeID,
			WordCount: len([]rune(content)), ErrorMessage: message,
		})
	}()
	var suspiciousSegments []string
	if len(suspiciousJSON) > 0 {
		if err := json.Unmarshal(suspiciousJSON, &suspiciousSegments); err != nil {
			return nil, fmt.Errorf("parse originality suspicious segments: %w", err)
		}
	}
	if originalityScore <= 0 {
		if s.originality == nil {
			return nil, fmt.Errorf("originality service is not configured")
		}
		originalityResult, err := s.originality.AuditChapter(ctx, chapterID, projectID, content)
		if err != nil {
			return nil, fmt.Errorf("originality audit: %w", err)
		}
		originalityScore = originalityResult.OriginalityScore
		suspiciousSegments = originalityResult.SuspiciousSegments
	}

	report = &models.QualityReport{
		ReviewLayer:           "short_term",
		PolicyVersion:         CurrentShortTermQualityPolicyVersion,
		ChapterVersion:        chapterVersion,
		QualityReviewRevision: qualityReviewRevision,
		ReviewedAt:            time.Now().UTC(),
		WorldConsistency:      true,
		CharConsistency:       true,
		TimeConsistency:       true,
		Pass:                  true,
		OriginalityScore:      originalityScore,
		SuspiciousSegments:    suspiciousSegments,
		Thresholds: map[string]float64{
			"ai_probability_max":       thresholds.aiProbability,
			"originality_min":          thresholds.originality,
			"reward_density_reference": thresholds.rewardDensityReference,
			"hook_strength_min":        thresholds.hookStrength,
			"editor_score_min":         minimumShortTermReadingRoleScore,
			"reader_score_min":         minimumShortTermReadingRoleScore,
		},
	}
	var outlineEvents []string
	shortReviewContract, err := s.loadShortReviewContract(ctx, projectID, chapterID, &outlineEvents)
	if err != nil {
		return nil, err
	}
	crossChapterIssues, err := s.detectCrossChapterStyleRepetition(
		ctx, projectID, chapterNum, content,
	)
	if err != nil {
		return nil, err
	}

	// The roles are independent one-shot checks. Run them serially because one
	// configured relay can back several model candidates while still enforcing a
	// single active subscription upstream. Parallel role calls were intermittently
	// rejected as 401 and could invalidate an otherwise reviewable chapter.
	// Disabling session history still prevents stale chapter versions or another
	// reviewer verdict from leaking through Redis.
	var (
		editorIssues                []models.QualityIssue
		readerIssues                []models.QualityIssue
		logicIssues                 []models.QualityIssue
		aiIssues                    []models.QualityIssue
		rewardEvents                []models.QualityRewardEvent
		rewardDensity, hookStrength float64
		aiScore                     float64
		editorErr, readerErr        error
		logicErr, antiAIErr         error
	)
	editorIssues, rewardDensity, hookStrength, rewardEvents, editorErr = s.reviewAsEditor(
		qualityReviewContext(ctx), content, projectID, shortReviewContract, projectLanguage)
	if editorErr != nil {
		return nil, fmt.Errorf("editor review: %w", editorErr)
	}
	readerIssues, readerErr = s.reviewAsReader(
		qualityReviewContext(ctx), content, projectID, shortReviewContract, projectLanguage)
	if readerErr != nil {
		return nil, fmt.Errorf("reader review: %w", readerErr)
	}
	logicIssues, logicErr = s.reviewAsLogicReviewer(
		qualityReviewContext(ctx), content, projectID, chapterID, shortReviewContract)
	if logicErr != nil {
		return nil, fmt.Errorf("logic review: %w", logicErr)
	}
	aiIssues, aiScore, antiAIErr = s.reviewAsAntiAIExpert(
		qualityReviewContext(ctx), content, projectID, shortReviewContract,
		thresholds.aiProbability*100, projectLanguage)
	if antiAIErr != nil {
		return nil, fmt.Errorf("anti-AI review: %w", antiAIErr)
	}
	editorIssues = tagQualityReviewer(editorIssues, "editor")
	readerIssues = tagQualityReviewer(readerIssues, "reader")
	logicIssues = tagQualityReviewer(logicIssues, "logic_reviewer")
	aiIssues = tagQualityReviewer(aiIssues, "anti_ai")

	report.Issues = append(report.Issues, editorIssues...)
	report.RewardEventCount = len(rewardEvents)
	report.RewardEvents = rewardEvents
	report.RewardDensity = rewardDensity
	report.HookStrength = hookStrength
	report.Issues = append(report.Issues, readerIssues...)
	report.Issues = append(report.Issues, logicIssues...)
	applyHardConsistencyFlags(report, logicIssues)

	report.Issues = append(report.Issues, aiIssues...)
	var fingerprintIssues []models.QualityIssue
	fingerprintPenalty := 0.0
	if isChineseQualityLanguage(projectLanguage) {
		fingerprintIssues, fingerprintPenalty = detectAIFingerprintIssues(content, 8)
	}
	fingerprintIssues = tagQualityReviewer(fingerprintIssues, "deterministic")
	report.Issues = append(report.Issues, fingerprintIssues...)
	report.Issues = append(report.Issues, detectProseStructureIssues(content, projectLanguage)...)
	report.Issues = append(report.Issues, detectChapterOutlineLeakageIssues(content, outlineEvents)...)
	report.Issues = append(report.Issues,
		detectChapterManuscriptConstraintIssues(content, generationRequest.ManuscriptConstraints)...)
	report.Issues = append(report.Issues, crossChapterIssues...)
	aiScore = math.Min(100, aiScore+fingerprintPenalty*8)
	report.AIScoreEstimate = aiScore
	report.AIProbability = clampProbability(aiScore / 100.0)
	report.EstimatedBurstiness = estimateBurstiness(content)
	report.Burstiness = report.EstimatedBurstiness
	report.EstimatedPerplexity = estimatePerplexity(content)

	originalityMetricPass := true
	if report.AIProbability > thresholds.aiProbability {
		report.Issues = append(report.Issues, models.QualityIssue{
			Reviewer: "metrics", Type: "ai_threshold", Severity: "critical", Location: "全文",
			Message:    fmt.Sprintf("AI 概率 %.1f%% 超过系统阈值 %.1f%%", report.AIProbability*100, thresholds.aiProbability*100),
			Suggestion: "加入卷末逐句 AI 痕迹清理清单；不得因此重复生成整章",
		})
	}
	if report.OriginalityScore < thresholds.originality {
		originalityMetricPass = false
		report.Issues = append(report.Issues, models.QualityIssue{
			Reviewer: "metrics", Type: "originality_threshold", Severity: "critical", Location: "全文",
			Message:    fmt.Sprintf("原创度 %.2f 低于系统阈值 %.2f", report.OriginalityScore, thresholds.originality),
			Suggestion: "重写高相似段落并减少模板化表达",
		})
	}
	if report.RewardDensity < thresholds.rewardDensityReference {
		report.Issues = append(report.Issues, models.QualityIssue{
			Reviewer: "metrics", Type: "reward_density", Severity: "info", Location: "全文",
			Message:    fmt.Sprintf("每千字有效回报事件 %.2f 低于后台观察参考值 %.2f", report.RewardDensity, thresholds.rewardDensityReference),
			Suggestion: "用于观察跨章节奏，不作为自动增写或质量通过门槛；仅在正文证据显示本章功能未推进时调整",
		})
	}
	if report.HookStrength < thresholds.hookStrength {
		report.Issues = append(report.Issues, models.QualityIssue{
			Reviewer: "metrics", Type: "hook_strength", Severity: "warning", Location: "章末",
			Message:    fmt.Sprintf("章末钩子强度 %.2f 低于系统阈值 %.2f", report.HookStrength, thresholds.hookStrength),
			Suggestion: "以未完成动作、认知反转或具体代价形成自然断章，删除总结和预告式结尾",
		})
	}
	report.Scores = map[string]float64{
		"editor":         scoreIssues(scoreableQualityIssues(editorIssues)),
		"reader":         scoreIssues(readerIssues),
		"logic_reviewer": scoreIssues(logicIssues),
		"anti_ai":        clampScore(10.0 - (aiScore / 12.5)),
	}

	// Calculate overall score on a 10-point scale so it matches the frontend thresholds.
	criticalCount := 0
	blockingCriticalCount := 0
	warningCount := 0
	for _, issue := range report.Issues {
		if issue.Severity == "critical" {
			criticalCount++
			if qualityIssueBlocksChapterFinalization(issue) {
				blockingCriticalCount++
			}
		} else if issue.Severity == "warning" {
			warningCount++
		}
	}
	avgRoleScore := (report.Scores["editor"] + report.Scores["reader"] + report.Scores["logic_reviewer"] + report.Scores["anti_ai"]) / 4.0
	report.OverallScore = clampScore(avgRoleScore - float64(criticalCount)*0.4 - float64(warningCount)*0.1)
	report.Pass = passesShortTermQualityGate(blockingCriticalCount, originalityMetricPass) &&
		passesShortTermReadingGate(report.Scores)
	if beforeSave != nil {
		beforeSave(report)
	}

	return report, s.saveReportForVersionAtRevisions(
		ctx, chapterID, chapterVersion, qualityReviewRevision, derivedReviewRevision, report,
	)
}

func passesShortTermReadingGate(scores map[string]float64) bool {
	return models.ShortTermQualityReportPassesReadingGate(&models.QualityReport{Scores: scores})
}

func passesShortTermQualityGate(blockingCriticalCount int, originalityMetricPass bool) bool {
	return blockingCriticalCount == 0 && originalityMetricPass
}

func qualityIssueBlocksChapterFinalization(issue models.QualityIssue) bool {
	return strings.EqualFold(strings.TrimSpace(issue.Severity), "critical") &&
		!qualityIssueDeferredToVolumeCleanup(issue)
}

func scoreableQualityIssues(issues []models.QualityIssue) []models.QualityIssue {
	filtered := make([]models.QualityIssue, 0, len(issues))
	for _, issue := range issues {
		issueType := strings.ToLower(strings.TrimSpace(issue.Type))
		if (issueType == "reward" || issueType == "reward_density") &&
			strings.EqualFold(strings.TrimSpace(issue.Severity), "info") {
			continue
		}
		filtered = append(filtered, issue)
	}
	return filtered
}

func applyHardConsistencyFlags(report *models.QualityReport, issues []models.QualityIssue) {
	if report == nil {
		return
	}
	for _, issue := range issues {
		if !strings.EqualFold(strings.TrimSpace(issue.Severity), "critical") {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(issue.Type)) {
		case "world":
			report.WorldConsistency = false
		case "character":
			report.CharConsistency = false
		case "timeline":
			report.TimeConsistency = false
		}
	}
}

func qualityReviewContext(ctx context.Context) context.Context {
	return gateway.WithoutSession(ctx)
}

type qualityReviewValidator func(string) error

func (s *QualityService) SaveReport(ctx context.Context, chapterID string, report *models.QualityReport) error {
	var chapterVersion int
	var qualityReviewRevision, derivedReviewRevision int64
	if err := s.db.QueryRow(ctx,
		`SELECT chapter.version, project.quality_review_revision, project.derived_review_revision
		 FROM chapters chapter
		 JOIN projects project ON project.id=chapter.project_id
		 WHERE chapter.id=$1`, chapterID,
	).Scan(&chapterVersion, &qualityReviewRevision, &derivedReviewRevision); err != nil {
		return err
	}
	return s.saveReportForVersionAtRevisions(
		ctx, chapterID, chapterVersion, qualityReviewRevision, derivedReviewRevision, report,
	)
}

// A rejected rewrite consumes an attempt without changing the reviewed text.
// Rebuilding provisional state can invalidate later chapters and advance the
// project revision. Only advance the control of this exact stored review. Do
// not re-stamp the original evidence or relax the fence for new reviews.
func (s *QualityService) saveRewriteFailureProgress(
	ctx context.Context, chapterID string, previous, next *models.QualityReport,
) error {
	if previous == nil || next == nil || next.GenerationControl == nil {
		return ErrQualityReviewEvidenceChanged
	}
	var projectID string
	if err := s.db.QueryRow(ctx, `SELECT project_id FROM chapters WHERE id=$1`, chapterID).Scan(&projectID); err != nil {
		return err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := lockOperationTaskLease(ctx, tx, projectID); err != nil {
		return err
	}
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return err
	}
	var version, num int
	var minimum, projectRevision int64
	var status, settlement string
	var raw json.RawMessage
	if err := tx.QueryRow(ctx, `SELECT chapter.version,chapter.chapter_num,chapter.status,chapter.post_process_status,
		COALESCE(chapter.quality_report,'{}'),`+shortReviewEvidenceMinimumRevisionSQL("chapter")+`,
		(SELECT quality_review_revision FROM projects WHERE id=chapter.project_id)
		FROM chapters chapter WHERE chapter.id=$1 AND chapter.project_id=$2 FOR UPDATE`, chapterID, projectID).
		Scan(&version, &num, &status, &settlement, rawJSONScanner{dst: &raw}, &minimum, &projectRevision); err != nil {
		return err
	}
	var stored models.QualityReport
	if err := json.Unmarshal(raw, &stored); err != nil {
		return err
	}
	if version != previous.ChapterVersion || status == "approved" || settlement == "processing" ||
		!qualityReportReviewedForVersionAtRevision(&stored, version, minimum) || stored.Pass ||
		stored.QualityReviewRevision > projectRevision ||
		stored.QualityReviewRevision != previous.QualityReviewRevision || !stored.ReviewedAt.Equal(previous.ReviewedAt) {
		return ErrQualityReviewEvidenceChanged
	}
	attempt := 1
	if control := stored.GenerationControl; control != nil {
		if control.Paused || control.State != "retrying" {
			return ErrQualityReviewEvidenceChanged
		}
		attempt = max(attempt, control.AttemptCount)
	}
	progress := next.GenerationControl
	if progress.AttemptCount != attempt+1 || progress.AttemptCount > progress.MaxAttempts ||
		(progress.State == "accepted_after_limit" && settlement != "completed") {
		return ErrQualityReviewEvidenceChanged
	}
	stored.GenerationControl = progress
	if progress.State == "accepted_after_limit" && !models.ShortTermQualityReportPassesFinalizationAtRevision(&stored, version, minimum) {
		return ErrQualityReviewEvidenceChanged
	}
	encoded, err := json.Marshal(&stored)
	if err != nil {
		return err
	}
	result, err := tx.Exec(ctx, `UPDATE chapters SET quality_report=$1,updated_at=NOW() WHERE id=$2 AND version=$3`,
		encoded, chapterID, version)
	if err != nil {
		return err
	}
	if result.RowsAffected() != 1 {
		return workflow.ErrOptimisticLock
	}
	if err := invalidateNarrativeReviewsFromChapter(ctx, tx, projectID, num); err != nil {
		return err
	}
	if err := bumpDerivedReviewRevision(ctx, tx, projectID); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	*next = stored
	return nil
}

func (s *QualityService) saveReportForVersion(
	ctx context.Context,
	chapterID string,
	chapterVersion int,
	expectedQualityRevision int64,
	report *models.QualityReport,
) error {
	var expectedDerivedRevision int64
	if err := s.db.QueryRow(ctx,
		`SELECT project.derived_review_revision
		 FROM chapters chapter
		 JOIN projects project ON project.id=chapter.project_id
		 WHERE chapter.id=$1`, chapterID,
	).Scan(&expectedDerivedRevision); err != nil {
		return err
	}
	return s.saveReportForVersionAtRevisions(
		ctx, chapterID, chapterVersion, expectedQualityRevision, expectedDerivedRevision, report,
	)
}

func (s *QualityService) saveReportForVersionAtRevisions(
	ctx context.Context,
	chapterID string,
	chapterVersion int,
	expectedQualityRevision, expectedDerivedRevision int64,
	report *models.QualityReport,
) error {
	if report == nil {
		return errors.New("quality report is required")
	}
	normalized := *report
	if normalized.ReviewLayer == "" {
		normalized.ReviewLayer = "short_term"
	} else if normalized.ReviewLayer != "short_term" {
		return fmt.Errorf("invalid quality review layer %q", normalized.ReviewLayer)
	}
	if normalized.PolicyVersion <= 0 {
		normalized.PolicyVersion = CurrentShortTermQualityPolicyVersion
	} else if normalized.PolicyVersion != CurrentShortTermQualityPolicyVersion {
		return fmt.Errorf("quality report policy version %d does not match current version %d",
			normalized.PolicyVersion, CurrentShortTermQualityPolicyVersion)
	}
	if normalized.ChapterVersion <= 0 {
		normalized.ChapterVersion = chapterVersion
	} else if normalized.ChapterVersion != chapterVersion {
		return fmt.Errorf("%w: report chapter version %d does not match %d",
			ErrQualityReviewEvidenceChanged, normalized.ChapterVersion, chapterVersion)
	}
	if normalized.QualityReviewRevision != 0 &&
		normalized.QualityReviewRevision != expectedQualityRevision {
		return fmt.Errorf("%w: report quality revision %d does not match %d",
			ErrQualityReviewEvidenceChanged, normalized.QualityReviewRevision, expectedQualityRevision)
	}
	normalized.QualityReviewRevision = expectedQualityRevision
	if normalized.ReviewedAt.IsZero() {
		normalized.ReviewedAt = time.Now().UTC()
	}
	reportJSON, err := json.Marshal(&normalized)
	if err != nil {
		return err
	}
	var projectID string
	if err := s.db.QueryRow(ctx,
		`SELECT project_id FROM chapters WHERE id=$1`, chapterID,
	).Scan(&projectID); err != nil {
		return err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := lockOperationTaskLease(ctx, tx, projectID); err != nil {
		return err
	}
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return err
	}
	var currentQualityRevision, currentDerivedRevision int64
	if err := tx.QueryRow(ctx,
		`SELECT quality_review_revision, derived_review_revision FROM projects WHERE id=$1`, projectID,
	).Scan(&currentQualityRevision, &currentDerivedRevision); err != nil {
		return err
	}
	if currentQualityRevision != expectedQualityRevision {
		return ErrQualityReviewEvidenceChanged
	}
	if currentDerivedRevision != expectedDerivedRevision {
		return ErrQualityReviewEvidenceChanged
	}
	var chapterNum int
	err = tx.QueryRow(ctx,
		`UPDATE chapters SET quality_report=$1, updated_at=NOW()
		 WHERE id=$2 AND version=$3
		 RETURNING chapter_num`,
		reportJSON, chapterID, chapterVersion).Scan(&chapterNum)
	if err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return workflow.ErrOptimisticLock
		}
		return err
	}
	if err := invalidateNarrativeReviewsFromChapter(ctx, tx, projectID, chapterNum); err != nil {
		return err
	}
	if err := bumpDerivedReviewRevision(ctx, tx, projectID); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	*report = normalized
	return nil
}
