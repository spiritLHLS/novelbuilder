package services

import (
	"encoding/json"
	"fmt"
	"strings"
)

// validateTaskPayloadForPersistence rejects provider credentials before a task
// payload can be written to durable queue storage. Runtime model configuration
// is intentionally kept in memory and resolved again by the worker.
func validateTaskPayloadForPersistence(payload json.RawMessage) error {
	if len(payload) == 0 {
		return nil
	}
	var value interface{}
	if err := json.Unmarshal(payload, &value); err != nil {
		return fmt.Errorf("task payload must be valid JSON")
	}
	return validateTaskPayloadValue(value)
}

func validateTaskPayloadValue(value interface{}) error {
	switch typed := value.(type) {
	case map[string]interface{}:
		for key, nested := range typed {
			if isRestrictedTaskPayloadField(key) {
				return fmt.Errorf("task payload contains restricted credential field %q", key)
			}
			if err := validateTaskPayloadValue(nested); err != nil {
				return err
			}
		}
	case []interface{}:
		for _, nested := range typed {
			if err := validateTaskPayloadValue(nested); err != nil {
				return err
			}
		}
	}
	return nil
}

func isRestrictedTaskPayloadField(key string) bool {
	normalized := strings.ToLower(strings.TrimSpace(key))
	normalized = strings.NewReplacer("-", "_", " ", "_", ".", "_").Replace(normalized)
	compact := strings.ReplaceAll(normalized, "_", "")
	switch compact {
	case "apikey", "authorization", "xapikey", "accesstoken", "refreshtoken",
		"clientsecret", "privatekey", "password", "passwd", "secret", "secretkey",
		"bearer", "bearertoken", "token", "authtoken", "sessiontoken", "credential",
		"credentials", "cookie", "cookies", "llmconfig":
		return true
	}
	for _, suffix := range []string{
		"apikey", "accesstoken", "refreshtoken", "clientsecret", "privatekey",
		"password", "passwd", "credential", "credentials",
	} {
		if strings.HasSuffix(compact, suffix) {
			return true
		}
	}
	return false
}

// ValidateTaskPayloadEdit protects durable task identity and execution
// checkpoints. Callers may tune creative parameters, but they cannot retarget
// an existing queue row, replace its saved generation policy, or skip work by
// editing a cursor. UpdatePayload runs this again while the row is locked.
func ValidateTaskPayloadEdit(original, updated json.RawMessage) error {
	var originalValue interface{}
	var updatedValue interface{}
	if err := json.Unmarshal(original, &originalValue); err != nil {
		return fmt.Errorf("stored task payload is invalid: %w", err)
	}
	if err := json.Unmarshal(updated, &updatedValue); err != nil {
		return invalidTaskRequest("payload must be valid JSON: %v", err)
	}
	if _, ok := originalValue.(map[string]interface{}); !ok {
		return fmt.Errorf("stored task payload must be a JSON object")
	}
	if _, ok := updatedValue.(map[string]interface{}); !ok {
		return invalidTaskRequest("task payload must be a JSON object")
	}
	if err := validateTaskPayloadForPersistence(updated); err != nil {
		return invalidTaskRequest("%v", err)
	}

	originalIdentity := make(map[string]string)
	updatedIdentity := make(map[string]string)
	if err := collectTaskPayloadIdentity(originalValue, "payload", originalIdentity); err != nil {
		return err
	}
	if err := collectTaskPayloadIdentity(updatedValue, "payload", updatedIdentity); err != nil {
		return invalidTaskRequest("%v", err)
	}
	if len(originalIdentity) != len(updatedIdentity) {
		return invalidTaskRequest("task identity fields cannot be added or removed")
	}
	for path, value := range originalIdentity {
		if updatedIdentity[path] != value {
			return invalidTaskRequest("task identity field %s cannot be changed", path)
		}
	}
	return nil
}

func collectTaskPayloadIdentity(value interface{}, path string, out map[string]string) error {
	switch typed := value.(type) {
	case map[string]interface{}:
		for key, child := range typed {
			childPath := path + "." + key
			if isTaskPayloadIdentityField(key) {
				encoded, err := json.Marshal(child)
				if err != nil {
					return fmt.Errorf("encode task identity field %s: %w", childPath, err)
				}
				out[childPath] = string(encoded)
			}
			if err := collectTaskPayloadIdentity(child, childPath, out); err != nil {
				return err
			}
		}
	case []interface{}:
		for index, child := range typed {
			if err := collectTaskPayloadIdentity(child, fmt.Sprintf("%s[%d]", path, index), out); err != nil {
				return err
			}
		}
	}
	return nil
}

func isTaskPayloadIdentityField(key string) bool {
	normalized := strings.ToLower(strings.TrimSpace(key))
	normalized = strings.NewReplacer("-", "_", " ", "_", ".", "_").Replace(normalized)
	if normalized == "id" || normalized == "generation_settings" || normalized == "managed_files" ||
		normalized == "phase" || normalized == "cursor" || normalized == "checkpoint" ||
		normalized == "base_version" || normalized == "review_pending_version" ||
		normalized == "completed_book_repair" || normalized == "completed_book_repair_attempt" {
		return true
	}
	for _, suffix := range []string{
		"_id", "_ids", "_num", "_nums", "_number", "_numbers", "_index", "_indices",
		"_cursor", "_checkpoint",
	} {
		if strings.HasSuffix(normalized, suffix) {
			return true
		}
	}
	for _, prefix := range []string{"start_", "end_", "next_", "from_", "to_", "resolved_"} {
		if strings.HasPrefix(normalized, prefix) &&
			(strings.Contains(normalized, "chapter") || strings.Contains(normalized, "volume") ||
				strings.Contains(normalized, "review")) {
			return true
		}
	}
	return normalized == "chapter_start" || normalized == "chapter_end" ||
		normalized == "volume_start" || normalized == "volume_end"
}
