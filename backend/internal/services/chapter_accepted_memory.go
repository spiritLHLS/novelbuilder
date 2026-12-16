package services

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/novelbuilder/backend/internal/models"
	"go.uber.org/zap"
)

const (
	acceptedMemoryRequestTimeout = 20 * time.Second
	acceptedMemoryQueueCapacity  = 4_096
	acceptedMemoryWorkerCount    = 4
)

var errAcceptedMemoryQueueFull = errors.New("accepted memory queue is full")

// acceptedMemoryDispatcher bounds post-commit optional-memory callbacks. Each
// project is serialized so refreshes and invalidations keep their causal order,
// while a small worker pool lets an unavailable sidecar for one project avoid
// blocking all other projects. The relational database stays authoritative, so
// a full pending queue can safely degrade to diagnostics instead of spawning
// unbounded HTTP retries after a large import or a long-generation run.
type acceptedMemoryDispatcher struct {
	capacity int
	workers  int
	once     sync.Once

	mu       sync.Mutex
	pending  int
	projects map[string]*acceptedMemoryProjectQueue
	ready    chan string
}

type acceptedMemoryProjectQueue struct {
	jobs      []func()
	running   bool
	scheduled bool
}

func newAcceptedMemoryDispatcher(capacity, workers int) *acceptedMemoryDispatcher {
	if capacity < 1 {
		capacity = 1
	}
	if workers < 1 {
		workers = 1
	}
	return &acceptedMemoryDispatcher{capacity: capacity, workers: workers}
}

func (d *acceptedMemoryDispatcher) start() {
	d.once.Do(func() {
		d.projects = make(map[string]*acceptedMemoryProjectQueue)
		// At most one ready project exists for each pending callback, so this
		// capacity is sufficient without making submitters wait for workers.
		d.ready = make(chan string, d.capacity)
		for range d.workers {
			go d.run()
		}
	})
}

func (d *acceptedMemoryDispatcher) run() {
	for projectID := range d.ready {
		work, ok := d.startProjectWork(projectID)
		if !ok {
			continue
		}
		func() {
			// Optional post-commit work must not strand a project's lane if an
			// unexpected callback panic escapes its own error handling.
			defer func() { _ = recover() }()
			work()
		}()
		d.finishProjectWork(projectID)
	}
}

func (d *acceptedMemoryDispatcher) startProjectWork(projectID string) (func(), bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	queue := d.projects[projectID]
	if queue == nil {
		return nil, false
	}
	queue.scheduled = false
	if queue.running || len(queue.jobs) == 0 {
		if !queue.running && len(queue.jobs) == 0 {
			delete(d.projects, projectID)
		}
		return nil, false
	}
	work := queue.jobs[0]
	queue.jobs = queue.jobs[1:]
	d.pending--
	queue.running = true
	return work, true
}

func (d *acceptedMemoryDispatcher) finishProjectWork(projectID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	queue := d.projects[projectID]
	if queue == nil {
		return
	}
	queue.running = false
	if len(queue.jobs) == 0 {
		delete(d.projects, projectID)
		return
	}
	if queue.scheduled {
		return
	}
	queue.scheduled = true
	// The selected project just freed one ready-slot. With the global pending
	// bound held under this mutex, this send cannot block.
	d.ready <- projectID
}

func (d *acceptedMemoryDispatcher) submit(job func()) bool {
	return d.submitProject("", job)
}

func (d *acceptedMemoryDispatcher) submitProject(projectID string, job func()) bool {
	if d == nil || job == nil {
		return false
	}
	d.start()
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		projectID = "__accepted_memory_default__"
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.pending >= d.capacity {
		return false
	}
	queue := d.projects[projectID]
	if queue == nil {
		queue = &acceptedMemoryProjectQueue{}
		d.projects[projectID] = queue
	}
	queue.jobs = append(queue.jobs, job)
	d.pending++
	if queue.running || queue.scheduled {
		return true
	}
	queue.scheduled = true
	d.ready <- projectID
	return true
}

var defaultAcceptedMemoryDispatcher = newAcceptedMemoryDispatcher(acceptedMemoryQueueCapacity, acceptedMemoryWorkerCount)

var acceptedMemoryLLMConfigKeys = []string{
	"profile_id",
	"api_key",
	"base_url",
	"model",
	"provider",
	"api_style",
	"graphiti_api_key",
	"graphiti_base_url",
	"graphiti_model",
	"graphiti_embedding_api_key",
	"graphiti_embedding_base_url",
	"graphiti_embedding_model",
	"graphiti_embedding_dimensions",
	"rpm_limit",
	"tpm_limit",
	"rate_limit_key",
}

var acceptedMemoryFailoverPolicyKeys = []string{
	"enabled",
	"retry_count",
	"base_delay_ms",
	"max_delay_ms",
	"auto_discover_models",
	"max_models_per_profile",
	"candidate_cooldown_seconds",
	"profile_cooldown_seconds",
	"ranking_metric",
	"profile_order",
	"creative_profile_order",
	"advanced_profile_order",
	"quality_escalation_after_failures",
	"advanced_quality_attempt_limit",
	"quality_cycle_timeout_seconds",
	"excluded_profile_ids",
	"creative_ranking_source_url",
	"creative_ranking_snapshot",
	"ranked_model_aliases",
}

type acceptedMemoryInvalidationItem struct {
	ChapterNum     int `json:"chapter_num"`
	ChapterVersion int `json:"chapter_version"`
}

// queueAcceptedChapterMemory runs after the chapter transaction has committed.
// PostgreSQL remains canonical: optional Redis/Graphiti refreshes are bounded,
// version-fenced, and never turn a successful approval into an API failure.
func (s *ChapterService) queueAcceptedChapterMemory(chapter *models.Chapter, canonicalVersion int) {
	if s == nil || chapter == nil || strings.TrimSpace(s.sidecarURL) == "" || canonicalVersion <= 0 {
		return
	}
	copyOfChapter := *chapter
	copyOfChapter.Status = "approved"
	copyOfChapter.PostProcessStatus = "completed"
	copyOfChapter.Version = canonicalVersion
	s.scheduleAcceptedMemoryWork("refresh", copyOfChapter.ProjectID, copyOfChapter.ChapterNum, func() {
		ctx, cancel := context.WithTimeout(context.Background(), acceptedMemoryRequestTimeout)
		defer cancel()
		llmConfig := s.resolveAcceptedMemoryLLMConfig(ctx, copyOfChapter.ProjectID)
		if err := s.refreshAcceptedChapterMemory(ctx, &copyOfChapter, llmConfig); err != nil {
			s.logAcceptedMemoryWarning("refresh", copyOfChapter.ProjectID, copyOfChapter.ChapterNum, err)
		}
	})
}

func (s *ChapterService) refreshAcceptedChapterMemory(
	ctx context.Context, chapter *models.Chapter, llmConfigs ...map[string]interface{},
) error {
	if chapter == nil || chapter.Version <= 0 || strings.TrimSpace(chapter.Content) == "" ||
		strings.TrimSpace(chapter.Summary) == "" {
		return fmt.Errorf("approved chapter content, summary, and version are required")
	}
	payload, err := json.Marshal(map[string]interface{}{
		"project_id":          chapter.ProjectID,
		"chapter_num":         chapter.ChapterNum,
		"chapter_version":     chapter.Version,
		"status":              "approved",
		"post_process_status": "completed",
		"final_text":          chapter.Content,
		"chapter_summary":     chapter.Summary,
	})
	if len(llmConfigs) > 0 && len(llmConfigs[0]) > 0 {
		payload, err = json.Marshal(map[string]interface{}{
			"project_id":          chapter.ProjectID,
			"chapter_num":         chapter.ChapterNum,
			"chapter_version":     chapter.Version,
			"status":              "approved",
			"post_process_status": "completed",
			"final_text":          chapter.Content,
			"chapter_summary":     chapter.Summary,
			"llm_config":          acceptedMemoryLLMConfig(llmConfigs[0]),
		})
	}
	if err != nil {
		return fmt.Errorf("encode accepted memory refresh: %w", err)
	}
	return s.postAcceptedMemoryJSON(ctx, "/agent/memory/refresh", payload)
}

func (s *ChapterService) queueInvalidatedChapterMemory(
	projectID string,
	items []acceptedMemoryInvalidationItem,
) {
	if s == nil || strings.TrimSpace(s.sidecarURL) == "" || strings.TrimSpace(projectID) == "" || len(items) == 0 {
		return
	}
	copyOfItems := append([]acceptedMemoryInvalidationItem(nil), items...)
	s.scheduleAcceptedMemoryWork("invalidate", projectID, 0, func() {
		ctx, cancel := context.WithTimeout(context.Background(), acceptedMemoryRequestTimeout)
		defer cancel()
		llmConfig := s.resolveAcceptedMemoryLLMConfig(ctx, projectID)
		payload, err := json.Marshal(map[string]interface{}{
			"project_id": projectID,
			"items":      copyOfItems,
		})
		if len(llmConfig) > 0 {
			payload, err = json.Marshal(map[string]interface{}{
				"project_id": projectID,
				"items":      copyOfItems,
				"llm_config": acceptedMemoryLLMConfig(llmConfig),
			})
		}
		if err == nil {
			err = s.postAcceptedMemoryJSON(ctx, "/agent/memory/invalidate", payload)
		}
		if err != nil {
			s.logAcceptedMemoryWarning("invalidate", projectID, 0, err)
		}
	})
}

func (s *ChapterService) scheduleAcceptedMemoryWork(
	operation, projectID string,
	chapterNum int,
	work func(),
) {
	if defaultAcceptedMemoryDispatcher.submitProject(projectID, work) {
		return
	}
	s.logAcceptedMemoryWarning(operation, projectID, chapterNum, errAcceptedMemoryQueueFull)
}

func (s *ChapterService) resolveAcceptedMemoryLLMConfig(ctx context.Context, projectID string) map[string]interface{} {
	if s == nil || s.ai == nil || strings.TrimSpace(projectID) == "" {
		return nil
	}
	config, err := s.ai.ResolveAgentConfig(ctx, "writer", projectID)
	if err != nil {
		s.logAcceptedMemoryWarning("resolve_writer_profile", projectID, 0, err)
		return nil
	}
	return acceptedMemoryLLMConfig(config)
}

// acceptedMemoryLLMConfig strips a DB-resolved writer profile to Graphiti's
// constructor inputs. Its result is sent only in an internal HTTP callback and
// is deliberately never attached to a chapter, queue record, metadata, log, or
// API response.
func acceptedMemoryLLMConfig(config map[string]interface{}) map[string]interface{} {
	return acceptedMemoryLLMConfigEnvelope(config, true)
}

func acceptedMemoryLLMConfigEnvelope(
	config map[string]interface{}, includeFailoverEnvelope bool,
) map[string]interface{} {
	if len(config) == 0 {
		return nil
	}
	filtered := make(map[string]interface{}, len(acceptedMemoryLLMConfigKeys)+4)
	for _, key := range acceptedMemoryLLMConfigKeys {
		value, exists := config[key]
		if !exists || strings.TrimSpace(fmt.Sprint(value)) == "" {
			continue
		}
		filtered[key] = value
	}
	if value, ok := config["auto_discover_models"].(bool); ok {
		filtered["auto_discover_models"] = value
	}
	if values := acceptedMemoryStringList(config["fallback_models"], 20); len(values) > 0 {
		filtered["fallback_models"] = values
	}
	if !includeFailoverEnvelope {
		return filtered
	}
	if policy, ok := config["failover_policy"].(map[string]interface{}); ok {
		filteredPolicy := make(map[string]interface{}, len(acceptedMemoryFailoverPolicyKeys))
		for _, key := range acceptedMemoryFailoverPolicyKeys {
			if value, exists := policy[key]; exists {
				filteredPolicy[key] = value
			}
		}
		if len(filteredPolicy) > 0 {
			filtered["failover_policy"] = filteredPolicy
		}
	}
	fallbacks := acceptedMemoryConfigList(config["fallback_configs"], 32)
	if len(fallbacks) > 0 {
		filteredFallbacks := make([]map[string]interface{}, 0, len(fallbacks))
		for _, fallback := range fallbacks {
			candidate := acceptedMemoryLLMConfigEnvelope(fallback, false)
			if len(candidate) > 0 {
				filteredFallbacks = append(filteredFallbacks, candidate)
			}
		}
		if len(filteredFallbacks) > 0 {
			filtered["fallback_configs"] = filteredFallbacks
		}
	}
	return filtered
}

func acceptedMemoryStringList(value interface{}, limit int) []string {
	var source []string
	switch typed := value.(type) {
	case []string:
		source = typed
	case []interface{}:
		for _, item := range typed {
			if text, ok := item.(string); ok {
				source = append(source, text)
			}
		}
	}
	if limit > 0 && len(source) > limit {
		source = source[:limit]
	}
	result := make([]string, 0, len(source))
	for _, item := range source {
		if item = strings.TrimSpace(item); item != "" {
			result = append(result, item)
		}
	}
	return result
}

func acceptedMemoryConfigList(value interface{}, limit int) []map[string]interface{} {
	var result []map[string]interface{}
	switch typed := value.(type) {
	case []map[string]interface{}:
		result = append(result, typed...)
	case []interface{}:
		for _, item := range typed {
			if config, ok := item.(map[string]interface{}); ok {
				result = append(result, config)
			}
		}
	}
	if limit > 0 && len(result) > limit {
		result = result[:limit]
	}
	return result
}

func (s *ChapterService) postAcceptedMemoryJSON(ctx context.Context, path string, payload []byte) error {
	if s == nil || strings.TrimSpace(s.sidecarURL) == "" {
		return nil
	}
	client := s.httpClient
	if client == nil {
		client = &http.Client{Timeout: acceptedMemoryRequestTimeout}
	}
	logger := s.logger
	if logger == nil {
		logger = zap.NewNop()
	}
	_, err := doRetriableJSONRequest(ctx, client, logger, "POST "+path, func(requestCtx context.Context) (*http.Request, error) {
		req, err := http.NewRequestWithContext(
			requestCtx,
			http.MethodPost,
			strings.TrimRight(s.sidecarURL, "/")+path,
			bytes.NewReader(payload),
		)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		return req, nil
	})
	if err != nil {
		return fmt.Errorf("sidecar accepted memory %s: %w", path, err)
	}
	return nil
}

func (s *ChapterService) logAcceptedMemoryWarning(operation, projectID string, chapterNum int, err error) {
	if s == nil || s.logger == nil {
		return
	}
	fields := []zap.Field{zap.String("operation", operation), zap.String("project_id", projectID), zap.Error(err)}
	if chapterNum > 0 {
		fields = append(fields, zap.Int("chapter_num", chapterNum))
	}
	s.logger.Warn("optional accepted memory update failed", fields...)
}

func acceptedMemoryInvalidationItems(
	sourceIDs []string,
	sourceRevisions map[string]string,
	chapterNums []int,
) []acceptedMemoryInvalidationItem {
	items := make([]acceptedMemoryInvalidationItem, 0, len(chapterNums))
	for index, chapterNum := range chapterNums {
		if chapterNum <= 0 || index >= len(sourceIDs) {
			continue
		}
		var version int
		if _, err := fmt.Sscanf(strings.TrimPrefix(sourceRevisions[sourceIDs[index]], "v:"), "%d", &version); err != nil || version <= 0 {
			continue
		}
		items = append(items, acceptedMemoryInvalidationItem{
			ChapterNum: chapterNum, ChapterVersion: version,
		})
	}
	return items
}
