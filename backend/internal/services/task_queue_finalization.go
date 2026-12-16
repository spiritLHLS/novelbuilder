package services

import (
	"context"
	"fmt"
	"strings"
	"time"
)

func (s *TaskQueueService) releasePausedAttempt(ctx context.Context, id string, executionTokens ...string) error {
	leaseClause, args := taskLeaseSQL(executionTokens)
	_, err := s.db.Exec(ctx,
		`UPDATE task_queue
		 SET attempts=CASE WHEN attempts > 0 THEN attempts - 1 ELSE 0 END,
		     started_at=NULL, execution_token=NULL, updated_at=NOW()
		 WHERE id=$1 AND status='paused' AND started_at IS NOT NULL`+leaseClause,
		append([]interface{}{id}, args...)...)
	if err != nil {
		return fmt.Errorf("release paused task attempt: %w", err)
	}
	return nil
}

func (s *TaskQueueService) acknowledgeExternalStop(ctx context.Context, id, status string, executionTokens ...string) (bool, error) {
	switch status {
	case "paused":
		return true, s.releasePausedAttempt(ctx, id, executionTokens...)
	case "cancelled":
		return true, s.releaseCancelledExecution(ctx, id, executionTokens...)
	default:
		return false, nil
	}
}

func (s *TaskQueueService) acknowledgeCurrentExternalStop(ctx context.Context, id string, executionTokens ...string) (string, bool, error) {
	status, err := s.taskStatus(ctx, id)
	if err != nil {
		return "", false, err
	}
	acknowledged, err := s.acknowledgeExternalStop(ctx, id, status, executionTokens...)
	return status, acknowledged, err
}

func (s *TaskQueueService) releaseCancelledExecution(ctx context.Context, id string, executionTokens ...string) error {
	leaseClause, args := taskLeaseSQL(executionTokens)
	_, err := s.db.Exec(ctx,
		`UPDATE task_queue SET started_at=NULL, execution_token=NULL, updated_at=NOW()
		 WHERE id=$1 AND status='cancelled'`+leaseClause,
		append([]interface{}{id}, args...)...)
	if err != nil {
		return fmt.Errorf("release cancelled task execution: %w", err)
	}
	return nil
}

func taskLeaseSQL(executionTokens []string) (string, []interface{}) {
	if len(executionTokens) == 0 || executionTokens[0] == "" {
		return "", nil
	}
	return " AND execution_token=$2", []interface{}{executionTokens[0]}
}

func (s *TaskQueueService) finalizeSuccessfulTask(ctx context.Context, id string, executionTokens ...string) (string, bool, bool, error) {
	leaseClause, args := taskLeaseSQL(executionTokens)
	tag, err := s.db.Exec(ctx,
		`UPDATE task_queue SET status='done', error_message='', execution_token=NULL,
		        completed_at=$1, updated_at=$1
		 WHERE id=$2 AND status='running'`+strings.Replace(leaseClause, "$2", "$3", 1),
		append([]interface{}{time.Now(), id}, args...)...)
	if err != nil {
		return "", false, false, fmt.Errorf("complete task: %w", err)
	}
	if tag.RowsAffected() > 0 {
		return "done", false, true, nil
	}
	status, acknowledged, err := s.acknowledgeCurrentExternalStop(ctx, id, executionTokens...)
	return status, acknowledged, false, err
}
