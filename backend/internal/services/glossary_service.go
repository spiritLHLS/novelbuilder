package services

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
	"go.uber.org/zap"
)

type GlossaryService struct {
	db     *database.DB
	logger *zap.Logger
}

func NewGlossaryService(db *database.DB, logger *zap.Logger) *GlossaryService {
	return &GlossaryService{db: db, logger: logger}
}

func (s *GlossaryService) List(ctx context.Context, projectID string) ([]models.GlossaryTerm, error) {
	rows, err := s.db.Query(ctx,
		`SELECT id, project_id, term, definition, aliases, category, source_ref_id, created_at, updated_at
		 FROM glossary_terms WHERE project_id = $1 ORDER BY category, term`, projectID)
	if err != nil {
		return nil, fmt.Errorf("list glossary: %w", err)
	}
	defer rows.Close()

	terms := []models.GlossaryTerm{}
	for rows.Next() {
		var t models.GlossaryTerm
		if err := rows.Scan(&t.ID, &t.ProjectID, &t.Term, &t.Definition,
			rawJSONScanner{dst: &t.Aliases}, &t.Category, &t.SourceRefID, &t.CreatedAt, &t.UpdatedAt); err != nil {
			return nil, err
		}
		terms = append(terms, t)
	}
	return terms, rows.Err()
}

func (s *GlossaryService) Create(ctx context.Context, projectID string, req models.CreateGlossaryTermRequest) (*models.GlossaryTerm, error) {
	id := uuid.New().String()
	now := time.Now()

	aliases := req.Aliases
	if aliases == nil {
		aliases = []byte("[]")
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin glossary create: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return nil, err
	}
	_, err = tx.Exec(ctx,
		`INSERT INTO glossary_terms (id, project_id, term, definition, aliases, category, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $7)`,
		id, projectID, req.Term, req.Definition, aliases, req.Category, now)
	if err != nil {
		return nil, fmt.Errorf("create glossary_term: %w", err)
	}
	if err := invalidateProjectNarrativeReviews(ctx, tx, projectID); err != nil {
		return nil, fmt.Errorf("invalidate glossary narrative reviews: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit glossary create: %w", err)
	}

	return &models.GlossaryTerm{
		ID: id, ProjectID: projectID, Term: req.Term,
		Definition: req.Definition, Aliases: aliases, Category: req.Category,
		CreatedAt: now, UpdatedAt: now,
	}, nil
}

func (s *GlossaryService) Delete(ctx context.Context, id string) error {
	var projectID string
	if err := s.db.QueryRow(ctx,
		`SELECT project_id FROM glossary_terms WHERE id=$1`, id,
	).Scan(&projectID); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("load glossary term for deletion: %w", err)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin glossary delete: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return err
	}
	deleted, err := tx.Exec(ctx,
		`DELETE FROM glossary_terms WHERE id=$1 AND project_id=$2`, id, projectID)
	if err != nil {
		return fmt.Errorf("delete glossary term: %w", err)
	}
	if deleted.RowsAffected() > 0 {
		if err := invalidateProjectNarrativeReviews(ctx, tx, projectID); err != nil {
			return fmt.Errorf("invalidate glossary narrative reviews: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit glossary delete: %w", err)
	}
	return nil
}

// BuildPromptBlock returns a formatted glossary section for LLM system prompts.
// Returns empty string when the project has no glossary terms.
func (s *GlossaryService) BuildPromptBlock(ctx context.Context, projectID string) (string, error) {
	const maxPromptTerms = 300
	rows, err := s.db.Query(ctx,
		`SELECT term, definition, category
		 FROM glossary_terms WHERE project_id=$1
		 ORDER BY category, term LIMIT $2`, projectID, maxPromptTerms+1)
	if err != nil {
		return "", fmt.Errorf("load glossary prompt terms: %w", err)
	}
	defer rows.Close()
	type promptTerm struct{ term, definition, category string }
	terms := make([]promptTerm, 0, maxPromptTerms+1)
	for rows.Next() {
		var term promptTerm
		if err := rows.Scan(&term.term, &term.definition, &term.category); err != nil {
			return "", fmt.Errorf("scan glossary prompt term: %w", err)
		}
		terms = append(terms, term)
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("iterate glossary prompt terms: %w", err)
	}
	if len(terms) == 0 {
		return "", nil
	}
	truncated := len(terms) > maxPromptTerms
	if truncated {
		terms = terms[:maxPromptTerms]
	}

	var sb strings.Builder
	sb.WriteString("\n\n## 术语表 / Glossary\n\n")
	sb.WriteString("以下是本项目的专有术语定义，请在后续创作中严格遵守：\n\n")

	prevCat := ""
	for _, t := range terms {
		if t.category != prevCat {
			prevCat = t.category
			if t.category != "" {
				sb.WriteString(fmt.Sprintf("### %s\n", t.category))
			}
		}
		sb.WriteString(fmt.Sprintf("- **%s**: %s\n", t.term, t.definition))
	}
	if truncated {
		sb.WriteString("- 术语数量超过提示词上限；未列出的术语不得自行猜测或改写。\n")
	}

	return sb.String(), nil
}
