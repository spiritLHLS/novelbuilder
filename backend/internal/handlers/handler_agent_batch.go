package handlers

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
	"github.com/novelbuilder/backend/internal/services"
	"github.com/novelbuilder/backend/internal/workflow"
	"go.uber.org/zap"
)

type BatchAgentRunHTTPRequest struct {
	ChapterNums        []int                             `json:"chapter_nums" binding:"required"`
	OutlineHints       map[string]string                 `json:"outline_hints"`
	LLMProfileID       string                            `json:"llm_profile_id"`
	MaxRetries         int                               `json:"max_retries"`
	MinQuality         float64                           `json:"min_quality_score"`
	GenerationSettings *models.ProjectGenerationSettings `json:"generation_settings,omitempty"`
}

func (h *Handler) populateAgentOutlineHints(
	ctx context.Context,
	projectID string,
	chapterNums []int,
	hints map[string]string,
) error {
	if len(chapterNums) == 0 {
		return nil
	}
	rows, err := h.projects.DB().Query(ctx,
		`SELECT order_num, title, content
		 FROM outlines
		 WHERE project_id=$1 AND level='chapter' AND source_ref_id IS NULL
		   AND order_num BETWEEN $2 AND $3
		 ORDER BY order_num`,
		projectID, chapterNums[0], chapterNums[len(chapterNums)-1])
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var chapterNum int
		var title string
		var content []byte
		if err := rows.Scan(&chapterNum, &title, &content); err != nil {
			return err
		}
		key := strconv.Itoa(chapterNum)
		if strings.TrimSpace(hints[key]) != "" {
			continue
		}
		title = services.CanonicalChapterTitle(title, chapterNum)
		hints[key] = strings.TrimSpace(title + "\n" + string(content))
	}
	return rows.Err()
}

func (h *Handler) AgentBatchRun(c *gin.Context) {
	projectID := c.Param("id")
	var req BatchAgentRunHTTPRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	if len(req.ChapterNums) == 0 {
		c.JSON(400, gin.H{"error": "chapter_nums must not be empty"})
		return
	}
	if len(req.ChapterNums) > 200 {
		c.JSON(400, gin.H{"error": "chapter_nums must not exceed 200 entries"})
		return
	}
	req.MaxRetries = 0
	if req.MinQuality == 0 {
		req.MinQuality = 0.7
	}
	if req.MinQuality < 0.5 || req.MinQuality > 1 {
		c.JSON(400, gin.H{"error": "min_quality_score must be between 0.5 and 1"})
		return
	}
	seenChapters := make(map[int]struct{}, len(req.ChapterNums))
	previous := 0
	for _, chapterNum := range req.ChapterNums {
		if chapterNum <= 0 {
			c.JSON(400, gin.H{"error": "chapter numbers must be positive"})
			return
		}
		if _, duplicate := seenChapters[chapterNum]; duplicate {
			c.JSON(400, gin.H{"error": "chapter_nums must not contain duplicates"})
			return
		}
		if previous > 0 && chapterNum <= previous {
			c.JSON(400, gin.H{"error": "chapter_nums must be strictly increasing"})
			return
		}
		if previous > 0 && chapterNum != previous+1 {
			c.JSON(400, gin.H{"error": "chapter_nums must form a contiguous range"})
			return
		}
		seenChapters[chapterNum] = struct{}{}
		previous = chapterNum
	}
	for rawChapter, hint := range req.OutlineHints {
		chapterNum, err := strconv.Atoi(rawChapter)
		if err != nil {
			c.JSON(400, gin.H{"error": "outline_hints keys must be chapter numbers"})
			return
		}
		if _, ok := seenChapters[chapterNum]; !ok {
			c.JSON(400, gin.H{"error": "outline_hints contains a chapter outside chapter_nums"})
			return
		}
		if len([]rune(hint)) > 200_000 {
			c.JSON(400, gin.H{"error": "outline hint exceeds 200000 characters"})
			return
		}
	}
	if len(req.ChapterNums) > 1 && h.workflow.IsStrictReview(c.Request.Context(), projectID) {
		c.JSON(409, gin.H{
			"code": "WF_007", "error": workflow.ErrStrictReviewRequired.Error(),
			"message": "严格审核模式下请逐章生成、审计并批准，不允许后台批量跨过审核门。",
		})
		return
	}
	if err := h.workflow.CanGenerateThroughChapter(c.Request.Context(), projectID, req.ChapterNums[len(req.ChapterNums)-1]); err != nil {
		writeChapterGenerationWorkflowConflict(c, err)
		return
	}
	nextChapter, err := h.chapters.NextChapterNum(c.Request.Context(), projectID)
	if err != nil {
		c.JSON(500, gin.H{"error": "failed to determine next chapter number"})
		return
	}
	if req.ChapterNums[0] != nextChapter {
		c.JSON(409, gin.H{
			"error":            fmt.Sprintf("batch must start at the next writable chapter %d", nextChapter),
			"next_chapter_num": nextChapter,
		})
		return
	}

	project, err := h.projects.Get(c.Request.Context(), projectID)
	if err != nil {
		c.JSON(500, gin.H{"error": "failed to load project language"})
		return
	}
	if project == nil {
		c.JSON(404, gin.H{"error": "project not found"})
		return
	}
	settingsCtx, settings, err := services.EnsureProjectGenerationSettings(
		c.Request.Context(), h.projects.DB(), projectID,
	)
	if err != nil {
		c.JSON(500, gin.H{"error": "failed to load project generation settings: " + err.Error()})
		return
	}
	c.Request = c.Request.WithContext(settingsCtx)
	req.GenerationSettings = &settings
	llmCfg, ok := h.resolveRequestedAgentLLMConfig(c, "writer", projectID, req.LLMProfileID, settings)
	if !ok {
		return
	}

	if req.OutlineHints == nil {
		req.OutlineHints = map[string]string{}
	}
	if err := h.populateAgentOutlineHints(c.Request.Context(), projectID, req.ChapterNums, req.OutlineHints); err != nil {
		if errors.Is(err, context.Canceled) {
			return
		}
		c.JSON(500, gin.H{"error": "failed to load chapter outlines: " + err.Error()})
		return
	}
	batchRange := fmt.Sprintf("%d-%d", req.ChapterNums[0], req.ChapterNums[len(req.ChapterNums)-1])
	llmCfg = injectTaskSession(llmCfg, taskSessionID("batch_generate_chapter", projectID, nil, batchRange))

	batchReq := models.BatchAgentRunRequest{
		ChapterNums:        req.ChapterNums,
		Language:           project.Language,
		OutlineHints:       req.OutlineHints,
		LLMConfig:          llmCfg,
		MaxRetries:         req.MaxRetries,
		MinQuality:         req.MinQuality,
		GenerationSettings: req.GenerationSettings,
	}

	batchID := uuid.NewString()
	if err := h.reserveAgentSession(c.Request.Context(), batchID, projectID, "batch_generate_chapter", req); err != nil {
		if errors.Is(err, errAgentWriterBusy) || errors.Is(err, errAgentProjectNotActive) || errors.Is(err, errAgentProjectUnavailable) {
			c.JSON(409, gin.H{"error": err.Error()})
		} else if errors.Is(err, database.ErrNoRows) {
			c.JSON(404, gin.H{"error": "project not found"})
		} else {
			h.logger.Error("reserve batch agent session", zap.String("batch_id", batchID), zap.Error(err))
			c.JSON(500, gin.H{"error": "failed to reserve batch agent session"})
		}
		return
	}
	returnedBatchID, err := h.sidecar.RunBatchAgent(c.Request.Context(), projectID, batchReq, batchID)
	if err != nil {
		_ = h.abortStartingAgentSession(batchID, err)
		h.logger.Error("batch agent run failed", zap.Error(err))
		c.JSON(502, gin.H{"error": "agent service unavailable: " + err.Error()})
		return
	}
	if returnedBatchID != batchID {
		err = fmt.Errorf("sidecar returned batch id %q for reserved id %q", returnedBatchID, batchID)
		_ = h.abortStartingAgentSession(batchID, err)
		c.JSON(502, gin.H{"error": err.Error()})
		return
	}
	if err := h.markAgentSessionRunning(c.Request.Context(), batchID); err != nil {
		_ = h.abortStartingAgentSession(batchID, err)
		h.logger.Error("activate batch agent session", zap.String("batch_id", batchID), zap.Error(err))
		c.JSON(500, gin.H{"error": "failed to activate batch agent session"})
		return
	}
	h.startAgentSessionMonitor(batchID, true)
	c.JSON(202, gin.H{"batch_id": batchID, "status": "running", "total": len(req.ChapterNums)})
}
