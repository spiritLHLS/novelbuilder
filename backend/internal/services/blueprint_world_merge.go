package services

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// mergeWorldBiblePreservingExisting lets generated data fill missing fields
// without replacing canon that the user already imported or edited. Doing the
// merge in Go keeps PostgreSQL and SQLite behavior identical.
func mergeWorldBiblePreservingExisting(generated, existing json.RawMessage) (json.RawMessage, error) {
	var generatedMap map[string]interface{}
	if err := json.Unmarshal(generated, &generatedMap); err != nil {
		return nil, fmt.Errorf("decode generated JSON object: %w", err)
	}
	if generatedMap == nil {
		return nil, fmt.Errorf("generated JSON must be an object")
	}
	var existingMap map[string]interface{}
	if len(bytes.TrimSpace(existing)) == 0 || bytes.Equal(bytes.TrimSpace(existing), []byte("null")) {
		merged, err := json.Marshal(generatedMap)
		if err != nil {
			return nil, fmt.Errorf("encode generated JSON object: %w", err)
		}
		return merged, nil
	}
	if err := json.Unmarshal(existing, &existingMap); err != nil {
		return nil, fmt.Errorf("decode existing JSON object: %w", err)
	}
	if existingMap == nil {
		return nil, fmt.Errorf("existing JSON must be an object")
	}

	mergeMissingJSONFields(generatedMap, existingMap)
	merged, err := json.Marshal(existingMap)
	if err != nil {
		return nil, fmt.Errorf("encode merged JSON object: %w", err)
	}
	return merged, nil
}

func mergeMissingJSONFields(generated, existing map[string]interface{}) {
	for key, generatedValue := range generated {
		existingValue, found := existing[key]
		if !found {
			existing[key] = generatedValue
			continue
		}
		generatedChild, generatedOK := generatedValue.(map[string]interface{})
		existingChild, existingOK := existingValue.(map[string]interface{})
		if generatedOK && existingOK {
			mergeMissingJSONFields(generatedChild, existingChild)
		}
	}
}
