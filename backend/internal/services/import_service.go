package services

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
	"go.uber.org/zap"
)

var (
	ErrNoAllowedLLMProfile       = errors.New("no allowed AI model is configured for this project")
	ErrLLMProfileNotFound        = errors.New("LLM profile not found")
	ErrInvalidChapterImport      = errors.New("invalid chapter import")
	ErrChapterImportStateChanged = errors.New("chapter import state changed during processing")
)

// llmProfileConfigurationError marks durable profile problems that cannot be
// corrected by replaying the same queue task. The queue pauses these tasks so
// an operator can update the profile and resume from its existing checkpoint.
type llmProfileConfigurationError struct{ cause error }

func (e *llmProfileConfigurationError) Error() string {
	if e == nil || e.cause == nil {
		return ErrNoAllowedLLMProfile.Error()
	}
	return e.cause.Error()
}

func (e *llmProfileConfigurationError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func (*llmProfileConfigurationError) PauseTaskOnFailure() bool { return true }

func newLLMProfileConfigurationError(cause error) error {
	if cause == nil {
		cause = ErrNoAllowedLLMProfile
	}
	return &llmProfileConfigurationError{cause: cause}
}

const (
	maxChapterImportSourceBytes        int64 = 64 << 20
	maxAnalyzedImportChapters                = 10_000
	maxAnalyzedImportChapterBytes      int64 = 16 << 20
	maxAnalyzedImportTotalContentBytes int64 = 96 << 20
	maxAnalyzedImportTitleRunes              = 200
	maxReverseEngineeredBytes          int64 = 2 << 20
	maxReverseEngineeredCharacters           = 256
	maxReverseEngineeredForeshadowings       = 512
	maxReverseEngineeredGlossary             = 1_024
)

func ChapterTextImportMaxBytes() int64 {
	return maxChapterImportSourceBytes
}

// AgentRoutingService manages the agent_model_routes table.
// It allows different agents to use different LLM profiles.
type AgentRoutingService struct {
	db            *database.DB
	encryptionKey string
	logger        *zap.Logger
	dshBridge     *DSHBridgeService
}

func NewAgentRoutingService(db *database.DB, encryptionKey string, logger *zap.Logger) *AgentRoutingService {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &AgentRoutingService{db: db, encryptionKey: encryptionKey, logger: logger}
}

// List returns all agent routes for a given project (plus global routes if project routes are absent).
func (s *AgentRoutingService) List(ctx context.Context, projectID *string) ([]models.AgentModelRoute, error) {
	var rows []models.AgentModelRoute
	var query string
	var args []interface{}
	if projectID != nil && *projectID != "" {
		query = `SELECT r.id, r.agent_type, r.llm_profile_id, r.project_id,
		                p.name AS profile_name, p.provider AS profile_provider, p.model_name AS profile_model,
		                r.created_at, r.updated_at
		         FROM agent_model_routes r
		         LEFT JOIN llm_profiles p ON p.id = r.llm_profile_id
		         WHERE r.project_id = $1 OR r.project_id IS NULL
		         ORDER BY CASE WHEN r.project_id IS NOT NULL THEN 0 ELSE 1 END, r.agent_type`
		args = []interface{}{*projectID}
	} else {
		query = `SELECT r.id, r.agent_type, r.llm_profile_id, r.project_id,
		                p.name AS profile_name, p.provider AS profile_provider, p.model_name AS profile_model,
		                r.created_at, r.updated_at
		         FROM agent_model_routes r
		         LEFT JOIN llm_profiles p ON p.id = r.llm_profile_id
		         WHERE r.project_id IS NULL
		         ORDER BY r.agent_type`
	}
	dbRows, err := s.db.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer dbRows.Close()
	for dbRows.Next() {
		var r models.AgentModelRoute
		if err := dbRows.Scan(
			&r.ID, &r.AgentType, &r.LLMProfileID, &r.ProjectID,
			&r.ProfileName, &r.ProfileProvider, &r.ProfileModel,
			&r.CreatedAt, &r.UpdatedAt,
		); err != nil {
			return nil, err
		}
		rows = append(rows, r)
	}
	if err := dbRows.Err(); err != nil {
		return nil, fmt.Errorf("iterate agent routes: %w", err)
	}
	return rows, nil
}

// Upsert inserts or updates an agent route record.
func (s *AgentRoutingService) Upsert(ctx context.Context, req models.UpsertAgentRouteRequest) (*models.AgentModelRoute, error) {
	if req.LLMProfileID != nil {
		profileID := strings.TrimSpace(*req.LLMProfileID)
		if profileID == "" {
			req.LLMProfileID = nil
		} else {
			// Validate before mutating the route. NULL explicitly means "use the
			// default profile", while a non-NULL id must resolve to a real profile.
			var profileName, profileProvider, profileModel string
			err := s.db.QueryRow(ctx,
				`SELECT name, provider, model_name FROM llm_profiles WHERE id = $1`, profileID,
			).Scan(&profileName, &profileProvider, &profileModel)
			if errors.Is(err, database.ErrNoRows) {
				return nil, fmt.Errorf("%w: %s", ErrLLMProfileNotFound, profileID)
			}
			if err != nil {
				return nil, fmt.Errorf("validate agent route profile: %w", err)
			}
			req.LLMProfileID = &profileID
		}
	}
	now := time.Now()
	var r models.AgentModelRoute
	var err error
	if req.ProjectID != nil && *req.ProjectID != "" {
		// Project-level route: use partial index on (agent_type, project_id) WHERE project_id IS NOT NULL
		err = s.db.QueryRow(ctx,
			`INSERT INTO agent_model_routes (id, agent_type, llm_profile_id, project_id, created_at, updated_at)
			 VALUES ($1, $2, $3, $4, $5, $5)
			 ON CONFLICT (agent_type, project_id) WHERE project_id IS NOT NULL
			 DO UPDATE SET llm_profile_id = EXCLUDED.llm_profile_id, updated_at = EXCLUDED.updated_at
			 RETURNING id, agent_type, llm_profile_id, project_id, created_at, updated_at`,
			uuid.New().String(), req.AgentType, req.LLMProfileID, req.ProjectID, now,
		).Scan(&r.ID, &r.AgentType, &r.LLMProfileID, &r.ProjectID, &r.CreatedAt, &r.UpdatedAt)
	} else {
		// Global route: use partial index on (agent_type) WHERE project_id IS NULL
		err = s.db.QueryRow(ctx,
			`INSERT INTO agent_model_routes (id, agent_type, llm_profile_id, project_id, created_at, updated_at)
			 VALUES ($1, $2, $3, NULL, $4, $4)
			 ON CONFLICT (agent_type) WHERE project_id IS NULL
			 DO UPDATE SET llm_profile_id = EXCLUDED.llm_profile_id, updated_at = EXCLUDED.updated_at
			 RETURNING id, agent_type, llm_profile_id, project_id, created_at, updated_at`,
			uuid.New().String(), req.AgentType, req.LLMProfileID, now,
		).Scan(&r.ID, &r.AgentType, &r.LLMProfileID, &r.ProjectID, &r.CreatedAt, &r.UpdatedAt)
	}
	if err != nil {
		return nil, err
	}
	// Fetch profile metadata. The existence check above makes this a
	// presentation-only lookup and prevents failed requests from leaving a
	// dangling route.
	if r.LLMProfileID != nil {
		if err := s.db.QueryRow(ctx,
			`SELECT name, provider, model_name FROM llm_profiles WHERE id = $1`, r.LLMProfileID,
		).Scan(&r.ProfileName, &r.ProfileProvider, &r.ProfileModel); err != nil {
			return nil, fmt.Errorf("load agent route profile metadata: %w", err)
		}
	}
	return &r, nil
}

// Delete removes an agent route.
func (s *AgentRoutingService) Delete(ctx context.Context, agentType string, projectID *string) error {
	var q string
	var args []interface{}
	if projectID != nil && *projectID != "" {
		q = `DELETE FROM agent_model_routes WHERE agent_type = $1 AND project_id = $2`
		args = []interface{}{agentType, *projectID}
	} else {
		q = `DELETE FROM agent_model_routes WHERE agent_type = $1 AND project_id IS NULL`
		args = []interface{}{agentType}
	}
	_, err := s.db.Exec(ctx, q, args...)
	return err
}

// ImportService manages chapter_imports: parse source text, call sidecar, insert chapters.
type ImportService struct {
	db         *database.DB
	sidecarURL string
	httpClient *http.Client
	logger     *zap.Logger
}

func NewImportService(db *database.DB, sidecarURL string, logger *zap.Logger) *ImportService {
	return &ImportService{
		db:         db,
		sidecarURL: sidecarURL,
		httpClient: &http.Client{Timeout: 300 * time.Second},
		logger:     logger,
	}
}

func (s *ImportService) Create(ctx context.Context, projectID string, req models.CreateImportRequest) (*models.ChapterImport, error) {
	if strings.TrimSpace(req.SourceText) == "" {
		return nil, fmt.Errorf("%w: source_text is required", ErrInvalidChapterImport)
	}
	if int64(len(req.SourceText)) > maxChapterImportSourceBytes {
		return nil, fmt.Errorf("%w: source_text exceeds %d bytes", ErrInvalidChapterImport, maxChapterImportSourceBytes)
	}
	pattern := strings.TrimSpace(req.SplitPattern)
	if pattern == "" {
		pattern = `第.{1,4}[章节回]`
	}
	if utf8.RuneCountInString(pattern) > 500 {
		return nil, fmt.Errorf("%w: split_pattern exceeds 500 characters", ErrInvalidChapterImport)
	}
	if req.FanficMode != nil {
		mode := strings.ToLower(strings.TrimSpace(*req.FanficMode))
		if mode == "" {
			req.FanficMode = nil
		} else {
			switch mode {
			case "canon", "au", "ooc", "cp":
				req.FanficMode = &mode
			default:
				return nil, fmt.Errorf("%w: unsupported fanfic_mode %q", ErrInvalidChapterImport, mode)
			}
		}
	}
	var imp models.ChapterImport
	now := time.Now()
	err := s.db.QueryRow(ctx,
		`INSERT INTO chapter_imports (id, project_id, source_text, split_pattern, fanfic_mode, status, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, 'pending', $6, $6)
		 RETURNING id, project_id, task_id, source_text, split_pattern, fanfic_mode, status,
		           total_chapters, processed_chapters, error_message, reverse_engineered, created_at, updated_at`,
		uuid.New().String(), projectID, req.SourceText, pattern, req.FanficMode, now).
		Scan(&imp.ID, &imp.ProjectID, &imp.TaskID, &imp.SourceText, &imp.SplitPattern, &imp.FanficMode,
			&imp.Status, &imp.TotalChapters, &imp.ProcessedChapters, &imp.ErrorMessage,
			rawJSONScanner{dst: &imp.ReverseEngineered}, &imp.CreatedAt, &imp.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &imp, nil
}

func (s *ImportService) Get(ctx context.Context, importID string) (*models.ChapterImport, error) {
	var imp models.ChapterImport
	err := s.db.QueryRow(ctx,
		`SELECT id, project_id, task_id, source_text, split_pattern, fanfic_mode, status,
		        total_chapters, processed_chapters, error_message, reverse_engineered, created_at, updated_at
		 FROM chapter_imports WHERE id = $1`, importID).
		Scan(&imp.ID, &imp.ProjectID, &imp.TaskID, &imp.SourceText, &imp.SplitPattern, &imp.FanficMode,
			&imp.Status, &imp.TotalChapters, &imp.ProcessedChapters, &imp.ErrorMessage,
			rawJSONScanner{dst: &imp.ReverseEngineered}, &imp.CreatedAt, &imp.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &imp, nil
}

func (s *ImportService) GetForProject(ctx context.Context, projectID, importID string) (*models.ChapterImport, error) {
	var imp models.ChapterImport
	err := s.db.QueryRow(ctx,
		`SELECT id, project_id, task_id, source_text, split_pattern, fanfic_mode, status,
		        total_chapters, processed_chapters, error_message, reverse_engineered, created_at, updated_at
		 FROM chapter_imports WHERE id = $1 AND project_id = $2`, importID, projectID).
		Scan(&imp.ID, &imp.ProjectID, &imp.TaskID, &imp.SourceText, &imp.SplitPattern, &imp.FanficMode,
			&imp.Status, &imp.TotalChapters, &imp.ProcessedChapters, &imp.ErrorMessage,
			rawJSONScanner{dst: &imp.ReverseEngineered}, &imp.CreatedAt, &imp.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &imp, nil
}

func (s *ImportService) List(ctx context.Context, projectID string) ([]models.ChapterImport, error) {
	rows, err := s.db.Query(ctx,
		`SELECT id, project_id, task_id, split_pattern, fanfic_mode, status,
		        total_chapters, processed_chapters, error_message, created_at, updated_at
		 FROM chapter_imports WHERE project_id = $1 ORDER BY created_at DESC`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var imports []models.ChapterImport
	for rows.Next() {
		var imp models.ChapterImport
		if err := rows.Scan(
			&imp.ID, &imp.ProjectID, &imp.TaskID, &imp.SplitPattern, &imp.FanficMode, &imp.Status,
			&imp.TotalChapters, &imp.ProcessedChapters, &imp.ErrorMessage,
			&imp.CreatedAt, &imp.UpdatedAt,
		); err != nil {
			return nil, err
		}
		imports = append(imports, imp)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate chapter imports: %w", err)
	}
	return imports, nil
}

// QueueProcess changes the import artifact and creates its queue item in one
// transaction, so a server exit cannot leave a queued import without a task.
func (s *ImportService) QueueProcess(
	ctx context.Context,
	importID string,
	queue *TaskQueueService,
) (*models.TaskQueueItem, error) {
	if queue == nil || strings.TrimSpace(importID) == "" {
		return nil, fmt.Errorf("%w: import id and task queue are required", ErrInvalidChapterImport)
	}
	var projectID string
	if err := s.db.QueryRow(ctx,
		`SELECT project_id::text FROM chapter_imports WHERE id=$1`, importID,
	).Scan(&projectID); err != nil {
		return nil, err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin chapter import enqueue: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := queue.lockTaskProject(ctx, tx, projectID); err != nil {
		return nil, err
	}
	var lockedProjectID, status string
	if err := tx.QueryRow(ctx,
		`SELECT project_id::text, status FROM chapter_imports
		 WHERE id=$1 AND project_id=$2 FOR UPDATE`, importID, projectID,
	).Scan(&lockedProjectID, &status); err != nil {
		return nil, err
	}
	if status != "pending" && status != "failed" {
		return nil, fmt.Errorf("%w: import is already queued, processing, paused, or completed", ErrChapterImportStateChanged)
	}
	payload, err := json.Marshal(map[string]string{"import_id": importID})
	if err != nil {
		return nil, fmt.Errorf("encode chapter import task: %w", err)
	}
	req := models.CreateTaskRequest{
		ProjectID: projectID, TaskType: "chapter_import_process", Payload: payload, Priority: 5,
	}
	if err := queue.validateTaskRequest(req); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidTaskRequest, err)
	}
	task, err := queue.enqueueProjectTaskTx(ctx, tx, req)
	if err != nil {
		return nil, fmt.Errorf("enqueue chapter import task: %w", err)
	}
	updated, err := tx.Exec(ctx,
		`UPDATE chapter_imports
		 SET task_id=$2, status='queued', error_message='', updated_at=NOW()
		 WHERE id=$1 AND status IN ('pending','failed')`, importID, task.ID)
	if err != nil {
		return nil, fmt.Errorf("queue chapter import: %w", err)
	}
	if updated.RowsAffected() != 1 {
		return nil, ErrChapterImportStateChanged
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit chapter import enqueue: %w", err)
	}
	return task, nil
}

// Process calls the sidecar, then bulk-inserts the resulting chapters.
func (s *ImportService) Process(ctx context.Context, importID string, llmCfg map[string]interface{}) error {
	imp, err := s.Get(ctx, importID)
	if err != nil {
		return fmt.Errorf("get import: %w", err)
	}
	return s.process(ctx, imp, llmCfg)
}

// ProcessForProject prevents a queued task from processing an import owned by
// another project, even if its payload contains a valid import ID.
func (s *ImportService) ProcessForProject(
	ctx context.Context,
	projectID, importID string,
	llmCfg map[string]interface{},
) error {
	imp, err := s.GetForProject(ctx, projectID, importID)
	if err != nil {
		return fmt.Errorf("get import for project: %w", err)
	}
	return s.process(ctx, imp, llmCfg)
}

func (s *ImportService) process(ctx context.Context, imp *models.ChapterImport, llmCfg map[string]interface{}) error {
	importID := imp.ID

	// Atomically claim the import while holding the queue execution lease.
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin import claim: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockChapterImportLease(ctx, tx, importID); err != nil {
		return err
	}
	if err := lockProjectForReviewMutation(ctx, tx, imp.ProjectID); err != nil {
		return err
	}
	claimed, err := tx.Exec(ctx,
		`UPDATE chapter_imports
		 SET status = 'processing', error_message = '', updated_at = NOW()
		 WHERE id = $1 AND project_id = $2 AND status IN ('queued', 'failed', 'processing')`,
		importID, imp.ProjectID)
	if err != nil {
		return fmt.Errorf("claim import: %w", err)
	}
	if claimed.RowsAffected() == 0 {
		return fmt.Errorf("import cannot be processed from status %q", imp.Status)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit import claim: %w", err)
	}
	if finalized, err := s.tryFinalizeStagedImport(ctx, imp); err != nil {
		if errors.Is(err, ErrChapterImportStateChanged) || errors.Is(err, ErrChapterImportLeaseLost) {
			return err
		}
		cause := fmt.Errorf("resume staged chapter import: %w", err)
		return s.failImport(ctx, importID, imp.ProjectID, cause.Error(), cause)
	} else if finalized {
		return nil
	}

	sidecarBody := map[string]interface{}{
		"import_id":     imp.ID,
		"source_text":   imp.SourceText,
		"split_pattern": imp.SplitPattern,
		"project_id":    imp.ProjectID,
		"fanfic_mode":   imp.FanficMode,
		"llm_config":    llmCfg,
	}
	data, err := json.Marshal(sidecarBody)
	if err != nil {
		cause := fmt.Errorf("encode chapter import request: %w", err)
		return s.failImport(ctx, importID, imp.ProjectID, cause.Error(), cause)
	}

	raw, err := doRetriableJSONRequest(ctx, s.httpClient, s.logger, "POST /import-chapters/analyze", func(ctx context.Context) (*http.Request, error) {
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost,
			s.sidecarURL+"/import-chapters/analyze", bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		httpReq.Header.Set("Content-Type", "application/json")
		return httpReq, nil
	})
	if err != nil {
		cause := fmt.Errorf("sidecar: %w", err)
		return s.failImport(ctx, importID, imp.ProjectID, err.Error(), cause)
	}

	var result struct {
		Chapters          []map[string]interface{} `json:"chapters"`
		TotalChapters     int                      `json:"total_chapters"`
		ReverseEngineered json.RawMessage          `json:"reverse_engineered"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		cause := fmt.Errorf("parse sidecar result: %w", err)
		return s.failImport(ctx, importID, imp.ProjectID, "parse error: "+err.Error(), cause)
	}

	if len(result.Chapters) == 0 {
		err := fmt.Errorf("analysis returned no chapters")
		return s.failImport(ctx, importID, imp.ProjectID, err.Error(), err)
	}
	if result.TotalChapters != 0 && result.TotalChapters != len(result.Chapters) {
		err := fmt.Errorf("analysis chapter count mismatch: reported %d, received %d", result.TotalChapters, len(result.Chapters))
		return s.failImport(ctx, importID, imp.ProjectID, err.Error(), err)
	}
	if err := validateAnalyzedImportChapters(result.Chapters); err != nil {
		return s.failImport(ctx, importID, imp.ProjectID, err.Error(), err)
	}

	reJSON := result.ReverseEngineered
	if reJSON == nil {
		reJSON = json.RawMessage(`{}`)
	}

	if err := s.persistImportResult(ctx, imp, result.Chapters, reJSON); err != nil {
		if errors.Is(err, ErrChapterImportStateChanged) {
			return err
		}
		cause := fmt.Errorf("persist import result: %w", err)
		return s.failImport(ctx, importID, imp.ProjectID, cause.Error(), cause)
	}

	return nil
}

func validateAnalyzedImportChapters(chapters []map[string]interface{}) error {
	if len(chapters) == 0 || len(chapters) > maxAnalyzedImportChapters {
		return fmt.Errorf("%w: analyzed chapter count must be between 1 and %d", ErrInvalidChapterImport, maxAnalyzedImportChapters)
	}
	var totalBytes int64
	for i, chapter := range chapters {
		content, ok := chapter["content"].(string)
		if !ok || strings.TrimSpace(content) == "" {
			return fmt.Errorf("%w: analyzed chapter %d has empty content", ErrInvalidChapterImport, i+1)
		}
		contentBytes := int64(len(content))
		if contentBytes > maxAnalyzedImportChapterBytes {
			return fmt.Errorf("%w: analyzed chapter %d exceeds %d bytes", ErrInvalidChapterImport, i+1, maxAnalyzedImportChapterBytes)
		}
		totalBytes += contentBytes
		if totalBytes > maxAnalyzedImportTotalContentBytes {
			return fmt.Errorf("%w: analyzed chapter content exceeds %d bytes", ErrInvalidChapterImport, maxAnalyzedImportTotalContentBytes)
		}
		if title, ok := chapter["title"].(string); ok && utf8.RuneCountInString(strings.TrimSpace(title)) > maxAnalyzedImportTitleRunes {
			return fmt.Errorf("%w: analyzed chapter %d title exceeds %d characters", ErrInvalidChapterImport, i+1, maxAnalyzedImportTitleRunes)
		}
	}
	return nil
}

// writeReverseEngineeredImport validates the sidecar extraction and persists
// it with bounded bulk statements. The caller keeps this inside the chapter
// promotion transaction, while the structural limits prevent an untrusted
// sidecar response from turning finalization into an unbounded transaction.
func writeReverseEngineeredImport(
	ctx context.Context,
	executor bulkWriteExecutor,
	projectID string,
	reJSON json.RawMessage,
) error {
	if int64(len(reJSON)) > maxReverseEngineeredBytes {
		return fmt.Errorf("reverse_engineered exceeds %d bytes", maxReverseEngineeredBytes)
	}
	var re struct {
		Characters []struct {
			Name     string                 `json:"name"`
			RoleType string                 `json:"role_type"`
			Profile  map[string]interface{} `json:"profile"`
		} `json:"characters"`
		Foreshadowings []struct {
			Content     string `json:"content"`
			EmbedMethod string `json:"embed_method"`
			Priority    int    `json:"priority"`
		} `json:"foreshadowings"`
		Glossary []struct {
			Term       string `json:"term"`
			Definition string `json:"definition"`
			Category   string `json:"category"`
		} `json:"glossary"`
	}

	if err := json.Unmarshal(reJSON, &re); err != nil {
		return fmt.Errorf("parse reverse_engineered: %w", err)
	}
	if len(re.Characters) > maxReverseEngineeredCharacters {
		return fmt.Errorf("reverse_engineered characters exceed %d entries", maxReverseEngineeredCharacters)
	}
	if len(re.Foreshadowings) > maxReverseEngineeredForeshadowings {
		return fmt.Errorf("reverse_engineered foreshadowings exceed %d entries", maxReverseEngineeredForeshadowings)
	}
	if len(re.Glossary) > maxReverseEngineeredGlossary {
		return fmt.Errorf("reverse_engineered glossary exceeds %d entries", maxReverseEngineeredGlossary)
	}

	characterRows := make([][]interface{}, 0, len(re.Characters))
	seenCharacters := make(map[string]struct{}, len(re.Characters))
	for _, ch := range re.Characters {
		name := strings.TrimSpace(ch.Name)
		if name == "" {
			continue
		}
		if utf8.RuneCountInString(name) > 200 {
			return fmt.Errorf("reverse_engineered character name exceeds 200 characters")
		}
		if _, duplicate := seenCharacters[name]; duplicate {
			continue
		}
		seenCharacters[name] = struct{}{}
		roleType := strings.TrimSpace(ch.RoleType)
		if roleType == "" {
			roleType = "supporting"
		}
		if utf8.RuneCountInString(roleType) > 50 {
			return fmt.Errorf("reverse_engineered role type exceeds 50 characters")
		}
		profileJSON, err := json.Marshal(ch.Profile)
		if err != nil {
			return fmt.Errorf("marshal profile for %q: %w", name, err)
		}
		if string(profileJSON) == "null" {
			profileJSON = []byte(`{}`)
		}
		characterRows = append(characterRows, []interface{}{
			uuid.New().String(), projectID, name, roleType, profileJSON,
		})
	}
	if err := executeBulkValues(ctx, executor,
		`INSERT INTO characters
		 (id,project_id,name,role_type,profile,created_at,updated_at)`,
		characterRows, `,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP`,
		`ON CONFLICT (project_id,name) DO NOTHING`,
	); err != nil {
		return fmt.Errorf("insert reverse-engineered characters: %w", err)
	}

	foreshadowingRows := make([][]interface{}, 0, len(re.Foreshadowings))
	seenForeshadowings := make(map[string]struct{}, len(re.Foreshadowings))
	for _, fs := range re.Foreshadowings {
		content := strings.TrimSpace(fs.Content)
		if content == "" {
			continue
		}
		if utf8.RuneCountInString(content) > 2_000 {
			return fmt.Errorf("reverse_engineered foreshadowing exceeds 2000 characters")
		}
		if _, duplicate := seenForeshadowings[content]; duplicate {
			continue
		}
		seenForeshadowings[content] = struct{}{}
		method := strings.TrimSpace(fs.EmbedMethod)
		if method == "" {
			method = "implicit"
		}
		if utf8.RuneCountInString(method) > 50 {
			return fmt.Errorf("reverse_engineered embed method exceeds 50 characters")
		}
		priority := fs.Priority
		if priority == 0 {
			priority = 5
		}
		if priority < 1 || priority > 10 {
			return fmt.Errorf("reverse_engineered foreshadowing priority must be between 1 and 10")
		}
		foreshadowingRows = append(foreshadowingRows, []interface{}{
			uuid.New().String(), projectID, content, method, priority,
		})
	}
	if err := executeBulkValues(ctx, executor,
		`INSERT INTO foreshadowings
		 (id,project_id,content,embed_method,priority,status,origin,created_at,updated_at)`,
		foreshadowingRows,
		`,'planted','chapter_import',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP`,
		`ON CONFLICT (project_id,content) DO NOTHING`,
	); err != nil {
		return fmt.Errorf("insert reverse-engineered foreshadowings: %w", err)
	}

	glossaryRows := make([][]interface{}, 0, len(re.Glossary))
	seenGlossary := make(map[string]struct{}, len(re.Glossary))
	for _, g := range re.Glossary {
		term := strings.TrimSpace(g.Term)
		if term == "" {
			continue
		}
		if utf8.RuneCountInString(term) > 200 {
			return fmt.Errorf("reverse_engineered glossary term exceeds 200 characters")
		}
		if _, duplicate := seenGlossary[term]; duplicate {
			continue
		}
		seenGlossary[term] = struct{}{}
		cat := strings.TrimSpace(g.Category)
		if cat == "" {
			cat = "general"
		}
		if utf8.RuneCountInString(cat) > 100 {
			return fmt.Errorf("reverse_engineered glossary category exceeds 100 characters")
		}
		if utf8.RuneCountInString(g.Definition) > 8_000 {
			return fmt.Errorf("reverse_engineered glossary definition exceeds 8000 characters")
		}
		glossaryRows = append(glossaryRows, []interface{}{
			uuid.New().String(), projectID, term, g.Definition, cat,
		})
	}
	if err := executeBulkValues(ctx, executor,
		`INSERT INTO glossary_terms
		 (id,project_id,term,definition,category,created_at,updated_at)`,
		glossaryRows, `,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP`,
		`ON CONFLICT (project_id,term) DO NOTHING`,
	); err != nil {
		return fmt.Errorf("insert reverse-engineered glossary: %w", err)
	}

	return nil
}

func (s *ImportService) persistImportResult(ctx context.Context, imp *models.ChapterImport, chapters []map[string]interface{}, reJSON json.RawMessage) error {
	items, resultHash, err := buildChapterImportStageItems(chapters)
	if err != nil {
		return err
	}
	stageToken, start, err := s.prepareChapterImportStage(ctx, imp, len(items), resultHash, reJSON)
	if err != nil {
		return err
	}
	for start < len(items) {
		end := chapterImportStageChunkEnd(items, start)
		if err := s.writeChapterImportStageChunk(ctx, imp, stageToken, items[start:end], start, end); err != nil {
			return err
		}
		start = end
	}
	return s.finalizeChapterImportStage(ctx, imp.ID, imp.ProjectID)
}

func (s *ImportService) failImport(ctx context.Context, importID, projectID, errMsg string, cause error) error {
	if cause == nil {
		cause = errors.New(errMsg)
	}
	// Pause/cancel is acknowledged by the task control layer after the worker
	// exits. Keep the execution marker until that layer chooses paused or failed.
	if errors.Is(cause, context.Canceled) {
		return cause
	}
	errMsg = boundedImportFailureMessage(errMsg)
	writeCtx, cancel := backgroundWriteContextFrom(ctx)
	defer cancel()
	tx, err := s.db.Begin(writeCtx)
	if err != nil {
		return errors.Join(cause, fmt.Errorf("begin chapter import failure: %w", err))
	}
	defer tx.Rollback(writeCtx)
	if err := lockChapterImportLease(writeCtx, tx, importID); err != nil {
		return errors.Join(cause, err)
	}
	artifactStatus := "failed"
	if taskErrorPausesTask(cause) {
		// The queue will release the running task as paused without consuming an
		// attempt. Keep the visible import state aligned so the user can resume
		// the same durable task after correcting the model profile.
		artifactStatus = "paused"
	}
	updated, err := tx.Exec(writeCtx,
		`UPDATE chapter_imports SET status = $3, error_message = $4, updated_at = NOW()
		 WHERE id = $1 AND project_id = $2 AND status = 'processing'`,
		importID, projectID, artifactStatus, errMsg)
	if err != nil {
		return errors.Join(cause, fmt.Errorf("mark chapter import failed: %w", err))
	}
	if updated.RowsAffected() == 0 {
		// Pause, cancellation, or project control may win while the provider is
		// returning. Preserve that externally requested state.
		return cause
	}
	if err := tx.Commit(writeCtx); err != nil {
		return errors.Join(cause, fmt.Errorf("commit chapter import failure: %w", err))
	}
	return cause
}

func boundedImportFailureMessage(message string) string {
	message = redactSidecarErrorText(strings.TrimSpace(message))
	if message == "" {
		message = "chapter import task failed before processing"
	}
	if len([]rune(message)) > 4_000 {
		message = string([]rune(message)[:4_000])
	}
	return message
}

// MarkTaskFailure records a failure that occurs before ProcessForProject can
// claim the import. It uses the same typed failure policy as the queue so a
// profile correction pauses rather than consumes an import retry.
func (s *ImportService) MarkTaskFailure(ctx context.Context, projectID, importID string, cause error) error {
	message := ""
	if cause != nil {
		message = cause.Error()
	}
	message = boundedImportFailureMessage(message)
	artifactStatus := "failed"
	if taskErrorPausesTask(cause) {
		artifactStatus = "paused"
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin chapter import task failure: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockChapterImportLease(ctx, tx, importID); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx,
		`UPDATE chapter_imports SET status=$3, error_message=$4, updated_at=NOW()
		 WHERE id=$1 AND project_id=$2 AND status IN ('queued','processing')`,
		importID, projectID, artifactStatus, message)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrChapterImportStateChanged
	}
	return tx.Commit(ctx)
}

// MarkTaskFailed retains the string-only call site used by ordinary preflight
// failures. Typed callers should use MarkTaskFailure so resumable provider
// configuration errors preserve the paused artifact state.
func (s *ImportService) MarkTaskFailed(ctx context.Context, projectID, importID, message string) error {
	return s.MarkTaskFailure(ctx, projectID, importID, errors.New(message))
}
