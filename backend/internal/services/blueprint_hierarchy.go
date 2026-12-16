package services

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
	"go.uber.org/zap"
)

const (
	blueprintContextMarker             = "{{BLUEPRINT_CONTEXT_DIGEST}}"
	blueprintContinuationContextMarker = "{{BLUEPRINT_CONTINUATION_DIGEST}}"
	blueprintHierarchyChunkRunes       = 18_000
	blueprintHierarchyReduceRunes      = 12_000
	blueprintHierarchyVolumeBatchSize  = 2
	blueprintHierarchyPostPlanTokens   = 12_288
)

type blueprintHierarchyRequest struct {
	ProjectID                string
	BlueprintID              string
	RunID                    string
	CreativeBrief            string
	Language                 string
	Contract                 string
	Evidence                 string
	CreationMode             string
	ReferenceCharacterNames  []string
	RequireCanonicalEntities bool
	VolumeCount              int
	FirstChapter             int
	LastChapter              int
}

type blueprintHierarchyCheckpoint struct {
	Version            int      `json:"version"`
	InputHash          string   `json:"input_hash"`
	ContextChunkCount  int      `json:"context_chunk_count"`
	ContextChunkHashes []string `json:"context_chunk_hashes,omitempty"`
	ContextMaps        []string `json:"context_maps"`
	ContextDigest      string   `json:"context_digest,omitempty"`
	ArchitectureParts  []string `json:"architecture_parts,omitempty"`
	Architecture       string   `json:"architecture,omitempty"`
	VolumeBatchCount   int      `json:"volume_batch_count"`
	VolumeBatches      []string `json:"volume_batches"`
	VolumeDigest       string   `json:"volume_digest,omitempty"`
	FinalPayload       string   `json:"final_payload,omitempty"`
}

type blueprintReferenceAnalysis struct {
	RefID          string
	Characters     json.RawMessage
	World          json.RawMessage
	Outline        json.RawMessage
	Glossary       json.RawMessage
	Foreshadowings json.RawMessage
}

func referenceCharacterNamesFromAnalyses(analyses []blueprintReferenceAnalysis) []string {
	names := make([]string, 0, len(analyses)*20)
	for _, analysis := range analyses {
		var characters []struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(analysis.Characters, &characters); err != nil {
			continue
		}
		for _, character := range characters {
			if name := strings.TrimSpace(character.Name); name != "" {
				names = append(names, name)
			}
		}
	}
	return canonicalNamesForHash(names)
}

type blueprintArchitectureStage struct {
	Name string
	Task string
}

type blueprintArchitectureMicrostage struct {
	Name        string
	Task        string
	Target      string
	RecordType  string
	MaxRecords  int
	BatchIndex  int
	BatchCount  int
	VolumeStart int
	VolumeEnd   int
}

var blueprintArchitectureStages = [...]blueprintArchitectureStage{
	{Name: "core", Task: "blueprint_architecture_core"},
	{Name: "world", Task: "blueprint_architecture_world"},
	{Name: "characters", Task: "blueprint_architecture_characters"},
	{Name: "timeline", Task: "blueprint_architecture_timeline"},
	{Name: "foreshadowing", Task: "blueprint_architecture_foreshadowing"},
}

func blueprintArchitectureMicrostages(req blueprintHierarchyRequest) []blueprintArchitectureMicrostage {
	stages := []blueprintArchitectureMicrostage{
		{Name: "core_canonical_entities", Task: "blueprint_architecture_core", Target: "canonical_entities", RecordType: "ROOT", MaxRecords: 1},
		{Name: "core_story_spine_origin", Task: "blueprint_architecture_core", Target: "story_spine_origin", RecordType: "ROOT", MaxRecords: 1},
		{Name: "core_story_spine_escalation", Task: "blueprint_architecture_core", Target: "story_spine_escalation", RecordType: "ROOT", MaxRecords: 1},
		{Name: "core_story_spine_midpoint", Task: "blueprint_architecture_core", Target: "story_spine_midpoint", RecordType: "ROOT", MaxRecords: 1},
		{Name: "core_story_spine_cost", Task: "blueprint_architecture_core", Target: "story_spine_cost", RecordType: "ROOT", MaxRecords: 1},
		{Name: "core_story_spine_aftermath", Task: "blueprint_architecture_core", Target: "story_spine_aftermath", RecordType: "ROOT", MaxRecords: 1},
		{Name: "core_themes", Task: "blueprint_architecture_core", Target: "themes", RecordType: "ROOT", MaxRecords: 1},
		{Name: "core_conflicts", Task: "blueprint_architecture_core", Target: "central_conflicts", RecordType: "ROOT", MaxRecords: 1},
		{Name: "core_ending_logic", Task: "blueprint_architecture_core", Target: "ending_logic", RecordType: "ROOT", MaxRecords: 1},
		{Name: "core_payoffs", Task: "blueprint_architecture_core", Target: "non_negotiable_payoffs", RecordType: "ROOT", MaxRecords: 1},
		{Name: "world_rules", Task: "blueprint_architecture_world", Target: "world_bible", RecordType: "WORLD", MaxRecords: 3},
		{Name: "world_invariants", Task: "blueprint_architecture_world", Target: "continuity_invariants", RecordType: "ROOT", MaxRecords: 1},
		{Name: "world_resources_costs", Task: "blueprint_architecture_world", Target: "power_and_resource_rules", RecordType: "ROOT", MaxRecords: 1},
		{Name: "world_forbidden_shortcuts", Task: "blueprint_architecture_world", Target: "forbidden_shortcuts", RecordType: "ROOT", MaxRecords: 1},
	}
	// A MiMo completion that must commit three dense character records can
	// repeatedly spend its whole budget before emitting transport content.
	// Keep each durable checkpoint to one character; once the 4..12-name
	// canonical whitelist is covered, later slots are skipped deterministically.
	const characterBatches = 12
	for i := 0; i < characterBatches; i++ {
		stages = append(stages, blueprintArchitectureMicrostage{
			Name: fmt.Sprintf("characters_batch_%02d", i+1), Task: "blueprint_architecture_characters",
			Target: "characters", RecordType: "CHARACTER", MaxRecords: 1, BatchIndex: i + 1, BatchCount: characterBatches,
		})
	}
	stages = append(stages,
		blueprintArchitectureMicrostage{Name: "characters_relations", Task: "blueprint_architecture_characters", Target: "relation_graph", RecordType: "ROOT", MaxRecords: 1},
		blueprintArchitectureMicrostage{Name: "characters_invariants", Task: "blueprint_architecture_characters", Target: "character_arc_invariants", RecordType: "ROOT", MaxRecords: 1},
	)
	// Keep volume arcs atomic. MiMo can spend an entire completion budget on
	// reasoning for a multi-volume object without committing any transport
	// payload. One volume per checkpoint bounds both the schema and the recovery
	// cost while the deterministic range normalizer still enforces whole-book
	// continuity across the prefix.
	for volume := 1; volume <= req.VolumeCount; volume++ {
		stages = append(stages, blueprintArchitectureMicrostage{
			Name: fmt.Sprintf("timeline_volume_%02d", volume), Task: "blueprint_architecture_timeline",
			Target: "volume_arcs", RecordType: "VOLUME_ARC", MaxRecords: 1,
			BatchIndex: volume, BatchCount: req.VolumeCount, VolumeStart: volume, VolumeEnd: volume,
		})
	}
	// The global timeline must be derived from committed volume arcs. Generating
	// it first lets approximate chapter anchors survive after deterministic
	// volume boundaries are applied, which makes later outline batches disagree
	// about where a volume starts and ends.
	stages = append(stages,
		blueprintArchitectureMicrostage{Name: "timeline_global", Task: "blueprint_architecture_timeline", Target: "global_timeline", RecordType: "ROOT", MaxRecords: 1},
	)
	// Long-book foreshadowing records are independently useful and independently
	// recoverable. One committed record per stage avoids losing two valid clues
	// when a third record is truncated by the provider. A book shorter than six
	// chapters cannot satisfy the minimum five-chapter payoff distance, so it
	// gets one scene-local ledger record instead of paying for twelve impossible
	// long-term slots.
	foreshadowBatches := 12
	if blueprintHasShortTimelineRange(req) {
		foreshadowBatches = 1
	} else if req.FirstChapter > 0 && req.LastChapter >= req.FirstChapter+5 {
		// Limit the ledger to distinct, feasible planting windows for a short book.
		foreshadowBatches = min(foreshadowBatches, req.LastChapter-req.FirstChapter-4)
	}
	for i := 0; i < foreshadowBatches; i++ {
		stages = append(stages, blueprintArchitectureMicrostage{
			Name: fmt.Sprintf("foreshadowing_batch_%02d", i+1), Task: "blueprint_architecture_foreshadowing",
			Target: "foreshadowing_ledger", RecordType: "ROOT", MaxRecords: 1,
			BatchIndex: i + 1, BatchCount: foreshadowBatches,
		})
	}
	stages = append(stages, blueprintArchitectureMicrostage{
		Name: "foreshadowing_distribution", Task: "blueprint_architecture_foreshadowing",
		Target: "payoff_distribution_checks", RecordType: "ROOT", MaxRecords: 1,
	})
	return stages
}

func blueprintHasShortTimelineRange(req blueprintHierarchyRequest) bool {
	return req.FirstChapter > 0 && req.LastChapter >= req.FirstChapter &&
		req.LastChapter-req.FirstChapter < 5
}

func shouldUseHierarchicalBlueprintGeneration(estimatedChapters, targetWords, volumeCount, evidenceRunes int) bool {
	// Large books require more than a single planning pass even when their
	// already-compressed reference evidence happens to be short.  Conversely,
	// a small book with a large imported bible/reference corpus still needs the
	// map/reduce path to avoid silently truncating that corpus.
	return estimatedChapters >= 400 || targetWords >= 1_000_000 || volumeCount >= 6 || evidenceRunes > 32_000
}

func buildBlueprintHierarchyEvidence(contextSection, continuationSection string, refs []models.ReferenceMaterial, analyses []blueprintReferenceAnalysis) string {
	var sb strings.Builder
	if strings.TrimSpace(contextSection) != "" {
		sb.WriteString("# 项目已有设定与人工确认资产\n")
		sb.WriteString(contextSection)
		sb.WriteString("\n")
	}
	if strings.TrimSpace(continuationSection) != "" {
		sb.WriteString("# 续写衔接证据\n")
		sb.WriteString(continuationSection)
		sb.WriteString("\n")
	}

	analysisByRef := make(map[string]blueprintReferenceAnalysis, len(analyses))
	for _, analysis := range analyses {
		analysisByRef[analysis.RefID] = analysis
	}
	for _, ref := range refs {
		if ref.Status != "completed" {
			continue
		}
		sb.WriteString(fmt.Sprintf("# 参考书《%s》", ref.Title))
		if strings.TrimSpace(ref.Author) != "" {
			sb.WriteString(fmt.Sprintf("（%s）", ref.Author))
		}
		sb.WriteString("\n")
		appendBlueprintEvidenceJSON(&sb, "风格层", ref.StyleLayer)
		appendBlueprintEvidenceJSON(&sb, "叙事层", ref.NarrativeLayer)
		appendBlueprintEvidenceJSON(&sb, "氛围层", ref.AtmosphereLayer)
		appendBlueprintEvidenceJSON(&sb, "迁移约束", ref.MigrationConfig)
		appendBlueprintEvidenceJSON(&sb, "样本文本", ref.SampleTexts)
		if analysis, ok := analysisByRef[ref.ID]; ok {
			appendBlueprintEvidenceJSON(&sb, "深度分析-角色", analysis.Characters)
			appendBlueprintEvidenceJSON(&sb, "深度分析-世界", analysis.World)
			appendBlueprintEvidenceJSON(&sb, "深度分析-情节结构", analysis.Outline)
			appendBlueprintEvidenceJSON(&sb, "深度分析-术语", analysis.Glossary)
			appendBlueprintEvidenceJSON(&sb, "深度分析-伏笔", analysis.Foreshadowings)
		}
		sb.WriteString("\n")
	}
	return strings.TrimSpace(sb.String())
}

func appendBlueprintEvidenceJSON(sb *strings.Builder, label string, raw json.RawMessage) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" || trimmed == "{}" || trimmed == "[]" {
		return
	}
	sb.WriteString("## ")
	sb.WriteString(label)
	sb.WriteString("\n")
	sb.WriteString(trimmed)
	sb.WriteString("\n")
}

func (s *BlueprintService) loadBlueprintReferenceAnalyses(ctx context.Context, projectID string) ([]blueprintReferenceAnalysis, error) {
	rows, err := s.db.Query(ctx,
		`SELECT job.ref_id, COALESCE(job.extracted_characters, '{}'), COALESCE(job.extracted_world, '{}'),
		        COALESCE(job.extracted_outline, '{}'), COALESCE(job.extracted_glossary, '{}'),
		        COALESCE(job.extracted_foreshadowings, '{}')
		 FROM reference_analysis_jobs job
		 JOIN reference_materials r
		   ON r.id=job.ref_id
		  AND r.project_id=job.project_id
		  AND r.analysis_job_id=job.id
		 WHERE job.project_id=$1 AND job.status='completed'
		   AND r.status='completed'
		   AND `+completedReferenceSourcePredicate+`
		 ORDER BY job.updated_at, job.created_at, job.id`, projectID)
	if err != nil {
		return nil, fmt.Errorf("load completed reference analyses: %w", err)
	}
	defer rows.Close()
	latest := make(map[string]blueprintReferenceAnalysis)
	order := make([]string, 0)
	for rows.Next() {
		var item blueprintReferenceAnalysis
		if err := rows.Scan(&item.RefID,
			rawJSONScanner{dst: &item.Characters}, rawJSONScanner{dst: &item.World},
			rawJSONScanner{dst: &item.Outline}, rawJSONScanner{dst: &item.Glossary},
			rawJSONScanner{dst: &item.Foreshadowings}); err != nil {
			return nil, fmt.Errorf("scan completed reference analysis: %w", err)
		}
		if _, exists := latest[item.RefID]; !exists {
			order = append(order, item.RefID)
		}
		latest[item.RefID] = item
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate completed reference analyses: %w", err)
	}
	result := make([]blueprintReferenceAnalysis, 0, len(order))
	for _, refID := range order {
		result = append(result, latest[refID])
	}
	return result, nil
}

func blueprintHierarchyInputHash(req blueprintHierarchyRequest) string {
	return blueprintHierarchyInputHashWithSchema(req, "v9-volume-continuity")
}

func blueprintHierarchyInputHashWithSchema(req blueprintHierarchyRequest, schema string) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s\x00%d\x00%d\x00%d\x00", schema, req.VolumeCount, req.FirstChapter, req.LastChapter)
	if schema == "v6-creative-brief" || schema == "v7-canonical-entities" || schema == "v8-writing-language" || schema == "v9-volume-continuity" {
		_, _ = h.Write([]byte(req.CreativeBrief))
		_, _ = h.Write([]byte{0})
	}
	if schema == "v7-canonical-entities" || schema == "v8-writing-language" || schema == "v9-volume-continuity" {
		_, _ = h.Write([]byte(req.CreationMode))
		_, _ = h.Write([]byte{0})
		for _, name := range canonicalNamesForHash(req.ReferenceCharacterNames) {
			_, _ = h.Write([]byte(strings.TrimSpace(name)))
			_, _ = h.Write([]byte{0})
		}
	}
	if schema == "v8-writing-language" || schema == "v9-volume-continuity" {
		_, _ = h.Write([]byte(normalizeQualityLanguage(req.Language)))
		_, _ = h.Write([]byte{0})
	}
	_, _ = h.Write([]byte(req.Contract))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(req.Evidence))
	return hex.EncodeToString(h.Sum(nil))
}

func (s *BlueprintService) loadBlueprintHierarchyCheckpoint(ctx context.Context, req blueprintHierarchyRequest) (blueprintHierarchyCheckpoint, error) {
	wantHash := blueprintHierarchyInputHash(req)
	// v10 changes the ordering and contracts of timeline microstages. Older
	// architecture can contain valid JSON with contradictory volume handoffs, so
	// only its expensive source-evidence maps are eligible for migration.
	checkpoint := blueprintHierarchyCheckpoint{Version: 10, InputHash: wantHash}
	var raw json.RawMessage
	err := s.db.QueryRow(ctx,
		`SELECT checkpoint FROM blueprint_generation_checkpoints WHERE blueprint_id=$1`, req.BlueprintID).
		Scan(rawJSONScanner{dst: &raw})
	if errors.Is(err, database.ErrNoRows) {
		return checkpoint, nil
	}
	if err != nil {
		return checkpoint, fmt.Errorf("load blueprint hierarchy checkpoint: %w", err)
	}
	var stored blueprintHierarchyCheckpoint
	if err := json.Unmarshal(raw, &stored); err != nil {
		return checkpoint, fmt.Errorf("decode blueprint hierarchy checkpoint: %w", err)
	}
	legacyMapHash := ""
	switch stored.Version {
	case 4, 5:
		legacyMapHash = blueprintHierarchyInputHashWithSchema(req, "v4-microstage")
	case 6:
		legacyMapHash = blueprintHierarchyInputHashWithSchema(req, "v5-story-spine-microstage")
	case 7:
		legacyMapHash = blueprintHierarchyInputHashWithSchema(req, "v6-creative-brief")
	case 8:
		legacyMapHash = blueprintHierarchyInputHashWithSchema(req, "v7-canonical-entities")
	case 9:
		legacyMapHash = blueprintHierarchyInputHashWithSchema(req, "v8-writing-language")
	}
	canMigrateMaps := legacyMapHash != "" && stored.InputHash == legacyMapHash
	if stored.InputHash != wantHash && !canMigrateMaps {
		if stored.Version >= 4 && stored.Version <= checkpoint.Version &&
			len(stored.ContextChunkHashes) >= len(stored.ContextMaps) && len(stored.ContextMaps) > 0 {
			// The assembled prompt can change for a volatile reason while most
			// evidence chunks remain byte-identical. Preserve only the raw map
			// cache and let generateHierarchicalBlueprint validate it against the
			// current per-chunk hashes before reuse. All derived state is cleared.
			checkpoint.ContextChunkCount = stored.ContextChunkCount
			checkpoint.ContextChunkHashes = append([]string(nil), stored.ContextChunkHashes...)
			checkpoint.ContextMaps = append([]string(nil), stored.ContextMaps...)
		}
		return checkpoint, nil
	}
	if canMigrateMaps {
		// Raw map outputs are still valid source observations. Retain them while
		// invalidating every derived artifact affected by the prompt semantics.
		checkpoint.ContextChunkCount = stored.ContextChunkCount
		checkpoint.ContextChunkHashes = append([]string(nil), stored.ContextChunkHashes...)
		checkpoint.ContextMaps = append([]string(nil), stored.ContextMaps...)
		return checkpoint, nil
	}
	if stored.Version != checkpoint.Version {
		return checkpoint, nil
	}
	return stored, nil
}

func (s *BlueprintService) saveBlueprintHierarchyCheckpoint(ctx context.Context, req blueprintHierarchyRequest, phase string, checkpoint blueprintHierarchyCheckpoint) error {
	raw, err := json.Marshal(checkpoint)
	if err != nil {
		return fmt.Errorf("encode blueprint hierarchy checkpoint: %w", err)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin blueprint hierarchy checkpoint: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockOperationTaskLease(ctx, tx, req.ProjectID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO blueprint_generation_checkpoints
		     (id, blueprint_id, project_id, run_id, input_hash, phase, checkpoint, created_at, updated_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,NOW(),NOW())
		 ON CONFLICT (blueprint_id) DO UPDATE SET
		     project_id=EXCLUDED.project_id, run_id=EXCLUDED.run_id,
		     input_hash=EXCLUDED.input_hash, phase=EXCLUDED.phase,
		     checkpoint=EXCLUDED.checkpoint, updated_at=NOW()`,
		uuid.New().String(), req.BlueprintID, req.ProjectID, req.RunID,
		checkpoint.InputHash, phase, raw); err != nil {
		return fmt.Errorf("save blueprint hierarchy checkpoint: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit blueprint hierarchy checkpoint: %w", err)
	}
	return nil
}

func (s *BlueprintService) saveValidatedBlueprintHierarchyOutput(ctx context.Context, req blueprintHierarchyRequest, content string) error {
	checkpoint, err := s.loadBlueprintHierarchyCheckpoint(ctx, req)
	if err != nil {
		return err
	}
	checkpoint.FinalPayload = content
	return s.saveBlueprintHierarchyCheckpoint(ctx, req, "validated", checkpoint)
}

func (s *BlueprintService) generateHierarchicalBlueprint(ctx context.Context, req blueprintHierarchyRequest, logger *zap.Logger) (string, error) {
	checkpoint, err := s.loadBlueprintHierarchyCheckpoint(ctx, req)
	if err != nil {
		return "", err
	}
	chunks := splitIntoChunks(req.Evidence, blueprintHierarchyChunkRunes)
	if len(chunks) == 0 {
		chunks = []string{"（没有额外参考证据；仅依据项目合同规划。）"}
	}
	chunkHashes := make([]string, len(chunks))
	for i, chunk := range chunks {
		sum := sha256.Sum256([]byte(strings.TrimSpace(chunk)))
		chunkHashes[i] = hex.EncodeToString(sum[:])
	}
	checkpoint.ContextMaps = reuseBlueprintContextMapsByHash(
		checkpoint.ContextMaps, checkpoint.ContextChunkHashes, chunkHashes)
	checkpoint.ContextChunkHashes = append([]string(nil), chunkHashes...)
	checkpoint.ContextChunkCount = len(chunks)
	reusedMaps := 0
	for _, mapped := range checkpoint.ContextMaps {
		if strings.TrimSpace(mapped) != "" {
			reusedMaps++
		}
	}
	logger.Info("blueprint hierarchy: mapping evidence",
		zap.Int("chunks", len(chunks)),
		zap.Int("reused", reusedMaps),
		zap.Int("pending", len(chunks)-reusedMaps))
	for i := range chunks {
		if strings.TrimSpace(checkpoint.ContextMaps[i]) != "" {
			continue
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		// Mapping is a transport compression step, not a creative decision. The
		// real MiMo relay repeatedly spent its entire stream on private reasoning
		// here and returned no JSON. Preserve the source block losslessly in a
		// deterministic envelope; architecture stages still perform the semantic
		// synthesis through MiMo with bounded prompts and durable checkpoints.
		mappedBytes, err := json.Marshal(map[string]interface{}{
			"mapping_method": "deterministic_lossless",
			"source_chunk":   i + 1,
			"source_chunks":  len(chunks),
			"fallback_evidence": prioritizeBlueprintEvidenceText(
				chunks[i], blueprintHierarchyChunkRunes,
			),
			"provenance": []string{fmt.Sprintf("evidence_chunk_%d_of_%d", i+1, len(chunks))},
		})
		if err != nil {
			return "", fmt.Errorf("encode deterministic blueprint context map %d: %w", i+1, err)
		}
		mapped := string(mappedBytes)
		checkpoint.ContextMaps[i] = mapped
		if err := s.saveBlueprintHierarchyCheckpoint(ctx, req, "context_map", checkpoint); err != nil {
			return "", err
		}
	}

	if checkpoint.ContextDigest == "" {
		digest, err := s.reduceBlueprintContextMaps(ctx, req.ProjectID, checkpoint.ContextMaps)
		if err != nil {
			return "", err
		}
		checkpoint.ContextDigest = digest
		if err := s.saveBlueprintHierarchyCheckpoint(ctx, req, "context_reduce", checkpoint); err != nil {
			return "", err
		}
	}

	if checkpoint.Architecture != "" {
		if err := validateBlueprintArchitectureCompleteForRequest(checkpoint.Architecture, req); err != nil {
			checkpoint.Architecture = ""
			checkpoint.VolumeBatches = nil
			checkpoint.VolumeDigest = ""
			checkpoint.FinalPayload = ""
		}
	}
	if checkpoint.Architecture == "" {
		architectureContract := strings.ReplaceAll(req.Contract, blueprintContextMarker,
			"（分块证据摘要在本阶段的独立字段中提供）")
		architectureContract = strings.ReplaceAll(architectureContract, blueprintContinuationContextMarker,
			"（续写末状态已纳入分块证据摘要）")
		checkpoint, err = s.generateBlueprintArchitectureParts(ctx, req, architectureContract, checkpoint, logger)
		if err != nil {
			return "", fmt.Errorf("generate blueprint architecture: %w", err)
		}
		checkpoint.Architecture, err = mergeBlueprintArchitectureParts(checkpoint.ArchitectureParts)
		if err != nil {
			return "", fmt.Errorf("merge blueprint architecture: %w", err)
		}
		if err := s.saveBlueprintHierarchyCheckpoint(ctx, req, "architecture_merge", checkpoint); err != nil {
			return "", err
		}
	}

	ranges, err := plannedBlueprintVolumeRangesFromArchitecture(
		checkpoint.Architecture, req.VolumeCount, req.FirstChapter, req.LastChapter)
	if err != nil {
		return "", err
	}
	batches := batchBlueprintVolumeRanges(ranges, blueprintHierarchyVolumeBatchSize)
	checkpoint.VolumeBatchCount = len(batches)
	if len(checkpoint.VolumeBatches) > len(batches) {
		checkpoint.VolumeBatches = checkpoint.VolumeBatches[:len(batches)]
	}
	// A previous worker may have persisted a syntactically valid but semantically
	// incomplete batch.  Do not let its position alone make the retry skip it:
	// validate every durable prefix item and resume at the first bad one.
	validBatches := validBlueprintVolumeBatchPrefix(checkpoint.VolumeBatches, batches)
	if validBatches < len(checkpoint.VolumeBatches) {
		checkpoint.VolumeBatches = checkpoint.VolumeBatches[:validBatches]
		checkpoint.VolumeDigest = ""
		checkpoint.FinalPayload = ""
	}
	logger.Info("blueprint hierarchy: generating volume batches",
		zap.Int("batches", len(batches)), zap.Int("resuming_from", len(checkpoint.VolumeBatches)))
	for i := len(checkpoint.VolumeBatches); i < len(batches); i++ {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		// The architecture microstages already made and validated every narrative
		// volume decision. Re-asking the provider to translate the same fields into
		// another envelope adds no creative information and proved unreliable on
		// the real relay. Normalize that durable architecture deterministically.
		batchResult, err := deterministicBlueprintVolumeBatchFromArchitecture(
			checkpoint.Architecture, batches[i],
		)
		if err == nil {
			err = validateBlueprintVolumeBatch(batchResult, batches[i])
		}
		if err != nil {
			return "", fmt.Errorf("normalize blueprint volume batch %d/%d from architecture: %w", i+1, len(batches), err)
		}
		checkpoint.VolumeBatches = append(checkpoint.VolumeBatches, batchResult)
		if err := s.saveBlueprintHierarchyCheckpoint(ctx, req, "volume_batches", checkpoint); err != nil {
			return "", err
		}
	}
	if checkpoint.VolumeDigest == "" {
		checkpoint.VolumeDigest, err = s.reduceBlueprintVolumeBatches(ctx, req.ProjectID, checkpoint.VolumeBatches)
		if err != nil {
			return "", err
		}
		if err := s.saveBlueprintHierarchyCheckpoint(ctx, req, "volume_reduce", checkpoint); err != nil {
			return "", err
		}
	}

	if checkpoint.FinalPayload == "" {
		checkpoint.FinalPayload, err = synthesizeBlueprintFinalPayloadDeterministically(
			req, checkpoint.Architecture, checkpoint.VolumeBatches,
		)
		if err != nil {
			return "", fmt.Errorf("synthesize hierarchical blueprint deterministically: %w", err)
		}
		if err := validateHierarchicalBlueprintFinalPayload(checkpoint.FinalPayload, req); err != nil {
			return "", fmt.Errorf("validate deterministic hierarchical blueprint: %w", err)
		}
		if err := s.saveBlueprintHierarchyCheckpoint(ctx, req, "synthesis", checkpoint); err != nil {
			return "", err
		}
	}
	return checkpoint.FinalPayload, nil
}

func reuseBlueprintContextMapsByHash(storedMaps, storedHashes, currentHashes []string) []string {
	reused := make([]string, len(currentHashes))
	if len(storedMaps) == 0 || len(storedHashes) == 0 || len(currentHashes) == 0 {
		return reused
	}
	byHash := make(map[string]string, min(len(storedMaps), len(storedHashes)))
	for i := 0; i < len(storedMaps) && i < len(storedHashes); i++ {
		hash := strings.TrimSpace(storedHashes[i])
		mapped := strings.TrimSpace(storedMaps[i])
		if hash == "" || mapped == "" {
			continue
		}
		if _, exists := byHash[hash]; !exists {
			byHash[hash] = mapped
		}
	}
	for i, hash := range currentHashes {
		if mapped, ok := byHash[strings.TrimSpace(hash)]; ok {
			reused[i] = mapped
		}
	}
	return reused
}
