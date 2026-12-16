package handlers

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/novelbuilder/backend/internal/models"
	"github.com/novelbuilder/backend/internal/services"
	"go.uber.org/zap"
)

const (
	referenceDownloadErrorMaxRunes = 4_000
)

// fetchImportHTTPClient is used for the long-lived SSE stream from the sidecar.
// The dial, response-header, and idle phases are bounded independently because
// a large book can legitimately stream for many minutes.
var fetchImportHTTPClient = &http.Client{
	Transport: &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ResponseHeaderTimeout: 60 * time.Second,
		IdleConnTimeout:       90 * time.Second,
	},
}

func boundedReferenceDownloadError(message string) string {
	message = strings.TrimSpace(message)
	if message == "" {
		return "reference download failed"
	}
	runes := []rune(message)
	if len(runes) > referenceDownloadErrorMaxRunes {
		message = string(runes[:referenceDownloadErrorMaxRunes])
	}
	return message
}

func referenceDownloadEventInt(event map[string]interface{}, field string) (int, bool) {
	value, ok := event[field].(float64)
	if !ok || value < 0 || value > 5_000 || math.Trunc(value) != value {
		return 0, false
	}
	return int(value), true
}

func (h *Handler) markReferenceDownloadFailed(parent context.Context, refID, message string) {
	if parent != nil && errors.Is(parent.Err(), context.Canceled) {
		return
	}
	detached := context.Background()
	if parent != nil {
		detached = context.WithoutCancel(parent)
	}
	failedCtx, cancel := context.WithTimeout(detached, 5*time.Second)
	defer cancel()
	if err := h.references.MarkFetchFailed(failedCtx, refID, boundedReferenceDownloadError(message)); err != nil && h.logger != nil {
		h.logger.Warn("failed to persist reference download failure", zap.String("ref_id", refID), zap.Error(err))
	}
}

func (h *Handler) FetchImportReference(c *gin.Context) {
	projectID := c.Param("id")
	var body struct {
		Site       string   `json:"site" binding:"required"`
		BookID     string   `json:"book_id" binding:"required"`
		Title      string   `json:"title"`
		Author     string   `json:"author"`
		Genre      string   `json:"genre"`
		ChapterIDs []string `json:"chapter_ids" binding:"required"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	if len(body.ChapterIDs) == 0 {
		c.JSON(400, gin.H{"error": "chapter_ids must not be empty"})
		return
	}
	if len(body.ChapterIDs) > 5000 {
		c.JSON(400, gin.H{"error": "chapter_ids exceeds the 5000 chapter limit"})
		return
	}
	seenChapterIDs := make(map[string]struct{}, len(body.ChapterIDs))
	for index, chapterID := range body.ChapterIDs {
		chapterID = strings.TrimSpace(chapterID)
		if chapterID == "" {
			c.JSON(400, gin.H{"error": "chapter_ids must not contain empty values"})
			return
		}
		if _, duplicate := seenChapterIDs[chapterID]; duplicate {
			c.JSON(400, gin.H{"error": "chapter_ids must not contain duplicates"})
			return
		}
		seenChapterIDs[chapterID] = struct{}{}
		body.ChapterIDs[index] = chapterID
	}

	ref, taskID, err := h.references.CreateDownloadTask(c.Request.Context(),
		projectID, body.Title, body.Author, body.Genre,
		body.Site, body.BookID, body.ChapterIDs)
	if err != nil {
		if errors.Is(err, services.ErrInvalidReferenceDownload) {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		if errors.Is(err, services.ErrProjectTaskUnavailable) {
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
			return
		}
		c.JSON(500, gin.H{"error": "failed to create download task: " + err.Error()})
		return
	}
	h.logger.Info("reference download task queued", zap.String("ref_id", ref.ID), zap.String("task_id", taskID))
	c.JSON(202, gin.H{
		"ref_id":      ref.ID,
		"task_id":     taskID,
		"status":      "downloading",
		"fetch_total": len(body.ChapterIDs),
	})
}

// RunReferenceDownload calls the sidecar stream and persists each chapter.
func (h *Handler) RunReferenceDownload(ctx context.Context, refID, sidecarURL, site, bookID, title, author string, chapterIDs []string) error {
	markFailed := func(message string) {
		h.markReferenceDownloadFailed(ctx, refID, message)
	}
	ref, err := h.references.Get(ctx, refID)
	if err != nil {
		markFailed("load reference download task: " + err.Error())
		return fmt.Errorf("load reference download task: %w", err)
	}
	if ref == nil {
		return fmt.Errorf("reference download task not found")
	}
	if strings.TrimSpace(site) != ref.FetchSite || strings.TrimSpace(bookID) != ref.FetchBookID {
		message := "reference download task source does not match the persisted reference"
		markFailed(message)
		return errors.New(message)
	}
	site, bookID, title, author = ref.FetchSite, ref.FetchBookID, ref.Title, ref.Author
	var allChapterIDs []string
	if err := json.Unmarshal(ref.FetchChapterIDs, &allChapterIDs); err != nil || len(allChapterIDs) == 0 {
		message := "reference download has invalid original chapter list"
		markFailed(message)
		return errors.New(message)
	}
	if ref.FetchTotal != len(allChapterIDs) {
		message := fmt.Sprintf("reference download total %d does not match %d recorded chapter ids", ref.FetchTotal, len(allChapterIDs))
		markFailed(message)
		return errors.New(message)
	}
	chapterNumberByID := make(map[string]int, len(allChapterIDs))
	for index, rawChapterID := range allChapterIDs {
		chapterID := strings.TrimSpace(rawChapterID)
		if chapterID == "" {
			message := "reference download original chapter list contains an empty id"
			markFailed(message)
			return errors.New(message)
		}
		if _, duplicate := chapterNumberByID[chapterID]; duplicate {
			message := fmt.Sprintf("reference download original chapter list contains duplicate id %q", chapterID)
			markFailed(message)
			return errors.New(message)
		}
		chapterNumberByID[chapterID] = index + 1
		allChapterIDs[index] = chapterID
	}
	requested := make(map[string]struct{}, len(chapterIDs))
	for index, rawChapterID := range chapterIDs {
		chapterID := strings.TrimSpace(rawChapterID)
		if _, ok := chapterNumberByID[chapterID]; !ok {
			message := fmt.Sprintf("requested chapter %q is not part of the reference download", chapterID)
			markFailed(message)
			return errors.New(message)
		}
		if _, duplicate := requested[chapterID]; duplicate {
			message := fmt.Sprintf("requested chapter list contains duplicate id %q", chapterID)
			markFailed(message)
			return errors.New(message)
		}
		requested[chapterID] = struct{}{}
		chapterIDs[index] = chapterID
	}
	if len(requested) == 0 {
		message := "reference download requested chapter list is empty"
		markFailed(message)
		return errors.New(message)
	}
	existingChapters, err := h.references.ListChapters(ctx, refID)
	if err != nil {
		markFailed("load existing reference chapters: " + err.Error())
		return fmt.Errorf("load existing reference chapters: %w", err)
	}
	savedChapterIDs := make(map[string]struct{}, len(existingChapters)+len(chapterIDs))
	for _, chapter := range existingChapters {
		expectedNumber, known := chapterNumberByID[chapter.ChapterID]
		if !known {
			markFailed(fmt.Sprintf("stored chapter %q is not part of the original download", chapter.ChapterID))
			return fmt.Errorf("stored chapter %q is not part of the original download", chapter.ChapterID)
		}
		if expectedNumber != chapter.ChapterNo {
			markFailed(fmt.Sprintf("stored chapter %q has an inconsistent chapter number", chapter.ChapterID))
			return fmt.Errorf("stored chapter %q has number %d, expected %d", chapter.ChapterID, chapter.ChapterNo, expectedNumber)
		}
		if _, duplicate := savedChapterIDs[chapter.ChapterID]; duplicate {
			markFailed(fmt.Sprintf("stored reference contains duplicate chapter id %q", chapter.ChapterID))
			return fmt.Errorf("stored reference contains duplicate chapter id %q", chapter.ChapterID)
		}
		savedChapterIDs[chapter.ChapterID] = struct{}{}
	}
	if err := h.references.SetFetchStatus(ctx, refID, "downloading"); err != nil {
		return fmt.Errorf("mark reference download running: %w", err)
	}

	reqBody, err := json.Marshal(map[string]interface{}{
		"site": site, "book_id": bookID, "title": title, "author": author, "chapter_ids": chapterIDs,
	})
	if err != nil {
		markFailed("failed to encode sidecar request: " + err.Error())
		return fmt.Errorf("encode sidecar download request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(sidecarURL, "/")+"/novels/fetch-import", bytes.NewReader(reqBody))
	if err != nil {
		markFailed("failed to build sidecar request: " + err.Error())
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := fetchImportHTTPClient.Do(httpReq)
	if err != nil {
		markFailed("sidecar unavailable: " + err.Error())
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, readErr := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		message := fmt.Sprintf("sidecar download failed with HTTP %d", resp.StatusCode)
		if readErr != nil {
			message += ": failed to read error response"
		}
		markFailed(message)
		return errors.New(boundedReferenceDownloadError(message))
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64<<10), 8<<20)
	progressDone := 0
	totalChapters := len(chapterIDs)
	received := make(map[string]struct{}, totalChapters)
	pending := make([]models.ReferenceChapter, 0, services.ReferenceDownloadBatchSize)
	flushPending := func() error {
		if len(pending) == 0 {
			return nil
		}
		storedCount, err := h.references.SaveDownloadedChapterBatch(ctx, refID, pending)
		if err != nil {
			return err
		}
		for _, chapter := range pending {
			savedChapterIDs[chapter.ChapterID] = struct{}{}
		}
		if storedCount != len(savedChapterIDs) {
			return fmt.Errorf("stored chapter count %d does not match %d known ids", storedCount, len(savedChapterIDs))
		}
		pending = pending[:0]
		return nil
	}
	failDownload := func(message string, cause error) error {
		if flushErr := flushPending(); flushErr != nil {
			message = message + "; failed to persist preceding chapters: " + flushErr.Error()
			cause = flushErr
		}
		markFailed(message)
		if cause != nil {
			return fmt.Errorf("%s: %w", boundedReferenceDownloadError(message), cause)
		}
		return errors.New(boundedReferenceDownloadError(message))
	}
	h.logger.Info("background download started", zap.String("ref_id", refID), zap.String("title", title), zap.Int("total_chapters", totalChapters))

	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			continue
		}
		var event map[string]interface{}
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			return failDownload("download stream returned malformed JSON", err)
		}
		eventType, _ := event["type"].(string)
		switch eventType {
		case "progress":
			done, ok := referenceDownloadEventInt(event, "done")
			if !ok || done < progressDone || done > totalChapters {
				return failDownload("download stream returned invalid progress", nil)
			}
			if _, present := event["total"]; present {
				reportedTotal, valid := referenceDownloadEventInt(event, "total")
				if !valid || reportedTotal != totalChapters {
					return failDownload("download stream returned an inconsistent progress total", nil)
				}
			}
			progressDone = done
		case "chapter":
			chapterID, idOK := event["chapter_id"].(string)
			chapterTitle, titleOK := event["title"].(string)
			content, contentOK := event["content"].(string)
			chapterID = strings.TrimSpace(chapterID)
			chapterNo, known := chapterNumberByID[chapterID]
			_, wasRequested := requested[chapterID]
			if !idOK || !titleOK || !contentOK || !known || !wasRequested || strings.TrimSpace(content) == "" {
				err := fmt.Errorf("sidecar returned invalid chapter payload for %q", chapterID)
				return failDownload(err.Error(), err)
			}
			if _, duplicate := received[chapterID]; duplicate {
				err := fmt.Errorf("sidecar returned duplicate chapter payload for %q", chapterID)
				return failDownload(err.Error(), err)
			}
			received[chapterID] = struct{}{}
			pending = append(pending, models.ReferenceChapter{
				ChapterNo: chapterNo, ChapterID: chapterID, Title: chapterTitle, Content: content,
			})
			if len(pending) == services.ReferenceDownloadBatchSize {
				if err := flushPending(); err != nil {
					markFailed("save downloaded chapter batch: " + err.Error())
					return fmt.Errorf("save downloaded chapter batch: %w", err)
				}
			}
		case "log":
			message, _ := event["message"].(string)
			level, _ := event["level"].(string)
			if level == "error" {
				h.logger.Error("sidecar-download", zap.String("ref_id", refID), zap.String("msg", message))
			} else {
				h.logger.Warn("sidecar-download", zap.String("ref_id", refID), zap.String("msg", message))
			}
		case "done":
			if err := flushPending(); err != nil {
				markFailed("save final downloaded chapter batch: " + err.Error())
				return fmt.Errorf("save final downloaded chapter batch: %w", err)
			}
			skipped, skippedOK := referenceDownloadEventInt(event, "skipped_chapters")
			reportedDownloaded, downloadedOK := referenceDownloadEventInt(event, "total_chapters")
			if !skippedOK || !downloadedOK || reportedDownloaded != len(received) || len(received)+skipped != totalChapters || progressDone != totalChapters {
				message := fmt.Sprintf("download stream totals disagree: received=%d reported=%v skipped=%d progress=%d expected=%d",
					len(received), event["total_chapters"], skipped, progressDone, totalChapters)
				markFailed(message)
				return fmt.Errorf("%s", message)
			}
			storedCount, err := h.references.CountChapters(ctx, refID)
			if err != nil {
				markFailed("count completed reference chapters: " + err.Error())
				return fmt.Errorf("count completed reference chapters: %w", err)
			}
			if skipped > 0 || storedCount != len(allChapterIDs) {
				message := fmt.Sprintf("download incomplete: stored %d of %d requested chapters, skipped %d", storedCount, len(allChapterIDs), skipped)
				markFailed(message)
				return fmt.Errorf("%s", message)
			}
			if err := h.references.MarkFetchComplete(ctx, refID, "", storedCount); err != nil {
				markFailed("mark reference download complete: " + err.Error())
				return fmt.Errorf("mark reference download complete: %w", err)
			}
			return nil
		case "error":
			message, _ := event["message"].(string)
			if strings.TrimSpace(message) == "" {
				message = "sidecar reported an unspecified download error"
			}
			return failDownload("download stream error: "+message, nil)
		default:
			message := fmt.Sprintf("download stream returned unsupported event type %q", eventType)
			return failDownload(message, nil)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	if err := scanner.Err(); err != nil {
		return failDownload("stream read error", err)
	}
	return failDownload("download stream ended unexpectedly before completion", nil)
}

func (h *Handler) ResumeReferenceDownload(c *gin.Context) {
	refID := c.Param("id")
	ref, err := h.references.Get(c.Request.Context(), refID)
	if err != nil {
		c.JSON(500, gin.H{"error": "failed to load reference: " + err.Error()})
		return
	}
	if ref == nil {
		c.JSON(404, gin.H{"error": "reference not found"})
		return
	}
	if ref.Status == "deleting" || ref.Status == "importing" || ref.Status == "import_failed" {
		c.JSON(http.StatusConflict, gin.H{"error": "reference is unavailable while deletion or bundle import is in progress"})
		return
	}
	if ref.FetchStatus == "completed" {
		c.JSON(400, gin.H{"error": "download already completed"})
		return
	}

	existing, err := h.references.ListChapters(c.Request.Context(), refID)
	if err != nil {
		c.JSON(500, gin.H{"error": "failed to inspect downloaded chapters: " + err.Error()})
		return
	}
	doneIDs := make(map[string]bool, len(existing))
	var allIDs []string
	if err := json.Unmarshal(ref.FetchChapterIDs, &allIDs); err != nil || len(allIDs) == 0 {
		c.JSON(400, gin.H{"error": "no chapter_ids recorded for this download; cannot resume"})
		return
	}
	if len(allIDs) != ref.FetchTotal {
		c.JSON(409, gin.H{"error": "recorded chapter list does not match the download total"})
		return
	}
	chapterNumberByID := make(map[string]int, len(allIDs))
	for index, rawID := range allIDs {
		id := strings.TrimSpace(rawID)
		if id == "" {
			c.JSON(409, gin.H{"error": "recorded chapter list contains an empty id"})
			return
		}
		if _, duplicate := chapterNumberByID[id]; duplicate {
			c.JSON(409, gin.H{"error": "recorded chapter list contains duplicate ids"})
			return
		}
		chapterNumberByID[id] = index + 1
		allIDs[index] = id
	}
	for _, chapter := range existing {
		expectedNumber, known := chapterNumberByID[chapter.ChapterID]
		if !known || expectedNumber != chapter.ChapterNo {
			c.JSON(409, gin.H{"error": "downloaded chapter state does not match the original selection"})
			return
		}
		if doneIDs[chapter.ChapterID] {
			c.JSON(409, gin.H{"error": "downloaded chapter state contains duplicate ids"})
			return
		}
		doneIDs[chapter.ChapterID] = true
	}
	remaining := make([]string, 0, len(allIDs)-len(existing))
	for _, id := range allIDs {
		if !doneIDs[id] {
			remaining = append(remaining, id)
		}
	}
	if len(remaining) == 0 {
		if err := h.references.MarkFetchComplete(c.Request.Context(), refID, "", len(existing)); err != nil {
			c.JSON(500, gin.H{"error": "failed to finalize download: " + err.Error()})
			return
		}
		c.JSON(200, gin.H{"ref_id": refID, "status": "completed", "message": "all chapters already downloaded"})
		return
	}
	taskID, alreadyActive, err := h.references.QueueDownloadResume(c.Request.Context(), ref, remaining, len(existing))
	if err != nil {
		if errors.Is(err, services.ErrProjectTaskUnavailable) || errors.Is(err, services.ErrReferenceBusy) {
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
			return
		}
		if errors.Is(err, services.ErrInvalidReferenceDownload) {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		h.markReferenceDownloadFailed(c.Request.Context(), refID, "failed to enqueue resume task: "+err.Error())
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(202, gin.H{
		"ref_id": refID, "task_id": taskID, "status": "downloading",
		"remaining": len(remaining), "fetch_done": len(existing), "fetch_total": len(allIDs),
		"already_active": alreadyActive,
	})
}
