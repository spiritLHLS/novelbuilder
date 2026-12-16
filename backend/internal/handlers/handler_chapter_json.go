package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/novelbuilder/backend/internal/services"
	"github.com/novelbuilder/backend/internal/workflow"
)

const maxChapterJSONImportBytes = 64 << 20

type chapterJSONImportItem struct {
	ChapterNum           int             `json:"chapter_num"`
	Title                string          `json:"title"`
	Content              string          `json:"content"`
	WordCount            int             `json:"word_count"`
	Summary              string          `json:"summary"`
	QualityReport        json.RawMessage `json:"quality_report"`
	OriginalityScore     float64         `json:"originality_score"`
	GenreComplianceScore float64         `json:"genre_compliance_score"`
	GenreViolations      json.RawMessage `json:"genre_violations"`
	Status               string          `json:"status"`
	Version              int             `json:"version"`
	ReviewComment        string          `json:"review_comment"`
}

type chapterJSONBundle struct {
	Version          int                     `json:"version"`
	ProjectID        string                  `json:"project_id,omitempty"`
	ExportedAt       time.Time               `json:"exported_at,omitempty"`
	Chapters         []chapterJSONImportItem `json:"chapters"`
	ExpectedRevision *string                 `json:"expected_chapter_revision,omitempty"`
}

func (h *Handler) ExportChaptersJSON(c *gin.Context) {
	projectID := c.Param("id")
	chapters, err := h.chapters.List(c.Request.Context(), projectID)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.Header("Content-Disposition", `attachment; filename="chapters.json"`)
	items := make([]chapterJSONImportItem, 0, len(chapters))
	for _, chapter := range chapters {
		items = append(items, chapterJSONImportItem{
			ChapterNum:           chapter.ChapterNum,
			Title:                chapter.Title,
			Content:              chapter.Content,
			WordCount:            chapter.WordCount,
			Summary:              chapter.Summary,
			QualityReport:        chapter.QualityReport,
			OriginalityScore:     chapter.OriginalityScore,
			GenreComplianceScore: chapter.GenreComplianceScore,
			GenreViolations:      chapter.GenreViolations,
			Status:               chapter.Status,
			Version:              chapter.Version,
			ReviewComment:        chapter.ReviewComment,
		})
	}
	c.JSON(200, chapterJSONBundle{
		Version: 1, ProjectID: projectID, ExportedAt: time.Now().UTC(), Chapters: items,
	})
}

func (h *Handler) ImportChaptersJSON(c *gin.Context) {
	projectID := c.Param("id")
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxChapterJSONImportBytes)
	var body chapterJSONBundle
	decoder := json.NewDecoder(c.Request.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "chapter JSON bundle exceeds 64 MiB"})
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid chapter JSON bundle: " + err.Error()})
		return
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid chapter JSON bundle: trailing JSON data"})
		return
	}
	if body.Version != 1 {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("unsupported chapter JSON bundle version %d", body.Version)})
		return
	}
	items := make([]services.ChapterJSONImportItem, 0, len(body.Chapters))
	for _, item := range body.Chapters {
		// Exported counts, review verdicts, scores, and versions are useful for
		// archive/acceptance inspection but are not trusted on import. The service
		// recomputes length and resets derived review state for the new project.
		items = append(items, services.ChapterJSONImportItem{
			ChapterNum: item.ChapterNum,
			Title:      item.Title,
			Content:    item.Content,
			Summary:    item.Summary,
			Status:     item.Status,
		})
	}
	var revision string
	if body.ExpectedRevision != nil {
		revision = *body.ExpectedRevision
		if len(revision) != 64 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid expected_chapter_revision"})
			return
		}
	}
	if err := h.chapters.ImportJSONChaptersAtRevision(c.Request.Context(), projectID, items, revision); err != nil {
		if errors.Is(err, workflow.ErrOptimisticLock) {
			c.JSON(http.StatusConflict, gin.H{"error": err.Error(), "code": "WF_006", "message": "确认期间章节列表已变化，本次没有导入。请核对最新章节后重新选择文件。"})
			return
		}
		status := http.StatusInternalServerError
		if errors.Is(err, services.ErrInvalidChapterJSONImport) {
			status = http.StatusBadRequest
		} else if errors.Is(err, services.ErrChapterHasSettledSuccessors) ||
			errors.Is(err, services.ErrChapterPublishedExternally) ||
			errors.Is(err, services.ErrChapterMutationBusy) {
			status = http.StatusConflict
		}
		c.JSON(status, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"status": "imported", "count": len(body.Chapters)})
}
