package services

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/novelbuilder/backend/internal/models"
	"github.com/novelbuilder/backend/internal/retry"
	"go.uber.org/zap"
)

var ErrReferenceAnalysisSourceChanged = errors.New("reference source changed during analysis")

func (s *ReferenceDeepAnalysisService) runAnalysisTask(ctx context.Context, task models.TaskQueueItem) error {
	var payload struct {
		JobID              string                            `json:"job_id"`
		RefID              string                            `json:"ref_id"`
		ProjectID          string                            `json:"project_id"`
		GenerationSettings *models.ProjectGenerationSettings `json:"generation_settings,omitempty"`
	}
	if err := json.Unmarshal(task.Payload, &payload); err != nil {
		return fmt.Errorf("bad payload: %w", err)
	}

	jobID := payload.JobID
	refID := payload.RefID
	projectID := payload.ProjectID
	if task.ProjectID != nil && *task.ProjectID != projectID {
		return fmt.Errorf("reference analysis task project does not match payload")
	}
	settingsCtx, generationSettings, settingsLoaded, err := ResolveProjectGenerationSettingsSnapshot(
		ctx, s.db, projectID, payload.GenerationSettings,
	)
	if err != nil {
		return fmt.Errorf("resolve project generation settings: %w", err)
	}
	ctx = settingsCtx
	payload.GenerationSettings = generationSettings
	if settingsLoaded && task.ProjectID != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("encode project generation settings checkpoint: %w", err)
		}
		if err := s.taskQueue.CheckpointPayload(ctx, task.ID, raw); err != nil {
			return fmt.Errorf("persist project generation settings checkpoint: %w", err)
		}
	}

	// Claim exactly the job described by the task payload. This prevents a
	// forged/stale queue payload from crossing project or reference boundaries.
	claimed, err := s.execAnalysisJobUpdateWithLease(ctx, jobID,
		`UPDATE reference_analysis_jobs SET status='running', error_message='', updated_at=NOW()
		 WHERE id=$1 AND ref_id=$2 AND project_id=$3 AND status IN ('pending','failed','running')
		   AND EXISTS (
		     SELECT 1 FROM reference_materials reference
		     WHERE reference.id=$2 AND reference.project_id=$3
		       AND reference.analysis_job_id=$1 AND reference.status NOT IN ('deleting','importing','import_failed')
		       AND reference.analysis_reset_token IS NULL AND reference.content_cleanup_token IS NULL
		   )
		   AND NOT EXISTS (
		     SELECT 1 FROM reference_materials cleanup
		     WHERE cleanup.project_id=$3 AND cleanup.content_cleanup_token IS NOT NULL
		   )`,
		jobID, refID, projectID)
	if err != nil {
		return fmt.Errorf("claim reference analysis job: %w", err)
	}
	if claimed.RowsAffected() == 0 {
		cleanupActive, cleanupErr := referenceContentMutationLeaseActive(ctx, s.db, projectID)
		if cleanupErr != nil {
			return cleanupErr
		}
		if cleanupActive {
			return deferReferenceCanonMutation(fmt.Errorf("%w: reference content cleanup is rebuilding project canon", ErrReferenceAnalysisBusy))
		}
		return fmt.Errorf("reference analysis job does not match task payload or is not runnable")
	}

	// Check for cancellation
	cancelled, cancelErr := s.isJobCancelled(ctx, jobID)
	if cancelErr != nil {
		return fmt.Errorf("check analysis cancellation: %w", cancelErr)
	}
	if cancelled {
		return nil
	}
	if err := s.references.ValidateReferenceAnalysisSource(ctx, projectID, refID); err != nil {
		if errors.Is(err, ErrReferenceSourceIncomplete) {
			s.pauseJob(ctx, jobID, err.Error())
			return pauseForReferenceSource(err)
		}
		return fmt.Errorf("validate reference analysis source: %w", err)
	}
	// Resolve LLM config for the reference_analyzer agent type
	llmCfg, err := s.resolveLLMConfig(ctx, projectID)
	if err != nil {
		cause := newLLMProfileConfigurationError(
			fmt.Errorf("resolve reference analyzer model: %w", err),
		)
		// A route, profile, or credential correction can resume this job without
		// discarding its completed chunk checkpoint. Treat it as a pause rather
		// than spending the finite analysis retry budget.
		s.pauseJob(ctx, jobID, cause.Error())
		return cause
	}
	if len(llmCfg) == 0 {
		cause := newLLMProfileConfigurationError(ErrNoAllowedLLMProfile)
		s.pauseJob(ctx, jobID, cause.Error())
		return cause
	}
	llmCfg = LLMConfigWithProjectGenerationSettings(llmCfg, *generationSettings)
	sourceIdentity, err := s.referenceSourceIdentity(ctx, refID)
	if err != nil {
		s.failJob(ctx, jobID, "identify reference source: "+err.Error())
		return fmt.Errorf("identify reference analysis source: %w", err)
	}

	// Get full text (file or chapters)
	text, err := s.getFullText(ctx, refID)
	if err != nil || text == "" {
		reason := "no content to analyze"
		if err != nil {
			reason = "no content to analyze: " + err.Error()
		}
		s.failJob(ctx, jobID, reason)
		if err != nil {
			return fmt.Errorf("no content: %w", err)
		}
		return fmt.Errorf("no content to analyze")
	}
	// Persist normalized source text before model calls. This makes PDF/EPUB
	// references portable for export and lets the RAG rebuild use the same text
	// that the analyzer sees. The write is a bounded local transaction and never
	// holds a database lock across sidecar or model requests.
	if err := s.references.EnsureReferenceSourceChapters(ctx, projectID, refID, jobID, text); err != nil {
		if errors.Is(err, ErrReferenceAnalysisBusy) {
			return deferReferenceCanonMutation(err)
		}
		s.failJob(ctx, jobID, "materialize reference chapters: "+err.Error())
		return fmt.Errorf("materialize reference chapters: %w", err)
	}

	// Compute dynamic chunk size based on the model's context window so we
	// maximize coverage per API call while avoiding context overflow.
	chunkSz := chunkSize // default fallback (80_000 chars)
	if llmCfg != nil {
		if model, ok := llmCfg["model"].(string); ok && model != "" {
			// Automatic provider settings remain omitted from the API request. This
			// reserve is used only to keep the input chunk inside the configured
			// context window; an explicit max_tokens override is reserved exactly.
			maxOut := referenceAnalysisOutputReserveTokens(model, llmCfg)
			configuredContext := positiveConfigInt(llmCfg, "context_window")
			chunkSz = computeChunkChars(model, maxOut, configuredContext)
		}
	}

	// Split into chunks
	chunks := splitIntoChunks(text, chunkSz)
	totalChunks := len(chunks)
	sourceDigest := fmt.Sprintf("%x", sha256.Sum256([]byte(text)))

	// Load previously saved chunk results for checkpoint resume.
	// A nil entry (JSON null) means that chunk failed last time and must be retried.
	// An empty map {} means the LLM returned no data but the call succeeded.
	var existingResultsRaw []byte
	var checkpointSourceDigest string
	var checkpointChunkChars int
	if err := s.db.QueryRow(ctx,
		`SELECT COALESCE(chunk_results, '[]'::jsonb), COALESCE(source_digest, ''), chunk_chars
		 FROM reference_analysis_jobs WHERE id=$1`, jobID,
	).Scan(&existingResultsRaw, &checkpointSourceDigest, &checkpointChunkChars); err != nil {
		s.failJob(ctx, jobID, "load chunk checkpoint: "+err.Error())
		return fmt.Errorf("load chunk checkpoint: %w", err)
	}
	var chunkResults []chunkResult
	if len(existingResultsRaw) > 2 { // more than empty array []
		if err := json.Unmarshal(existingResultsRaw, &chunkResults); err != nil {
			s.logger.Warn("runAnalysisTask: failed to load chunk_results checkpoint",
				zap.String("job_id", jobID), zap.Error(err))
		}
	}

	chunkResults, skipChunks := reusableChunkCheckpoint(
		chunkResults, totalChunks,
		checkpointSourceDigest, sourceDigest,
		checkpointChunkChars, chunkSz,
	)

	// Persist the source identity with the normalized checkpoint. A changed book
	// or model chunk budget clears stale partial results before any LLM call.
	normalizedResults, err := json.Marshal(chunkResults)
	if err != nil {
		return fmt.Errorf("encode normalized chunk checkpoint: %w", err)
	}
	checkpointUpdate, dbErr := s.execAnalysisJobUpdateWithLease(ctx, jobID,
		`UPDATE reference_analysis_jobs
		 SET total_chunks=$1, done_chunks=$2, chunk_results=$3,
		     source_digest=$4, chunk_chars=$5, updated_at=NOW()
		 WHERE id=$6 AND status='running'`,
		totalChunks, skipChunks, normalizedResults, sourceDigest, chunkSz, jobID)
	if dbErr != nil {
		s.failJob(ctx, jobID, "sync chunk checkpoint: "+dbErr.Error())
		return fmt.Errorf("sync chunk checkpoint: %w", dbErr)
	}
	if checkpointUpdate.RowsAffected() == 0 {
		return context.Canceled
	}

	s.logger.Info("deep analysis started",
		zap.String("job_id", jobID),
		zap.String("ref_id", refID),
		zap.Int("total_chunks", totalChunks),
		zap.Int("chunk_chars", chunkSz),
		zap.Int("resuming_from_chunk", skipChunks),
		zap.Int("text_length", len(text)))

	for i, chunk := range chunks {
		// Skip chunks already successfully completed in a previous run.
		if i < skipChunks {
			continue
		}

		// Check cancellation between chunks
		cancelled, cancelErr := s.isJobCancelled(ctx, jobID)
		if cancelErr != nil {
			return fmt.Errorf("check analysis cancellation: %w", cancelErr)
		}
		if cancelled {
			s.logger.Info("deep analysis cancelled", zap.String("job_id", jobID))
			return nil
		}

		priorContext, err := buildPriorContext(chunkResults)
		if err != nil {
			return fmt.Errorf("build prior context for chunk %d: %w", i+1, err)
		}
		result, err := s.analyzeChunk(ctx, jobID, projectID, chunk, i, totalChunks, llmCfg, priorContext)
		if err != nil {
			if taskErrorPausesTask(err) {
				resultsJSON, marshalErr := json.Marshal(chunkResults)
				if marshalErr != nil {
					return fmt.Errorf("chunk %d provider configuration failure (%v) and checkpoint encoding failed: %w", i+1, err, marshalErr)
				}
				s.pauseJobWithCheckpoint(ctx, jobID, i, resultsJSON,
					fmt.Sprintf("chunk %d paused: %v", i+1, err))
				return fmt.Errorf("analyze chunk %d/%d: %w", i+1, totalChunks, err)
			}
			// Persist a nil checkpoint at the failed position. Resume logic keeps
			// only the successful prefix and retries this exact chunk.
			chunkResults = append(chunkResults, nil)
			resultsJSON, marshalErr := json.Marshal(chunkResults)
			if marshalErr != nil {
				return fmt.Errorf("chunk %d failed (%v) and checkpoint encoding failed: %w", i+1, err, marshalErr)
			}
			failedUpdate, dbErr := s.execAnalysisJobUpdateWithLease(ctx, jobID,
				`UPDATE reference_analysis_jobs
				 SET status='failed', done_chunks=$1, chunk_results=$2, error_message=$3, updated_at=NOW()
				 WHERE id=$4 AND status='running'`,
				i, resultsJSON, fmt.Sprintf("chunk %d failed: %v", i+1, err), jobID)
			if dbErr != nil {
				return fmt.Errorf("chunk %d failed (%v) and checkpoint save failed: %w", i+1, err, dbErr)
			}
			if failedUpdate.RowsAffected() == 0 {
				return context.Canceled
			}
			return fmt.Errorf("analyze chunk %d/%d: %w", i+1, totalChunks, err)
		}
		chunkResults = append(chunkResults, result)

		resultsJSON, err := json.Marshal(chunkResults)
		if err != nil {
			s.failJob(ctx, jobID, "encode chunk progress: "+err.Error())
			return fmt.Errorf("encode chunk %d progress: %w", i+1, err)
		}
		progressUpdate, dbErr := s.execAnalysisJobUpdateWithLease(ctx, jobID,
			`UPDATE reference_analysis_jobs
			 SET done_chunks=$1, chunk_results=$2, updated_at=NOW()
			 WHERE id=$3 AND status='running'`,
			i+1, resultsJSON, jobID)
		if dbErr != nil {
			s.failJob(ctx, jobID, "save chunk progress: "+dbErr.Error())
			return fmt.Errorf("save chunk %d progress: %w", i+1, dbErr)
		}
		if progressUpdate.RowsAffected() == 0 {
			return context.Canceled
		}
	}

	validChunks := make([]chunkResult, 0, len(chunkResults))
	for _, r := range chunkResults {
		if r == nil {
			s.failJob(ctx, jobID, "analysis checkpoint contains a failed chunk")
			return fmt.Errorf("analysis checkpoint contains a failed chunk")
		}
		validChunks = append(validChunks, r)
	}
	if len(validChunks) != totalChunks {
		s.failJob(ctx, jobID, "analysis checkpoint is incomplete")
		return fmt.Errorf("analysis checkpoint has %d/%d completed chunks", len(validChunks), totalChunks)
	}
	currentResultsJSON, err := json.Marshal(chunkResults)
	if err != nil {
		s.failJob(ctx, jobID, "encode completed analysis checkpoint: "+err.Error())
		return fmt.Errorf("encode completed analysis checkpoint: %w", err)
	}

	// Merge all chunk results
	merged, err := s.mergeChunks(ctx, jobID, projectID, validChunks, llmCfg)
	if err != nil {
		if taskErrorPausesTask(err) {
			s.pauseJobWithCheckpoint(ctx, jobID, totalChunks, currentResultsJSON,
				"merge paused: "+err.Error())
			return fmt.Errorf("merge: %w", err)
		}
		s.failJob(ctx, jobID, "merge failed: "+err.Error())
		return fmt.Errorf("merge: %w", err)
	}
	// The source must still be complete after all remote analysis calls. Normal
	// content mutations are serialized by the analysis/import leases, but this
	// second fence prevents a stale result from being published if the source
	// changed through recovery or an external writer during the run.
	if err := s.references.ValidateReferenceAnalysisSource(ctx, projectID, refID); err != nil {
		if errors.Is(err, ErrReferenceSourceIncomplete) {
			s.pauseJob(ctx, jobID, err.Error())
			return pauseForReferenceSource(err)
		}
		return fmt.Errorf("validate reference analysis source before publication: %w", err)
	}
	currentSourceIdentity, err := s.referenceSourceIdentity(ctx, refID)
	if err != nil {
		s.failJob(ctx, jobID, "recheck reference source identity: "+err.Error())
		return fmt.Errorf("recheck reference analysis source: %w", err)
	}
	if currentSourceIdentity != sourceIdentity {
		s.failJob(ctx, jobID, ErrReferenceAnalysisSourceChanged.Error())
		return ErrReferenceAnalysisSourceChanged
	}

	charsJSON, err := marshalReferenceAnalysisField("characters", merged["characters"])
	if err != nil {
		return err
	}
	worldJSON, err := marshalReferenceAnalysisField("world", merged["world"])
	if err != nil {
		return err
	}
	outlineJSON, err := marshalReferenceAnalysisField("outline", merged["outline"])
	if err != nil {
		return err
	}
	glossaryJSON, err := marshalReferenceAnalysisField("glossary", merged["glossary"])
	if err != nil {
		return err
	}
	foreshadowingsJSON, err := marshalReferenceAnalysisField("foreshadowings", merged["foreshadowings"])
	if err != nil {
		return err
	}

	styleLayer, err := json.Marshal(map[string]interface{}{"source": "deep_analysis", "job_id": jobID})
	if err != nil {
		return fmt.Errorf("encode reference style-layer metadata: %w", err)
	}
	reviewLease := referenceContentCleanupLease{
		ProjectID: projectID, ReferenceID: refID, AnalysisJobID: jobID,
	}
	if err := s.references.invalidateProjectReviewEvidenceInBatches(ctx, projectID, reviewLease); err != nil {
		if errors.Is(err, ErrReferenceAnalysisBusy) || errors.Is(err, ErrReferenceBusy) {
			return deferReferenceCanonMutation(err)
		}
		return fmt.Errorf("invalidate reviews before reference analysis publication: %w", err)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin analysis completion transaction: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockReferenceDeepAnalysisLease(ctx, tx, jobID); err != nil {
		return err
	}
	var lockedProjectID string
	if err := tx.QueryRow(ctx,
		`SELECT id FROM projects WHERE id=$1 FOR UPDATE`, projectID,
	).Scan(&lockedProjectID); err != nil {
		return fmt.Errorf("lock project for reference analysis completion: %w", err)
	}
	if err := ensureProjectReferenceCanonMutationIdleTx(ctx, tx, projectID, ""); err != nil {
		if errors.Is(err, ErrReferenceAnalysisBusy) {
			return deferReferenceCanonMutation(err)
		}
		return err
	}
	completed, err := tx.Exec(ctx,
		`UPDATE reference_analysis_jobs
		 SET status='completed', extracted_characters=$1, extracted_world=$2, extracted_outline=$3,
		     extracted_glossary=$4, extracted_foreshadowings=$5, error_message='', updated_at=NOW()
		 WHERE id=$6 AND status='running' AND source_digest=$7`,
		charsJSON, worldJSON, outlineJSON, glossaryJSON, foreshadowingsJSON, jobID, sourceDigest)
	if err != nil {
		return fmt.Errorf("save job result: %w", err)
	}
	if completed.RowsAffected() == 0 {
		return fmt.Errorf("analysis job state changed before completion")
	}
	refUpdated, err := tx.Exec(ctx,
		`UPDATE reference_materials
		 SET style_layer=$1, narrative_layer='{}', atmosphere_layer='{}', status='completed'
		 WHERE id=$2 AND project_id=$3 AND status NOT IN ('deleting','importing','import_failed')
		   AND analysis_job_id=$4 AND analysis_reset_token IS NULL AND content_cleanup_token IS NULL`, styleLayer, refID, projectID, jobID)
	if err != nil {
		return fmt.Errorf("update analyzed reference: %w", err)
	}
	if refUpdated.RowsAffected() == 0 {
		return fmt.Errorf("analyzed reference does not belong to project")
	}
	if _, err := queueProjectRAGRebuildAfterMutation(ctx, tx, projectID); err != nil {
		return fmt.Errorf("queue RAG rebuild after deep analysis completion: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit analysis completion: %w", err)
	}

	s.logger.Info("deep analysis completed", zap.String("job_id", jobID))
	return nil
}

// referenceSourceIdentity fences the exact source generation used by a long
// analysis without holding a database transaction across model calls. Managed
// files use a streaming byte digest; chapter-backed sources use the same
// ordered text assembled by getFullText. Application mutations are separately
// serialized by the active analysis lease, while this catches file replacement
// or an out-of-band write during a long-running job.
func (s *ReferenceDeepAnalysisService) referenceSourceIdentity(ctx context.Context, refID string) (string, error) {
	ref, err := s.references.Get(ctx, refID)
	if err != nil {
		return "", err
	}
	if ref == nil {
		return "", fmt.Errorf("reference %s not found", refID)
	}
	if strings.TrimSpace(ref.FilePath) != "" {
		file, err := os.Open(ref.FilePath)
		if err != nil {
			return "", fmt.Errorf("open reference source: %w", err)
		}
		defer file.Close()
		digest := sha256.New()
		if _, err := io.Copy(digest, file); err != nil {
			return "", fmt.Errorf("hash reference source: %w", err)
		}
		return fmt.Sprintf("file:%x", digest.Sum(nil)), nil
	}
	text, err := s.references.GetChaptersContent(ctx, refID)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(text) == "" {
		return "", fmt.Errorf("reference has no durable chapter source")
	}
	digest := sha256.Sum256([]byte(text))
	return fmt.Sprintf("chapters:%x", digest), nil
}

func reusableChunkCheckpoint(
	results []chunkResult,
	totalChunks int,
	storedDigest, currentDigest string,
	storedChunkChars, currentChunkChars int,
) ([]chunkResult, int) {
	if storedDigest == "" || storedDigest != currentDigest ||
		storedChunkChars <= 0 || storedChunkChars != currentChunkChars {
		return nil, 0
	}
	skip := 0
	for _, result := range results {
		if result == nil {
			break
		}
		skip++
	}
	if skip > totalChunks {
		return nil, 0
	}
	return results[:skip], skip
}

// ── Internal helpers ──────────────────────────────────────────────────────────

func (s *ReferenceDeepAnalysisService) getFullText(ctx context.Context, refID string) (string, error) {
	ref, err := s.references.Get(ctx, refID)
	if err != nil {
		return "", err
	}
	if ref == nil {
		return "", fmt.Errorf("reference %s not found", refID)
	}
	if ref.FilePath != "" {
		ext := strings.ToLower(filepath.Ext(ref.FilePath))
		if ext == ".pdf" || ext == ".epub" {
			return s.extractReferenceFileText(ctx, ref)
		}
		data, err := os.ReadFile(ref.FilePath)
		if err != nil {
			return "", fmt.Errorf("read file %s: %w", ref.FilePath, err)
		}
		if !utf8.Valid(data) || bytesContainNUL(data) {
			return "", fmt.Errorf("reference file %s is not valid UTF-8 text", ref.FilePath)
		}
		return string(data), nil
	}
	return s.references.GetChaptersContent(ctx, refID)
}

func (s *ReferenceDeepAnalysisService) extractReferenceFileText(
	ctx context.Context,
	ref *models.ReferenceMaterial,
) (string, error) {
	body, err := json.Marshal(map[string]string{
		"file_path": ref.FilePath, "material_id": ref.ID, "project_id": ref.ProjectID,
	})
	if err != nil {
		return "", fmt.Errorf("encode reference text extraction request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(s.sidecarURL, "/")+"/extract-reference-text", bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("build reference text extraction request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("extract reference file text: %w", err)
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxReferenceExtractedTextResponseBytes+1))
	if readErr != nil {
		return "", fmt.Errorf("read extracted reference text: %w", readErr)
	}
	if len(raw) > maxReferenceExtractedTextResponseBytes {
		return "", fmt.Errorf("extracted reference text response exceeds %d bytes", maxReferenceExtractedTextResponseBytes)
	}
	if resp.StatusCode != http.StatusOK {
		// The sidecar can include validation input in an error response. Keep a
		// compact diagnostic without persisting reference text or credentials in a
		// task failure that is later shown to the user.
		detail := compactSidecarBody(raw)
		return "", fmt.Errorf("reference text extraction returned HTTP %d: %s", resp.StatusCode, detail)
	}
	var result struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return "", fmt.Errorf("decode extracted reference text: %w", err)
	}
	if strings.TrimSpace(result.Text) == "" || !utf8.ValidString(result.Text) {
		return "", fmt.Errorf("reference text extraction returned no valid UTF-8 text")
	}
	return result.Text, nil
}

type chunkResult = map[string]interface{}

const maxDeepAnalysisResponseBytes = 8 << 20
const maxReferenceExtractedTextResponseBytes = 64 << 20

func (s *ReferenceDeepAnalysisService) analyzeChunk(
	ctx context.Context,
	jobID, projectID, chunk string,
	chunkIndex, totalChunks int,
	llmCfg interface{},
	priorContext map[string]interface{},
) (chunkResult, error) {
	body := map[string]interface{}{
		"job_id":       jobID,
		"project_id":   projectID,
		"chunk_text":   chunk,
		"chunk_index":  chunkIndex,
		"total_chunks": totalChunks,
	}
	if llmCfg != nil {
		body["llm_config"] = llmCfg
	}
	if len(priorContext) > 0 {
		body["prior_context"] = priorContext
	}
	bodyJSON, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("encode deep-analysis chunk request: %w", err)
	}

	retryConfig := retry.Config{
		MaxAttempts: 3,
		BaseDelay:   10 * time.Second,
		MaxDelay:    120 * time.Second,
		Jitter:      0.25,
	}

	var result map[string]interface{}
	err = retry.Do(ctx, retryConfig, func(attempt int) (bool, error) {
		// Each retry re-creates the request so the body isn't consumed
		req, err := http.NewRequestWithContext(ctx, http.MethodPost,
			s.sidecarURL+"/deep-analyze/chunk", bytes.NewReader(bodyJSON))
		if err != nil {
			return false, err // bad req: permanent
		}
		req.Header.Set("Content-Type", "application/json")

		resp, err := s.httpClient.Do(req)
		if err != nil {
			s.logger.Warn("sidecar chunk call failed", zap.Int("attempt", attempt), zap.Error(err))
			return true, err // network error: retry
		}

		if resp.StatusCode != http.StatusOK {
			raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			closeErr := resp.Body.Close()
			if readErr != nil {
				return isRetryableSidecarStatus(resp.StatusCode), fmt.Errorf("read sidecar error response: %w", readErr)
			}
			if closeErr != nil {
				return isRetryableSidecarStatus(resp.StatusCode), fmt.Errorf("close sidecar error response: %w", closeErr)
			}
			statusErr := newSidecarHTTPStatusError("POST /deep-analyze/chunk", resp.StatusCode, raw)
			shouldRetry := isRetryableSidecarStatus(resp.StatusCode) &&
				!statusErr.ProviderFailure && !statusErr.SemanticOutputFailure
			if shouldRetry {
				s.logger.Warn("sidecar returned retryable status",
					zap.Int("status", resp.StatusCode), zap.Int("attempt", attempt))
			}
			return shouldRetry, statusErr
		}

		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxDeepAnalysisResponseBytes+1))
		closeErr := resp.Body.Close()
		if readErr != nil {
			return false, fmt.Errorf("read response: %w", readErr)
		}
		if closeErr != nil {
			return true, fmt.Errorf("close chunk response: %w", closeErr)
		}
		if len(raw) > maxDeepAnalysisResponseBytes {
			return false, fmt.Errorf("chunk response exceeds %d bytes", maxDeepAnalysisResponseBytes)
		}
		if err := json.Unmarshal(raw, &result); err != nil {
			return false, fmt.Errorf("decode response: %w", err)
		}
		if len(result) == 0 {
			return false, fmt.Errorf("sidecar returned an empty chunk result")
		}
		return false, nil
	})
	return result, err
}

func (s *ReferenceDeepAnalysisService) mergeChunks(
	ctx context.Context,
	jobID, projectID string,
	results []chunkResult,
	llmCfg interface{},
) (map[string]interface{}, error) {
	body := map[string]interface{}{
		"job_id":     jobID,
		"project_id": projectID,
		"chunks":     results,
	}
	if llmCfg != nil {
		body["llm_config"] = llmCfg
	}
	bodyJSON, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("encode deep-analysis merge request: %w", err)
	}

	retryConfig := retry.Config{
		MaxAttempts: 3,
		BaseDelay:   4 * time.Second,
		MaxDelay:    90 * time.Second,
		Jitter:      0.2,
	}

	var merged map[string]interface{}
	err = retry.Do(ctx, retryConfig, func(attempt int) (bool, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost,
			s.sidecarURL+"/deep-analyze/merge", bytes.NewReader(bodyJSON))
		if err != nil {
			return false, err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := s.httpClient.Do(req)
		if err != nil {
			return true, err
		}
		if resp.StatusCode != http.StatusOK {
			raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			closeErr := resp.Body.Close()
			if readErr != nil {
				return isRetryableSidecarStatus(resp.StatusCode), fmt.Errorf("read sidecar merge error response: %w", readErr)
			}
			if closeErr != nil {
				return isRetryableSidecarStatus(resp.StatusCode), fmt.Errorf("close sidecar merge error response: %w", closeErr)
			}
			statusErr := newSidecarHTTPStatusError("POST /deep-analyze/merge", resp.StatusCode, raw)
			return isRetryableSidecarStatus(resp.StatusCode) &&
				!statusErr.ProviderFailure && !statusErr.SemanticOutputFailure, statusErr
		}
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxDeepAnalysisResponseBytes+1))
		closeErr := resp.Body.Close()
		if readErr != nil {
			return false, readErr
		}
		if closeErr != nil {
			return true, fmt.Errorf("close merge response: %w", closeErr)
		}
		if len(raw) > maxDeepAnalysisResponseBytes {
			return false, fmt.Errorf("merge response exceeds %d bytes", maxDeepAnalysisResponseBytes)
		}
		if err := json.Unmarshal(raw, &merged); err != nil {
			return false, fmt.Errorf("decode merge response: %w", err)
		}
		if len(merged) == 0 {
			return false, fmt.Errorf("sidecar returned an empty merge result")
		}
		return false, nil
	})
	return merged, err
}

// buildPriorContext extracts a compact list of entity names already found in
// completed chunks.  ALL completed chunks are scanned so that major recurring
// characters (e.g. a protagonist who appears in every chapter) are always in
// the hint and the LLM doesn't re-extract them indefinitely.
// Per-category caps and a total byte budget keep the hint size bounded.
//
// Only names are included (no descriptions) to minimise prompt bloat.
func buildPriorContext(completed []chunkResult) (map[string]interface{}, error) {
	const (
		maxChars   = 150  // max character entries — big enough for long novels
		maxLocs    = 50   // max location entries
		maxSystems = 20   // max system/power entries
		maxGloss   = 80   // max glossary term entries
		maxTotalB  = 6000 // hard byte budget for the whole prior context payload
	)
	if len(completed) == 0 {
		return nil, nil
	}

	charSet := map[string]bool{}
	locSet := map[string]bool{}
	sysSet := map[string]bool{}
	glossSet := map[string]bool{}

	for _, r := range completed {
		if r == nil {
			continue
		}
		if chars, ok := r["characters"].([]interface{}); ok {
			for _, c := range chars {
				if cmap, ok := c.(map[string]interface{}); ok {
					name, _ := cmap["name"].(string)
					role, _ := cmap["role"].(string)
					if name != "" {
						entry := name
						if role != "" {
							entry = name + "(" + role + ")"
						}
						charSet[entry] = true
					}
				}
			}
		}
		if world, ok := r["world"].(map[string]interface{}); ok {
			if locs, ok := world["locations"].([]interface{}); ok {
				for _, l := range locs {
					if s, ok := l.(string); ok && s != "" {
						locSet[s] = true
					}
				}
			}
			if systems, ok := world["systems"].([]interface{}); ok {
				for _, sys := range systems {
					if s, ok := sys.(string); ok && s != "" {
						sysSet[s] = true
					}
				}
			}
		}
		if gloss, ok := r["glossary"].([]interface{}); ok {
			for _, g := range gloss {
				if gmap, ok := g.(map[string]interface{}); ok {
					term, _ := gmap["term"].(string)
					if term != "" {
						glossSet[term] = true
					}
				}
			}
		}
	}

	capSlice := func(set map[string]bool, limit int) []string {
		s := make([]string, 0, len(set))
		for k := range set {
			s = append(s, k)
		}
		sort.Strings(s)
		if len(s) > limit {
			s = s[:limit]
		}
		return s
	}

	ctx := map[string]interface{}{}
	if len(charSet) > 0 {
		ctx["characters"] = capSlice(charSet, maxChars)
	}
	if len(locSet) > 0 {
		ctx["locations"] = capSlice(locSet, maxLocs)
	}
	if len(sysSet) > 0 {
		ctx["systems"] = capSlice(sysSet, maxSystems)
	}
	if len(glossSet) > 0 {
		ctx["glossary"] = capSlice(glossSet, maxGloss)
	}
	if len(ctx) == 0 {
		return nil, nil
	}

	// Final byte-budget guard: if the serialized payload is too large, drop
	// lower-priority categories until it fits.
	encoded, err := json.Marshal(ctx)
	if err != nil {
		return nil, fmt.Errorf("encode prior context: %w", err)
	}
	if len(encoded) > maxTotalB {
		delete(ctx, "glossary")
		encoded, err = json.Marshal(ctx)
		if err != nil {
			return nil, fmt.Errorf("encode prior context without glossary: %w", err)
		}
	}
	if len(encoded) > maxTotalB {
		delete(ctx, "locations")
		encoded, err = json.Marshal(ctx)
		if err != nil {
			return nil, fmt.Errorf("encode prior context without locations: %w", err)
		}
	}
	if len(encoded) > maxTotalB {
		delete(ctx, "systems")
		encoded, err = json.Marshal(ctx)
		if err != nil {
			return nil, fmt.Errorf("encode character-only prior context: %w", err)
		}
	}
	if characters, ok := ctx["characters"].([]string); ok {
		for len(encoded) > maxTotalB && len(characters) > 0 {
			characters = characters[:len(characters)-1]
			ctx["characters"] = characters
			encoded, err = json.Marshal(ctx)
			if err != nil {
				return nil, fmt.Errorf("trim prior character context: %w", err)
			}
		}
		if len(characters) == 0 {
			delete(ctx, "characters")
		}
	}
	return ctx, nil
}

func (s *ReferenceDeepAnalysisService) resolveLLMConfig(ctx context.Context, projectID string) (map[string]interface{}, error) {
	if s.agentRoute == nil {
		return nil, ErrNoAllowedLLMProfile
	}
	return s.agentRoute.ResolveForAgent(ctx, "reference_analyzer", projectID)
}

func marshalReferenceAnalysisField(name string, v interface{}) ([]byte, error) {
	if v == nil {
		return []byte("null"), nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("encode merged reference %s: %w", name, err)
	}
	return b, nil
}

func normalizeRole(role string) string {
	role = strings.ToLower(strings.TrimSpace(role))
	switch {
	case strings.Contains(role, "主角") || role == "protagonist" || role == "main":
		return "protagonist"
	case strings.Contains(role, "反派") || role == "antagonist":
		return "antagonist"
	case strings.Contains(role, "配角") || role == "supporting":
		return "supporting"
	default:
		return "other"
	}
}
