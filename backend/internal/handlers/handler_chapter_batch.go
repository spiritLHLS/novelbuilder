package handlers

import (
	"encoding/json"
	"errors"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/novelbuilder/backend/internal/models"
	"github.com/novelbuilder/backend/internal/services"
	"github.com/novelbuilder/backend/internal/workflow"
	"go.uber.org/zap"
)

// BatchGenerateRequest is the body for POST /projects/:id/chapters/batch-generate.
type BatchGenerateRequest struct {
	Count           int      `json:"count"`             // number of chapters; used when VolumeID is not set
	VolumeID        *string  `json:"volume_id"`         // generate all chapters in this volume (chapter_start … chapter_end)
	TargetWords     int      `json:"target_words"`      // fill the project to this total word count
	OutlineHints    []string `json:"outline_hints"`     // optional per-chapter hints (in order)
	ChapterWordsMin int      `json:"chapter_words_min"` // per-chapter word floor (0 = derive from project target)
	ChapterWordsMax int      `json:"chapter_words_max"` // per-chapter word ceiling (0 = derive from project target)
}

const maxSequentialBatchChapters = 10_000

func validateChapterGenerationRequest(c *gin.Context, req models.GenerateChapterRequest) bool {
	if err := services.ValidateGenerateChapterRequest(req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return false
	}
	return true
}

func writeChapterGenerationWorkflowConflict(c *gin.Context, err error) {
	code := "WF_000"
	message := err.Error()
	switch {
	case errors.Is(err, workflow.ErrBlueprintNotApproved):
		code, message = "WF_001", "请先在蓝图管理中审核通过当前蓝图，再生成章节。"
	case errors.Is(err, workflow.ErrPrevChapterNotApproved):
		code, message = "WF_002", "上一章尚未审核通过，暂不能继续。"
	case errors.Is(err, workflow.ErrPrevChapterQualityGate):
		code, message = "WF_009", "上一章短期审查已失效或未通过，请先完成复审。"
	case errors.Is(err, workflow.ErrVolumePlanExhausted):
		code, message = "WF_010", "已到规划卷末，请在互动构思中追加下一卷，或缩小生成范围。"
	case errors.Is(err, workflow.ErrVolumeGateClosed):
		code, message = "WF_003", "当前卷尚未通过卷级审核。"
	}
	c.JSON(409, gin.H{"error": err.Error(), "code": code, "message": message})
}

func (h *Handler) BatchGenerateChapters(c *gin.Context) {
	projectID := c.Param("id")
	var req BatchGenerateRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	if !validateChapterGenerationRequest(c, models.GenerateChapterRequest{
		ChapterWordsMin: req.ChapterWordsMin,
		ChapterWordsMax: req.ChapterWordsMax,
	}) {
		return
	}

	// Build an ordered list of chapter numbers to generate.
	var chapterNums []int
	outlineHints := map[string]string{}
	usesBlueprintRange := false

	if req.VolumeID != nil && *req.VolumeID != "" {
		if req.TargetWords > 0 {
			c.JSON(400, gin.H{"error": "target_words and volume_id cannot be used together"})
			return
		}
		// Volume-based: generate every chapter in [chapter_start, chapter_end].
		vol, err := h.volumes.Get(c.Request.Context(), *req.VolumeID)
		if err != nil {
			c.JSON(500, gin.H{"error": err.Error()})
			return
		}
		if vol == nil {
			c.JSON(404, gin.H{"error": "volume not found"})
			return
		}
		if vol.ProjectID != projectID {
			c.JSON(403, gin.H{"error": "volume does not belong to this project"})
			return
		}
		if vol.ChapterStart <= 0 || vol.ChapterEnd < vol.ChapterStart {
			c.JSON(400, gin.H{"error": "volume has no valid chapter range; set chapter_start and chapter_end first"})
			return
		}
		if vol.ChapterEnd-vol.ChapterStart+1 > maxSequentialBatchChapters {
			c.JSON(400, gin.H{"error": "a batch cannot contain more than 10000 chapters"})
			return
		}
		for i := vol.ChapterStart; i <= vol.ChapterEnd; i++ {
			chapterNums = append(chapterNums, i)
		}
		for idx, hint := range req.OutlineHints {
			if idx < len(chapterNums) {
				outlineHints[strconv.Itoa(chapterNums[idx])] = hint
			}
		}
	} else {
		// Count-based.
		count := req.Count
		// Determine the starting chapter before target planning so an existing
		// volume plan can constrain the exact remaining range.
		start, err := h.chapters.NextChapterNum(c.Request.Context(), projectID)
		if err != nil {
			c.JSON(500, gin.H{"error": "failed to determine next chapter number"})
			return
		}
		if req.TargetWords > 0 {
			if req.TargetWords < 10_000 || req.TargetWords > 100_000_000 {
				c.JSON(400, gin.H{"error": "target_words must be between 10000 and 100000000"})
				return
			}
			var currentWords, projectChapterWords int
			if err := h.projects.DB().QueryRow(c.Request.Context(),
				`SELECT COALESCE(SUM(c.word_count), 0), p.chapter_words
				 FROM projects p
				 LEFT JOIN chapters c ON c.project_id=p.id
				 WHERE p.id=$1
				 GROUP BY p.chapter_words`, projectID).Scan(&currentWords, &projectChapterWords); err != nil {
				c.JSON(404, gin.H{"error": "project not found"})
				return
			}
			remainingWords := req.TargetWords - currentWords
			if remainingWords <= 0 {
				latestChapter := start - 1
				boundary, boundaryErr := h.chapters.OutdatedQualityPolicyBoundary(
					c.Request.Context(), projectID, latestChapter,
				)
				if boundaryErr != nil {
					c.JSON(500, gin.H{"error": boundaryErr.Error()})
					return
				}
				if boundary == 0 {
					c.JSON(409, gin.H{
						"error":         "project already meets the requested target word count",
						"current_words": currentWords,
						"target_words":  req.TargetWords,
					})
					return
				}
				start = boundary
				count = latestChapter - boundary + 1
				usesBlueprintRange = true
			} else {
				averageWords := projectChapterWords
				if req.ChapterWordsMin > 0 && req.ChapterWordsMax > 0 {
					averageWords = (req.ChapterWordsMin + req.ChapterWordsMax) / 2
				}
				plannedEnd, hasVolumePlan, planErr := h.contiguousVolumePlanEnd(
					c.Request.Context(), projectID, start)
				if planErr != nil {
					c.JSON(409, gin.H{"error": planErr.Error()})
					return
				}
				plannedAvailable := plannedEnd - start + 1
				if hasVolumePlan && plannedAvailable <= 0 {
					writeChapterGenerationWorkflowConflict(c, workflow.ErrVolumePlanExhausted)
					return
				}
				count, err = services.CalculateTargetChapterCount(
					remainingWords, averageWords, plannedAvailable, hasVolumePlan)
				if err != nil {
					if errors.Is(err, services.ErrTargetExceedsPlannedCapacity) {
						c.JSON(409, gin.H{
							"error": "the target cannot fit in the remaining blueprint at the 20000-character chapter limit; extend the chapter plan",
						})
					} else {
						c.JSON(400, gin.H{"error": err.Error()})
					}
					return
				}
				if hasVolumePlan {
					selectedEnd := start + count - 1
					outlineCount, countErr := h.countChapterOutlines(c.Request.Context(), projectID, start, selectedEnd)
					if countErr != nil {
						c.JSON(500, gin.H{"error": countErr.Error()})
						return
					}
					if outlineCount != count {
						c.JSON(409, gin.H{
							"error":            "target-word generation requires a chapter outline for every selected planned chapter",
							"missing_outlines": count - outlineCount,
						})
						return
					}
				}
				usesBlueprintRange = hasVolumePlan
			}
		}
		if count <= 0 {
			c.JSON(400, gin.H{"error": "count must be at least 1"})
			return
		}
		if count > maxSequentialBatchChapters {
			c.JSON(400, gin.H{"error": "count must not exceed 10000"})
			return
		}
		for i := 0; i < count; i++ {
			chapterNums = append(chapterNums, start+i)
		}
		for idx, hint := range req.OutlineHints {
			if idx < len(chapterNums) {
				outlineHints[strconv.Itoa(chapterNums[idx])] = hint
			}
		}
	}

	if len(chapterNums) == 0 {
		c.JSON(400, gin.H{"error": "no chapters to generate"})
		return
	}
	nextChapter, err := h.chapters.NextChapterNum(c.Request.Context(), projectID)
	if err != nil {
		c.JSON(500, gin.H{"error": "failed to determine next chapter number"})
		return
	}
	if chapterNums[0] > nextChapter {
		c.JSON(409, gin.H{
			"error":            "batch range would create a chapter gap",
			"message":          "批量生成必须包含当前下一章，不能跳过尚未生成的章节。",
			"next_chapter_num": nextChapter,
		})
		return
	}
	for _, hint := range req.OutlineHints {
		if !validateChapterGenerationRequest(c, models.GenerateChapterRequest{
			ChapterWordsMin: req.ChapterWordsMin,
			ChapterWordsMax: req.ChapterWordsMax,
			ContextHint:     hint,
		}) {
			return
		}
	}
	if len(chapterNums) > 1 && h.workflow.IsStrictReview(c.Request.Context(), projectID) {
		c.JSON(409, gin.H{
			"code":    "WF_007",
			"error":   workflow.ErrStrictReviewRequired.Error(),
			"message": "严格审核模式下暂不支持批量生成多章，请逐章生成或先关闭严格审核",
		})
		return
	}

	if !h.ensureNoActiveChapterGeneration(c, projectID) {
		return
	}
	// New chapters use the same synchronous workflow gate as single-chapter
	// generation. Existing ranges are resume/recheck work and are validated by
	// the worker against their persisted chapter state.
	if chapterNums[0] == nextChapter {
		if err := h.workflow.CanGenerateThroughChapter(c.Request.Context(), projectID, chapterNums[len(chapterNums)-1]); err != nil {
			writeChapterGenerationWorkflowConflict(c, err)
			return
		}
	} else if last := chapterNums[len(chapterNums)-1]; last >= nextChapter {
		// Resuming a partly written volume may include the chapter whose
		// approval is pending. Leave that recovery to the worker.
		var outside bool
		if err := h.projects.DB().QueryRow(c.Request.Context(), `SELECT EXISTS(
			SELECT 1 FROM book_blueprints WHERE project_id=$1 AND plan_mode<>''
			AND $2>COALESCE((SELECT MAX(chapter_end) FROM volumes WHERE project_id=$1),0))`, projectID, last).Scan(&outside); err != nil {
			c.JSON(500, gin.H{"error": "读取分卷计划失败"})
			return
		}
		if outside {
			writeChapterGenerationWorkflowConflict(c, workflow.ErrVolumePlanExhausted)
			return
		}
	}
	if !h.ensureProjectActiveForChapterGeneration(c, projectID) {
		return
	}

	payload, err := json.Marshal(models.ChapterBatchGenerateTaskPayload{
		StartChapter:    chapterNums[0],
		EndChapter:      chapterNums[len(chapterNums)-1],
		NextChapter:     chapterNums[0],
		OutlineHints:    outlineHints,
		ChapterWordsMin: req.ChapterWordsMin,
		ChapterWordsMax: req.ChapterWordsMax,
		TargetWords:     req.TargetWords,
		CompletePlan:    usesBlueprintRange,
	})
	if err != nil {
		c.JSON(500, gin.H{"error": "failed to encode batch generation request"})
		return
	}
	task, err := h.taskQueue.Enqueue(c.Request.Context(), models.CreateTaskRequest{
		ProjectID:   projectID,
		TaskType:    "chapter_batch_generate",
		Payload:     payload,
		Priority:    5,
		MaxAttempts: 3,
	})
	if err != nil {
		if h.writeActiveChapterGenerationConflict(c, projectID) {
			return
		}
		h.logger.Error("failed to enqueue batch chapter generation",
			zap.String("project_id", projectID),
			zap.Error(err))
		c.JSON(taskQueueEnqueueHTTPStatus(err), gin.H{"error": err.Error()})
		return
	}
	c.JSON(202, gin.H{
		"status":               "queued",
		"task_id":              task.ID,
		"task_ids":             []string{task.ID},
		"total":                len(chapterNums),
		"chapter_nums":         chapterNums,
		"uses_blueprint_range": usesBlueprintRange,
		"message":              "顺序批量生成任务已创建，请在任务队列查看进度",
	})
}

var chapterGenerationTaskTypes = []string{
	"chapter_generate",
	"chapter_regenerate",
	"generate_next_chapter",
	"chapter_batch_generate",
}

// ensureProjectActiveForChapterGeneration treats a deliberate write request as
// starting a freshly configured draft. Paused and terminal projects must be
// resumed through their explicit lifecycle action so a stale UI request cannot
// restart work that a user intentionally stopped.
func (h *Handler) ensureProjectActiveForChapterGeneration(c *gin.Context, projectID string) bool {
	_, err := h.projects.TransitionStatus(c.Request.Context(), projectID, "active", "draft", "active")
	if err == nil {
		return true
	}
	if errors.Is(err, services.ErrProjectNotFound) {
		c.JSON(404, gin.H{"error": "project not found"})
		return false
	}
	if errors.Is(err, services.ErrInvalidProjectTransition) {
		c.JSON(409, gin.H{
			"error":   err.Error(),
			"message": "项目已暂停或结束；请先在项目页执行恢复、重置或新建项目后再生成章节。",
		})
		return false
	}
	c.JSON(500, gin.H{"error": err.Error()})
	return false
}

func (h *Handler) ensureNoActiveChapterGeneration(c *gin.Context, projectID string) bool {
	active, err := h.taskQueue.HasAnyActiveTask(
		c.Request.Context(), projectID, chapterGenerationTaskTypes,
	)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return false
	}
	if active {
		c.JSON(409, gin.H{
			"error":   "a chapter generation task is already active for this project",
			"message": "该项目已有章节生成任务在执行，请等待完成或先暂停、取消现有任务。",
		})
		return false
	}
	return true
}

func (h *Handler) writeActiveChapterGenerationConflict(c *gin.Context, projectID string) bool {
	active, err := h.taskQueue.HasAnyActiveTask(
		c.Request.Context(), projectID, chapterGenerationTaskTypes,
	)
	if err == nil && active {
		c.JSON(409, gin.H{
			"error":   "a chapter generation task is already active for this project",
			"message": "该项目已有章节生成任务在执行，请等待完成或先暂停、取消现有任务。",
		})
		return true
	}
	return false
}
