package services

// This file contains the narrow maintenance path for a manuscript whose
// chapter sequence has already been settled. Ordinary chapter regeneration is
// intentionally unchanged: it rolls back the settlement suffix so later state
// can be replayed in order. A completed-book repair is different. It is only
// allowed when the caller supplies an adjudicated, state-neutral contract, and
// therefore keeps the later prose and settlement rows in place while it
// replaces one chapter version. The model call and all review calls happen
// outside the short mutation transactions.

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/gateway"
	"github.com/novelbuilder/backend/internal/models"
	"github.com/novelbuilder/backend/internal/workflow"
)

var (
	ErrCompletedBookRepairNotApplicable = errors.New("completed-book repair is not applicable")
	ErrCompletedBookRepairQualityFailed = errors.New("completed-book repair did not pass the hard quality gate")
)

const completedBookRepairSnapshotPrefix = "cbr"

type completedBookRepairCandidate struct {
	Content          string
	Title            string
	Summary          string
	GenParams        json.RawMessage
	InputTokens      int
	OutputTokens     int
	OriginalityScore float64
}

type completedBookRepairSnapshot struct {
	ID               string
	ChapterID        string
	ChapterNum       int
	Version          int
	Title            string
	Content          string
	WordCount        int
	Summary          string
	GenParams        json.RawMessage
	QualityReport    json.RawMessage
	OriginalityScore float64
}

// RunCompletedBookRepairWithQualityRetries performs one bounded repair cycle.
// The original version is snapshotted before the first provider call. If all
// writer slots fail, the original prose and report are restored as a new
// version, so a transient/provider outage can never leave a partial draft in
// the completed manuscript.
func (s *ChapterService) RunCompletedBookRepairWithQualityRetries(
	ctx context.Context,
	quality *QualityService,
	chapterID string,
	req models.GenerateChapterRequest,
	contract models.CompletedBookRepairRequest,
	repairID string,
	checkpoint func(*models.Chapter, int) error,
) (*models.Chapter, *models.QualityReport, error) {
	if s == nil || quality == nil || s.ai == nil {
		return nil, nil, fmt.Errorf("%w: chapter and quality services are required", ErrCompletedBookRepairNotApplicable)
	}
	if strings.TrimSpace(chapterID) == "" || strings.TrimSpace(repairID) == "" {
		return nil, nil, fmt.Errorf("%w: chapter and repair ids are required", ErrCompletedBookRepairNotApplicable)
	}
	if err := validateCompletedBookRepairContract(contract); err != nil {
		return nil, nil, err
	}
	chapter, err := s.Get(ctx, chapterID)
	if err != nil {
		return nil, nil, err
	}
	if chapter == nil {
		return nil, nil, database.ErrNoRows
	}
	if err := validateCompletedBookRepairChapter(chapter); err != nil {
		return nil, nil, err
	}
	projectID := chapter.ProjectID
	ctx = gateway.WithoutSession(ctx)
	if err := checkOperationTaskLease(ctx, s.db, projectID); err != nil {
		return nil, nil, err
	}

	// A task retry may enter after the original snapshot was already created.
	snapshotSource := completedBookRepairOriginalSource(repairID)
	original, err := s.ensureCompletedBookRepairSnapshot(ctx, chapter, snapshotSource, repairID)
	if err != nil {
		return nil, nil, err
	}
	if original.ChapterID != chapterID {
		return nil, nil, fmt.Errorf("%w: original snapshot belongs to another chapter", ErrCompletedBookRepairNotApplicable)
	}

	// The configured project policy is the only source of the writer budget. The
	// quality route helper caps it to creative threshold + advanced recovery
	// slots, so a queue retry cannot multiply the cycle.
	ctx = withChapterQualityModelAttemptBudget(ctx, projectID, req.LLMConfig)
	ctx, cancelQualityCycle := withChapterQualityModelCycleTimeout(ctx)
	defer cancelQualityCycle()
	settings := ProjectGenerationSettingsFromContext(ctx)
	maxAttempts := settings.Quality.ChapterFinalAttempts
	if maxAttempts < minGenerationAttempts || maxAttempts > maxGenerationAttempts {
		maxAttempts = maxChapterQualityAttempts
	}

	startAttempt := 1
	targetedRevisionUsed := false
	if marker := completedBookRepairMarker(chapter.GenParams); marker != nil && marker.RepairID == repairID {
		targetedRevisionUsed = marker.TargetedRevisionUsed
		// The candidate was committed before a worker crash. Review it first
		// instead of spending another writer slot.
		if chapter.Version > original.Version {
			startAttempt = marker.Attempt
			if startAttempt < 1 {
				startAttempt = 1
			}
		}
	}
	if startAttempt > maxAttempts {
		return s.restoreCompletedBookRepairOriginal(ctx, chapter, original, repairID, "writer budget already exhausted")
	}

	var lastErr error
	reviewedCandidateVersion := 0
	for attempt := startAttempt; attempt <= maxAttempts; attempt++ {
		if timeoutErr := chapterQualityModelCycleTimeoutError(ctx, nil); timeoutErr != nil {
			lastErr = timeoutErr
			break
		}
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		attemptCtx := withChapterQualityAttempt(ctx, attempt)

		// If the current version is this task's durable candidate, finish its
		// review before generating a replacement. This closes the crash window
		// between the mutation transaction and the task checkpoint.
		current, err := s.Get(ctx, chapterID)
		if err != nil {
			return nil, nil, err
		}
		if completedBookRepairCandidateNeedsReview(
			current, original, repairID, reviewedCandidateVersion,
		) {
			reviewedCandidateVersion = current.Version
			report, reviewErr := quality.RunFullCheck(attemptCtx, chapterID)
			if timeoutErr := chapterQualityModelCycleTimeoutError(ctx, reviewErr); timeoutErr != nil {
				lastErr = timeoutErr
				break
			}
			if reviewErr == nil && completedBookRepairHardPass(current, report) {
				finished, finishErr := s.finalizeCompletedBookRepair(ctx, current, report, repairID)
				if finishErr == nil {
					return finished, report, nil
				}
				lastErr = finishErr
			} else if reviewErr != nil {
				lastErr = reviewErr
			} else {
				lastErr = ErrCompletedBookRepairQualityFailed
			}
			// Paragraph fragmentation and the other deterministic structure blockers
			// are often repairable without asking a stronger writer to invent the
			// chapter again. Spend at most one constrained editor call for the whole
			// maintenance task, then review that exact replacement before consuming
			// another writer slot. The marker is persisted with the replacement so a
			// worker crash cannot reset this bound.
			if reviewErr == nil && !completedBookRepairHardPass(current, report) &&
				!targetedRevisionUsed && qualityReportSupportsTargetedProseRevision(report) {
				revisedCandidate, reviseErr := s.reviseCompletedBookRepairCandidate(
					attemptCtx, quality, current, req, contract, repairID, attempt, report,
				)
				if reviseErr == nil {
					revised, applyErr := s.applyCompletedBookRepair(
						ctx, chapterID, revisedCandidate, contract, repairID, attempt,
					)
					if applyErr == nil {
						if checkpoint != nil {
							if checkpointErr := checkpoint(revised, attempt); checkpointErr != nil {
								return nil, nil, checkpointErr
							}
						}
						// Consume the constrained editor slot only after the candidate
						// was atomically applied. A provider timeout, rejected output,
						// or optimistic-lock failure must leave the slot available for
						// the next bounded quality attempt.
						targetedRevisionUsed = true
						if s.originality != nil {
							if _, auditErr := s.originality.AuditChapter(
								attemptCtx, revised.ID, revised.ProjectID, revised.Content,
							); auditErr != nil {
								lastErr = auditErr
								if attempt == maxAttempts {
									break
								}
								continue
							}
						}
						reviewedCandidateVersion = revised.Version
						revisedReport, revisedReviewErr := quality.RunFullCheck(attemptCtx, revised.ID)
						if timeoutErr := chapterQualityModelCycleTimeoutError(ctx, revisedReviewErr); timeoutErr != nil {
							lastErr = timeoutErr
							break
						}
						if revisedReviewErr == nil && completedBookRepairHardPass(revised, revisedReport) {
							finished, finishErr := s.finalizeCompletedBookRepair(ctx, revised, revisedReport, repairID)
							if finishErr == nil {
								return finished, revisedReport, nil
							}
							lastErr = finishErr
						} else if revisedReviewErr != nil {
							lastErr = revisedReviewErr
						} else {
							lastErr = ErrCompletedBookRepairQualityFailed
						}
					} else {
						lastErr = applyErr
					}
				} else {
					lastErr = reviseErr
				}
			}
			// A failed report belongs to this immutable candidate. The next
			// iteration deliberately regenerates from the original snapshot.
			if attempt == maxAttempts {
				break
			}
			continue
		}

		routedRequest, routeErr := chapterRequestForQualityAttempt(attemptCtx, req)
		if routeErr != nil {
			lastErr = routeErr
			continue
		}
		candidate, candidateErr := s.generateCompletedBookRepairCandidate(
			attemptCtx, original, routedRequest, contract, repairID, attempt,
		)
		if candidateErr != nil {
			lastErr = candidateErr
			if timeoutErr := chapterQualityModelCycleTimeoutError(ctx, candidateErr); timeoutErr != nil {
				lastErr = timeoutErr
				break
			}
			continue
		}
		// The logic contract is a second, independent gate before anything is
		// written. It sees the formal outline, the original chapter context and
		// the state-neutral repair instruction, and rejects a candidate that
		// repairs one event by breaking another.
		outlineEvents, outlineErr := s.loadOutlineEvents(ctx, projectID, original.ChapterNum)
		if outlineErr != nil {
			lastErr = outlineErr
			continue
		}
		if outlineEvents != "" {
			logicRequest := completedBookRepairLogicRequest(routedRequest, contract)
			if logicErr := quality.validateTargetedRevisionLogicContract(
				attemptCtx, candidate.Content, projectID, chapterID, outlineEvents, logicRequest,
			); logicErr != nil {
				lastErr = logicErr
				continue
			}
		}

		updated, applyErr := s.applyCompletedBookRepair(
			ctx, chapterID, candidate, contract, repairID, attempt,
		)
		if applyErr != nil {
			lastErr = applyErr
			continue
		}
		if checkpoint != nil {
			if err := checkpoint(updated, attempt); err != nil {
				return nil, nil, err
			}
		}
		if s.originality != nil {
			if _, auditErr := s.originality.AuditChapter(
				attemptCtx, updated.ID, updated.ProjectID, updated.Content,
			); auditErr != nil {
				lastErr = auditErr
				if attempt == maxAttempts {
					break
				}
				continue
			}
		}
		report, reviewErr := quality.RunFullCheck(attemptCtx, updated.ID)
		reviewedCandidateVersion = updated.Version
		if timeoutErr := chapterQualityModelCycleTimeoutError(ctx, reviewErr); timeoutErr != nil {
			lastErr = timeoutErr
			break
		}
		if reviewErr == nil && completedBookRepairHardPass(updated, report) {
			finished, finishErr := s.finalizeCompletedBookRepair(ctx, updated, report, repairID)
			if finishErr == nil {
				return finished, report, nil
			}
			lastErr = finishErr
		} else if reviewErr != nil {
			lastErr = reviewErr
		} else {
			lastErr = ErrCompletedBookRepairQualityFailed
		}
	}

	restoreCtx := ctx
	restoreCancel := func() {}
	if chapterQualityModelCycleTimedOut(ctx) {
		restoreCtx, restoreCancel = context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	}
	defer restoreCancel()
	restored, restoreReport, restoreErr := s.restoreCompletedBookRepairOriginal(
		restoreCtx, chapter, original, repairID, "all bounded maintenance attempts failed",
	)
	if restoreErr != nil {
		if lastErr != nil {
			return nil, nil, errors.Join(lastErr, restoreErr)
		}
		return nil, nil, restoreErr
	}
	if lastErr == nil {
		lastErr = ErrCompletedBookRepairQualityFailed
	}
	return restored, restoreReport, NonRetryableTaskError(
		fmt.Errorf("%w: %v; original chapter restored", ErrCompletedBookRepairQualityFailed, lastErr),
	)
}

func validateCompletedBookRepairContract(contract models.CompletedBookRepairRequest) error {
	if strings.TrimSpace(contract.Source) == "" || strings.TrimSpace(contract.Reason) == "" {
		return fmt.Errorf("%w: source and reason are required", ErrCompletedBookRepairNotApplicable)
	}
	if strings.TrimSpace(contract.ExpectedAction) == "" {
		return fmt.Errorf("%w: expected_action is required", ErrCompletedBookRepairNotApplicable)
	}
	if !contract.PreserveEndState {
		return fmt.Errorf("%w: preserve_end_state must be true", ErrCompletedBookRepairNotApplicable)
	}
	if utf8.RuneCountInString(contract.Source) > 120 || utf8.RuneCountInString(contract.Reason) > 8_000 || utf8.RuneCountInString(contract.ExpectedAction) > 200 {
		return fmt.Errorf("%w: repair contract exceeds its bounded size", ErrCompletedBookRepairNotApplicable)
	}
	return nil
}

func validateCompletedBookRepairChapter(chapter *models.Chapter) error {
	if chapter == nil || strings.TrimSpace(chapter.ID) == "" {
		return fmt.Errorf("%w: chapter is missing", ErrCompletedBookRepairNotApplicable)
	}
	if chapter.Status != "approved" && chapter.Status != "needs_recheck" {
		return fmt.Errorf("%w: chapter status %q is not a completed manuscript state", ErrCompletedBookRepairNotApplicable, chapter.Status)
	}
	if chapter.PostProcessStatus != "completed" {
		return fmt.Errorf("%w: chapter post-processing is %q", ErrCompletedBookRepairNotApplicable, chapter.PostProcessStatus)
	}
	return nil
}

func completedBookRepairLogicRequest(
	req models.GenerateChapterRequest,
	contract models.CompletedBookRepairRequest,
) models.GenerateChapterRequest {
	parts := make([]string, 0, 2)
	reason := strings.TrimSpace(contract.Reason)
	if reason != "" {
		parts = append(parts, reason)
	}
	// ExpectedAction is an editorial operation (for example, "only repair the
	// adjudicated contract"), not an observable story outcome. Turning it into
	// an H contract makes a correct reviewer prove maintenance metadata with an
	// exact prose quote. The generation prompt already carries this instruction.
	// Keep a distinct original direction for compatibility, but do not duplicate
	// the adjudicated reason when the maintenance driver supplied it verbatim.
	if original := originalChapterContextHint(req.ContextHint); original != "" && original != reason {
		parts = append(parts, original)
	}
	req.ContextHint = strings.Join(parts, "\n")
	return req
}

func completedBookRepairOriginalSource(repairID string) string {
	return completedBookRepairSnapshotKey(repairID) + ":o"
}

func completedBookRepairCandidateSource(repairID string, attempt int) string {
	return fmt.Sprintf("%s:c:%d", completedBookRepairSnapshotKey(repairID), attempt)
}

func completedBookRepairRestoredSource(repairID string) string {
	return completedBookRepairSnapshotKey(repairID) + ":r"
}

// chapter_snapshots.source is varchar(40). Repair IDs are task UUIDs, so the
// descriptive legacy key exceeded that column before the first model call.
// A deterministic 96-bit digest keeps recovery idempotent and leaves room for
// the original/candidate/restored suffixes within the persisted schema.
func completedBookRepairSnapshotKey(repairID string) string {
	digest := sha256.Sum256([]byte(strings.TrimSpace(repairID)))
	return fmt.Sprintf("%s:%x", completedBookRepairSnapshotPrefix, digest[:12])
}

type completedBookRepairMetadata struct {
	RepairID             string `json:"repair_id"`
	Attempt              int    `json:"attempt"`
	TargetedRevisionUsed bool   `json:"targeted_revision_used,omitempty"`
}

func completedBookRepairMarker(raw json.RawMessage) *completedBookRepairMetadata {
	var envelope struct {
		Maintenance *completedBookRepairMetadata `json:"completed_book_repair"`
	}
	if json.Unmarshal(raw, &envelope) != nil || envelope.Maintenance == nil || strings.TrimSpace(envelope.Maintenance.RepairID) == "" {
		return nil
	}
	return envelope.Maintenance
}

func completedBookRepairRevisionRequest(
	req models.GenerateChapterRequest,
	contract models.CompletedBookRepairRequest,
) models.GenerateChapterRequest {
	req = completedBookRepairLogicRequest(req, contract)
	maintenance := fmt.Sprintf(
		"【完成书定向修订边界】只能修复本次硬门禁明确指出的局部段落结构问题（来源：%s；原因：%s；动作：%s）。必须保留原章已经成立的事件、人物知情边界、人物终态、持有物、关系结果、伏笔状态和下章承接；不得新增、删除或重排与该问题无关的事件。",
		strings.TrimSpace(contract.Source), strings.TrimSpace(contract.Reason),
		strings.TrimSpace(contract.ExpectedAction),
	)
	if strings.TrimSpace(req.ContextHint) == "" {
		req.ContextHint = maintenance
	} else {
		req.ContextHint = maintenance + "\n\n" + strings.TrimSpace(req.ContextHint)
	}
	return req
}

func completedBookRepairMetadataJSON(
	raw json.RawMessage,
	repairID string,
	attempt int,
	targetedRevisionUsed bool,
) (json.RawMessage, error) {
	var envelope map[string]any
	if json.Unmarshal(raw, &envelope) != nil || envelope == nil {
		envelope = make(map[string]any)
	}
	envelope["completed_book_repair"] = completedBookRepairMetadata{
		RepairID:             repairID,
		Attempt:              attempt,
		TargetedRevisionUsed: targetedRevisionUsed,
	}
	return json.Marshal(envelope)
}

func completedBookRepairCandidateNeedsReview(
	chapter *models.Chapter,
	original *completedBookRepairSnapshot,
	repairID string,
	reviewedVersion int,
) bool {
	if chapter == nil || original == nil || chapter.Version <= original.Version ||
		chapter.Version == reviewedVersion {
		return false
	}
	marker := completedBookRepairMarker(chapter.GenParams)
	return marker != nil && marker.RepairID == repairID
}

func (s *ChapterService) ensureCompletedBookRepairSnapshot(
	ctx context.Context, chapter *models.Chapter, source, repairID string,
) (*completedBookRepairSnapshot, error) {
	if chapter == nil {
		return nil, database.ErrNoRows
	}
	if err := s.CreateSnapshot(ctx, chapter.ID, source, "original version before completed-book repair "+repairID); err != nil {
		return nil, fmt.Errorf("snapshot original completed chapter: %w", err)
	}
	return s.loadCompletedBookRepairSnapshot(ctx, chapter.ID, source)
}

func (s *ChapterService) loadCompletedBookRepairSnapshot(
	ctx context.Context, chapterID, source string,
) (*completedBookRepairSnapshot, error) {
	var snapshot completedBookRepairSnapshot
	err := s.db.QueryRow(ctx,
		`SELECT snapshot.id,snapshot.chapter_id,chapter.chapter_num,snapshot.version,snapshot.title,
		        snapshot.content,snapshot.word_count,COALESCE(snapshot.summary,''),
		        COALESCE(snapshot.gen_params,'{}'),COALESCE(snapshot.quality_report,'{}'),
		        COALESCE(snapshot.originality_score,0)
		 FROM chapter_snapshots snapshot
		 JOIN chapters chapter ON chapter.id=snapshot.chapter_id
		 WHERE snapshot.chapter_id=$1 AND snapshot.source=$2
		 ORDER BY snapshot.version ASC, snapshot.created_at ASC LIMIT 1`, chapterID, source,
	).Scan(&snapshot.ID, &snapshot.ChapterID, &snapshot.ChapterNum, &snapshot.Version, &snapshot.Title,
		&snapshot.Content, &snapshot.WordCount, &snapshot.Summary,
		rawJSONScanner{dst: &snapshot.GenParams}, rawJSONScanner{dst: &snapshot.QualityReport},
		&snapshot.OriginalityScore)
	if err != nil {
		return nil, fmt.Errorf("load completed-book repair snapshot: %w", err)
	}
	return &snapshot, nil
}

func (s *ChapterService) generateCompletedBookRepairCandidate(
	ctx context.Context,
	original *completedBookRepairSnapshot,
	req models.GenerateChapterRequest,
	contract models.CompletedBookRepairRequest,
	repairID string,
	attempt int,
) (completedBookRepairCandidate, error) {
	if original == nil {
		return completedBookRepairCandidate{}, database.ErrNoRows
	}
	projectID := ""
	if err := s.db.QueryRow(ctx, `SELECT project_id FROM chapters WHERE id=$1`, original.ChapterID).Scan(&projectID); err != nil {
		return completedBookRepairCandidate{}, err
	}
	wordsMin, wordsMax, err := s.resolveChapterWordRange(ctx, projectID, req)
	if err != nil {
		return completedBookRepairCandidate{}, err
	}
	req.ChapterWordsMin, req.ChapterWordsMax = wordsMin, wordsMax
	prompt, err := s.buildChapterPrompt(ctx, projectID, req.ChapterNum, req)
	if err != nil {
		return completedBookRepairCandidate{}, err
	}
	systemPrompt, projectLanguage := prompt.system, prompt.language
	outlineEvents := prompt.outline.events
	maintenanceHint := fmt.Sprintf(
		"【完成书定点维护合同】来源：%s\n只修复以下终审确认问题：%s\n本次动作：%s\n必须保留本章已经成立的时间线、人物知情边界、人物最终位置、持有物、关系结果、伏笔状态和下章承接；不得新增与该问题无关的事件、角色、道具或解释。除终审明确要求的局部纠正外，候选必须是原章的精确维护版，不得重写成另一章。维护任务ID：%s；写作轮次：%d。",
		contract.Source, contract.Reason, contract.ExpectedAction, repairID, attempt,
	)
	if strings.TrimSpace(req.ContextHint) != "" {
		req.ContextHint = maintenanceHint + "\n\n【原始任务方向】\n" + strings.TrimSpace(req.ContextHint)
	} else {
		req.ContextHint = maintenanceHint
	}
	if err := ValidateGenerateChapterRequest(req); err != nil {
		return completedBookRepairCandidate{}, err
	}
	longTermGuidance, guidanceErr := s.currentLongTermRewriteGuidance(ctx, projectID, req.ChapterNum, 8_000)
	if guidanceErr != nil {
		return completedBookRepairCandidate{}, guidanceErr
	}
	if longTermGuidance != "" && !strings.Contains(req.ContextHint, longTermGuidance) {
		req.ContextHint = longTermGuidance + "\n\n" + req.ContextHint
	}
	contractText := buildChapterUserPrompt(projectLanguage, req.ChapterNum, req, outlineEvents, wordsMin, wordsMax)
	draft, err := s.generateChapterProse(
		ctx, "completed_book_repair", systemPrompt, contractText, original.Content,
		wordsMin, wordsMax, req.LLMConfig, outlineEvents,
	)
	if err != nil {
		return completedBookRepairCandidate{}, fmt.Errorf("completed-book repair generation: %w", err)
	}
	content := normalizeGeneratedManuscriptForConstraints(draft.Content, req.ManuscriptConstraints)
	if strings.TrimSpace(content) == "" || strings.TrimSpace(content) == strings.TrimSpace(original.Content) {
		return completedBookRepairCandidate{}, fmt.Errorf("%w: model returned unchanged or empty content", ErrCompletedBookRepairNotApplicable)
	}
	content, extraInput, extraOutput, err := s.ensureCompletedBookRepairWordCount(
		ctx, systemPrompt, content, original.Content, maintenanceHint,
		wordsMin, wordsMax, req.ManuscriptConstraints, req.LLMConfig,
	)
	if err != nil {
		return completedBookRepairCandidate{}, err
	}
	content = normalizeGeneratedManuscriptForConstraints(content, req.ManuscriptConstraints)
	if strings.TrimSpace(content) == "" {
		return completedBookRepairCandidate{}, fmt.Errorf("%w: normalized candidate is empty", ErrCompletedBookRepairNotApplicable)
	}
	metadata, err := buildChapterGenerationMetadata(req, systemPrompt, contractText, draft.ReasoningEffort, draft.SegmentCount)
	if err != nil {
		return completedBookRepairCandidate{}, err
	}
	var envelope map[string]any
	if json.Unmarshal(metadata, &envelope) != nil {
		envelope = map[string]any{}
	}
	envelope["completed_book_repair"] = completedBookRepairMetadata{RepairID: repairID, Attempt: attempt}
	metadata, err = json.Marshal(envelope)
	if err != nil {
		return completedBookRepairCandidate{}, err
	}
	return completedBookRepairCandidate{
		Content: content, Title: original.Title, Summary: summarizeManualChapterContent(content),
		GenParams: metadata, InputTokens: draft.InputTokens + extraInput,
		OutputTokens: draft.OutputTokens + extraOutput,
	}, nil
}

func (s *ChapterService) reviseCompletedBookRepairCandidate(
	ctx context.Context,
	quality *QualityService,
	chapter *models.Chapter,
	req models.GenerateChapterRequest,
	contract models.CompletedBookRepairRequest,
	repairID string,
	attempt int,
	report *models.QualityReport,
) (completedBookRepairCandidate, error) {
	if chapter == nil || quality == nil {
		return completedBookRepairCandidate{}, fmt.Errorf(
			"%w: targeted maintenance revision requires a chapter and quality service",
			ErrCompletedBookRepairNotApplicable,
		)
	}
	if !qualityReportSupportsTargetedProseRevision(report) {
		return completedBookRepairCandidate{}, fmt.Errorf(
			"%w: quality report contains no targeted-revision-only issue",
			ErrCompletedBookRepairNotApplicable,
		)
	}
	wordsMin, wordsMax, err := s.resolveChapterWordRange(ctx, chapter.ProjectID, req)
	if err != nil {
		return completedBookRepairCandidate{}, err
	}
	outlineEvents, err := s.loadOutlineEvents(ctx, chapter.ProjectID, chapter.ChapterNum)
	if err != nil {
		return completedBookRepairCandidate{}, err
	}
	revisionReq := completedBookRepairRevisionRequest(req, contract)
	content, inputTokens, outputTokens, applied, err := s.reviseCriticalProseWithAdditionalIssues(
		ctx,
		chapter.ProjectID,
		chapter.Content,
		outlineEvents,
		wordsMin,
		wordsMax,
		revisionReq.LLMConfig,
		targetedQualityRevisionIssues(report),
		revisionReq.ManuscriptConstraints,
		chapterGenerationReviewContract(revisionReq),
	)
	if err != nil {
		return completedBookRepairCandidate{}, err
	}
	if !applied || strings.TrimSpace(content) == "" ||
		strings.TrimSpace(content) == strings.TrimSpace(chapter.Content) {
		return completedBookRepairCandidate{}, fmt.Errorf(
			"%w: targeted maintenance editor returned no applicable change",
			errTargetedQualityRevisionNotApplicable,
		)
	}
	if outlineEvents != "" {
		if err := quality.validateTargetedRevisionLogicContract(
			ctx, content, chapter.ProjectID, chapter.ID, outlineEvents, revisionReq,
		); err != nil {
			return completedBookRepairCandidate{}, fmt.Errorf(
				"%w: targeted maintenance logic validation failed: %v",
				errTargetedQualityRevisionNotApplicable, err,
			)
		}
	}
	metadata, err := completedBookRepairMetadataJSON(
		chapter.GenParams, repairID, attempt, true,
	)
	if err != nil {
		return completedBookRepairCandidate{}, err
	}
	return completedBookRepairCandidate{
		Content:      normalizeGeneratedManuscriptForConstraints(content, revisionReq.ManuscriptConstraints),
		Title:        chapter.Title,
		Summary:      summarizeManualChapterContent(content),
		GenParams:    metadata,
		InputTokens:  inputTokens,
		OutputTokens: outputTokens,
	}, nil
}

func completedBookRepairHardPass(chapter *models.Chapter, report *models.QualityReport) bool {
	if chapter == nil || report == nil || !report.Pass {
		return false
	}
	kind, finalizable := models.ShortTermQualityReportFinalizationKindAtRevision(
		report, chapter.Version, chapter.QualityReviewRevision,
	)
	return finalizable && kind == models.ShortTermQualityFinalizationHardPass
}

func (s *ChapterService) applyCompletedBookRepair(
	ctx context.Context,
	chapterID string,
	candidate completedBookRepairCandidate,
	contract models.CompletedBookRepairRequest,
	repairID string,
	attempt int,
) (*models.Chapter, error) {
	if strings.TrimSpace(candidate.Content) == "" {
		return nil, fmt.Errorf("%w: candidate content is empty", ErrCompletedBookRepairNotApplicable)
	}
	if err := s.CheckChapterMutable(ctx, chapterID); err != nil {
		return nil, err
	}
	projectID, chapterNum := "", 0
	if err := s.db.QueryRow(ctx,
		`SELECT project_id,chapter_num FROM chapters WHERE id=$1`, chapterID,
	).Scan(&projectID, &chapterNum); err != nil {
		return nil, err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if err := lockOperationTaskLease(ctx, tx, projectID); err != nil {
		return nil, err
	}
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return nil, err
	}
	var current models.Chapter
	var settlementVersion *int
	err = tx.QueryRow(ctx,
		`SELECT id,project_id,volume_id,chapter_num,title,content,word_count,COALESCE(summary,''),
		        COALESCE(gen_params,'{}'),COALESCE(quality_report,'{}'),COALESCE(originality_score,0),
		        COALESCE(genre_compliance_score,1.0),COALESCE(genre_violations,'[]'),status,version,
		        COALESCE(review_comment,''),COALESCE(post_process_status,'not_required'),
		        post_process_started_at,post_processed_at,created_at,updated_at,
		        (SELECT chapter_version FROM chapter_state_settlements WHERE chapter_id=chapters.id LIMIT 1)
		 FROM chapters WHERE id=$1 AND project_id=$2 FOR UPDATE`, chapterID, projectID,
	).Scan(&current.ID, &current.ProjectID, &current.VolumeID, &current.ChapterNum,
		&current.Title, &current.Content, &current.WordCount, &current.Summary,
		rawJSONScanner{dst: &current.GenParams}, rawJSONScanner{dst: &current.QualityReport},
		&current.OriginalityScore, &current.GenreComplianceScore,
		rawJSONScanner{dst: &current.GenreViolations}, &current.Status, &current.Version,
		&current.ReviewComment, &current.PostProcessStatus, &current.PostProcessStartedAt,
		&current.PostProcessedAt, &current.CreatedAt, &current.UpdatedAt, &settlementVersion)
	if err != nil {
		return nil, err
	}
	if current.ChapterNum != chapterNum || (current.Status != "approved" && current.Status != "needs_recheck") || current.PostProcessStatus != "completed" {
		return nil, fmt.Errorf("%w: chapter state changed during maintenance", ErrCompletedBookRepairNotApplicable)
	}
	if settlementVersion != nil && *settlementVersion != current.Version {
		return nil, fmt.Errorf("%w: settled chapter version %d does not match content version %d", ErrCompletedBookRepairNotApplicable, *settlementVersion, current.Version)
	}
	oldSnapshot, err := encodeChapterChangeSnapshot(
		current.ChapterNum, current.Title, current.Content, current.Summary, current.Version,
	)
	if err != nil {
		return nil, err
	}
	newVersion := current.Version + 1
	newSnapshot, err := encodeChapterChangeSnapshot(
		current.ChapterNum, candidate.Title, candidate.Content, candidate.Summary, newVersion,
	)
	if err != nil {
		return nil, err
	}
	snapshot, err := tx.Exec(ctx,
		`INSERT INTO chapter_snapshots
		    (id,chapter_id,version,title,content,word_count,summary,gen_params,quality_report,
		     originality_score,source,note,created_at)
		 SELECT $1,id,version,title,content,word_count,summary,gen_params,quality_report,
		        originality_score,$4,$5,NOW()
		 FROM chapters WHERE id=$2 AND version=$3
		 ON CONFLICT (chapter_id,version,source) DO NOTHING`,
		uuid.NewString(), chapterID, current.Version,
		completedBookRepairCandidateSource(repairID, attempt),
		fmt.Sprintf("completed-book repair attempt %d; %s", attempt, contract.Reason),
	)
	if err != nil {
		return nil, err
	}
	if snapshot.RowsAffected() == 0 {
		// The same candidate may be resumed after a worker crash. The version
		// predicate above still fences a concurrent writer, while an existing
		// snapshot is safe to reuse.
		var exists bool
		if err := tx.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM chapter_snapshots WHERE chapter_id=$1 AND version=$2 AND source=$3)`,
			chapterID, current.Version, completedBookRepairCandidateSource(repairID, attempt),
		).Scan(&exists); err != nil || !exists {
			if err != nil {
				return nil, err
			}
			return nil, workflow.ErrOptimisticLock
		}
	}
	if err := invalidateNarrativeReviewsFromChapter(ctx, tx, projectID, current.ChapterNum); err != nil {
		return nil, err
	}
	if err := bumpDerivedReviewRevision(ctx, tx, projectID); err != nil {
		return nil, err
	}
	wordCount := utf8.RuneCountInString(candidate.Content)
	result, err := tx.Exec(ctx,
		`UPDATE chapters
		 SET title=$1,content=$2,word_count=$3,summary=$4,quality_report='{}',
		     originality_score=0,genre_compliance_score=1.0,genre_violations='[]',
		     status='needs_recheck',post_process_status='completed',
		     input_tokens=input_tokens+$5,output_tokens=output_tokens+$6,
		     gen_params=$7,version=version+1,review_comment=$8,updated_at=NOW()
		 WHERE id=$9 AND version=$10`, candidate.Title, candidate.Content, wordCount,
		candidate.Summary, candidate.InputTokens, candidate.OutputTokens, candidate.GenParams,
		"completed-book maintenance repair pending hard review: "+strings.TrimSpace(contract.Reason),
		chapterID, current.Version)
	if err != nil {
		return nil, err
	}
	if result.RowsAffected() != 1 {
		return nil, workflow.ErrOptimisticLock
	}
	if settlementVersion != nil {
		settled, err := tx.Exec(ctx,
			`UPDATE chapter_state_settlements SET chapter_version=$1 WHERE chapter_id=$2 AND chapter_version=$3`,
			newVersion, chapterID, current.Version)
		if err != nil || settled.RowsAffected() != 1 {
			if err != nil {
				return nil, err
			}
			return nil, workflow.ErrOptimisticLock
		}
	}
	if err := advanceProjectRAGSourceRevisionForDirectWrite(ctx, tx, projectID); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO change_events
		 (id,project_id,entity_type,entity_id,change_summary,old_snapshot,new_snapshot,status,created_at,updated_at)
		 VALUES ($1,$2,'chapter',$3,$4,$5,$6,'analyzed',NOW(),NOW())`,
		uuid.NewString(), projectID, chapterID,
		"完成书终审定点维护："+strings.TrimSpace(contract.Reason), nullJSON(oldSnapshot), nullJSON(newSnapshot)); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.Get(ctx, chapterID)
}

func (s *ChapterService) finalizeCompletedBookRepair(
	ctx context.Context, chapter *models.Chapter, report *models.QualityReport, repairID string,
) (*models.Chapter, error) {
	if !completedBookRepairHardPass(chapter, report) {
		return nil, ErrCompletedBookRepairQualityFailed
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if err := lockOperationTaskLease(ctx, tx, chapter.ProjectID); err != nil {
		return nil, err
	}
	if err := lockProjectForReviewMutation(ctx, tx, chapter.ProjectID); err != nil {
		return nil, err
	}
	var version int
	var raw json.RawMessage
	if err := tx.QueryRow(ctx,
		`SELECT version,COALESCE(quality_report,'{}') FROM chapters WHERE id=$1 AND project_id=$2 FOR UPDATE`,
		chapter.ID, chapter.ProjectID).Scan(&version, rawJSONScanner{dst: &raw}); err != nil {
		return nil, err
	}
	if version != chapter.Version {
		return nil, workflow.ErrOptimisticLock
	}
	if err := validateChapterQualityApprovalTx(ctx, tx, chapter.ID, version); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx,
		`UPDATE chapters SET status='approved',review_comment=$1,updated_at=NOW()
		 WHERE id=$2 AND version=$3`,
		"completed-book maintenance repair passed hard quality gate ("+strings.TrimSpace(repairID)+")", chapter.ID, version); err != nil {
		return nil, err
	}
	if err := workflow.SetChapterStepStatusTx(ctx, tx, chapter.ID, "approved"); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	finished, err := s.Get(ctx, chapter.ID)
	if err != nil {
		return nil, err
	}
	if finished != nil {
		s.queueAcceptedChapterMemory(finished, finished.Version)
		if s.wf != nil {
			_ = s.trackGeneratedChapterWorkflow(ctx, finished)
		}
	}
	_ = raw // keep the version-fenced read explicit for diagnostics and tests
	return finished, nil
}

func (s *ChapterService) restoreCompletedBookRepairOriginal(
	ctx context.Context,
	chapter *models.Chapter,
	original *completedBookRepairSnapshot,
	repairID, reason string,
) (*models.Chapter, *models.QualityReport, error) {
	if chapter == nil || original == nil {
		return nil, nil, fmt.Errorf("%w: restore snapshot is missing", ErrCompletedBookRepairNotApplicable)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback(ctx)
	if err := lockOperationTaskLease(ctx, tx, chapter.ProjectID); err != nil {
		return nil, nil, err
	}
	if err := lockProjectForReviewMutation(ctx, tx, chapter.ProjectID); err != nil {
		return nil, nil, err
	}
	var currentVersion int
	if err := tx.QueryRow(ctx,
		`SELECT version FROM chapters WHERE id=$1 AND project_id=$2 FOR UPDATE`, chapter.ID, chapter.ProjectID,
	).Scan(&currentVersion); err != nil {
		return nil, nil, err
	}
	newVersion := currentVersion + 1
	restoredReport := append(json.RawMessage(nil), original.QualityReport...)
	var report models.QualityReport
	if json.Unmarshal(restoredReport, &report) == nil && report.ChapterVersion > 0 {
		report.ChapterVersion = newVersion
		if encoded, marshalErr := json.Marshal(&report); marshalErr == nil {
			restoredReport = encoded
		}
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO chapter_snapshots
		 (id,chapter_id,version,title,content,word_count,summary,gen_params,quality_report,originality_score,source,note,created_at)
		 SELECT $1,id,version,title,content,word_count,summary,gen_params,quality_report,originality_score,$4,$5,NOW()
		 FROM chapters WHERE id=$2 AND version=$3
		 ON CONFLICT (chapter_id,version,source) DO NOTHING`, uuid.NewString(), chapter.ID, currentVersion,
		completedBookRepairRestoredSource(repairID),
		"restored after completed-book repair: "+strings.TrimSpace(reason)); err != nil {
		return nil, nil, err
	}
	if err := invalidateNarrativeReviewsFromChapter(ctx, tx, chapter.ProjectID, chapter.ChapterNum); err != nil {
		return nil, nil, err
	}
	if err := bumpDerivedReviewRevision(ctx, tx, chapter.ProjectID); err != nil {
		return nil, nil, err
	}
	if _, err := tx.Exec(ctx,
		`UPDATE chapters SET title=$1,content=$2,word_count=$3,summary=$4,gen_params=$5,
		     quality_report=$6,originality_score=$7,genre_compliance_score=1.0,
		     genre_violations='[]',status='approved',post_process_status='completed',
		     review_comment=$8,version=$9,updated_at=NOW()
		 WHERE id=$10 AND version=$11`, original.Title, original.Content, original.WordCount,
		original.Summary, original.GenParams, restoredReport, original.OriginalityScore,
		"completed-book maintenance repair rolled back: "+strings.TrimSpace(reason), newVersion,
		chapter.ID, currentVersion); err != nil {
		return nil, nil, err
	}
	if _, err := tx.Exec(ctx,
		`UPDATE chapter_state_settlements SET chapter_version=$1 WHERE chapter_id=$2`,
		newVersion, chapter.ID); err != nil {
		return nil, nil, err
	}
	if err := advanceProjectRAGSourceRevisionForDirectWrite(ctx, tx, chapter.ProjectID); err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, nil, err
	}
	restored, err := s.Get(ctx, chapter.ID)
	if err != nil {
		return nil, nil, err
	}
	var restoredQuality models.QualityReport
	if json.Unmarshal(restoredReport, &restoredQuality) != nil {
		return restored, nil, nil
	}
	if restored != nil {
		s.queueAcceptedChapterMemory(restored, restored.Version)
	}
	return restored, &restoredQuality, nil
}
