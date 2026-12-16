package services

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/novelbuilder/backend/internal/database"
)

// ErrAgentSessionLeaseLost means an asynchronous sidecar finalizer no longer
// owns the project writer slot. It is intentionally distinct from queue-task
// leases because agent sessions can persist without a task_queue row.
var ErrAgentSessionLeaseLost = errors.New("agent session execution lease was lost")

type agentSessionExecutionLease struct {
	ProjectID string
	SessionID string
	SyncToken string
}

type agentSessionExecutionLeaseContextKey struct{}

// WithAgentSessionExecutionLease attaches the durable sync claim held by an
// agent finalizer. It is used only after the handler has atomically moved the
// session to syncing with the supplied token.
func WithAgentSessionExecutionLease(
	ctx context.Context,
	projectID, sessionID, syncToken string,
) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, agentSessionExecutionLeaseContextKey{}, agentSessionExecutionLease{
		ProjectID: strings.TrimSpace(projectID),
		SessionID: strings.TrimSpace(sessionID),
		SyncToken: strings.TrimSpace(syncToken),
	})
}

func agentSessionExecutionLeaseFromContext(ctx context.Context) agentSessionExecutionLease {
	if ctx == nil {
		return agentSessionExecutionLease{}
	}
	lease, _ := ctx.Value(agentSessionExecutionLeaseContextKey{}).(agentSessionExecutionLease)
	return lease
}

func agentSessionLeaseCanWrite(taskType string) bool {
	switch strings.TrimSpace(taskType) {
	case "generate_chapter", "batch_generate_chapter":
		return true
	default:
		return false
	}
}

func validateAgentSessionExecutionLease(
	lease agentSessionExecutionLease,
	expectedProjectID, actualProjectID, taskType, sessionStatus string,
	storedToken *string,
	projectStatus string,
) error {
	if lease.SessionID == "" {
		return nil
	}
	if lease.ProjectID == "" || lease.SyncToken == "" {
		return fmt.Errorf("%w: invalid agent session context", ErrAgentSessionLeaseLost)
	}
	if actualProjectID != lease.ProjectID {
		return fmt.Errorf("%w: session project %q does not own project %q",
			ErrAgentSessionLeaseLost, actualProjectID, lease.ProjectID)
	}
	if expectedProjectID = strings.TrimSpace(expectedProjectID); expectedProjectID != "" && actualProjectID != expectedProjectID {
		return fmt.Errorf("%w: session project %q does not own project %q",
			ErrAgentSessionLeaseLost, actualProjectID, expectedProjectID)
	}
	if !agentSessionLeaseCanWrite(taskType) {
		return fmt.Errorf("%w: task type %q cannot write chapters", ErrAgentSessionLeaseLost, taskType)
	}
	if projectStatus != "active" {
		return fmt.Errorf("%w: project is %q", ErrAgentSessionLeaseLost, projectStatus)
	}
	if sessionStatus != "syncing" || storedToken == nil || *storedToken != lease.SyncToken {
		return fmt.Errorf("%w: session is no longer the syncing owner", ErrAgentSessionLeaseLost)
	}
	return nil
}

func checkAgentSessionExecutionLease(
	ctx context.Context,
	db *database.DB,
	expectedProjectID string,
) error {
	lease := agentSessionExecutionLeaseFromContext(ctx)
	if lease.SessionID == "" {
		return nil
	}
	var projectID, taskType, sessionStatus, projectStatus string
	var syncToken *string
	err := db.QueryRow(ctx,
		`SELECT session.project_id,session.task_type,session.status,session.sync_token,project.status
		 FROM agent_sessions session
		 JOIN projects project ON project.id=session.project_id
		 WHERE session.id=$1`, lease.SessionID,
	).Scan(&projectID, &taskType, &sessionStatus, &syncToken, &projectStatus)
	if errors.Is(err, database.ErrNoRows) {
		return fmt.Errorf("%w: agent session or project no longer exists", ErrAgentSessionLeaseLost)
	}
	if err != nil {
		return fmt.Errorf("check agent session execution lease: %w", err)
	}
	return validateAgentSessionExecutionLease(
		lease, expectedProjectID, projectID, taskType, sessionStatus, syncToken, projectStatus,
	)
}

// CheckAgentSessionExecutionLease fences external side effects such as a
// sidecar acknowledgement before they can advance a cancelled project.
func CheckAgentSessionExecutionLease(ctx context.Context, db *database.DB, expectedProjectID string) error {
	return checkAgentSessionExecutionLease(ctx, db, expectedProjectID)
}

// lockAgentSessionExecutionLease uses the same project-then-session lock order
// as agent claim and persistence. It keeps an in-flight lifecycle transition
// serialized with the final write without holding a transaction across model or
// sidecar calls.
func lockAgentSessionExecutionLease(
	ctx context.Context,
	tx *database.Tx,
	expectedProjectID string,
) error {
	lease := agentSessionExecutionLeaseFromContext(ctx)
	if lease.SessionID == "" {
		return nil
	}
	if lease.ProjectID == "" || lease.SyncToken == "" {
		return fmt.Errorf("%w: invalid agent session context", ErrAgentSessionLeaseLost)
	}

	var projectID string
	if err := tx.QueryRow(ctx, `SELECT project_id FROM agent_sessions WHERE id=$1`, lease.SessionID).Scan(&projectID); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return fmt.Errorf("%w: agent session no longer exists", ErrAgentSessionLeaseLost)
		}
		return fmt.Errorf("load agent session execution lease: %w", err)
	}
	if projectID != lease.ProjectID {
		return fmt.Errorf("%w: session project %q does not own project %q",
			ErrAgentSessionLeaseLost, projectID, lease.ProjectID)
	}
	if expectedProjectID = strings.TrimSpace(expectedProjectID); expectedProjectID != "" && projectID != expectedProjectID {
		return fmt.Errorf("%w: session project %q does not own project %q",
			ErrAgentSessionLeaseLost, projectID, expectedProjectID)
	}

	var projectStatus string
	if err := tx.QueryRow(ctx, `SELECT status FROM projects WHERE id=$1 FOR UPDATE`, projectID).Scan(&projectStatus); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return fmt.Errorf("%w: project no longer exists", ErrAgentSessionLeaseLost)
		}
		return fmt.Errorf("lock agent session project: %w", err)
	}
	var taskType, sessionStatus string
	var syncToken *string
	if err := tx.QueryRow(ctx,
		`SELECT task_type,status,sync_token FROM agent_sessions
		 WHERE id=$1 AND project_id=$2 FOR UPDATE`, lease.SessionID, projectID,
	).Scan(&taskType, &sessionStatus, &syncToken); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return fmt.Errorf("%w: agent session ownership changed", ErrAgentSessionLeaseLost)
		}
		return fmt.Errorf("lock agent session execution lease: %w", err)
	}
	return validateAgentSessionExecutionLease(
		lease, expectedProjectID, projectID, taskType, sessionStatus, syncToken, projectStatus,
	)
}
