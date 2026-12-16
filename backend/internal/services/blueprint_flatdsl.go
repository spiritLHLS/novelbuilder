package services

// The MiMo relay occasionally emits a line-oriented Markdown/YAML-like
// document instead of JSON (especially when a long JSON object is truncated).
// This parser intentionally accepts only a small, deterministic subset:
// `key: value`, indented child keys, and `- value`/`- key: value` lists.  It
// gives the model a compact non-nested transport while still producing the
// exact JSON object consumed by the existing blueprint pipeline.

import (
	"encoding/json"
	"regexp"
	"strings"

	"github.com/novelbuilder/backend/internal/lineprotocol"
	"gopkg.in/yaml.v3"
)

var nbmdHeaderRE = regexp.MustCompile(`^##\s+([A-Za-z_][A-Za-z0-9_]*)\s*(.*)$`)

// extractBlueprintNBMD parses NBMD/1, a record-oriented format designed for
// streaming relays. Records are committed only by `---`, so a disconnected
// stream can safely discard its partial tail without losing earlier records.
// The wire format itself is flat; dotted field names are expanded only after
// receipt when converting to the existing JSON schema.
func extractBlueprintNBMD(input string) string {
	if isCanonicalBlueprintNBMD(input) {
		// A malformed canonical response must be retried, never reinterpreted by
		// the permissive legacy parser.
		return extractCanonicalBlueprintNBMD(input)
	}
	return extractLegacyBlueprintNBMD(input)
}

func isCanonicalBlueprintNBMD(input string) bool {
	for _, line := range strings.Split(strings.ReplaceAll(input, "\r\n", "\n"), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), lineprotocol.MagicPrefix) {
			return true
		}
	}
	return false
}

func extractCanonicalBlueprintNBMD(input string) string {
	document := lineprotocol.Parse(input)
	if len(document.Records) == 0 || !document.Complete || document.Tail != nil ||
		!document.PriorityOrdered || len(document.Diagnostics) != 0 {
		return ""
	}
	return marshalCanonicalBlueprintNBMDRecords(document.Records)
}

func extractCanonicalBlueprintNBMDCommittedPrefix(input string) string {
	document := lineprotocol.Parse(input)
	if len(document.Records) == 0 || document.Tail != nil || !document.PriorityOrdered ||
		len(document.Diagnostics) != 0 {
		return ""
	}
	return marshalCanonicalBlueprintNBMDRecords(document.Records)
}

func marshalCanonicalBlueprintNBMDRecords(records []lineprotocol.Record) string {
	for _, record := range records {
		if _, present, err := record.PriorityMetadata(); !present || err != nil {
			return ""
		}
	}
	records = lineprotocol.MergePrioritized(records)
	root := make(map[string]interface{})
	for _, record := range records {
		fields := canonicalNBMDFields(record)
		switch record.Kind {
		case "ROOT", "BLUEPRINT", "CORE", "TIMELINE":
			mergeNBMDRootPriorityFirst(root, fields)
		case "WORLD", "W":
			if section, sectionOK := fields["section"].(string); sectionOK {
				if key, keyOK := fields["key"].(string); keyOK {
					bible, _ := root["world_bible"].(map[string]interface{})
					if bible == nil {
						bible = make(map[string]interface{})
						root["world_bible"] = bible
					}
					sectionMap, _ := bible[section].(map[string]interface{})
					if sectionMap == nil {
						sectionMap = make(map[string]interface{})
						bible[section] = sectionMap
					}
					if _, exists := sectionMap[key]; !exists {
						sectionMap[key] = fields["value"]
					}
					continue
				}
			}
			mergeNBMDRootPriorityFirst(root, fields)
		default:
			collection := nbmdCollectionForKind(record.Kind)
			if collection == "" {
				collection = strings.ToLower(record.Kind) + "s"
			}
			items, _ := root[collection].([]interface{})
			root[collection] = append(items, fields)
		}
	}
	raw, err := json.Marshal(root)
	if err != nil {
		return ""
	}
	return string(raw)
}

func canonicalNBMDFields(record lineprotocol.Record) map[string]interface{} {
	result := make(map[string]interface{})
	for _, field := range record.Fields {
		if field.Key == "priority" || field.Key == "prio" || field.Key == "rank" || field.Key == "semantic_key" {
			continue
		}
		key := field.Key
		value := parseNBMDScalar(field.Value)
		if previous, exists := result[key]; exists {
			if items, ok := previous.([]interface{}); ok {
				result[key] = append(items, value)
			} else {
				result[key] = []interface{}{previous, value}
			}
		} else if nbmdAlwaysListField(key) {
			result[key] = []interface{}{value}
		} else {
			result[key] = value
		}
	}
	return result
}

// Records arrive priority-descending after MergePrioritized. Singletons are
// therefore first-wins; arrays union exact values without duplicates.
func mergeNBMDRootPriorityFirst(dst, src map[string]interface{}) {
	for key, value := range src {
		previous, exists := dst[key]
		if !exists {
			dst[key] = value
			continue
		}
		a, aOK := previous.([]interface{})
		b, bOK := value.([]interface{})
		if !aOK || !bOK {
			continue
		}
		seen := make(map[string]bool, len(a))
		for _, item := range a {
			encoded, _ := json.Marshal(item)
			seen[string(encoded)] = true
		}
		for _, item := range b {
			encoded, _ := json.Marshal(item)
			if !seen[string(encoded)] {
				a = append(a, item)
				seen[string(encoded)] = true
			}
		}
		dst[key] = a
	}
}

func extractLegacyBlueprintNBMD(input string) string {
	type record struct {
		kind   string
		id     string
		fields map[string]interface{}
	}
	lines := strings.Split(strings.ReplaceAll(input, "\r\n", "\n"), "\n")
	var current *record
	committed := make([]record, 0)
	for _, rawLine := range lines {
		line := strings.TrimSpace(rawLine)
		if line == "" || line == "NBMD/1" || strings.HasPrefix(line, "```") {
			continue
		}
		if match := nbmdHeaderRE.FindStringSubmatch(line); match != nil {
			// A new header does not implicitly commit the previous record.
			current = &record{kind: strings.ToUpper(match[1]), id: strings.TrimSpace(match[2]), fields: map[string]interface{}{}}
			continue
		}
		if line == "---" {
			if current != nil && len(current.fields) > 0 {
				committed = append(committed, *current)
			}
			current = nil
			continue
		}
		if current == nil || !strings.HasPrefix(line, "- ") {
			continue
		}
		key, value, ok := splitNBMDField(strings.TrimSpace(line[2:]))
		if !ok {
			continue
		}
		appendNBMDField(current.fields, key, parseNBMDScalar(value))
	}
	if len(committed) == 0 {
		return ""
	}
	root := make(map[string]interface{})
	for _, rec := range committed {
		if rec.kind == "ROOT" || rec.kind == "BLUEPRINT" || rec.kind == "CORE" || rec.kind == "WORLD" || rec.kind == "TIMELINE" {
			mergeNBMDObject(root, rec.fields)
			continue
		}
		collection := nbmdCollectionForKind(rec.kind)
		if collection == "" {
			collection = strings.ToLower(rec.kind) + "s"
		}
		items, _ := root[collection].([]interface{})
		root[collection] = append(items, rec.fields)
	}
	raw, err := json.Marshal(root)
	if err != nil {
		return ""
	}
	return string(raw)
}

func splitNBMDField(line string) (string, string, bool) {
	if index := strings.Index(line, ":"); index > 0 {
		return strings.TrimSpace(line[:index]), strings.TrimSpace(line[index+1:]), true
	}
	parts := strings.SplitN(line, " ", 2)
	if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" {
		return "", "", false
	}
	return strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1]), true
}

func parseNBMDScalar(value string) interface{} {
	var scalar interface{}
	if yaml.Unmarshal([]byte(value), &scalar) == nil {
		switch scalar.(type) {
		case nil, bool, int, int64, uint64, float64, string:
			return scalar
		}
	}
	return value
}

func appendNBMDField(target map[string]interface{}, key string, value interface{}) {
	key = strings.TrimSpace(key)
	isList := strings.HasSuffix(key, "[]")
	key = strings.TrimSuffix(key, "[]")
	if dot := strings.IndexByte(key, '.'); dot > 0 {
		head, tail := key[:dot], key[dot+1:]
		child, _ := target[head].(map[string]interface{})
		if child == nil {
			child = make(map[string]interface{})
			target[head] = child
		}
		appendNBMDField(child, tail, value)
		return
	}
	if previous, exists := target[key]; exists {
		if items, ok := previous.([]interface{}); ok {
			target[key] = append(items, value)
		} else {
			target[key] = []interface{}{previous, value}
		}
		return
	}
	if isList || nbmdAlwaysListField(key) {
		target[key] = []interface{}{value}
		return
	}
	target[key] = value
}

func mergeNBMDObject(dst, src map[string]interface{}) {
	for key, value := range src {
		if previous, exists := dst[key]; exists {
			if a, ok := previous.([]interface{}); ok {
				if b, ok := value.([]interface{}); ok {
					dst[key] = append(a, b...)
					continue
				}
			}
		}
		dst[key] = value
	}
}

func nbmdCollectionForKind(kind string) string {
	return map[string]string{
		"VOLUME": "volumes", "VOLUME_ARC": "volume_arcs", "CHARACTER": "characters",
		"FORESHADOWING": "foreshadowing_ledger", "ASSIGNMENT": "assignments",
		"CHAPTER": "chapter_outlines",
	}[kind]
}

func nbmdAlwaysListField(key string) bool {
	return map[string]bool{
		"themes": true, "central_conflicts": true, "non_negotiable_payoffs": true,
		"continuity_invariants": true, "power_and_resource_rules": true, "forbidden_shortcuts": true,
		"relation_graph": true, "character_arc_invariants": true, "global_timeline": true,
		"turning_points": true, "range_checks": true, "payoff_distribution_checks": true,
		"major_turning_points": true, "character_progressions": true, "foreshadowing_actions": true,
		"batch_continuity_checks": true, "cross_volume_checks": true, "events": true,
	}[key]
}

// extractBlueprintFlatMarkdown converts a flat Markdown/indentation payload to
// a JSON object. Markdown fences and headings are ignored. YAML is used only as
// a syntax reader; values are converted recursively to JSON-compatible types.
// A truncated final scalar is valid and retained, while a truncated collection
// is accepted whenever yaml can recover a mapping from its completed prefix.
func extractBlueprintFlatMarkdown(input string) string {
	s := strings.TrimSpace(input)
	if s == "" {
		return ""
	}
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		trim := strings.TrimSpace(line)
		if trim == "" || strings.HasPrefix(trim, "```") {
			continue
		}
		// Headings are presentation-only. A heading immediately followed by
		// indented fields is still useful as a key, so preserve it as a key when
		// it contains a colon; otherwise skip it.
		if strings.HasPrefix(trim, "#") && !strings.Contains(trim, ":") {
			continue
		}
		kept = append(kept, line)
	}
	if len(kept) == 0 {
		return ""
	}
	var value interface{}
	if err := yaml.Unmarshal([]byte(strings.Join(kept, "\n")), &value); err != nil {
		// Truncation can leave an unterminated quoted scalar. Retry with the
		// largest complete line prefix; this never invents facts.
		for end := len(kept) - 1; end > 0; end-- {
			if yaml.Unmarshal([]byte(strings.Join(kept[:end], "\n")), &value) == nil {
				break
			}
		}
	}
	if value == nil {
		return ""
	}
	jsonValue := yamlToJSONValue(value)
	obj, ok := jsonValue.(map[string]interface{})
	if !ok || len(obj) == 0 {
		return ""
	}
	raw, err := json.Marshal(obj)
	if err != nil {
		return ""
	}
	return string(raw)
}

func yamlToJSONValue(v interface{}) interface{} {
	switch x := v.(type) {
	case map[string]interface{}:
		out := make(map[string]interface{}, len(x))
		for k, value := range x {
			out[k] = yamlToJSONValue(value)
		}
		return out
	case map[interface{}]interface{}:
		out := make(map[string]interface{}, len(x))
		for k, value := range x {
			out[strings.TrimSpace(toString(k))] = yamlToJSONValue(value)
		}
		return out
	case []interface{}:
		out := make([]interface{}, len(x))
		for i, value := range x {
			out[i] = yamlToJSONValue(value)
		}
		return out
	default:
		return v
	}
}

func toString(v interface{}) string {
	if s, ok := v.(string); ok {
		return s
	}
	return strings.TrimSpace(strings.Trim(strings.ReplaceAll(strings.TrimSpace(jsonValueString(v)), "\"", ""), "\n"))
}

func jsonValueString(v interface{}) string {
	b, _ := json.Marshal(v)
	return string(b)
}
