package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
)

type referenceConstitutionSnapshot struct {
	ImmutableRules   json.RawMessage `json:"immutable_rules"`
	MutableRules     json.RawMessage `json:"mutable_rules"`
	ForbiddenAnchors json.RawMessage `json:"forbidden_anchors"`
}

func decodeReferenceWorldSources(raw json.RawMessage) (map[string]json.RawMessage, error) {
	sources := map[string]json.RawMessage{}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return sources, nil
	}
	if err := json.Unmarshal(raw, &sources); err != nil {
		return nil, fmt.Errorf("decode reference world sources: %w", err)
	}
	return sources, nil
}

func decodeReferenceConstitutionSources(raw json.RawMessage) (map[string]referenceConstitutionSnapshot, error) {
	sources := map[string]referenceConstitutionSnapshot{}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return sources, nil
	}
	if err := json.Unmarshal(raw, &sources); err != nil {
		return nil, fmt.Errorf("decode reference constitution sources: %w", err)
	}
	return sources, nil
}

func decodeJSONObject(raw json.RawMessage) (map[string]interface{}, error) {
	object := map[string]interface{}{}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return object, nil
	}
	if err := json.Unmarshal(raw, &object); err != nil {
		return nil, err
	}
	return object, nil
}

// removeMatchingJSONContribution removes fields only while their current value
// still equals reference-owned data. A user change therefore survives even if
// an older source snapshot remains attached to the row.
func removeMatchingJSONContribution(current, source map[string]interface{}) {
	for key, sourceValue := range source {
		currentValue, exists := current[key]
		if !exists {
			continue
		}
		currentChild, currentIsObject := currentValue.(map[string]interface{})
		sourceChild, sourceIsObject := sourceValue.(map[string]interface{})
		if currentIsObject && sourceIsObject {
			removeMatchingJSONContribution(currentChild, sourceChild)
			if len(currentChild) == 0 {
				delete(current, key)
			}
			continue
		}
		if reflect.DeepEqual(currentValue, sourceValue) {
			delete(current, key)
		}
	}
}

func sortedReferenceSourceIDs[T any](sources map[string]T) []string {
	ids := make([]string, 0, len(sources))
	for id := range sources {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func replaceReferenceWorldTx(
	ctx context.Context,
	tx *database.Tx,
	projectID, refID string,
	incoming json.RawMessage,
) error {
	var currentRaw, sourcesRaw json.RawMessage
	err := tx.QueryRow(ctx,
		`SELECT content,COALESCE(reference_sources,'{}')
		 FROM world_bibles WHERE project_id=$1 FOR UPDATE`, projectID,
	).Scan(rawJSONScanner{dst: &currentRaw}, rawJSONScanner{dst: &sourcesRaw})
	if errors.Is(err, database.ErrNoRows) {
		if len(strings.TrimSpace(string(incoming))) == 0 {
			return nil
		}
		sources, err := json.Marshal(map[string]json.RawMessage{refID: incoming})
		if err != nil {
			return fmt.Errorf("encode initial reference world source: %w", err)
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO world_bibles
			 (id,project_id,content,migration_source,reference_sources,version,created_at,updated_at)
			 VALUES ($1,$2,$3,$4,$5,1,NOW(),NOW())`,
			uuid.NewString(), projectID, incoming, refID, sources); err != nil {
			return fmt.Errorf("insert reference world: %w", err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("load reference world sources: %w", err)
	}

	current, err := decodeJSONObject(currentRaw)
	if err != nil {
		return fmt.Errorf("decode current world bible: %w", err)
	}
	sources, err := decodeReferenceWorldSources(sourcesRaw)
	if err != nil {
		return err
	}
	if len(strings.TrimSpace(string(incoming))) == 0 {
		if _, exists := sources[refID]; !exists {
			return nil
		}
	}
	for _, sourceRaw := range sources {
		source, decodeErr := decodeJSONObject(sourceRaw)
		if decodeErr != nil {
			return fmt.Errorf("decode existing reference world snapshot: %w", decodeErr)
		}
		removeMatchingJSONContribution(current, source)
	}
	if len(strings.TrimSpace(string(incoming))) == 0 {
		delete(sources, refID)
	} else {
		if _, err := decodeJSONObject(incoming); err != nil {
			return fmt.Errorf("decode incoming reference world: %w", err)
		}
		sources[refID] = incoming
	}
	for _, sourceID := range sortedReferenceSourceIDs(sources) {
		source, decodeErr := decodeJSONObject(sources[sourceID])
		if decodeErr != nil {
			return fmt.Errorf("decode reference world snapshot %s: %w", sourceID, decodeErr)
		}
		mergeMissingJSONFields(source, current)
	}
	if len(current) == 0 && len(sources) == 0 {
		if _, err := tx.Exec(ctx, `DELETE FROM world_bibles WHERE project_id=$1`, projectID); err != nil {
			return fmt.Errorf("delete empty reference world: %w", err)
		}
		return nil
	}
	contentJSON, err := json.Marshal(current)
	if err != nil {
		return fmt.Errorf("encode rebuilt reference world: %w", err)
	}
	sourcesJSON, err := json.Marshal(sources)
	if err != nil {
		return fmt.Errorf("encode rebuilt reference world sources: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`UPDATE world_bibles
		 SET content=$1,reference_sources=$2,migration_source=NULL,
		     version=version+1,updated_at=NOW()
		 WHERE project_id=$3`, contentJSON, sourcesJSON, projectID); err != nil {
		return fmt.Errorf("update rebuilt reference world: %w", err)
	}
	return nil
}

func constitutionRuleKeys(raw json.RawMessage) (map[string]struct{}, error) {
	keys := map[string]struct{}{}
	var items []json.RawMessage
	if len(strings.TrimSpace(string(raw))) == 0 {
		return keys, nil
	}
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, err
	}
	for _, item := range items {
		var rule string
		if len(item) > 0 && item[0] == '"' {
			if err := json.Unmarshal(item, &rule); err != nil {
				return nil, err
			}
		} else {
			var entry constitutionRuleEntry
			if err := json.Unmarshal(item, &entry); err != nil {
				return nil, err
			}
			rule = entry.Rule
		}
		if key := strings.ToLower(strings.TrimSpace(rule)); key != "" {
			keys[key] = struct{}{}
		}
	}
	return keys, nil
}

func removeConstitutionRules(raw json.RawMessage, removing map[string]struct{}) (json.RawMessage, error) {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, err
	}
	kept := make([]json.RawMessage, 0, len(items))
	for _, item := range items {
		keys, err := constitutionRuleKeys(json.RawMessage("[" + string(item) + "]"))
		if err != nil {
			return nil, err
		}
		remove := false
		for key := range keys {
			_, remove = removing[key]
		}
		if !remove {
			kept = append(kept, item)
		}
	}
	return json.Marshal(kept)
}

func stringListKeys(raw json.RawMessage) (map[string]struct{}, error) {
	items, err := rawJSONToStringSlice(raw)
	if err != nil {
		return nil, err
	}
	keys := make(map[string]struct{}, len(items))
	for _, item := range items {
		keys[strings.ToLower(strings.TrimSpace(item))] = struct{}{}
	}
	return keys, nil
}

func removeStringList(raw json.RawMessage, removing map[string]struct{}) (json.RawMessage, error) {
	items, err := rawJSONToStringSlice(raw)
	if err != nil {
		return nil, err
	}
	kept := make([]string, 0, len(items))
	for _, item := range items {
		if _, remove := removing[strings.ToLower(strings.TrimSpace(item))]; !remove {
			kept = append(kept, item)
		}
	}
	return json.Marshal(kept)
}

func replaceReferenceConstitutionTx(
	ctx context.Context,
	tx *database.Tx,
	projectID, refID string,
	incoming *referenceConstitutionSnapshot,
) error {
	var immutable, mutable, forbidden, sourcesRaw json.RawMessage
	err := tx.QueryRow(ctx,
		`SELECT immutable_rules,mutable_rules,forbidden_anchors,COALESCE(reference_sources,'{}')
		 FROM world_bible_constitutions WHERE project_id=$1 FOR UPDATE`, projectID,
	).Scan(
		rawJSONScanner{dst: &immutable}, rawJSONScanner{dst: &mutable},
		rawJSONScanner{dst: &forbidden}, rawJSONScanner{dst: &sourcesRaw},
	)
	if errors.Is(err, database.ErrNoRows) {
		if incoming == nil {
			return nil
		}
		sourcesJSON, marshalErr := json.Marshal(map[string]referenceConstitutionSnapshot{refID: *incoming})
		if marshalErr != nil {
			return fmt.Errorf("encode initial reference constitution source: %w", marshalErr)
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO world_bible_constitutions
			 (id,project_id,immutable_rules,mutable_rules,forbidden_anchors,reference_sources,version,created_at,updated_at)
			 VALUES ($1,$2,$3,$4,$5,$6,1,NOW(),NOW())`,
			uuid.NewString(), projectID, incoming.ImmutableRules, incoming.MutableRules,
			incoming.ForbiddenAnchors, sourcesJSON); err != nil {
			return fmt.Errorf("insert reference constitution: %w", err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("load reference constitution sources: %w", err)
	}
	sources, err := decodeReferenceConstitutionSources(sourcesRaw)
	if err != nil {
		return err
	}
	if incoming == nil {
		if _, exists := sources[refID]; !exists {
			return nil
		}
	}
	immutableKeys := map[string]struct{}{}
	mutableKeys := map[string]struct{}{}
	forbiddenKeys := map[string]struct{}{}
	for _, source := range sources {
		for key := range mustConstitutionKeys(source.ImmutableRules, &err) {
			immutableKeys[key] = struct{}{}
		}
		for key := range mustConstitutionKeys(source.MutableRules, &err) {
			mutableKeys[key] = struct{}{}
		}
		for key := range mustStringListKeys(source.ForbiddenAnchors, &err) {
			forbiddenKeys[key] = struct{}{}
		}
	}
	if err != nil {
		return fmt.Errorf("decode stored reference constitution snapshot: %w", err)
	}
	immutable, err = removeConstitutionRules(immutable, immutableKeys)
	if err != nil {
		return fmt.Errorf("remove old immutable reference rules: %w", err)
	}
	mutable, err = removeConstitutionRules(mutable, mutableKeys)
	if err != nil {
		return fmt.Errorf("remove old mutable reference rules: %w", err)
	}
	forbidden, err = removeStringList(forbidden, forbiddenKeys)
	if err != nil {
		return fmt.Errorf("remove old reference anchors: %w", err)
	}
	if incoming == nil {
		delete(sources, refID)
	} else {
		sources[refID] = *incoming
	}
	for _, sourceID := range sortedReferenceSourceIDs(sources) {
		source := sources[sourceID]
		immutable, err = mergeConstitutionRuleJSON(immutable, source.ImmutableRules)
		if err != nil {
			return err
		}
		mutable, err = mergeConstitutionRuleJSON(mutable, source.MutableRules)
		if err != nil {
			return err
		}
		forbidden, err = mergeStringListJSON(forbidden, source.ForbiddenAnchors)
		if err != nil {
			return err
		}
	}
	if len(sources) == 0 && string(immutable) == "[]" && string(mutable) == "[]" && string(forbidden) == "[]" {
		if _, err := tx.Exec(ctx, `DELETE FROM world_bible_constitutions WHERE project_id=$1`, projectID); err != nil {
			return fmt.Errorf("delete empty reference constitution: %w", err)
		}
		return nil
	}
	sourcesJSON, err := json.Marshal(sources)
	if err != nil {
		return fmt.Errorf("encode rebuilt reference constitution sources: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`UPDATE world_bible_constitutions
		 SET immutable_rules=$1,mutable_rules=$2,forbidden_anchors=$3,reference_sources=$4,
		     version=version+1,updated_at=NOW()
		 WHERE project_id=$5`, immutable, mutable, forbidden, sourcesJSON, projectID); err != nil {
		return fmt.Errorf("update rebuilt reference constitution: %w", err)
	}
	return nil
}

func mustConstitutionKeys(raw json.RawMessage, targetErr *error) map[string]struct{} {
	if *targetErr != nil {
		return nil
	}
	keys, err := constitutionRuleKeys(raw)
	if err != nil {
		*targetErr = err
	}
	return keys
}

func mustStringListKeys(raw json.RawMessage, targetErr *error) map[string]struct{} {
	if *targetErr != nil {
		return nil
	}
	keys, err := stringListKeys(raw)
	if err != nil {
		*targetErr = err
	}
	return keys
}

func cleanupReferenceDerivedWorldTx(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
	refIDs ...string,
) error {
	wanted := make(map[string]struct{}, len(refIDs))
	for _, refID := range refIDs {
		refID = strings.TrimSpace(refID)
		if refID == "" {
			continue
		}
		if _, duplicate := wanted[refID]; duplicate {
			continue
		}
		wanted[refID] = struct{}{}
	}
	if len(wanted) == 0 {
		return nil
	}
	if err := cleanupReferenceWorldSourcesTx(ctx, tx, projectID, wanted); err != nil {
		return err
	}
	if err := cleanupReferenceConstitutionSourcesTx(ctx, tx, projectID, wanted); err != nil {
		return err
	}
	if err := cleanupReferenceGlossarySourcesTx(ctx, tx, projectID, wanted); err != nil {
		return fmt.Errorf("delete reference-derived glossary: %w", err)
	}
	return nil
}

func cleanupReferenceWorldSourcesTx(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
	wanted map[string]struct{},
) error {
	var currentRaw, sourcesRaw json.RawMessage
	err := tx.QueryRow(ctx,
		`SELECT content,COALESCE(reference_sources,'{}')
		 FROM world_bibles WHERE project_id=$1 FOR UPDATE`, projectID,
	).Scan(rawJSONScanner{dst: &currentRaw}, rawJSONScanner{dst: &sourcesRaw})
	if errors.Is(err, database.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("load reference world sources for cleanup: %w", err)
	}
	current, err := decodeJSONObject(currentRaw)
	if err != nil {
		return fmt.Errorf("decode current world for cleanup: %w", err)
	}
	sources, err := decodeReferenceWorldSources(sourcesRaw)
	if err != nil {
		return err
	}
	matched := false
	for refID := range wanted {
		if _, exists := sources[refID]; exists {
			matched = true
			break
		}
	}
	if !matched {
		return nil
	}
	for _, sourceRaw := range sources {
		source, decodeErr := decodeJSONObject(sourceRaw)
		if decodeErr != nil {
			return fmt.Errorf("decode reference world snapshot for cleanup: %w", decodeErr)
		}
		removeMatchingJSONContribution(current, source)
	}
	for refID := range wanted {
		delete(sources, refID)
	}
	for _, sourceID := range sortedReferenceSourceIDs(sources) {
		source, decodeErr := decodeJSONObject(sources[sourceID])
		if decodeErr != nil {
			return fmt.Errorf("decode remaining reference world snapshot %s: %w", sourceID, decodeErr)
		}
		mergeMissingJSONFields(source, current)
	}
	if len(current) == 0 && len(sources) == 0 {
		if _, err := tx.Exec(ctx, `DELETE FROM world_bibles WHERE project_id=$1`, projectID); err != nil {
			return fmt.Errorf("delete empty reference world after cleanup: %w", err)
		}
		return nil
	}
	contentJSON, err := json.Marshal(current)
	if err != nil {
		return fmt.Errorf("encode world after reference cleanup: %w", err)
	}
	sourcesJSON, err := json.Marshal(sources)
	if err != nil {
		return fmt.Errorf("encode world sources after cleanup: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`UPDATE world_bibles
		 SET content=$1,reference_sources=$2,migration_source=NULL,version=version+1,updated_at=NOW()
		 WHERE project_id=$3`, contentJSON, sourcesJSON, projectID); err != nil {
		return fmt.Errorf("update world after reference cleanup: %w", err)
	}
	return nil
}

func cleanupReferenceConstitutionSourcesTx(
	ctx context.Context,
	tx *database.Tx,
	projectID string,
	wanted map[string]struct{},
) error {
	var immutable, mutable, forbidden, sourcesRaw json.RawMessage
	err := tx.QueryRow(ctx,
		`SELECT immutable_rules,mutable_rules,forbidden_anchors,COALESCE(reference_sources,'{}')
		 FROM world_bible_constitutions WHERE project_id=$1 FOR UPDATE`, projectID,
	).Scan(
		rawJSONScanner{dst: &immutable}, rawJSONScanner{dst: &mutable},
		rawJSONScanner{dst: &forbidden}, rawJSONScanner{dst: &sourcesRaw},
	)
	if errors.Is(err, database.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("load reference constitution sources for cleanup: %w", err)
	}
	sources, err := decodeReferenceConstitutionSources(sourcesRaw)
	if err != nil {
		return err
	}
	matched := false
	for refID := range wanted {
		if _, exists := sources[refID]; exists {
			matched = true
			break
		}
	}
	if !matched {
		return nil
	}
	immutableKeys := map[string]struct{}{}
	mutableKeys := map[string]struct{}{}
	forbiddenKeys := map[string]struct{}{}
	for _, source := range sources {
		for key := range mustConstitutionKeys(source.ImmutableRules, &err) {
			immutableKeys[key] = struct{}{}
		}
		for key := range mustConstitutionKeys(source.MutableRules, &err) {
			mutableKeys[key] = struct{}{}
		}
		for key := range mustStringListKeys(source.ForbiddenAnchors, &err) {
			forbiddenKeys[key] = struct{}{}
		}
	}
	if err != nil {
		return fmt.Errorf("decode constitution sources for cleanup: %w", err)
	}
	immutable, err = removeConstitutionRules(immutable, immutableKeys)
	if err != nil {
		return fmt.Errorf("remove immutable rules during cleanup: %w", err)
	}
	mutable, err = removeConstitutionRules(mutable, mutableKeys)
	if err != nil {
		return fmt.Errorf("remove mutable rules during cleanup: %w", err)
	}
	forbidden, err = removeStringList(forbidden, forbiddenKeys)
	if err != nil {
		return fmt.Errorf("remove forbidden anchors during cleanup: %w", err)
	}
	for refID := range wanted {
		delete(sources, refID)
	}
	for _, sourceID := range sortedReferenceSourceIDs(sources) {
		source := sources[sourceID]
		immutable, err = mergeConstitutionRuleJSON(immutable, source.ImmutableRules)
		if err != nil {
			return err
		}
		mutable, err = mergeConstitutionRuleJSON(mutable, source.MutableRules)
		if err != nil {
			return err
		}
		forbidden, err = mergeStringListJSON(forbidden, source.ForbiddenAnchors)
		if err != nil {
			return err
		}
	}
	if len(sources) == 0 && string(immutable) == "[]" && string(mutable) == "[]" && string(forbidden) == "[]" {
		if _, err := tx.Exec(ctx, `DELETE FROM world_bible_constitutions WHERE project_id=$1`, projectID); err != nil {
			return fmt.Errorf("delete empty constitution after reference cleanup: %w", err)
		}
		return nil
	}
	sourcesJSON, err := json.Marshal(sources)
	if err != nil {
		return fmt.Errorf("encode constitution sources after cleanup: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`UPDATE world_bible_constitutions
		 SET immutable_rules=$1,mutable_rules=$2,forbidden_anchors=$3,reference_sources=$4,
		     version=version+1,updated_at=NOW()
		 WHERE project_id=$5`, immutable, mutable, forbidden, sourcesJSON, projectID); err != nil {
		return fmt.Errorf("update constitution after reference cleanup: %w", err)
	}
	return nil
}
