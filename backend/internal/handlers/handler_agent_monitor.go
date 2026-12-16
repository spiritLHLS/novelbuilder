package handlers

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/novelbuilder/backend/internal/services"
	"go.uber.org/zap"
)

func (h *Handler) startAgentSessionMonitor(sessionID string, batch bool) {
	if _, loaded := h.agentSessionMonitors.LoadOrStore(sessionID, struct{}{}); loaded {
		return
	}
	go func() {
		defer h.agentSessionMonitors.Delete(sessionID)
		h.monitorAgentSession(sessionID, batch)
	}()
}

func (h *Handler) cancelProjectAgentSessions(ctx context.Context, projectID string) error {
	if strings.TrimSpace(projectID) == "" {
		return nil
	}
	var active bool
	if err := h.projects.DB().QueryRow(ctx,
		`SELECT EXISTS(
		   SELECT 1 FROM agent_sessions
		    WHERE project_id=$1
		      AND status IN ('starting','queued','running','syncing','cancel_requested')
		 )`, projectID).Scan(&active); err != nil {
		return fmt.Errorf("inspect active project agent sessions: %w", err)
	}
	if !active {
		return nil
	}
	if _, err := h.projects.DB().Exec(ctx,
		`UPDATE agent_sessions
		 SET status='cancel_requested', sync_token=NULL,
		     error_msg='project state changed; cancellation requested', updated_at=NOW()
		 WHERE project_id=$1
		   AND status IN ('starting','queued','running','syncing','cancel_requested')`, projectID); err != nil {
		return fmt.Errorf("freeze project agent sessions: %w", err)
	}
	if err := h.sidecar.CancelProjectAgentSessions(ctx, projectID); err != nil {
		return fmt.Errorf("cancel project agent sessions: %w", err)
	}
	if _, err := h.projects.DB().Exec(ctx,
		`UPDATE agent_sessions
		 SET status='error', sync_token=NULL,
		     error_msg='project state changed; agent session cancelled', updated_at=NOW()
		 WHERE project_id=$1 AND status='cancel_requested'`, projectID); err != nil {
		return fmt.Errorf("complete project agent cancellation: %w", err)
	}
	return nil
}

func (h *Handler) releaseStaleAgentSessionLeases(ctx context.Context, cutoff time.Time) error {
	// A lifecycle transition may have committed immediately before a backend
	// crash. Such sessions must not be revived merely because their sidecar task
	// is still visible after restart.
	if _, err := h.projects.DB().Exec(ctx,
		`UPDATE agent_sessions
			 SET status='error', sync_token=NULL,
			     error_msg='project is not active; agent session cancelled', updated_at=NOW()
		 WHERE status IN ('starting','queued','running','syncing')
		   AND NOT EXISTS (
		     SELECT 1 FROM projects
		      WHERE projects.id=agent_sessions.project_id
		        AND (projects.status='active'
		             OR (projects.status='draft'
		                 AND agent_sessions.task_type NOT IN ('generate_chapter','batch_generate_chapter')))
		   )`); err != nil {
		return fmt.Errorf("freeze agent sessions for inactive projects: %w", err)
	}
	if _, err := h.projects.DB().Exec(ctx,
		`UPDATE agent_sessions SET status='running', sync_token=NULL, error_msg='', updated_at=NOW()
		 WHERE status=$1 AND updated_at<$2
		   AND EXISTS (
		     SELECT 1 FROM projects
		      WHERE projects.id=agent_sessions.project_id
		        AND (projects.status='active'
		             OR (projects.status='draft'
		                 AND agent_sessions.task_type NOT IN ('generate_chapter','batch_generate_chapter')))
		   )`, agentSessionSyncingStatus, cutoff); err != nil {
		return fmt.Errorf("release stale agent sync leases: %w", err)
	}
	return nil
}

// RecoverAgentSessionMonitors reattaches background polling after a backend
// restart or a periodic recovery sweep. A stale syncing lease is released
// first; fresh leases belong to a live finalizer and are left untouched.
func (h *Handler) RecoverAgentSessionMonitors(ctx context.Context) error {
	cutoff := time.Now().Add(-agentSessionSyncLeaseTimeout)
	if err := h.releaseStaleAgentSessionLeases(ctx, cutoff); err != nil {
		return err
	}
	rows, err := h.projects.DB().Query(ctx,
		`SELECT session.id, session.task_type
		 FROM agent_sessions session
		 JOIN projects project ON project.id=session.project_id
		   AND (project.status='active'
		        OR (project.status='draft'
		            AND session.task_type NOT IN ('generate_chapter','batch_generate_chapter')))
		 WHERE session.status IN ('starting','queued','running')
		 ORDER BY session.created_at`)
	if err != nil {
		return fmt.Errorf("load recoverable agent sessions: %w", err)
	}
	defer rows.Close()
	type recoveredSession struct {
		id    string
		batch bool
	}
	recovered := make([]recoveredSession, 0)
	for rows.Next() {
		var session recoveredSession
		var taskType string
		if err := rows.Scan(&session.id, &taskType); err != nil {
			return err
		}
		session.batch = taskType == "batch_generate_chapter"
		recovered = append(recovered, session)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, session := range recovered {
		h.startAgentSessionMonitor(session.id, session.batch)
	}
	return nil
}

func (h *Handler) monitorAgentSession(sessionID string, batch bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 24*time.Hour)
	defer cancel()

	interval := 2 * time.Second
	timer := time.NewTimer(interval)
	defer timer.Stop()
	consecutiveErrors := 0
	started := time.Now()
	for {
		select {
		case <-ctx.Done():
			h.markAgentSessionMonitorFailed(sessionID, "agent monitor timed out before completion")
			return
		case <-timer.C:
		}

		pollCtx, pollCancel := context.WithTimeout(ctx, 45*time.Second)
		terminal, err := h.pollAndSyncAgentSession(pollCtx, sessionID, batch)
		pollCancel()
		if err != nil {
			if services.IsSidecarSessionNotFound(err) {
				if settleErr := h.settleLostSidecarAgentSession(context.Background(), sessionID); settleErr != nil {
					h.logger.Error("settle missing sidecar agent session", zap.String("session_id", sessionID), zap.Error(settleErr))
				}
				return
			}
			consecutiveErrors++
			h.logger.Warn("agent background status poll failed",
				zap.String("session_id", sessionID),
				zap.Int("consecutive_errors", consecutiveErrors),
				zap.Error(err))
			interval = agentSessionMonitorBackoff(consecutiveErrors)
		} else {
			consecutiveErrors = 0
			if terminal {
				return
			}
			if time.Since(started) >= time.Minute {
				interval = 10 * time.Second
			} else {
				interval = 2 * time.Second
			}
		}
		timer.Reset(interval)
	}
}

func agentSessionMonitorBackoff(consecutiveErrors int) time.Duration {
	if consecutiveErrors <= 0 {
		return 2 * time.Second
	}
	interval := 2 * time.Second
	for attempt := 1; attempt < consecutiveErrors && interval < time.Minute; attempt++ {
		interval *= 2
	}
	if interval > time.Minute {
		return time.Minute
	}
	return interval
}

func (h *Handler) pollAndSyncAgentSession(ctx context.Context, sessionID string, batch bool) (bool, error) {
	if batch {
		status, err := h.sidecar.GetBatchAgentStatusTyped(ctx, sessionID)
		if err != nil {
			return false, err
		}
		status, err = h.syncBatchAgentStatus(ctx, sessionID, status)
		if err != nil {
			return false, err
		}
		return status.Status == "done" || status.Status == "error", nil
	}
	status, err := h.sidecar.GetAgentStatus(ctx, sessionID)
	if err != nil {
		return false, err
	}
	status, err = h.syncAgentSessionStatus(ctx, sessionID, status)
	if err != nil {
		return false, err
	}
	return status.Status == "done" || status.Status == "error", nil
}

func (h *Handler) markAgentSessionMonitorFailed(sessionID, message string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := h.projects.DB().Exec(ctx,
		`UPDATE agent_sessions
		 SET status='error', sync_token=NULL, error_msg=$2, updated_at=NOW()
		 WHERE id=$1 AND status IN ('starting','queued','running','syncing')`,
		sessionID, message)
	if err != nil {
		h.logger.Error("mark agent monitor failure", zap.String("session_id", sessionID), zap.Error(err))
	}
}
