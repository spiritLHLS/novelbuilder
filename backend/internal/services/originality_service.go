package services

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/workflow"
	"go.uber.org/zap"
)

// OriginalityService runs async originality audits and plot-divergence checks.
// It calls the Python sidecar /metrics endpoint for AI-probability scoring and
// stores results in the originality_audits table.
type OriginalityService struct {
	db         *database.DB
	sidecarURL string
	httpClient *http.Client
	logger     *zap.Logger
}

func NewOriginalityService(db *database.DB, sidecarURL string, logger *zap.Logger) *OriginalityService {
	return &OriginalityService{
		db:         db,
		sidecarURL: sidecarURL,
		httpClient: &http.Client{Timeout: 30 * time.Second},
		logger:     logger,
	}
}

// metricsRequest body for the Python sidecar /metrics endpoint.
type metricsRequest struct {
	Text string `json:"text"`
}

// metricsResponse captures ai_probability + burst + perplexity from the sidecar.
type metricsResponse struct {
	Perplexity    float64 `json:"perplexity"`
	Burstiness    float64 `json:"burstiness"`
	AIProbability float64 `json:"ai_probability"`
	Verdict       string  `json:"verdict"`
}

// OriginalityAuditResult holds the final audit outcome.
type OriginalityAuditResult struct {
	SemanticSimilarity float64  `json:"semantic_similarity"`
	EventGraphDistance float64  `json:"event_graph_distance"`
	RoleOverlap        float64  `json:"role_overlap"`
	SuspiciousSegments []string `json:"suspicious_segments"`
	AIScore            float64  `json:"ai_score"`
	OriginalityScore   float64  `json:"originality_score"`
	Pass               bool     `json:"pass"`
}

// AuditChapter runs the full originality audit for a chapter:
//  1. Calls Python sidecar /metrics for AI-probability
//  2. Writes to originality_audits table
//  3. Updates chapters.originality_score
//
// This is designed to be called in a goroutine after chapter save.
func (s *OriginalityService) AuditChapter(ctx context.Context, chapterID, projectID, content string) (*OriginalityAuditResult, error) {
	result := &OriginalityAuditResult{
		SemanticSimilarity: 0,
		EventGraphDistance: 1,
		RoleOverlap:        0,
		SuspiciousSegments: []string{},
		Pass:               true,
	}

	chapterNum := 0
	chapterVersion := 1
	var storedContent, storedProjectID string
	if err := s.db.QueryRow(ctx,
		`SELECT chapter_num, version, content, project_id FROM chapters WHERE id = $1`, chapterID).
		Scan(&chapterNum, &chapterVersion, &storedContent, &storedProjectID); err != nil {
		return nil, fmt.Errorf("resolve chapter for originality audit: %w", err)
	}
	if storedProjectID != projectID || storedContent != content {
		return nil, workflow.ErrOptimisticLock
	}
	if err := checkOperationTaskLease(ctx, s.db, projectID); err != nil {
		return nil, err
	}

	// Pull recent chapter bodies in one query (no N+1).
	prevTexts, prevErr := s.loadRecentChapterTexts(ctx, projectID, chapterID, 32)
	if prevErr != nil {
		return nil, fmt.Errorf("load recent chapters for originality: %w", prevErr)
	}
	referenceTexts, referenceErr := s.loadReferenceComparisonTexts(ctx, projectID, 24)
	if referenceErr != nil {
		return nil, fmt.Errorf("load reference samples for originality: %w", referenceErr)
	}
	comparisonTexts := make([]string, 0, len(prevTexts)+len(referenceTexts))
	comparisonTexts = append(comparisonTexts, prevTexts...)
	comparisonTexts = append(comparisonTexts, referenceTexts...)
	if len(comparisonTexts) > 0 {
		result.SemanticSimilarity = calcMaxShingleSimilarity(content, comparisonTexts)
		result.SuspiciousSegments = detectSuspiciousSegments(content, comparisonTexts, 6)
	}

	roleOverlap, roleErr := s.computeRoleOverlap(ctx, projectID, content, prevTexts)
	if roleErr != nil {
		return nil, fmt.Errorf("compute role overlap: %w", roleErr)
	}
	result.RoleOverlap = roleOverlap

	if chapterNum > 0 {
		divergence, _, divergenceErr := s.CheckPlotDivergence(ctx, projectID, chapterNum)
		if divergenceErr != nil {
			return nil, fmt.Errorf("plot divergence check: %w", divergenceErr)
		}
		result.EventGraphDistance = divergence
	}

	// ── Step 1: Call Python sidecar /metrics ──────────────────────────────────
	metricsResult, err := s.callMetrics(ctx, content)
	if err != nil {
		return nil, fmt.Errorf("originality metrics: %w", err)
	}
	result.AIScore = metricsResult.AIProbability

	// Originality measures copying and structural divergence. AI style is an
	// independent hard gate in the four-role review and the 33-dimension audit;
	// mixing the sidecar's intentionally coarse AI heuristic here double-counts
	// style and creates an artificial score ceiling for genuinely dissimilar
	// prose. Keep AIScore as audit evidence, but derive originality only from
	// reference similarity, event-graph distance, and role overlap.
	novelty := calculateOriginalityScore(
		result.SemanticSimilarity, result.EventGraphDistance, result.RoleOverlap,
	)
	result.OriginalityScore = novelty

	// Fail only when multiple signals are clearly risky.
	result.Pass = !(result.AIScore > 0.7 && result.SemanticSimilarity > 0.82)
	if novelty < 0.32 {
		result.Pass = false
	}

	// Persist all derived originality state in one short transaction. The
	// expensive metrics and similarity work above deliberately runs before it.
	suspiciousJSON, err := json.Marshal(result.SuspiciousSegments)
	if err != nil {
		return nil, fmt.Errorf("encode originality suspicious segments: %w", err)
	}
	auditID := uuid.New().String()
	nodes := buildSnapshotNodes(content)
	var nodesJSON, edgesJSON json.RawMessage
	if len(nodes) > 0 {
		nodesJSON, err = json.Marshal(nodes)
		if err != nil {
			return nil, fmt.Errorf("encode originality snapshot nodes: %w", err)
		}
		edgesJSON, err = json.Marshal([]map[string]any{})
		if err != nil {
			return nil, fmt.Errorf("encode originality snapshot edges: %w", err)
		}
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin originality transaction: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockOperationTaskLease(ctx, tx, projectID); err != nil {
		return nil, err
	}

	_, dbErr := tx.Exec(ctx,
		`INSERT INTO originality_audits
			 (id, chapter_id, chapter_version, semantic_similarity, event_graph_distance, role_overlap,
			  ai_score, suspicious_segments, pass, created_at)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, NOW())
			 ON CONFLICT (chapter_id, chapter_version) DO UPDATE SET
			   semantic_similarity = EXCLUDED.semantic_similarity,
			   event_graph_distance = EXCLUDED.event_graph_distance,
			   role_overlap = EXCLUDED.role_overlap,
			   ai_score = EXCLUDED.ai_score,
			   suspicious_segments = EXCLUDED.suspicious_segments,
			   pass = EXCLUDED.pass,
			   created_at = NOW()`,
		auditID, chapterID, chapterVersion,
		result.SemanticSimilarity, result.EventGraphDistance, result.RoleOverlap,
		result.AIScore, suspiciousJSON, result.Pass)
	if dbErr != nil {
		return nil, fmt.Errorf("insert originality audit: %w", dbErr)
	}

	// Higher score means more original.
	score := novelty
	updated, err := tx.Exec(ctx,
		`UPDATE chapters SET originality_score = $1, updated_at = NOW()
		 WHERE id = $2 AND version = $3`,
		score, chapterID, chapterVersion)
	if err != nil {
		return nil, fmt.Errorf("update chapter originality score: %w", err)
	}
	if updated.RowsAffected() == 0 {
		return nil, workflow.ErrOptimisticLock
	}

	// Save a lightweight plot snapshot for subsequent divergence checks.
	if len(nodesJSON) > 0 {
		if _, err := tx.Exec(ctx,
			`INSERT INTO plot_graph_snapshots
			 (id, project_id, chapter_id, chapter_version, graph_type, nodes, edges, created_at)
			 VALUES ($1, $2, $3, $4, 'chapter_event', $5, $6, NOW())
			 ON CONFLICT (chapter_id, chapter_version) DO UPDATE SET
			   nodes = EXCLUDED.nodes,
			   edges = EXCLUDED.edges,
			   created_at = NOW()`,
			uuid.New().String(), projectID, chapterID, chapterVersion, nodesJSON, edgesJSON); err != nil {
			return nil, fmt.Errorf("save plot snapshot: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit originality transaction: %w", err)
	}

	s.logger.Info("originality audit completed",
		zap.String("chapter_id", chapterID),
		zap.Float64("ai_score", result.AIScore),
		zap.Bool("pass", result.Pass))

	return result, nil
}

func calculateOriginalityScore(semanticSimilarity, eventGraphDistance, roleOverlap float64) float64 {
	return clamp01(
		(1.0-clamp01(semanticSimilarity))*0.60 +
			clamp01(eventGraphDistance)*0.30 +
			(1.0-clamp01(roleOverlap))*0.10,
	)
}

// callMetrics calls the Python sidecar /metrics endpoint.
func (s *OriginalityService) callMetrics(ctx context.Context, text string) (*metricsResponse, error) {
	body, err := json.Marshal(metricsRequest{Text: text})
	if err != nil {
		return nil, fmt.Errorf("encode metrics request: %w", err)
	}
	raw, err := doRetriableJSONRequest(ctx, s.httpClient, s.logger, "POST /metrics", func(ctx context.Context) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.sidecarURL+"/metrics", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		return req, nil
	})
	if err != nil {
		return nil, fmt.Errorf("sidecar /metrics unreachable: %w", err)
	}

	var mr metricsResponse
	if err := json.Unmarshal(raw, &mr); err != nil {
		return nil, fmt.Errorf("decode metrics response: %w", err)
	}
	return &mr, nil
}

// CheckPlotDivergence evaluates whether the candidate chapter's outline node
// diverges sufficiently from the reference plot graph already stored.
// Returns (divergence_score 0–1, is_divergent_enough, error).
// A divergence_score ≥ 0.35 is considered sufficient novelty.
func (s *OriginalityService) CheckPlotDivergence(ctx context.Context, projectID string, chapterNum int) (float64, bool, error) {
	// Compare with the nearest prior chapter, never with an older draft of the
	// current chapter. The latter would incorrectly punish a legitimate rewrite.
	var nodesJSON, edgesJSON json.RawMessage
	err := s.db.QueryRow(ctx,
		`SELECT snapshot.nodes, snapshot.edges
		 FROM plot_graph_snapshots snapshot
		 JOIN chapters chapter ON chapter.id=snapshot.chapter_id
		 WHERE snapshot.project_id=$1 AND chapter.chapter_num<$2 AND chapter.status<>'rejected'
		 ORDER BY chapter.chapter_num DESC, snapshot.chapter_version DESC
		 LIMIT 1`, projectID, chapterNum).Scan(
		rawJSONScanner{dst: &nodesJSON}, rawJSONScanner{dst: &edgesJSON})
	if err != nil {
		if errors.Is(err, database.ErrNoRows) {
			// No snapshot yet – treat as fully divergent (first chapter).
			return 1.0, true, nil
		}
		return 0, false, fmt.Errorf("load previous plot snapshot: %w", err)
	}

	var snapshotNodes []map[string]any
	if err := json.Unmarshal(nodesJSON, &snapshotNodes); err != nil {
		return 0, false, fmt.Errorf("decode previous plot snapshot: %w", err)
	}
	prevSet := make(map[string]struct{}, len(snapshotNodes))
	for _, n := range snapshotNodes {
		label := normalizeToken(fmt.Sprint(n["label"]))
		if label != "" {
			prevSet[label] = struct{}{}
		}
	}

	var content string
	err = s.db.QueryRow(ctx,
		`SELECT content FROM chapters WHERE project_id = $1 AND chapter_num = $2 LIMIT 1`,
		projectID, chapterNum).Scan(&content)
	if err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return 0, false, fmt.Errorf("chapter %d was not found", chapterNum)
		}
		return 0, false, fmt.Errorf("load chapter for plot divergence: %w", err)
	}

	currentNodes := buildSnapshotNodes(content)
	curSet := make(map[string]struct{}, len(currentNodes))
	for _, n := range currentNodes {
		label := normalizeToken(fmt.Sprint(n["label"]))
		if label != "" {
			curSet[label] = struct{}{}
		}
	}

	if len(prevSet) == 0 || len(curSet) == 0 {
		return 1.0, true, nil
	}
	overlap := jaccardSet(prevSet, curSet)
	divergence := clamp01(1.0 - overlap)
	return divergence, divergence >= 0.35, nil
}

// SavePlotSnapshot stores the event graph for the given chapter.
func (s *OriginalityService) SavePlotSnapshot(ctx context.Context, projectID, chapterID string, nodes, edges interface{}) error {
	nodesJSON, err := json.Marshal(nodes)
	if err != nil {
		return fmt.Errorf("encode plot snapshot nodes: %w", err)
	}
	edgesJSON, err := json.Marshal(edges)
	if err != nil {
		return fmt.Errorf("encode plot snapshot edges: %w", err)
	}
	chapterVersion := 1
	if err := s.db.QueryRow(ctx, `SELECT version FROM chapters WHERE id = $1`, chapterID).Scan(&chapterVersion); err != nil {
		return fmt.Errorf("resolve chapter version: %w", err)
	}
	snapshotID := uuid.New().String()
	_, err = s.db.Exec(ctx,
		`INSERT INTO plot_graph_snapshots
		 (id, project_id, chapter_id, chapter_version, graph_type, nodes, edges, created_at)
		 VALUES ($1, $2, $3, $4, 'chapter_event', $5, $6, NOW())
		 ON CONFLICT (chapter_id, chapter_version) DO UPDATE SET
		   nodes = EXCLUDED.nodes,
		   edges = EXCLUDED.edges,
		   created_at = NOW()`,
		snapshotID, projectID, chapterID, chapterVersion, nodesJSON, edgesJSON)
	return err
}

func (s *OriginalityService) loadRecentChapterTexts(ctx context.Context, projectID, chapterID string, limit int) ([]string, error) {
	if limit <= 0 {
		limit = 5
	}
	rows, err := s.db.Query(ctx,
		`SELECT other.content
		 FROM chapters other
		 JOIN chapters current ON current.id=$2
		 WHERE other.project_id=$1 AND other.id<>current.id AND other.status<>'rejected'
		 ORDER BY ABS(other.chapter_num-current.chapter_num), other.chapter_num DESC
		 LIMIT $3`,
		projectID, chapterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]string, 0, limit)
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return nil, err
		}
		if t != "" {
			out = append(out, t)
		}
	}
	return out, rows.Err()
}

func (s *OriginalityService) loadReferenceComparisonTexts(ctx context.Context, projectID string, limit int) ([]string, error) {
	if limit <= 0 {
		limit = 24
	}
	rows, err := s.db.Query(ctx,
		`SELECT COALESCE(sample_texts, '{}')
		 FROM reference_materials r
		 WHERE r.project_id=$1 AND r.status='completed'
		   AND `+completedReferenceSourcePredicate+`
		 ORDER BY r.created_at DESC LIMIT 5`, projectID)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, limit)
	for rows.Next() {
		var raw json.RawMessage
		if err := rows.Scan(rawJSONScanner{dst: &raw}); err != nil {
			rows.Close()
			return nil, err
		}
		for _, sample := range decodePromptReferenceSamples(raw) {
			sample = strings.TrimSpace(sample)
			if sample != "" && len(out) < limit {
				out = append(out, truncateRunes(sample, 4_000))
			}
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if len(out) > 0 {
		return out, nil
	}

	// Imported bundles may have chapter bodies but no prebuilt sample cache.
	// Compare against bounded beginning/end excerpts without scanning the book.
	fallbackRows, err := s.db.Query(ctx,
		`SELECT chapter.content
		 FROM reference_book_chapters chapter
		 JOIN reference_materials r ON r.id=chapter.ref_id
		 WHERE r.project_id=$1 AND r.status='completed'
		   AND `+completedReferenceSourcePredicate+`
		   AND NOT chapter.is_deleted AND chapter.content<>''
		   AND (chapter.chapter_no<=6
		        OR (r.fetch_total>0 AND chapter.chapter_no>r.fetch_total-6))
		 ORDER BY chapter.ref_id, chapter.chapter_no
		 LIMIT $2`, projectID, limit)
	if err != nil {
		return nil, err
	}
	defer fallbackRows.Close()
	for fallbackRows.Next() {
		var content string
		if err := fallbackRows.Scan(&content); err != nil {
			return nil, err
		}
		if strings.TrimSpace(content) != "" {
			out = append(out, truncateRunes(content, 4_000))
		}
	}
	return out, fallbackRows.Err()
}

func (s *OriginalityService) computeRoleOverlap(ctx context.Context, projectID, current string, previous []string) (float64, error) {
	rows, err := s.db.Query(ctx,
		`SELECT character.name, COALESCE(character.profile,'{}'),
		        COALESCE(project.creation_mode,'prompt_only')
		 FROM characters character
		 JOIN projects project ON project.id=character.project_id
		 WHERE character.project_id=$1`, projectID)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	names := make([]string, 0, 16)
	for rows.Next() {
		var n, creationMode string
		var profile json.RawMessage
		if err := rows.Scan(&n, rawJSONScanner{dst: &profile}, &creationMode); err != nil {
			return 0, err
		}
		if !creationModeImportsReferenceCharacters(creationMode) && characterImportedFromReference(profile) {
			continue
		}
		n = strings.TrimSpace(n)
		if n != "" {
			names = append(names, n)
		}
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(names) == 0 {
		return 0, nil
	}

	currentSet := make(map[string]struct{})
	prevSet := make(map[string]struct{})
	for _, name := range names {
		if strings.Contains(current, name) {
			currentSet[name] = struct{}{}
		}
		for _, t := range previous {
			if strings.Contains(t, name) {
				prevSet[name] = struct{}{}
				break
			}
		}
	}
	if len(currentSet) == 0 && len(prevSet) == 0 {
		return 0, nil
	}
	return jaccardSet(prevSet, currentSet), nil
}

func calcMaxShingleSimilarity(current string, previous []string) float64 {
	curSet := makeShingles(normalizeText(current), 5)
	if len(curSet) == 0 {
		return 0
	}
	maxSim := 0.0
	for _, t := range previous {
		prevSet := makeShingles(normalizeText(t), 5)
		sim := jaccardSet(curSet, prevSet)
		if sim > maxSim {
			maxSim = sim
		}
	}
	return math.Round(maxSim*1000) / 1000
}

func detectSuspiciousSegments(current string, previous []string, capN int) []string {
	if capN <= 0 {
		capN = 5
	}
	joined := strings.Join(previous, "\n")
	parts := splitSentences(current)
	out := make([]string, 0, capN)
	seen := map[string]struct{}{}
	for _, p := range parts {
		norm := strings.TrimSpace(p)
		if utf8.RuneCountInString(norm) < 24 {
			continue
		}
		if strings.Contains(joined, norm) {
			if _, ok := seen[norm]; !ok {
				seen[norm] = struct{}{}
				out = append(out, norm)
				if len(out) >= capN {
					break
				}
			}
		}
	}
	return out
}

func buildSnapshotNodes(content string) []map[string]any {
	tokens := extractTopTokens(content, 20)
	nodes := make([]map[string]any, 0, len(tokens))
	for _, t := range tokens {
		nodes = append(nodes, map[string]any{
			"label": t,
		})
	}
	return nodes
}

func splitSentences(text string) []string {
	re := regexp.MustCompile(`[。！？!?；;\n]+`)
	parts := re.Split(text, -1)
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func extractTopTokens(text string, limit int) []string {
	if limit <= 0 {
		limit = 20
	}
	re := regexp.MustCompile(`[\p{Han}\p{L}\p{N}]{2,12}`)
	matches := re.FindAllString(strings.ToLower(text), -1)
	if len(matches) == 0 {
		return nil
	}
	stop := map[string]struct{}{
		"我们": {}, "你们": {}, "他们": {}, "这个": {}, "那个": {}, "什么": {},
		"然后": {}, "于是": {}, "自己": {}, "已经": {}, "因为": {}, "所以": {},
		"就是": {}, "不是": {}, "但是": {}, "如果": {}, "还是": {}, "以及": {},
	}
	counts := map[string]int{}
	for _, m := range matches {
		t := normalizeToken(m)
		if t == "" {
			continue
		}
		if _, ok := stop[t]; ok {
			continue
		}
		counts[t]++
	}
	type kv struct {
		k string
		v int
	}
	items := make([]kv, 0, len(counts))
	for k, v := range counts {
		items = append(items, kv{k: k, v: v})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].v == items[j].v {
			return items[i].k < items[j].k
		}
		return items[i].v > items[j].v
	})
	if len(items) > limit {
		items = items[:limit]
	}
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, it.k)
	}
	return out
}

func normalizeText(s string) string {
	re := regexp.MustCompile(`[\s\p{P}]+`)
	return re.ReplaceAllString(strings.ToLower(s), "")
}

func normalizeToken(s string) string {
	s = strings.TrimSpace(strings.ToLower(s))
	if utf8.RuneCountInString(s) < 2 {
		return ""
	}
	return s
}

func makeShingles(s string, n int) map[string]struct{} {
	if n < 2 {
		n = 2
	}
	r := []rune(s)
	if len(r) < n {
		return map[string]struct{}{}
	}
	out := make(map[string]struct{}, len(r)-n+1)
	for i := 0; i+n <= len(r); i++ {
		out[string(r[i:i+n])] = struct{}{}
	}
	return out
}

func jaccardSet(a, b map[string]struct{}) float64 {
	if len(a) == 0 && len(b) == 0 {
		return 0
	}
	inter := 0
	for k := range a {
		if _, ok := b[k]; ok {
			inter++
		}
	}
	union := len(a) + len(b) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}
