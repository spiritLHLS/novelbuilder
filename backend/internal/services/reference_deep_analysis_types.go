package services

import (
	"encoding/json"
	"time"
)

const (
	// chunkSize is the maximum number of UTF-8 runes per analysis chunk.
	// The dynamic sizing path may use a larger value, but never beyond the
	// Sidecar request contract below.
	chunkSize                      = 80_000
	maxReferenceAnalysisChunkRunes = 100_000
	// taskTypeRefAnalysis is the task_queue.task_type value for deep analysis.
	taskTypeRefAnalysis             = "reference_analysis"
	analysisResetLease              = 5 * time.Minute
	analysisImportLease             = 2 * time.Hour
	analysisImportHeartbeatInterval = time.Minute
)

// AnalysisJob mirrors the reference_analysis_jobs DB row.
type AnalysisJob struct {
	ID                      string          `json:"id"`
	RefID                   string          `json:"ref_id"`
	ProjectID               string          `json:"project_id"`
	TaskID                  string          `json:"-"`
	Status                  string          `json:"status"` // pending|running|completed|failed|cancelled
	TotalChunks             int             `json:"total_chunks"`
	DoneChunks              int             `json:"done_chunks"`
	ErrorMessage            string          `json:"error_message,omitempty"`
	ExtractedCharacters     json.RawMessage `json:"extracted_characters,omitempty"`
	ExtractedWorld          json.RawMessage `json:"extracted_world,omitempty"`
	ExtractedOutline        json.RawMessage `json:"extracted_outline,omitempty"`
	ExtractedGlossary       json.RawMessage `json:"extracted_glossary,omitempty"`
	ExtractedForeshadowings json.RawMessage `json:"extracted_foreshadowings,omitempty"`
	ImportStatus            string          `json:"import_status"`
	ImportError             string          `json:"import_error,omitempty"`
	ImportedAt              *time.Time      `json:"imported_at,omitempty"`
	CreatedAt               time.Time       `json:"created_at"`
	UpdatedAt               time.Time       `json:"updated_at"`
}
