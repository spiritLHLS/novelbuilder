package services

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
)

type preparedReferenceAnalysisImport struct {
	outlineNodes     []map[string]interface{}
	characters       []map[string]interface{}
	world            map[string]interface{}
	glossary         []map[string]interface{}
	foreshadowings   []map[string]interface{}
	firstAppearances map[string]int
}

func referenceImportNameKey(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

func prepareReferenceAnalysisImport(job *AnalysisJob) (*preparedReferenceAnalysisImport, error) {
	if job == nil {
		return nil, fmt.Errorf("analysis job is required")
	}
	prepared := &preparedReferenceAnalysisImport{firstAppearances: map[string]int{}}
	if len(job.ExtractedOutline) > 2 {
		if err := json.Unmarshal(job.ExtractedOutline, &prepared.outlineNodes); err != nil {
			return nil, fmt.Errorf("parse extracted outline: %w", err)
		}
	}
	if len(job.ExtractedCharacters) > 2 {
		if err := json.Unmarshal(job.ExtractedCharacters, &prepared.characters); err != nil {
			return nil, fmt.Errorf("parse extracted characters: %w", err)
		}
	}
	if len(job.ExtractedWorld) > 2 {
		if err := json.Unmarshal(job.ExtractedWorld, &prepared.world); err != nil {
			return nil, fmt.Errorf("parse extracted world: %w", err)
		}
	}
	if len(job.ExtractedGlossary) > 2 {
		if err := json.Unmarshal(job.ExtractedGlossary, &prepared.glossary); err != nil {
			return nil, fmt.Errorf("parse extracted glossary: %w", err)
		}
	}
	if len(job.ExtractedForeshadowings) > 2 {
		if err := json.Unmarshal(job.ExtractedForeshadowings, &prepared.foreshadowings); err != nil {
			return nil, fmt.Errorf("parse extracted foreshadowings: %w", err)
		}
	}

	chapterOrder := 0
	for _, node := range prepared.outlineNodes {
		level, _ := node["level"].(string)
		if level == "meso" {
			chapterOrder++
		}
		if chapterOrder == 0 {
			continue
		}
		for _, name := range referenceImportStringSlice(node["involved_characters"]) {
			key := referenceImportNameKey(name)
			if key != "" {
				if existing, ok := prepared.firstAppearances[key]; !ok || chapterOrder < existing {
					prepared.firstAppearances[key] = chapterOrder
				}
			}
		}
	}
	if len(prepared.firstAppearances) == 0 {
		for order, node := range prepared.outlineNodes {
			for _, name := range referenceImportStringSlice(node["involved_characters"]) {
				key := referenceImportNameKey(name)
				if key != "" {
					if existing, ok := prepared.firstAppearances[key]; !ok || order+1 < existing {
						prepared.firstAppearances[key] = order + 1
					}
				}
			}
		}
	}
	return prepared, nil
}

func referenceImportStringSlice(raw any) []string {
	items := make([]string, 0)
	switch value := raw.(type) {
	case []interface{}:
		for _, item := range value {
			text := strings.TrimSpace(fmt.Sprint(item))
			if text != "" {
				items = append(items, text)
			}
		}
	case []string:
		for _, item := range value {
			if text := strings.TrimSpace(item); text != "" {
				items = append(items, text)
			}
		}
	case string:
		normalized := strings.NewReplacer("；", ";", "，", ",", "、", ",").Replace(value)
		for _, part := range strings.FieldsFunc(normalized, func(r rune) bool {
			return r == ';' || r == ',' || r == '\n'
		}) {
			if text := strings.TrimSpace(part); text != "" {
				items = append(items, text)
			}
		}
	}
	return items
}

func parseReferenceImportConstitutions(raw any) (json.RawMessage, json.RawMessage, error) {
	immutable := make([]constitutionRuleEntry, 0)
	mutable := make([]constitutionRuleEntry, 0)
	seen := map[string]bool{}
	if rules, ok := raw.([]interface{}); ok {
		for _, item := range rules {
			ruleMap, ok := item.(map[string]interface{})
			if !ok {
				continue
			}
			rule, ok := ruleMap["rule"].(string)
			if !ok {
				continue
			}
			rule = strings.TrimSpace(rule)
			if rule == "" {
				continue
			}
			ruleType, _ := ruleMap["type"].(string)
			ruleType = strings.ToLower(strings.TrimSpace(ruleType))
			if ruleType != "mutable" {
				ruleType = "immutable"
			}
			key := ruleType + ":" + strings.ToLower(rule)
			if seen[key] {
				continue
			}
			seen[key] = true
			reason, _ := ruleMap["reason"].(string)
			entry := constitutionRuleEntry{Rule: rule, Reason: strings.TrimSpace(reason)}
			if ruleType == "mutable" {
				mutable = append(mutable, entry)
			} else {
				immutable = append(immutable, entry)
			}
		}
	}
	immutableJSON, err := json.Marshal(immutable)
	if err != nil {
		return nil, nil, fmt.Errorf("encode immutable constitution rules: %w", err)
	}
	mutableJSON, err := json.Marshal(mutable)
	if err != nil {
		return nil, nil, fmt.Errorf("encode mutable constitution rules: %w", err)
	}
	return immutableJSON, mutableJSON, nil
}

type referenceImportBatchSender interface {
	SendBatch(context.Context, *database.Batch) *database.BatchResults
}

func executeReferenceImportBatch(ctx context.Context, db referenceImportBatchSender, batch *database.Batch, label string) error {
	if batch == nil || batch.Len() == 0 {
		return nil
	}
	results := db.SendBatch(ctx, batch)
	for i := 0; i < batch.Len(); i++ {
		if _, err := results.Exec(); err != nil {
			_ = results.Close()
			return fmt.Errorf("%s item %d: %w", label, i+1, err)
		}
	}
	if err := results.Close(); err != nil {
		return fmt.Errorf("close %s batch: %w", label, err)
	}
	return nil
}

func (s *ReferenceDeepAnalysisService) mergeExtractedWorld(
	ctx context.Context,
	projectID, refID string,
	extracted json.RawMessage,
) error {
	return s.mergeExtractedWorldForImport(ctx, nil, projectID, refID, extracted)
}

func (s *ReferenceDeepAnalysisService) mergeExtractedWorldForImport(
	ctx context.Context,
	owner *referenceAnalysisImportOwner,
	projectID, refID string,
	extracted json.RawMessage,
) error {
	return s.withReferenceAnalysisImportMutation(ctx, projectID, owner, "merge reference world", func(tx *database.Tx) error {
		return replaceReferenceWorldTx(ctx, tx, projectID, refID, extracted)
	})
}

func (s *ReferenceDeepAnalysisService) replaceReferenceConstitution(
	ctx context.Context,
	projectID, refID string,
	snapshot *referenceConstitutionSnapshot,
) error {
	return s.replaceReferenceConstitutionForImport(ctx, nil, projectID, refID, snapshot)
}

func (s *ReferenceDeepAnalysisService) replaceReferenceConstitutionForImport(
	ctx context.Context,
	owner *referenceAnalysisImportOwner,
	projectID, refID string,
	snapshot *referenceConstitutionSnapshot,
) error {
	return s.withReferenceAnalysisImportMutation(ctx, projectID, owner, "replace reference constitution", func(tx *database.Tx) error {
		return replaceReferenceConstitutionTx(ctx, tx, projectID, refID, snapshot)
	})
}

func (s *ReferenceDeepAnalysisService) replaceReferenceGlossary(
	ctx context.Context,
	projectID, refID string,
	terms []map[string]interface{},
) error {
	return s.replaceReferenceGlossaryForImport(ctx, nil, projectID, refID, terms)
}

func (s *ReferenceDeepAnalysisService) replaceReferenceGlossaryForImport(
	ctx context.Context,
	owner *referenceAnalysisImportOwner,
	projectID, refID string,
	terms []map[string]interface{},
) error {
	incoming := map[string]referenceGlossarySnapshot{}
	for _, item := range terms {
		term := strings.TrimSpace(fmt.Sprint(item["term"]))
		if term == "" {
			continue
		}
		category := strings.TrimSpace(fmt.Sprint(item["category"]))
		if category == "" {
			category = "concept"
		}
		incoming[term] = referenceGlossarySnapshot{
			Definition: strings.TrimSpace(fmt.Sprint(item["definition"])),
			Category:   category,
		}
	}
	orderedTerms := make([]string, 0, len(incoming))
	for term := range incoming {
		orderedTerms = append(orderedTerms, term)
	}
	sort.Strings(orderedTerms)
	if err := s.cleanupReferenceGlossaryForImport(ctx, owner, projectID, refID); err != nil {
		return err
	}
	for start := 0; start < len(orderedTerms); start += referenceAnalysisImportWriteBatchSize {
		end := min(len(orderedTerms), start+referenceAnalysisImportWriteBatchSize)
		batchTerms := orderedTerms[start:end]
		if err := s.withReferenceAnalysisImportMutation(ctx, projectID, owner, "import reference glossary batch", func(tx *database.Tx) error {
			existing, err := loadReferenceGlossaryRowsForTermsTx(ctx, tx, projectID, batchTerms)
			if err != nil {
				return err
			}
			batch := &database.Batch{}
			for _, term := range batchTerms {
				snapshot := incoming[term]
				row, found := existing[term]
				if found && row.SourceRefID == nil {
					continue
				}
				sources := map[string]referenceGlossarySnapshot{}
				if found {
					for sourceID, source := range row.Sources {
						sources[sourceID] = source
					}
				}
				sources[refID] = snapshot
				sourcesJSON, err := json.Marshal(sources)
				if err != nil {
					return fmt.Errorf("encode sources for glossary term %q: %w", term, err)
				}
				if found {
					batch.Queue(
						`UPDATE glossary_terms
						 SET definition=$1,category=$2,source_ref_id=$3,reference_sources=$4,updated_at=NOW()
						 WHERE id=$5 AND project_id=$6 AND source_ref_id IS NOT NULL`,
						snapshot.Definition, snapshot.Category, refID, sourcesJSON, row.ID, projectID,
					)
				} else {
					batch.Queue(
						`INSERT INTO glossary_terms
						 (id,project_id,term,definition,category,source_ref_id,reference_sources,created_at,updated_at)
						 VALUES ($1,$2,$3,$4,$5,$6,$7,NOW(),NOW())`,
						uuid.NewString(), projectID, term, snapshot.Definition, snapshot.Category, refID, sourcesJSON,
					)
				}
			}
			return executeReferenceImportBatch(ctx, tx, batch, "import reference glossary")
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *ReferenceDeepAnalysisService) cleanupReferenceGlossaryForImport(
	ctx context.Context,
	owner *referenceAnalysisImportOwner,
	projectID, refID string,
) error {
	afterTerm, afterID := "", ""
	for {
		var page []referenceGlossaryRow
		if err := s.withReferenceAnalysisImportMutation(ctx, projectID, owner, "clear reference glossary batch", func(tx *database.Tx) error {
			var err error
			page, err = loadReferenceGlossaryPageTx(
				ctx, tx, projectID, afterTerm, afterID, referenceAnalysisImportWriteBatchSize,
			)
			if err != nil {
				return err
			}
			batch := &database.Batch{}
			for _, row := range page {
				if row.SourceRefID == nil {
					continue
				}
				if _, exists := row.Sources[refID]; !exists {
					continue
				}
				delete(row.Sources, refID)
				if len(row.Sources) == 0 {
					batch.Queue(`DELETE FROM glossary_terms WHERE id=$1 AND project_id=$2`, row.ID, projectID)
					continue
				}
				selectedID := *row.SourceRefID
				selected, exists := row.Sources[selectedID]
				if !exists {
					selectedID = sortedReferenceSourceIDs(row.Sources)[0]
					selected = row.Sources[selectedID]
				}
				sourcesJSON, err := json.Marshal(row.Sources)
				if err != nil {
					return fmt.Errorf("encode sources for glossary term %q: %w", row.Term, err)
				}
				batch.Queue(
					`UPDATE glossary_terms
					 SET definition=$1,category=$2,source_ref_id=$3,reference_sources=$4,updated_at=NOW()
					 WHERE id=$5 AND project_id=$6 AND source_ref_id IS NOT NULL`,
					selected.Definition, selected.Category, selectedID, sourcesJSON, row.ID, projectID,
				)
			}
			return executeReferenceImportBatch(ctx, tx, batch, "clear reference glossary")
		}); err != nil {
			return err
		}
		if len(page) == 0 {
			return nil
		}
		last := page[len(page)-1]
		afterTerm, afterID = last.Term, last.ID
	}
}

func loadReferenceGlossaryPageTx(
	ctx context.Context,
	tx *database.Tx,
	projectID, afterTerm, afterID string,
	limit int,
) ([]referenceGlossaryRow, error) {
	query, args, err := referenceGlossaryPageQuery(projectID, afterTerm, afterID, limit)
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("load reference glossary cleanup page: %w", err)
	}
	defer rows.Close()
	page := make([]referenceGlossaryRow, 0, limit)
	for rows.Next() {
		var row referenceGlossaryRow
		var raw json.RawMessage
		if err := rows.Scan(
			&row.ID, &row.Term, &row.Definition, &row.Category, &row.SourceRefID,
			rawJSONScanner{dst: &raw},
		); err != nil {
			return nil, fmt.Errorf("scan reference glossary cleanup page: %w", err)
		}
		var err error
		row.Sources, err = decodeReferenceGlossarySources(raw)
		if err != nil {
			return nil, fmt.Errorf("decode sources for glossary term %q: %w", row.Term, err)
		}
		page = append(page, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate reference glossary cleanup page: %w", err)
	}
	return page, nil
}

func referenceGlossaryPageQuery(
	projectID, afterTerm, afterID string,
	limit int,
) (string, []interface{}, error) {
	if limit <= 0 {
		return "", nil, fmt.Errorf("reference glossary cleanup page limit must be positive")
	}
	if afterID == "" {
		if afterTerm != "" {
			return "", nil, fmt.Errorf("reference glossary cleanup cursor is incomplete")
		}
		return `SELECT id,term,definition,category,source_ref_id,COALESCE(reference_sources,'{}')
		 FROM glossary_terms
		 WHERE project_id=$1
		 ORDER BY term,id LIMIT $2 FOR UPDATE`, []interface{}{projectID, limit}, nil
	}
	return `SELECT id,term,definition,category,source_ref_id,COALESCE(reference_sources,'{}')
		 FROM glossary_terms
		 WHERE project_id=$1
		   AND (term>$2 OR (term=$2 AND id>$3))
		 ORDER BY term,id LIMIT $4 FOR UPDATE`, []interface{}{projectID, afterTerm, afterID, limit}, nil
}

func loadReferenceGlossaryRowsForTermsTx(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
	terms []string,
) (map[string]referenceGlossaryRow, error) {
	if len(terms) == 0 {
		return map[string]referenceGlossaryRow{}, nil
	}
	args := make([]interface{}, 0, len(terms)+1)
	args = append(args, projectID)
	placeholders := make([]string, 0, len(terms))
	for _, term := range terms {
		args = append(args, term)
		placeholders = append(placeholders, fmt.Sprintf("$%d", len(args)))
	}
	rows, err := tx.Query(ctx,
		`SELECT id,term,definition,category,source_ref_id,COALESCE(reference_sources,'{}')
		 FROM glossary_terms WHERE project_id=$1 AND term IN (`+strings.Join(placeholders, ",")+`)
		 ORDER BY term,id FOR UPDATE`, args...,
	)
	if err != nil {
		return nil, fmt.Errorf("load matching reference glossary rows: %w", err)
	}
	defer rows.Close()
	result := make(map[string]referenceGlossaryRow, len(terms))
	for rows.Next() {
		var row referenceGlossaryRow
		var raw json.RawMessage
		if err := rows.Scan(
			&row.ID, &row.Term, &row.Definition, &row.Category, &row.SourceRefID,
			rawJSONScanner{dst: &raw},
		); err != nil {
			return nil, fmt.Errorf("scan matching reference glossary row: %w", err)
		}
		var err error
		row.Sources, err = decodeReferenceGlossarySources(raw)
		if err != nil {
			return nil, fmt.Errorf("decode sources for glossary term %q: %w", row.Term, err)
		}
		result[row.Term] = row
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate matching reference glossary rows: %w", err)
	}
	return result, nil
}

func (s *ReferenceDeepAnalysisService) cleanupReferenceDerivedWorld(
	ctx context.Context,
	projectID, refID string,
) error {
	return s.cleanupReferenceDerivedWorldForImport(ctx, nil, projectID, refID)
}

func (s *ReferenceDeepAnalysisService) cleanupReferenceDerivedWorldForImport(
	ctx context.Context,
	owner *referenceAnalysisImportOwner,
	projectID, refID string,
) error {
	if owner != nil {
		if err := s.withReferenceAnalysisImportMutation(ctx, projectID, owner, "clear reference world evidence", func(tx *database.Tx) error {
			if err := cleanupReferenceWorldSourcesTx(ctx, tx, projectID, map[string]struct{}{refID: {}}); err != nil {
				return err
			}
			return cleanupReferenceConstitutionSourcesTx(ctx, tx, projectID, map[string]struct{}{refID: {}})
		}); err != nil {
			return err
		}
		return s.cleanupReferenceGlossaryForImport(ctx, owner, projectID, refID)
	}
	return s.withReferenceAnalysisImportMutation(ctx, projectID, owner, "clear reference world evidence", func(tx *database.Tx) error {
		return cleanupReferenceDerivedWorldTx(ctx, tx, projectID, refID)
	})
}
