package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/novelbuilder/backend/internal/models"
)

const sidecarAgentSessionLostError = "sidecar in-memory execution state was lost; retry required"

func isTerminalAgentSessionStatus(status string) bool {
	switch strings.TrimSpace(status) {
	case "done", "error", "cancel_requested":
		return true
	default:
		return false
	}
}

func durableAgentSessionStatus(
	sessionID string,
	record *agentSessionRecord,
) (*models.AgentSessionStatus, bool, error) {
	if record == nil || !isTerminalAgentSessionStatus(record.Status) {
		return nil, false, nil
	}
	status := &models.AgentSessionStatus{SessionID: sessionID}
	if record.Status != "done" {
		status.Status = "error"
		status.Error = strings.TrimSpace(record.ErrorMessage)
		if !isEmptyAgentSessionResult(record.Result) {
			var metadata models.AgentSessionStatus
			if err := json.Unmarshal(record.Result, &metadata); err != nil {
				return nil, true, fmt.Errorf("decode persisted terminal agent error metadata: %w", err)
			}
			status.ErrorCode = metadata.ErrorCode
			status.ProviderStatus = metadata.ProviderStatus
			status.RetryAfterSeconds = metadata.RetryAfterSeconds
			status.PreserveTaskAttempt = metadata.PreserveTaskAttempt
		}
		if status.Error == "" {
			status.Error = "agent session cancelled because project state changed"
		}
		return status, true, nil
	}
	status.Status = "done"
	if isEmptyAgentSessionResult(record.Result) {
		return status, true, nil
	}
	var result models.AgentResult
	if err := json.Unmarshal(record.Result, &result); err != nil {
		return nil, true, fmt.Errorf("decode persisted terminal agent session result: %w", err)
	}
	status.Result = &result
	return status, true, nil
}

func durableAgentBatchStatus(
	record *agentSessionRecord,
) (*models.AgentBatchStatus, bool, error) {
	if record == nil || !isTerminalAgentSessionStatus(record.Status) {
		return nil, false, nil
	}
	status := &models.AgentBatchStatus{}
	if !isEmptyAgentSessionResult(record.Result) {
		if err := json.Unmarshal(record.Result, status); err != nil {
			return nil, true, fmt.Errorf("decode persisted terminal batch agent status: %w", err)
		}
	}
	if record.Status == "done" {
		status.Status = "done"
		status.Error = ""
		return status, true, nil
	}
	status.Status = "error"
	status.Error = strings.TrimSpace(record.ErrorMessage)
	if status.Error == "" {
		status.Error = "batch agent session cancelled because project state changed"
	}
	return status, true, nil
}

func (h *Handler) loadDurableAgentSessionStatus(
	ctx context.Context,
	sessionID string,
) (*models.AgentSessionStatus, bool, error) {
	record, err := h.loadAgentSessionRecord(ctx, sessionID)
	if err != nil {
		return nil, false, err
	}
	if record == nil {
		return nil, false, nil
	}
	return durableAgentSessionStatus(sessionID, record)
}

func (h *Handler) loadDurableAgentBatchStatus(
	ctx context.Context,
	batchID string,
) (*models.AgentBatchStatus, bool, error) {
	record, err := h.loadAgentSessionRecord(ctx, batchID)
	if err != nil {
		return nil, false, err
	}
	if record == nil || record.TaskType != "batch_generate_chapter" {
		return nil, false, nil
	}
	return durableAgentBatchStatus(record)
}

func isEmptyAgentSessionResult(raw json.RawMessage) bool {
	value := strings.TrimSpace(string(raw))
	return value == "" || value == "{}" || value == "null"
}

// settleLostSidecarAgentSession makes a definitive sidecar 404 durable. A
// sidecar restart intentionally does not replay sessions because the provider
// call is not safely idempotent and may otherwise duplicate a chapter.
func (h *Handler) settleLostSidecarAgentSession(ctx context.Context, sessionID string) error {
	_, err := h.projects.DB().Exec(ctx,
		`UPDATE agent_sessions
		 SET status='error', sync_token=NULL, error_msg=$2, updated_at=NOW()
		 WHERE id=$1 AND status IN ('starting','queued','running','syncing')`,
		sessionID, sidecarAgentSessionLostError)
	return err
}
