package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
	"github.com/novelbuilder/backend/internal/services"
	"go.uber.org/zap"
)

type agentSessionRecord struct {
	ProjectID    string
	TaskType     string
	Status       string
	ErrorMessage string
	Input        json.RawMessage
	Result       json.RawMessage
}

var allowedAgentErrorCodes = map[string]struct{}{
	"":                           {},
	"llm_provider_configuration": {},
	"llm_provider_temporary":     {},
	"llm_provider_request":       {},
	"llm_semantic_output":        {},
}

func validateAgentErrorMetadata(errorCode string, providerStatus int) error {
	errorCode = strings.TrimSpace(errorCode)
	if _, ok := allowedAgentErrorCodes[errorCode]; !ok {
		return fmt.Errorf("sidecar returned unsupported agent error code %q", errorCode)
	}
	if errorCode == "" || errorCode == "llm_semantic_output" {
		if providerStatus != 0 {
			return fmt.Errorf("agent error code %q cannot include provider status %d", errorCode, providerStatus)
		}
		return nil
	}
	if providerStatus < 400 || providerStatus > 599 {
		return fmt.Errorf("agent provider status %d is outside 400..599", providerStatus)
	}
	return nil
}

func validateAgentRetryMetadata(
	errorCode string,
	providerStatus int,
	retryAfterSeconds float64,
	preserveTaskAttempt bool,
) error {
	if err := validateAgentErrorMetadata(errorCode, providerStatus); err != nil {
		return err
	}
	if math.IsNaN(retryAfterSeconds) || math.IsInf(retryAfterSeconds, 0) ||
		retryAfterSeconds < 0 || retryAfterSeconds > 86_400 {
		return fmt.Errorf("agent retry delay %v is outside 0..86400 seconds", retryAfterSeconds)
	}
	if retryAfterSeconds == 0 && !preserveTaskAttempt {
		return nil
	}
	if !strings.HasPrefix(strings.TrimSpace(errorCode), "llm_provider_") {
		return fmt.Errorf("agent error code %q cannot include provider retry metadata", errorCode)
	}
	if preserveTaskAttempt && retryAfterSeconds <= 0 {
		return errors.New("agent preserve_task_attempt requires a positive retry_after_seconds")
	}
	return nil
}

func hasAgentErrorMetadata(
	errorCode string,
	providerStatus int,
	retryAfterSeconds float64,
	preserveTaskAttempt bool,
) bool {
	return strings.TrimSpace(errorCode) != "" || providerStatus != 0 ||
		retryAfterSeconds != 0 || preserveTaskAttempt
}

func validateAgentStatusErrorMetadata(
	status string,
	errorCode string,
	providerStatus int,
	retryAfterSeconds float64,
	preserveTaskAttempt bool,
) error {
	if err := validateAgentRetryMetadata(
		errorCode, providerStatus, retryAfterSeconds, preserveTaskAttempt,
	); err != nil {
		return err
	}
	if strings.TrimSpace(status) != "error" && hasAgentErrorMetadata(
		errorCode, providerStatus, retryAfterSeconds, preserveTaskAttempt,
	) {
		return fmt.Errorf("agent status %q cannot include terminal error metadata", status)
	}
	return nil
}

const (
	agentSessionSyncingStatus    = "syncing"
	agentSessionSyncLeaseTimeout = 2 * time.Minute
	agentSessionSyncHeartbeat    = 20 * time.Second
	agentSessionFinalizeTimeout  = 2 * time.Hour
)

func (h *Handler) prepareAgentChapterQualityRequest(
	ctx context.Context,
	chapter *models.Chapter,
	preferredProfileID string,
) (context.Context, models.GenerateChapterRequest, error) {
	if h == nil || h.projects == nil || chapter == nil {
		return ctx, models.GenerateChapterRequest{}, errors.New("agent chapter quality request is missing its handler or chapter")
	}
	ctx, settings, err := services.EnsureProjectGenerationSettings(
		ctx, h.projects.DB(), chapter.ProjectID,
	)
	if err != nil {
		return ctx, models.GenerateChapterRequest{}, fmt.Errorf("load agent chapter generation settings: %w", err)
	}
	config, err := h.resolveAgentLLMConfigWithPreferredProfile(
		ctx, "writer", chapter.ProjectID, strings.TrimSpace(preferredProfileID),
	)
	if err != nil {
		return ctx, models.GenerateChapterRequest{}, fmt.Errorf("resolve agent writer quality model: %w", err)
	}
	config = services.LLMConfigWithProjectGenerationSettings(config, settings)
	config = injectTaskSession(
		config,
		taskSessionID("agent_chapter_quality", chapter.ProjectID, &chapter.ChapterNum, "finalize"),
	)
	return ctx, models.GenerateChapterRequest{
		ChapterNum: chapter.ChapterNum,
		LLMConfig:  config,
	}, nil
}

func agentChapterQualityMayNeedWriterRoute(chapter *models.Chapter) bool {
	report, current := services.CurrentChapterQualityReport(chapter)
	if !current || report == nil {
		// Older agent checkpoints may not carry the current evidence revision, but
		// a durable paused marker is still authoritative and must not trigger a
		// fresh writer lookup or reopen the bounded cycle.
		if chapter != nil && len(chapter.QualityReport) > 0 {
			var persisted models.QualityReport
			if json.Unmarshal(chapter.QualityReport, &persisted) == nil &&
				persisted.GenerationControl != nil &&
				(persisted.GenerationControl.Paused || strings.EqualFold(
					strings.TrimSpace(persisted.GenerationControl.State), "paused",
				)) {
				return false
			}
		}
		return true
	}
	if models.ShortTermQualityReportPassesFinalizationAtRevision(
		report, chapter.Version, chapter.QualityReviewRevision,
	) {
		return false
	}
	control := report.GenerationControl
	return control == nil || (!control.Paused &&
		!strings.EqualFold(strings.TrimSpace(control.State), "paused"))
}

func (h *Handler) finalizeAgentChapter(
	ctx context.Context, chapter *models.Chapter, preferredProfileID string,
) error {
	if chapter == nil {
		return errors.New("agent chapter is missing")
	}
	queueLongReview := func(chapterID string) error {
		if err := services.CheckAgentSessionExecutionLease(ctx, h.projects.DB(), chapter.ProjectID); err != nil {
			return err
		}
		state := h.queueLongTermReviewAfterChapter(ctx, chapterID)
		if state == "queue_failed" || state == "inspection_failed" {
			return fmt.Errorf("agent chapter approved but long-term review checkpoint %s", state)
		}
		return nil
	}
	// A crash may occur after approval but before the session row records the
	// persisted flag. Approval alone is not enough: post-processing owns the
	// canonical summaries, story-state settlement, and accepted-memory refresh.
	// Resume that durable work before allowing a later chapter or review to see
	// this chapter as complete.
	if chapter.Status == "approved" {
		if chapter.PostProcessStatus != "completed" {
			if err := h.chapters.FinalizeChapter(ctx, chapter.ID); err != nil {
				return fmt.Errorf("finalize approved agent chapter recovery: %w", err)
			}
			refreshed, err := h.chapters.Get(ctx, chapter.ID)
			if err != nil {
				return fmt.Errorf("reload finalized approved agent chapter: %w", err)
			}
			if refreshed == nil {
				return errors.New("finalized approved agent chapter disappeared")
			}
			chapter = refreshed
		}
		if chapter.Status != "approved" || chapter.PostProcessStatus != "completed" {
			return fmt.Errorf(
				"approved agent chapter %d is not fully settled (status=%q post_process_status=%q)",
				chapter.ChapterNum, chapter.Status, chapter.PostProcessStatus,
			)
		}
		return queueLongReview(chapter.ID)
	}
	if chapter.Status == "pending_review" {
		return nil
	}
	request := models.GenerateChapterRequest{ChapterNum: chapter.ChapterNum}
	if agentChapterQualityMayNeedWriterRoute(chapter) {
		var prepareErr error
		ctx, request, prepareErr = h.prepareAgentChapterQualityRequest(
			ctx, chapter, preferredProfileID,
		)
		if prepareErr != nil {
			return prepareErr
		}
	}
	reviewed, report, err := services.GenerateOrResumeChapterWithQualityRetries(
		ctx, h.chapters, h.quality, chapter.ProjectID, chapter.ChapterNum, request,
	)
	if err != nil {
		return fmt.Errorf("run unified agent chapter quality gate: %w", err)
	}
	if reviewed != nil && reviewed.Status == "approved" {
		return queueLongReview(reviewed.ID)
	}
	if reviewed == nil {
		return errors.New("unified agent quality gate returned no chapter")
	}
	if report == nil || !models.ShortTermQualityReportPassesFinalizationAtRevision(
		report, reviewed.Version, reviewed.QualityReviewRevision,
	) {
		return errors.New("agent chapter did not pass the unified four-role quality gate")
	}
	if err := h.chapters.AutoApprove(
		ctx, reviewed.ID, "auto-approved after passing unified agent quality gate",
	); err != nil {
		return err
	}
	latest, err := h.chapters.Get(ctx, reviewed.ID)
	if err != nil {
		return err
	}
	if latest != nil && latest.Status == "approved" {
		return queueLongReview(latest.ID)
	}
	return nil
}

func (h *Handler) acknowledgePersistedBatchChapter(
	ctx context.Context,
	batchID string,
	projectID string,
	chapterNum int,
	chapterID string,
) error {
	chapter, err := h.chapters.Get(ctx, chapterID)
	if err != nil {
		return fmt.Errorf("load canonical chapter for acknowledgement: %w", err)
	}
	if chapter == nil {
		return errors.New("canonical chapter for acknowledgement is missing")
	}
	if chapter.ProjectID != projectID {
		return fmt.Errorf("canonical chapter belongs to project %s, not batch project %s", chapter.ProjectID, projectID)
	}
	if chapter.ChapterNum != chapterNum {
		return fmt.Errorf("canonical chapter number %d does not match batch chapter %d", chapter.ChapterNum, chapterNum)
	}
	if chapter.Status != "approved" {
		return fmt.Errorf("canonical chapter %d is %q, not approved", chapterNum, chapter.Status)
	}
	if chapter.PostProcessStatus != "completed" {
		return fmt.Errorf(
			"canonical chapter %d is approved but post-processing is %q, not completed",
			chapterNum, chapter.PostProcessStatus,
		)
	}
	if strings.TrimSpace(chapter.Content) == "" || strings.TrimSpace(chapter.Summary) == "" {
		return fmt.Errorf("canonical chapter %d lacks content or summary", chapterNum)
	}
	return h.sidecar.AcknowledgeBatchChapter(
		ctx, batchID, projectID, chapterNum, chapter.Content, chapter.Summary,
	)
}

func (h *Handler) loadAgentSessionRecord(ctx context.Context, sessionID string) (*agentSessionRecord, error) {
	var record agentSessionRecord
	var input []byte
	var result []byte
	err := h.projects.DB().QueryRow(ctx,
		`SELECT project_id, task_type, status, COALESCE(error_msg, ''),
		        COALESCE(input_params, '{}'), COALESCE(result, '{}')
		 FROM agent_sessions WHERE id=$1`, sessionID).
		Scan(&record.ProjectID, &record.TaskType, &record.Status, &record.ErrorMessage, &input, &result)
	if errors.Is(err, database.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	record.Input = append(json.RawMessage(nil), input...)
	record.Result = append(json.RawMessage(nil), result...)
	return &record, nil
}

func (h *Handler) saveAgentSessionState(
	ctx context.Context,
	sessionID, status, errorMessage string,
	result interface{},
	qualityScore float64,
	expectedStatus ...string,
) error {
	return h.saveAgentSessionStateWithLease(
		ctx, sessionID, status, errorMessage, result, qualityScore, "", expectedStatus...,
	)
}

func (h *Handler) saveAgentSessionStateWithLease(
	ctx context.Context,
	sessionID, status, errorMessage string,
	result interface{},
	qualityScore float64,
	syncToken string,
	expectedStatus ...string,
) error {
	var resultJSON interface{}
	if result != nil {
		raw, err := json.Marshal(result)
		if err != nil {
			return err
		}
		resultJSON = raw
	}
	query := `UPDATE agent_sessions
			 SET status=$2, result=$3, error_msg=$4, quality_score=$5,
			     sync_token=NULL, updated_at=NOW()
			 WHERE id=$1`
	args := []interface{}{sessionID, status, resultJSON, errorMessage, qualityScore}
	if len(expectedStatus) > 0 {
		query += ` AND status=$6`
		args = append(args, expectedStatus[0])
		if syncToken != "" {
			query += ` AND sync_token=$7`
			args = append(args, syncToken)
		}
	} else {
		// A slow earlier poll must not downgrade a terminal result committed by
		// a newer poll, overwrite cancellation, or steal finalization ownership.
		query += ` AND status NOT IN ($6,'done','error','cancel_requested')`
		args = append(args, agentSessionSyncingStatus)
	}
	tag, err := h.projects.DB().Exec(ctx,
		query, args...)
	if err != nil {
		return err
	}
	if len(expectedStatus) > 0 && tag.RowsAffected() == 0 {
		return fmt.Errorf("agent session %s changed while finalizing", sessionID)
	}
	return nil
}

func (h *Handler) claimAgentSessionSync(ctx context.Context, sessionID string) (string, bool, error) {
	tx, err := h.projects.DB().Begin(ctx)
	if err != nil {
		return "", false, err
	}
	defer tx.Rollback(ctx)
	var projectID, taskType string
	if err := tx.QueryRow(ctx,
		`SELECT project_id, task_type FROM agent_sessions WHERE id=$1`, sessionID,
	).Scan(&projectID, &taskType); err != nil {
		return "", false, err
	}
	var projectStatus string
	if err := tx.QueryRow(ctx,
		`SELECT status FROM projects WHERE id=$1 FOR UPDATE`, projectID,
	).Scan(&projectStatus); err != nil {
		return "", false, err
	}
	allowedProjectState := projectStatus == "active" ||
		(projectStatus == "draft" && !isDurableAgentWriter(taskType))
	if !allowedProjectState {
		if _, updateErr := tx.Exec(ctx,
			`UPDATE agent_sessions
			 SET status='error', sync_token=NULL,
			     error_msg='project is not active; agent session finalization cancelled', updated_at=NOW()
			 WHERE id=$1 AND project_id=$2
			   AND status IN ('starting','queued','running','syncing')`, sessionID, projectID); updateErr != nil {
			return "", false, updateErr
		}
		if err := tx.Commit(ctx); err != nil {
			return "", false, err
		}
		return "", false, errAgentProjectNotActive
	}
	syncToken := uuid.NewString()
	tag, err := tx.Exec(ctx,
		`UPDATE agent_sessions SET status=$2, sync_token=$4, error_msg='', updated_at=NOW()
		 WHERE id=$1 AND project_id=$3 AND status IN ('starting','queued','running')`,
		sessionID, agentSessionSyncingStatus, projectID, syncToken)
	if err != nil {
		return "", false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", false, err
	}
	if tag.RowsAffected() != 1 {
		return "", false, nil
	}
	return syncToken, true, nil
}

func (h *Handler) startAgentSessionSyncHeartbeat(
	sessionID string,
	syncToken string,
	onLeaseLost context.CancelFunc,
) func() {
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(agentSessionSyncHeartbeat)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				tag, err := h.projects.DB().Exec(ctx,
					`UPDATE agent_sessions SET updated_at=NOW()
						 WHERE id=$1 AND status=$2 AND sync_token=$3`,
					sessionID, agentSessionSyncingStatus, syncToken)
				cancel()
				if err != nil {
					h.logger.Warn("agent session sync heartbeat failed",
						zap.String("session_id", sessionID), zap.Error(err))
					continue
				}
				if tag.RowsAffected() == 0 {
					h.logger.Info("agent session sync lease lost",
						zap.String("session_id", sessionID))
					if onLeaseLost != nil {
						onLeaseLost()
					}
					return
				}
			}
		}
	}()
	return func() {
		close(stop)
		<-done
	}
}

func agentSessionSaveContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx != nil && ctx.Err() == nil {
		return context.WithTimeout(ctx, 10*time.Second)
	}
	return context.WithTimeout(context.Background(), 10*time.Second)
}

func (h *Handler) syncAgentSessionStatus(
	ctx context.Context,
	sessionID string,
	status *models.AgentSessionStatus,
) (*models.AgentSessionStatus, error) {
	if status == nil {
		return nil, errors.New("sidecar returned an empty agent status")
	}
	record, err := h.loadAgentSessionRecord(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if record == nil {
		return nil, errors.New("agent session mapping not found")
	}
	if durable, terminal, err := durableAgentSessionStatus(sessionID, record); err != nil {
		return nil, err
	} else if terminal {
		return durable, nil
	}
	status.SessionID = sessionID
	if err := validateAgentStatusErrorMetadata(
		status.Status, status.ErrorCode, status.ProviderStatus,
		status.RetryAfterSeconds, status.PreserveTaskAttempt,
	); err != nil {
		return nil, err
	}
	claimedSync := false
	syncToken := ""
	stopHeartbeat := func() {}
	workCtx := ctx
	if status.Status == "done" && record.TaskType == "generate_chapter" {
		var previous models.AgentResult
		if err := json.Unmarshal(record.Result, &previous); err != nil {
			return nil, fmt.Errorf("decode persisted agent session result: %w", err)
		}
		if previous.Persisted {
			if status.Result == nil {
				status.Result = &previous
			} else {
				status.Result.ChapterID = previous.ChapterID
				status.Result.Persisted = true
			}
		}
		needsFinalization := !previous.Persisted
		if needsFinalization {
			syncToken, claimedSync, err = h.claimAgentSessionSync(ctx, sessionID)
			if err != nil {
				return nil, err
			}
			if !claimedSync {
				// Another poller owns the durable quality gate. Do not expose the
				// sidecar's raw result as complete until that owner commits it.
				status.Status = "running"
				status.Error = ""
				status.ErrorCode = ""
				status.ProviderStatus = 0
				status.RetryAfterSeconds = 0
				status.PreserveTaskAttempt = false
				status.Result = nil
				return status, nil
			}
			var cancelWork context.CancelFunc
			workCtx, cancelWork = context.WithTimeout(context.Background(), agentSessionFinalizeTimeout)
			defer cancelWork()
			workCtx = services.WithAgentSessionExecutionLease(workCtx, record.ProjectID, sessionID, syncToken)
			stopHeartbeat = h.startAgentSessionSyncHeartbeat(sessionID, syncToken, cancelWork)
			defer stopHeartbeat()
		}
		var input models.AgentRunRequest
		if err := json.Unmarshal(record.Input, &input); err != nil {
			return nil, fmt.Errorf("decode agent session input: %w", err)
		}
		if input.GenerationSettings != nil {
			workCtx = services.WithProjectGenerationSettingsForProject(
				workCtx, record.ProjectID, *input.GenerationSettings,
			)
		}
		if input.ChapterNum == nil || status.Result == nil {
			status.Status = "error"
			status.Error = "completed chapter agent session has no chapter result"
		} else if !status.Result.Persisted {
			chapter, persistErr := h.chapters.PersistAgentChapterResult(
				workCtx, record.ProjectID, sessionID, *input.ChapterNum,
				input.MinQuality, *status.Result,
			)
			if persistErr != nil {
				status.Status = "error"
				status.Error = "persist accepted agent chapter: " + persistErr.Error()
			} else {
				if approveErr := h.finalizeAgentChapter(workCtx, chapter, input.LLMProfileID); approveErr != nil {
					status.Status = "error"
					status.Error = "finalize accepted agent chapter: " + approveErr.Error()
				} else {
					status.Result.ChapterID = chapter.ID
					status.Result.Persisted = true
				}
			}
		}
	}
	qualityScore := 0.0
	if status.Result != nil {
		qualityScore = status.Result.QualityScore
	}
	var resultToSave interface{} = status.Result
	if status.Status == "error" {
		resultToSave = nil
	}
	var errorMetadata interface{}
	if status.Status == "error" && hasAgentErrorMetadata(
		status.ErrorCode, status.ProviderStatus,
		status.RetryAfterSeconds, status.PreserveTaskAttempt,
	) {
		errorMetadata = &models.AgentSessionStatus{
			ErrorCode:           status.ErrorCode,
			ProviderStatus:      status.ProviderStatus,
			RetryAfterSeconds:   status.RetryAfterSeconds,
			PreserveTaskAttempt: status.PreserveTaskAttempt,
		}
	}
	if status.Result != nil && status.Result.Persisted {
		resultCopy := *status.Result
		resultCopy.FinalText = ""
		resultToSave = &resultCopy
	}
	if errorMetadata != nil {
		resultToSave = errorMetadata
	}
	saveCtx, cancel := agentSessionSaveContext(workCtx)
	defer cancel()
	expected := []string{}
	if claimedSync {
		expected = append(expected, agentSessionSyncingStatus)
	}
	if err := h.saveAgentSessionStateWithLease(
		saveCtx, sessionID, status.Status, status.Error, resultToSave, qualityScore,
		syncToken, expected...,
	); err != nil {
		return nil, err
	}
	return status, nil
}

func sanitizedBatchStatus(status *models.AgentBatchStatus) *models.AgentBatchStatus {
	copyStatus := *status
	copyStatus.Chapters = make(map[string]models.AgentBatchChapterResult, len(status.Chapters))
	for key, chapter := range status.Chapters {
		chapter.FinalText = ""
		copyStatus.Chapters[key] = chapter
	}
	return &copyStatus
}

// batchAgentAcknowledgementPending returns the one chapter that the sidecar is
// currently blocked on. Older persisted chapters remain in each status snapshot
// for observability, but acknowledging them again can race a project stop and
// needlessly issue external requests after the batch has already advanced.
func batchAgentAcknowledgementPending(status *models.AgentBatchStatus) (int, bool) {
	if status == nil || status.Status != "running" || status.AwaitingAck == nil {
		return 0, false
	}
	return *status.AwaitingAck, true
}

func validateBatchAgentStatus(status *models.AgentBatchStatus, input BatchAgentRunHTTPRequest) error {
	if status == nil {
		return errors.New("batch agent status is nil")
	}
	if status.Total != len(input.ChapterNums) {
		return fmt.Errorf("sidecar total %d does not match requested chapter count %d", status.Total, len(input.ChapterNums))
	}
	if status.Completed < 0 || status.Completed > status.Total {
		return fmt.Errorf("sidecar completed count %d is outside 0..%d", status.Completed, status.Total)
	}
	if err := validateAgentStatusErrorMetadata(
		status.Status, status.ErrorCode, status.ProviderStatus,
		status.RetryAfterSeconds, status.PreserveTaskAttempt,
	); err != nil {
		return err
	}
	allowedChapters := make(map[int]struct{}, len(input.ChapterNums))
	for _, chapterNum := range input.ChapterNums {
		allowedChapters[chapterNum] = struct{}{}
	}
	if len(status.Chapters) != status.Completed {
		return fmt.Errorf("sidecar returned %d chapter results for completed count %d", len(status.Chapters), status.Completed)
	}
	for key, chapter := range status.Chapters {
		chapterNum, err := strconv.Atoi(key)
		if err != nil || strconv.Itoa(chapterNum) != key {
			return fmt.Errorf("sidecar returned non-canonical chapter key %q", key)
		}
		if _, ok := allowedChapters[chapterNum]; !ok {
			return fmt.Errorf("sidecar returned chapter %d outside the requested batch", chapterNum)
		}
		if chapter.ChapterNum != chapterNum {
			return fmt.Errorf("sidecar chapter key %d disagrees with result chapter %d", chapterNum, chapter.ChapterNum)
		}
		if err := validateAgentStatusErrorMetadata(
			chapter.Status, chapter.ErrorCode, chapter.ProviderStatus,
			chapter.RetryAfterSeconds, chapter.PreserveTaskAttempt,
		); err != nil {
			return fmt.Errorf("chapter %d: %w", chapterNum, err)
		}
		switch chapter.Status {
		case "done":
			if strings.TrimSpace(chapter.FinalText) == "" {
				return fmt.Errorf("sidecar marked chapter %d done without text", chapterNum)
			}
			if math.IsNaN(chapter.QualityScore) || math.IsInf(chapter.QualityScore, 0) ||
				chapter.QualityScore < 0 || chapter.QualityScore > 1 {
				return fmt.Errorf("sidecar returned invalid quality score for chapter %d", chapterNum)
			}
		case "error":
		default:
			return fmt.Errorf("sidecar returned unsupported status %q for chapter %d", chapter.Status, chapterNum)
		}
	}
	if status.CurrentChapter != nil {
		if _, ok := allowedChapters[*status.CurrentChapter]; !ok {
			return fmt.Errorf("sidecar current chapter %d is outside the requested batch", *status.CurrentChapter)
		}
	}
	if status.AwaitingAck != nil {
		chapter, ok := status.Chapters[strconv.Itoa(*status.AwaitingAck)]
		if !ok || chapter.Status != "done" {
			return fmt.Errorf("sidecar awaiting acknowledgement for an unavailable chapter %d", *status.AwaitingAck)
		}
	}
	switch status.Status {
	case "queued", "running", "done", "error":
	default:
		return fmt.Errorf("sidecar returned unsupported batch status %q", status.Status)
	}
	if status.Status == "done" {
		if status.Completed != status.Total || status.AwaitingAck != nil {
			return errors.New("sidecar marked batch done before all chapters were completed and acknowledged")
		}
		for _, chapterNum := range input.ChapterNums {
			chapter, ok := status.Chapters[strconv.Itoa(chapterNum)]
			if !ok || chapter.Status != "done" {
				return fmt.Errorf("sidecar marked batch done without completed chapter %d", chapterNum)
			}
		}
	}
	return nil
}

func (h *Handler) syncBatchAgentStatus(
	ctx context.Context,
	batchID string,
	status *models.AgentBatchStatus,
) (*models.AgentBatchStatus, error) {
	if status == nil {
		return nil, errors.New("sidecar returned an empty batch status")
	}
	record, err := h.loadAgentSessionRecord(ctx, batchID)
	if err != nil {
		return nil, err
	}
	if record == nil || record.TaskType != "batch_generate_chapter" {
		return nil, errors.New("batch agent session mapping not found")
	}
	if durable, terminal, err := durableAgentBatchStatus(record); err != nil {
		return nil, err
	} else if terminal {
		return durable, nil
	}
	var input BatchAgentRunHTTPRequest
	if err := json.Unmarshal(record.Input, &input); err != nil {
		return nil, fmt.Errorf("decode batch agent session input: %w", err)
	}
	if err := validateBatchAgentStatus(status, input); err != nil {
		h.markAgentSessionMonitorFailed(batchID, "invalid batch agent status: "+err.Error())
		return nil, err
	}
	if input.MinQuality == 0 {
		input.MinQuality = 0.7
	}
	var savedStatus models.AgentBatchStatus
	if err := json.Unmarshal(record.Result, &savedStatus); err != nil {
		return nil, fmt.Errorf("decode persisted batch agent status: %w", err)
	}
	persistedByNum := make(map[int]models.AgentBatchChapterResult, len(savedStatus.Chapters))
	for _, chapter := range savedStatus.Chapters {
		if chapter.ChapterNum > 0 && chapter.Persisted {
			persistedByNum[chapter.ChapterNum] = chapter
		}
	}
	for key, chapter := range status.Chapters {
		if saved, ok := persistedByNum[chapter.ChapterNum]; ok {
			chapter.ChapterID = saved.ChapterID
			chapter.Persisted = true
			status.Chapters[key] = chapter
		}
	}
	awaitingChapter, acknowledgementPending := batchAgentAcknowledgementPending(status)
	// An acknowledgement is an externally visible state transition just like a
	// new chapter write. Claim the sync lease for it too, so cancellation and a
	// competing poller fence it before the sidecar can advance the batch.
	needsSync := acknowledgementPending
	for _, chapter := range status.Chapters {
		if chapter.Status == "done" && !chapter.Persisted {
			needsSync = true
			break
		}
	}
	claimedSync := false
	syncToken := ""
	stopHeartbeat := func() {}
	workCtx := ctx
	if needsSync {
		syncToken, claimedSync, err = h.claimAgentSessionSync(ctx, batchID)
		if err != nil {
			return nil, err
		}
		if !claimedSync {
			status.Status = "running"
			status.Error = ""
			status.ErrorCode = ""
			status.ProviderStatus = 0
			status.RetryAfterSeconds = 0
			status.PreserveTaskAttempt = false
			return status, nil
		}
		var cancelWork context.CancelFunc
		workCtx, cancelWork = context.WithTimeout(context.Background(), agentSessionFinalizeTimeout)
		defer cancelWork()
		workCtx = services.WithAgentSessionExecutionLease(workCtx, record.ProjectID, batchID, syncToken)
		stopHeartbeat = h.startAgentSessionSyncHeartbeat(batchID, syncToken, cancelWork)
		defer stopHeartbeat()
	}
	if input.GenerationSettings != nil {
		workCtx = services.WithProjectGenerationSettingsForProject(
			workCtx, record.ProjectID, *input.GenerationSettings,
		)
	}

	resultByNum := make(map[int]string, len(status.Chapters))
	for key, chapter := range status.Chapters {
		chapterNum := chapter.ChapterNum
		if chapterNum <= 0 {
			continue
		}
		resultByNum[chapterNum] = key
	}
	chapterNums := make([]int, 0, len(resultByNum))
	for chapterNum := range resultByNum {
		chapterNums = append(chapterNums, chapterNum)
	}
	sort.Ints(chapterNums)
	qualityTotal := 0.0
	qualityCount := 0
	for _, chapterNum := range chapterNums {
		key := resultByNum[chapterNum]
		chapterResult := status.Chapters[key]
		if chapterResult.Status != "done" {
			continue
		}
		qualityTotal += chapterResult.QualityScore
		qualityCount++
		if chapterResult.Persisted {
			if !acknowledgementPending || chapterNum != awaitingChapter {
				continue
			}
			if err := services.CheckAgentSessionExecutionLease(workCtx, h.projects.DB(), record.ProjectID); err != nil {
				return nil, err
			}
			if ackErr := h.acknowledgePersistedBatchChapter(
				workCtx, batchID, record.ProjectID, chapterNum, chapterResult.ChapterID,
			); ackErr != nil {
				status.Status = "running"
				status.Error = "acknowledge persisted agent chapter: " + ackErr.Error()
				break
			}
			acknowledgementPending = false
			continue
		}
		result := models.AgentResult{
			FinalText:      chapterResult.FinalText,
			ChapterSummary: chapterResult.ChapterSummary,
			QualityScore:   chapterResult.QualityScore,
			QualityIssues:  chapterResult.QualityIssues,
		}
		chapter, persistErr := h.chapters.PersistAgentChapterResult(
			workCtx, record.ProjectID, batchID, chapterNum, input.MinQuality, result,
		)
		if persistErr != nil {
			chapterResult.Status = "error"
			chapterResult.Error = "persist accepted agent chapter: " + persistErr.Error()
			status.Chapters[key] = chapterResult
			status.Status = "error"
			if strings.TrimSpace(status.Error) == "" {
				status.Error = chapterResult.Error
			}
			break
		}
		if approveErr := h.finalizeAgentChapter(workCtx, chapter, input.LLMProfileID); approveErr != nil {
			chapterResult.Status = "error"
			chapterResult.Error = "finalize accepted agent chapter: " + approveErr.Error()
			status.Chapters[key] = chapterResult
			status.Status = "error"
			if strings.TrimSpace(status.Error) == "" {
				status.Error = chapterResult.Error
			}
			break
		}
		chapterResult.ChapterID = chapter.ID
		chapterResult.Persisted = true
		status.Chapters[key] = chapterResult
		if !acknowledgementPending || chapterNum != awaitingChapter {
			continue
		}
		if err := services.CheckAgentSessionExecutionLease(workCtx, h.projects.DB(), record.ProjectID); err != nil {
			return nil, err
		}
		if ackErr := h.acknowledgePersistedBatchChapter(
			workCtx, batchID, record.ProjectID, chapterNum, chapter.ID,
		); ackErr != nil {
			status.Status = "running"
			status.Error = "acknowledge persisted agent chapter: " + ackErr.Error()
			break
		}
		acknowledgementPending = false
	}
	qualityScore := 0.0
	if qualityCount > 0 {
		qualityScore = qualityTotal / float64(qualityCount)
	}
	saveCtx, cancel := agentSessionSaveContext(workCtx)
	defer cancel()
	expected := []string{}
	if claimedSync {
		expected = append(expected, agentSessionSyncingStatus)
	}
	if err := h.saveAgentSessionStateWithLease(
		saveCtx, batchID, status.Status, status.Error, sanitizedBatchStatus(status), qualityScore,
		syncToken, expected...,
	); err != nil {
		return nil, err
	}
	return status, nil
}
