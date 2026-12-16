package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	appcrypto "github.com/novelbuilder/backend/internal/crypto"
	"github.com/novelbuilder/backend/internal/database"
	"go.uber.org/zap"
)

// ── Fanqie Account CRUD ──────────────────────────────────────────────────────

// ConfigureFanqie saves or updates the Fanqie account for a project.
func (h *Handler) ConfigureFanqie(c *gin.Context) {
	projectID := c.Param("id")
	if _, err := uuid.Parse(projectID); err != nil {
		c.JSON(400, gin.H{"error": "invalid project id"})
		return
	}

	var req struct {
		Cookies   string `json:"cookies"`
		BookID    string `json:"book_id"`
		BookTitle string `json:"book_title"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	req.Cookies = strings.TrimSpace(req.Cookies)
	req.BookID = strings.TrimSpace(req.BookID)
	req.BookTitle = strings.TrimSpace(req.BookTitle)
	if len(req.Cookies) > 64*1024 || len(req.BookID) > 200 || len(req.BookTitle) > 200 {
		c.JSON(400, gin.H{"error": "cookies, book_id, or book_title exceeds the allowed length"})
		return
	}
	ctx := c.Request.Context()
	db := h.projects.DB()
	cookiesChanged := req.Cookies != ""
	var encryptedCookies string
	var err error
	if cookiesChanged {
		encryptedCookies, err = appcrypto.Encrypt(req.Cookies, h.encryptionKey)
		if err != nil {
			c.JSON(500, gin.H{"error": "加密番茄账号配置失败"})
			return
		}
	} else if err := db.QueryRow(ctx,
		`SELECT cookies FROM fanqie_accounts WHERE project_id=$1`, projectID).Scan(&encryptedCookies); err != nil {
		c.JSON(400, gin.H{"error": "首次配置必须提供 cookies"})
		return
	}

	// Upsert fanqie_accounts
	_, err = db.Exec(ctx, `
		INSERT INTO fanqie_accounts (id, project_id, cookies, book_id, book_title, status, last_validated_at)
		VALUES ($1, $2, $3, $4, $5, 'unverified', NULL)
		ON CONFLICT (project_id) DO UPDATE SET
			cookies           = CASE WHEN $6 THEN EXCLUDED.cookies ELSE fanqie_accounts.cookies END,
			book_id           = EXCLUDED.book_id,
			book_title        = EXCLUDED.book_title,
			status            = CASE WHEN $6 THEN 'unverified' ELSE fanqie_accounts.status END,
			last_validated_at = CASE WHEN $6 THEN NULL ELSE fanqie_accounts.last_validated_at END,
			updated_at        = now()
	`, uuid.New().String(), projectID, encryptedCookies, req.BookID, req.BookTitle, cookiesChanged)
	if err != nil {
		h.logger.Error("upsert fanqie account", zap.Error(err))
		c.JSON(500, gin.H{"error": "保存番茄账号配置失败"})
		return
	}

	c.JSON(200, gin.H{"message": "番茄账号配置已保存"})
}

// GetFanqieAccount returns the Fanqie configuration for a project.
func (h *Handler) GetFanqieAccount(c *gin.Context) {
	projectID := c.Param("id")
	if _, err := uuid.Parse(projectID); err != nil {
		c.JSON(400, gin.H{"error": "invalid project id"})
		return
	}

	ctx := c.Request.Context()
	db := h.projects.DB()

	var bookID, bookTitle, status string
	var lastValidated *time.Time
	err := db.QueryRow(ctx, `
		SELECT book_id, book_title, status, last_validated_at
		FROM fanqie_accounts WHERE project_id = $1
	`, projectID).Scan(&bookID, &bookTitle, &status, &lastValidated)
	if errors.Is(err, database.ErrNoRows) {
		// No account configured yet — return empty
		c.JSON(200, gin.H{
			"configured": false,
			"book_id":    "",
			"book_title": "",
			"status":     "unconfigured",
		})
		return
	}
	if err != nil {
		c.JSON(500, gin.H{"error": "读取番茄账号配置失败"})
		return
	}

	c.JSON(200, gin.H{
		"configured":     true,
		"book_id":        bookID,
		"book_title":     bookTitle,
		"status":         status,
		"last_validated": lastValidated,
	})
}

// ValidateFanqieCookies validates stored cookies by calling the Python sidecar.
func (h *Handler) ValidateFanqieCookies(c *gin.Context) {
	projectID := c.Param("id")
	if _, err := uuid.Parse(projectID); err != nil {
		c.JSON(400, gin.H{"error": "invalid project id"})
		return
	}

	ctx := c.Request.Context()
	cookies, err := h.getFanqieCookies(ctx, projectID)
	if err != nil {
		c.JSON(400, gin.H{"error": "未配置番茄账号"})
		return
	}

	raw, err := h.sidecar.Post(ctx, "/fanqie/validate", map[string]interface{}{
		"project_id": projectID,
		"cookies":    cookies,
	})
	if err != nil {
		h.logger.Error("validate fanqie cookies", zap.Error(err))
		c.JSON(502, gin.H{"error": "番茄 Cookie 验证服务暂时不可用"})
		return
	}
	var result struct {
		Valid bool `json:"valid"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		c.JSON(502, gin.H{"error": "验证服务返回了无效响应"})
		return
	}
	status := "invalid"
	if result.Valid {
		status = "active"
	}
	updated, err := h.projects.DB().Exec(ctx,
		`UPDATE fanqie_accounts
		 SET status=$1, last_validated_at=NOW(), updated_at=NOW()
		 WHERE project_id=$2`, status, projectID)
	if err != nil {
		c.JSON(500, gin.H{"error": "保存验证状态失败"})
		return
	}
	if updated.RowsAffected() == 0 {
		c.JSON(409, gin.H{"error": "账号配置在验证期间已被删除，请重新配置"})
		return
	}

	c.Data(200, "application/json", raw)
}

// ListFanqieBooks lists the user's books on Fanqie.
func (h *Handler) ListFanqieBooks(c *gin.Context) {
	projectID := c.Param("id")
	if _, err := uuid.Parse(projectID); err != nil {
		c.JSON(400, gin.H{"error": "invalid project id"})
		return
	}

	ctx := c.Request.Context()
	cookies, err := h.getValidatedFanqieCookies(ctx, projectID)
	if err != nil {
		c.JSON(400, gin.H{"error": "未配置番茄账号"})
		return
	}

	raw, err := h.sidecar.Post(ctx, "/fanqie/books", map[string]interface{}{
		"project_id": projectID,
		"cookies":    cookies,
	})
	if err != nil {
		h.logger.Error("list fanqie books", zap.Error(err))
		c.JSON(502, gin.H{"error": "番茄作品列表服务暂时不可用"})
		return
	}

	c.Data(200, "application/json", raw)
}

// ── Chapter Upload ───────────────────────────────────────────────────────────

// UploadChapterToFanqie uploads a single chapter to Fanqie.
func (h *Handler) UploadChapterToFanqie(c *gin.Context) {
	projectID := c.Param("id")
	chapterID := c.Param("chapter_id")
	parsedProjectID, err := uuid.Parse(projectID)
	if err != nil {
		c.JSON(400, gin.H{"error": "invalid project id"})
		return
	}
	parsedChapterID, err := uuid.Parse(chapterID)
	if err != nil {
		c.JSON(400, gin.H{"error": "invalid chapter id"})
		return
	}
	projectID = parsedProjectID.String()
	chapterID = parsedChapterID.String()

	ctx := c.Request.Context()

	// Get fanqie account
	cookies, bookID, err := h.getFanqieAccountFull(ctx, projectID)
	if err != nil {
		c.JSON(400, gin.H{"error": "未配置番茄账号或作品"})
		return
	}
	if bookID == "" {
		c.JSON(400, gin.H{"error": "请先在番茄配置中选择目标作品"})
		return
	}

	// Get chapter content
	chapter, err := h.chapters.Get(ctx, chapterID)
	if err != nil || chapter == nil || chapter.ProjectID != projectID {
		c.JSON(404, gin.H{"error": "章节不存在"})
		return
	}
	if strings.TrimSpace(chapter.Content) == "" {
		c.JSON(400, gin.H{"error": "章节正文为空，无法上传"})
		return
	}
	chapterTitle := strings.TrimSpace(chapter.Title)
	if chapterTitle == "" {
		chapterTitle = fmt.Sprintf("第%d章", chapter.ChapterNum)
	}

	// Claim publication while locking the approved chapter row. Chapter
	// mutation/deletion checks the same durable upload state.
	db := h.projects.DB()
	if err := h.setFanqieUploadsUploading(ctx, projectID, []string{chapterID}, map[string]int{chapterID: chapter.Version}); err != nil {
		h.logger.Error("record fanqie upload attempt", zap.Error(err))
		c.JSON(409, gin.H{"error": "章节版本或审稿依据已变化、后处理未完成，或当前被其他操作占用；请刷新并重新检查"})
		return
	}

	// Call sidecar
	raw, err := h.sidecar.PostOnce(ctx, "/fanqie/upload-with-cookies", map[string]interface{}{
		"project_id": projectID,
		"cookies":    cookies,
		"book_id":    bookID,
		"title":      chapterTitle,
		"content":    chapter.Content,
		"chapter_id": chapterID,
	})
	if err != nil {
		// Once a remote request starts, transport failure cannot prove that the
		// platform did not publish it. Keep the record uncertain to prevent a
		// duplicate retry until the user reconciles the remote state.
		message := "上传请求已发出，但未收到可验证的结果"
		if stateErr := h.persistFanqieUploadTerminal(projectID, chapterID, "uncertain", message); stateErr != nil {
			h.logger.Error("persist uncertain fanqie upload",
				zap.String("project_id", projectID), zap.String("chapter_id", chapterID), zap.Error(stateErr))
			c.JSON(500, gin.H{"error": "上传结果不确定且状态保存失败"})
			return
		}
		h.logger.Error("upload chapter to fanqie", zap.Error(err))
		c.JSON(202, gin.H{
			"status":     "uncertain",
			"chapter_id": chapterID,
			"error":      message + "，请先核对番茄后台，系统不会自动重试",
		})
		return
	}

	// Parse result
	var result struct {
		Status          string `json:"status"`
		ChapterID       string `json:"chapter_id"`
		FanqieChapterID string `json:"fanqie_chapter_id"`
		Error           string `json:"error"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		message := "上传服务返回了无效响应"
		if stateErr := h.persistFanqieUploadTerminal(projectID, chapterID, "uncertain", message); stateErr != nil {
			h.logger.Error("persist malformed fanqie upload response", zap.Error(stateErr))
			c.JSON(500, gin.H{"error": message + "，且不确定状态保存失败"})
			return
		}
		c.JSON(202, gin.H{"status": "uncertain", "chapter_id": chapterID, "error": message})
		return
	}
	result.Status = strings.TrimSpace(result.Status)
	result.ChapterID = strings.TrimSpace(result.ChapterID)
	result.FanqieChapterID = strings.TrimSpace(result.FanqieChapterID)
	result.Error = strings.TrimSpace(result.Error)
	resultChapterID, resultIDErr := uuid.Parse(result.ChapterID)
	if resultIDErr != nil || resultChapterID.String() != chapterID || !validFanqieUploadStatus(result.Status) {
		message := "上传服务返回的章节标识或状态无效"
		if stateErr := h.persistFanqieUploadTerminal(projectID, chapterID, "uncertain", message); stateErr != nil {
			h.logger.Error("persist invalid fanqie upload response", zap.Error(stateErr))
			c.JSON(500, gin.H{"error": message + "，且不确定状态保存失败"})
			return
		}
		c.JSON(202, gin.H{"status": "uncertain", "chapter_id": chapterID, "error": message})
		return
	}
	if result.Status == "success" && result.FanqieChapterID == "" {
		message := "上传服务报告成功但未返回远端章节标识"
		if stateErr := h.persistFanqieUploadTerminal(projectID, chapterID, "uncertain", message); stateErr != nil {
			h.logger.Error("persist incomplete fanqie success response", zap.Error(stateErr))
			c.JSON(500, gin.H{"error": message + "，且不确定状态保存失败"})
			return
		}
		c.JSON(202, gin.H{"status": "uncertain", "chapter_id": chapterID, "error": message})
		return
	}
	if len(result.FanqieChapterID) > 200 {
		message := "上传服务返回的远端章节标识无效"
		if stateErr := h.persistFanqieUploadTerminal(projectID, chapterID, "uncertain", message); stateErr != nil {
			h.logger.Error("persist oversized fanqie chapter id response", zap.Error(stateErr))
			c.JSON(500, gin.H{"error": message + "，且不确定状态保存失败"})
			return
		}
		c.JSON(202, gin.H{"status": "uncertain", "chapter_id": chapterID, "error": message})
		return
	}
	if result.Status == "failed" && result.Error == "" {
		result.Error = "上传服务报告失败"
	}
	if result.Status == "uncertain" && result.Error == "" {
		result.Error = "上传服务无法确认远端发布结果"
	}
	result.Error = truncateFanqieError(result.Error, 4_000)

	persistCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	updated, err := db.Exec(persistCtx, `
		UPDATE fanqie_uploads
		SET status = $3,
		    fanqie_chapter_id = $4,
		    error_message = $5,
		    uploaded_at = CASE WHEN $3 = 'success' THEN now() ELSE NULL END,
		    updated_at = now()
			WHERE project_id = $1 AND chapter_id = $2 AND status = 'uploading'
	`, projectID, chapterID, result.Status, result.FanqieChapterID, result.Error)
	if err != nil || updated.RowsAffected() == 0 {
		c.JSON(500, gin.H{"error": "保存上传结果失败"})
		return
	}
	if result.Status == "failed" {
		c.JSON(502, gin.H{"error": result.Error})
		return
	}
	if result.Status == "uncertain" {
		c.JSON(202, gin.H{
			"status":            result.Status,
			"chapter_id":        result.ChapterID,
			"fanqie_chapter_id": result.FanqieChapterID,
			"error":             result.Error,
		})
		return
	}

	c.Data(200, "application/json", raw)
}

func validFanqieUploadStatus(status string) bool {
	return status == "success" || status == "uncertain" || status == "failed"
}

func (h *Handler) persistFanqieUploadTerminal(projectID, chapterID, status, message string) error {
	if status != "failed" && status != "uncertain" {
		return fmt.Errorf("invalid fanqie terminal status %q", status)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	updated, err := h.projects.DB().Exec(ctx,
		`UPDATE fanqie_uploads
		 SET status=$3, error_message=$4, uploaded_at=NULL, updated_at=NOW()
		 WHERE project_id=$1 AND chapter_id=$2 AND status='uploading'`,
		projectID, chapterID, status, truncateFanqieError(message, 4_000))
	if err != nil {
		return fmt.Errorf("persist fanqie %s status: %w", status, err)
	}
	if updated.RowsAffected() == 0 {
		return fmt.Errorf("persist fanqie %s status: upload claim no longer exists", status)
	}
	return nil
}

func (h *Handler) setFanqieUploadsUploading(ctx context.Context, projectID string, chapterIDs []string, expectedVersions map[string]int) error {
	if len(chapterIDs) == 0 || len(chapterIDs) > 200 {
		return fmt.Errorf("publication requires between 1 and 200 chapters")
	}
	tx, err := h.projects.DB().Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var projectStatus string
	if err := tx.QueryRow(ctx,
		`SELECT status FROM projects WHERE id=$1 FOR UPDATE`, projectID).Scan(&projectStatus); err != nil {
		return fmt.Errorf("lock project for publication: %w", err)
	}
	if projectStatus == "deleting" || projectStatus == "terminated" || projectStatus == "archived" {
		return fmt.Errorf("project status %q does not allow publication", projectStatus)
	}
	if len(chapterIDs) != len(expectedVersions) {
		return fmt.Errorf("publication chapter versions do not match the requested chapters")
	}
	for _, id := range chapterIDs {
		if expectedVersions[id] <= 0 {
			return fmt.Errorf("publication chapter version is missing")
		}
	}
	if err := h.chapters.VerifyPublicationChapters(ctx, tx, projectID, expectedVersions); err != nil {
		return err
	}
	var hasActivePublication bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(
		   SELECT 1 FROM fanqie_uploads
		   WHERE project_id=$1 AND chapter_id=ANY($2::uuid[])
		     AND status IN ('uploading','success','uncertain')
		 )`, projectID, chapterIDs).Scan(&hasActivePublication); err != nil {
		return fmt.Errorf("check existing publication records: %w", err)
	}
	if hasActivePublication {
		return fmt.Errorf("one or more chapters are already publishing or published")
	}

	// At most 200 rows / 600 bind parameters: one bounded write replaces
	// per-chapter statements while retaining all-or-nothing claim semantics.
	var values strings.Builder
	args := make([]interface{}, 0, len(chapterIDs)*3)
	for i, chapterID := range chapterIDs {
		if i > 0 {
			values.WriteByte(',')
		}
		fmt.Fprintf(&values, "($%d,$%d,$%d,'uploading','')", len(args)+1, len(args)+2, len(args)+3)
		args = append(args, uuid.NewString(), projectID, chapterID)
	}
	result, err := tx.Exec(ctx, `INSERT INTO fanqie_uploads (id,project_id,chapter_id,status,error_message)
		VALUES `+values.String()+`
		ON CONFLICT (project_id,chapter_id) DO UPDATE SET
		status='uploading',error_message='',fanqie_chapter_id='',uploaded_at=NULL,updated_at=NOW()
		WHERE fanqie_uploads.status IN ('pending','failed')`, args...)
	if err != nil {
		return fmt.Errorf("create publication claims: %w", err)
	}
	if result.RowsAffected() != int64(len(chapterIDs)) {
		return fmt.Errorf("one or more chapters are already publishing or published")
	}
	return tx.Commit(ctx)
}

func (h *Handler) persistFanqieUploadsTerminal(
	projectID string,
	chapterIDs []string,
	status string,
	message string,
) error {
	if status != "failed" && status != "uncertain" {
		return fmt.Errorf("invalid fanqie terminal status %q", status)
	}
	if len(chapterIDs) == 0 {
		return errors.New("fanqie terminal update requires chapter ids")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	updated, err := h.projects.DB().Exec(ctx,
		`UPDATE fanqie_uploads
		 SET status=$3, error_message=$4, uploaded_at=NULL, updated_at=NOW()
		 WHERE project_id=$1 AND chapter_id=ANY($2::uuid[]) AND status='uploading'`,
		projectID, chapterIDs, status, truncateFanqieError(message, 4_000))
	if err != nil {
		return fmt.Errorf("persist fanqie batch %s status: %w", status, err)
	}
	if updated.RowsAffected() != int64(len(chapterIDs)) {
		return fmt.Errorf(
			"persist fanqie batch %s status: updated %d of %d upload claims",
			status, updated.RowsAffected(), len(chapterIDs))
	}
	return nil
}

func (h *Handler) persistFanqieBatchResults(
	ctx context.Context,
	projectID string,
	chapterIDs []string,
	resultByID map[string]fanqieBatchUploadResult,
) error {
	tx, err := h.projects.DB().Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	batch := &database.Batch{}
	for _, chapterID := range chapterIDs {
		result, ok := resultByID[chapterID]
		if !ok {
			return fmt.Errorf("missing upload result for chapter %s", chapterID)
		}
		if !validFanqieUploadStatus(result.status) {
			return fmt.Errorf("invalid upload status %q for chapter %s", result.status, chapterID)
		}
		if result.status == "success" && strings.TrimSpace(result.fanqieChapterID) == "" {
			return fmt.Errorf("successful upload result for chapter %s has no remote id", chapterID)
		}
		batch.Queue(
			`UPDATE fanqie_uploads
			 SET status=$3, error_message=$4, fanqie_chapter_id=$5,
			     uploaded_at=CASE WHEN $3='success' THEN NOW() ELSE NULL END,
			     updated_at=NOW()
			 WHERE project_id=$1 AND chapter_id=$2 AND status='uploading'`,
			projectID, chapterID, result.status, result.errorMessage, result.fanqieChapterID)
	}
	results := tx.SendBatch(ctx, batch)
	for i := 0; i < batch.Len(); i++ {
		tag, err := results.Exec()
		if err != nil {
			_ = results.Close()
			return fmt.Errorf("save upload result %d: %w", i+1, err)
		}
		if tag.RowsAffected() != 1 {
			_ = results.Close()
			return fmt.Errorf("upload record %d changed before result persistence", i+1)
		}
	}
	if err := results.Close(); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (h *Handler) respondFanqieBatchUncertain(
	c *gin.Context,
	projectID string,
	chapterIDs []string,
	message string,
) {
	if err := h.persistFanqieUploadsTerminal(projectID, chapterIDs, "uncertain", message); err != nil {
		h.logger.Error("persist uncertain fanqie batch",
			zap.String("project_id", projectID), zap.Int("chapters", len(chapterIDs)), zap.Error(err))
		c.JSON(500, gin.H{
			"status": "uncertain",
			"error":  "批量上传结果不确定，且状态保存失败，请先核对番茄后台",
		})
		return
	}
	results := make([]fanqieBatchAPIResult, 0, len(chapterIDs))
	for _, chapterID := range chapterIDs {
		results = append(results, fanqieBatchAPIResult{
			ChapterID: chapterID,
			Status:    "uncertain",
			Error:     message,
		})
	}
	c.JSON(202, fanqieBatchAPIResponse{
		Status:    "uncertain",
		Total:     len(chapterIDs),
		Uncertain: len(chapterIDs),
		Results:   results,
	})
}

// BatchUploadToFanqie uploads multiple chapters sequentially.
func (h *Handler) BatchUploadToFanqie(c *gin.Context) {
	projectID := c.Param("id")
	parsedProjectID, err := uuid.Parse(projectID)
	if err != nil {
		c.JSON(400, gin.H{"error": "invalid project id"})
		return
	}
	projectID = parsedProjectID.String()

	var req struct {
		ChapterIDs []string `json:"chapter_ids"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || len(req.ChapterIDs) == 0 {
		c.JSON(400, gin.H{"error": "chapter_ids is required"})
		return
	}
	if len(req.ChapterIDs) > 200 {
		c.JSON(400, gin.H{"error": "chapter_ids must not exceed 200 entries"})
		return
	}

	ctx := c.Request.Context()

	cookies, bookID, err := h.getFanqieAccountFull(ctx, projectID)
	if err != nil || bookID == "" {
		c.JSON(400, gin.H{"error": "未配置番茄账号或作品"})
		return
	}

	// Validate and deduplicate before issuing one bulk chapter query.
	seen := make(map[string]struct{}, len(req.ChapterIDs))
	for index, cid := range req.ChapterIDs {
		parsedID, err := uuid.Parse(cid)
		if err != nil {
			c.JSON(400, gin.H{"error": "invalid chapter id: " + cid})
			return
		}
		normalizedID := parsedID.String()
		if _, duplicate := seen[normalizedID]; duplicate {
			c.JSON(400, gin.H{"error": "chapter_ids must not contain duplicates"})
			return
		}
		seen[normalizedID] = struct{}{}
		req.ChapterIDs[index] = normalizedID
	}

	db := h.projects.DB()
	rows, err := db.Query(ctx,
		`SELECT id, chapter_num, title, content, status,version
		 FROM chapters
		 WHERE project_id=$1 AND id=ANY($2::uuid[])`, projectID, req.ChapterIDs)
	if err != nil {
		c.JSON(500, gin.H{"error": "读取待上传章节失败"})
		return
	}
	type fanqieChapter struct {
		id         string
		chapterNum int
		title      string
		content    string
		status     string
		version    int
	}
	chapterByID := make(map[string]fanqieChapter, len(req.ChapterIDs))
	for rows.Next() {
		var chapter fanqieChapter
		if err := rows.Scan(&chapter.id, &chapter.chapterNum, &chapter.title, &chapter.content, &chapter.status, &chapter.version); err != nil {
			rows.Close()
			c.JSON(500, gin.H{"error": "读取待上传章节失败"})
			return
		}
		chapterByID[chapter.id] = chapter
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		c.JSON(500, gin.H{"error": "读取待上传章节失败"})
		return
	}
	rows.Close()
	if len(chapterByID) != len(req.ChapterIDs) {
		c.JSON(404, gin.H{"error": "一个或多个章节不存在或不属于当前项目"})
		return
	}

	chapters := make([]map[string]interface{}, 0, len(req.ChapterIDs))
	chapterVersions := make(map[string]int, len(req.ChapterIDs))
	for _, cid := range req.ChapterIDs {
		chapter := chapterByID[cid]
		chapterVersions[cid] = chapter.version
		if chapter.status != "approved" {
			c.JSON(409, gin.H{"error": "章节尚未审核通过，不能发布: " + cid})
			return
		}
		title := strings.TrimSpace(chapter.title)
		if title == "" {
			title = fmt.Sprintf("第%d章", chapter.chapterNum)
		}
		if strings.TrimSpace(chapter.content) == "" {
			c.JSON(400, gin.H{"error": "章节正文为空: " + cid})
			return
		}
		chapters = append(chapters, map[string]interface{}{
			"chapter_id": cid,
			"title":      title,
			"content":    chapter.content,
		})
	}

	if err := h.setFanqieUploadsUploading(ctx, projectID, req.ChapterIDs, chapterVersions); err != nil {
		c.JSON(409, gin.H{"error": "章节版本或审稿依据已变化、后处理未完成，或当前被其他操作占用；请刷新并重新检查"})
		return
	}

	// Call sidecar batch upload
	raw, err := h.sidecar.PostOnce(ctx, "/fanqie/batch-upload", map[string]interface{}{
		"project_id": projectID,
		"cookies":    cookies,
		"book_id":    bookID,
		"chapters":   chapters,
	})
	if err != nil {
		h.logger.Error("batch upload to fanqie", zap.Error(err))
		h.respondFanqieBatchUncertain(c, projectID, req.ChapterIDs,
			"上传请求已发出，但未收到可验证的批量结果，请先核对番茄后台")
		return
	}

	batchResult, resultByID, err := normalizeFanqieBatchResponse(raw, req.ChapterIDs)
	if err != nil {
		h.logger.Error("invalid fanqie batch response", zap.Error(err))
		h.respondFanqieBatchUncertain(c, projectID, req.ChapterIDs,
			"批量上传服务返回了无法验证的结果，请先核对番茄后台")
		return
	}
	persistCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	persistErr := h.persistFanqieBatchResults(persistCtx, projectID, req.ChapterIDs, resultByID)
	cancel()
	if persistErr != nil {
		h.logger.Error("persist fanqie batch results", zap.Error(persistErr))
		if stateErr := h.persistFanqieUploadsTerminal(
			projectID, req.ChapterIDs, "uncertain", "批量上传结果持久化失败，请核对远端状态"); stateErr != nil {
			h.logger.Error("persist uncertain state after fanqie batch write failure", zap.Error(stateErr))
			c.JSON(500, gin.H{
				"status": "uncertain",
				"error":  "保存批量上传结果失败，且无法保存待确认状态，请先核对番茄后台",
			})
			return
		}
		c.JSON(500, gin.H{
			"status": "uncertain",
			"error":  "保存批量上传结果失败，已标记为待确认，请先核对番茄后台",
		})
		return
	}

	if batchResult.Uncertain > 0 {
		c.JSON(202, batchResult)
		return
	}
	if batchResult.Failed > 0 {
		c.JSON(207, batchResult)
		return
	}
	c.JSON(200, batchResult)
}

// ── Upload Status ────────────────────────────────────────────────────────────

// ListFanqieUploads returns upload records for all chapters in a project.
func (h *Handler) ListFanqieUploads(c *gin.Context) {
	projectID := c.Param("id")
	if _, err := uuid.Parse(projectID); err != nil {
		c.JSON(400, gin.H{"error": "invalid project id"})
		return
	}

	ctx := c.Request.Context()
	db := h.projects.DB()

	rows, err := db.Query(ctx, `
		SELECT fu.chapter_id, c.chapter_num, c.title, fu.status,
		       fu.fanqie_chapter_id, fu.error_message, fu.uploaded_at
		FROM fanqie_uploads fu
		JOIN chapters c ON c.id = fu.chapter_id
		WHERE fu.project_id = $1
		ORDER BY c.chapter_num
	`, projectID)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	defer rows.Close()

	type uploadRow struct {
		ChapterID       string     `json:"chapter_id"`
		ChapterNum      int        `json:"chapter_num"`
		Title           string     `json:"title"`
		Status          string     `json:"status"`
		FanqieChapterID string     `json:"fanqie_chapter_id"`
		ErrorMessage    string     `json:"error_message"`
		UploadedAt      *time.Time `json:"uploaded_at"`
	}

	uploads := make([]uploadRow, 0)
	for rows.Next() {
		var r uploadRow
		if err := rows.Scan(&r.ChapterID, &r.ChapterNum, &r.Title, &r.Status,
			&r.FanqieChapterID, &r.ErrorMessage, &r.UploadedAt); err != nil {
			c.JSON(500, gin.H{"error": "读取上传记录失败"})
			return
		}
		uploads = append(uploads, r)
	}
	if err := rows.Err(); err != nil {
		c.JSON(500, gin.H{"error": "读取上传记录失败"})
		return
	}

	c.JSON(200, gin.H{"data": uploads})
}

// GetFanqieLoginScreenshot returns a screenshot of the Fanqie login page.
func (h *Handler) GetFanqieLoginScreenshot(c *gin.Context) {
	projectID := c.Param("id")
	if _, err := uuid.Parse(projectID); err != nil {
		c.JSON(400, gin.H{"error": "invalid project id"})
		return
	}

	raw, err := h.sidecar.Post(c.Request.Context(), "/fanqie/login-screenshot", map[string]interface{}{
		"project_id": projectID,
	})
	if err != nil {
		c.JSON(500, gin.H{"error": "获取登录页截图失败: " + err.Error()})
		return
	}

	c.Data(200, "application/json", raw)
}

// ── Helpers ──────────────────────────────────────────────────────────────────

func (h *Handler) getFanqieCookies(ctx context.Context, projectID string) (string, error) {
	db := h.projects.DB()
	var cookies string
	err := db.QueryRow(ctx, `
		SELECT cookies FROM fanqie_accounts WHERE project_id = $1 AND status != 'unconfigured'
	`, projectID).Scan(&cookies)
	if err != nil {
		return "", err
	}
	decrypted, err := appcrypto.Decrypt(cookies, h.encryptionKey)
	if err != nil {
		return "", fmt.Errorf("decrypt fanqie cookies: %w", err)
	}
	return decrypted, nil
}

func (h *Handler) getValidatedFanqieCookies(ctx context.Context, projectID string) (string, error) {
	var encryptedCookies string
	err := h.projects.DB().QueryRow(ctx,
		`SELECT cookies FROM fanqie_accounts WHERE project_id=$1 AND status='active'`, projectID).
		Scan(&encryptedCookies)
	if err != nil {
		return "", err
	}
	decrypted, err := appcrypto.Decrypt(encryptedCookies, h.encryptionKey)
	if err != nil {
		return "", fmt.Errorf("decrypt fanqie cookies: %w", err)
	}
	return decrypted, nil
}

func (h *Handler) getFanqieAccountFull(ctx context.Context, projectID string) (cookies, bookID string, err error) {
	db := h.projects.DB()
	var encryptedCookies string
	err = db.QueryRow(ctx, `
		SELECT cookies, book_id FROM fanqie_accounts
		WHERE project_id = $1 AND status = 'active'
	`, projectID).Scan(&encryptedCookies, &bookID)
	if err != nil {
		return "", "", err
	}
	cookies, err = appcrypto.Decrypt(encryptedCookies, h.encryptionKey)
	return
}
