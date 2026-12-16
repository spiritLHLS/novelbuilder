package services

// This file contains the deterministic transport-side reduction used between
// blueprint map calls and the architecture stages.  It deliberately does not
// ask the provider to summarize a second time: a high-reasoning provider may
// spend the whole budget thinking and return no useful bytes.  Instead, the
// mapper's structured fields are ranked, deduplicated and packed locally.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

const blueprintContextPriorityVersion = "blueprint-context-topk-v1"

// prioritizedBlueprintEvidenceItem is intentionally flat.  Keeping the value
// as JSON preserves numbers, arrays and object fields from the mapper while
// still allowing a bounded packet to be sent through a Markdown/JSON prompt.
type prioritizedBlueprintEvidenceItem struct {
	Chunk        int             `json:"chunk"`
	Field        string          `json:"field"`
	Path         string          `json:"path,omitempty"`
	Priority     int             `json:"priority"`
	SemanticKey  string          `json:"semantic_key"`
	Value        json.RawMessage `json:"value"`
	Dependencies []string        `json:"dependencies,omitempty"`
	Truncated    bool            `json:"truncated,omitempty"`
}

type blueprintContextPriorityPacket struct {
	Version              string                             `json:"version"`
	Policy               string                             `json:"policy"`
	Items                []prioritizedBlueprintEvidenceItem `json:"items"`
	UnresolvedReferences []string                           `json:"unresolved_references,omitempty"`
	Omitted              int                                `json:"omitted"`
	SourceChunks         int                                `json:"source_chunks"`
}

type blueprintEvidenceCandidate struct {
	item       prioritizedBlueprintEvidenceItem
	identity   string
	aliases    []string
	priority   int
	order      int
	valueRunes int
}

// prioritizedBlueprintEvidencePacket converts mapped JSON objects to a
// bounded, deterministic TOP-K packet.  Business importance is intentionally
// separate from NBMD transport priority: hard human constraints and the
// causal spine win first, then irreversible state, foreshadowing and durable
// facts.  A selected item's explicit references are included as a dependency
// closure whenever the budget permits; a selected item is never emitted with
// a dangling reference to another mapped item.
func prioritizedBlueprintEvidencePacket(mapped []string, limit int) string {
	if limit <= 0 {
		limit = blueprintHierarchyReduceRunes
	}
	candidates := make([]blueprintEvidenceCandidate, 0)
	order := 0
	maxChunk := 0
	for i, raw := range mapped {
		chunk := i + 1
		if chunk > maxChunk {
			maxChunk = chunk
		}
		var root interface{}
		if err := json.Unmarshal([]byte(raw), &root); err != nil {
			text := strings.TrimSpace(raw)
			if text == "" {
				continue
			}
			candidates = append(candidates, makeBlueprintEvidenceCandidate(
				chunk, "raw_evidence", "raw_evidence", json.RawMessage(mustJSON(text)), text, order))
			order++
			continue
		}
		collectBlueprintEvidenceCandidates(&candidates, chunk, root, &order)
	}

	candidates = deduplicateBlueprintEvidenceCandidates(candidates)
	if len(candidates) == 0 {
		encoded, _ := json.Marshal(blueprintContextPriorityPacket{
			Version: blueprintContextPriorityVersion, Policy: "top-k-dependency-closure",
			Items: []prioritizedBlueprintEvidenceItem{}, SourceChunks: maxChunk,
		})
		return string(encoded)
	}

	// Highest business priority first; ties remain stable across retries and
	// process runs.  The digest is a final tie-breaker for identical source
	// positions produced by a provider retry.
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].priority != candidates[j].priority {
			return candidates[i].priority > candidates[j].priority
		}
		if candidates[i].item.Chunk != candidates[j].item.Chunk {
			return candidates[i].item.Chunk < candidates[j].item.Chunk
		}
		if candidates[i].item.Path != candidates[j].item.Path {
			return candidates[i].item.Path < candidates[j].item.Path
		}
		if candidates[i].order != candidates[j].order {
			return candidates[i].order < candidates[j].order
		}
		return candidates[i].identity < candidates[j].identity
	})

	byAlias := make(map[string][]int)
	for i := range candidates {
		for _, alias := range candidates[i].aliases {
			if alias == "" {
				continue
			}
			byAlias[alias] = append(byAlias[alias], i)
		}
	}

	packet := blueprintContextPriorityPacket{
		Version: blueprintContextPriorityVersion,
		Policy:  "top-k-dependency-closure",
		Items:   make([]prioritizedBlueprintEvidenceItem, 0, len(candidates)),
		// Reserve the maximum decimal width of the omitted counter while
		// testing candidate closures. The exact count is written below; this
		// reservation keeps the returned packet within the hard rune cap.
		Omitted:      len(candidates),
		SourceChunks: maxChunk,
	}
	selected := make(map[int]bool)
	selectedIdentity := make(map[string]bool)
	unresolved := make(map[string]bool)
	for i := range candidates {
		closure, missing := blueprintEvidenceClosure(i, candidates, byAlias, selected)
		trialUnresolved := make(map[string]bool, len(unresolved)+len(missing))
		for ref := range unresolved {
			trialUnresolved[ref] = true
		}
		for _, ref := range missing {
			trialUnresolved[ref] = true
		}
		if len(closure) == 0 {
			continue
		}
		trial := make([]prioritizedBlueprintEvidenceItem, 0, len(packet.Items)+len(closure))
		trial = append(trial, packet.Items...)
		for _, index := range closure {
			if selected[index] || selectedIdentity[candidates[index].identity] {
				continue
			}
			item, ok := boundedBlueprintEvidenceItem(candidates[index].item, limit)
			if !ok {
				continue
			}
			trial = append(trial, item)
		}
		if !blueprintEvidencePacketFits(packet, trial, trialUnresolved, limit) {
			// A dependency closure is atomic.  If it cannot fit, leave the
			// candidate out rather than emitting a causal anchor that points at
			// an omitted prerequisite.
			continue
		}
		unresolved = trialUnresolved
		for _, index := range closure {
			if selected[index] || selectedIdentity[candidates[index].identity] {
				continue
			}
			item, ok := boundedBlueprintEvidenceItem(candidates[index].item, limit)
			if !ok {
				continue
			}
			selected[index] = true
			selectedIdentity[candidates[index].identity] = true
			packet.Items = append(packet.Items, item)
		}
	}
	packet.Omitted = 0
	for i := range candidates {
		if !selected[i] {
			packet.Omitted++
		}
	}
	for ref := range unresolved {
		packet.UnresolvedReferences = append(packet.UnresolvedReferences, ref)
	}
	sort.Strings(packet.UnresolvedReferences)
	// Keep item order by business priority, not source order.  Dependency
	// closure items can consequently appear immediately after their anchor but
	// never displace a more important earlier item on truncation.
	sort.SliceStable(packet.Items, func(i, j int) bool {
		if packet.Items[i].Priority != packet.Items[j].Priority {
			return packet.Items[i].Priority > packet.Items[j].Priority
		}
		if packet.Items[i].Chunk != packet.Items[j].Chunk {
			return packet.Items[i].Chunk < packet.Items[j].Chunk
		}
		return packet.Items[i].Path < packet.Items[j].Path
	})
	encoded, _ := json.Marshal(packet)
	return string(encoded)
}

func collectBlueprintEvidenceCandidates(out *[]blueprintEvidenceCandidate, chunk int, root interface{}, order *int) {
	object, ok := root.(map[string]interface{})
	if !ok {
		raw, _ := json.Marshal(root)
		text := string(raw)
		*out = append(*out, makeBlueprintEvidenceCandidate(chunk, "mapped", "mapped", raw, text, *order))
		(*order)++
		return
	}
	keys := make([]string, 0, len(object))
	for key := range object {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, field := range keys {
		value := object[field]
		switch typed := value.(type) {
		case []interface{}:
			for index, item := range typed {
				raw, _ := json.Marshal(item)
				path := field + "[" + strconv.Itoa(index) + "]"
				*out = append(*out, makeBlueprintEvidenceCandidate(chunk, field, path, raw, item, *order))
				(*order)++
			}
		case map[string]interface{}:
			// Keep a world/section map together.  Its individual keys often
			// reference one another, so splitting every leaf would break the
			// dependency closure semantics.
			raw, _ := json.Marshal(typed)
			*out = append(*out, makeBlueprintEvidenceCandidate(chunk, field, field, raw, typed, *order))
			(*order)++
		default:
			raw, _ := json.Marshal(value)
			*out = append(*out, makeBlueprintEvidenceCandidate(chunk, field, field, raw, value, *order))
			(*order)++
		}
	}
}

func makeBlueprintEvidenceCandidate(chunk int, field, path string, raw json.RawMessage, value interface{}, order int) blueprintEvidenceCandidate {
	priority := blueprintEvidencePriority(field, value)
	dependencies := blueprintEvidenceDependencies(value)
	identity := blueprintEvidenceSemanticDigest(field, raw)
	item := prioritizedBlueprintEvidenceItem{
		Chunk: chunk, Field: field, Path: path, Priority: priority,
		SemanticKey: identity, Value: append(json.RawMessage(nil), raw...), Dependencies: dependencies,
	}
	return blueprintEvidenceCandidate{
		item: item, identity: identity, aliases: blueprintEvidenceAliases(value),
		priority: priority, order: order, valueRunes: utf8.RuneCount(raw),
	}
}

func blueprintEvidencePriority(field string, value interface{}) int {
	key := strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(field, "-", "_"), " ", "_"))
	base := 60
	switch {
	case strings.Contains(key, "immutable") || strings.Contains(key, "hard_constraint") || strings.Contains(key, "non_negotiable") || strings.Contains(key, "must"):
		base = 100
	case strings.Contains(key, "story_spine") || strings.Contains(key, "causal") || strings.Contains(key, "plot_anchor") || strings.Contains(key, "ending_logic"):
		base = 95
	case strings.Contains(key, "irreversible") || strings.Contains(key, "character_state") || strings.Contains(key, "state"):
		base = 88
	case strings.Contains(key, "foreshadow") || strings.Contains(key, "unresolved") || strings.Contains(key, "payoff"):
		base = 84
	case strings.Contains(key, "durable") || strings.Contains(key, "fact") || strings.Contains(key, "world"):
		base = 80
	case strings.Contains(key, "conflict") || strings.Contains(key, "uncertaint"):
		base = 72
	case strings.Contains(key, "style") || strings.Contains(key, "provenance"):
		base = 45
	case strings.Contains(key, "fallback"):
		base = 65
	}
	text := strings.ToLower(stringifyBlueprintEvidence(value))
	for _, marker := range []string{"必须", "不可", "硬约束", "immutable", "non-negotiable"} {
		if strings.Contains(text, marker) {
			base += 8
			break
		}
	}
	for _, marker := range []string{"因果", "spine", "anchor", "转折"} {
		if strings.Contains(text, marker) {
			base += 6
			break
		}
	}
	for _, marker := range []string{"不可逆", "死亡", "失去", "毁灭", "irreversible"} {
		if strings.Contains(text, marker) {
			base += 5
			break
		}
	}
	for _, marker := range []string{"伏笔", "foreshadow", "payoff", "未决"} {
		if strings.Contains(text, marker) {
			base += 4
			break
		}
	}
	if object, ok := value.(map[string]interface{}); ok {
		for _, key := range []string{"priority", "importance", "semantic_priority"} {
			if number, ok := object[key].(float64); ok && number >= 0 && number <= 100 {
				if int(number) > base {
					base = int(number)
				}
			}
		}
	}
	if base > 120 {
		return 120
	}
	return base
}

func stringifyBlueprintEvidence(value interface{}) string {
	raw, _ := json.Marshal(value)
	return string(raw)
}

func blueprintEvidenceSemanticDigest(_ string, raw []byte) string {
	semantic := string(raw)
	var object map[string]interface{}
	if json.Unmarshal(raw, &object) == nil {
		// Mapper retries may assign a fresh id while preserving the actual
		// fact. Prefer its semantic payload over producer identity.  If no
		// conventional payload exists, the complete canonical object remains
		// the fallback and distinct id-only records stay distinct.
		for _, key := range []string{"semantic_key", "text", "content", "spine", "event", "fact", "rule", "state", "value"} {
			if value, ok := object[key]; ok && strings.TrimSpace(stringifyBlueprintEvidence(value)) != "" {
				semantic = key + "\x00" + stringifyBlueprintEvidence(value)
				break
			}
		}
	}
	normalized := strings.ToLower(strings.Join(strings.Fields(semantic), " "))
	// Do not include the source chunk or array index. Retries and overlap
	// therefore collapse to one semantic fact and the highest-priority field
	// wins deterministically.
	sum := sha256.Sum256([]byte(normalized))
	return hex.EncodeToString(sum[:])
}

func deduplicateBlueprintEvidenceCandidates(input []blueprintEvidenceCandidate) []blueprintEvidenceCandidate {
	byIdentity := make(map[string]int, len(input))
	result := make([]blueprintEvidenceCandidate, 0, len(input))
	for _, candidate := range input {
		if existing, ok := byIdentity[candidate.identity]; ok {
			// A duplicate emitted under overlap/retry is represented once.  Keep
			// the higher-priority occurrence, then the earliest source chunk.
			current := result[existing]
			if candidate.priority > current.priority || (candidate.priority == current.priority && candidate.item.Chunk < current.item.Chunk) {
				result[existing] = candidate
			}
			continue
		}
		byIdentity[candidate.identity] = len(result)
		result = append(result, candidate)
	}
	return result
}

func blueprintEvidenceAliases(value interface{}) []string {
	object, ok := value.(map[string]interface{})
	if !ok {
		return nil
	}
	keys := []string{"id", "key", "name", "ref_id", "anchor_id", "foreshadowing_id", "character_id", "volume_num"}
	aliases := make([]string, 0, len(keys))
	for _, key := range keys {
		if value, ok := object[key]; ok {
			if text, ok := value.(string); ok {
				text = strings.TrimSpace(strings.ToLower(text))
				if text != "" {
					aliases = append(aliases, text)
				}
			} else if number, ok := value.(float64); ok {
				aliases = append(aliases, strconv.FormatFloat(number, 'f', -1, 64))
			}
		}
	}
	return aliases
}

func blueprintEvidenceDependencies(value interface{}) []string {
	object, ok := value.(map[string]interface{})
	if !ok {
		return nil
	}
	refs := make(map[string]bool)
	for key, raw := range object {
		normalized := strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(key, "-", "_"), " ", "_"))
		if !strings.Contains(normalized, "depend") && !strings.Contains(normalized, "require") &&
			!strings.Contains(normalized, "ref") && !strings.Contains(normalized, "parent") &&
			!strings.Contains(normalized, "anchor") {
			continue
		}
		collectBlueprintEvidenceReferenceValues(raw, refs)
	}
	result := make([]string, 0, len(refs))
	for ref := range refs {
		result = append(result, ref)
	}
	sort.Strings(result)
	return result
}

func collectBlueprintEvidenceReferenceValues(value interface{}, refs map[string]bool) {
	switch typed := value.(type) {
	case string:
		if text := strings.TrimSpace(strings.ToLower(typed)); text != "" {
			refs[text] = true
		}
	case float64:
		refs[strconv.FormatFloat(typed, 'f', -1, 64)] = true
	case []interface{}:
		for _, item := range typed {
			collectBlueprintEvidenceReferenceValues(item, refs)
		}
	case map[string]interface{}:
		for _, item := range typed {
			collectBlueprintEvidenceReferenceValues(item, refs)
		}
	}
}

func blueprintEvidenceClosure(index int, candidates []blueprintEvidenceCandidate, byAlias map[string][]int, selected map[int]bool) ([]int, []string) {
	seen := make(map[int]bool)
	missing := make([]string, 0)
	var visit func(int)
	visit = func(current int) {
		if seen[current] {
			return
		}
		seen[current] = true
		for _, dependency := range candidates[current].item.Dependencies {
			matches := byAlias[dependency]
			if len(matches) == 0 {
				missing = append(missing, dependency)
				continue
			}
			// Multiple aliases may point to one semantic fact.  Choose the
			// highest-priority matching candidate deterministically.
			best := matches[0]
			for _, candidate := range matches[1:] {
				if candidates[candidate].priority > candidates[best].priority ||
					(candidates[candidate].priority == candidates[best].priority && candidate < best) {
					best = candidate
				}
			}
			visit(best)
		}
	}
	visit(index)
	result := make([]int, 0, len(seen))
	for candidate := range seen {
		if !selected[candidate] {
			result = append(result, candidate)
		}
	}
	sort.Slice(result, func(i, j int) bool {
		if candidates[result[i]].priority != candidates[result[j]].priority {
			return candidates[result[i]].priority > candidates[result[j]].priority
		}
		return result[i] < result[j]
	})
	return result, missing
}

func boundedBlueprintEvidenceItem(item prioritizedBlueprintEvidenceItem, limit int) (prioritizedBlueprintEvidenceItem, bool) {
	if limit <= 0 {
		return item, true
	}
	// A candidate can be larger than the complete packet (usually a raw
	// fallback).  Keep its high-signal sentences rather than head+tail bytes.
	if utf8.RuneCount(item.Value) > limit/2 {
		var text string
		if json.Unmarshal(item.Value, &text) != nil {
			text = string(item.Value)
		}
		budget := max(180, limit/4)
		text = prioritizeBlueprintEvidenceText(text, budget)
		item.Value, _ = json.Marshal(text)
		item.Truncated = true
	}
	return item, true
}

func blueprintEvidencePacketFits(packet blueprintContextPriorityPacket, items []prioritizedBlueprintEvidenceItem, unresolved map[string]bool, limit int) bool {
	packet.Items = items
	packet.UnresolvedReferences = packet.UnresolvedReferences[:0]
	for ref := range unresolved {
		packet.UnresolvedReferences = append(packet.UnresolvedReferences, ref)
	}
	sort.Strings(packet.UnresolvedReferences)
	raw, _ := json.Marshal(packet)
	return utf8.RuneCount(raw) <= limit
}

func prioritizeBlueprintEvidenceText(text string, limit int) string {
	text = strings.TrimSpace(text)
	if limit <= 0 || utf8.RuneCountInString(text) <= limit {
		return text
	}
	parts := strings.FieldsFunc(text, func(r rune) bool {
		return r == '\n' || r == '。' || r == '！' || r == '？' || r == '!' || r == '?' || r == ';' || r == '；'
	})
	type scored struct {
		text  string
		score int
		index int
	}
	scoredParts := make([]scored, 0, len(parts))
	for index, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		score := 0
		lower := strings.ToLower(part)
		for _, marker := range []string{"必须", "不可", "因果", "脊柱", "不可逆", "死亡", "伏笔", "回收", "冲突", "状态", "硬约束"} {
			if strings.Contains(lower, marker) {
				score++
			}
		}
		scoredParts = append(scoredParts, scored{text: part, score: score, index: index})
	}
	sort.SliceStable(scoredParts, func(i, j int) bool {
		if scoredParts[i].score != scoredParts[j].score {
			return scoredParts[i].score > scoredParts[j].score
		}
		return scoredParts[i].index < scoredParts[j].index
	})
	chosen := make([]scored, 0, len(scoredParts))
	runes := 0
	for _, part := range scoredParts {
		partRunes := utf8.RuneCountInString(part.text)
		if runes > 0 {
			partRunes++
		}
		if runes+partRunes > limit {
			continue
		}
		chosen = append(chosen, part)
		runes += partRunes
	}
	if len(chosen) == 0 && len(scoredParts) > 0 {
		best := scoredParts[0].text
		runes := []rune(best)
		if len(runes) > limit {
			runes = runes[:limit]
		}
		return strings.TrimSpace(string(runes))
	}
	sort.Slice(chosen, func(i, j int) bool { return chosen[i].index < chosen[j].index })
	partsOut := make([]string, 0, len(chosen))
	for _, part := range chosen {
		partsOut = append(partsOut, part.text)
	}
	return strings.Join(partsOut, "。")
}

// compactBlueprintPriorityPacket keeps the already priority-sorted packet
// valid JSON while removing its lowest-value tail. This is preferable to a
// byte/rune slice: the model still receives complete committed facts and the
// omitted count makes the loss explicit.
func compactBlueprintPriorityPacket(text string, limit int) string {
	text = strings.TrimSpace(text)
	if limit <= 0 || utf8.RuneCountInString(text) <= limit {
		return text
	}
	var packet blueprintContextPriorityPacket
	if json.Unmarshal([]byte(text), &packet) != nil || len(packet.Items) == 0 {
		return prioritizeBlueprintEvidenceText(text, limit)
	}
	original := len(packet.Items)
	for len(packet.Items) > 0 {
		packet.Omitted = packet.Omitted + original - len(packet.Items)
		encoded, _ := json.Marshal(packet)
		if utf8.RuneCount(encoded) <= limit {
			return string(encoded)
		}
		packet.Omitted = packet.Omitted - (original - len(packet.Items))
		packet.Items = packet.Items[:len(packet.Items)-1]
	}
	return `{"version":"blueprint-context-topk-v1","policy":"top-k-dependency-closure","items":[],"omitted":` + strconv.Itoa(original) + `}`
}

func compactBlueprintArchitecturePrefix(text string, limit int) string {
	text = strings.TrimSpace(text)
	if limit <= 0 || utf8.RuneCountInString(text) <= limit {
		return text
	}
	var object map[string]json.RawMessage
	if json.Unmarshal([]byte(text), &object) != nil {
		return prioritizeBlueprintEvidenceText(text, limit)
	}
	// Earlier atomic fields are durable constraints. Preserve them in their
	// deterministic JSON form until the next field would cross the bound.
	keys := make([]string, 0, len(object))
	for key := range object {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	kept := make(map[string]json.RawMessage)
	for _, key := range keys {
		kept[key] = object[key]
		encoded, _ := json.Marshal(kept)
		if utf8.RuneCount(encoded) > limit {
			delete(kept, key)
			break
		}
	}
	encoded, _ := json.Marshal(kept)
	return string(encoded)
}

func mustJSON(value string) []byte {
	raw, _ := json.Marshal(value)
	return raw
}
