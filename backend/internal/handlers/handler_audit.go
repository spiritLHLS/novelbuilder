package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/novelbuilder/backend/internal/gateway"
	"github.com/novelbuilder/backend/internal/models"
	"github.com/novelbuilder/backend/internal/services"
	"github.com/novelbuilder/backend/internal/workflow"
)

// ── Audit Context Builder ────────────────────────────────────────────────────

func (h *Handler) buildAuditContext(ctx context.Context, chapter *models.Chapter) (map[string]interface{}, error) {
	ctxPayload := map[string]interface{}{}
	var qualityRevision, narrativeRevision, derivedRevision int64
	if err := h.projects.DB().QueryRow(ctx,
		`SELECT quality_review_revision, narrative_review_revision, derived_review_revision
		 FROM projects WHERE id=$1`, chapter.ProjectID,
	).Scan(&qualityRevision, &narrativeRevision, &derivedRevision); err != nil {
		return nil, fmt.Errorf("snapshot audit context revision: %w", err)
	}

	proj, err := h.projects.Get(ctx, chapter.ProjectID)
	if err != nil {
		return nil, fmt.Errorf("load audit project: %w", err)
	}
	if proj != nil && proj.Genre != "" {
		ctxPayload["genre"] = proj.Genre
		ctxPayload["project_contract"] = auditContextText(
			fmt.Sprintf("标题：%s；简介：%s；人工文风：%s", proj.Title, proj.Description, proj.StyleDescription),
			2_500,
		)
	}

	rules, err := h.bookRules.Get(ctx, chapter.ProjectID)
	if err != nil {
		return nil, fmt.Errorf("load audit book rules: %w", err)
	}
	if rules != nil {
		ctxPayload["book_rules"] = rules.RulesContent
		if rules.StyleGuide != "" {
			ctxPayload["style_guide"] = rules.StyleGuide
		}
	}

	summaries, err := h.chapters.GetRecentSummaries(ctx, chapter.ProjectID, chapter.ChapterNum, 5)
	if err != nil {
		return nil, fmt.Errorf("load audit chapter summaries: %w", err)
	}
	if len(summaries) > 0 {
		ctxPayload["previous_summaries"] = summaries
	}

	outline, err := h.outlines.GetChapterOutline(ctx, chapter.ProjectID, chapter.ChapterNum)
	if err != nil {
		return nil, err
	}
	if outline != nil {
		ctxPayload["outline_hint"] = auditContextText(
			fmt.Sprintf("%s；张力目标%.2f；%s", outline.Title, outline.TensionTarget, outline.Content),
			3_500,
		)
	}

	world, err := h.worldBibles.Get(ctx, chapter.ProjectID)
	if err != nil {
		return nil, fmt.Errorf("load audit world bible: %w", err)
	}
	if world != nil {
		ctxPayload["world_bible"] = auditContextText(string(world.Content), 5_000)
	}
	constitution, err := h.worldBibles.GetConstitution(ctx, chapter.ProjectID)
	if err != nil {
		return nil, fmt.Errorf("load audit world constitution: %w", err)
	}
	if constitution != nil {
		ctxPayload["world_constitution"] = auditContextText(fmt.Sprintf(
			"不可变：%s；可变：%s；禁用：%s",
			constitution.ImmutableRules, constitution.MutableRules, constitution.ForbiddenAnchors,
		), 3_500)
	}

	storyState, err := h.quality.BuildChapterAuditStoryStateContext(
		ctx, chapter.ProjectID, chapter.ChapterNum,
	)
	if err != nil {
		return nil, fmt.Errorf("load checkpoint-scoped audit story state: %w", err)
	}
	for key, value := range storyState {
		ctxPayload[key] = value
	}

	longReviews, err := h.quality.ListLongTermReviews(ctx, chapter.ProjectID, "", 5)
	if err != nil {
		return nil, fmt.Errorf("load audit long-term review memory: %w", err)
	}
	if len(longReviews) > 0 {
		memory := make([]map[string]any, 0, len(longReviews))
		for _, review := range longReviews {
			memory = append(memory, map[string]any{
				"scope": review.Scope, "chapter_end": review.ChapterEnd,
				"summary": review.Summary, "carry_forward": review.CarryForward,
				"issues": review.Issues,
			})
		}
		ctxPayload["long_term_reviews"] = memory
	}
	var currentQualityRevision, currentNarrativeRevision, currentDerivedRevision int64
	if err := h.projects.DB().QueryRow(ctx,
		`SELECT quality_review_revision, narrative_review_revision, derived_review_revision
		 FROM projects WHERE id=$1`, chapter.ProjectID,
	).Scan(&currentQualityRevision, &currentNarrativeRevision, &currentDerivedRevision); err != nil {
		return nil, fmt.Errorf("verify audit context revision: %w", err)
	}
	if currentQualityRevision != qualityRevision {
		return nil, services.ErrQualityReviewEvidenceChanged
	}
	if currentNarrativeRevision != narrativeRevision {
		return nil, services.ErrNarrativeReviewEvidenceChanged
	}
	if currentDerivedRevision != derivedRevision {
		return nil, services.ErrNarrativeReviewEvidenceChanged
	}
	ctxPayload["_quality_review_revision"] = qualityRevision
	ctxPayload["_narrative_review_revision"] = narrativeRevision
	ctxPayload["_derived_review_revision"] = derivedRevision
	return ctxPayload, nil
}

func auditContextText(value string, limit int) string {
	runes := []rune(value)
	if limit > 0 && len(runes) > limit {
		return string(runes[:limit]) + "……"
	}
	return value
}

// ── 33-Dimension Audit ────────────────────────────────────────────────────────

func (h *Handler) AuditChapter(c *gin.Context) {
	chapterID := c.Param("id")
	var req models.AuditChapterRequest
	if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}

	chapter, err := h.chapters.Get(c.Request.Context(), chapterID)
	if err != nil || chapter == nil {
		c.JSON(404, gin.H{"error": "chapter not found"})
		return
	}
	auditCtx := gateway.WithSessionID(c.Request.Context(), taskSessionID("audit_chapter", chapter.ProjectID, &chapter.ChapterNum, "manual"))
	auditCtx, settings, err := services.EnsureProjectGenerationSettings(auditCtx, h.projects.DB(), chapter.ProjectID)
	if errors.Is(err, services.ErrProjectNotFound) {
		c.JSON(404, gin.H{"error": "project not found"})
		return
	}
	if err != nil {
		c.JSON(500, gin.H{"error": "failed to load project generation settings: " + err.Error()})
		return
	}
	c.Request = c.Request.WithContext(auditCtx)

	llmCfg, ok := h.resolveRequestedAgentLLMConfig(c, "auditor", chapter.ProjectID, req.LLMProfileID, settings)
	if !ok {
		return
	}

	auditContext, err := h.buildAuditContext(auditCtx, chapter)
	if err != nil {
		if errors.Is(err, services.ErrQualityReviewEvidenceChanged) ||
			errors.Is(err, services.ErrNarrativeReviewEvidenceChanged) {
			c.JSON(409, gin.H{"error": err.Error(), "code": "WF_006", "message": "审计上下文在读取期间发生变化，请重新运行审计。"})
			return
		}
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}

	report, err := h.audit.RunAudit(auditCtx, chapter, chapter.ProjectID, llmCfg, auditContext)
	if err != nil {
		if errors.Is(err, workflow.ErrOptimisticLock) ||
			errors.Is(err, services.ErrQualityReviewEvidenceChanged) ||
			errors.Is(err, services.ErrNarrativeReviewEvidenceChanged) {
			c.JSON(409, gin.H{"error": err.Error(), "code": "WF_006", "message": "审计期间章节内容已变化，请重新运行审计。"})
		} else {
			c.JSON(502, gin.H{"error": "audit failed: " + err.Error()})
		}
		return
	}
	c.JSON(200, gin.H{"data": report})
}

func (h *Handler) RunAuditRevisePipeline(ctx context.Context, chapterID string, req models.AuditReviseRequest) (gin.H, error) {
	chapter, err := h.chapters.Get(ctx, chapterID)
	if err != nil || chapter == nil {
		return nil, fmt.Errorf("chapter not found")
	}
	pipelineCtx := gateway.WithSessionID(ctx, taskSessionID("audit_revise", chapter.ProjectID, &chapter.ChapterNum, "pipeline"))
	pipelineCtx, settings, err := services.EnsureProjectGenerationSettings(
		pipelineCtx, h.projects.DB(), chapter.ProjectID,
	)
	if err != nil {
		return nil, fmt.Errorf("load project generation settings: %w", err)
	}

	var auditorCfg map[string]interface{}
	if req.LLMProfileID != "" {
		auditorCfg, err = h.resolveAgentLLMConfigWithPreferredProfile(
			pipelineCtx, "auditor", chapter.ProjectID, req.LLMProfileID,
		)
	} else {
		auditorCfg, err = h.resolveAgentLLMConfig(pipelineCtx, "auditor", chapter.ProjectID)
	}
	if err != nil {
		return nil, err
	}
	auditorCfg = services.LLMConfigWithProjectGenerationSettings(auditorCfg, settings)

	reviserCfg, rErr := h.resolveAgentLLMConfig(pipelineCtx, "reviser", chapter.ProjectID)
	if rErr != nil {
		return nil, rErr
	}
	reviserCfg = services.LLMConfigWithProjectGenerationSettings(reviserCfg, settings)

	maxRounds := req.MaxRounds
	if maxRounds <= 0 {
		maxRounds = 2
	}
	if maxRounds > 3 {
		maxRounds = 3
	}

	rounds := make([]gin.H, 0, maxRounds)
	var latest *models.AuditReport
	for i := 1; i <= maxRounds; i++ {
		auditContext, contextErr := h.buildAuditContext(pipelineCtx, chapter)
		if contextErr != nil {
			return nil, contextErr
		}
		report, aErr := h.audit.RunAudit(pipelineCtx, chapter, chapter.ProjectID, auditorCfg, auditContext)
		if aErr != nil {
			return nil, aErr
		}
		latest = report
		round := gin.H{"round": i, "audit": report, "rewritten": false}

		if report.Passed && report.AIProbability <= 0.67 {
			rounds = append(rounds, round)
			break
		}

		if i == maxRounds {
			rounds = append(rounds, round)
			break
		}

		rewritten := false

		if services.AuditReportRequiresNarrativeRevision(report) {
			narrativeRewrite, nrErr := h.bookRules.NarrativeRevise(pipelineCtx, chapter.ID, chapter.Content, report, reviserCfg)
			if nrErr == nil && narrativeRewrite != nil && narrativeRewrite.RewrittenText != "" &&
				narrativeRewrite.RewrittenText != chapter.Content {
				if err := h.chapters.CreateSnapshot(pipelineCtx, chapter.ID, "before_narrative_revise", fmt.Sprintf("narrative revise round %d", i)); err != nil {
					return nil, fmt.Errorf("snapshot before narrative revise: %w", err)
				}
				updated, upErr := h.chapters.UpdateContent(pipelineCtx, chapter.ID, narrativeRewrite.RewrittenText, "needs_recheck")
				if upErr != nil {
					return nil, fmt.Errorf("apply narrative revise: %w", upErr)
				}
				if err := h.chapters.CreateSnapshot(pipelineCtx, chapter.ID, "after_narrative_revise", fmt.Sprintf("narrative revise round %d", i)); err != nil {
					round["snapshot_warning"] = err.Error()
				}
				chapter = updated
				rewritten = true
				round["narrative_rewrite"] = narrativeRewrite
			} else if nrErr != nil {
				round["narrative_rewrite_error"] = nrErr.Error()
			}
		}

		if report.AIProbability > 0.67 {
			round["ai_cleanup_deferred"] = true
		}

		if !rewritten {
			rounds = append(rounds, round)
			break
		}

		round["rewritten"] = true
		rounds = append(rounds, round)
	}

	finalChapter, err := h.chapters.Get(pipelineCtx, chapterID)
	if err != nil {
		return nil, fmt.Errorf("reload chapter after audit revise: %w", err)
	}
	return gin.H{"chapter": finalChapter, "final_audit": latest, "rounds": rounds}, nil
}

func (h *Handler) AuditReviseChapter(c *gin.Context) {
	var req models.AuditReviseRequest
	if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	if req.LLMProfileID != "" && !h.userCanUseProfile(c, &req.LLMProfileID) {
		return
	}
	result, err := h.RunAuditRevisePipeline(c.Request.Context(), c.Param("id"), req)
	if err != nil {
		if errors.Is(err, workflow.ErrOptimisticLock) ||
			errors.Is(err, services.ErrQualityReviewEvidenceChanged) ||
			errors.Is(err, services.ErrNarrativeReviewEvidenceChanged) {
			c.JSON(409, gin.H{"error": err.Error(), "code": "WF_006", "message": "修订期间审查证据已变化，请重新运行。"})
			return
		}
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"data": result})
}

func (h *Handler) ListChapterSnapshots(c *gin.Context) {
	items, err := h.chapters.ListSnapshots(c.Request.Context(), c.Param("id"), 30)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"data": items})
}

func (h *Handler) RestoreChapterSnapshot(c *gin.Context) {
	var req models.RestoreChapterSnapshotRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	ch, err := h.chapters.RestoreFromSnapshot(c.Request.Context(), c.Param("id"), req.SnapshotID, req.Version)
	if err != nil {
		if errors.Is(err, workflow.ErrOptimisticLock) {
			c.JSON(409, gin.H{"error": err.Error(), "code": "WF_006", "message": "当前章节版本已变化，请刷新后再恢复快照。"})
			return
		}
		if writeChapterMutationConflict(c, err) {
			return
		}
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	if ch == nil {
		c.JSON(404, gin.H{"error": "snapshot not found"})
		return
	}
	c.JSON(200, gin.H{"data": ch})
}

func (h *Handler) GetChapterAuditReport(c *gin.Context) {
	report, err := h.audit.GetLatestReport(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	if report == nil {
		c.JSON(404, gin.H{"error": "no audit report found"})
		return
	}
	c.JSON(200, gin.H{"data": report})
}

// ── Anti-AI Rewrite ───────────────────────────────────────────────────────────

func normalizeCalibrationForbiddenPhrases(input []string) ([]string, error) {
	if len(input) > 100 {
		return nil, fmt.Errorf("calibration_forbidden_phrases accepts at most 100 items")
	}
	result := make([]string, 0, len(input))
	seen := make(map[string]struct{}, len(input))
	for _, value := range input {
		phrase := strings.TrimSpace(value)
		if phrase == "" || len([]rune(phrase)) > 80 {
			return nil, fmt.Errorf("calibration_forbidden_phrases items must contain 1-80 characters")
		}
		if _, exists := seen[phrase]; exists {
			continue
		}
		seen[phrase] = struct{}{}
		result = append(result, phrase)
	}
	return result, nil
}

const antiDetectContinuityMaxRunes = 8_000

func truncateAntiDetectContinuityText(input string, limit int) string {
	text := strings.TrimSpace(input)
	if text == "" || limit <= 0 {
		return ""
	}
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	head := limit / 2
	tail := limit - head
	return string(runes[:head]) + "\n...[middle continuity evidence truncated]...\n" + string(runes[len(runes)-tail:])
}

func buildAntiDetectContinuityContext(nextChapter *models.Chapter) string {
	if nextChapter == nil {
		return ""
	}
	summary := truncateAntiDetectContinuityText(nextChapter.Summary, antiDetectContinuityMaxRunes/3)
	contentLimit := antiDetectContinuityMaxRunes - len([]rune(summary))
	content := truncateAntiDetectContinuityText(nextChapter.Content, contentLimit)
	if summary == "" && content == "" {
		return ""
	}
	parts := []string{
		fmt.Sprintf("下一章已存在的承接：第 %d 章《%s》（状态 %s）。", nextChapter.ChapterNum, nextChapter.Title, nextChapter.Status),
	}
	if summary != "" {
		parts = append(parts, "承接摘要："+summary)
	}
	if content != "" {
		parts = append(parts, "承接正文证据："+content)
	}
	return strings.Join(parts, "\n")
}

func (h *Handler) AntiDetectChapter(c *gin.Context) {
	chapterID := c.Param("id")
	var req models.AntiDetectRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	if req.Intensity == "" {
		req.Intensity = "medium"
	}

	chapter, err := h.chapters.Get(c.Request.Context(), chapterID)
	if err != nil || chapter == nil {
		c.JSON(404, gin.H{"error": "chapter not found"})
		return
	}
	sourceText := chapter.Content
	if strings.TrimSpace(req.Text) != "" {
		sourceText = req.Text
	}
	if len(sourceText) > 2_000_000 {
		c.JSON(413, gin.H{"error": "anti-detect source text is too large"})
		return
	}
	if len(req.CalibrationFeedback) > 100_000 {
		c.JSON(413, gin.H{"error": "anti-detect calibration feedback is too large"})
		return
	}
	forbiddenPhrases, err := normalizeCalibrationForbiddenPhrases(req.CalibrationForbiddenPhrases)
	if err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	rewriteCtx := gateway.WithSessionID(c.Request.Context(), taskSessionID("anti_detect_rewrite", chapter.ProjectID, &chapter.ChapterNum, "manual"))
	rewriteCtx, settings, err := services.EnsureProjectGenerationSettings(rewriteCtx, h.projects.DB(), chapter.ProjectID)
	if errors.Is(err, services.ErrProjectNotFound) {
		c.JSON(404, gin.H{"error": "project not found"})
		return
	}
	if err != nil {
		c.JSON(500, gin.H{"error": "failed to load project generation settings: " + err.Error()})
		return
	}
	c.Request = c.Request.WithContext(rewriteCtx)

	llmCfg, ok := h.resolveRequestedAgentLLMConfig(c, "reviser", chapter.ProjectID, req.LLMProfileID, settings)
	if !ok {
		return
	}

	rules, err := h.bookRules.Get(rewriteCtx, chapter.ProjectID)
	if err != nil {
		c.JSON(500, gin.H{"error": "load book rules: " + err.Error()})
		return
	}
	project, err := h.projects.Get(rewriteCtx, chapter.ProjectID)
	if err != nil {
		c.JSON(500, gin.H{"error": "load project rewrite constraints: " + err.Error()})
		return
	}
	if project == nil {
		c.JSON(404, gin.H{"error": "project not found"})
		return
	}
	outline, err := h.outlines.GetChapterOutline(rewriteCtx, chapter.ProjectID, chapter.ChapterNum)
	if err != nil {
		c.JSON(500, gin.H{"error": "load chapter rewrite contract: " + err.Error()})
		return
	}
	storyContract := ""
	if outline != nil {
		storyContract = string(outline.Content)
	}
	nextChapter, err := h.chapters.GetByProjectAndNum(rewriteCtx, chapter.ProjectID, chapter.ChapterNum+1)
	if err != nil {
		c.JSON(500, gin.H{"error": "load downstream rewrite continuity: " + err.Error()})
		return
	}
	continuityContext := buildAntiDetectContinuityContext(nextChapter)
	wordsMin, wordsMax := services.ResolveProjectChapterWordRange(project.ChapterWords, 0, 0)

	result, err := h.bookRules.AntiDetectRewrite(
		rewriteCtx, chapterID, sourceText, req.Intensity, rules, llmCfg,
		services.AntiDetectRewriteConstraints{
			StoryContract: storyContract, ContinuityContext: continuityContext,
			CalibrationFeedback: req.CalibrationFeedback,
			TargetCharsMin:      wordsMin,
			TargetCharsMax:      wordsMax, TargetCharsGoal: project.ChapterWords,
			CalibrationSegments:         req.CalibrationSegments,
			CalibrationForbiddenPhrases: forbiddenPhrases,
			ContractVerificationMode:    req.ContractVerificationMode,
			ReturnBestEffort:            req.ReturnBestEffort,
		},
	)
	if err != nil {
		c.JSON(502, gin.H{"error": "anti-detect rewrite failed: " + err.Error()})
		return
	}
	c.JSON(200, gin.H{"data": result})
}

// ── Book Rules ────────────────────────────────────────────────────────────────

func (h *Handler) GetBookRules(c *gin.Context) {
	rules, err := h.bookRules.Get(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"data": rules})
}

func (h *Handler) UpdateBookRules(c *gin.Context) {
	var req models.UpdateBookRulesRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	rules, err := h.bookRules.Upsert(c.Request.Context(), c.Param("id"), req)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"data": rules})
}

// ── Creative Brief ────────────────────────────────────────────────────────────

func (h *Handler) GenerateCreativeBrief(c *gin.Context) {
	projectID := c.Param("id")
	var req models.CreativeBriefRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	briefCtx := gateway.WithSessionID(c.Request.Context(), taskSessionID("creative_brief", projectID, nil, "manual"))
	briefCtx, settings, err := services.EnsureProjectGenerationSettings(briefCtx, h.projects.DB(), projectID)
	if errors.Is(err, services.ErrProjectNotFound) {
		c.JSON(404, gin.H{"error": "project not found"})
		return
	}
	if err != nil {
		c.JSON(500, gin.H{"error": "failed to load project generation settings: " + err.Error()})
		return
	}
	c.Request = c.Request.WithContext(briefCtx)

	llmCfg, ok := h.resolveRequestedAgentLLMConfig(c, "planner", projectID, req.LLMProfileID, settings)
	if !ok {
		return
	}

	result, err := h.bookRules.GenerateFromBrief(briefCtx, projectID, req, llmCfg)
	if err != nil {
		c.JSON(502, gin.H{"error": "creative brief failed: " + err.Error()})
		return
	}

	if result.RulesContent != "" || result.StyleGuide != "" {
		antiJSON, err := json.Marshal(result.AntiAIWordlist)
		if err != nil {
			c.JSON(500, gin.H{"error": "encode generated anti-AI wordlist: " + err.Error()})
			return
		}
		bannedJSON, err := json.Marshal(result.BannedPatterns)
		if err != nil {
			c.JSON(500, gin.H{"error": "encode generated banned patterns: " + err.Error()})
			return
		}
		if _, err := h.bookRules.Upsert(briefCtx, projectID, models.UpdateBookRulesRequest{
			RulesContent:   result.RulesContent,
			StyleGuide:     result.StyleGuide,
			AntiAIWordlist: antiJSON,
			BannedPatterns: bannedJSON,
		}); err != nil {
			c.JSON(500, gin.H{"error": "save generated book rules: " + err.Error()})
			return
		}
	}

	// Save world bible — remap creative-brief field names to standard world_bibles keys.
	if len(result.WorldBible) > 0 {
		mapped := make(map[string]interface{}, len(result.WorldBible))
		for k, v := range result.WorldBible {
			switch k {
			case "world_overview":
				mapped["world_view"] = v
			case "key_locations":
				mapped["geography"] = v
			case "core_conflicts":
				mapped["core_conflict"] = v
			default:
				mapped[k] = v
			}
		}
		wbJSON, err := json.Marshal(mapped)
		if err != nil {
			c.JSON(500, gin.H{"error": "encode generated world bible: " + err.Error()})
			return
		}
		if _, err := h.worldBibles.Update(briefCtx, projectID, wbJSON); err != nil {
			c.JSON(500, gin.H{"error": "save generated world bible: " + err.Error()})
			return
		}
	}

	c.JSON(200, gin.H{"data": result})
}
