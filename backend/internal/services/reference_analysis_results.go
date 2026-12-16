package services

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
)

const (
	maxReferencePlotElements        = 256
	maxReferencePlotElementBytes    = 128 << 10
	maxReferencePlotElementsBytes   = 4 << 20
	maxReferenceAnalysisSamples     = 256
	maxReferenceAnalysisSampleRunes = 8_000
	maxReferenceAnalysisSampleBytes = 2 << 20
)

type ReferencePlotElement struct {
	Type    string          `json:"type"`
	Content json.RawMessage `json:"content"`
}

type ReferenceAnalysisPublication struct {
	StyleLayer      json.RawMessage
	NarrativeLayer  json.RawMessage
	AtmosphereLayer json.RawMessage
	PlotElements    []ReferencePlotElement
	StyleSamples    []string
	SensorySamples  []string
}

func normalizeReferencePlotElements(elements []ReferencePlotElement) ([]ReferencePlotElement, error) {
	if len(elements) > maxReferencePlotElements {
		return nil, fmt.Errorf("reference analysis returned more than %d plot elements", maxReferencePlotElements)
	}
	normalized := make([]ReferencePlotElement, len(elements))
	totalBytes := 0
	for index, element := range elements {
		element.Type = strings.TrimSpace(element.Type)
		if element.Type == "" || utf8.RuneCountInString(element.Type) > 30 {
			return nil, fmt.Errorf("plot element %d has an invalid type", index+1)
		}
		if len(element.Content) == 0 || len(element.Content) > maxReferencePlotElementBytes || !json.Valid(element.Content) {
			return nil, fmt.Errorf("plot element %d has invalid content", index+1)
		}
		totalBytes += len(element.Content)
		if totalBytes > maxReferencePlotElementsBytes {
			return nil, fmt.Errorf("reference plot elements exceed %d bytes", maxReferencePlotElementsBytes)
		}
		normalized[index] = element
	}
	return normalized, nil
}

func normalizeReferenceAnalysisSamples(styleSamples, sensorySamples []string) ([]string, []string, error) {
	if len(styleSamples) > maxReferenceAnalysisSamples || len(sensorySamples) > maxReferenceAnalysisSamples {
		return nil, nil, fmt.Errorf("reference analysis samples exceed %d entries per category", maxReferenceAnalysisSamples)
	}
	totalBytes := 0
	normalize := func(values []string) ([]string, error) {
		result := make([]string, 0, len(values))
		seen := make(map[string]struct{}, len(values))
		for _, value := range values {
			value = strings.TrimSpace(value)
			if value == "" {
				continue
			}
			if utf8.RuneCountInString(value) > maxReferenceAnalysisSampleRunes {
				return nil, fmt.Errorf("reference analysis sample exceeds %d characters", maxReferenceAnalysisSampleRunes)
			}
			totalBytes += len(value)
			if totalBytes > maxReferenceAnalysisSampleBytes {
				return nil, fmt.Errorf("reference analysis samples exceed %d bytes", maxReferenceAnalysisSampleBytes)
			}
			if _, duplicate := seen[value]; duplicate {
				continue
			}
			seen[value] = struct{}{}
			result = append(result, value)
		}
		return result, nil
	}
	style, err := normalize(styleSamples)
	if err != nil {
		return nil, nil, err
	}
	sensory, err := normalize(sensorySamples)
	if err != nil {
		return nil, nil, err
	}
	return style, sensory, nil
}

func validateReferenceAnalysisLayers(style, narrative, atmosphere json.RawMessage) error {
	for name, value := range map[string]json.RawMessage{
		"style_layer": style, "narrative_layer": narrative, "atmosphere_layer": atmosphere,
	} {
		if len(value) == 0 || !json.Valid(value) {
			return fmt.Errorf("%s must be valid JSON", name)
		}
	}
	return nil
}

func (s *ReferenceService) replacePlotElementsTx(
	ctx context.Context,
	tx *database.Tx,
	refID string,
	elements []ReferencePlotElement,
) error {
	table := "quarantine_zone.plot_elements"
	if s.db.DriverName() != "postgres" {
		table = "plot_elements"
	}
	if _, err := tx.Exec(ctx, `DELETE FROM `+table+` WHERE material_id=$1`, refID); err != nil {
		return fmt.Errorf("delete prior reference plot elements: %w", err)
	}
	rows := make([][]interface{}, 0, len(elements))
	for _, element := range elements {
		rows = append(rows, []interface{}{
			uuid.New().String(), refID, element.Type, string(element.Content),
		})
	}
	if err := executeBulkValues(ctx, tx,
		`INSERT INTO `+table+` (id,material_id,element_type,content)`,
		rows, "", "",
	); err != nil {
		return fmt.Errorf("insert reference plot elements: %w", err)
	}
	return nil
}

func (s *ReferenceService) ReplacePlotElements(
	ctx context.Context,
	refID string,
	projectID string,
	elements []ReferencePlotElement,
) error {
	if refID == "" || projectID == "" {
		return fmt.Errorf("reference and project are required")
	}
	var err error
	elements, err = normalizeReferencePlotElements(elements)
	if err != nil {
		return err
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin plot element replacement: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockReferenceAnalysisLease(ctx, tx, refID); err != nil {
		return err
	}
	lockedProjectID, err := lockReferenceProjectByReference(ctx, tx, refID)
	if err != nil {
		return err
	}
	if lockedProjectID != projectID {
		return fmt.Errorf("reference does not belong to project")
	}

	var currentStatus string
	if err := tx.QueryRow(ctx,
		`SELECT status FROM reference_materials
		 WHERE id=$1 AND project_id=$2`, refID, projectID,
	).Scan(&currentStatus); err != nil {
		return fmt.Errorf("lock reference for plot element replacement: %w", err)
	}
	if currentStatus != "analyzing" {
		return fmt.Errorf("reference analysis state changed during plot element replacement")
	}

	if err := s.replacePlotElementsTx(ctx, tx, refID, elements); err != nil {
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit plot element replacement: %w", err)
	}
	return nil
}

// PublishAnalysis atomically replaces every legacy analysis artifact and makes
// the reference visible. Remote analysis is completed before this short,
// bounded transaction begins, so readers can observe either the previous
// generation or the complete new generation, never a mixture.
func (s *ReferenceService) PublishAnalysis(
	ctx context.Context,
	refID, projectID string,
	publication ReferenceAnalysisPublication,
) error {
	if refID == "" || projectID == "" {
		return fmt.Errorf("reference and project are required")
	}
	if err := validateReferenceAnalysisLayers(
		publication.StyleLayer, publication.NarrativeLayer, publication.AtmosphereLayer,
	); err != nil {
		return err
	}
	elements, err := normalizeReferencePlotElements(publication.PlotElements)
	if err != nil {
		return err
	}
	styleSamples, sensorySamples, err := normalizeReferenceAnalysisSamples(
		publication.StyleSamples, publication.SensorySamples,
	)
	if err != nil {
		return err
	}
	sampleCache, err := json.Marshal(struct {
		Style   []string `json:"style"`
		Sensory []string `json:"sensory"`
	}{Style: styleSamples, Sensory: sensorySamples})
	if err != nil {
		return fmt.Errorf("encode reference sample cache: %w", err)
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin reference analysis publication: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockReferenceAnalysisLease(ctx, tx, refID); err != nil {
		return err
	}
	lockedProjectID, err := lockReferenceProjectByReference(ctx, tx, refID)
	if err != nil {
		return err
	}
	if lockedProjectID != projectID {
		return database.ErrNoRows
	}
	if err := validateReferenceAnalysisSourceTx(ctx, tx, projectID, refID); err != nil {
		return err
	}
	updated, err := tx.Exec(ctx,
		`UPDATE reference_materials
		 SET style_layer=$1,narrative_layer=$2,atmosphere_layer=$3,sample_texts=$4,content_revision=$7
		 WHERE id=$5 AND project_id=$6 AND status='analyzing'`,
		publication.StyleLayer, publication.NarrativeLayer,
		publication.AtmosphereLayer, sampleCache, refID, projectID, newReferenceContentRevision(),
	)
	if err != nil {
		return fmt.Errorf("publish reference analysis layers: %w", err)
	}
	if updated.RowsAffected() != 1 {
		return fmt.Errorf("reference analysis state changed during publication")
	}
	if err := s.replacePlotElementsTx(ctx, tx, refID, elements); err != nil {
		return err
	}
	completed, err := tx.Exec(ctx,
		`UPDATE reference_materials SET status='completed'
		 WHERE id=$1 AND project_id=$2 AND status='analyzing'`, refID, projectID,
	)
	if err != nil {
		return fmt.Errorf("complete reference analysis publication: %w", err)
	}
	if completed.RowsAffected() != 1 {
		return fmt.Errorf("reference analysis state changed during publication")
	}
	if _, err := queueProjectRAGRebuildAfterMutation(ctx, tx, projectID); err != nil {
		return fmt.Errorf("queue RAG rebuild after reference analysis: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit reference analysis publication: %w", err)
	}
	return nil
}
