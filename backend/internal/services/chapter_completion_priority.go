package services

import (
	"context"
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

const (
	completionPriorityMaxContinuationCalls  = 6
	completionPriorityContinuationTailRunes = 6_000
	completionPriorityMaxOverlapRunes       = 2_000
)

// GenerateForCompletionPriority is the intentionally small write path used by
// the long-form completion batch. It performs one initial prose generation and
// only asks for append-only continuation when a relay stops below the planned
// minimum. It derives the summary locally and commits the complete chapter
// before the caller records the deferred quality gate. Expensive editorial
// work belongs to the post-completion repair pass.
func (s *ChapterService) GenerateForCompletionPriority(
	ctx context.Context,
	projectID string,
	chapterNum int,
	req models.GenerateChapterRequest,
) (*models.Chapter, error) {
	req.ChapterNum = chapterNum
	if err := ValidateGenerateChapterRequest(req); err != nil {
		return nil, err
	}
	if strings.TrimSpace(projectID) == "" {
		return nil, errors.New("project_id is required")
	}
	if s.ai == nil {
		return nil, errors.New("chapter generation gateway is not configured")
	}

	ctx = gateway.WithoutSession(ctx)
	if err := checkOperationTaskLease(ctx, s.db, projectID); err != nil {
		return nil, err
	}

	// A retry after a lease change may reach this method after the insert has
	// committed. Reuse that body instead of paying for a second provider call.
	existing, err := s.GetByProjectAndNum(ctx, projectID, chapterNum)
	if err != nil {
		return nil, fmt.Errorf("check existing chapter: %w", err)
	}
	if existing != nil {
		if strings.TrimSpace(existing.Content) == "" || existing.WordCount <= 0 {
			return nil, fmt.Errorf("chapter %d exists without completed prose", chapterNum)
		}
		if err := s.trackGeneratedChapterWorkflow(ctx, existing); err != nil {
			return nil, err
		}
		return s.AcceptChapterForCompletionPriority(ctx, existing.ID)
	}
	if s.wf != nil {
		if err := s.wf.CanGenerateThroughChapter(ctx, projectID, chapterNum); err != nil {
			return nil, err
		}
	}

	wordsMin, wordsMax, err := s.resolveChapterWordRange(ctx, projectID, req)
	if err != nil {
		return nil, err
	}
	req.ChapterWordsMin = wordsMin
	req.ChapterWordsMax = wordsMax

	prompt, err := s.buildChapterPrompt(ctx, projectID, chapterNum, req)
	if err != nil {
		return nil, err
	}
	systemPrompt, projectLanguage := prompt.system, prompt.language
	outlineEvents := prompt.outline.events
	userPrompt := buildChapterUserPrompt(
		projectLanguage, chapterNum, req, outlineEvents, wordsMin, wordsMax,
	)
	draft, err := s.generateChapterProse(
		ctx, "chapter_generation", systemPrompt, userPrompt, "",
		wordsMin, wordsMax, req.LLMConfig, outlineEvents,
	)
	if err != nil {
		return nil, fmt.Errorf("AI generation failed: %w", err)
	}
	draft, err = s.completePriorityDraftToMinimum(
		ctx, draft, systemPrompt, userPrompt, wordsMin, wordsMax, req.LLMConfig,
	)
	if err != nil {
		return nil, fmt.Errorf("complete chapter to planned minimum: %w", err)
	}
	content := normalizeGeneratedManuscriptEnvelope(draft.Content)
	if strings.TrimSpace(content) == "" {
		return nil, errors.New("AI generation returned empty chapter content")
	}
	wordCount := utf8.RuneCountInString(content)
	if wordCount <= 0 {
		return nil, errors.New("generated chapter has no measurable content")
	}

	// Outline titles are already committed planning data. Using them here keeps
	// title creation deterministic and removes a second model request.
	title := prompt.outline.title
	if title == "" {
		title = untitledChapterTitle(projectLanguage)
	}
	summary := summarizeManualChapterContent(content)
	genParams, err := buildChapterGenerationMetadata(
		req, systemPrompt, userPrompt, draft.ReasoningEffort, draft.SegmentCount,
	)
	if err != nil {
		return nil, fmt.Errorf("build generation metadata: %w", err)
	}

	chapterID := uuid.New().String()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin chapter insert: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockOperationTaskLease(ctx, tx, projectID); err != nil {
		return nil, err
	}
	if err := prepareChapterInsertionReviewState(ctx, tx, projectID, chapterNum); err != nil {
		return nil, err
	}

	var chapter models.Chapter
	err = tx.QueryRow(ctx,
		`INSERT INTO chapters
		    (id, project_id, volume_id, chapter_num, title, content, word_count, summary,
		     gen_params, input_tokens, output_tokens, status, version, post_process_status,
		     created_at, updated_at)
		 VALUES ($1, $2,
		         (SELECT id FROM volumes
		          WHERE project_id=$2 AND chapter_start<=$3 AND chapter_end>=$3
		          ORDER BY volume_num, id LIMIT 1),
		         $3, $4, $5, $6, $7, $8, $9, $10, 'draft', 1, 'pending', NOW(), NOW())
		 ON CONFLICT (project_id, chapter_num) DO NOTHING
		 RETURNING id, project_id, volume_id, chapter_num, title, content, word_count,
		           COALESCE(summary, ''), COALESCE(gen_params, '{}'),
		           COALESCE(quality_report, '{}'), COALESCE(originality_score, 0),
		           COALESCE(genre_compliance_score, 1.0), COALESCE(genre_violations, '[]'),
		           status, version, COALESCE(review_comment, ''),
		           COALESCE(post_process_status, 'not_required'), post_process_started_at,
		           post_processed_at, created_at, updated_at`,
		chapterID, projectID, chapterNum, title, content, wordCount, summary, genParams,
		draft.InputTokens, draft.OutputTokens,
	).Scan(
		&chapter.ID, &chapter.ProjectID, &chapter.VolumeID, &chapter.ChapterNum,
		&chapter.Title, &chapter.Content, &chapter.WordCount, &chapter.Summary,
		rawJSONScanner{dst: &chapter.GenParams}, rawJSONScanner{dst: &chapter.QualityReport},
		&chapter.OriginalityScore, &chapter.GenreComplianceScore,
		rawJSONScanner{dst: &chapter.GenreViolations}, &chapter.Status, &chapter.Version,
		&chapter.ReviewComment, &chapter.PostProcessStatus, &chapter.PostProcessStartedAt,
		&chapter.PostProcessedAt, &chapter.CreatedAt, &chapter.UpdatedAt,
	)
	if errors.Is(err, database.ErrNoRows) {
		_ = tx.Rollback(ctx)
		concurrent, getErr := s.GetByProjectAndNum(ctx, projectID, chapterNum)
		if getErr != nil {
			return nil, getErr
		}
		if concurrent == nil {
			return nil, fmt.Errorf("chapter insert conflict without persisted chapter")
		}
		return s.AcceptChapterForCompletionPriority(ctx, concurrent.ID)
	}
	if err != nil {
		return nil, fmt.Errorf("save chapter: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO chapter_snapshots
		    (id, chapter_id, version, title, content, word_count, summary,
		     gen_params, quality_report, originality_score, source, note, created_at)
		 VALUES ($1, $2, 1, $3, $4, $5, $6, $7, $8, 0,
		         'generated', 'initial completion-priority snapshot', NOW())
		 ON CONFLICT (chapter_id, version, source) DO NOTHING`,
		uuid.New().String(), chapter.ID, chapter.Title, chapter.Content,
		chapter.WordCount, chapter.Summary, chapter.GenParams, chapter.QualityReport,
	); err != nil {
		return nil, fmt.Errorf("create generated chapter snapshot: %w", err)
	}
	if err := advanceProjectRAGSourceRevisionForDirectWrite(ctx, tx, projectID); err != nil {
		return nil, fmt.Errorf("advance RAG source revision after generated chapter: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit generated chapter: %w", err)
	}
	if err := s.trackGeneratedChapterWorkflow(ctx, &chapter); err != nil {
		return nil, err
	}
	return &chapter, nil
}

func (s *ChapterService) completePriorityDraftToMinimum(
	ctx context.Context,
	draft chapterProseResult,
	systemPrompt string,
	chapterContract string,
	wordsMin int,
	wordsMax int,
	llmConfig map[string]interface{},
) (chapterProseResult, error) {
	draft.Content = normalizeGeneratedManuscriptEnvelope(draft.Content)
	if strings.TrimSpace(draft.Content) == "" {
		return chapterProseResult{}, errors.New("initial generation returned empty content")
	}
	if draft.SegmentCount <= 0 {
		draft.SegmentCount = 1
	}

	for attempt := 1; utf8.RuneCountInString(draft.Content) < wordsMin; attempt++ {
		if attempt > completionPriorityMaxContinuationCalls {
			return chapterProseResult{}, fmt.Errorf(
				"provider stopped below %d characters after %d continuation calls (current=%d)",
				wordsMin, completionPriorityMaxContinuationCalls,
				utf8.RuneCountInString(draft.Content),
			)
		}
		currentWords := utf8.RuneCountInString(draft.Content)
		remainingMin := max(1, wordsMin-currentWords)
		remainingMax := max(remainingMin, wordsMax-currentWords)
		continuationPrompt := buildCompletionPriorityContinuationPrompt(
			chapterContract, draft.Content, currentWords, wordsMin, wordsMax,
			remainingMin, remainingMax,
		)
		response, err := s.ai.ChatWithConfig(ctx,
			chapterProseChatRequest(
				"chapter_generation", remainingMax, systemPrompt, continuationPrompt,
			),
			llmConfig,
		)
		if err != nil {
			return chapterProseResult{}, fmt.Errorf("continuation %d failed: %w", attempt, err)
		}
		merged, err := appendCompletionPriorityContinuation(
			draft.Content, response.Content, wordsMax,
		)
		if err != nil {
			return chapterProseResult{}, fmt.Errorf("continuation %d is unusable: %w", attempt, err)
		}
		if utf8.RuneCountInString(merged) <= currentWords {
			return chapterProseResult{}, fmt.Errorf("continuation %d added no prose", attempt)
		}
		draft.Content = merged
		draft.InputTokens += response.InputTokens
		draft.OutputTokens += response.OutputTokens
		draft.SegmentCount++
		if draft.ReasoningEffort == "" {
			draft.ReasoningEffort = response.ReasoningEffort
		}
	}
	return draft, nil
}

func buildCompletionPriorityContinuationPrompt(
	chapterContract string,
	currentContent string,
	currentWords int,
	wordsMin int,
	wordsMax int,
	remainingMin int,
	remainingMax int,
) string {
	return fmt.Sprintf(`%s

【已经生成且必须原样保留的本章正文】
%s

【本次唯一任务：接续补写】
上方正文被中转模型过早收束。不要重写、概括、复述或引用已有正文，也不要开始下一章；从最后一个具体动作、感知或对话之后自然接续同一章，继续展开本章既定大纲的行动过程、人物反应、选择与后果。

当前正文约%d字，完整本章必须达到%d-%d字。本次只输出新增正文，新增部分至少%d字、最多%d字。达到完整本章下限前不得用悬念句、总结、展望、省略号或突然转场提前结束。只输出可直接拼接在现有正文之后的新增小说正文，不输出标题、章节号、说明、字数、已有正文或任何标记。`,
		chapterContract,
		tailPromptRunes(currentContent, completionPriorityContinuationTailRunes),
		currentWords, wordsMin, wordsMax, remainingMin, remainingMax,
	)
}

func appendCompletionPriorityContinuation(base string, addition string, maxTotal int) (string, error) {
	base = normalizeGeneratedManuscriptEnvelope(base)
	addition = normalizeGeneratedManuscriptEnvelope(addition)
	if strings.TrimSpace(base) == "" {
		return "", errors.New("existing prose is empty")
	}
	if strings.TrimSpace(addition) == "" {
		return "", errors.New("provider returned empty continuation")
	}
	if strings.Contains(base, addition) {
		return "", errors.New("provider only repeated existing prose")
	}

	baseRunes := []rune(base)
	additionRunes := []rune(addition)
	maxOverlap := min(
		completionPriorityMaxOverlapRunes,
		min(len(baseRunes), len(additionRunes)),
	)
	for overlap := maxOverlap; overlap >= 12; overlap-- {
		if string(baseRunes[len(baseRunes)-overlap:]) == string(additionRunes[:overlap]) {
			additionRunes = additionRunes[overlap:]
			break
		}
	}
	addition = strings.TrimSpace(string(additionRunes))
	if addition == "" || strings.Contains(base, addition) {
		return "", errors.New("provider continuation contains no new prose")
	}

	if maxTotal > 0 {
		remaining := maxTotal - utf8.RuneCountInString(base) - 2
		if remaining > 0 && utf8.RuneCountInString(addition) > remaining {
			if fitted, ok := fitMimoRetainedCandidatePrefix(addition, remaining); ok {
				addition = fitted
			}
		}
	}
	return strings.TrimSpace(base) + "\n\n" + strings.TrimSpace(addition), nil
}

func completionPriorityQualityReport(chapterVersion int, qualityReviewRevision int64) models.QualityReport {
	return models.QualityReport{
		ReviewLayer:           "short_term",
		PolicyVersion:         models.CurrentShortTermQualityPolicyVersion,
		ChapterVersion:        chapterVersion,
		QualityReviewRevision: qualityReviewRevision,
		ReviewedAt:            time.Now().UTC(),
		Scores:                map[string]float64{"editor": 0, "reader": 0, "logic_reviewer": 0, "anti_ai": 0},
		WorldConsistency:      true,
		CharConsistency:       true,
		TimeConsistency:       true,
		Pass:                  false,
		Issues: []models.QualityIssue{{
			Reviewer:   "system",
			Type:       "completion_priority",
			Severity:   "info",
			Location:   "全文",
			Message:    "用户要求优先完成全文，质量复审后置",
			Suggestion: "全文完成后再执行短期复审、长期复审和卷尾清理",
		}},
		GenerationControl: &models.QualityGenerationControl{
			AttemptCount:      1,
			MaxAttempts:       1,
			State:             "accepted_after_limit",
			RecommendedAction: "defer_quality_review",
		},
	}
}

// AcceptChapterForCompletionPriority keeps an existing body as canonical while
// deferring model-based review and derived-state settlement. It is intentionally
// restricted to non-empty chapters and records the deferred gate in the report.
func (s *ChapterService) AcceptChapterForCompletionPriority(
	ctx context.Context,
	chapterID string,
) (*models.Chapter, error) {
	chapterID = strings.TrimSpace(chapterID)
	if chapterID == "" {
		return nil, errors.New("chapter_id is required")
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	var projectID, content, status, postProcessStatus string
	var chapterNum, version, wordCount int
	var qualityRevision int64
	var raw json.RawMessage
	if err := tx.QueryRow(ctx,
		`SELECT chapter.project_id,chapter.chapter_num,chapter.version,
		        COALESCE(chapter.content,''),COALESCE(chapter.word_count,0),
		        chapter.status,COALESCE(chapter.post_process_status,'pending'),
		        COALESCE(chapter.quality_report,'{}'),`+shortReviewEvidenceMinimumRevisionSQL("chapter")+`
		 FROM chapters chapter
		 JOIN projects project ON project.id=chapter.project_id
		 WHERE chapter.id=$1 FOR UPDATE`, chapterID,
	).Scan(
		&projectID, &chapterNum, &version, &content, &wordCount,
		&status, &postProcessStatus, rawJSONScanner{dst: &raw}, &qualityRevision,
	); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return nil, database.ErrNoRows
		}
		return nil, err
	}
	if strings.TrimSpace(content) == "" || wordCount <= 0 {
		return nil, fmt.Errorf("chapter %d has no completed prose to accept", chapterNum)
	}

	var current models.QualityReport
	currentValid := json.Unmarshal(raw, &current) == nil &&
		models.ShortTermQualityReportPassesFinalizationAtRevision(&current, version, qualityRevision)
	if status == "approved" && postProcessStatus == "completed" && currentValid {
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		return s.Get(ctx, chapterID)
	}

	var previousIncomplete bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(
		   SELECT 1 FROM chapters previous
		   WHERE previous.project_id=$1 AND previous.chapter_num<$2
		     AND (previous.status<>'approved' OR previous.post_process_status<>'completed')
		 )`, projectID, chapterNum,
	).Scan(&previousIncomplete); err != nil {
		return nil, err
	}
	if previousIncomplete {
		return nil, ErrChapterSequenceViolation
	}

	report, err := json.Marshal(completionPriorityQualityReport(version, qualityRevision))
	if err != nil {
		return nil, fmt.Errorf("encode completion-priority report: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`UPDATE chapters
		 SET status='approved',post_process_status='completed',quality_report=$2,
		     review_comment='completion priority: quality review deferred',
		     post_process_attempt_id=NULL,post_process_task_id=NULL,
		     post_process_started_at=NULL,post_processed_at=COALESCE(post_processed_at,NOW()),
		     updated_at=NOW()
		 WHERE id=$1`, chapterID, report,
	); err != nil {
		return nil, err
	}
	if err := workflow.SetChapterStepStatusTx(ctx, tx, chapterID, "approved"); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.Get(ctx, chapterID)
}

// AcceptChapterPrefixForCompletionPriority restores a previously approved
// prefix after a quality-policy invalidation without regenerating its prose.
func (s *ChapterService) AcceptChapterPrefixForCompletionPriority(
	ctx context.Context,
	projectID string,
	throughChapter int,
) error {
	if strings.TrimSpace(projectID) == "" || throughChapter <= 0 {
		return nil
	}
	rows, err := s.db.Query(ctx,
		`SELECT id FROM chapters
		 WHERE project_id=$1 AND chapter_num BETWEEN 1 AND $2
		 ORDER BY chapter_num`, projectID, throughChapter,
	)
	if err != nil {
		return err
	}
	ids := make([]string, 0, throughChapter)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if len(ids) != throughChapter {
		return fmt.Errorf("completion-priority prefix has %d chapters, expected %d", len(ids), throughChapter)
	}
	for _, id := range ids {
		if _, err := s.AcceptChapterForCompletionPriority(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

// CompleteGenerationWorkflowIfReady reconciles the workflow status after a
// resumable batch reaches its durable chapter and word targets.
func (s *ChapterService) CompleteGenerationWorkflowIfReady(
	ctx context.Context,
	projectID string,
) error {
	if s.wf == nil {
		return nil
	}
	_, err := s.wf.CompleteProjectRunIfGenerationComplete(ctx, projectID)
	return err
}
