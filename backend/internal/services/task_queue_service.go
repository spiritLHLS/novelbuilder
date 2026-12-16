package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
	"go.uber.org/zap"
)

// TaskHandler is called by the worker pool to handle a task.
// Returning an error marks the task as failed (retried if attempts < max_attempts).
type TaskHandler func(ctx context.Context, task models.TaskQueueItem) error

// TaskStopTransition runs inside the same short transaction that moves a task
// to paused or cancelled. Artifact-specific handlers use it to freeze their
// durable business row before the worker can commit a late external result.
type TaskStopTransition func(context.Context, *database.Tx, models.TaskQueueItem) error

// TaskPayloadMutation derives a replacement payload while the task row is
// locked. Resume operations use it to update creative direction, checkpoints,
// and the project policy snapshot atomically. Mutations must remain local and
// short: remote model calls do not belong in a queue-control transaction.
type TaskPayloadMutation func(context.Context, *database.Tx, models.TaskQueueItem) (json.RawMessage, error)

// ProjectTaskPayloadMutation is the project-level counterpart. Project resume
// invokes it in bounded, independently committed batches of locked rows.
type ProjectTaskPayloadMutation func(context.Context, *database.Tx, models.TaskQueueItem) (json.RawMessage, error)

const (
	defaultTaskMaxAttempts  = 3
	maxTaskAttempts         = 20
	nonRetryableTaskPrefix  = "non-retryable: "
	minTaskRetryBackoff     = 2 * time.Second
	maxTaskRetryBackoff     = 5 * time.Minute
	maxProviderDeferrals    = 4
	taskHeartbeatInterval   = 30 * time.Second
	maxTaskPayloadBytes     = 1 << 20
	maxTaskEnqueueBatchSize = 256
	defaultTaskTimeout      = 7 * 24 * time.Hour
	taskStatePollInterval   = 1 * time.Second
)

var (
	ErrInvalidTaskRequest    = errors.New("invalid task request")
	ErrTaskNotFound          = errors.New("task not found")
	ErrTaskStateConflict     = errors.New("task state conflict")
	ErrIdempotencyConflict   = errors.New("idempotency key was reused with a different request")
	ErrIdempotencyInProgress = errors.New("idempotent request is still in progress")
	ErrTaskNonRetryable      = errors.New("task failure is not retryable")
)

func taskNotFound(id string) error {
	return fmt.Errorf("%w: task %s", ErrTaskNotFound, id)
}

func taskStateConflict(format string, args ...interface{}) error {
	return fmt.Errorf("%w: %s", ErrTaskStateConflict, fmt.Sprintf(format, args...))
}

func invalidTaskRequest(format string, args ...interface{}) error {
	return fmt.Errorf("%w: %s", ErrInvalidTaskRequest, fmt.Sprintf(format, args...))
}

type nonRetryableTaskError struct{ cause error }

func (e nonRetryableTaskError) Error() string { return nonRetryableTaskPrefix + e.cause.Error() }
func (e nonRetryableTaskError) Unwrap() error { return e.cause }
func (e nonRetryableTaskError) Is(target error) bool {
	return target == ErrTaskNonRetryable || errors.Is(e.cause, target)
}

// NonRetryableTaskError marks a durable business decision, such as an
// exhausted quality gate, so the queue records it once without replaying the
// same model calls. The original message remains visible to API clients.
func NonRetryableTaskError(err error) error {
	if err == nil || errors.Is(err, ErrTaskNonRetryable) {
		return err
	}
	return nonRetryableTaskError{cause: err}
}

func persistedTaskFailureIsNonRetryable(message string) bool {
	// Handler context added with fmt.Errorf("...: %w", err) survives in
	// error_message, but errors.Is cannot be used after a queue restart.
	message = strings.ToLower(strings.TrimSpace(message))
	return strings.HasPrefix(message, nonRetryableTaskPrefix) ||
		strings.Contains(message, ": "+nonRetryableTaskPrefix)
}

type TaskQueueService struct {
	db          *database.DB
	maxRetries  int
	workers     int
	taskTimeout time.Duration
	logger      *zap.Logger

	handlers   map[string]TaskHandler
	mu         sync.RWMutex
	runningMu  sync.RWMutex
	running    map[string]context.CancelFunc
	stop       chan struct{}
	stopCtx    context.Context
	stopCancel context.CancelFunc
	startOnce  sync.Once
	stopOnce   sync.Once
	wg         sync.WaitGroup
}

func NewTaskQueueService(
	db *database.DB,
	workers, maxRetries int,
	logger *zap.Logger,
	taskTimeout ...time.Duration,
) *TaskQueueService {
	ctx, cancel := context.WithCancel(context.Background())
	timeout := defaultTaskTimeout
	if len(taskTimeout) > 0 && taskTimeout[0] > 0 {
		timeout = taskTimeout[0]
	}
	return &TaskQueueService{
		db:          db,
		workers:     workers,
		maxRetries:  maxRetries,
		taskTimeout: timeout,
		logger:      logger,
		handlers:    make(map[string]TaskHandler),
		running:     make(map[string]context.CancelFunc),
		stop:        make(chan struct{}),
		stopCtx:     ctx,
		stopCancel:  cancel,
	}
}

func (s *TaskQueueService) taskExecutionContext(parent context.Context) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	timeout := s.taskTimeout
	if timeout <= 0 {
		timeout = defaultTaskTimeout
	}
	return context.WithTimeout(parent, timeout)
}

// RegisterHandler registers a TaskHandler for the given task type.
func (s *TaskQueueService) RegisterHandler(taskType string, h TaskHandler) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.handlers[taskType] = h
}

// Start launches the worker goroutines. Call once at application startup.
// It also recovers any tasks that were left in 'running' state by a previous
// server crash so they can be retried.
func (s *TaskQueueService) Start() {
	s.startOnce.Do(func() {
		s.recoverStaleRunning(context.Background())
		for i := 0; i < s.workers; i++ {
			s.wg.Add(1)
			go s.worker()
		}
		// Periodically recover stale running tasks and abandoned stop markers.
		s.wg.Add(1)
		go s.recoveryWorker()
		s.logger.Info("task queue started", zap.Int("workers", s.workers))
	})
}

// Stop signals workers to exit and waits for them.
func (s *TaskQueueService) Stop() {
	s.stopOnce.Do(func() {
		s.stopCancel()
		close(s.stop)
		s.wg.Wait()
		s.logger.Info("task queue stopped")
	})
}

func (s *TaskQueueService) worker() {
	defer s.wg.Done()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-s.stop:
			return
		case <-ticker.C:
			if err := s.processOne(s.stopCtx); err != nil {
				s.logger.Debug("task worker: no task or error", zap.Error(err))
			}
		}
	}
}

func (s *TaskQueueService) registerRunningTask(id string, cancel context.CancelFunc) {
	s.runningMu.Lock()
	defer s.runningMu.Unlock()
	s.running[id] = cancel
}

func (s *TaskQueueService) unregisterRunningTask(id string) {
	s.runningMu.Lock()
	defer s.runningMu.Unlock()
	delete(s.running, id)
}

func (s *TaskQueueService) runningCancel(id string) (context.CancelFunc, bool) {
	s.runningMu.RLock()
	defer s.runningMu.RUnlock()
	cancel, ok := s.running[id]
	return cancel, ok
}

func (s *TaskQueueService) interruptRunning(id string) {
	if cancel, ok := s.runningCancel(id); ok {
		cancel()
	}
}

func queueFinishContext(parent context.Context) (context.Context, context.CancelFunc) {
	if parent == nil || parent.Err() != nil {
		return context.WithTimeout(context.Background(), 10*time.Second)
	}
	return context.WithTimeout(parent, 10*time.Second)
}

func (s *TaskQueueService) maxAttempts(configured int) int {
	if configured > maxTaskAttempts {
		return maxTaskAttempts
	}
	if configured > 0 {
		return configured
	}
	if s.maxRetries > 0 {
		return s.maxRetries
	}
	return defaultTaskMaxAttempts
}

func normalizeTaskCreateRequest(req *models.CreateTaskRequest) {
	if req == nil {
		return
	}
	req.ProjectID = strings.TrimSpace(req.ProjectID)
	req.TaskType = strings.TrimSpace(req.TaskType)
}

func taskScheduledAt(now time.Time, notBefore *time.Time) time.Time {
	if notBefore != nil && notBefore.After(now) {
		return *notBefore
	}
	return now
}

func (s *TaskQueueService) validateTaskRequest(req models.CreateTaskRequest) error {
	req.TaskType = strings.TrimSpace(req.TaskType)
	if req.TaskType == "" || len(req.TaskType) > 100 {
		return fmt.Errorf("task_type is required and must not exceed 100 characters")
	}
	if isProjectGenerationSettingsTask(req.TaskType) && strings.TrimSpace(req.ProjectID) == "" {
		return fmt.Errorf("project_id is required for generation task %q", req.TaskType)
	}
	if len(req.Payload) > maxTaskPayloadBytes {
		return fmt.Errorf("task payload exceeds 1 MiB")
	}
	if len(req.Payload) > 0 && !json.Valid(req.Payload) {
		return fmt.Errorf("task payload must be valid JSON")
	}
	if err := validateTaskPayloadForPersistence(req.Payload); err != nil {
		return err
	}
	if req.Priority < -100 || req.Priority > 100 {
		return fmt.Errorf("priority must be between -100 and 100")
	}
	if req.MaxAttempts < 0 || req.MaxAttempts > maxTaskAttempts {
		return fmt.Errorf("max_attempts must be between 0 and %d", maxTaskAttempts)
	}
	s.mu.RLock()
	_, registered := s.handlers[req.TaskType]
	s.mu.RUnlock()
	if !registered {
		return fmt.Errorf("unsupported task_type %q", req.TaskType)
	}
	return nil
}

func (s *TaskQueueService) heartbeatTask(
	ctx context.Context,
	taskID, executionToken string,
	cancelTask context.CancelFunc,
	stop <-chan struct{},
	done chan<- struct{},
) {
	defer close(done)
	heartbeatTicker := time.NewTicker(taskHeartbeatInterval)
	stateTicker := time.NewTicker(taskStatePollInterval)
	defer heartbeatTicker.Stop()
	defer stateTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-stop:
			return
		case <-stateTicker.C:
			status, currentToken, err := s.taskExecutionState(ctx, taskID)
			if err != nil {
				s.logger.Warn("task state poll failed", zap.String("task_id", taskID), zap.Error(err))
				continue
			}
			if status != "running" || currentToken != executionToken {
				cancelTask()
			}
		case now := <-heartbeatTicker.C:
			tag, err := s.db.Exec(ctx,
				`UPDATE task_queue SET updated_at=$1
				 WHERE id=$2 AND execution_token=$3 AND started_at IS NOT NULL
				   AND status IN ('running','paused','cancelled')`, now, taskID, executionToken)
			if err != nil {
				s.logger.Warn("task heartbeat failed", zap.String("task_id", taskID), zap.Error(err))
				continue
			}
			if tag.RowsAffected() == 0 {
				cancelTask()
				return
			}
		}
	}
}

func taskRetryBackoff(attempt int) time.Duration {
	if attempt <= 1 {
		return minTaskRetryBackoff
	}
	backoff := minTaskRetryBackoff
	for i := 1; i < attempt; i++ {
		if backoff >= maxTaskRetryBackoff/2 {
			return maxTaskRetryBackoff
		}
		backoff *= 2
	}
	if backoff > maxTaskRetryBackoff {
		return maxTaskRetryBackoff
	}
	return backoff
}

func taskRetryBackoffForError(attempt int, err error) time.Duration {
	backoff := taskRetryBackoff(attempt)
	var delayed interface{ RetryDelay() time.Duration }
	if errors.As(err, &delayed) {
		if delay := delayed.RetryDelay(); delay > backoff {
			if delay > maxTaskRetryBackoff {
				return maxTaskRetryBackoff
			}
			return delay
		}
	}
	return backoff
}

func taskErrorPreservesAttempt(err error) bool {
	var transient interface{ PreserveTaskAttempt() bool }
	return errors.As(err, &transient) && transient.PreserveTaskAttempt()
}

// Local reference imports wait on a real cleanup lease, not an upstream
// provider. Their durable checkpoint must stay eligible when the lease ends.
func isProviderDeferral(err error) bool {
	var waiting referenceCanonMutationWaitError
	return taskErrorPreservesAttempt(err) && !errors.As(err, &waiting)
}

func taskErrorPausesTask(err error) bool {
	var pausable interface{ PauseTaskOnFailure() bool }
	return errors.As(err, &pausable) && pausable.PauseTaskOnFailure()
}

func taskErrorStopsAutomaticRetry(err error) bool {
	var stopper interface{ StopAutomaticTaskRetry() bool }
	return errors.As(err, &stopper) && stopper.StopAutomaticTaskRetry()
}

func appendTaskRecoveryMessage(message string) string {
	const recovered = "recovered from stale running state"
	message = strings.TrimSpace(message)
	if message == "" {
		return recovered
	}
	if strings.Contains(message, recovered) {
		return message
	}
	return message + " [" + recovered + "]"
}

func truncateTaskError(message string) string {
	message = strings.TrimSpace(message)
	if message != "" {
		// Handlers normally return gateway or sidecar errors that have already
		// been redacted. Keep the queue safe for future handlers too: this is the
		// common durable error-message sink exposed through task APIs.
		message = string(redactSidecarErrorBody([]byte(message)))
		message = redactSidecarErrorText(message)
	}
	const maxRunes = 8_000
	runes := []rune(message)
	if len(runes) <= maxRunes {
		return message
	}
	return string(runes[:maxRunes]) + "..."
}

func (s *TaskQueueService) taskStatus(ctx context.Context, id string) (string, error) {
	var status string
	err := s.db.QueryRow(ctx, `SELECT status FROM task_queue WHERE id=$1`, id).Scan(&status)
	if errors.Is(err, database.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return status, nil
}

func (s *TaskQueueService) taskExecutionState(ctx context.Context, id string) (string, string, error) {
	var status string
	var executionToken *string
	err := s.db.QueryRow(ctx,
		`SELECT status, execution_token FROM task_queue WHERE id=$1`, id,
	).Scan(&status, &executionToken)
	if errors.Is(err, database.ErrNoRows) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	if executionToken == nil {
		return status, "", nil
	}
	return status, *executionToken, nil
}

func (s *TaskQueueService) isTaskCancelled(ctx context.Context, id string) (bool, error) {
	status, err := s.taskStatus(ctx, id)
	return status == "cancelled", err
}

// processOne claims and runs a single pending task. Returns an error when no task is available.
func (s *TaskQueueService) processOne(ctx context.Context) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var task models.TaskQueueItem
	var deferrals int
	// Cleanup rows are deliberately retained by project pause/cancel transitions.
	// They only delete already-invalidated external state, keep their execution
	// lease, and must not be stranded merely because the project is no longer
	// runnable by creative workers.
	err = tx.QueryRow(ctx,
		`SELECT id, project_id, task_type, payload, status, priority, attempts, max_attempts, error_message, scheduled_at, created_at, updated_at, provider_deferrals
		 FROM task_queue t1
		 WHERE status = 'pending' AND scheduled_at <= NOW()
		   AND (
		     t1.project_id IS NULL
		     OR t1.task_type IN ('external_data_cleanup','reference_content_cleanup')
			     OR NOT EXISTS (
			       SELECT 1 FROM projects p
		       WHERE p.id = t1.project_id
		         AND COALESCE(p.status, '') IN ('paused', 'cancelled', 'terminated', 'archived', 'deleting')
		     )
		   )
		   AND (
		     t1.project_id IS NULL
		     OR NOT EXISTS (
		       SELECT 1 FROM task_queue t2
		       WHERE t2.project_id = t1.project_id
		         AND (
		           t2.status = 'running'
		           OR (t2.started_at IS NOT NULL AND t2.status IN ('paused','cancelled'))
		         )
			     )
			   )
			   AND (
			     t1.project_id IS NULL
			     OR t1.task_type NOT IN ('chapter_generate','chapter_regenerate','generate_next_chapter','chapter_batch_generate')
			     OR (
			       EXISTS (SELECT 1 FROM projects p WHERE p.id=t1.project_id AND p.status='active')
			       AND NOT EXISTS (
			         SELECT 1 FROM agent_sessions a
			          WHERE a.project_id=t1.project_id
			            AND a.task_type IN ('generate_chapter','batch_generate_chapter')
			            AND a.status IN ('starting','queued','running','syncing')
			       )
			     )
			   )
			 ORDER BY priority DESC, created_at ASC
			 FOR UPDATE SKIP LOCKED
			 LIMIT 1`).Scan(
		&task.ID, &task.ProjectID, &task.TaskType, &task.Payload,
		&task.Status, &task.Priority, &task.Attempts, &task.MaxAttempts,
		&task.ErrorMessage, &task.ScheduledAt, &task.CreatedAt, &task.UpdatedAt, &deferrals)
	if err != nil {
		return err // database.ErrNoRows → nothing to do
	}
	claimable, err := s.validateClaimedTaskProject(ctx, tx, task)
	if err != nil {
		return err
	}
	if !claimable {
		// The candidate became ineligible while another transaction owned the
		// project slot. Roll back this short claim transaction; the next worker
		// tick will select the next eligible task without surfacing a constraint
		// violation as a task failure.
		return database.ErrNoRows
	}
	// The task and project rows are both locked at this point. Refresh the
	// persisted non-secret policy before the status becomes running so a setting
	// saved while the task was pending is used by this execution, while a running
	// handler keeps the immutable payload it already claimed.
	payload, _, err := RefreshPendingTaskGenerationSettingsSnapshotInTransaction(ctx, tx, task)
	if err != nil {
		return fmt.Errorf("refresh pending task generation settings: %w", err)
	}
	task.Payload = payload

	now := time.Now()
	executionToken := uuid.NewString()
	claimed, err := tx.Exec(ctx,
		`UPDATE task_queue SET payload=$1, status='running', started_at=$2, completed_at=NULL,
		        execution_token=$4, attempts=attempts+1, error_message='', updated_at=$2
		 WHERE id=$3 AND status='pending'`,
		task.Payload, now, task.ID, executionToken)
	if err != nil {
		return err
	}
	if claimed.RowsAffected() == 0 {
		return database.ErrNoRows
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	task.ExecutionToken = &executionToken

	started := time.Now()
	maxAtt := s.maxAttempts(task.MaxAttempts)
	logFields := []zap.Field{
		zap.String("task_id", task.ID),
		zap.String("task_type", task.TaskType),
		zap.Int("attempt", task.Attempts+1),
		zap.Int("max_attempts", maxAtt),
	}
	if task.ProjectID != nil {
		logFields = append(logFields, zap.String("project_id", *task.ProjectID))
	}
	s.logger.Info("task started", logFields...)

	taskCtx, taskCancel := s.taskExecutionContext(ctx)
	taskCtx = withOperationTaskContext(taskCtx, task)
	s.registerRunningTask(task.ID, taskCancel)
	heartbeatStop := make(chan struct{})
	heartbeatDone := make(chan struct{})
	go s.heartbeatTask(ctx, task.ID, executionToken, taskCancel, heartbeatStop, heartbeatDone)
	defer func() {
		close(heartbeatStop)
		<-heartbeatDone
		s.unregisterRunningTask(task.ID)
		taskCancel()
	}()

	status, currentToken, err := s.taskExecutionState(ctx, task.ID)
	if err != nil {
		return fmt.Errorf("check claimed task state: %w", err)
	}
	if currentToken != executionToken {
		s.logger.Info("task skipped because its execution lease changed", logFields...)
		return nil
	}
	if status != "running" {
		if _, err := s.acknowledgeExternalStop(ctx, task.ID, status, executionToken); err != nil {
			return err
		}
		s.logger.Info("task skipped because state changed before handler start",
			append(logFields, zap.String("status", status))...)
		return nil
	}

	// Run handler OUTSIDE the transaction
	s.mu.RLock()
	h, ok := s.handlers[task.TaskType]
	s.mu.RUnlock()

	var handlerErr error
	if !ok {
		handlerErr = fmt.Errorf("no handler registered for task type %q", task.TaskType)
	} else {
		func() {
			defer func() {
				if r := recover(); r != nil {
					handlerErr = fmt.Errorf("task handler panic: %v", r)
					s.logger.Error("task handler panic",
						append(logFields,
							zap.Any("panic", r),
							zap.ByteString("stack", debug.Stack()),
						)...)
				}
			}()
			handlerErr = h(taskCtx, task)
		}()
	}
	// A handler can mistakenly swallow its deadline after observing ctx.Done().
	// Never publish that late result as successful: the execution lease no
	// longer authorizes work beyond the queue's configured task budget.
	if handlerErr == nil && taskCtx.Err() != nil {
		handlerErr = taskCtx.Err()
	}

	finishCtx, finishCancel := queueFinishContext(ctx)
	defer finishCancel()

	if status, currentToken, err := s.taskExecutionState(finishCtx, task.ID); err != nil {
		return fmt.Errorf("check task state before completion: %w", err)
	} else if currentToken != executionToken {
		s.logger.Info("task result ignored because its execution lease changed",
			append(logFields, zap.Duration("duration", time.Since(started)))...)
		return nil
	} else if acknowledged, acknowledgeErr := s.acknowledgeExternalStop(
		finishCtx, task.ID, status, executionToken,
	); acknowledgeErr != nil {
		return acknowledgeErr
	} else if acknowledged {
		s.logger.Info("task external state acknowledged",
			append(logFields, zap.String("status", status), zap.Duration("duration", time.Since(started)))...)
		return nil
	}

	if handlerErr == nil {
		status, acknowledged, completed, err := s.finalizeSuccessfulTask(finishCtx, task.ID, executionToken)
		if err != nil {
			return err
		}
		if !completed {
			s.logger.Info("task result ignored because state changed before completion",
				append(logFields, zap.String("status", status), zap.Bool("stop_acknowledged", acknowledged))...)
			return nil
		}
		s.logger.Info("task completed", append(logFields, zap.Duration("duration", time.Since(started)))...)
		return nil
	}

	// Only the queue-owned execution context proves an external stop. A provider
	// or nested client may return context.Canceled for its own abandoned request;
	// treating that as a user cancellation would permanently discard retryable
	// work even though the durable task is still running.
	if errors.Is(taskCtx.Err(), context.Canceled) {
		if ctx.Err() != nil {
			if _, stateErr := s.db.Exec(finishCtx,
				`UPDATE task_queue
				 SET status='pending',
				     attempts=CASE WHEN attempts > 0 THEN attempts - 1 ELSE 0 END,
				     error_message=$1, scheduled_at=NOW(), started_at=NULL,
				     completed_at=NULL, updated_at=NOW(),
				     execution_token=NULL
				 WHERE id=$2 AND status='running' AND execution_token=$3`,
				"server stopped while task was running; queued for retry", task.ID, executionToken); stateErr != nil {
				return fmt.Errorf("return task to queue during shutdown: %w", stateErr)
			}
			s.logger.Info("task returned to queue during shutdown",
				append(logFields, zap.Duration("duration", time.Since(started)))...)
			return nil
		}
		if status, currentToken, statusErr := s.taskExecutionState(finishCtx, task.ID); statusErr == nil && currentToken == executionToken {
			if acknowledged, err := s.acknowledgeExternalStop(finishCtx, task.ID, status, executionToken); err != nil {
				return err
			} else if acknowledged {
				s.logger.Info("task context stopped by external state",
					append(logFields, zap.String("status", status), zap.Duration("duration", time.Since(started)))...)
				return nil
			}
		}
		if _, stateErr := s.db.Exec(finishCtx,
			`UPDATE task_queue
			 SET status='cancelled', error_message=$1, completed_at=NOW(), updated_at=NOW(),
			     execution_token=NULL
			 WHERE id=$2 AND status IN ('pending','running') AND execution_token=$3`,
			"cancel requested", task.ID, executionToken); stateErr != nil {
			return fmt.Errorf("mark cancelled task: %w", stateErr)
		}
		s.logger.Info("task cancelled",
			append(logFields, zap.Duration("duration", time.Since(started)))...)
		return nil
	}

	// Keep the provider budget distinct from prose attempts. A cooldown
	// preserved forever can otherwise replay settlement and enqueue cleanup
	// every few seconds throughout an outage. Never reset this counter on
	// heartbeat, process restart, or a same-unit payload checkpoint.
	deferring := isProviderDeferral(handlerErr) && !errors.Is(handlerErr, ErrTaskNonRetryable) &&
		!taskErrorStopsAutomaticRetry(handlerErr)
	exhausted := deferring && deferrals >= maxProviderDeferrals
	if taskErrorPausesTask(handlerErr) || exhausted {
		message := truncateTaskError(handlerErr.Error())
		if exhausted {
			message = truncateTaskError(fmt.Sprintf("模型服务累计延期 %d 次后仍不可用，已暂停自动重试。请在服务恢复后继续任务。%s", deferrals, message))
		}
		tag, stateErr := s.db.Exec(finishCtx,
			`UPDATE task_queue
			 SET status='paused', error_message=$1, scheduled_at=NOW(), started_at=NULL,
			     completed_at=NULL, updated_at=NOW(), execution_token=NULL,
			     attempts=CASE WHEN attempts > 0 THEN attempts - 1 ELSE 0 END
			 WHERE id=$2 AND status='running' AND execution_token=$3`,
			message, task.ID, executionToken)
		if stateErr != nil {
			return fmt.Errorf("pause task after handler error %v: %w", handlerErr, stateErr)
		}
		if tag.RowsAffected() == 0 {
			if _, _, err := s.acknowledgeCurrentExternalStop(finishCtx, task.ID, executionToken); err != nil {
				return err
			}
			return nil
		}
		s.logger.Warn("task paused for intervention",
			append(logFields, zap.Duration("duration", time.Since(started)), zap.Error(handlerErr))...)
		return handlerErr
	}

	// Handle failure: retry or mark as failed
	attempt := task.Attempts + 1
	preserveAttempt := taskErrorPreservesAttempt(handlerErr)

	if (attempt < maxAtt || preserveAttempt) &&
		!errors.Is(handlerErr, ErrTaskNonRetryable) &&
		!taskErrorStopsAutomaticRetry(handlerErr) {
		backoff := taskRetryBackoffForError(attempt, handlerErr)
		if deferring {
			backoff = max(backoff, 15*time.Second<<uint(max(0, deferrals)))
			deferrals++
		}
		message := truncateTaskError(handlerErr.Error())
		retryQuery := `UPDATE task_queue
			 SET status='pending', error_message=$1, scheduled_at=$2, provider_deferrals=$6,
			     started_at=NULL, execution_token=NULL, completed_at=NULL, updated_at=$3
			 WHERE id=$4 AND status='running' AND execution_token=$5`
		if preserveAttempt {
			retryQuery = `UPDATE task_queue
			 SET status='pending', error_message=$1, scheduled_at=$2, provider_deferrals=$6,
			     attempts=CASE WHEN attempts > 0 THEN attempts - 1 ELSE 0 END,
			     started_at=NULL, execution_token=NULL, completed_at=NULL, updated_at=$3
			 WHERE id=$4 AND status='running' AND execution_token=$5`
		}
		tag, err := s.db.Exec(finishCtx, retryQuery,
			message, time.Now().Add(backoff), time.Now(), task.ID, executionToken, deferrals)
		if err != nil {
			return fmt.Errorf("schedule task retry after handler error %v: %w", handlerErr, err)
		}
		if tag.RowsAffected() == 0 {
			if _, _, err := s.acknowledgeCurrentExternalStop(finishCtx, task.ID, executionToken); err != nil {
				return err
			}
			return nil
		}
		logMessage := "task failed; scheduled retry"
		if deferring {
			logMessage = "task deferred after transient provider failure"
			logFields = append(logFields, zap.Int("provider_deferrals", deferrals))
		} else if preserveAttempt {
			logMessage = "task waiting on a local dependency"
		}
		s.logger.Warn(logMessage,
			append(logFields,
				zap.Duration("duration", time.Since(started)),
				zap.Duration("backoff", backoff),
				zap.Error(handlerErr),
			)...)
	} else {
		tag, err := s.db.Exec(finishCtx,
			`UPDATE task_queue SET status='failed', error_message=$1, execution_token=NULL,
			        completed_at=$2, updated_at=$2
			 WHERE id=$3 AND status='running' AND execution_token=$4`,
			truncateTaskError(handlerErr.Error()), time.Now(), task.ID, executionToken)
		if err != nil {
			return fmt.Errorf("mark task failed after handler error %v: %w", handlerErr, err)
		}
		if tag.RowsAffected() == 0 {
			if _, _, err := s.acknowledgeCurrentExternalStop(finishCtx, task.ID, executionToken); err != nil {
				return err
			}
			return nil
		}
		s.logger.Error("task failed permanently",
			append(logFields,
				zap.Duration("duration", time.Since(started)),
				zap.Error(handlerErr),
			)...)
	}

	return handlerErr
}

// Enqueue inserts a new task into the queue.
// EnqueueBatch inserts all tasks in a single database batch.
// Returns the generated task IDs in the same order as reqs.
func (s *TaskQueueService) EnqueueBatch(ctx context.Context, reqs []models.CreateTaskRequest) ([]string, error) {
	if len(reqs) == 0 {
		return nil, nil
	}
	if len(reqs) > maxTaskEnqueueBatchSize {
		return nil, fmt.Errorf("cannot enqueue more than %d tasks at once", maxTaskEnqueueBatchSize)
	}
	for i := range reqs {
		normalizeTaskCreateRequest(&reqs[i])
		if err := s.validateTaskRequest(reqs[i]); err != nil {
			return nil, fmt.Errorf("invalid batch task %d: %w", i+1, err)
		}
	}
	now := time.Now()
	ids := make([]string, len(reqs))
	for i := range reqs {
		ids[i] = uuid.New().String()
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin task enqueue batch: %w", err)
	}
	defer tx.Rollback(ctx)
	projectIDs := taskRequestProjectIDs(reqs, nil)
	if task := operationTaskFromContext(ctx); task.ID != "" {
		if len(projectIDs) != 1 || strings.TrimSpace(task.ProjectID) == "" || projectIDs[0] != strings.TrimSpace(task.ProjectID) {
			return nil, fmt.Errorf("%w: a running task may enqueue work only for its own project", ErrOperationTaskLeaseLost)
		}
		if err := lockOperationTaskLease(ctx, tx, projectIDs[0]); err != nil {
			return nil, err
		}
	}
	if err := lockProjectsForTaskEnqueue(ctx, tx, projectIDs); err != nil {
		return nil, err
	}
	if err := validateTaskPayloadProjectScopeBatchTx(ctx, tx, reqs); err != nil {
		return nil, err
	}
	if err := ensureProjectTasksCanReadReferenceCanonBatchTx(ctx, tx, reqs); err != nil {
		return nil, err
	}
	settingsCache, err := loadProjectGenerationSettingsSnapshotBatch(
		ctx, tx, taskRequestProjectIDs(reqs, isProjectGenerationSettingsTask),
	)
	if err != nil {
		return nil, err
	}
	taskRows := make([][]interface{}, 0, len(reqs))
	for i, req := range reqs {
		payload, err := snapshotProjectGenerationSettingsPayload(
			ctx, tx, req.ProjectID, req.TaskType, req.Payload, settingsCache,
		)
		if err != nil {
			return nil, fmt.Errorf("snapshot batch task %d settings: %w", i+1, err)
		}
		maxAttempts := s.maxAttempts(req.MaxAttempts)
		scheduledAt := taskScheduledAt(now, req.NotBefore)
		var projectID *string
		if req.ProjectID != "" {
			pid := req.ProjectID
			projectID = &pid
		}
		taskRows = append(taskRows, []interface{}{
			ids[i], projectID, req.TaskType, payload, req.Priority, maxAttempts, scheduledAt, now, now,
		})
	}
	if err := executeBulkValues(ctx, tx,
		`INSERT INTO task_queue
		 (id,project_id,task_type,payload,priority,max_attempts,scheduled_at,created_at,updated_at,status,attempts)`,
		taskRows, ",'pending',0", ""); err != nil {
		return nil, fmt.Errorf("enqueue batch tasks: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit task enqueue batch: %w", err)
	}
	return ids, nil
}

// Enqueue inserts a single task. For bulk insertion use EnqueueBatch.
func (s *TaskQueueService) Enqueue(ctx context.Context, req models.CreateTaskRequest) (*models.TaskQueueItem, error) {
	normalizeTaskCreateRequest(&req)
	if err := s.validateTaskRequest(req); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidTaskRequest, err)
	}
	if task := operationTaskFromContext(ctx); task.ID != "" && strings.TrimSpace(req.ProjectID) == "" {
		return nil, fmt.Errorf("%w: a running task may not enqueue a global task", ErrOperationTaskLeaseLost)
	}
	if req.ProjectID != "" {
		tx, err := s.db.Begin(ctx)
		if err != nil {
			return nil, fmt.Errorf("begin project task enqueue: %w", err)
		}
		defer tx.Rollback(ctx)
		if err := lockOperationTaskLease(ctx, tx, req.ProjectID); err != nil {
			return nil, err
		}
		if err := s.lockTaskProject(ctx, tx, req.ProjectID); err != nil {
			return nil, err
		}
		task, err := s.enqueueProjectTaskTx(ctx, tx, req)
		if err != nil {
			return nil, fmt.Errorf("enqueue project task: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, fmt.Errorf("commit project task enqueue: %w", err)
		}
		return task, nil
	}
	id := uuid.New().String()
	now := time.Now()
	scheduledAt := taskScheduledAt(now, req.NotBefore)

	payload := req.Payload
	if payload == nil {
		payload = json.RawMessage("{}")
	}

	maxAttempts := req.MaxAttempts
	maxAttempts = s.maxAttempts(maxAttempts)

	// ProjectID: convert empty string to nil for nullable FK
	var projectID *string
	if req.ProjectID != "" {
		projectID = &req.ProjectID
	}

	_, err := s.db.Exec(ctx,
		`INSERT INTO task_queue (id, project_id, task_type, payload, status, priority, attempts, max_attempts, scheduled_at, created_at, updated_at)
			 VALUES ($1, $2, $3, $4, 'pending', $5, 0, $6, $7, $8, $8)`,
		id, projectID, req.TaskType, payload, req.Priority, maxAttempts, scheduledAt, now)
	if err != nil {
		return nil, fmt.Errorf("enqueue task: %w", err)
	}

	return &models.TaskQueueItem{
		ID: id, ProjectID: projectID, TaskType: req.TaskType,
		Payload: payload, Status: "pending", Priority: req.Priority,
		Attempts: 0, MaxAttempts: maxAttempts, ScheduledAt: scheduledAt,
		CreatedAt: now, UpdatedAt: now,
	}, nil
}
