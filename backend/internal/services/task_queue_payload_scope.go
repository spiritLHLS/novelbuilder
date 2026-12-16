package services

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
)

type taskPayloadResourceKind string

const (
	taskResourceBlueprint       taskPayloadResourceKind = "blueprint"
	taskResourceChapter         taskPayloadResourceKind = "chapter"
	taskResourceChapterImport   taskPayloadResourceKind = "chapter_import"
	taskResourceNarrativeReview taskPayloadResourceKind = "narrative_review"
	taskResourceReference       taskPayloadResourceKind = "reference"
	taskResourceReferenceJob    taskPayloadResourceKind = "reference_job"
	taskResourceTask            taskPayloadResourceKind = "task"
	taskResourceVolume          taskPayloadResourceKind = "volume"
	taskResourceWorkflowRun     taskPayloadResourceKind = "workflow_run"
)

type taskPayloadResourceRef struct {
	kind      taskPayloadResourceKind
	id        string
	projectID string
	path      string
}

type taskPayloadResourceTable struct {
	kind  taskPayloadResourceKind
	table string
}

var taskPayloadResourceTables = []taskPayloadResourceTable{
	{kind: taskResourceBlueprint, table: "book_blueprints"},
	{kind: taskResourceChapter, table: "chapters"},
	{kind: taskResourceChapterImport, table: "chapter_imports"},
	{kind: taskResourceNarrativeReview, table: "narrative_reviews"},
	{kind: taskResourceReference, table: "reference_materials"},
	{kind: taskResourceReferenceJob, table: "reference_analysis_jobs"},
	{kind: taskResourceTask, table: "task_queue"},
	{kind: taskResourceVolume, table: "volumes"},
	{kind: taskResourceWorkflowRun, table: "workflow_runs"},
}

// validateTaskPayloadProjectScopeBatchTx checks every resource identity in a
// bounded enqueue batch with at most one query per resource table. Missing
// resources are left to the task handler's existing existence/state checks;
// this boundary specifically prevents an existing resource from another
// project being persisted into the queue.
func validateTaskPayloadProjectScopeBatchTx(
	ctx context.Context,
	tx *database.Tx,
	reqs []models.CreateTaskRequest,
) error {
	if tx == nil {
		return fmt.Errorf("validate task payload project scope: database transaction is required")
	}
	grouped := make(map[taskPayloadResourceKind][]taskPayloadResourceRef)
	for index, req := range reqs {
		projectID := strings.TrimSpace(req.ProjectID)
		if err := validateEmbeddedTaskProjectIDs(req.Payload, projectID); err != nil {
			return invalidTaskRequest("task %d: %v", index+1, err)
		}
		refs, err := collectTaskPayloadResourceRefs(req.TaskType, projectID, req.Payload)
		if err != nil {
			return invalidTaskRequest("task %d: %v", index+1, err)
		}
		for _, ref := range refs {
			parsed, err := uuid.Parse(strings.TrimSpace(ref.id))
			if err != nil {
				// Legacy/test payloads may use external string identifiers. Their
				// handlers still perform the authoritative existence check.
				continue
			}
			ref.id = parsed.String()
			grouped[ref.kind] = append(grouped[ref.kind], ref)
		}
	}

	for _, resource := range taskPayloadResourceTables {
		refs := grouped[resource.kind]
		if len(refs) == 0 {
			continue
		}
		ids := uniqueTaskPayloadResourceIDs(refs)
		rows, err := tx.Query(ctx,
			`SELECT CAST(id AS TEXT),COALESCE(CAST(project_id AS TEXT),'')
			 FROM `+resource.table+` WHERE id=ANY($1::uuid[]) ORDER BY id`, ids,
		)
		if err != nil {
			return fmt.Errorf("validate %s task resources: %w", resource.kind, err)
		}
		owners := make(map[string]string, len(ids))
		for rows.Next() {
			var id, ownerProjectID string
			if err := rows.Scan(&id, &ownerProjectID); err != nil {
				rows.Close()
				return fmt.Errorf("scan %s task resource ownership: %w", resource.kind, err)
			}
			parsed, parseErr := uuid.Parse(id)
			if parseErr == nil {
				id = parsed.String()
			}
			owners[id] = strings.TrimSpace(ownerProjectID)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("iterate %s task resource ownership: %w", resource.kind, err)
		}
		rows.Close()
		for _, ref := range refs {
			ownerProjectID, exists := owners[ref.id]
			if exists && ownerProjectID != ref.projectID {
				return invalidTaskRequest("payload field %s does not belong to the task project", ref.path)
			}
		}
	}
	return nil
}

func uniqueTaskPayloadResourceIDs(refs []taskPayloadResourceRef) []string {
	seen := make(map[string]struct{}, len(refs))
	ids := make([]string, 0, len(refs))
	for _, ref := range refs {
		if _, exists := seen[ref.id]; exists {
			continue
		}
		seen[ref.id] = struct{}{}
		ids = append(ids, ref.id)
	}
	sort.Strings(ids)
	return ids
}

func validateEmbeddedTaskProjectIDs(payload json.RawMessage, expectedProjectID string) error {
	if len(payload) == 0 {
		return nil
	}
	var value interface{}
	if err := json.Unmarshal(payload, &value); err != nil {
		return fmt.Errorf("payload must be valid JSON")
	}
	return walkEmbeddedTaskProjectIDs(value, "payload", strings.TrimSpace(expectedProjectID))
}

func walkEmbeddedTaskProjectIDs(value interface{}, path, expectedProjectID string) error {
	switch typed := value.(type) {
	case map[string]interface{}:
		for key, child := range typed {
			childPath := path + "." + key
			if normalizeTaskPayloadFieldName(key) == "project_id" && child != nil {
				projectID, ok := child.(string)
				if !ok {
					return fmt.Errorf("%s must be a string", childPath)
				}
				projectID = strings.TrimSpace(projectID)
				if projectID != "" && projectID != expectedProjectID {
					return fmt.Errorf("%s does not match the task project", childPath)
				}
			}
			if err := walkEmbeddedTaskProjectIDs(child, childPath, expectedProjectID); err != nil {
				return err
			}
		}
	case []interface{}:
		for index, child := range typed {
			if err := walkEmbeddedTaskProjectIDs(child, fmt.Sprintf("%s[%d]", path, index), expectedProjectID); err != nil {
				return err
			}
		}
	}
	return nil
}

func normalizeTaskPayloadFieldName(value string) string {
	return strings.NewReplacer("-", "_", " ", "_", ".", "_").Replace(
		strings.ToLower(strings.TrimSpace(value)),
	)
}

func collectTaskPayloadResourceRefs(
	taskType, projectID string,
	payload json.RawMessage,
) ([]taskPayloadResourceRef, error) {
	if len(payload) == 0 {
		payload = json.RawMessage("{}")
	}
	refs := make([]taskPayloadResourceRef, 0, 8)
	add := func(kind taskPayloadResourceKind, id, path string) {
		if strings.TrimSpace(id) == "" {
			return
		}
		refs = append(refs, taskPayloadResourceRef{
			kind: kind, id: id, projectID: projectID, path: path,
		})
	}
	addNarrativeRequest := func(request models.RunNarrativeReviewRequest, path string) {
		add(taskResourceVolume, request.VolumeID, path+".volume_id")
	}
	addVolumeCleanup := func(cleanup *models.VolumeAICleanupTaskPayload, path string) {
		if cleanup == nil {
			return
		}
		add(taskResourceVolume, cleanup.VolumeID, path+".volume_id")
		add(taskResourceTask, cleanup.SupersedesCleanupTaskID, path+".supersedes_cleanup_task_id")
		for index, request := range cleanup.LongReviewRequests {
			addNarrativeRequest(request, fmt.Sprintf("%s.long_review_requests[%d]", path, index))
		}
		for index, reportID := range cleanup.LongReviewReportIDs {
			add(taskResourceNarrativeReview, reportID, fmt.Sprintf("%s.long_review_report_ids[%d]", path, index))
		}
		add(taskResourceNarrativeReview, cleanup.LongReviewReportID, path+".long_review_report_id")
	}

	switch strings.TrimSpace(taskType) {
	case "blueprint_generate":
		var value models.BlueprintGenerateTaskPayload
		if err := json.Unmarshal(payload, &value); err != nil {
			return nil, fmt.Errorf("decode blueprint_generate payload: %w", err)
		}
		add(taskResourceBlueprint, value.BlueprintID, "payload.blueprint_id")
		add(taskResourceWorkflowRun, value.RunID, "payload.run_id")
	case "chapter_regenerate":
		var value models.ChapterRegenerateTaskPayload
		if err := json.Unmarshal(payload, &value); err != nil {
			return nil, fmt.Errorf("decode chapter_regenerate payload: %w", err)
		}
		add(taskResourceChapter, value.ChapterID, "payload.chapter_id")
	case "chapter_quality_check":
		var value models.ChapterQualityCheckTaskPayload
		if err := json.Unmarshal(payload, &value); err != nil {
			return nil, fmt.Errorf("decode chapter_quality_check payload: %w", err)
		}
		add(taskResourceChapter, value.ChapterID, "payload.chapter_id")
	case "chapter_batch_generate":
		var value models.ChapterBatchGenerateTaskPayload
		if err := json.Unmarshal(payload, &value); err != nil {
			return nil, fmt.Errorf("decode chapter_batch_generate payload: %w", err)
		}
		addVolumeCleanup(value.VolumeCleanup, "payload.volume_cleanup")
	case "narrative_long_review":
		var value models.NarrativeReviewTaskPayload
		if err := json.Unmarshal(payload, &value); err != nil {
			return nil, fmt.Errorf("decode narrative_long_review payload: %w", err)
		}
		add(taskResourceChapter, value.ChapterID, "payload.chapter_id")
		addNarrativeRequest(value.Request, "payload.request")
	case "quality_full_recheck":
		var value models.QualityRecheckTaskPayload
		if err := json.Unmarshal(payload, &value); err != nil {
			return nil, fmt.Errorf("decode quality_full_recheck payload: %w", err)
		}
		for index, request := range value.LongReviewRequests {
			addNarrativeRequest(request, fmt.Sprintf("payload.long_review_requests[%d]", index))
		}
	case "volume_ai_cleanup":
		var value models.VolumeAICleanupTaskPayload
		if err := json.Unmarshal(payload, &value); err != nil {
			return nil, fmt.Errorf("decode volume_ai_cleanup payload: %w", err)
		}
		addVolumeCleanup(&value, "payload")
	case "chapter_import_process":
		var value struct {
			ImportID string `json:"import_id"`
		}
		if err := json.Unmarshal(payload, &value); err != nil {
			return nil, fmt.Errorf("decode chapter_import_process payload: %w", err)
		}
		add(taskResourceChapterImport, value.ImportID, "payload.import_id")
	case "reference_fetch_import", "reference_analyze", ReferenceContentMutationCleanupTaskType:
		var value struct {
			RefID string `json:"ref_id"`
		}
		if err := json.Unmarshal(payload, &value); err != nil {
			return nil, fmt.Errorf("decode %s payload: %w", taskType, err)
		}
		add(taskResourceReference, value.RefID, "payload.ref_id")
	case taskTypeRefAnalysis:
		var value struct {
			JobID string `json:"job_id"`
			RefID string `json:"ref_id"`
		}
		if err := json.Unmarshal(payload, &value); err != nil {
			return nil, fmt.Errorf("decode %s payload: %w", taskType, err)
		}
		add(taskResourceReferenceJob, value.JobID, "payload.job_id")
		add(taskResourceReference, value.RefID, "payload.ref_id")
	}
	return refs, nil
}
