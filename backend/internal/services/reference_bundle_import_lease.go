package services

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/novelbuilder/backend/internal/database"
	"go.uber.org/zap"
)

const (
	referenceBundleImportHeartbeatInterval  = 5 * time.Minute
	referenceBundleImportHeartbeatTimeout   = 30 * time.Second
	referenceBundleImportHeartbeatBatchSize = 64
)

// A bundle lease belongs to every staged reference, not only the item currently
// receiving chapters. Refresh all of them while the import is active so a large
// library cannot lose its earliest leases while later books are still writing.
func (s *ReferenceService) startReferenceBundleImportLeaseHeartbeat(
	parent context.Context,
	projectID string,
	items []referenceBundleImportItem,
) (context.Context, func()) {
	ctx, cancel := context.WithCancel(parent)
	if len(items) == 0 {
		return ctx, cancel
	}

	done := make(chan struct{})
	var stopOnce sync.Once
	go func() {
		defer close(done)
		ticker := time.NewTicker(referenceBundleImportHeartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				writeCtx, writeCancel := context.WithTimeout(context.Background(), referenceBundleImportHeartbeatTimeout)
				err := s.refreshReferenceBundleImportLeases(writeCtx, projectID, items)
				writeCancel()
				if err == nil {
					continue
				}
				if s.logger != nil {
					s.logger.Warn("reference bundle import lease heartbeat failed",
						zap.String("project_id", projectID), zap.Error(err))
				}
				cancel()
				return
			}
		}
	}()

	return ctx, func() {
		stopOnce.Do(func() {
			cancel()
			<-done
		})
	}
}

func (s *ReferenceService) refreshReferenceBundleImportLeases(
	ctx context.Context,
	projectID string,
	items []referenceBundleImportItem,
) error {
	for start := 0; start < len(items); start += referenceBundleImportHeartbeatBatchSize {
		end := min(len(items), start+referenceBundleImportHeartbeatBatchSize)
		tx, err := s.db.Begin(ctx)
		if err != nil {
			return fmt.Errorf("begin reference bundle import heartbeat: %w", err)
		}
		batch := &database.Batch{}
		for _, item := range items[start:end] {
			batch.Queue(
				`UPDATE reference_materials SET import_started_at=NOW()
				 WHERE id=$1 AND project_id=$2 AND status='importing' AND import_token=$3`,
				item.RefID, projectID, item.Token,
			)
		}
		results := tx.SendBatch(ctx, batch)
		for index := 0; index < batch.Len(); index++ {
			tag, execErr := results.Exec()
			if execErr != nil {
				_ = results.Close()
				_ = tx.Rollback(ctx)
				return fmt.Errorf("refresh reference bundle import heartbeat item %d: %w", start+index+1, execErr)
			}
			if tag.RowsAffected() != 1 {
				_ = results.Close()
				_ = tx.Rollback(ctx)
				return fmt.Errorf("%w: heartbeat item %d", ErrReferenceBundleImportLeaseLost, start+index+1)
			}
		}
		if err := results.Close(); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("close reference bundle import heartbeat batch: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("commit reference bundle import heartbeat batch: %w", err)
		}
	}
	if err := ctx.Err(); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return ctx.Err()
}
