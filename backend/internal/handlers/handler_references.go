package handlers

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
	"github.com/novelbuilder/backend/internal/services"
	"go.uber.org/zap"
)

// referenceProxyHTTPClient bounds user-facing novel search and metadata proxy calls.
// Background analysis uses the configured SidecarService timeout instead.
var referenceProxyHTTPClient = &http.Client{Timeout: 120 * time.Second}

const maxReferenceUploadBytes int64 = 50 << 20
const maxReferenceProxyResponseBytes int64 = 16 << 20

var allowedReferenceUploadExtensions = map[string]struct{}{
	".txt":      {},
	".text":     {},
	".md":       {},
	".markdown": {},
	".pdf":      {},
	".epub":     {},
}

func relayReferenceProxyJSON(c *gin.Context, resp *http.Response) {
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxReferenceProxyResponseBytes+1))
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "failed to read reference service response"})
		return
	}
	if int64(len(raw)) > maxReferenceProxyResponseBytes {
		c.JSON(http.StatusBadGateway, gin.H{"error": "reference service response is too large"})
		return
	}
	c.Data(resp.StatusCode, "application/json", raw)
}

func (h *Handler) ListReferences(c *gin.Context) {
	id := c.Param("id")
	if _, err := uuid.Parse(id); err != nil {
		c.JSON(400, gin.H{"error": "invalid project id"})
		return
	}
	refs, err := h.references.List(c.Request.Context(), id)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"data": refs})
}

func (h *Handler) UploadReference(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxReferenceUploadBytes+(1<<20))
	file, header, err := c.Request.FormFile("file")
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			c.JSON(413, gin.H{"error": "upload request is too large"})
			return
		}
		c.JSON(400, gin.H{"error": "file is required"})
		return
	}
	defer file.Close()

	ext := strings.ToLower(filepath.Ext(header.Filename))
	if _, ok := allowedReferenceUploadExtensions[ext]; !ok {
		c.JSON(400, gin.H{"error": "unsupported file type"})
		return
	}
	if header.Size > maxReferenceUploadBytes {
		c.JSON(413, gin.H{"error": "file is too large"})
		return
	}

	sniff := make([]byte, 512)
	n, readErr := file.Read(sniff)
	if readErr != nil && readErr != io.EOF {
		c.JSON(400, gin.H{"error": "failed to read file header"})
		return
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		c.JSON(500, gin.H{"error": "failed to reset upload stream"})
		return
	}
	detectedType := http.DetectContentType(sniff[:n])
	if !isAllowedReferenceUploadContentType(ext, detectedType, sniff[:n]) {
		c.JSON(400, gin.H{"error": "unsupported file content type"})
		return
	}

	uploadDir, err := services.EnsureUploadDirectory()
	if err != nil {
		c.JSON(500, gin.H{"error": "failed to create upload directory"})
		return
	}
	fileName := uuid.New().String() + ext
	filePath := filepath.Join(uploadDir, fileName)
	dst, err := os.Create(filePath)
	if err != nil {
		c.JSON(500, gin.H{"error": "failed to save file"})
		return
	}
	written, err := io.Copy(dst, io.LimitReader(file, maxReferenceUploadBytes+1))
	closeErr := dst.Close()
	if err != nil || closeErr != nil {
		os.Remove(filePath) //nolint
		c.JSON(500, gin.H{"error": "failed to save file"})
		return
	}
	if written > maxReferenceUploadBytes {
		os.Remove(filePath) //nolint
		c.JSON(413, gin.H{"error": "file is too large"})
		return
	}

	title := strings.TrimSpace(c.PostForm("title"))
	if title == "" {
		title = strings.TrimSuffix(filepath.Base(header.Filename), filepath.Ext(header.Filename))
	}
	author := strings.TrimSpace(c.PostForm("author"))
	genre := strings.TrimSpace(c.PostForm("genre"))

	ref, err := h.references.Create(c.Request.Context(), c.Param("id"), title, author, genre, filePath, "")
	if err != nil {
		os.Remove(filePath) //nolint
		if errors.Is(err, services.ErrInvalidReferenceBundle) {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		if errors.Is(err, services.ErrProjectTaskUnavailable) {
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
			return
		}
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(201, gin.H{"data": ref})
}

func isAllowedReferenceUploadContentType(ext, detected string, sample []byte) bool {
	if detected == "" {
		return true
	}
	if strings.HasPrefix(detected, "text/") {
		return ext == ".txt" || ext == ".text" || ext == ".md" || ext == ".markdown"
	}
	switch ext {
	case ".pdf":
		return detected == "application/pdf" || detected == "application/octet-stream"
	case ".epub":
		return detected == "application/epub+zip" || detected == "application/zip" || detected == "application/octet-stream"
	default:
		return detected == "application/octet-stream" && looksMostlyText(sample)
	}
}

func looksMostlyText(sample []byte) bool {
	if len(sample) == 0 {
		return true
	}
	if bytes.IndexByte(sample, 0) >= 0 {
		return false
	}
	control := 0
	for _, b := range sample {
		if b < 0x09 || (b > 0x0d && b < 0x20) {
			control++
		}
	}
	return control*10 < len(sample)
}

func (h *Handler) GetReference(c *gin.Context) {
	ref, err := h.references.Get(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	if ref == nil {
		c.JSON(404, gin.H{"error": "reference not found"})
		return
	}
	c.JSON(200, gin.H{"data": ref})
}

func (h *Handler) ImportReferenceFromURL(c *gin.Context) {
	var body struct {
		URL    string `json:"url" binding:"required"`
		Title  string `json:"title"`
		Author string `json:"author"`
		Genre  string `json:"genre"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	ref, err := h.references.CreateFromURL(c.Request.Context(), c.Param("id"), body.URL, body.Title, body.Author, body.Genre)
	if err != nil {
		if errors.Is(err, services.ErrInvalidReferenceBundle) || containsStr(err.Error(), "private/reserved") || containsStr(err.Error(), "only http") || containsStr(err.Error(), "invalid URL") || containsStr(err.Error(), "unsupported content type") {
			c.JSON(400, gin.H{"error": err.Error()})
			return
		}
		if errors.Is(err, services.ErrProjectTaskUnavailable) {
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
			return
		}
		c.JSON(502, gin.H{"error": err.Error()})
		return
	}
	c.JSON(201, gin.H{"data": ref})
}

func (h *Handler) DeleteReference(c *gin.Context) {
	refID := c.Param("id")
	_, taskIDs, previousStatus, err := h.references.ClaimDeletion(c.Request.Context(), refID)
	resumingDeletion := errors.Is(err, services.ErrReferenceDeletionInProgress)
	if resumingDeletion {
		err = nil
	}
	if errors.Is(err, database.ErrNoRows) {
		c.JSON(404, gin.H{"error": "reference not found"})
		return
	}
	if errors.Is(err, services.ErrReferenceInUse) {
		c.JSON(409, gin.H{"error": err.Error(), "message": "该参考书正在被续写项目使用，请先调整项目创作模式。"})
		return
	}
	if errors.Is(err, services.ErrReferenceBusy) {
		c.JSON(409, gin.H{"error": err.Error()})
		return
	}
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	deleted := false
	restoreOnFailure := !resumingDeletion
	defer func() {
		if deleted || !restoreOnFailure {
			return
		}
		restoreStatus := previousStatus
		if restoreStatus == "analyzing" || restoreStatus == "pending" || restoreStatus == "processing" {
			restoreStatus = "failed"
		}
		restoreCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if restoreErr := h.references.RestoreAfterFailedDeletion(restoreCtx, refID, restoreStatus); restoreErr != nil {
			h.logger.Error("restore reference after failed deletion", zap.String("reference_id", refID), zap.Error(restoreErr))
		}
	}()
	if err := h.taskQueue.CancelManyForCleanup(c.Request.Context(), taskIDs); err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	waitCtx, cancel := context.WithTimeout(c.Request.Context(), 15*time.Second)
	err = h.taskQueue.WaitTasksStopped(waitCtx, taskIDs)
	cancel()
	if err != nil {
		c.JSON(409, gin.H{"error": err.Error(), "message": "参考资料任务尚未安全停止，请稍后重试。"})
		return
	}
	// Once dependency cleanup can start, committed batches must never be made
	// readable again. A later request resumes the deleting lease.
	restoreOnFailure = false
	if err := h.references.Delete(c.Request.Context(), refID); err != nil {
		if errors.Is(err, services.ErrReferenceDeletionPending) {
			c.JSON(409, gin.H{"error": err.Error(), "message": "参考书清理尚未完成，已保留删除状态，请重试。"})
		} else if errors.Is(err, services.ErrReferenceInUse) || errors.Is(err, services.ErrReferenceBusy) {
			c.JSON(409, gin.H{"error": err.Error()})
		} else {
			c.JSON(500, gin.H{"error": err.Error()})
		}
		return
	}
	deleted = true
	c.Status(204)
}

// ListReferenceNovelSites proxies the searchable site catalog from the Python sidecar.
func (h *Handler) ListReferenceNovelSites(c *gin.Context) {
	sidecarURL := h.sidecar.BaseURL()

	httpReq, err := http.NewRequestWithContext(c.Request.Context(), http.MethodGet, sidecarURL+"/novels/sites", nil)
	if err != nil {
		c.JSON(500, gin.H{"error": "failed to build request"})
		return
	}

	resp, err := referenceProxyHTTPClient.Do(httpReq)
	if err != nil {
		c.JSON(502, gin.H{"error": "site catalog service unavailable: " + err.Error()})
		return
	}
	defer resp.Body.Close()
	relayReferenceProxyJSON(c, resp)
}

// SearchReferenceNovels proxies keyword search to the Python sidecar's /novels/search endpoint.
func (h *Handler) SearchReferenceNovels(c *gin.Context) {
	var body struct {
		Keyword      string   `json:"keyword" binding:"required"`
		Sites        []string `json:"sites"`
		Limit        int      `json:"limit"`          // 0 = unlimited
		PerSiteLimit int      `json:"per_site_limit"` // 0 = use sidecar default (10)
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	// Do NOT cap to 20; 0 means "unlimited" on the sidecar side.
	if body.PerSiteLimit <= 0 {
		body.PerSiteLimit = 10
	}

	sidecarURL := h.sidecar.BaseURL()

	reqBody, err := json.Marshal(map[string]interface{}{
		"keyword":        body.Keyword,
		"sites":          body.Sites,
		"limit":          body.Limit,
		"per_site_limit": body.PerSiteLimit,
	})
	if err != nil {
		c.JSON(500, gin.H{"error": "failed to encode search request"})
		return
	}
	httpReq, err := http.NewRequestWithContext(c.Request.Context(), http.MethodPost, sidecarURL+"/novels/search", bytes.NewReader(reqBody))
	if err != nil {
		c.JSON(500, gin.H{"error": "failed to build request"})
		return
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := referenceProxyHTTPClient.Do(httpReq)
	if err != nil {
		c.JSON(502, gin.H{"error": "search service unavailable: " + err.Error()})
		return
	}
	defer resp.Body.Close()
	relayReferenceProxyJSON(c, resp)
}

// ResolveReferenceNovelURL resolves a pasted book URL into a site/book_id pair.
func (h *Handler) ResolveReferenceNovelURL(c *gin.Context) {
	var body struct {
		URL string `json:"url" binding:"required"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}

	sidecarURL := h.sidecar.BaseURL()
	reqBody, err := json.Marshal(map[string]string{"url": body.URL})
	if err != nil {
		c.JSON(500, gin.H{"error": "failed to encode URL resolve request"})
		return
	}
	httpReq, err := http.NewRequestWithContext(c.Request.Context(), http.MethodPost, sidecarURL+"/novels/resolve-url", bytes.NewReader(reqBody))
	if err != nil {
		c.JSON(500, gin.H{"error": "failed to build request"})
		return
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := referenceProxyHTTPClient.Do(httpReq)
	if err != nil {
		c.JSON(502, gin.H{"error": "URL resolve service unavailable: " + err.Error()})
		return
	}
	defer resp.Body.Close()
	relayReferenceProxyJSON(c, resp)
}

// SearchReferenceNovelsStream proxies the streaming search endpoint from the
// Python sidecar (/novels/search-stream) and relays site-by-site NDJSON batches.
func (h *Handler) SearchReferenceNovelsStream(c *gin.Context) {
	var body struct {
		Keyword      string   `json:"keyword" binding:"required"`
		Sites        []string `json:"sites"`
		PerSiteLimit int      `json:"per_site_limit"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	if body.PerSiteLimit <= 0 {
		body.PerSiteLimit = 10
	}

	sidecarURL := h.sidecar.BaseURL()

	reqBody, err := json.Marshal(map[string]interface{}{
		"keyword":        body.Keyword,
		"sites":          body.Sites,
		"per_site_limit": body.PerSiteLimit,
	})
	if err != nil {
		c.JSON(500, gin.H{"error": "failed to encode streaming search request"})
		return
	}

	// Use a long-lived HTTP client without a short deadline (same as fetch-import).
	httpReq, err := http.NewRequestWithContext(c.Request.Context(), http.MethodPost, sidecarURL+"/novels/search-stream", bytes.NewReader(reqBody))
	if err != nil {
		c.JSON(500, gin.H{"error": "failed to build sidecar request"})
		return
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := fetchImportHTTPClient.Do(httpReq)
	if err != nil {
		c.JSON(502, gin.H{"error": "search stream service unavailable: " + err.Error()})
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		_, readErr := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		if readErr != nil {
			c.JSON(502, gin.H{"error": "failed to read search stream error response"})
			return
		}
		c.JSON(502, gin.H{"error": fmt.Sprintf("search stream returned HTTP %d", resp.StatusCode)})
		return
	}

	c.Header("Content-Type", "application/x-ndjson")
	c.Header("Cache-Control", "no-cache")
	c.Header("X-Accel-Buffering", "no")

	flusher, canFlush := c.Writer.(http.Flusher)
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 1<<20), 1<<20)

	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			continue
		}
		if _, err := fmt.Fprintf(c.Writer, "%s\n", line); err != nil {
			return
		}
		if canFlush {
			flusher.Flush()
		}
	}
	if err := scanner.Err(); err != nil {
		h.logger.Warn("reference search stream ended with an error", zap.Error(err))
	}
}

// GetReferenceBookInfo proxies to /novels/book-info on the Python sidecar.
func (h *Handler) GetReferenceBookInfo(c *gin.Context) {
	var body struct {
		Site   string `json:"site" binding:"required"`
		BookID string `json:"book_id" binding:"required"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}

	sidecarURL := h.sidecar.BaseURL()

	reqBody, err := json.Marshal(body)
	if err != nil {
		c.JSON(500, gin.H{"error": "failed to encode book info request"})
		return
	}
	httpReq, err := http.NewRequestWithContext(c.Request.Context(), http.MethodPost, sidecarURL+"/novels/book-info", bytes.NewReader(reqBody))
	if err != nil {
		c.JSON(500, gin.H{"error": "failed to build request"})
		return
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := referenceProxyHTTPClient.Do(httpReq)
	if err != nil {
		c.JSON(502, gin.H{"error": "book info service unavailable: " + err.Error()})
		return
	}
	defer resp.Body.Close()
	relayReferenceProxyJSON(c, resp)
}

// ListReferenceChapters lists non-deleted chapters of a reference book (without content).
func (h *Handler) ListReferenceChapters(c *gin.Context) {
	refID := c.Param("id")
	chapters, err := h.references.ListChapters(c.Request.Context(), refID)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	if chapters == nil {
		chapters = []models.ReferenceChapter{}
	}
	c.JSON(200, gin.H{"data": chapters})
}

// DeleteReferenceChapter soft-deletes a single chapter.
func (h *Handler) DeleteReferenceChapter(c *gin.Context) {
	chapterID := c.Param("id")
	if err := h.references.SoftDeleteChapter(c.Request.Context(), chapterID); err != nil {
		if errors.Is(err, services.ErrReferenceBusy) {
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
			return
		}
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"status": "deleted"})
}

// BatchDeleteReferenceChapters soft-deletes multiple chapters by ID.
func (h *Handler) BatchDeleteReferenceChapters(c *gin.Context) {
	refID := c.Param("id")
	var body struct {
		IDs []string `json:"ids" binding:"required"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	count, err := h.references.BatchSoftDeleteChapters(c.Request.Context(), refID, body.IDs)
	if err != nil {
		if errors.Is(err, services.ErrInvalidReferenceChapterSelection) {
			c.JSON(400, gin.H{"error": err.Error()})
			return
		}
		if errors.Is(err, services.ErrReferenceBusy) {
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
			return
		}
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"status": "deleted", "count": count})
}

// ExportReferenceSingle exports a single reference book as a JSON bundle download.
func (h *Handler) ExportReferenceSingle(c *gin.Context) {
	refID := c.Param("id")
	bundle, err := h.references.ExportBundle(c.Request.Context(), []string{refID})
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	if len(bundle.References) == 0 {
		c.JSON(404, gin.H{"error": "reference not found"})
		return
	}
	title := bundle.References[0].Material.Title
	if title == "" {
		title = refID
	}
	c.Header("Content-Disposition", referenceExportDisposition(title, refID))
	c.JSON(200, bundle)
}

func referenceExportDisposition(title, fallback string) string {
	base := strings.TrimSpace(title)
	if base == "" {
		base = strings.TrimSpace(fallback)
	}
	base = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || strings.ContainsRune(`/\\:*?"<>|`, r) {
			return '_'
		}
		return r
	}, base)
	runes := []rune(base)
	if len(runes) > 160 {
		base = string(runes[:160])
	}
	if base == "" {
		base = "reference"
	}
	disposition := mime.FormatMediaType("attachment", map[string]string{"filename": "ref_" + base + ".json"})
	if disposition == "" {
		return `attachment; filename="reference.json"`
	}
	return disposition
}

// ExportReferenceBatch exports multiple references as a single JSON bundle.
func (h *Handler) ExportReferenceBatch(c *gin.Context) {
	var body struct {
		IDs []string `json:"ids" binding:"required"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	if len(body.IDs) == 0 || len(body.IDs) > 500 {
		c.JSON(400, gin.H{"error": "ids must contain between 1 and 500 references"})
		return
	}
	seen := make(map[string]struct{}, len(body.IDs))
	for _, id := range body.IDs {
		if _, err := uuid.Parse(id); err != nil {
			c.JSON(400, gin.H{"error": "ids must contain valid reference UUIDs"})
			return
		}
		if _, duplicate := seen[id]; duplicate {
			c.JSON(400, gin.H{"error": "ids must not contain duplicates"})
			return
		}
		seen[id] = struct{}{}
	}
	bundle, err := h.references.ExportProjectBundle(c.Request.Context(), c.Param("id"), body.IDs)
	if err != nil {
		if errors.Is(err, services.ErrReferenceExportScope) {
			c.JSON(404, gin.H{"error": "one or more references were not found in this project"})
			return
		}
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.Header("Content-Disposition", `attachment; filename="references_export.json"`)
	c.JSON(200, bundle)
}

// ImportReferenceLocal imports a JSON bundle previously exported from another instance.
func (h *Handler) ImportReferenceLocal(c *gin.Context) {
	projectID := c.Param("id")
	var bundle models.ReferenceExportBundle
	maxBytes := services.ReferenceImportMaxBytes()
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBytes)
	decoder := json.NewDecoder(c.Request.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&bundle); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{
				"error": fmt.Sprintf("reference bundle exceeds %d bytes", maxBytes),
			})
			return
		}
		c.JSON(400, gin.H{"error": "invalid bundle format: " + err.Error()})
		return
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		c.JSON(400, gin.H{"error": "invalid bundle format: trailing JSON data"})
		return
	}
	if bundle.Version != 1 {
		c.JSON(400, gin.H{"error": fmt.Sprintf("unsupported bundle version %d", bundle.Version)})
		return
	}
	if len(bundle.References) == 0 {
		c.JSON(400, gin.H{"error": "bundle contains no references"})
		return
	}
	mode := strings.ToLower(strings.TrimSpace(c.DefaultQuery("mode", "create")))
	if mode != "create" && mode != "replace" {
		c.JSON(400, gin.H{"error": "mode must be create or replace"})
		return
	}
	createdIDs, err := h.references.ImportBundleWithMode(c.Request.Context(), projectID, &bundle, mode)
	if err != nil {
		switch {
		case errors.Is(err, services.ErrInvalidReferenceBundle):
			c.JSON(400, gin.H{"error": err.Error()})
		case errors.Is(err, services.ErrReferenceProjectMissing):
			c.JSON(404, gin.H{"error": err.Error()})
		case errors.Is(err, services.ErrReferenceBusy), errors.Is(err, services.ErrReferenceImportConflict):
			c.JSON(409, gin.H{"error": err.Error()})
		case errors.Is(err, services.ErrProjectTaskUnavailable):
			c.JSON(409, gin.H{"error": err.Error()})
		default:
			c.JSON(500, gin.H{"error": err.Error()})
		}
		return
	}
	// ImportBundleWithMode publishes the imported references and queues the
	// rebuild in the same final transaction. Enqueueing again here can create a
	// redundant second rebuild if the first task starts before this response is
	// assembled.
	ragRebuild := gin.H{"status": "queued"}
	c.JSON(201, gin.H{
		"created_ids": createdIDs,
		"count":       len(createdIDs),
		"mode":        mode,
		"rag_rebuild": ragRebuild,
	})
}

func (h *Handler) UpdateMigrationConfig(c *gin.Context) {
	var body json.RawMessage
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	if err := h.references.UpdateMigrationConfig(c.Request.Context(), c.Param("id"), body); err != nil {
		if errors.Is(err, services.ErrReferenceBusy) {
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
			return
		}
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"status": "updated"})
}

func (h *Handler) AnalyzeReference(c *gin.Context) {
	refID := c.Param("id")
	ref, err := h.references.Get(c.Request.Context(), refID)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	if ref == nil {
		c.JSON(404, gin.H{"error": "reference not found"})
		return
	}
	taskID, alreadyActive, err := h.references.QueueReferenceAnalysis(c.Request.Context(), ref)
	if err != nil {
		if errors.Is(err, services.ErrReferenceAnalysisBusy) || errors.Is(err, services.ErrReferenceBusy) || errors.Is(err, services.ErrReferenceSourceIncomplete) {
			c.JSON(409, gin.H{"error": err.Error()})
		} else if errors.Is(err, services.ErrProjectTaskUnavailable) {
			c.JSON(409, gin.H{"error": err.Error()})
		} else {
			c.JSON(500, gin.H{"error": err.Error()})
		}
		return
	}
	c.JSON(202, gin.H{"ref_id": refID, "task_id": taskID, "status": "analyzing", "already_active": alreadyActive})
}

func (h *Handler) RunReferenceAnalyze(ctx context.Context, refID string) error {
	ref, err := h.references.Get(ctx, refID)
	if err != nil || ref == nil {
		return fmt.Errorf("reference not found")
	}
	if err := h.references.ClaimAnalysis(ctx, refID, ref.ProjectID); err != nil {
		return fmt.Errorf("claim reference analysis: %w", err)
	}
	if err := h.materializeBinaryReferenceSource(ctx, ref); err != nil {
		return h.failReferenceAnalysis(ctx, refID, ref.ProjectID,
			fmt.Errorf("materialize reference source: %w", err))
	}
	analysisFilePath := ref.FilePath
	if ext := strings.ToLower(filepath.Ext(ref.FilePath)); ext == ".pdf" || ext == ".epub" {
		// The sidecar extraction above is now the authoritative, portable
		// source. Analyze that durable text so the publication digest fences the
		// exact bytes the analyzers receive even when app and sidecar use
		// different filesystem namespaces.
		analysisFilePath = ""
	}
	var tempFilePath string
	if analysisFilePath == "" {
		text, err := h.references.GetChaptersContent(ctx, refID)
		if err != nil || text == "" {
			return h.failReferenceAnalysis(ctx, refID, ref.ProjectID,
				fmt.Errorf("no content to analyze: reference has no file and no downloaded chapters"))
		}
		uploadDir, mkErr := services.EnsureUploadDirectory()
		if mkErr != nil {
			return h.failReferenceAnalysis(ctx, refID, ref.ProjectID,
				fmt.Errorf("failed to create upload directory: %w", mkErr))
		}
		tmpFile, createErr := os.CreateTemp(uploadDir, "analyze_"+refID+"_*.txt")
		if createErr != nil {
			return h.failReferenceAnalysis(ctx, refID, ref.ProjectID,
				fmt.Errorf("failed to create analysis file: %w", createErr))
		}
		tmpPath := tmpFile.Name()
		if _, writeErr := tmpFile.WriteString(text); writeErr != nil {
			_ = tmpFile.Close()
			_ = os.Remove(tmpPath)
			return h.failReferenceAnalysis(ctx, refID, ref.ProjectID,
				fmt.Errorf("failed to prepare analysis file: %w", writeErr))
		}
		if closeErr := tmpFile.Close(); closeErr != nil {
			_ = os.Remove(tmpPath)
			return h.failReferenceAnalysis(ctx, refID, ref.ProjectID,
				fmt.Errorf("failed to close analysis file: %w", closeErr))
		}
		analysisFilePath = tmpPath
		tempFilePath = tmpPath
	}
	return h.runReferenceAnalyze(ctx, refID, ref.ProjectID, analysisFilePath, tempFilePath)
}

// materializeBinaryReferenceSource converts PDF/EPUB source files into the
// same durable chapter representation used by downloads and JSON imports. Text
// files already have a safe export fallback, while binary files must never be
// exported as raw bytes.
func (h *Handler) materializeBinaryReferenceSource(ctx context.Context, ref *models.ReferenceMaterial) error {
	if ref == nil || ref.FilePath == "" {
		return nil
	}
	ext := strings.ToLower(filepath.Ext(ref.FilePath))
	if ext != ".pdf" && ext != ".epub" {
		return nil
	}
	if h.sidecar == nil {
		return fmt.Errorf("reference text extraction service is unavailable")
	}
	raw, err := h.sidecar.Post(ctx, "/extract-reference-text", map[string]string{
		"file_path": ref.FilePath, "material_id": ref.ID, "project_id": ref.ProjectID,
	})
	if err != nil {
		return fmt.Errorf("extract binary reference text: %w", err)
	}
	var result struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return fmt.Errorf("decode binary reference text: %w", err)
	}
	if strings.TrimSpace(result.Text) == "" {
		return fmt.Errorf("binary reference text extraction returned no content")
	}
	if err := h.references.EnsureReferenceSourceChapters(ctx, ref.ProjectID, ref.ID, "", result.Text); err != nil {
		return fmt.Errorf("persist binary reference chapters: %w", err)
	}
	return nil
}

func (h *Handler) failReferenceAnalysis(ctx context.Context, refID, projectID string, cause error) error {
	if errors.Is(ctx.Err(), context.Canceled) {
		return cause
	}
	detached := context.Background()
	if ctx != nil {
		detached = context.WithoutCancel(ctx)
	}
	writeCtx, cancel := context.WithTimeout(detached, 5*time.Second)
	defer cancel()
	if err := h.references.FailAnalysis(writeCtx, refID, projectID); err != nil {
		return errors.Join(cause, fmt.Errorf("mark reference analysis failed: %w", err))
	}
	return cause
}

// runReferenceAnalyze performs the actual sidecar call and DB update.
func (h *Handler) runReferenceAnalyze(ctx context.Context, refID, projectID, analysisFilePath, tempFilePath string) error {
	if tempFilePath != "" {
		defer os.Remove(tempFilePath) //nolint
	}
	reqBody := map[string]string{
		"file_path":   analysisFilePath,
		"material_id": refID,
		"project_id":  projectID,
	}
	sourceDigest, err := referenceAnalysisFileDigest(analysisFilePath)
	if err != nil {
		return h.failReferenceAnalysis(ctx, refID, projectID,
			fmt.Errorf("identify reference analysis source: %w", err))
	}

	raw, err := h.sidecar.Post(ctx, "/analyze", reqBody)
	if err != nil {
		return h.failReferenceAnalysis(ctx, refID, projectID, fmt.Errorf("analysis sidecar unavailable: %w", err))
	}
	currentDigest, err := referenceAnalysisFileDigest(analysisFilePath)
	if err != nil {
		return h.failReferenceAnalysis(ctx, refID, projectID,
			fmt.Errorf("recheck reference analysis source: %w", err))
	}
	if currentDigest != sourceDigest {
		return h.failReferenceAnalysis(ctx, refID, projectID, services.ErrReferenceAnalysisSourceChanged)
	}

	var analysisResult struct {
		StyleLayer      json.RawMessage                 `json:"style_layer"`
		NarrativeLayer  json.RawMessage                 `json:"narrative_layer"`
		AtmosphereLayer json.RawMessage                 `json:"atmosphere_layer"`
		PlotElements    []services.ReferencePlotElement `json:"plot_elements"`
		StyleSamples    []string                        `json:"style_samples"`
		SensorySamples  []string                        `json:"sensory_samples"`
	}
	if err := json.Unmarshal(raw, &analysisResult); err != nil {
		h.logger.Error("runBackgroundAnalyze: decode failed", zap.String("ref_id", refID), zap.Error(err))
		return h.failReferenceAnalysis(ctx, refID, projectID, err)
	}

	if err := h.references.PublishAnalysis(ctx, refID, projectID, services.ReferenceAnalysisPublication{
		StyleLayer: analysisResult.StyleLayer, NarrativeLayer: analysisResult.NarrativeLayer,
		AtmosphereLayer: analysisResult.AtmosphereLayer, PlotElements: analysisResult.PlotElements,
		StyleSamples: analysisResult.StyleSamples, SensorySamples: analysisResult.SensorySamples,
	}); err != nil {
		return h.failReferenceAnalysis(ctx, refID, projectID,
			fmt.Errorf("publish reference analysis: %w", err))
	}
	return nil
}

func referenceAnalysisFileDigest(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	digest := sha256.New()
	if _, err := io.Copy(digest, file); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", digest.Sum(nil)), nil
}
