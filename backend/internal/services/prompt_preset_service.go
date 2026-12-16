package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
	"go.uber.org/zap"
)

type PromptPresetService struct {
	db     *database.DB
	logger *zap.Logger
}

type PromptPresetBundle struct {
	Version    int                      `json:"version"`
	Type       string                   `json:"type"`
	ExportedAt time.Time                `json:"exported_at"`
	Presets    []PromptPresetBundleItem `json:"presets"`
}

type PromptPresetBundleItem struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Category    string          `json:"category"`
	Content     string          `json:"content"`
	Variables   json.RawMessage `json:"variables"`
	SortOrder   int             `json:"sort_order"`
}

var (
	ErrPromptPresetNotFound = errors.New("prompt preset not found")
	ErrInvalidPromptPreset  = errors.New("invalid prompt preset")
	ErrPromptPresetConflict = errors.New("prompt preset name already exists in this scope")
)

var promptPresetCategories = map[string]bool{
	"system": true, "worldbuilding": true, "character": true, "chapter": true, "other": true,
}

func NewPromptPresetService(db *database.DB, logger *zap.Logger) *PromptPresetService {
	return &PromptPresetService{db: db, logger: logger}
}

// List returns presets for a project plus all global presets.
// If projectID is nil, only global presets are returned.
func (s *PromptPresetService) List(ctx context.Context, projectID *string) ([]models.PromptPreset, error) {
	var (
		queryStr string
		args     []any
	)
	if projectID != nil {
		queryStr = `SELECT id, project_id, name, description, category, content, variables, is_global, sort_order, created_at, updated_at
			 FROM prompt_presets
			 WHERE project_id = $1 OR is_global = TRUE
			 ORDER BY is_global DESC, sort_order ASC, name ASC`
		args = []any{*projectID}
	} else {
		queryStr = `SELECT id, project_id, name, description, category, content, variables, is_global, sort_order, created_at, updated_at
			 FROM prompt_presets WHERE is_global = TRUE
			 ORDER BY sort_order ASC, name ASC`
	}

	rows, err := s.db.Query(ctx, queryStr, args...)
	if err != nil {
		return nil, fmt.Errorf("list prompt_presets: %w", err)
	}
	defer rows.Close()

	presets := make([]models.PromptPreset, 0)
	for rows.Next() {
		var p models.PromptPreset
		var variables json.RawMessage
		if err := rows.Scan(&p.ID, &p.ProjectID, &p.Name, &p.Description, &p.Category,
			&p.Content, rawJSONScanner{dst: &variables}, &p.IsGlobal, &p.SortOrder,
			&p.CreatedAt, &p.UpdatedAt); err != nil {
			return nil, err
		}
		p.Variables = variables
		presets = append(presets, p)
	}
	return presets, rows.Err()
}

func (s *PromptPresetService) Get(ctx context.Context, id string) (*models.PromptPreset, error) {
	var p models.PromptPreset
	var variables json.RawMessage
	err := s.db.QueryRow(ctx,
		`SELECT id, project_id, name, description, category, content, variables, is_global, sort_order, created_at, updated_at
		 FROM prompt_presets WHERE id = $1`, id).Scan(
		&p.ID, &p.ProjectID, &p.Name, &p.Description, &p.Category,
		&p.Content, rawJSONScanner{dst: &variables}, &p.IsGlobal, &p.SortOrder,
		&p.CreatedAt, &p.UpdatedAt)
	if errors.Is(err, database.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get prompt_preset: %w", err)
	}
	p.Variables = variables
	return &p, nil
}

func (s *PromptPresetService) Create(ctx context.Context, projectID *string, req models.CreatePromptPresetRequest) (*models.PromptPreset, error) {
	if err := normalizePromptPresetCreate(&req); err != nil {
		return nil, err
	}
	id := uuid.New().String()
	now := time.Now()

	variables := req.Variables
	if variables == nil {
		variables = []byte("{}")
	}
	isGlobal := projectID == nil

	_, err := s.db.Exec(ctx,
		`INSERT INTO prompt_presets (id, project_id, name, description, category, content, variables, is_global, sort_order, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $10)`,
		id, projectID, req.Name, req.Description, req.Category,
		req.Content, variables, isGlobal, req.SortOrder, now)
	if err != nil {
		return nil, mapPromptPresetConstraintError(err)
	}

	return &models.PromptPreset{
		ID: id, ProjectID: projectID, Name: req.Name,
		Description: req.Description, Category: req.Category,
		Content: req.Content, Variables: variables,
		IsGlobal: isGlobal, SortOrder: req.SortOrder,
		CreatedAt: now, UpdatedAt: now,
	}, nil
}

func (s *PromptPresetService) Update(ctx context.Context, id string, req models.UpdatePromptPresetRequest) (*models.PromptPreset, error) {
	if err := normalizePromptPresetUpdate(&req); err != nil {
		return nil, err
	}
	now := time.Now()

	var p models.PromptPreset
	var variables json.RawMessage
	err := s.db.QueryRow(ctx,
		`UPDATE prompt_presets SET
		   name = COALESCE(NULLIF($1,''), name),
		   description = COALESCE(NULLIF($2,''), description),
		   category = COALESCE(NULLIF($3,''), category),
		   content = COALESCE(NULLIF($4,''), content),
		   variables = COALESCE($5, variables),
		   is_global = CASE WHEN project_id IS NULL THEN TRUE ELSE FALSE END,
		   sort_order = COALESCE($6, sort_order),
		   updated_at = $7
		 WHERE id = $8
		 RETURNING id, project_id, name, description, category, content, variables, is_global, sort_order, created_at, updated_at`,
		req.Name, req.Description, req.Category, req.Content,
		req.Variables, req.SortOrder, now, id).Scan(
		&p.ID, &p.ProjectID, &p.Name, &p.Description, &p.Category,
		&p.Content, rawJSONScanner{dst: &variables}, &p.IsGlobal, &p.SortOrder,
		&p.CreatedAt, &p.UpdatedAt)
	if err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return nil, ErrPromptPresetNotFound
		}
		return nil, mapPromptPresetConstraintError(err)
	}
	p.Variables = variables
	return &p, nil
}

func normalizePromptPresetCreate(req *models.CreatePromptPresetRequest) error {
	req.Name = strings.TrimSpace(req.Name)
	req.Description = strings.TrimSpace(req.Description)
	req.Category = strings.TrimSpace(req.Category)
	req.Content = strings.TrimSpace(req.Content)
	if req.Category == "" {
		req.Category = "other"
	}
	return validatePromptPreset(req.Name, req.Description, req.Category, req.Content, req.Variables, true)
}

func normalizePromptPresetUpdate(req *models.UpdatePromptPresetRequest) error {
	req.Name = strings.TrimSpace(req.Name)
	req.Description = strings.TrimSpace(req.Description)
	req.Category = strings.TrimSpace(req.Category)
	req.Content = strings.TrimSpace(req.Content)
	return validatePromptPreset(req.Name, req.Description, req.Category, req.Content, req.Variables, false)
}

func validatePromptPreset(name, description, category, content string, variables json.RawMessage, required bool) error {
	if (required || name != "") && (name == "" || len([]rune(name)) > 200) {
		return fmt.Errorf("%w: name must contain 1 to 200 characters", ErrInvalidPromptPreset)
	}
	if len([]rune(description)) > 2000 {
		return fmt.Errorf("%w: description exceeds 2000 characters", ErrInvalidPromptPreset)
	}
	if (required || category != "") && !promptPresetCategories[category] {
		return fmt.Errorf("%w: unsupported category %q", ErrInvalidPromptPreset, category)
	}
	if (required || content != "") && (content == "" || len([]rune(content)) > 50000) {
		return fmt.Errorf("%w: content must contain 1 to 50000 characters", ErrInvalidPromptPreset)
	}
	if variables != nil {
		values := map[string]string{}
		if err := json.Unmarshal(variables, &values); err != nil {
			return fmt.Errorf("%w: variables must be a JSON object of string values", ErrInvalidPromptPreset)
		}
		if len(values) > 100 {
			return fmt.Errorf("%w: variables cannot contain more than 100 entries", ErrInvalidPromptPreset)
		}
		for key, value := range values {
			if strings.TrimSpace(key) == "" || len([]rune(key)) > 100 || len([]rune(value)) > 4000 {
				return fmt.Errorf("%w: variable names or values exceed limits", ErrInvalidPromptPreset)
			}
		}
	}
	return nil
}

func mapPromptPresetConstraintError(err error) error {
	if err == nil {
		return nil
	}
	message := strings.ToLower(err.Error())
	if strings.Contains(message, "unique constraint") || strings.Contains(message, "duplicate key") {
		return fmt.Errorf("%w: %v", ErrPromptPresetConflict, err)
	}
	return fmt.Errorf("prompt preset: %w", err)
}

func (s *PromptPresetService) Delete(ctx context.Context, id string) error {
	_, err := s.db.Exec(ctx, `DELETE FROM prompt_presets WHERE id = $1`, id)
	return err
}

func (s *PromptPresetService) ExportProject(ctx context.Context, projectID string) (*PromptPresetBundle, error) {
	rows, err := s.db.Query(ctx,
		`SELECT name, description, category, content, variables, sort_order
		 FROM prompt_presets WHERE project_id=$1 ORDER BY sort_order, name`, projectID)
	if err != nil {
		return nil, fmt.Errorf("export prompt presets: %w", err)
	}
	defer rows.Close()
	bundle := &PromptPresetBundle{
		Version: 1, Type: "project_prompt_presets", ExportedAt: time.Now(), Presets: make([]PromptPresetBundleItem, 0),
	}
	for rows.Next() {
		var item PromptPresetBundleItem
		if err := rows.Scan(&item.Name, &item.Description, &item.Category, &item.Content,
			rawJSONScanner{dst: &item.Variables}, &item.SortOrder); err != nil {
			return nil, err
		}
		bundle.Presets = append(bundle.Presets, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return bundle, nil
}

func (s *PromptPresetService) ImportProject(ctx context.Context, projectID string, bundle *PromptPresetBundle) error {
	if bundle == nil || bundle.Type != "project_prompt_presets" || bundle.Version != 1 {
		return fmt.Errorf("%w: unsupported project prompt preset bundle", ErrInvalidPromptPreset)
	}
	if len(bundle.Presets) > 500 {
		return fmt.Errorf("%w: bundle contains more than 500 presets", ErrInvalidPromptPreset)
	}
	requests := make([]models.CreatePromptPresetRequest, len(bundle.Presets))
	seenNames := make(map[string]bool, len(bundle.Presets))
	for i, item := range bundle.Presets {
		req := models.CreatePromptPresetRequest{
			Name: item.Name, Description: item.Description, Category: item.Category,
			Content: item.Content, Variables: item.Variables, SortOrder: item.SortOrder,
		}
		if err := normalizePromptPresetCreate(&req); err != nil {
			return fmt.Errorf("preset %d: %w", i+1, err)
		}
		nameKey := strings.ToLower(req.Name)
		if seenNames[nameKey] {
			return fmt.Errorf("%w: duplicate name %q in bundle", ErrInvalidPromptPreset, req.Name)
		}
		seenNames[nameKey] = true
		requests[i] = req
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var lockedID string
	if err := tx.QueryRow(ctx, `SELECT id FROM projects WHERE id=$1 FOR UPDATE`, projectID).Scan(&lockedID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM prompt_presets WHERE project_id=$1`, projectID); err != nil {
		return err
	}
	rows := make([][]interface{}, 0, len(requests))
	for _, req := range requests {
		variables := req.Variables
		if variables == nil {
			variables = json.RawMessage(`{}`)
		}
		rows = append(rows, []interface{}{
			uuid.New().String(), projectID, req.Name, req.Description, req.Category,
			req.Content, variables, req.SortOrder,
		})
	}
	if err := executeBulkValues(ctx, tx,
		`INSERT INTO prompt_presets
		 (id, project_id, name, description, category, content, variables, sort_order, is_global, created_at, updated_at)`,
		rows, `,FALSE,NOW(),NOW()`, "",
	); err != nil {
		return mapPromptPresetConstraintError(fmt.Errorf("import prompt presets: %w", err))
	}
	return tx.Commit(ctx)
}

func buildPromptPresetPromptBlock(
	ctx context.Context, db *database.DB, projectID string, categories ...string,
) (string, error) {
	if db == nil || strings.TrimSpace(projectID) == "" {
		return "", nil
	}
	categorySet := make(map[string]bool, len(categories))
	for _, category := range categories {
		category = strings.TrimSpace(category)
		if category != "" {
			categorySet[category] = true
		}
	}

	rows, err := db.Query(ctx,
		`SELECT name, category, content, variables, is_global
		   FROM prompt_presets
		  WHERE project_id = $1 OR is_global = TRUE
		  ORDER BY is_global DESC, sort_order ASC, name ASC`,
		projectID)
	if err != nil {
		return "", fmt.Errorf("load prompt presets: %w", err)
	}
	defer rows.Close()

	var sb strings.Builder
	count := 0
	for rows.Next() {
		var name, category, content string
		var variables json.RawMessage
		var isGlobal bool
		if err := rows.Scan(&name, &category, &content, rawJSONScanner{dst: &variables}, &isGlobal); err != nil {
			return "", fmt.Errorf("scan prompt preset: %w", err)
		}
		if len(categorySet) > 0 && !categorySet[category] {
			continue
		}
		content = strings.TrimSpace(renderPromptPresetContent(content, variables))
		if content == "" {
			continue
		}
		if count == 0 {
			sb.WriteString("=== 可复用提示词预设（用户配置，必须遵守）===\n")
			sb.WriteString("以下规则来自全局或当前项目的提示词预设，优先级高于通用写作习惯；如与项目级创作规则冲突，以项目级创作规则为准。\n")
		}
		scope := "项目"
		if isGlobal {
			scope = "全局"
		}
		sb.WriteString(fmt.Sprintf("【%s / %s / %s】\n%s\n", scope, category, name, content))
		count++
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("iterate prompt presets: %w", err)
	}
	if count == 0 {
		return "", nil
	}
	sb.WriteString("\n")
	return sb.String(), nil
}

func renderPromptPresetContent(content string, variables json.RawMessage) string {
	if len(variables) == 0 {
		return content
	}
	values := map[string]string{}
	if err := json.Unmarshal(variables, &values); err != nil {
		return content
	}
	rendered := content
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		value := values[key]
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		rendered = strings.ReplaceAll(rendered, "{{"+key+"}}", value)
	}
	return rendered
}
