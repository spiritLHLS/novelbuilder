package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/novelbuilder/backend/internal/gateway"
	"github.com/novelbuilder/backend/internal/models"
)

// The default writer budget matches the failover policy: two creative-sequence
// attempts followed by two advanced-sequence attempts. This remains a project
// setting, so an explicit lower override still controls the task snapshot.
const maxChapterQualityAttempts = models.DefaultLLMQualityEscalationFails +
	models.DefaultLLMAdvancedQualityTries

// A structured reviewer may independently re-check the same immutable prose
// once. Review transport/contracts have their own hard budget and must never
// consume one of the bounded writer/model attempts.
const maxChapterQualityReviewCycles = 2

type chapterQualityRecoveryMode string

const (
	chapterQualityGenerate chapterQualityRecoveryMode = "generate"
	chapterQualityComplete chapterQualityRecoveryMode = "complete"
	chapterQualityFinalize chapterQualityRecoveryMode = "finalize"
	chapterQualityBlocked  chapterQualityRecoveryMode = "blocked"
	chapterQualityApprove  chapterQualityRecoveryMode = "approve"
	chapterQualityReview   chapterQualityRecoveryMode = "review"
	chapterQualityRewrite  chapterQualityRecoveryMode = "rewrite"
)

func planChapterQualityRecovery(state ChapterGenerationState, exists bool) chapterQualityRecoveryMode {
	if !exists {
		return chapterQualityGenerate
	}
	if state.BatchComplete() {
		return chapterQualityComplete
	}
	if state.Status == "approved" && state.QualityPass {
		return chapterQualityFinalize
	}
	if state.Status == "approved" {
		return chapterQualityBlocked
	}
	if state.CanResumeApproval() {
		return chapterQualityApprove
	}
	if state.CanResumeQualityCheck() {
		return chapterQualityReview
	}
	return chapterQualityRewrite
}

// GenerateOrResumeChapterWithQualityRetries is the durable entry point for
// queued, agent, and manual generation. Task transport retries and repeated
// synchronization calls resume the report's persisted attempt_count instead of
// granting a fresh bounded prose cycle.
func GenerateOrResumeChapterWithQualityRetries(
	ctx context.Context,
	chapters *ChapterService,
	quality *QualityService,
	projectID string,
	chapterNum int,
	req models.GenerateChapterRequest,
) (*models.Chapter, *models.QualityReport, error) {
	states, err := chapters.GenerationStatesInRange(ctx, projectID, chapterNum, chapterNum)
	if err != nil {
		return nil, nil, fmt.Errorf("load chapter quality recovery state: %w", err)
	}
	state, exists := states[chapterNum]
	mode := planChapterQualityRecovery(state, exists)
	if mode == chapterQualityGenerate {
		return GenerateChapterWithQualityRetries(ctx, chapters, quality, projectID, chapterNum, req)
	}
	chapter, err := chapters.Get(ctx, state.ChapterID)
	if err != nil {
		return nil, nil, err
	}
	if chapter == nil {
		return nil, nil, errors.New("chapter quality recovery target disappeared")
	}
	report, _ := CurrentChapterQualityReport(chapter)
	switch mode {
	case chapterQualityComplete, chapterQualityApprove:
		return chapter, report, nil
	case chapterQualityFinalize:
		if chapter.PostProcessStatus != "completed" {
			if err := chapters.FinalizeChapter(ctx, chapter.ID); err != nil {
				return chapter, report, fmt.Errorf("finalize approved chapter recovery: %w", err)
			}
			chapter, err = chapters.Get(ctx, chapter.ID)
			if err != nil {
				return nil, nil, err
			}
		}
		return chapter, report, nil
	case chapterQualityReview:
		return ReviewExistingChapterWithQualityRetries(ctx, chapters, quality, chapter.ID, req)
	case chapterQualityRewrite:
		return ResumeRegenerateChapterWithQualityRetries(ctx, chapters, quality, chapter.ID, req)
	case chapterQualityBlocked:
		return chapter, report, fmt.Errorf(
			"approved chapter %d lacks a current finalizable short-term report", chapterNum,
		)
	default:
		return nil, nil, fmt.Errorf("unsupported chapter quality recovery mode %q", mode)
	}
}

func GenerateChapterWithQualityRetries(
	ctx context.Context,
	chapters *ChapterService,
	quality *QualityService,
	projectID string,
	chapterNum int,
	req models.GenerateChapterRequest,
) (*models.Chapter, *models.QualityReport, error) {
	var err error
	ctx, _, err = EnsureProjectGenerationSettings(ctx, chapters.db, projectID)
	if err != nil {
		return nil, nil, err
	}
	ctx = withChapterQualityModelAttemptBudget(ctx, projectID, req.LLMConfig)
	return runChapterQualityRetries(
		ctx,
		chapters,
		quality,
		true,
		true,
		1,
		func(attemptCtx context.Context) (*models.Chapter, error) {
			attemptRequest, err := chapterRequestForQualityAttempt(attemptCtx, req)
			if err != nil {
				return nil, err
			}
			return chapters.Generate(attemptCtx, projectID, chapterNum, attemptRequest)
		},
		func(attemptCtx context.Context, chapter *models.Chapter, previous *models.QualityReport) (*models.Chapter, error) {
			return retryChapterAfterQualityFailure(attemptCtx, chapters, quality, chapter, req, previous)
		},
	)
}

func RegenerateChapterWithQualityRetries(
	ctx context.Context,
	chapters *ChapterService,
	quality *QualityService,
	chapterID string,
	req models.GenerateChapterRequest,
) (*models.Chapter, *models.QualityReport, error) {
	return RegenerateChapterWithQualityRetriesCheckpoint(
		ctx, chapters, quality, chapterID, req, nil,
	)
}

// RegenerateChapterWithQualityRetriesCheckpoint persists task-owned recovery
// state immediately after each new chapter version is stored. Review and state
// settlement may still call external models, so they must be resumable without
// paying to generate the same prose again.
func RegenerateChapterWithQualityRetriesCheckpoint(
	ctx context.Context,
	chapters *ChapterService,
	quality *QualityService,
	chapterID string,
	req models.GenerateChapterRequest,
	checkpoint func(*models.Chapter) error,
) (*models.Chapter, *models.QualityReport, error) {
	if strings.TrimSpace(chapterID) == "" {
		return nil, nil, errors.New("chapter id is required")
	}
	chapter, err := chapters.Get(ctx, chapterID)
	if err != nil {
		return nil, nil, err
	}
	if chapter == nil {
		return nil, nil, errors.New("chapter not found")
	}
	ctx, _, err = EnsureProjectGenerationSettings(ctx, chapters.db, chapter.ProjectID)
	if err != nil {
		return nil, nil, err
	}
	if exhausted, ok := chapterQualityModelBudgetExhausted(chapter, req.LLMConfig); ok {
		return chapter, exhausted, NonRetryableTaskError(fmt.Errorf(
			"chapter quality model budget is exhausted; edit the chapter before regenerating again",
		))
	}
	ctx = withAdvancedChapterQualityModelCycleForRegeneration(ctx, chapter, req.LLMConfig)
	ctx = withChapterQualityModelAttemptBudget(ctx, chapter.ProjectID, req.LLMConfig)
	firstRequest := req
	// Upstream outline/world mutations deliberately leave the old prose in a
	// needs_recheck row for audit and recovery. That body is stale evidence: an
	// explicit regeneration must rebuild from the current contracts instead of
	// feeding the invalidated manuscript back to the writer. A current human
	// revision or explicit snapshot choice remains a valid rewrite source.
	cleanFirstRewrite := chapterNeedsCleanInitialRegeneration(chapter)
	targetedFirstRewrite := false
	var previous models.QualityReport
	if json.Unmarshal(chapter.QualityReport, &previous) == nil &&
		qualityReportReviewedForVersionAtRevision(
			&previous, chapter.Version, chapter.QualityReviewRevision,
		) && !previous.Pass {
		firstRequest = chapterQualityRetryRequest(req, &previous)
		// A narrow deterministic structure failure is best repaired by the
		// platform's constrained whole-chapter editor. Story-contract failures
		// still start from an isolated clean rewrite.
		targetedFirstRewrite = qualityReportSupportsTargetedProseRevision(&previous)
		cleanFirstRewrite = !targetedFirstRewrite
	}

	return runChapterQualityRetries(
		ctx,
		chapters,
		quality,
		true,
		false,
		1,
		func(attemptCtx context.Context) (*models.Chapter, error) {
			attemptRequest, routeErr := chapterRequestForQualityAttempt(attemptCtx, firstRequest)
			if routeErr != nil {
				return nil, routeErr
			}
			if targetedFirstRewrite {
				revised, revisionErr := chapters.reviseChapterForQualityRetry(
					attemptCtx, chapterID, attemptRequest,
					targetedQualityRevisionIssues(&previous),
					targetedRevisionLogicValidator(quality, chapter, attemptRequest),
				)
				// A rejected style-only edit must leave the reviewed manuscript in
				// place. Returning the rejection lets the durable task retry this
				// constrained component without silently escalating to a clean
				// whole-chapter rewrite.
				return checkpointChapterDraft(revised, revisionErr, checkpoint)
			}
			if cleanFirstRewrite {
				attemptCtx = withRejectedDraftIsolation(attemptCtx)
			}
			chapter, err := chapters.Regenerate(attemptCtx, chapterID, attemptRequest)
			return checkpointChapterDraft(chapter, err, checkpoint)
		},
		func(attemptCtx context.Context, chapter *models.Chapter, previous *models.QualityReport) (*models.Chapter, error) {
			updated, err := retryChapterAfterQualityFailure(
				attemptCtx, chapters, quality, chapter, req, previous,
			)
			return checkpointChapterDraft(updated, err, checkpoint)
		},
	)
}

func chapterNeedsCleanInitialRegeneration(chapter *models.Chapter) bool {
	if chapter == nil || !strings.EqualFold(strings.TrimSpace(chapter.Status), "needs_recheck") {
		return false
	}
	human := currentHumanRevision(chapter)
	return human == nil || human.QualityReviewRevision != chapter.QualityReviewRevision
}

func currentHumanRevision(chapter *models.Chapter) *humanChapterRevision {
	var params struct {
		HumanRevision *humanChapterRevision `json:"human_revision"`
	}
	if chapter != nil && json.Unmarshal(chapter.GenParams, &params) == nil && params.HumanRevision != nil {
		human := params.HumanRevision
		if (human.Source == "manual_edit" || human.Source == "snapshot_restore") &&
			human.ChapterVersion == chapter.Version {
			return human
		}
	}
	return nil
}

// A queue retry may have been requested before a manual edit or a restore.
// Pause without spending attempts until the user approves the chosen text.
// Explicit regeneration uses its own version-fenced checkpoint path.
type ChapterApprovalRequired int

func (e ChapterApprovalRequired) Error() string {
	return fmt.Sprintf("第 %d 章需要人工确认，请复审并批准当前版本后继续，或在章节列表中明确选择重新生成", int(e))
}

func (e ChapterApprovalRequired) PauseTaskOnFailure() bool { return true }

// ResumeRegenerateChapterWithQualityRetries continues an interrupted automatic
// quality cycle. A task-queue transport retry must not grant another complete
// prose budget after a failed attempt was already persisted for this version.
// Explicit user regeneration intentionally uses RegenerateChapterWithQualityRetries
// and starts a new quality cycle instead.
func ResumeRegenerateChapterWithQualityRetries(
	ctx context.Context,
	chapters *ChapterService,
	quality *QualityService,
	chapterID string,
	req models.GenerateChapterRequest,
) (*models.Chapter, *models.QualityReport, error) {
	// Automatic generation keeps the same finalization contract on both
	// sides of an interrupted rewrite. The explicit regenerate endpoint
	// still uses the strict checkpoint variant below.
	return resumeRegenerateChapterWithQualityRetries(
		ctx, chapters, quality, chapterID, req, nil, true,
	)
}

func ResumeRegenerateChapterWithQualityRetriesCheckpoint(
	ctx context.Context,
	chapters *ChapterService,
	quality *QualityService,
	chapterID string,
	req models.GenerateChapterRequest,
	checkpoint func(*models.Chapter) error,
) (*models.Chapter, *models.QualityReport, error) {
	return resumeRegenerateChapterWithQualityRetries(ctx, chapters, quality, chapterID, req, checkpoint, false)
}

func resumeRegenerateChapterWithQualityRetries(
	ctx context.Context,
	chapters *ChapterService,
	quality *QualityService,
	chapterID string,
	req models.GenerateChapterRequest,
	checkpoint func(*models.Chapter) error,
	allowBoundedAcceptance bool,
) (*models.Chapter, *models.QualityReport, error) {
	if strings.TrimSpace(chapterID) == "" {
		return nil, nil, errors.New("chapter id is required")
	}
	chapter, err := chapters.Get(ctx, chapterID)
	if err != nil {
		return nil, nil, err
	}
	if chapter == nil {
		return nil, nil, errors.New("chapter not found")
	}
	if allowBoundedAcceptance && currentHumanRevision(chapter) != nil {
		return chapter, nil, ChapterApprovalRequired(chapter.ChapterNum)
	}

	ctx, settings, err := EnsureProjectGenerationSettings(ctx, chapters.db, chapter.ProjectID)
	if err != nil {
		return nil, nil, err
	}
	ctx = withAdvancedChapterQualityModelCycleFromDraft(ctx, chapter, req.LLMConfig)
	ctx = withChapterQualityModelAttemptBudget(ctx, chapter.ProjectID, req.LLMConfig)
	settings = ProjectGenerationSettingsFromContext(ctx)
	startAttempt, previous, exhausted := resumedChapterQualityAttempt(
		chapter, settings.Quality.ChapterFinalAttempts,
	)
	if exhausted {
		return chapter, previous, nil
	}
	return runChapterQualityRetries(
		ctx,
		chapters,
		quality,
		true,
		allowBoundedAcceptance,
		startAttempt,
		func(attemptCtx context.Context) (*models.Chapter, error) {
			chapter, err := retryChapterAfterQualityFailure(
				attemptCtx, chapters, quality, chapter, req, previous,
			)
			return checkpointChapterDraft(chapter, err, checkpoint)
		},
		func(attemptCtx context.Context, chapter *models.Chapter, report *models.QualityReport) (*models.Chapter, error) {
			updated, err := retryChapterAfterQualityFailure(
				attemptCtx, chapters, quality, chapter, req, report,
			)
			return checkpointChapterDraft(updated, err, checkpoint)
		},
	)
}

func checkpointChapterDraft(
	chapter *models.Chapter,
	err error,
	checkpoint func(*models.Chapter) error,
) (*models.Chapter, error) {
	if err != nil || chapter == nil || checkpoint == nil {
		return chapter, err
	}
	if err := checkpoint(chapter); err != nil {
		return chapter, fmt.Errorf("checkpoint generated chapter version %d: %w", chapter.Version, err)
	}
	return chapter, nil
}

func resumedChapterQualityAttempt(chapter *models.Chapter, configured ...int) (int, *models.QualityReport, bool) {
	if chapter == nil || len(chapter.QualityReport) == 0 {
		return 1, nil, false
	}
	var report models.QualityReport
	if json.Unmarshal(chapter.QualityReport, &report) != nil {
		return 1, nil, false
	}
	if report.PolicyVersion == CurrentShortTermQualityPolicyVersion &&
		report.ChapterVersion == chapter.Version && report.GenerationControl != nil &&
		chapterQualityAttemptFailureState(report.GenerationControl.State) {
		control := report.GenerationControl
		maxAttempts := configuredGenerationAttempts(maxChapterQualityAttempts, control.MaxAttempts)
		if len(configured) > 0 {
			maxAttempts = configuredGenerationAttempts(maxChapterQualityAttempts, configured...)
		}
		if strings.EqualFold(strings.TrimSpace(control.State), "review_failed") {
			// Legacy checkpoints written before review retries had an independent
			// budget incorrectly advanced the writer sequence. Resume the immutable
			// draft at its original prose slot; the current runner bounds re-review.
			return max(1, min(control.AttemptCount, maxAttempts)), nil, false
		}
		if control.Paused || control.AttemptCount >= maxAttempts {
			return maxAttempts + 1, &report, true
		}
		return control.AttemptCount + 1, nil, false
	}
	if !qualityReportReviewedForVersionAtRevision(
		&report, chapter.Version, chapter.QualityReviewRevision,
	) || report.Pass ||
		report.GenerationControl == nil || report.GenerationControl.AttemptCount <= 0 {
		return 1, nil, false
	}
	control := report.GenerationControl
	maxAttempts := configuredGenerationAttempts(maxChapterQualityAttempts, control.MaxAttempts)
	if len(configured) > 0 {
		// An explicit project snapshot supersedes a non-terminal persisted budget.
		// This is what makes a user change from three to four rounds effective.
		maxAttempts = configuredGenerationAttempts(maxChapterQualityAttempts, configured...)
	}
	if control.Paused || strings.EqualFold(strings.TrimSpace(control.State), "paused") {
		// A pause is a deliberate terminal outcome, including reports written by
		// an older default. Retrying transport or agent synchronization must not
		// silently reopen it after defaults or project settings change.
		terminalAttempt := max(control.AttemptCount, configuredGenerationAttempts(control.AttemptCount, control.MaxAttempts))
		return terminalAttempt + 1, &report, true
	}
	attempt := control.AttemptCount
	if attempt >= maxAttempts {
		return maxAttempts + 1, &report, true
	}
	return attempt + 1, &report, false
}

// CurrentChapterQualityReviewPaused reports a terminal bounded review cycle for
// this exact prose version. Callers must not turn a manual HTTP retry into an
// extra model review beyond the configured budget; editing creates a new version and budget.
func CurrentChapterQualityReport(chapter *models.Chapter) (*models.QualityReport, bool) {
	if chapter == nil {
		return nil, false
	}
	return CurrentChapterQualityReportAtRevision(chapter, chapter.QualityReviewRevision)
}

func CurrentChapterQualityReportAtRevision(
	chapter *models.Chapter,
	qualityReviewRevision int64,
) (*models.QualityReport, bool) {
	if chapter == nil || len(chapter.QualityReport) == 0 {
		return nil, false
	}
	var report models.QualityReport
	if json.Unmarshal(chapter.QualityReport, &report) != nil ||
		models.ShortTermQualityReportDefersReview(&report) ||
		!qualityReportReviewedForVersionAtRevision(&report, chapter.Version, qualityReviewRevision) {
		return nil, false
	}
	// A manual check can be requested again when its cached deterministic
	// finding no longer reproduces. Never reset a generation attempt budget:
	// paused reports use the explicit, audited reconciliation path.
	if chapter.Status != "approved" && !report.Pass && report.GenerationControl == nil {
		for _, issue := range report.Issues {
			if _, obsolete := reconcileNarrativeClockIssue(issue, chapter.Content); obsolete {
				return nil, false
			}
		}
	}
	return &report, true
}

func CurrentChapterQualityReviewPaused(chapter *models.Chapter) bool {
	report, current := CurrentChapterQualityReport(chapter)
	return current && !report.Pass && report.GenerationControl != nil &&
		report.GenerationControl.Paused
}

func pendingChapterQualityAttempt(chapter *models.Chapter, configured ...int) int {
	maxAttempts := configuredGenerationAttempts(maxChapterQualityAttempts, configured...)
	if chapter == nil || len(chapter.QualityReport) == 0 {
		return 1
	}
	var report models.QualityReport
	if json.Unmarshal(chapter.QualityReport, &report) != nil ||
		report.PolicyVersion != CurrentShortTermQualityPolicyVersion ||
		report.ChapterVersion != chapter.Version || report.GenerationControl == nil ||
		report.GenerationControl.State != "review_pending" {
		return 1
	}
	attempt := report.GenerationControl.AttemptCount
	if attempt < 1 || attempt > maxAttempts {
		return 1
	}
	return attempt
}

type chapterQualityAttemptContextKey struct{}

// rejectedDraftIsolationContextKey marks a quality retry that must be written
// from the formal evidence packet and current review feedback, without feeding
// the rejected prose back into another whole-chapter generation call.
type rejectedDraftIsolationContextKey struct{}

func withRejectedDraftIsolation(ctx context.Context) context.Context {
	return context.WithValue(ctx, rejectedDraftIsolationContextKey{}, true)
}

func rejectedDraftIsIsolated(ctx context.Context) bool {
	isolated, _ := ctx.Value(rejectedDraftIsolationContextKey{}).(bool)
	return isolated
}

func withChapterQualityAttempt(ctx context.Context, attempt int) context.Context {
	if attempt < 1 || attempt > maxGenerationAttempts {
		return ctx
	}
	return context.WithValue(ctx, chapterQualityAttemptContextKey{}, attempt)
}

func chapterQualityAttemptFromContext(ctx context.Context) int {
	attempt, _ := ctx.Value(chapterQualityAttemptContextKey{}).(int)
	if attempt < 1 || attempt > maxGenerationAttempts {
		return 0
	}
	return attempt
}

func pendingChapterQualityReport(chapterVersion, attempt int, configured ...int) json.RawMessage {
	maxAttempts := configuredGenerationAttempts(maxChapterQualityAttempts, configured...)
	if chapterVersion <= 0 || attempt < 1 || attempt > maxAttempts {
		return json.RawMessage(`{}`)
	}
	raw, err := json.Marshal(models.QualityReport{
		PolicyVersion:  CurrentShortTermQualityPolicyVersion,
		ChapterVersion: chapterVersion,
		GenerationControl: &models.QualityGenerationControl{
			AttemptCount: attempt,
			MaxAttempts:  maxAttempts,
			State:        "review_pending",
		},
	})
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return raw
}

func ReviewExistingChapterWithQualityRetries(
	ctx context.Context,
	chapters *ChapterService,
	quality *QualityService,
	chapterID string,
	req models.GenerateChapterRequest,
) (*models.Chapter, *models.QualityReport, error) {
	return ReviewExistingChapterWithQualityRetriesCheckpoint(
		ctx, chapters, quality, chapterID, req, nil,
	)
}

func ReviewExistingChapterWithQualityRetriesCheckpoint(
	ctx context.Context,
	chapters *ChapterService,
	quality *QualityService,
	chapterID string,
	req models.GenerateChapterRequest,
	checkpoint func(*models.Chapter) error,
) (*models.Chapter, *models.QualityReport, error) {
	return reviewExistingChapterWithQualityRetriesCheckpoint(
		ctx, chapters, quality, chapterID, req, checkpoint, true,
	)
}

// ReviewExistingChapterWithStrictQualityRetriesCheckpoint resumes the review
// portion of an explicit single-chapter regeneration. Unlike batch generation,
// this path must never turn a failed final attempt into bounded acceptance.
func ReviewExistingChapterWithStrictQualityRetriesCheckpoint(
	ctx context.Context,
	chapters *ChapterService,
	quality *QualityService,
	chapterID string,
	req models.GenerateChapterRequest,
	checkpoint func(*models.Chapter) error,
) (*models.Chapter, *models.QualityReport, error) {
	return reviewExistingChapterWithQualityRetriesCheckpoint(
		ctx, chapters, quality, chapterID, req, checkpoint, false,
	)
}

func reviewExistingChapterWithQualityRetriesCheckpoint(
	ctx context.Context,
	chapters *ChapterService,
	quality *QualityService,
	chapterID string,
	req models.GenerateChapterRequest,
	checkpoint func(*models.Chapter) error,
	allowBoundedAcceptance bool,
) (*models.Chapter, *models.QualityReport, error) {
	if strings.TrimSpace(chapterID) == "" {
		return nil, nil, errors.New("chapter id is required")
	}
	chapter, err := chapters.Get(ctx, chapterID)
	if err != nil {
		return nil, nil, err
	}
	if chapter == nil {
		return nil, nil, errors.New("chapter not found")
	}
	if allowBoundedAcceptance && currentHumanRevision(chapter) != nil {
		return chapter, nil, ChapterApprovalRequired(chapter.ChapterNum)
	}
	ctx, settings, err := EnsureProjectGenerationSettings(ctx, chapters.db, chapter.ProjectID)
	if err != nil {
		return nil, nil, err
	}
	ctx = withAdvancedChapterQualityModelCycleFromDraft(ctx, chapter, req.LLMConfig)
	ctx = withChapterQualityModelAttemptBudget(ctx, chapter.ProjectID, req.LLMConfig)
	settings = ProjectGenerationSettingsFromContext(ctx)

	return runChapterQualityRetries(
		ctx,
		chapters,
		quality,
		true,
		allowBoundedAcceptance,
		pendingChapterQualityAttempt(chapter, settings.Quality.ChapterFinalAttempts),
		func(context.Context) (*models.Chapter, error) {
			return chapter, nil
		},
		func(attemptCtx context.Context, chapter *models.Chapter, previous *models.QualityReport) (*models.Chapter, error) {
			updated, err := retryChapterAfterQualityFailure(
				attemptCtx, chapters, quality, chapter, req, previous,
			)
			return checkpointChapterDraft(updated, err, checkpoint)
		},
	)
}

func retryChapterAfterQualityFailure(
	ctx context.Context,
	chapters *ChapterService,
	quality *QualityService,
	chapter *models.Chapter,
	base models.GenerateChapterRequest,
	report *models.QualityReport,
) (*models.Chapter, error) {
	if chapter == nil {
		return nil, errors.New("quality retry requires the current chapter")
	}
	request := chapterQualityRetryRequest(base, report)
	request, err := chapterRequestForQualityAttempt(ctx, request)
	if err != nil {
		return chapter, err
	}
	if qualityReportSupportsTargetedProseRevision(report) {
		revised, err := chapters.reviseChapterForQualityRetry(
			ctx, chapter.ID, request, targetedQualityRevisionIssues(report),
			targetedRevisionLogicValidator(quality, chapter, request),
		)
		if err != nil && revised == nil {
			return chapter, err
		}
		return revised, err
	}
	// Story-contract and mixed failures still use clean whole-chapter rewrites.
	// Style-only reports above remain on the constrained editor path even when
	// one candidate is rejected; that rejection is never permission to replace
	// the entire manuscript.
	ctx = withRejectedDraftIsolation(ctx)
	updated, err := chapters.Regenerate(ctx, chapter.ID, request)
	if err != nil && updated == nil {
		return chapter, err
	}
	return updated, err
}

func targetedRevisionLogicValidator(
	quality *QualityService,
	chapter *models.Chapter,
	req models.GenerateChapterRequest,
) chapterProseCandidateValidator {
	if quality == nil || chapter == nil {
		return nil
	}
	return func(ctx context.Context, candidate string) error {
		return quality.validateTargetedRevisionLogicContract(
			ctx, candidate, chapter.ProjectID, chapter.ID,
			chapterGenerationReviewContract(req), req,
		)
	}
}

func qualityReportSupportsTargetedProseRevision(report *models.QualityReport) bool {
	if report == nil {
		return false
	}
	eligible := false
	for _, issue := range report.Issues {
		if !qualityIssueRequiresProseRewrite(issue) {
			continue
		}
		eligible = true
		if !targetedQualityRevisionIssue(issue) {
			return false
		}
	}
	return eligible
}

func targetedQualityRevisionIssues(report *models.QualityReport) []models.QualityIssue {
	if report == nil {
		return nil
	}
	issues := make([]models.QualityIssue, 0, len(report.Issues))
	for _, issue := range report.Issues {
		// Deterministic blockers are re-detected from the current prose before
		// any model call. Only localized semantic contradictions need to be
		// carried from the version-fenced reviewer report into the edit prompt.
		if qualityIssueRequiresProseRewrite(issue) && localizedLogicContradictionIssue(issue) {
			issues = append(issues, issue)
		}
	}
	return issues
}

func targetedQualityRevisionIssue(issue models.QualityIssue) bool {
	if !strings.EqualFold(strings.TrimSpace(issue.Severity), "critical") {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(issue.Reviewer), "deterministic") {
		return targetedProseRevisionIssueType(issue.Type)
	}
	return localizedLogicContradictionIssue(issue)
}

func localizedLogicContradictionIssue(issue models.QualityIssue) bool {
	// A localized contradiction means the required event is already present but
	// one sentence negates its outcome. The constrained editor can remove that
	// contradiction while the atomic logic validator protects every other event.
	return strings.EqualFold(strings.TrimSpace(issue.Severity), "critical") &&
		strings.EqualFold(strings.TrimSpace(issue.Reviewer), "logic_reviewer") &&
		strings.EqualFold(strings.TrimSpace(issue.Type), "outline_deviation") &&
		strings.TrimSpace(issue.Location) != "" &&
		!strings.EqualFold(strings.TrimSpace(issue.Location), "全文") &&
		strings.Contains(issue.Message, "互斥")
}

func targetedProseRevisionIssueType(issueType string) bool {
	switch strings.ToLower(strings.TrimSpace(issueType)) {
	case "ai_fingerprint", "paragraph_syntax_fragment", "paragraph_fragmentation",
		"paragraph_oversegmentation", "paragraph_structure",
		"intra_chapter_repetition", "manuscript_markup",
		"manuscript_paragraph_contract", "manuscript_forbidden_terms",
		"manuscript_truncated_paragraph", "manuscript_unbalanced_delimiter",
		"outline_contract_leakage", "generation_contract_leakage":
		return true
	default:
		return false
	}
}

func runChapterQualityRetries(
	ctx context.Context,
	chapters *ChapterService,
	quality *QualityService,
	preserveReviewedDraftOnRewriteFailure bool,
	allowBoundedAcceptance bool,
	startAttempt int,
	firstAttempt func(context.Context) (*models.Chapter, error),
	retryAttempt func(context.Context, *models.Chapter, *models.QualityReport) (*models.Chapter, error),
) (*models.Chapter, *models.QualityReport, error) {
	ctx, cancelQualityCycle := withChapterQualityModelCycleTimeout(ctx)
	defer cancelQualityCycle()
	var chapter *models.Chapter
	var report *models.QualityReport
	if startAttempt < 1 {
		startAttempt = 1
	}

	maxAttempts := ProjectGenerationSettingsFromContext(ctx).Quality.ChapterFinalAttempts
	for attempt := startAttempt; attempt <= maxAttempts; attempt++ {
		if timeoutErr := chapterQualityModelCycleTimeoutError(ctx, nil); timeoutErr != nil {
			return chapter, report, NonRetryableTaskError(timeoutErr)
		}
		attemptCtx := withChapterQualityAttempt(ctx, attempt)
		var err error
		if chapter == nil {
			chapter, err = firstAttempt(attemptCtx)
		} else {
			chapter, err = retryAttempt(attemptCtx, chapter, report)
		}
		if err != nil {
			if timeoutErr := chapterQualityModelCycleTimeoutError(ctx, err); timeoutErr != nil {
				return chapter, report, NonRetryableTaskError(timeoutErr)
			}
			// A fully exhausted provider route or unusable prose candidate consumes
			// one model slot even when no manuscript was safe to persist. Advancing
			// here lets repeated creative-route failures reach the advanced sequence;
			// the final slot is terminal and cannot be multiplied by queue retries.
			if chapter == nil && isChapterQualityAttemptExhaustion(err) {
				if attempt < maxAttempts {
					continue
				}
				return nil, nil, NonRetryableTaskError(err)
			}
			if preserveReviewedDraftOnRewriteFailure && chapter != nil {
				persisted := report
				if persisted == nil {
					persisted, _ = CurrentChapterQualityReport(chapter)
				}
				fallback, terminal, handled := boundedQualityRewriteFailureDisposition(
					persisted, chapter.Version, chapter.QualityReviewRevision, attempt, maxAttempts, err,
					allowBoundedAcceptance,
				)
				if handled {
					if terminal && fallback.GenerationControl != nil && !fallback.GenerationControl.Paused {
						prepared, prepareErr := chapters.PrepareChapterForQualityReview(attemptCtx, chapter.ID)
						if prepareErr != nil {
							return nil, nil, errors.Join(err, fmt.Errorf(
								"restore reviewed chapter after bounded rewrite failure: %w", prepareErr,
							))
						}
						chapter = prepared
					}
					if saveErr := quality.saveRewriteFailureProgress(attemptCtx, chapter.ID, persisted, fallback); saveErr != nil {
						if terminal && fallback.GenerationControl != nil && !fallback.GenerationControl.Paused {
							if rollbackErr := chapters.RollbackUnreviewedDraftSettlement(
								attemptCtx, chapter.ID, persisted.ChapterVersion,
							); rollbackErr != nil {
								saveErr = errors.Join(saveErr, fmt.Errorf(
									"rollback restored chapter settlement: %w", rollbackErr,
								))
							}
						}
						return nil, nil, errors.Join(err, fmt.Errorf(
							"persist bounded quality rewrite failure: %w", saveErr,
						))
					}
					latest, getErr := chapters.Get(attemptCtx, chapter.ID)
					if getErr != nil {
						return nil, nil, errors.Join(err, fmt.Errorf(
							"reload bounded quality fallback chapter: %w", getErr,
						))
					}
					chapter, report = latest, fallback
					if terminal && allowBoundedAcceptance {
						selected, selectedReport, _, selectErr := chapters.RestoreBestReviewedQualityDraft(
							attemptCtx, chapter, report, maxAttempts,
						)
						if selectErr != nil {
							return selected, selectedReport, fmt.Errorf(
								"select best reviewed chapter after bounded rewrite failure: %w", selectErr,
							)
						}
						return selected, selectedReport, nil
					}
					continue
				}
				if isChapterQualityAttemptExhaustion(err) {
					failed, saveErr := saveChapterQualityAttemptFailure(
						attemptCtx, quality, chapter, attempt, maxAttempts,
						"rewrite_failed", chapterQualityAttemptExhaustionSummary(err),
					)
					if saveErr != nil {
						return chapter, nil, errors.Join(err, fmt.Errorf(
							"persist exhausted chapter candidate attempt: %w", saveErr,
						))
					}
					report = failed
					if attempt < maxAttempts {
						report = nil
						continue
					}
					return chapter, failed, NonRetryableTaskError(err)
				}
			}
			return nil, nil, err
		}
		acceptedAfterLimit := false
		pausedAfterLimit := false
		for reviewCycle := 1; reviewCycle <= maxChapterQualityReviewCycles; reviewCycle++ {
			// Settle content-derived state before review so the logic reviewer sees
			// the same character, foreshadowing, and volume memory that later
			// chapters will consume. Every failed review is rolled back before a
			// bounded re-check of this exact prose version.
			if chapter, err = chapters.PrepareChapterForQualityReview(attemptCtx, chapter.ID); err != nil {
				return nil, nil, fmt.Errorf("prepare chapter for quality review: %w", err)
			}

			report, err = quality.runFullCheck(attemptCtx, chapter.ID, func(evaluated *models.QualityReport) {
				acceptedAfterLimit, pausedAfterLimit = chapterQualityFinalAttemptDispositionWithPolicy(
					evaluated, attempt, maxAttempts, allowBoundedAcceptance,
				)
				evaluated.GenerationControl = &models.QualityGenerationControl{
					AttemptCount:      attempt,
					MaxAttempts:       maxAttempts,
					State:             qualityControlState(evaluated.Pass, acceptedAfterLimit, pausedAfterLimit),
					Paused:            pausedAfterLimit,
					RecommendedAction: qualityControlAction(evaluated.Pass, acceptedAfterLimit, pausedAfterLimit),
					LastIssues:        summarizeQualityIssues(evaluated.Issues, 5),
				}
			})
			if timeoutErr := chapterQualityModelCycleTimeoutError(ctx, err); timeoutErr != nil {
				recoveryCtx, recoveryCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
				rollbackErr := chapters.RollbackUnreviewedDraftSettlement(
					recoveryCtx, chapter.ID, chapter.Version,
				)
				recoveryCancel()
				if rollbackErr != nil {
					timeoutErr = errors.Join(timeoutErr, fmt.Errorf(
						"rollback timed-out chapter settlement: %w", rollbackErr,
					))
				}
				return chapter, nil, NonRetryableTaskError(timeoutErr)
			}
			if err == nil {
				break
			}
			if rollbackErr := chapters.RollbackUnreviewedDraftSettlement(
				attemptCtx, chapter.ID, chapter.Version,
			); rollbackErr != nil {
				return nil, nil, errors.Join(err, fmt.Errorf("rollback unreviewed chapter settlement: %w", rollbackErr))
			}
			if !errors.Is(err, ErrQualityReviewIncomplete) {
				return nil, nil, err
			}
			if reviewCycle == maxChapterQualityReviewCycles {
				return chapter, nil, NonRetryableTaskError(fmt.Errorf(
					"quality review exhausted %d bounded cycles for writer attempt %d: %w",
					maxChapterQualityReviewCycles, attempt, err,
				))
			}
			report = nil
		}
		if attempt == maxAttempts && !report.Pass && allowBoundedAcceptance {
			selected, selectedReport, restored, selectErr := chapters.RestoreBestReviewedQualityDraft(
				attemptCtx, chapter, report, maxAttempts,
			)
			if selectErr != nil {
				return selected, selectedReport, fmt.Errorf(
					"select best reviewed chapter at bounded quality limit: %w", selectErr,
				)
			}
			if restored {
				chapter, report = selected, selectedReport
				acceptedAfterLimit = report.GenerationControl != nil &&
					report.GenerationControl.State == "accepted_after_limit"
				pausedAfterLimit = report.GenerationControl != nil && report.GenerationControl.Paused
			}
		}

		if !report.Pass && !acceptedAfterLimit {
			if err := chapters.RollbackFailedDraftSettlement(
				attemptCtx, chapter.ID, chapter.Version,
			); err != nil {
				return nil, nil, fmt.Errorf("rollback failed chapter settlement before retry: %w", err)
			}
		}

		if report.Pass || acceptedAfterLimit {
			latest, getErr := chapters.Get(attemptCtx, chapter.ID)
			if getErr != nil {
				return nil, nil, fmt.Errorf("reload chapter after quality review: %w", getErr)
			}
			if latest == nil {
				return nil, nil, errors.New("chapter disappeared after quality review")
			}
			chapter = latest
			return chapter, report, nil
		}
		if pausedAfterLimit {
			latest, getErr := chapters.Get(attemptCtx, chapter.ID)
			if getErr != nil {
				return nil, nil, fmt.Errorf("reload chapter after terminal quality block: %w", getErr)
			}
			if latest == nil {
				return nil, nil, errors.New("chapter disappeared after terminal quality block")
			}
			return latest, report, nil
		}
	}

	return chapter, report, nil
}

func isChapterQualityCandidateExhaustion(err error) bool {
	return errors.Is(err, errMimoSegmentCandidateExhausted) ||
		errors.Is(err, errChapterLengthCandidateExhausted)
}

func isChapterQualityAttemptExhaustion(err error) bool {
	return isChapterQualityCandidateExhaustion(err) ||
		errors.Is(err, errTargetedQualityRevisionNotApplicable) ||
		gateway.IsProviderFailoverExhausted(err) ||
		gateway.IsProviderHealthCooldown(err)
}

func chapterQualityAttemptExhaustionSummary(err error) string {
	if gateway.IsProviderFailoverExhausted(err) || gateway.IsProviderHealthCooldown(err) {
		return "active quality model sequence exhausted all bounded provider candidates or cooldown slots"
	}
	if errors.Is(err, errTargetedQualityRevisionNotApplicable) {
		return "constrained quality editor did not produce an applicable safe candidate"
	}
	return "chapter candidate exhausted bounded generation attempts"
}

func chapterQualityAttemptFailureState(state string) bool {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "review_failed", "rewrite_failed":
		return true
	default:
		return false
	}
}

func saveChapterQualityAttemptFailure(
	ctx context.Context,
	quality *QualityService,
	chapter *models.Chapter,
	attempt, maxAttempts int,
	state, lastIssue string,
) (*models.QualityReport, error) {
	if quality == nil || chapter == nil || attempt < 1 || maxAttempts < 1 || attempt > maxAttempts {
		return nil, errors.New("invalid chapter quality failure checkpoint")
	}
	if !chapterQualityAttemptFailureState(state) {
		return nil, errors.New("invalid chapter quality failure state")
	}
	terminal := attempt == maxAttempts
	report := &models.QualityReport{
		PolicyVersion:  CurrentShortTermQualityPolicyVersion,
		ChapterVersion: chapter.Version,
		GenerationControl: &models.QualityGenerationControl{
			AttemptCount: attempt,
			MaxAttempts:  maxAttempts,
			State:        state,
			Paused:       terminal,
			RecommendedAction: func() string {
				if terminal {
					return "manual_edit_required"
				}
				return "retry_with_next_quality_model"
			}(),
			LastIssues: []string{strings.TrimSpace(lastIssue)},
		},
	}
	if err := quality.SaveReport(ctx, chapter.ID, report); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(report)
	if err != nil {
		return nil, err
	}
	chapter.QualityReport = raw
	return report, nil
}

func boundedQualityRewriteFailureDisposition(
	report *models.QualityReport,
	chapterVersion int,
	qualityReviewRevision int64,
	attempt, maxAttempts int,
	rewriteErr error,
	allowBoundedAcceptance bool,
) (fallback *models.QualityReport, terminal, handled bool) {
	if !isChapterQualityCandidateExhaustion(rewriteErr) ||
		!qualityReportReviewedForVersionAtRevision(
			report, chapterVersion, qualityReviewRevision,
		) || report.Pass ||
		attempt < 2 || maxAttempts < 2 || attempt > maxAttempts {
		return nil, false, false
	}
	previousAttempt := 1
	if report.GenerationControl != nil && report.GenerationControl.AttemptCount > 0 {
		previousAttempt = report.GenerationControl.AttemptCount
	}
	if attempt != previousAttempt+1 {
		return nil, false, false
	}

	candidate := *report
	terminal = attempt == maxAttempts
	acceptedAfterLimit := false
	pausedAfterLimit := false
	if terminal {
		acceptedAfterLimit, pausedAfterLimit = chapterQualityFinalAttemptDispositionWithPolicy(
			&candidate, attempt, maxAttempts, allowBoundedAcceptance,
		)
	}
	candidate.GenerationControl = &models.QualityGenerationControl{
		AttemptCount:      attempt,
		MaxAttempts:       maxAttempts,
		State:             qualityControlState(false, acceptedAfterLimit, pausedAfterLimit),
		Paused:            pausedAfterLimit,
		RecommendedAction: qualityControlAction(false, acceptedAfterLimit, pausedAfterLimit),
		LastIssues:        summarizeQualityIssues(candidate.Issues, 5),
	}
	return &candidate, terminal, true
}

func configuredGenerationAttempts(fallback int, configured ...int) int {
	for _, value := range configured {
		if value >= minGenerationAttempts && value <= maxGenerationAttempts {
			return value
		}
	}
	return fallback
}

func summarizeQualityIssues(issues []models.QualityIssue, limit int) []string {
	if limit <= 0 {
		limit = 5
	}
	out := make([]string, 0, min(limit, len(issues)))
	for _, issue := range prioritizedQualityIssues(issues) {
		if !qualityIssueRequiresProseRewrite(issue) {
			continue
		}
		desc := strings.TrimSpace(issue.Message)
		if desc == "" {
			desc = strings.TrimSpace(issue.Suggestion)
		}
		if desc == "" {
			continue
		}
		out = append(out, desc)
		if len(out) >= limit {
			break
		}
	}
	return out
}

func chapterQualityFinalAttemptDisposition(
	report *models.QualityReport,
	attempt, maxAttempts int,
) (acceptedAfterLimit, pausedAfterLimit bool) {
	return chapterQualityFinalAttemptDispositionWithPolicy(report, attempt, maxAttempts, true)
}

func chapterQualityFinalAttemptDispositionWithPolicy(
	report *models.QualityReport,
	attempt, maxAttempts int,
	allowBoundedAcceptance bool,
) (acceptedAfterLimit, pausedAfterLimit bool) {
	if report == nil || report.Pass || maxAttempts < 1 || attempt != maxAttempts {
		return false, false
	}
	if !allowBoundedAcceptance {
		return false, true
	}
	candidate := *report
	candidate.GenerationControl = &models.QualityGenerationControl{
		AttemptCount: attempt,
		MaxAttempts:  maxAttempts,
		State:        "accepted_after_limit",
	}
	if models.ShortTermQualityReportPassesFinalizationAtRevision(
		&candidate, candidate.ChapterVersion, candidate.QualityReviewRevision,
	) {
		return true, false
	}
	return false, true
}

func qualityControlState(passed, acceptedAfterLimit, pausedAfterLimit bool) string {
	if passed {
		return "passed"
	}
	if acceptedAfterLimit {
		return "accepted_after_limit"
	}
	if pausedAfterLimit {
		return "paused"
	}
	return "retrying"
}

func qualityControlAction(passed, acceptedAfterLimit, pausedAfterLimit bool) string {
	if passed {
		return "chapter_review"
	}
	if acceptedAfterLimit {
		return "volume_end_sentence_cleanup"
	}
	if pausedAfterLimit {
		return "manual_edit"
	}
	return "auto_retry"
}
