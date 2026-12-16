package services

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

type modelPolicyDocument struct {
	Scope                string
	AllowedProfileIDs    []string
	ProfileIDs           []string
	AllowDefault         *bool
	HasScope             bool
	HasAllowedProfileIDs bool
	HasProfileIDs        bool
	HasAllowDefault      bool
}

var ErrInvalidModelPolicy = errors.New("invalid model policy")

func invalidModelPolicy(format string, args ...interface{}) error {
	return fmt.Errorf("%w: %s", ErrInvalidModelPolicy, fmt.Sprintf(format, args...))
}

func decodeModelPolicyObject(raw string) (map[string]json.RawMessage, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return map[string]json.RawMessage{}, nil
	}

	decoder := json.NewDecoder(strings.NewReader(trimmed))
	first, err := decoder.Token()
	if err != nil {
		return nil, invalidModelPolicy("invalid JSON: %v", err)
	}
	opening, ok := first.(json.Delim)
	if !ok || opening != '{' {
		return nil, invalidModelPolicy("policy must be a JSON object")
	}

	document := make(map[string]json.RawMessage)
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return nil, invalidModelPolicy("invalid object key: %v", err)
		}
		key, ok := keyToken.(string)
		if !ok {
			return nil, invalidModelPolicy("object keys must be strings")
		}
		if _, duplicate := document[key]; duplicate {
			return nil, invalidModelPolicy("duplicate field %q", key)
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, invalidModelPolicy("invalid field %q: %v", key, err)
		}
		document[key] = append(json.RawMessage(nil), value...)
	}
	closing, err := decoder.Token()
	if err != nil {
		return nil, invalidModelPolicy("invalid JSON object: %v", err)
	}
	if delim, ok := closing.(json.Delim); !ok || delim != '}' {
		return nil, invalidModelPolicy("policy must end with a JSON object")
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, invalidModelPolicy("policy must contain exactly one JSON object")
		}
		return nil, invalidModelPolicy("invalid trailing JSON: %v", err)
	}
	return document, nil
}

func decodeRequiredPolicyField(raw json.RawMessage, field string, target interface{}) error {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return invalidModelPolicy("field %q cannot be null", field)
	}
	if err := json.Unmarshal(raw, target); err != nil {
		return invalidModelPolicy("field %q has the wrong type", field)
	}
	return nil
}

func normalizePolicyProfileIDs(ids []string, field string) ([]string, error) {
	normalized := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			return nil, invalidModelPolicy("field %q contains an empty profile id", field)
		}
		if _, duplicate := seen[id]; duplicate {
			continue
		}
		seen[id] = struct{}{}
		normalized = append(normalized, id)
	}
	return normalized, nil
}

func parseModelPolicy(raw string) (modelPolicyDocument, error) {
	document, err := decodeModelPolicyObject(raw)
	if err != nil {
		return modelPolicyDocument{}, err
	}

	var policy modelPolicyDocument
	for field, value := range document {
		switch field {
		case "scope":
			policy.HasScope = true
			if err := decodeRequiredPolicyField(value, field, &policy.Scope); err != nil {
				return modelPolicyDocument{}, err
			}
			policy.Scope = strings.ToLower(strings.TrimSpace(policy.Scope))
			if policy.Scope != "all" && policy.Scope != "none" {
				return modelPolicyDocument{}, invalidModelPolicy("field %q must be \"all\" or \"none\"", field)
			}
		case "allowed_profile_ids":
			policy.HasAllowedProfileIDs = true
			if err := decodeRequiredPolicyField(value, field, &policy.AllowedProfileIDs); err != nil {
				return modelPolicyDocument{}, err
			}
			policy.AllowedProfileIDs, err = normalizePolicyProfileIDs(policy.AllowedProfileIDs, field)
			if err != nil {
				return modelPolicyDocument{}, err
			}
		case "profile_ids":
			policy.HasProfileIDs = true
			if err := decodeRequiredPolicyField(value, field, &policy.ProfileIDs); err != nil {
				return modelPolicyDocument{}, err
			}
			policy.ProfileIDs, err = normalizePolicyProfileIDs(policy.ProfileIDs, field)
			if err != nil {
				return modelPolicyDocument{}, err
			}
		case "allow_default":
			policy.HasAllowDefault = true
			var allowDefault bool
			if err := decodeRequiredPolicyField(value, field, &allowDefault); err != nil {
				return modelPolicyDocument{}, err
			}
			policy.AllowDefault = &allowDefault
		default:
			return modelPolicyDocument{}, invalidModelPolicy("unknown field %q", field)
		}
	}
	return policy, nil
}

func normalizeModelPolicy(raw string) (string, error) {
	policy, err := parseModelPolicy(raw)
	if err != nil {
		return "", err
	}
	document := make(map[string]interface{}, 4)
	if policy.HasScope {
		document["scope"] = policy.Scope
	}
	if policy.HasAllowedProfileIDs {
		document["allowed_profile_ids"] = policy.AllowedProfileIDs
	}
	if policy.HasProfileIDs {
		document["profile_ids"] = policy.ProfileIDs
	}
	if policy.HasAllowDefault {
		document["allow_default"] = *policy.AllowDefault
	}
	encoded, err := json.Marshal(document)
	if err != nil {
		return "", invalidModelPolicy("encode normalized policy: %v", err)
	}
	return string(encoded), nil
}

// ModelPolicyAllowsProfile evaluates a user's model policy against an LLM
// profile id. A nil or empty profile id means the global default profile.
func ModelPolicyAllowsProfile(raw string, profileID *string) bool {
	policy, err := parseModelPolicy(raw)
	if err != nil {
		return false
	}
	if policy.Scope == "all" {
		return true
	}
	if policy.Scope == "none" {
		return false
	}

	if profileID == nil || strings.TrimSpace(*profileID) == "" {
		return policy.AllowDefault == nil || *policy.AllowDefault
	}
	if !policy.HasAllowedProfileIDs && !policy.HasProfileIDs {
		return true
	}

	allowed := append([]string{}, policy.AllowedProfileIDs...)
	allowed = append(allowed, policy.ProfileIDs...)
	for _, id := range allowed {
		if strings.TrimSpace(id) == strings.TrimSpace(*profileID) {
			return true
		}
	}
	return false
}

func (s *AgentRoutingService) profileAllowedForProject(ctx context.Context, projectID string, profileID *string) (bool, error) {
	if s == nil || s.db == nil || strings.TrimSpace(projectID) == "" {
		return true, nil
	}
	var policy sql.NullString
	err := s.db.QueryRow(ctx,
		`SELECT u.model_policy
		   FROM projects p
		   LEFT JOIN users u ON u.id = p.owner_id
		  WHERE p.id = $1`,
		projectID).Scan(&policy)
	if err != nil {
		return false, err
	}
	if !policy.Valid {
		return true, nil
	}
	return ModelPolicyAllowsProfile(policy.String, profileID), nil
}
