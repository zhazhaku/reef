package server

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/zhazhaku/reef/pkg/reef"
	"github.com/zhazhaku/reef/pkg/reef/server/notify"
)

// Scheduler matches tasks to available Clients and handles dispatch.
// GateAdmitter 是任务级 gate 准入所需的最小依赖面。
//
// *Board 实现它。远端白板模式（RemoteBoard）暂不实现，因此那种部署下
// gateBoard 为 nil —— 行为退化成「不拦截」，与改动前一致，不会把任务卡死。
type GateAdmitter interface {
	GateAdmitted(taskID string) (admitted bool, reason string)
	// RecordTaskCreated 把任务创建（含 gate 声明）写进账本。
	// 没有这一步 GateAdmitted 无从判断「这个任务声没声明门控」。
	RecordTaskCreated(t *reef.Task) error
}

type Scheduler struct {
	registry *Registry
	queue    Queue
	logger   *slog.Logger

	// gateBoard 非 nil 时，TryDispatch / ClaimAndDispatch 在挑 client 之前
	// 先问一句「这个任务允许派发吗」。
	gateBoard GateAdmitter

	mu    sync.RWMutex
	tasks map[string]*reef.Task

	maxEscalations int
	webhookURLs    []string
	notifyManager  *notify.Manager
	matchStrategy  MatchStrategy
	onDispatch     func(task *reef.Task, clientID string) error
	// onTaskAvailable announces a queued task so any capable client can claim
	// it before matchClient picks for it. nil disables announcements, leaving
	// behaviour identical to the push-only scheduler.
	onTaskAvailable    func(task *reef.Task)
	onRequeue          func(task *reef.Task)
	onTaskStateChanged func(task *reef.Task)
	resultCallback     func(task *reef.Task, result *reef.TaskResult, taskErr *reef.TaskError)
	replySender        func(task *reef.Task, result *reef.TaskResult)
}

// SchedulerOptions configures the scheduler.
type SchedulerOptions struct {
	MaxEscalations int
	WebhookURLs    []string
	Logger         *slog.Logger
	NotifyManager  *notify.Manager
	MatchStrategy  MatchStrategy
	OnDispatch     func(task *reef.Task, clientID string) error
	// OnTaskAvailable announces a queued task so clients can claim it
	// themselves. Optional; nil keeps push-only behaviour.
	OnTaskAvailable    func(task *reef.Task)
	OnRequeue          func(task *reef.Task)
	OnTaskStateChanged func(task *reef.Task)
	ResultCallback     func(task *reef.Task, result *reef.TaskResult, taskErr *reef.TaskError)
	// ReplySender is called when a task completes and has a ReplyTo context.
	// It receives the task result and ReplyTo routing info, and is responsible
	// for delivering the result back to the originating channel (e.g., Feishu).
	ReplySender func(task *reef.Task, result *reef.TaskResult)
	// TimeoutScanner, if set, scans for stale tasks. Leave nil to disable.
}

// NewScheduler creates a scheduler bound to a registry and queue.
func NewScheduler(registry *Registry, queue Queue, opts SchedulerOptions) *Scheduler {
	if opts.MaxEscalations < 0 {
		opts.MaxEscalations = 2
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.NewTextHandler(nil, nil))
	}
	return &Scheduler{
		registry:           registry,
		queue:              queue,
		logger:             opts.Logger,
		tasks:              make(map[string]*reef.Task),
		maxEscalations:     opts.MaxEscalations,
		webhookURLs:        opts.WebhookURLs,
		notifyManager:      opts.NotifyManager,
		matchStrategy:      opts.MatchStrategy,
		onDispatch:         opts.OnDispatch,
		onTaskAvailable:    opts.OnTaskAvailable,
		onRequeue:          opts.OnRequeue,
		onTaskStateChanged: opts.OnTaskStateChanged,
		resultCallback:     opts.ResultCallback,
		replySender:        opts.ReplySender,
	}
}

// SetGateBoard 注入任务级 gate 准入实现（本地白板模式由 server 装配时调用）。
// 传 nil 表示不做准入检查。
func (s *Scheduler) SetGateBoard(b GateAdmitter) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gateBoard = b
}

// gate returns the current gate admitter under the read lock.
// TryDispatch does not hold s.mu, so it must not read the field directly.
func (s *Scheduler) gate() GateAdmitter {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.gateBoard
}

// Submit creates a new task and attempts to schedule it immediately.
func (s *Scheduler) Submit(task *reef.Task) error {
	s.mu.Lock()
	s.tasks[task.ID] = task
	s.mu.Unlock()

	if task.Status != reef.TaskQueued {
		if err := task.Transition(reef.TaskQueued); err != nil {
			return fmt.Errorf("transition to queued: %w", err)
		}
	}

	// 先把创建事实写进账本：任务级 gate 的准入判断完全依赖 task_created。
	// 写失败不阻塞入队（否则账本故障会把整个调度也拖死），但要留日志。
	if gb := s.gate(); gb != nil {
		if err := gb.RecordTaskCreated(task); err != nil {
			s.logger.Warn("record task_created failed",
				slog.String("task_id", task.ID),
				slog.String("error", err.Error()))
		}
	}

	if err := s.queue.Enqueue(task); err != nil {
		return fmt.Errorf("enqueue: %w", err)
	}

	s.TryDispatch()
	return nil
}

// TryDispatch attempts to match and dispatch the next task from the queue.
// It scans through queued tasks and dispatches all that can be matched,
// skipping tasks with no available client (preventing head-of-line blocking).
func (s *Scheduler) TryDispatch() {
	// Collect tasks that can't be dispatched right now
	var unmatchable []*reef.Task

	for {
		task := s.queue.Peek()
		if task == nil {
			break
		}

		excludeID := ""
		for i := len(task.AttemptHistory) - 1; i >= 0; i-- {
			if task.AttemptHistory[i].Status == "failed" && task.AttemptHistory[i].ClientID != "" {
				excludeID = task.AttemptHistory[i].ClientID
				break
			}
		}

		// 任务级 gate 准入：没声明门控 → 留痕放行；声明了但没人审批 → 不派发。
		// 放在 matchClient 之前，因为「能不能派」比「派给谁」更靠前。
		if gb := s.gate(); gb != nil {
			if admitted, reason := gb.GateAdmitted(task.ID); !admitted {
				_ = s.queue.Dequeue()
				unmatchable = append(unmatchable, task)
				s.logger.Debug("tryDispatch: task gate not admitted",
					slog.String("task_id", task.ID),
					slog.String("reason", reason))
				continue
			}
		}

		client := s.matchClient(task, excludeID)
		if client == nil {
			// Can't match this task right now — remove from queue and hold aside
			_ = s.queue.Dequeue()
			unmatchable = append(unmatchable, task)
			// Announce it: matchClient only knows role/skills/load, while a
			// client also knows whether it has the files, whether it caused a
			// previous failure, whether it is about to be reclaimed by a gate.
			// Letting it claim here is strictly more information than guessing.
			if s.onTaskAvailable != nil {
				s.onTaskAvailable(task)
			}
			continue
		}

		_ = s.queue.Dequeue()

		if err := s.dispatch(task, client); err != nil {
			// Dispatch failed — re-enqueue this task and stop
			_ = s.queue.Enqueue(task)
			break
		}
	}

	// Put unmatchable tasks back into the queue (preserving order)
	for _, t := range unmatchable {
		_ = s.queue.Enqueue(t)
	}
}

// matchClient finds the best-fit client for a task.
func (s *Scheduler) matchClient(task *reef.Task, excludeID string) *reef.ClientInfo {
	candidates := s.registry.List()
	eligible := make([]*reef.ClientInfo, 0, len(candidates))
	for _, c := range candidates {
		if c.ID == excludeID {
			s.logger.Debug("matchClient: excluded client",
				slog.String("task_id", task.ID), slog.String("client_id", c.ID))
			continue
		}
		if !c.IsAvailable() {
			s.logger.Debug("matchClient: client not available",
				slog.String("task_id", task.ID), slog.String("client_id", c.ID),
				slog.String("state", string(c.State)),
				slog.Int("load", c.CurrentLoad), slog.Int("capacity", c.Capacity))
			continue
		}
		if !c.Matches(task.RequiredRole, task.RequiredSkills) {
			s.logger.Warn("matchClient: role/skill mismatch",
				slog.String("task_id", task.ID),
				slog.String("client_id", c.ID),
				slog.String("client_role", c.Role),
				slog.Any("client_skills", c.Skills),
				slog.String("required_role", task.RequiredRole),
				slog.Any("required_skills", task.RequiredSkills))
			continue
		}
		eligible = append(eligible, c)
	}

	if len(eligible) == 0 {
		s.logger.Info("matchClient: no eligible clients",
			slog.String("task_id", task.ID),
			slog.Int("total_candidates", len(candidates)),
			slog.String("required_role", task.RequiredRole),
			slog.Any("required_skills", task.RequiredSkills))
		return nil
	}

	strategy := s.matchStrategy
	if strategy == nil {
		strategy = &LeastLoadStrategy{}
	}
	selected := strategy.Select(eligible)
	s.logger.Info("matchClient: selected client",
		slog.String("task_id", task.ID),
		slog.String("client_id", selected.ID),
		slog.Int("eligible_count", len(eligible)))
	return selected
}

// dispatch assigns a task to a client and updates state.
func (s *Scheduler) dispatch(task *reef.Task, client *reef.ClientInfo) error {
	if err := task.Transition(reef.TaskAssigned); err != nil {
		return err
	}
	if err := task.Transition(reef.TaskRunning); err != nil {
		return err
	}

	task.AssignedClient = client.ID
	s.registry.IncrementLoad(client.ID)

	if s.onDispatch != nil {
		if err := s.onDispatch(task, client.ID); err != nil {
			s.registry.DecrementLoad(client.ID)
			task.AssignedClient = ""
			_ = task.Transition(reef.TaskQueued)
			return fmt.Errorf("onDispatch hook failed: %w", err)
		}
	}
	return nil
}

// HandleTaskCompleted processes a task completion report from a client.
// If the task was already marked as Failed due to timeout but the client
// actually completed it, the result is accepted and the task is restored
// to Completed status (late completion recovery).
func (s *Scheduler) HandleTaskCompleted(taskID string, result *reef.TaskResult) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	task, ok := s.tasks[taskID]
	if !ok {
		return fmt.Errorf("task %s not found", taskID)
	}

	// Normal path: task is still Running
	if task.Status == reef.TaskRunning {
		task.Result = result
		if err := task.Transition(reef.TaskCompleted); err != nil {
			return err
		}
		s.registry.DecrementLoad(task.AssignedClient)
		task.AssignedClient = ""

		if s.onTaskStateChanged != nil {
			s.onTaskStateChanged(task)
		}
		if s.resultCallback != nil {
			s.resultCallback(task, result, nil)
		}
		if s.replySender != nil && task.ReplyTo != nil && !task.ReplyTo.IsZero() {
			s.replySender(task, result)
		}
		go s.TryDispatch()
		return nil
	}

	// Late completion recovery: task was timed out / paused but client finished
	if task.Status == reef.TaskFailed || task.Status == reef.TaskPaused {
		s.logger.Info("late completion: recovering task from terminal state",
			slog.String("task_id", taskID),
			slog.String("was_status", string(task.Status)))

		// Overwrite the timeout/failure result with the actual result
		task.Result = result
		task.Error = nil // clear timeout error — task actually succeeded

		// Force transition: Failed/Paused → Queued → Completed
		// We can't go directly Failed → Completed, so we reset through Queued
		task.Status = reef.TaskQueued
		if err := task.Transition(reef.TaskCompleted); err != nil {
			// If that still fails, force-set the status
			s.logger.Warn("late completion: transition failed, force-setting status",
				slog.String("task_id", taskID),
				slog.String("error", err.Error()))
			task.Status = reef.TaskCompleted
			now := time.Now()
			task.CompletedAt = &now
		}

		s.registry.DecrementLoad(task.AssignedClient)
		task.AssignedClient = ""

		if s.onTaskStateChanged != nil {
			s.onTaskStateChanged(task)
		}
		if s.resultCallback != nil {
			s.resultCallback(task, result, nil)
		}
		return nil
	}

	// Already terminal (Completed/Cancelled) — idempotent no-op
	if task.Status.IsTerminal() {
		return nil
	}

	return fmt.Errorf("task %s in unexpected state %s", taskID, task.Status)
}

// HandleTaskFailed processes a task failure report from a client.
func (s *Scheduler) HandleTaskFailed(taskID string, taskErr *reef.TaskError, attemptHistory []reef.AttemptRecord) error {
	s.mu.Lock()

	task, ok := s.tasks[taskID]
	if !ok {
		s.mu.Unlock()
		return fmt.Errorf("task %s not found", taskID)
	}
	if task.Status.IsTerminal() {
		s.mu.Unlock()
		return nil // idempotent
	}
	if task.Status != reef.TaskRunning {
		s.mu.Unlock()
		return fmt.Errorf("task %s not in Running state (was %s)", taskID, task.Status)
	}

	failedClient := task.AssignedClient
	if len(attemptHistory) == 0 {
		attemptHistory = []reef.AttemptRecord{{
			AttemptNumber: len(task.AttemptHistory) + 1,
			StartedAt:     time.Now(),
			EndedAt:       time.Now(),
			Status:        "failed",
			ErrorMessage:  taskErr.Message,
			ClientID:      failedClient,
		}}
	} else {
		for i := range attemptHistory {
			if attemptHistory[i].ClientID == "" {
				attemptHistory[i].ClientID = failedClient
			}
		}
	}
	task.Error = taskErr
	task.AttemptHistory = append(task.AttemptHistory, attemptHistory...)
	s.registry.DecrementLoad(failedClient)

	_ = task.Transition(reef.TaskFailed)

	decision := s.escalate(task)
	needsRequeue := false
	switch decision {
	case EscalationReassign:
		task.EscalationCount++
		task.AssignedClient = ""
		_ = task.Transition(reef.TaskQueued)
		needsRequeue = true
	case EscalationTerminate:
	case EscalationToAdmin:
		_ = task.Transition(reef.TaskEscalated)
		alert := notify.Alert{
			Event:           "task_escalated",
			TaskID:          task.ID,
			Status:          string(task.Status),
			Instruction:     task.Instruction,
			RequiredRole:    task.RequiredRole,
			Error:           task.Error,
			AttemptHistory:  task.AttemptHistory,
			EscalationCount: task.EscalationCount,
			MaxEscalations:  s.maxEscalations,
			Timestamp:       time.Now(),
		}
		if s.notifyManager != nil {
			go s.notifyManager.NotifyAll(context.Background(), alert)
		} else {
			go sendWebhookAlert(s.logger, s.webhookURLs, WebhookPayload{
				Event:           alert.Event,
				TaskID:          alert.TaskID,
				Status:          alert.Status,
				Instruction:     alert.Instruction,
				RequiredRole:    alert.RequiredRole,
				Error:           alert.Error,
				AttemptHistory:  alert.AttemptHistory,
				EscalationCount: alert.EscalationCount,
				MaxEscalations:  alert.MaxEscalations,
				Timestamp:       alert.Timestamp.UnixMilli(),
			})
		}
	}
	s.mu.Unlock()

	if needsRequeue {
		_ = s.queue.Enqueue(task)
		go s.TryDispatch()
	}

	if s.onTaskStateChanged != nil {
		s.onTaskStateChanged(task)
	}
	if s.resultCallback != nil {
		s.resultCallback(task, nil, taskErr)
	}

	return nil
}

// HandleTaskCancelled cancels a task. Unlike HandleTaskPaused/HandleTaskFailed,
// it does not require the task to be in Running state — any non-terminal state
// (including Queued) can be cancelled. This is useful for cancelling tasks that
// are stuck in the queue because no matching client is available.
func (s *Scheduler) HandleTaskCancelled(taskID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	task, ok := s.tasks[taskID]
	if !ok {
		return fmt.Errorf("task %s not found", taskID)
	}
	if task.Status.IsTerminal() {
		return nil // already terminal — no-op
	}

	prevStatus := task.Status
	_ = task.Transition(reef.TaskCancelled)

	// If the task was in the queue, remove it
	s.queue.Remove(taskID)

	if task.AssignedClient != "" {
		s.registry.DecrementLoad(task.AssignedClient)
		task.AssignedClient = ""
	}

	if s.onTaskStateChanged != nil {
		s.onTaskStateChanged(task)
	}

	s.logger.Info("task cancelled",
		slog.String("task_id", taskID),
		slog.String("was_status", string(prevStatus)))
	return nil
}

// HandleTaskTimedOut marks a running task as failed due to timeout.
// This method is safe to call from any goroutine (e.g., TimeoutScanner).
func (s *Scheduler) HandleTaskTimedOut(taskID string, elapsed time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	task, ok := s.tasks[taskID]
	if !ok {
		return fmt.Errorf("task %s not found", taskID)
	}
	if task.Status.IsTerminal() {
		return nil // already terminal — no-op
	}
	if task.Status != reef.TaskRunning {
		return fmt.Errorf("task %s not in Running state (was %s)", taskID, task.Status)
	}

	task.Error = &reef.TaskError{
		Type:    "timeout",
		Message: "task exceeded timeout",
		Detail:  "elapsed: " + elapsed.String(),
	}
	_ = task.Transition(reef.TaskFailed)
	s.registry.DecrementLoad(task.AssignedClient)
	task.AssignedClient = ""

	if s.onTaskStateChanged != nil {
		s.onTaskStateChanged(task)
	}
	if s.resultCallback != nil {
		s.resultCallback(task, nil, task.Error)
	}

	go s.TryDispatch()
	return nil
}

// HandleTaskPaused marks a running task as paused (e.g., due to client disconnect).
// This method is safe to call from any goroutine (e.g., heartbeatScanner).
func (s *Scheduler) HandleTaskPaused(taskID string, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	task, ok := s.tasks[taskID]
	if !ok {
		return fmt.Errorf("task %s not found", taskID)
	}
	if task.Status.IsTerminal() {
		return nil
	}
	if task.Status != reef.TaskRunning {
		return fmt.Errorf("task %s not in Running state (was %s)", taskID, task.Status)
	}

	_ = task.Transition(reef.TaskPaused)
	task.PauseReason = reason

	if s.onTaskStateChanged != nil {
		s.onTaskStateChanged(task)
	}
	return nil
}

// HandleClientAvailable triggers re-scheduling when a client becomes available.
func (s *Scheduler) HandleClientAvailable(clientID string) {
	_ = clientID
	go s.TryDispatch()
}

// GetTask returns a task by ID.
func (s *Scheduler) GetTask(taskID string) *reef.Task {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.tasks[taskID]
}

// RegisterTask adds a task to the scheduler's index without enqueuing it.
func (s *Scheduler) RegisterTask(task *reef.Task) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tasks[task.ID] = task
}

// TasksSnapshot returns a shallow copy of all known tasks.
func (s *Scheduler) TasksSnapshot() []*reef.Task {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*reef.Task, 0, len(s.tasks))
	for _, t := range s.tasks {
		out = append(out, t)
	}
	return out
}

// EscalationDecision enumerates possible escalation outcomes.
type EscalationDecision string

const (
	EscalationReassign  EscalationDecision = "reassign"
	EscalationTerminate EscalationDecision = "terminate"
	EscalationToAdmin   EscalationDecision = "to_admin"
)

func (s *Scheduler) escalate(task *reef.Task) EscalationDecision {
	if task.EscalationCount >= s.maxEscalations {
		return EscalationToAdmin
	}
	if s.matchClient(task, task.AssignedClient) != nil {
		return EscalationReassign
	}
	return EscalationTerminate
}

// RequeueExpired returns a task to the queue after its lease lapsed.
//
// This is the mechanism that stops one dead worker from stalling a whole plan.
// Contrast with HandleTaskTimedOut, which gives up and marks the task Failed:
// a lapsed lease is not evidence the task is impossible, only that whoever held
// it stopped reporting. So the task goes back out for someone else to pick up,
// and the ledger keeps both the claim and the expiry as separate events.
//
// holder is the client that lost the lease; it is only used for logging and to
// make sure we do not clobber a claim that has already moved on.
func (s *Scheduler) RequeueExpired(taskID, holder string) error {
	s.mu.Lock()

	task, ok := s.tasks[taskID]
	if !ok {
		s.mu.Unlock()
		return fmt.Errorf("task %s not found", taskID)
	}
	if task.Status.IsTerminal() {
		s.mu.Unlock()
		return nil // finished while we were deciding to reclaim it
	}
	// Someone re-claimed it between the sweep and this call: leave it alone.
	if task.AssignedClient != "" && holder != "" && task.AssignedClient != holder {
		s.mu.Unlock()
		return nil
	}

	if task.AssignedClient != "" {
		s.registry.DecrementLoad(task.AssignedClient)
		task.AssignedClient = ""
	}
	if err := task.Transition(reef.TaskQueued); err != nil {
		s.mu.Unlock()
		return fmt.Errorf("transition to queued: %w", err)
	}
	if err := s.queue.Enqueue(task); err != nil {
		s.mu.Unlock()
		return fmt.Errorf("enqueue: %w", err)
	}
	s.mu.Unlock()

	s.logger.Warn("task reclaimed after lease expiry",
		slog.String("task_id", taskID),
		slog.String("previous_holder", holder))

	// Announce the reclaimed task. Its previous owner is excluded by
	// matchClient, but a *different* client that is already warm, idle and
	// aware of the context can grab it immediately via task_claim.
	if s.onTaskAvailable != nil {
		s.onTaskAvailable(task)
	}

	if s.onTaskStateChanged != nil {
		s.onTaskStateChanged(task)
	}
	go s.TryDispatch()
	return nil
}

// ClaimAndDispatch lets a client seize a still-queued task directly.
//
// This is the pull half of the scheduler. The push path (TryDispatch →
// matchClient → dispatch) picks a client on the server's behalf; this path
// lets a client that saw a task_available announcement claim work itself.
//
// Why both exist: matchClient can only reason about role/skills/load. A client
// can reason about things the server cannot see — whether it already has the
// relevant files checked out, whether a previous attempt left it in a known
// state, whether it is about to be reclaimed by a gate. Giving it the option to
// speak first is strictly more information than guessing.
//
// Returns:
//
//	(true,  "",  nil)      claimed and dispatched to clientID
//	(false, holder, nil)   another client holds it (normal, not an error)
//	(false, "",  err)      task unknown, or not in a claimable state
func (s *Scheduler) ClaimAndDispatch(taskID, clientID string) (bool, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	task, ok := s.tasks[taskID]
	if !ok {
		return false, "", fmt.Errorf("task %s not found", taskID)
	}
	if task.Status.IsTerminal() {
		return false, "", fmt.Errorf("task %s already finished (%s)", taskID, task.Status)
	}
	// Already assigned to someone else: report the holder so the client can
	// stand down instead of duplicating work.
	if task.AssignedClient != "" && task.AssignedClient != clientID {
		return false, task.AssignedClient, nil
	}
	// 任务级 gate 准入（拉模式）：没审批就不让抢，并告诉 client 原因。
	if gb := s.gateBoard; gb != nil {
		if admitted, reason := gb.GateAdmitted(taskID); !admitted {
			// 注意：本函数用 defer s.mu.Unlock()，这里不能再显式解锁（会 double-unlock panic）。
			return false, "", fmt.Errorf("gate not approved: %s", reason)
		}
	}

	// Only a queued task can be seized. A task mid-dispatch is not claimable —
	// its owner is already being told to start.
	if task.Status != reef.TaskQueued {
		return false, "", fmt.Errorf("task %s is not queued (state=%s)", taskID, task.Status)
	}

	client := s.registry.Get(clientID)
	if client == nil {
		return false, "", fmt.Errorf("client %s not registered", clientID)
	}
	if !client.IsAvailable() {
		return false, "", fmt.Errorf("client %s is not available (state=%s load=%d/%d)",
			clientID, client.State, client.CurrentLoad, client.Capacity)
	}

	// Remove before dispatch so a concurrent TryDispatch cannot take it too.
	// PriorityQueue.Remove is a no-op returning false if already dequeued, which
	// is exactly the right semantics: losing the race must not fail the claim.
	s.queue.Remove(taskID)

	if err := s.dispatch(task, client); err != nil {
		// Put it back: dispatch failed before the client was told.
		_ = s.queue.Enqueue(task)
		return false, "", fmt.Errorf("dispatch: %w", err)
	}

	s.logger.Info("task claimed by client",
		slog.String("task_id", taskID),
		slog.String("client_id", clientID))
	return true, "", nil
}
