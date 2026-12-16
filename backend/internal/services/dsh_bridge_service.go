package services

import (
	"context"
	"errors"
	"sync"

	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/dshbridge"
)

// A persistent preference survives desktop and server restarts; the ephemeral
// transport credentials never enter the database, task payloads, or API status.
type DSHBridgeService struct {
	db         *database.DB
	Manager    *dshbridge.Manager
	runtimeURL string
	mu         sync.Mutex
}

func NewDSHBridgeService(db *database.DB, runtimeURL string) *DSHBridgeService {
	return &DSHBridgeService{db: db, Manager: dshbridge.New(), runtimeURL: runtimeURL}
}

func (s *DSHBridgeService) Connect(ctx context.Context, owner string, model dshbridge.Model) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	lease, err := s.Manager.Connect(owner, model)
	if err != nil {
		return "", err
	}
	_, err = s.db.Exec(ctx, `INSERT INTO system_settings (key,value) VALUES ($1,'enabled') ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value, updated_at=NOW()`, "dsh.user."+owner)
	if err != nil {
		_ = s.Manager.Close(owner, lease)
		return "", err
	}
	return lease, nil
}

func (s *DSHBridgeService) Disable(ctx context.Context, owner, lease string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	// A retired desktop must not clear the preference of its replacement.
	// Explicit website controls omit the lease and intentionally restore it.
	if err := s.Manager.Close(owner, lease); err != nil {
		return err
	}
	if _, err := s.db.Exec(ctx, `DELETE FROM system_settings WHERE key=$1`, "dsh.user."+owner); err != nil {
		return err
	}
	return nil
}

func (s *DSHBridgeService) Status(ctx context.Context, owner string) (map[string]interface{}, error) {
	var value string
	err := s.db.QueryRow(ctx, `SELECT value FROM system_settings WHERE key=$1`, "dsh.user."+owner).Scan(&value)
	if err != nil && !errors.Is(err, database.ErrNoRows) {
		return nil, err
	}
	model, online := s.Manager.Model(owner)
	return map[string]interface{}{"enabled": value == "enabled", "online": online, "model": model}, nil
}

func (s *DSHBridgeService) Resolve(ctx context.Context, projectID string) (map[string]interface{}, bool, error) {
	var owner, preference string
	if projectID != "" {
		err := s.db.QueryRow(ctx, `SELECT COALESCE(p.owner_id,''), COALESCE(ss.value,'') FROM projects p LEFT JOIN system_settings ss ON ss.key='dsh.user.' || p.owner_id WHERE p.id=$1`, projectID).Scan(&owner, &preference)
		if err != nil {
			return nil, false, err
		}
	} else {
		owner = dshbridge.UserFromContext(ctx)
		if owner == "" {
			return nil, false, nil
		}
		err := s.db.QueryRow(ctx, `SELECT value FROM system_settings WHERE key=$1`, "dsh.user."+owner).Scan(&preference)
		if err != nil && !errors.Is(err, database.ErrNoRows) {
			return nil, false, err
		}
	}
	if preference != "enabled" {
		return nil, false, nil
	}
	cfg, err := s.Manager.Config(owner, s.runtimeURL)
	if err != nil {
		return nil, true, newLLMProfileConfigurationError(err)
	}
	return cfg, true, nil
}

func (s *AgentRoutingService) SetDSHBridge(bridge *DSHBridgeService) { s.dshBridge = bridge }
