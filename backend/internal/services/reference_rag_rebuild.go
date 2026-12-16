package services

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	mathrand "math/rand"
	"strings"

	"github.com/novelbuilder/backend/internal/database"
)

const (
	ragRebuildBatchSize    = 500
	ragRebuildReadPageSize = 64
)

type ragReferenceChapterRecord struct {
	RefID           string
	ContentRevision string
	ChapterNo       int
	ChapterID       string
	Title           string
	Content         string
}

type ragReferenceSampleRecord struct {
	RefID           string
	ContentRevision string
	Samples         []byte
}

type ragWorldBibleRecord struct {
	ID      string
	Content string
}

type ragCharacterRecord struct {
	ID      string
	Name    string
	Profile string
}

type ragChapterSummaryRecord struct {
	ID         string
	ChapterNum int
	Summary    string
	Version    int
}

// The rebuild never holds a database cursor while embedding or writing a
// vector batch.  Keyset pages keep the read side bounded without introducing
// one query per source record.
func (s *ReferenceService) loadRAGReferenceChapterPage(
	ctx context.Context,
	projectID, afterRefID string,
	afterChapterNo int,
	afterChapterID string,
) ([]ragReferenceChapterRecord, error) {
	rows, err := s.db.Query(ctx,
		`SELECT c.ref_id::text, r.content_revision, c.chapter_no, c.id::text, c.title, c.content
		 FROM reference_book_chapters c
		 JOIN reference_materials r ON r.id = c.ref_id
		 WHERE r.project_id = $1
		   AND r.status = 'completed'
		   AND `+completedReferenceSourcePredicate+`
		   AND NOT c.is_deleted
		   AND c.content <> ''
		   AND ($2 = '' OR c.ref_id::text > $2
		        OR (c.ref_id::text = $2 AND (c.chapter_no > $3
		            OR (c.chapter_no = $3 AND c.id::text > $4))))
		 ORDER BY c.ref_id, c.chapter_no, c.id
		 LIMIT $5`,
		projectID, afterRefID, afterChapterNo, afterChapterID, ragRebuildReadPageSize)
	if err != nil {
		return nil, fmt.Errorf("load reference chapter rebuild page: %w", err)
	}
	defer rows.Close()

	page := make([]ragReferenceChapterRecord, 0, ragRebuildReadPageSize)
	for rows.Next() {
		var record ragReferenceChapterRecord
		if err := rows.Scan(&record.RefID, &record.ContentRevision, &record.ChapterNo, &record.ChapterID, &record.Title, &record.Content); err != nil {
			return nil, fmt.Errorf("scan reference chapter rebuild page: %w", err)
		}
		page = append(page, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate reference chapter rebuild page: %w", err)
	}
	return page, nil
}

// loadRAGReferenceSamplePage keeps reference sample payloads out of the
// long-lived rebuild state. A project can hold many imported books, so retaining
// every sample blob until the final embedding pass would make memory grow with
// the entire library instead of one keyset page.
func (s *ReferenceService) loadRAGReferenceSamplePage(
	ctx context.Context,
	projectID, afterRefID string,
) ([]ragReferenceSampleRecord, error) {
	rows, err := s.db.Query(ctx,
		`SELECT r.id::text, r.content_revision, COALESCE(r.sample_texts, '{}')
		 FROM reference_materials r
		 WHERE r.project_id=$1 AND r.status='completed'
		   AND `+completedReferenceSourcePredicate+`
		   AND ($2='' OR r.id::text > $2)
		 ORDER BY r.id::text
		 LIMIT $3`, projectID, afterRefID, ragRebuildReadPageSize)
	if err != nil {
		return nil, fmt.Errorf("load reference sample rebuild page: %w", err)
	}
	defer rows.Close()

	page := make([]ragReferenceSampleRecord, 0, ragRebuildReadPageSize)
	for rows.Next() {
		var record ragReferenceSampleRecord
		if err := rows.Scan(&record.RefID, &record.ContentRevision, &record.Samples); err != nil {
			return nil, fmt.Errorf("scan reference sample rebuild page: %w", err)
		}
		page = append(page, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate reference sample rebuild page: %w", err)
	}
	return page, nil
}

func (s *ReferenceService) loadRAGWorldBiblePage(ctx context.Context, projectID, afterID string) ([]ragWorldBibleRecord, error) {
	rows, err := s.db.Query(ctx,
		`SELECT id::text, content::text FROM world_bibles
		 WHERE project_id = $1 AND ($2 = '' OR id::text > $2)
		 ORDER BY id LIMIT $3`,
		projectID, afterID, ragRebuildReadPageSize)
	if err != nil {
		return nil, fmt.Errorf("load world bible rebuild page: %w", err)
	}
	defer rows.Close()

	page := make([]ragWorldBibleRecord, 0, ragRebuildReadPageSize)
	for rows.Next() {
		var record ragWorldBibleRecord
		if err := rows.Scan(&record.ID, &record.Content); err != nil {
			return nil, fmt.Errorf("scan world bible rebuild page: %w", err)
		}
		page = append(page, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate world bible rebuild page: %w", err)
	}
	return page, nil
}

func (s *ReferenceService) loadRAGCharacterPage(ctx context.Context, projectID, afterID string) ([]ragCharacterRecord, error) {
	rows, err := s.db.Query(ctx,
		`SELECT id::text, name, COALESCE(profile::text, '{}') FROM characters
		 WHERE project_id = $1 AND ($2 = '' OR id::text > $2)
		 ORDER BY id LIMIT $3`,
		projectID, afterID, ragRebuildReadPageSize)
	if err != nil {
		return nil, fmt.Errorf("load character rebuild page: %w", err)
	}
	defer rows.Close()

	page := make([]ragCharacterRecord, 0, ragRebuildReadPageSize)
	for rows.Next() {
		var record ragCharacterRecord
		if err := rows.Scan(&record.ID, &record.Name, &record.Profile); err != nil {
			return nil, fmt.Errorf("scan character rebuild page: %w", err)
		}
		page = append(page, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate character rebuild page: %w", err)
	}
	return page, nil
}

func (s *ReferenceService) loadRAGChapterSummaryPage(
	ctx context.Context,
	projectID string,
	afterChapterNum int,
	afterID string,
) ([]ragChapterSummaryRecord, error) {
	rows, err := s.db.Query(ctx,
		`SELECT id::text, chapter_num, summary, version FROM chapters
		 WHERE project_id = $1 AND summary IS NOT NULL AND summary <> ''
		   AND ($3 = '' OR chapter_num > $2 OR (chapter_num = $2 AND id::text > $3))
		 ORDER BY chapter_num, id LIMIT $4`,
		projectID, afterChapterNum, afterID, ragRebuildReadPageSize)
	if err != nil {
		return nil, fmt.Errorf("load chapter summary rebuild page: %w", err)
	}
	defer rows.Close()

	page := make([]ragChapterSummaryRecord, 0, ragRebuildReadPageSize)
	for rows.Next() {
		var record ragChapterSummaryRecord
		if err := rows.Scan(&record.ID, &record.ChapterNum, &record.Summary, &record.Version); err != nil {
			return nil, fmt.Errorf("scan chapter summary rebuild page: %w", err)
		}
		page = append(page, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate chapter summary rebuild page: %w", err)
	}
	return page, nil
}

// ragRebuildWriter bounds the amount of content retained during a rebuild while
// making each staged batch carry the same unpublished index revision.
type ragRebuildWriter struct {
	ctx       context.Context
	db        *database.DB
	rag       *RAGService
	projectID string
	revision  string
	items     []BatchEmbedItem
	queued    bool
	attempted bool
}

func newRAGRebuildWriter(ctx context.Context, db *database.DB, rag *RAGService, projectID, revision string) *ragRebuildWriter {
	return &ragRebuildWriter{
		ctx: ctx, db: db, rag: rag, projectID: projectID, revision: revision,
		items: make([]BatchEmbedItem, 0, ragRebuildBatchSize),
	}
}

func (w *ragRebuildWriter) Add(item BatchEmbedItem) error {
	if strings.TrimSpace(item.Content) == "" {
		return nil
	}
	metadata := cloneEmbeddingMetadata(item.Metadata)
	metadata["index_revision"] = w.revision
	item.Metadata = metadata
	w.items = append(w.items, item)
	w.queued = true
	if len(w.items) < ragRebuildBatchSize {
		return nil
	}
	return w.Flush()
}

func (w *ragRebuildWriter) Flush() error {
	if len(w.items) == 0 {
		return nil
	}
	if err := checkOperationTaskLease(w.ctx, w.db, w.projectID); err != nil {
		return err
	}
	w.attempted = true
	stored, err := w.rag.StoreEmbeddingBatchWithStatus(w.ctx, w.projectID, w.items)
	if err != nil {
		return err
	}
	if !stored {
		return ErrVectorStoreDisabled
	}
	w.items = w.items[:0]
	return nil
}

// referenceSentenceReservoir keeps a deterministic, bounded style sample for a
// single reference. It prevents a long imported novel from being concatenated
// into memory merely to obtain representative sentences.
type referenceSentenceReservoir struct {
	limit   int
	seen    int
	random  *mathrand.Rand
	samples []string
}

func newReferenceSentenceReservoir(referenceID string, limit int) *referenceSentenceReservoir {
	if limit < 1 {
		limit = 1
	}
	digest := sha256.Sum256([]byte("rag-reference-sample:" + referenceID))
	seed := int64(binary.BigEndian.Uint64(digest[:8]) >> 1)
	return &referenceSentenceReservoir{
		limit:   limit,
		random:  mathrand.New(mathrand.NewSource(seed)),
		samples: make([]string, 0, limit),
	}
}

func (r *referenceSentenceReservoir) AddAll(samples []string) {
	for _, sample := range samples {
		r.seen++
		if len(r.samples) < r.limit {
			r.samples = append(r.samples, sample)
			continue
		}
		if replacement := r.random.Intn(r.seen); replacement < r.limit {
			r.samples[replacement] = sample
		}
	}
}

// IngestSamples durably caches style and sensory samples extracted from a
// reference material. The completion transition publishes them through one full
// staged RAG rebuild, so an analyzing reference cannot leak partial vectors into
// the active index. This cache is required even in profiles without Qdrant.
func (s *ReferenceService) IngestSamples(ctx context.Context, projectID, refID string, styleSamples, sensorySamples []string) error {
	// Persist sample texts so a later rebuild does not require re-reading files.
	type sampleCache struct {
		Style   []string `json:"style"`
		Sensory []string `json:"sensory"`
	}
	cacheJSON, err := json.Marshal(sampleCache{Style: styleSamples, Sensory: sensorySamples})
	if err != nil {
		return fmt.Errorf("encode reference sample cache: %w", err)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin reference sample cache: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockReferenceAnalysisLease(ctx, tx, refID); err != nil {
		return err
	}
	lockedProjectID, err := lockReferenceProjectByReference(ctx, tx, refID)
	if err != nil {
		return err
	}
	if lockedProjectID != projectID {
		return database.ErrNoRows
	}
	updated, err := tx.Exec(ctx,
		`UPDATE reference_materials SET sample_texts = $1, content_revision=$4
		 WHERE id = $2 AND project_id = $3 AND status='analyzing'`,
		cacheJSON, refID, projectID, newReferenceContentRevision())
	if err != nil {
		return fmt.Errorf("cache reference samples: %w", err)
	}
	if updated.RowsAffected() == 0 {
		return fmt.Errorf("reference does not belong to project")
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit reference sample cache: %w", err)
	}
	return nil
}
