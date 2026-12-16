package main

import (
	"context"
	"fmt"

	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
	"github.com/novelbuilder/backend/internal/services"
)

func resolveTaskGenerationSettings(
	ctx context.Context,
	db *database.DB,
	projectID string,
	snapshot *models.ProjectGenerationSettings,
) (context.Context, *models.ProjectGenerationSettings, bool, error) {
	resolvedCtx, settings, loaded, err := services.ResolveProjectGenerationSettingsSnapshot(
		ctx, db, projectID, snapshot,
	)
	if err != nil {
		return ctx, nil, false, fmt.Errorf("resolve project generation settings: %w", err)
	}
	return resolvedCtx, settings, loaded, nil
}
