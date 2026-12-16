package services

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
)

const referenceContentRevisionPrefix = "ref:"

// newReferenceContentRevision identifies one complete generation of a
// reference's canonical text and analysis-selected samples. It is deliberately
// independent from the project-wide RAG index revision: one project revision
// fences publication, while this value lets readers reject an old point for a
// specific source during the publication window.
func newReferenceContentRevision() string {
	return referenceContentRevisionPrefix + uuid.NewString()
}

func validReferenceContentRevision(value string) bool {
	value = strings.TrimSpace(value)
	if !strings.HasPrefix(value, referenceContentRevisionPrefix) {
		return false
	}
	_, err := uuid.Parse(strings.TrimPrefix(value, referenceContentRevisionPrefix))
	return err == nil
}

func rotateReferenceContentRevisionTx(ctx context.Context, tx *database.Tx, refID, projectID string) (string, error) {
	revision := newReferenceContentRevision()
	updated, err := tx.Exec(ctx,
		`UPDATE reference_materials SET content_revision=$3
		 WHERE id=$1 AND project_id=$2`, refID, projectID, revision)
	if err != nil {
		return "", fmt.Errorf("rotate reference content revision: %w", err)
	}
	if updated.RowsAffected() != 1 {
		return "", database.ErrNoRows
	}
	return revision, nil
}
