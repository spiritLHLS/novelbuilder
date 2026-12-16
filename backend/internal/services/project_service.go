package services

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

// ============================================================
// Project Service
// ============================================================

type ProjectService struct {
	db     *database.DB
	orm    *gorm.DB
	logger *zap.Logger
}

var (
	ErrProjectNotFound               = errors.New("project not found")
	ErrProjectHasExternalPublication = errors.New("project has active or completed external publications")
	ErrProjectDeletionInProgress     = errors.New("project deletion cleanup is already in progress")
	ErrProjectDeletionPending        = errors.New("project deletion cleanup requires retry")
	ErrInvalidProjectRequest         = errors.New("invalid project request")
	ErrInvalidProjectTransition      = errors.New("invalid project status transition")
	ErrProjectLifecycleSuperseded    = errors.New("project lifecycle action was superseded")
)

func NewProjectService(db *database.DB, orm *gorm.DB, logger *zap.Logger) *ProjectService {
	return &ProjectService{db: db, orm: orm, logger: logger}
}

func nullableString(value string) *string {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	return &value
}

func normalizeCreationMode(mode string) string {
	mode = strings.ToLower(strings.TrimSpace(mode))
	switch mode {
	case "scratch", "own_outline", "prompt_only", "reference_style", "rewrite_original", "continuation", "same_style_new_world", "same_world_new_story":
		return mode
	default:
		return "prompt_only"
	}
}

func isSupportedCreationMode(mode string) bool {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "scratch", "own_outline", "prompt_only", "reference_style", "rewrite_original", "continuation", "same_style_new_world", "same_world_new_story":
		return true
	default:
		return false
	}
}

func isSupportedProjectLanguage(language string) bool {
	switch strings.ToLower(strings.TrimSpace(language)) {
	case "zh", "zh-cn", "zh_cn", "chinese", "中文", "简体中文", "en", "en-us", "en_us", "english", "ja", "ja-jp", "ja_jp", "japanese", "日本語", "日语":
		return true
	default:
		return false
	}
}

func validateProjectText(req models.CreateProjectRequest) error {
	if utf8.RuneCountInString(strings.TrimSpace(req.Title)) == 0 || utf8.RuneCountInString(strings.TrimSpace(req.Title)) > 200 {
		return fmt.Errorf("%w: title is required and must not exceed 200 characters", ErrInvalidProjectRequest)
	}
	if utf8.RuneCountInString(strings.TrimSpace(req.Genre)) > 50 {
		return fmt.Errorf("%w: genre must not exceed 50 characters", ErrInvalidProjectRequest)
	}
	if utf8.RuneCountInString(req.Description) > 20_000 || utf8.RuneCountInString(req.StyleDescription) > 10_000 {
		return fmt.Errorf("%w: project description or style description is too long", ErrInvalidProjectRequest)
	}
	return nil
}

func normalizeProjectLanguage(language string) string {
	switch strings.ToLower(strings.TrimSpace(language)) {
	case "en", "en-us", "en_us", "english":
		return "en-US"
	case "ja", "ja-jp", "ja_jp", "japanese", "日本語", "日语":
		return "ja-JP"
	case "zh", "zh-cn", "zh_cn", "chinese", "中文", "简体中文", "":
		return "zh-CN"
	default:
		return "zh-CN"
	}
}

func (s *ProjectService) Ping(ctx context.Context) error {
	if s.orm != nil {
		sqlDB, err := s.orm.DB()
		if err != nil {
			return err
		}
		return sqlDB.PingContext(ctx)
	}
	return s.db.Ping(ctx)
}

// DB exposes the underlying connection pool for ad-hoc queries by handler layers.
func (s *ProjectService) DB() *database.DB {
	return s.db
}

func (s *ProjectService) List(ctx context.Context) ([]models.Project, error) {
	return s.ListForUser(ctx, "", true)
}

func (s *ProjectService) ListForUser(ctx context.Context, userID string, includeAll bool) ([]models.Project, error) {
	if s.orm != nil {
		var rows []database.ProjectSchema
		query := s.orm.WithContext(ctx).Order("created_at DESC")
		if !includeAll {
			query = query.Where("owner_id = ?", userID)
		}
		if err := query.Find(&rows).Error; err != nil {
			return nil, fmt.Errorf("list projects: %w", err)
		}
		projects := make([]models.Project, 0, len(rows))
		for _, row := range rows {
			projects = append(projects, projectSchemaToModel(row))
		}
		return projects, nil
	}

	where := ""
	args := []interface{}{}
	if !includeAll {
		where = "WHERE owner_id = $1"
		args = append(args, userID)
	}
	rows, err := s.db.Query(ctx,
		`SELECT id, COALESCE(owner_id::text, ''), title, genre, description, style_description, COALESCE(language, 'zh-CN'), target_words, chapter_words, status,
		        COALESCE(creation_mode, 'prompt_only'), COALESCE(project_type, 'original'), continuation_ref_id, COALESCE(continuation_start_chapter, 1),
		        created_at, updated_at
		 FROM projects `+where+` ORDER BY created_at DESC`, args...)
	if err != nil {
		return nil, fmt.Errorf("list projects: %w", err)
	}
	defer rows.Close()

	projects := make([]models.Project, 0)
	for rows.Next() {
		var p models.Project
		if err := rows.Scan(
			&p.ID, &p.OwnerID, &p.Title, &p.Genre, &p.Description, &p.StyleDescription,
			&p.Language,
			&p.TargetWords, &p.ChapterWords, &p.Status,
			&p.CreationMode, &p.ProjectType, &p.ContinuationRefID, &p.ContinuationStartChapter,
			&p.CreatedAt, &p.UpdatedAt,
		); err != nil {
			return nil, err
		}
		p.Language = normalizeProjectLanguage(p.Language)
		projects = append(projects, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list projects rows: %w", err)
	}
	return projects, nil
}

func (s *ProjectService) Create(ctx context.Context, req models.CreateProjectRequest) (*models.Project, error) {
	return s.CreateForOwner(ctx, req, "")
}

func (s *ProjectService) CreateForOwner(ctx context.Context, req models.CreateProjectRequest, ownerID string) (*models.Project, error) {
	req.Title = strings.TrimSpace(req.Title)
	req.Genre = strings.TrimSpace(req.Genre)
	if err := validateProjectText(req); err != nil {
		return nil, err
	}
	if req.TargetWords <= 0 {
		req.TargetWords = models.DefaultProjectTargetWords
	}
	if req.TargetWords < 10_000 || req.TargetWords > 10_000_000 {
		return nil, fmt.Errorf("%w: target_words must be between 10000 and 10000000", ErrInvalidProjectRequest)
	}
	if req.ChapterWords <= 0 {
		req.ChapterWords = models.DefaultProjectChapterWords
	}
	if req.ChapterWords < 500 || req.ChapterWords > 20_000 {
		return nil, fmt.Errorf("%w: chapter_words must be between 500 and 20000", ErrInvalidProjectRequest)
	}
	if req.ProjectType == "" {
		req.ProjectType = "original"
	}
	if req.CreationMode == "" {
		req.CreationMode = "prompt_only"
	}
	if !isSupportedCreationMode(req.CreationMode) {
		return nil, fmt.Errorf("%w: unsupported creation_mode", ErrInvalidProjectRequest)
	}
	req.CreationMode = normalizeCreationMode(req.CreationMode)
	if req.CreationMode == "continuation" {
		req.ProjectType = "continuation"
	}
	if req.Language == "" {
		req.Language = "zh-CN"
	}
	if !isSupportedProjectLanguage(req.Language) {
		return nil, fmt.Errorf("%w: language must be zh-CN, en-US, or ja-JP", ErrInvalidProjectRequest)
	}
	req.Language = normalizeProjectLanguage(req.Language)
	if req.ProjectType != "original" && req.ProjectType != "continuation" {
		return nil, fmt.Errorf("%w: project_type must be original or continuation", ErrInvalidProjectRequest)
	}
	if req.ContinuationRefID != nil {
		return nil, fmt.Errorf("%w: configure the continuation reference after project creation", ErrInvalidProjectRequest)
	}
	if req.ProjectType == "continuation" && req.ContinuationStartChapter <= 0 {
		req.ContinuationStartChapter = 1
	}
	id := uuid.New().String()
	if s.orm != nil {
		now := time.Now()
		row := database.ProjectSchema{
			ID:                       id,
			OwnerID:                  nullableString(ownerID),
			Title:                    req.Title,
			Genre:                    req.Genre,
			Description:              req.Description,
			StyleDescription:         req.StyleDescription,
			Language:                 req.Language,
			TargetWords:              req.TargetWords,
			ChapterWords:             req.ChapterWords,
			Status:                   "draft",
			CreationMode:             req.CreationMode,
			ProjectType:              req.ProjectType,
			ContinuationRefID:        req.ContinuationRefID,
			ContinuationStartChapter: req.ContinuationStartChapter,
			CreatedAt:                &now,
			UpdatedAt:                &now,
		}
		if err := s.orm.WithContext(ctx).Create(&row).Error; err != nil {
			return nil, fmt.Errorf("create project: %w", err)
		}
		project := projectSchemaToModel(row)
		return &project, nil
	}
	var p models.Project
	err := s.db.QueryRow(ctx,
		`INSERT INTO projects (id, owner_id, title, genre, description, style_description, language, target_words, chapter_words, status,
		                       creation_mode, project_type, continuation_ref_id, continuation_start_chapter, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 'draft', $10, $11, $12, $13, NOW(), NOW())
		 RETURNING id, COALESCE(owner_id::text, ''), title, genre, description, style_description, COALESCE(language, 'zh-CN'), target_words, chapter_words, status,
		           COALESCE(creation_mode, 'prompt_only'), COALESCE(project_type, 'original'), continuation_ref_id, COALESCE(continuation_start_chapter, 1),
		           created_at, updated_at`,
		id, nullableString(ownerID), req.Title, req.Genre, req.Description, req.StyleDescription, req.Language, req.TargetWords, req.ChapterWords,
		req.CreationMode, req.ProjectType, req.ContinuationRefID, req.ContinuationStartChapter,
	).Scan(
		&p.ID, &p.OwnerID, &p.Title, &p.Genre, &p.Description, &p.StyleDescription,
		&p.Language,
		&p.TargetWords, &p.ChapterWords, &p.Status,
		&p.CreationMode, &p.ProjectType, &p.ContinuationRefID, &p.ContinuationStartChapter,
		&p.CreatedAt, &p.UpdatedAt,
	)
	if err != nil {
		return nil, fmt.Errorf("create project: %w", err)
	}
	return &p, nil
}

func (s *ProjectService) Get(ctx context.Context, id string) (*models.Project, error) {
	if s.orm != nil {
		var row database.ProjectSchema
		err := s.orm.WithContext(ctx).First(&row, "id = ?", id).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("get project: %w", err)
		}
		project := projectSchemaToModel(row)
		return &project, nil
	}

	var p models.Project
	err := s.db.QueryRow(ctx,
		`SELECT id, COALESCE(owner_id::text, ''), title, genre, description, style_description, COALESCE(language, 'zh-CN'), target_words, chapter_words, status,
		        COALESCE(creation_mode, 'prompt_only'), COALESCE(project_type, 'original'), continuation_ref_id, COALESCE(continuation_start_chapter, 1),
		        created_at, updated_at
		 FROM projects WHERE id = $1`, id,
	).Scan(
		&p.ID, &p.OwnerID, &p.Title, &p.Genre, &p.Description, &p.StyleDescription,
		&p.Language,
		&p.TargetWords, &p.ChapterWords, &p.Status,
		&p.CreationMode, &p.ProjectType, &p.ContinuationRefID, &p.ContinuationStartChapter,
		&p.CreatedAt, &p.UpdatedAt,
	)
	if errors.Is(err, database.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get project: %w", err)
	}
	p.Language = normalizeProjectLanguage(p.Language)
	return &p, nil
}

func (s *ProjectService) Update(ctx context.Context, id string, req models.CreateProjectRequest) (*models.Project, error) {
	existing, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if existing == nil {
		return nil, fmt.Errorf("update project: not found")
	}
	if existing.Status == "deleting" {
		return nil, ErrProjectNotFound
	}
	req.Title = strings.TrimSpace(req.Title)
	req.Genre = strings.TrimSpace(req.Genre)
	if err := validateProjectText(req); err != nil {
		return nil, err
	}
	if req.TargetWords != 0 && (req.TargetWords < 10_000 || req.TargetWords > 10_000_000) {
		return nil, fmt.Errorf("%w: target_words must be between 10000 and 10000000", ErrInvalidProjectRequest)
	}
	if req.ChapterWords != 0 && (req.ChapterWords < 500 || req.ChapterWords > 20_000) {
		return nil, fmt.Errorf("%w: chapter_words must be between 500 and 20000", ErrInvalidProjectRequest)
	}
	if req.TargetWords <= 0 {
		req.TargetWords = existing.TargetWords
	}
	if req.ChapterWords <= 0 {
		req.ChapterWords = existing.ChapterWords
	}
	if req.Language == "" {
		req.Language = existing.Language
	}
	if req.Language == "" {
		req.Language = "zh-CN"
	}
	if !isSupportedProjectLanguage(req.Language) {
		return nil, fmt.Errorf("%w: language must be zh-CN, en-US, or ja-JP", ErrInvalidProjectRequest)
	}
	req.Language = normalizeProjectLanguage(req.Language)
	if req.CreationMode == "" {
		req.CreationMode = existing.CreationMode
	}
	if !isSupportedCreationMode(req.CreationMode) {
		return nil, fmt.Errorf("%w: unsupported creation_mode", ErrInvalidProjectRequest)
	}
	req.CreationMode = normalizeCreationMode(req.CreationMode)
	projectType := "original"
	continuationRefID := (*string)(nil)
	continuationStartChapter := 1
	if req.CreationMode == "continuation" {
		projectType = "continuation"
		continuationRefID = existing.ContinuationRefID
		continuationStartChapter = existing.ContinuationStartChapter
		if continuationStartChapter <= 0 {
			continuationStartChapter = 1
		}
	}
	dbTx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin project update: %w", err)
	}
	defer dbTx.Rollback(ctx)
	var p models.Project
	err = dbTx.QueryRow(ctx,
		`UPDATE projects
		 SET title = $1, genre = $2, description = $3, style_description = $4,
		     language = $5, target_words = $6, chapter_words = $7, creation_mode = $8,
		     project_type=$9, continuation_ref_id=$10, continuation_start_chapter=$11, updated_at = NOW()
			 WHERE id = $12 AND status<>'deleting'
		 RETURNING id, COALESCE(owner_id::text, ''), title, genre, description, style_description, COALESCE(language, 'zh-CN'), target_words, chapter_words, status,
		           COALESCE(creation_mode, 'prompt_only'), COALESCE(project_type, 'original'), continuation_ref_id, COALESCE(continuation_start_chapter, 1),
		           created_at, updated_at`,
		req.Title, req.Genre, req.Description, req.StyleDescription,
		req.Language, req.TargetWords, req.ChapterWords, req.CreationMode,
		projectType, continuationRefID, continuationStartChapter, id,
	).Scan(
		&p.ID, &p.OwnerID, &p.Title, &p.Genre, &p.Description, &p.StyleDescription,
		&p.Language,
		&p.TargetWords, &p.ChapterWords, &p.Status,
		&p.CreationMode, &p.ProjectType, &p.ContinuationRefID, &p.ContinuationStartChapter,
		&p.CreatedAt, &p.UpdatedAt,
	)
	if errors.Is(err, database.ErrNoRows) {
		return nil, ErrProjectNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("update project: %w", err)
	}
	if err := invalidateProjectNarrativeReviews(ctx, dbTx, id); err != nil {
		return nil, fmt.Errorf("invalidate project narrative reviews: %w", err)
	}
	if err := dbTx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit project update: %w", err)
	}
	return &p, nil
}

func (s *ProjectService) ClaimDeletion(ctx context.Context, id string) (string, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	var status string
	if err := tx.QueryRow(ctx, `SELECT status FROM projects WHERE id=$1 FOR UPDATE`, id).Scan(&status); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return "", ErrProjectNotFound
		}
		return "", err
	}
	var hasExternalPublication bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(
		   SELECT 1 FROM fanqie_uploads
		   WHERE project_id=$1 AND status IN ('uploading','success','uncertain')
		 )`, id).Scan(&hasExternalPublication); err != nil {
		return "", err
	}
	if hasExternalPublication {
		return "", ErrProjectHasExternalPublication
	}
	if status == "deleting" {
		return "", ErrProjectDeletionInProgress
	}
	updated, err := tx.Exec(ctx,
		`UPDATE projects
		 SET status='deleting', lifecycle_revision=COALESCE(lifecycle_revision,0)+1, updated_at=NOW()
		 WHERE id=$1 AND status=$2`, id, status)
	if err != nil {
		return "", err
	}
	if updated.RowsAffected() == 0 {
		return "", fmt.Errorf("project changed before deletion claim")
	}
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	return status, nil
}

func (s *ProjectService) RestoreAfterFailedDeletion(ctx context.Context, id, previousStatus string) error {
	if previousStatus == "" || previousStatus == "deleting" {
		previousStatus = "paused"
	}
	updated, err := s.db.Exec(ctx,
		`UPDATE projects
		 SET status=$2, lifecycle_revision=COALESCE(lifecycle_revision,0)+1, updated_at=NOW()
		 WHERE id=$1 AND status='deleting'`, id, previousStatus)
	if err != nil {
		return err
	}
	if updated.RowsAffected() == 0 {
		return fmt.Errorf("project deletion claim no longer exists")
	}
	return nil
}

func (s *ProjectService) Delete(ctx context.Context, id string) error {
	var hasExternalPublication bool
	if err := s.db.QueryRow(ctx,
		`SELECT EXISTS(
		   SELECT 1 FROM fanqie_uploads
		   WHERE project_id=$1 AND status IN ('uploading','success','uncertain')
		 )`, id).Scan(&hasExternalPublication); err != nil {
		return fmt.Errorf("check project publication state: %w", err)
	}
	if hasExternalPublication {
		return ErrProjectHasExternalPublication
	}
	lease := projectContentCleanupLease{ProjectID: id}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	if err := lease.verify(ctx, tx); err != nil {
		_ = tx.Rollback(ctx)
		if errors.Is(err, errProjectDeletionLeaseLost) {
			var exists bool
			if existsErr := s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM projects WHERE id=$1)`, id).Scan(&exists); existsErr != nil {
				return existsErr
			}
			if !exists {
				return nil
			}
			return fmt.Errorf("project must be claimed before deletion")
		}
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("confirm project deletion claim: %w", err)
	}

	filePaths, err := s.listProjectReferenceUploadFiles(ctx, id)
	if err != nil {
		return err
	}
	// Persist file cleanup before reference rows are removed in bounded batches.
	// A crash after an early batch must not lose the only copy of those paths.
	if err := queueManagedUploadCleanupDurably(ctx, s.db, id, filePaths); err != nil {
		return fmt.Errorf("%w: queue project upload cleanup: %w", ErrProjectDeletionPending, err)
	}
	if err := s.clearProjectContentInBatches(ctx, lease); err != nil {
		return fmt.Errorf("%w: clear project content: %w", ErrProjectDeletionPending, err)
	}
	if err := s.finalizeProjectDeletion(ctx, lease); err != nil {
		return fmt.Errorf("%w: finalize project deletion: %w", ErrProjectDeletionPending, err)
	}

	for _, filePath := range filePaths {
		if err := removeManagedUploadFile(filePath); err != nil {
			if s.logger != nil {
				s.logger.Warn("failed to remove project upload file", zap.String("path", filePath), zap.Error(err))
			}
		}
	}
	return nil
}

func removeManagedUploadFile(filePath string) error {
	target, err := ManagedUploadPath(filePath)
	if err != nil {
		return fmt.Errorf("refusing to remove unmanaged path: %w", err)
	}
	if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (s *ProjectService) UpdateFanfic(ctx context.Context, id string, fanficMode *string, sourceText string) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin fanfic update: %w", err)
	}
	defer tx.Rollback(ctx)
	updated, err := tx.Exec(ctx,
		`UPDATE projects SET fanfic_mode = $2, fanfic_source_text = $3, updated_at = NOW()
		 WHERE id = $1 AND status<>'deleting'`, id, fanficMode, sourceText)
	if err != nil {
		return err
	}
	if updated.RowsAffected() == 0 {
		return ErrProjectNotFound
	}
	if err := invalidateProjectNarrativeReviews(ctx, tx, id); err != nil {
		return fmt.Errorf("invalidate fanfic narrative reviews: %w", err)
	}
	return tx.Commit(ctx)
}

func (s *ProjectService) SetAutoWrite(ctx context.Context, id string, enabled bool, intervalMinutes int) error {
	if strings.TrimSpace(id) == "" {
		return fmt.Errorf("%w: project id is required", ErrInvalidProjectRequest)
	}
	if intervalMinutes < 1 || intervalMinutes > 1440 {
		return fmt.Errorf("%w: auto-write interval must be between 1 and 1440 minutes", ErrInvalidProjectRequest)
	}
	if s.orm != nil {
		result := s.orm.WithContext(ctx).Model(&database.ProjectSchema{}).Where("id = ? AND status <> ?", id, "deleting").Updates(map[string]interface{}{
			"auto_write_enabled":  enabled,
			"auto_write_interval": intervalMinutes,
			"updated_at":          time.Now(),
		})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return ErrProjectNotFound
		}
		return nil
	}
	tag, err := s.db.Exec(ctx,
		`UPDATE projects SET auto_write_enabled = $2, auto_write_interval = $3, updated_at = NOW()
		 WHERE id = $1 AND status<>'deleting'`,
		id, enabled, intervalMinutes)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrProjectNotFound
	}
	return nil
}

func (s *ProjectService) SetStatus(ctx context.Context, id string, status string) error {
	_, err := s.TransitionStatus(ctx, id, status)
	return err
}

// TransitionStatus serializes project state changes and optionally limits the
// accepted source states. Deletion uses its own claim flow and cannot be
// overridden by ordinary lifecycle actions.
func (s *ProjectService) TransitionStatus(ctx context.Context, id, status string, allowedFrom ...string) (string, error) {
	previous, _, err := s.TransitionStatusWithLifecycleRevision(ctx, id, status, allowedFrom...)
	return previous, err
}

// TransitionStatusWithLifecycleRevision advances a durable action revision
// even when the status value is unchanged. Queue controls carry that revision
// and reject completion after another lifecycle request has superseded them.
func (s *ProjectService) TransitionStatusWithLifecycleRevision(
	ctx context.Context,
	id, status string,
	allowedFrom ...string,
) (string, int64, error) {
	return s.transitionStatus(ctx, id, status, nil, allowedFrom...)
}

// TransitionStatusAtLifecycleRevision applies a follow-up only when no newer
// lifecycle request has started. Reset uses it to avoid changing a project
// back to draft after a concurrent resume or terminate request.
func (s *ProjectService) TransitionStatusAtLifecycleRevision(
	ctx context.Context,
	id, status string,
	expectedRevision int64,
	allowedFrom ...string,
) error {
	_, _, err := s.transitionStatus(ctx, id, status, &expectedRevision, allowedFrom...)
	return err
}

func (s *ProjectService) transitionStatus(
	ctx context.Context,
	id, status string,
	expectedRevision *int64,
	allowedFrom ...string,
) (string, int64, error) {
	status = strings.ToLower(strings.TrimSpace(status))
	switch status {
	case "draft", "active", "paused", "terminated", "archived", "completed":
	default:
		return "", 0, fmt.Errorf("%w: unsupported target status %q", ErrInvalidProjectTransition, status)
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return "", 0, fmt.Errorf("begin project status transition: %w", err)
	}
	defer tx.Rollback(ctx)
	var current string
	var currentRevision int64
	if err := tx.QueryRow(ctx,
		`SELECT status,COALESCE(lifecycle_revision,0) FROM projects WHERE id=$1 FOR UPDATE`, id,
	).Scan(&current, &currentRevision); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return "", 0, ErrProjectNotFound
		}
		return "", 0, fmt.Errorf("load project status: %w", err)
	}
	if current == "deleting" {
		return "", 0, fmt.Errorf("%w: project deletion is in progress", ErrInvalidProjectTransition)
	}
	if expectedRevision != nil && currentRevision != *expectedRevision {
		return "", 0, fmt.Errorf("%w: expected revision %d, got %d",
			ErrProjectLifecycleSuperseded, *expectedRevision, currentRevision)
	}
	if len(allowedFrom) > 0 {
		allowed := false
		for _, candidate := range allowedFrom {
			if current == candidate {
				allowed = true
				break
			}
		}
		if !allowed {
			return "", 0, fmt.Errorf("%w: cannot change project from %q to %q", ErrInvalidProjectTransition, current, status)
		}
	}
	nextRevision := currentRevision + 1
	updated, err := tx.Exec(ctx,
		`UPDATE projects
		 SET status=$2, lifecycle_revision=$3, updated_at=NOW()
		 WHERE id=$1 AND status=$4 AND COALESCE(lifecycle_revision,0)=$5`,
		id, status, nextRevision, current, currentRevision)
	if err != nil {
		return "", 0, fmt.Errorf("set project status: %w", err)
	}
	if updated.RowsAffected() == 0 {
		return "", 0, ErrProjectLifecycleSuperseded
	}
	if err := tx.Commit(ctx); err != nil {
		return "", 0, fmt.Errorf("commit project status transition: %w", err)
	}
	return current, nextRevision, nil
}

// SetContinuationMode updates a project to continuation mode with the given reference ID and start chapter.
func (s *ProjectService) SetContinuationMode(ctx context.Context, id string, refID string, startChapter int) error {
	var lastReferenceChapter, localChapterCount int
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin continuation configuration: %w", err)
	}
	defer tx.Rollback(ctx)
	var projectStatus string
	if err := tx.QueryRow(ctx, `SELECT status FROM projects WHERE id=$1 FOR UPDATE`, id).Scan(&projectStatus); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return ErrProjectNotFound
		}
		return fmt.Errorf("lock continuation project: %w", err)
	}
	if projectStatus == "deleting" {
		return ErrProjectNotFound
	}
	cleanupActive, err := referenceContentMutationLeaseActiveTx(ctx, tx, id)
	if err != nil {
		return err
	}
	if cleanupActive {
		return fmt.Errorf("%w: reference content cleanup is still rebuilding project canon", ErrInvalidProjectRequest)
	}
	var referenceStatus string
	if err := tx.QueryRow(ctx,
		`SELECT status FROM reference_materials WHERE id=$1 AND project_id=$2 FOR UPDATE`, refID, id,
	).Scan(&referenceStatus); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return fmt.Errorf("%w: continuation reference has no available chapters or belongs to another project", ErrInvalidProjectRequest)
		}
		return fmt.Errorf("lock continuation reference: %w", err)
	}
	if referenceStatus != "completed" {
		return fmt.Errorf("%w: continuation reference is not ready", ErrInvalidProjectRequest)
	}
	if err := validateReferenceAnalysisSourceTx(ctx, tx, id, refID); err != nil {
		return fmt.Errorf("%w: continuation reference source is incomplete: %v", ErrInvalidProjectRequest, err)
	}
	if err := tx.QueryRow(ctx,
		`SELECT COALESCE(MAX(chapter_no), 0)
		 FROM reference_book_chapters
		 WHERE ref_id=$1 AND is_deleted=FALSE`, refID,
	).Scan(&lastReferenceChapter); err != nil {
		return fmt.Errorf("validate continuation reference: %w", err)
	}
	if lastReferenceChapter <= 0 {
		return fmt.Errorf("%w: continuation reference has no available chapters or belongs to another project", ErrInvalidProjectRequest)
	}
	if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM chapters WHERE project_id=$1`, id).Scan(&localChapterCount); err != nil {
		return err
	}
	if localChapterCount > 0 {
		return fmt.Errorf("%w: continuation mode must be configured before local chapters are created", ErrInvalidProjectRequest)
	}
	if startChapter <= 0 {
		startChapter = lastReferenceChapter + 1
	}
	if startChapter <= lastReferenceChapter {
		return fmt.Errorf("%w: continuation_start_chapter must be greater than the last reference chapter", ErrInvalidProjectRequest)
	}
	tag, err := tx.Exec(ctx,
		`UPDATE projects
		 SET creation_mode = 'continuation', project_type = 'continuation', continuation_ref_id = $2, continuation_start_chapter = $3, updated_at = NOW()
		 WHERE id = $1 AND status<>'deleting'`,
		id, refID, startChapter)
	if err != nil {
		return fmt.Errorf("set continuation mode: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrProjectNotFound
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit continuation mode: %w", err)
	}
	if s.logger != nil {
		s.logger.Info("project set to continuation mode",
			zap.String("project_id", id),
			zap.String("ref_id", refID),
			zap.Int("start_chapter", startChapter))
	}
	return nil
}

func projectSchemaToModel(row database.ProjectSchema) models.Project {
	createdAt := time.Time{}
	if row.CreatedAt != nil {
		createdAt = *row.CreatedAt
	}
	updatedAt := time.Time{}
	if row.UpdatedAt != nil {
		updatedAt = *row.UpdatedAt
	}
	projectType := row.ProjectType
	if projectType == "" {
		projectType = "original"
	}
	creationMode := row.CreationMode
	if creationMode == "" {
		creationMode = "prompt_only"
	}
	startChapter := row.ContinuationStartChapter
	if startChapter <= 0 {
		startChapter = 1
	}
	language := normalizeProjectLanguage(row.Language)
	return models.Project{
		ID:                       row.ID,
		OwnerID:                  stringFromPtr(row.OwnerID),
		Title:                    row.Title,
		Genre:                    row.Genre,
		Description:              row.Description,
		StyleDescription:         row.StyleDescription,
		Language:                 language,
		TargetWords:              row.TargetWords,
		ChapterWords:             row.ChapterWords,
		Status:                   row.Status,
		CreationMode:             creationMode,
		ProjectType:              projectType,
		ContinuationRefID:        row.ContinuationRefID,
		ContinuationStartChapter: startChapter,
		CreatedAt:                createdAt,
		UpdatedAt:                updatedAt,
	}
}

func stringFromPtr(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
