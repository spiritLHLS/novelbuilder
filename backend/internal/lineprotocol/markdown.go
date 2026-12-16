// Package lineprotocol implements a small, line-oriented Markdown protocol for
// large model outputs.  Records are deliberately flat: a heading starts one
// record, Markdown list items hold scalar/repeated fields, and a thematic break
// commits it.  This makes a prefix of a token-truncated response useful without
// trying to repair a half-written JSON tree.
package lineprotocol

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

const (
	MagicPrefix     = "# NBMD/"
	BareMagicPrefix = "NBMD/"
	EndMarker       = "<!-- NBMD END -->"
)

// Field is one occurrence of a record field. Repeated keys intentionally stay
// repeated rather than becoming a nested array.
type Field struct {
	Key   string
	Value string
}

// Record is a flat, explicitly committed protocol record.
type Record struct {
	Kind      string
	ID        string
	Fields    []Field
	StartLine int
	EndLine   int
}

// Values returns every value for key in wire order.
func (r Record) Values(key string) []string {
	values := make([]string, 0, 1)
	for _, field := range r.Fields {
		if field.Key == key {
			values = append(values, field.Value)
		}
	}
	return values
}

// First returns the first value for key.
func (r Record) First(key string) (string, bool) {
	for _, field := range r.Fields {
		if field.Key == key {
			return field.Value, true
		}
	}
	return "", false
}

// Priority returns the record's ordering weight on a 0..100 scale.
// `priority`/`prio` use the intuitive larger-is-more-important scale. `rank`
// accepts 1..100 and maps rank 1 to priority 100. Missing/malformed values have
// priority zero. A parser diagnostic records malformed or contradictory wire
// metadata; callers that construct Records directly should use one convention.
func (r Record) Priority() int {
	value, _, _ := recordPriority(r)
	return value
}

// PriorityMetadata exposes strict transport validation to service adapters.
// present is false only when none of priority/prio/rank was supplied.
func (r Record) PriorityMetadata() (value int, present bool, err error) {
	return recordPriority(r)
}

// StableKey is the durable retry identity supplied by the producer.
func (r Record) StableKey() string {
	return r.Kind + ":" + r.ID
}

// SemanticKey identifies equivalent facts emitted under different retry IDs.
// Explicit semantic_key is strongest; compact blueprint content fields are
// then considered. The normalized value is hashed so large prose is not used
// as a map key or leaked into diagnostics.
func (r Record) SemanticKey() string {
	for _, key := range []string{"semantic_key", "text", "content", "spine", "name"} {
		if value, ok := r.First(key); ok && strings.TrimSpace(value) != "" {
			normalized := strings.ToLower(strings.Join(strings.Fields(value), " "))
			sum := sha256.Sum256([]byte(r.Kind + "\x00" + key + "\x00" + normalized))
			return hex.EncodeToString(sum[:])
		}
	}
	if value, ok := r.First("key"); ok && strings.TrimSpace(value) != "" {
		section, _ := r.First("section")
		normalized := strings.ToLower(strings.Join(strings.Fields(section+"\x00"+value), " "))
		sum := sha256.Sum256([]byte(r.Kind + "\x00key\x00" + normalized))
		return hex.EncodeToString(sum[:])
	}
	// Exact semantic duplicates with different producer IDs still deduplicate,
	// even for record kinds without a conventional identity field.
	return r.ContentDigest()
}

// Deduplicated removes exact duplicate key/value pairs while preserving the
// first occurrence and the order of distinct repeated values.
func (r Record) Deduplicated() Record {
	result := r
	result.Fields = make([]Field, 0, len(r.Fields))
	seen := make(map[string]struct{}, len(r.Fields))
	for _, field := range r.Fields {
		key := field.Key + "\x00" + field.Value
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		result.Fields = append(result.Fields, field)
	}
	return result
}

// Digest is a stable identity for strict idempotent retry merging. Wire
// whitespace, comments, line endings, exact duplicate pairs and ordering
// between different field names do not affect it. Order among repeated values
// for the same field remains semantic.
func (r Record) Digest() string {
	return r.digest(true, true)
}

// ContentDigest is independent of producer ID and priority metadata. It is a
// fallback semantic hash for exact duplicate records emitted under new IDs.
func (r Record) ContentDigest() string {
	return r.digest(false, false)
}

func (r Record) digest(includeID, includePriority bool) string {
	h := sha256.New()
	_, _ = h.Write([]byte(r.Kind))
	_, _ = h.Write([]byte{0})
	if includeID {
		_, _ = h.Write([]byte(r.ID))
		_, _ = h.Write([]byte{0})
	}
	for _, field := range canonicalFields(r, includePriority) {
		_, _ = h.Write([]byte(field.Key))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(field.Value))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func canonicalFields(record Record, includePriority bool) []Field {
	normalized := record.Deduplicated()
	groups := make(map[string][]Field)
	keys := make([]string, 0)
	for _, field := range normalized.Fields {
		if !includePriority && isPriorityField(field.Key) {
			continue
		}
		if _, exists := groups[field.Key]; !exists {
			keys = append(keys, field.Key)
		}
		groups[field.Key] = append(groups[field.Key], field)
	}
	sort.Strings(keys)
	fields := make([]Field, 0, len(normalized.Fields))
	for _, key := range keys {
		fields = append(fields, groups[key]...)
	}
	return fields
}

func recordPriority(record Record) (score int, present bool, err error) {
	resolved := -1
	for _, field := range record.Deduplicated().Fields {
		if !isPriorityField(field.Key) {
			continue
		}
		present = true
		value, parseErr := strconv.Atoi(strings.TrimSpace(field.Value))
		if parseErr != nil {
			return 0, true, fmt.Errorf("%s must be an integer", field.Key)
		}
		if field.Key == "rank" {
			if value < 1 || value > 100 {
				return 0, true, fmt.Errorf("rank must be between 1 and 100")
			}
			value = 101 - value
		} else if value < 0 || value > 100 {
			return 0, true, fmt.Errorf("%s must be between 0 and 100", field.Key)
		}
		if resolved >= 0 && resolved != value {
			return max(resolved, value), true, fmt.Errorf("priority aliases disagree (%d and %d)", resolved, value)
		}
		resolved = value
	}
	if resolved < 0 {
		return 0, present, nil
	}
	return resolved, present, nil
}

func isPriorityField(key string) bool {
	return key == "priority" || key == "prio" || key == "rank"
}

type Severity string

const (
	SeverityWarning Severity = "warning"
	SeverityError   Severity = "error"
)

type Diagnostic struct {
	Line     int
	Severity Severity
	Message  string
}

// Document separates explicitly committed records from Tail. Tail is the last
// unterminated record and must never be persisted as authoritative state.
type Document struct {
	Version  string
	Kind     string
	Records  []Record
	Tail     *Record
	Complete bool
	// PriorityOrdered is true when the committed wire prefix is non-increasing
	// by priority. It is a producer-contract check; TopK still sorts safely.
	PriorityOrdered bool
	Diagnostics     []Diagnostic
}

// LastCommitted returns a resumable cursor.
func (d Document) LastCommitted() (kind, id string, ok bool) {
	if len(d.Records) == 0 {
		return "", "", false
	}
	last := d.Records[len(d.Records)-1]
	return last.Kind, last.ID, true
}

// Decoder accepts arbitrary streaming chunks. A record is exposed only after
// its terminating "---" line has arrived.
type Decoder struct {
	pending      []byte
	doc          Document
	current      *Record
	blockField   int
	blockLines   int
	line         int
	sawMagic     bool
	sawEnd       bool
	lastPriority int
	hasPriority  bool
}

func NewDecoder() *Decoder {
	return &Decoder{blockField: -1, doc: Document{PriorityOrdered: true}}
}

// Feed may be called with chunks split at any byte boundary, including inside
// a UTF-8 rune. Bytes are buffered until a complete line is available.
func (d *Decoder) Feed(chunk string) {
	d.pending = append(d.pending, chunk...)
	start := 0
	for {
		newline := bytes.IndexByte(d.pending[start:], '\n')
		if newline < 0 {
			break
		}
		newline += start
		line := string(d.pending[start:newline])
		d.consumeLine(strings.TrimSuffix(line, "\r"))
		start = newline + 1
	}
	if start > 0 {
		d.pending = append(d.pending[:0], d.pending[start:]...)
	}
}

// Finish parses a final non-newline-terminated line. An active record remains
// in Tail unless it was explicitly committed by "---".
func (d *Decoder) Finish() Document {
	if len(d.pending) != 0 {
		line := strings.TrimSuffix(string(d.pending), "\r")
		d.pending = nil
		d.consumeLine(line)
	}
	if d.current != nil {
		tail := *d.current
		tail.Fields = append([]Field(nil), d.current.Fields...)
		d.doc.Tail = &tail
	}
	return d.doc
}

// Parse decodes one complete response buffer.
func Parse(input string) Document {
	decoder := NewDecoder()
	decoder.Feed(input)
	return decoder.Finish()
}

func (d *Decoder) consumeLine(line string) {
	d.line++

	// A block owns blank and two-space-indented lines. The first other line
	// closes it and is interpreted again as protocol syntax.
	if d.blockField >= 0 && d.current != nil {
		if line == "" {
			d.appendBlockLine("")
			return
		}
		if strings.HasPrefix(line, "  ") {
			d.appendBlockLine(strings.TrimPrefix(line, "  "))
			return
		}
		d.blockField = -1
		d.blockLines = 0
	}

	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return
	}
	if d.sawEnd {
		if !isComment(trimmed) {
			d.addDiagnostic(SeverityWarning, "content after NBMD end marker was ignored")
		}
		return
	}
	if strings.HasPrefix(trimmed, MagicPrefix) || strings.HasPrefix(trimmed, BareMagicPrefix) {
		d.consumeMagic(trimmed)
		return
	}
	if trimmed == EndMarker {
		if d.current != nil {
			d.addDiagnostic(SeverityError, "end marker encountered before current record was committed")
			return
		}
		d.sawEnd = true
		d.doc.Complete = true
		return
	}
	if isComment(trimmed) {
		return
	}
	if strings.HasPrefix(trimmed, "## ") {
		d.consumeHeader(strings.TrimSpace(strings.TrimPrefix(trimmed, "## ")))
		return
	}
	if trimmed == "---" {
		d.commitCurrent()
		return
	}
	if strings.HasPrefix(line, "- ") {
		d.consumeField(strings.TrimPrefix(line, "- "))
		return
	}
	d.addDiagnostic(SeverityWarning, "unrecognized line was ignored")
}

func (d *Decoder) consumeMagic(line string) {
	if d.sawMagic || len(d.doc.Records) > 0 || d.current != nil {
		d.addDiagnostic(SeverityError, "magic header must appear once before records")
		return
	}
	parts := strings.Fields(line)
	tokenIndex := 0
	if len(parts) > 0 && parts[0] == "#" {
		tokenIndex = 1
	}
	if len(parts) <= tokenIndex || !strings.HasPrefix(parts[tokenIndex], BareMagicPrefix) {
		d.addDiagnostic(SeverityError, "invalid NBMD magic header")
		return
	}
	version := strings.TrimPrefix(parts[tokenIndex], BareMagicPrefix)
	if version == "" {
		d.addDiagnostic(SeverityError, "NBMD version is empty")
		return
	}
	d.sawMagic = true
	d.doc.Version = version
	if len(parts) > tokenIndex+1 {
		d.doc.Kind = parts[tokenIndex+1]
	}
}

func (d *Decoder) consumeHeader(header string) {
	parts := strings.Fields(header)
	if len(parts) != 2 || !validRecordKind(parts[0]) || !validRecordID(parts[1]) {
		d.addDiagnostic(SeverityError, "record header must be '## KIND ID' with token-safe identifiers")
		return
	}
	if !d.sawMagic {
		d.addDiagnostic(SeverityWarning, "record appeared before NBMD magic header")
	}
	if d.current != nil {
		d.addDiagnostic(SeverityError, fmt.Sprintf("record %s %s was discarded because it lacked a --- commit line", d.current.Kind, d.current.ID))
	}
	d.current = &Record{Kind: parts[0], ID: parts[1], StartLine: d.line}
	d.blockField = -1
	d.blockLines = 0
}

func (d *Decoder) consumeField(raw string) {
	if d.current == nil {
		d.addDiagnostic(SeverityError, "field appeared outside a record")
		return
	}
	key, value, found := strings.Cut(raw, " ")
	if !found {
		key, value = raw, ""
	}
	key = strings.TrimSpace(key)
	value = strings.TrimSpace(value)
	if !validFieldKey(key) {
		d.addDiagnostic(SeverityError, fmt.Sprintf("invalid field key %q", key))
		return
	}
	d.current.Fields = append(d.current.Fields, Field{Key: key})
	index := len(d.current.Fields) - 1
	if value == "|" {
		d.blockField = index
		d.blockLines = 0
		return
	}
	d.current.Fields[index].Value = decodeInline(value)
}

func (d *Decoder) appendBlockLine(line string) {
	field := &d.current.Fields[d.blockField]
	if d.blockLines > 0 {
		field.Value += "\n"
	}
	field.Value += line
	d.blockLines++
}

func (d *Decoder) commitCurrent() {
	if d.current == nil {
		d.addDiagnostic(SeverityWarning, "commit line appeared outside a record")
		return
	}
	if len(d.current.Fields) == 0 {
		d.addDiagnostic(SeverityError, fmt.Sprintf("empty record %s %s was not committed", d.current.Kind, d.current.ID))
		d.current = nil
		d.blockField = -1
		d.blockLines = 0
		return
	}
	d.current.EndLine = d.line
	normalized := d.current.Deduplicated()
	if len(normalized.Fields) != len(d.current.Fields) {
		d.addDiagnostic(SeverityWarning, fmt.Sprintf("record %s %s contained duplicate field/value pairs", d.current.Kind, d.current.ID))
	}
	priority, present, priorityErr := recordPriority(normalized)
	if priorityErr != nil {
		d.addDiagnostic(SeverityError, fmt.Sprintf("record %s %s has invalid priority: %v", normalized.Kind, normalized.ID, priorityErr))
	}
	if !present {
		priority = 0
	}
	if d.hasPriority && priority > d.lastPriority {
		d.doc.PriorityOrdered = false
		d.addDiagnostic(SeverityWarning, fmt.Sprintf("record %s %s increased priority from %d to %d; committed prefix is not TOP-K ordered", normalized.Kind, normalized.ID, d.lastPriority, priority))
	}
	d.lastPriority = priority
	d.hasPriority = true
	d.doc.Records = append(d.doc.Records, normalized)
	d.current = nil
	d.blockField = -1
	d.blockLines = 0
}

func (d *Decoder) addDiagnostic(severity Severity, message string) {
	d.doc.Diagnostics = append(d.doc.Diagnostics, Diagnostic{Line: d.line, Severity: severity, Message: message})
}

func validRecordKind(value string) bool {
	if value == "" || len(value) > 16 {
		return false
	}
	for i, r := range value {
		if i == 0 && (r < 'A' || r > 'Z') {
			return false
		}
		if i > 0 && !((r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_') {
			return false
		}
	}
	return true
}

func validRecordID(value string) bool {
	if value == "" || len(value) > 64 {
		return false
	}
	for _, r := range value {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("._:-", r) {
			continue
		}
		return false
	}
	return true
}

func validFieldKey(value string) bool {
	if value == "" || len(value) > 48 || value[0] < 'a' || value[0] > 'z' {
		return false
	}
	for _, r := range value[1:] {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' {
			continue
		}
		return false
	}
	return true
}

func isComment(line string) bool {
	return strings.HasPrefix(line, "<!--") && strings.HasSuffix(line, "-->")
}

// decodeInline keeps ordinary prose literal. Only the five escapes needed to
// represent protocol-significant values are decoded; unknown escapes survive.
func decodeInline(value string) string {
	if !strings.Contains(value, `\`) {
		return value
	}
	var sb strings.Builder
	for i := 0; i < len(value); i++ {
		if value[i] != '\\' || i+1 >= len(value) {
			sb.WriteByte(value[i])
			continue
		}
		switch value[i+1] {
		case '\\':
			sb.WriteByte('\\')
		case 'n':
			sb.WriteByte('\n')
		case 'r':
			sb.WriteByte('\r')
		case 't':
			sb.WriteByte('\t')
		case '|':
			sb.WriteByte('|')
		default:
			sb.WriteByte('\\')
			sb.WriteByte(value[i+1])
		}
		i++
	}
	return sb.String()
}

// MergeCommitted combines a persisted prefix with a retry response. Identical
// replay is idempotent; a changed record at the same KIND/ID is rejected.
func MergeCommitted(base, continuation []Record) ([]Record, error) {
	merged := make([]Record, 0, len(base)+len(continuation))
	index := make(map[string]string, len(base)+len(continuation))
	for _, record := range base {
		record = record.Deduplicated()
		key := record.Kind + "\x00" + record.ID
		digest := record.Digest()
		if prior, exists := index[key]; exists {
			if prior != digest {
				return nil, fmt.Errorf("conflicting base record %s %s", record.Kind, record.ID)
			}
			continue
		}
		index[key] = digest
		merged = append(merged, record)
	}
	for _, record := range continuation {
		record = record.Deduplicated()
		key := record.Kind + "\x00" + record.ID
		digest := record.Digest()
		if prior, exists := index[key]; exists {
			if prior != digest {
				return nil, fmt.Errorf("retry changed committed record %s %s", record.Kind, record.ID)
			}
			continue
		}
		index[key] = digest
		merged = append(merged, record)
	}
	return merged, nil
}

// MergePrioritized performs retry/session compaction for TOP-K NBMD streams.
// Stable KIND/ID and semantic keys both deduplicate records. Conflicts are
// merged field-by-field: the higher-priority record supplies singleton fields,
// while repeated fields are unioned without duplicate values. Output order is
// deterministic and importance-first, so truncation retains the most valuable
// hard constraints and causal state.
func MergePrioritized(groups ...[]Record) []Record {
	candidates := make([]Record, 0)
	for _, records := range groups {
		for _, record := range records {
			candidates = append(candidates, record.Deduplicated())
		}
	}
	// Sort before clustering so equal-priority merge results do not depend on
	// retry arrival order. Higher priority always supplies singleton fields.
	sort.Slice(candidates, func(i, j int) bool {
		return recordMoreImportant(candidates[i], candidates[j])
	})
	if len(candidates) == 0 {
		return nil
	}

	// Union by both producer identity and semantic content. A bridging retry can
	// connect an old stable ID to a semantic duplicate under a new ID; DSU keeps
	// that entire equivalence class together instead of losing an alias.
	parent := make([]int, len(candidates))
	for i := range parent {
		parent[i] = i
	}
	var find func(int) int
	find = func(value int) int {
		if parent[value] != value {
			parent[value] = find(parent[value])
		}
		return parent[value]
	}
	union := func(a, b int) {
		a, b = find(a), find(b)
		if a == b {
			return
		}
		// The candidates are importance-sorted, so the smaller root is the
		// deterministic representative.
		if a < b {
			parent[b] = a
		} else {
			parent[a] = b
		}
	}
	byID := make(map[string]int, len(candidates))
	bySemantic := make(map[string]int, len(candidates))
	for i, record := range candidates {
		idKey := record.Kind + "\x00" + record.ID
		if previous, exists := byID[idKey]; exists {
			union(i, previous)
		} else {
			byID[idKey] = i
		}
		semanticKey := record.SemanticKey()
		if previous, exists := bySemantic[semanticKey]; exists {
			union(i, previous)
		} else {
			bySemantic[semanticKey] = i
		}
	}

	clustered := make(map[int]Record)
	clusterOrder := make([]int, 0)
	for i, record := range candidates {
		root := find(i)
		if existing, exists := clustered[root]; exists {
			clustered[root] = mergePriorityRecord(existing, record)
			continue
		}
		clustered[root] = record
		clusterOrder = append(clusterOrder, root)
	}
	merged := make([]Record, 0, len(clusterOrder))
	for _, root := range clusterOrder {
		merged = append(merged, clustered[root].Deduplicated())
	}
	sort.Slice(merged, func(i, j int) bool {
		return recordMoreImportant(merged[i], merged[j])
	})
	return merged
}

func recordMoreImportant(a, b Record) bool {
	if a.Priority() != b.Priority() {
		return a.Priority() > b.Priority()
	}
	if a.Kind != b.Kind {
		return a.Kind < b.Kind
	}
	if a.ID != b.ID {
		return a.ID < b.ID
	}
	return a.Digest() < b.Digest()
}

// TopK returns the first k records after prioritized deduplication. k<=0 means
// no limit. This is suitable for bounded context packets.
func TopK(records []Record, k int) []Record {
	ordered := MergePrioritized(records)
	if k > 0 && len(ordered) > k {
		ordered = ordered[:k]
	}
	return ordered
}

func mergePriorityRecord(a, b Record) Record {
	a = a.Deduplicated()
	b = b.Deduplicated()
	high, low := a, b
	if recordMoreImportant(b, a) {
		high, low = b, a
	}
	result := high
	result.Fields = make([]Field, 0, len(high.Fields)+len(low.Fields))
	seen := make(map[string]map[string]bool)
	highKeys := make(map[string]bool)
	inferredRepeated := make(map[string]bool)
	for _, record := range []Record{high, low} {
		values := make(map[string]map[string]struct{})
		for _, field := range record.Fields {
			if values[field.Key] == nil {
				values[field.Key] = make(map[string]struct{})
			}
			values[field.Key][field.Value] = struct{}{}
		}
		for key, distinct := range values {
			if len(distinct) > 1 {
				inferredRepeated[key] = true
			}
		}
	}
	for _, field := range high.Fields {
		highKeys[field.Key] = true
		if seen[field.Key] == nil {
			seen[field.Key] = make(map[string]bool)
		}
		if !seen[field.Key][field.Value] {
			result.Fields = append(result.Fields, field)
			seen[field.Key][field.Value] = true
		}
	}
	for _, field := range low.Fields {
		// Never allow a lower-priority alias to override the winning priority
		// metadata. Unknown fields default to singleton; schema-declared repeated
		// fields are deterministic ordered sets.
		if isPriorityField(field.Key) {
			continue
		}
		if !isRepeatedBlueprintField(field.Key) && !inferredRepeated[field.Key] && highKeys[field.Key] {
			continue
		}
		if seen[field.Key] == nil {
			seen[field.Key] = make(map[string]bool)
		}
		if !seen[field.Key][field.Value] {
			result.Fields = append(result.Fields, field)
			seen[field.Key][field.Value] = true
		}
	}
	return result
}

func isRepeatedBlueprintField(key string) bool {
	switch key {
	case "theme", "conflict", "payoff", "turn", "arc", "fsh", "cause", "effect", "actor", "dep", "exception",
		"themes", "central_conflicts", "non_negotiable_payoffs", "continuity_invariants", "power_and_resource_rules",
		"forbidden_shortcuts", "relation_graph", "character_arc_invariants", "global_timeline", "turning_points",
		"range_checks", "payoff_distribution_checks", "major_turning_points", "character_progressions", "foreshadowing_actions",
		"batch_continuity_checks", "cross_volume_checks":
		return true
	default:
		return false
	}
}
