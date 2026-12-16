package services

import (
	"context"
	"errors"
	"fmt"

	"github.com/novelbuilder/backend/internal/database"
)

// lockReferenceProjectByReference locks the owning project before a reference
// row is mutated. Keeping project-first row locking consistent with review
// invalidation avoids project/reference lock inversions under concurrent work.
func lockReferenceProjectByReference(
	ctx context.Context,
	tx *database.Tx,
	refID string,
) (string, error) {
	var projectID string
	err := tx.QueryRow(ctx,
		`SELECT id FROM projects
		 WHERE id=(SELECT project_id FROM reference_materials WHERE id=$1)
		 FOR UPDATE`, refID,
	).Scan(&projectID)
	if err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return "", database.ErrNoRows
		}
		return "", fmt.Errorf("lock reference project: %w", err)
	}
	return projectID, nil
}

func lockReferenceProjectByChapter(
	ctx context.Context,
	tx *database.Tx,
	chapterID string,
) (string, error) {
	var projectID string
	err := tx.QueryRow(ctx,
		`SELECT id FROM projects
		 WHERE id=(
		   SELECT reference.project_id
		   FROM reference_book_chapters chapter
		   JOIN reference_materials reference ON reference.id=chapter.ref_id
		   WHERE chapter.id=$1
		 )
		 FOR UPDATE`, chapterID,
	).Scan(&projectID)
	if err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return "", database.ErrNoRows
		}
		return "", fmt.Errorf("lock reference chapter project: %w", err)
	}
	return projectID, nil
}
