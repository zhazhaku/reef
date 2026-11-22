package client

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/zhazhaku/reef/pkg/reef"
	"github.com/zhazhaku/reef/pkg/reef/evolution"
)

// ExecFunc is the user-provided function that executes a task.
// It receives the task instruction and a context that carries TaskContext.
// It should return the result text or an error.
type ExecFunc func(ctx context.Context, instruction string) (string, error)

// evolutionObserver is the minimal interface for observing task execution.
// It avoids a direct import dependency on the evolution/client package.
type evolutionObserver interface {
	ObserveTaskCompleted(ctx context.Context, signal *evolution.EvolutionSignal) ([]*evolution.EvolutionEvent, error)
	ObserveTaskFailed(ctx context.Context, signal *evolution.EvolutionSignal) ([]*evolution.EvolutionEvent, error)
}

// evolutionRecorder is the minimal interface for recording evolution events.
type evolutionRecorder interface {
	Record(event *evolution.EvolutionEvent) error
}

// TaskRunner manages the execution lifecycle of tasks on a Client node.
type TaskRunner struct {
	connector  *Connector
	exec       ExecFunc
	mu         sync.Mutex
	tasks      map[string]*RunningTask
	maxRetries int
	retryDelay time.Duration
	logger     *slog.Logger
	observer   evolutionObserver // optional — set via SetEvolutionObserver
	recorder   evolutionRecorder // optional — set via SetEvolutionRecorder
}

// RunningTask represents an in-flight task on the Client.
type RunningTask struct {
	TaskID      string
	Instruction string
	Ctx         context.Context
	CancelFunc  context.CancelFunc
	TaskCtx     *reef.TaskContext
	Status      string // "running", "paused", "completed", "failed"
	Result      string
	Error       error
	Attempts    []reef.AttemptRecord
	ToolCalls   []evolution.ToolCallRecord // tool calls recorded during execution
	// Budget 是本次执行的 token 预算（nil = 不限额）。它同时是：
	//   - 硬闸的电源（ctx 里挂同一个指针，CallLLM 靠它拒绝/扣费）
	//   - 软闸的数据源（reportProgress 把 Used() 当累计值上报白板）
	Budget *reef.Budget
	mu     sync.Mutex
}

// TaskRunnerOptions configures the runner.
type TaskRunnerOptions struct {
	Connector  *Connector
	Exec       ExecFunc
	MaxRetries int
	RetryDelay time.Duration // base delay for retries (default 1s)
	Logger     *slog.Logger
}

// NewTaskRunner creates a new task runner.
func NewTaskRunner(opts TaskRunnerOptions) *TaskRunner {
	if opts.MaxRetries <= 0 {
		opts.MaxRetries = 3
	}
	if opts.RetryDelay <= 0 {
		opts.RetryDelay = time.Second
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	return &TaskRunner{
		connector:  opts.Connector,
		exec:       opts.Exec,
		tasks:      make(map[string]*RunningTask),
		maxRetries: opts.MaxRetries,
		retryDelay: opts.RetryDelay,
		logger:     opts.Logger,
	}
}

// SetEvolutionObserver sets the optional observer for evolution signal collection.
// When nil, evolution observation is disabled (zero overhead).
func (r *TaskRunner) SetEvolutionObserver(o evolutionObserver) {
	r.observer = o
}

// SetEvolutionRecorder sets the optional recorder for evolution event persistence.
// When nil, evolution recording is disabled.
func (r *TaskRunner) SetEvolutionRecorder(rec evolutionRecorder) {
	r.recorder = rec
}

// RecordToolCall records a tool invocation for the running task.
// This is a no-op if the task is not found.
func (r *TaskRunner) RecordToolCall(taskID string, tc evolution.ToolCallRecord) {
	r.mu.Lock()
	rt, ok := r.tasks[taskID]
	r.mu.Unlock()
	if !ok {
		return
	}
	rt.mu.Lock()
	rt.ToolCalls = append(rt.ToolCalls, tc)
	rt.mu.Unlock()
}

// StartTask begins execution of a new task（不限额，保持旧签名兼容）。
//
// 需要预算的调用方走 StartTaskBudget —— 这是硬闸唯一的通电入口。
func (r *TaskRunner) StartTask(taskID, instruction string, maxRetries int) {
	r.StartTaskBudget(taskID, instruction, maxRetries, 0)
}

// StartTaskBudget begins execution with a token budget.
//
// budgetTokens <= 0 表示不限额：此时 Budget 保持 nil，WithBudget 原样返回
// ctx，CallLLM 的入口闸/扣费都走「不限额」分支（不做任何比较）。
func (r *TaskRunner) StartTaskBudget(taskID, instruction string, maxRetries int, budgetTokens int64) {
	if maxRetries <= 0 {
		maxRetries = r.maxRetries
	}

	ctx, cancel := context.WithCancel(context.Background())
	// 预算先建、再挂 ctx：agent 主循环与所有 sub-turn 共用同一个指针，
	// atomic 计数因此是全局唯一的（多 goroutine 也不会各记各的）。
	var budget *reef.Budget
	if budgetTokens > 0 {
		budget = &reef.Budget{Limit: budgetTokens}
	}
	ctx = reef.WithBudget(ctx, budget)

	tc := reef.NewTaskContext(taskID, cancel)
	rt := &RunningTask{
		TaskID:      taskID,
		Instruction: instruction,
		Ctx:         tc.WithContext(ctx),
		CancelFunc:  cancel,
		TaskCtx:     tc,
		Status:      "running",
		Budget:      budget,
	}

	r.mu.Lock()
	r.tasks[taskID] = rt
	r.mu.Unlock()

	r.reportProgress(taskID, "started", 0, "")

	go r.runWithRetry(rt, maxRetries)
}

// runWithRetry executes the task with local retry logic.
func (r *TaskRunner) runWithRetry(rt *RunningTask, maxRetries int) {
	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		record := reef.AttemptRecord{
			AttemptNumber: attempt,
			StartedAt:     time.Now(),
			Status:        "failed",
		}

		result, err := r.runOnce(rt)
		record.EndedAt = time.Now()

		if err == nil {
			record.Status = "success"
			rt.mu.Lock()
			rt.Status = "completed"
			rt.Result = result
			rt.Attempts = append(rt.Attempts, record)
			rt.mu.Unlock()

			// Evolution: observe and record success
			r.recordEvolutionSuccess(rt, result)

			r.reportCompleted(rt.TaskID, result, record.EndedAt.Sub(record.StartedAt).Milliseconds())
			return
		}

		lastErr = err
		record.ErrorMessage = err.Error()
		rt.mu.Lock()
		rt.Attempts = append(rt.Attempts, record)
		rt.mu.Unlock()

		// Do not retry if cancelled
		if rt.Ctx.Err() == context.Canceled {
			r.logger.Info("task cancelled, aborting retries", slog.String("task_id", rt.TaskID))
			break
		}

		if attempt < maxRetries {
			delay := time.Duration(1<<attempt) * r.retryDelay
			if delay > 30*time.Second {
				delay = 30 * time.Second
			}
			r.logger.Info("retrying task",
				slog.String("task_id", rt.TaskID),
				slog.Int("attempt", attempt+1),
				slog.Duration("delay", delay))
			select {
			case <-time.After(delay):
			case <-rt.Ctx.Done():
				break
			}
		}
	}

	rt.mu.Lock()
	rt.Status = "failed"
	rt.Error = lastErr
	rt.mu.Unlock()

	// Evolution: observe and record failure
	r.recordEvolutionFailure(rt, lastErr)

	r.reportFailed(rt.TaskID, lastErr, rt.Attempts)
}

// runOnce executes a single attempt, respecting pause/resume signals.
func (r *TaskRunner) runOnce(rt *RunningTask) (string, error) {
	// Check for pause
	select {
	case <-rt.TaskCtx.IsPaused():
		r.reportProgress(rt.TaskID, "paused", 0, "")
		<-rt.TaskCtx.IsResumed()
		r.reportProgress(rt.TaskID, "running", 0, "resumed")
	default:
	}

	if r.exec == nil {
		return "", fmt.Errorf("no exec function configured")
	}
	return r.exec(rt.Ctx, rt.Instruction)
}

// CancelTask aborts a running task.
func (r *TaskRunner) CancelTask(taskID string) bool {
	r.mu.Lock()
	rt, ok := r.tasks[taskID]
	r.mu.Unlock()
	if !ok {
		return false
	}
	rt.CancelFunc()
	return true
}

// PauseTask signals a running task to pause.
func (r *TaskRunner) PauseTask(taskID string) bool {
	r.mu.Lock()
	rt, ok := r.tasks[taskID]
	r.mu.Unlock()
	if !ok {
		return false
	}
	select {
	case rt.TaskCtx.PauseCh <- struct{}{}:
		rt.mu.Lock()
		rt.Status = "paused"
		rt.mu.Unlock()
		return true
	default:
		return false
	}
}

// ResumeTask signals a paused task to resume.
func (r *TaskRunner) ResumeTask(taskID string) bool {
	r.mu.Lock()
	rt, ok := r.tasks[taskID]
	r.mu.Unlock()
	if !ok {
		return false
	}
	select {
	case rt.TaskCtx.ResumeCh <- struct{}{}:
		rt.mu.Lock()
		rt.Status = "running"
		rt.mu.Unlock()
		return true
	default:
		return false
	}
}

// GetTask returns a snapshot of a running task.
func (r *TaskRunner) GetTask(taskID string) *RunningTask {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.tasks[taskID]
}

// ---------------------------------------------------------------------------
// Reporting helpers
// ---------------------------------------------------------------------------

func (r *TaskRunner) reportProgress(taskID, status string, percent int, message string) {
	// 累计 token 消耗：只在有限额时填（不限额任务填 0，白板侧
	// `TokensUsed > 0` 的判据就不会误触软闸）。
	var used int64
	if rt := r.GetTask(taskID); rt != nil && rt.Budget != nil {
		used = rt.Budget.Used()
	}
	msg, _ := reef.NewMessage(reef.MsgTaskProgress, taskID, reef.TaskProgressPayload{
		TaskID:          taskID,
		Status:          status,
		ProgressPercent: percent,
		Message:         message,
		TokensUsed:      used,
	})
	_ = r.connector.Send(msg)
}

func (r *TaskRunner) reportCompleted(taskID, result string, execTimeMs int64) {
	msg, _ := reef.NewMessage(reef.MsgTaskCompleted, taskID, reef.TaskCompletedPayload{
		TaskID:          taskID,
		Result:          map[string]any{"text": result},
		ExecutionTimeMs: execTimeMs,
	})
	_ = r.connector.Send(msg)
}

func (r *TaskRunner) reportFailed(taskID string, err error, attempts []reef.AttemptRecord) {
	msg, _ := reef.NewMessage(reef.MsgTaskFailed, taskID, reef.TaskFailedPayload{
		TaskID:         taskID,
		ErrorType:      "escalated",
		ErrorMessage:   err.Error(),
		AttemptHistory: attempts,
	})
	_ = r.connector.Send(msg)
}

// ---------------------------------------------------------------------------
// Evolution hooks (best-effort, never fail the task)
// ---------------------------------------------------------------------------

// recordEvolutionSuccess builds an EvolutionSignal for a completed task,
// calls the observer and recorder if configured. Errors are logged but never
// propagated — evolution signal collection is best-effort.
func (r *TaskRunner) recordEvolutionSuccess(rt *RunningTask, result string) {
	if r.observer == nil {
		return
	}

	task := r.buildTaskFromRunning(rt)
	signal := &evolution.EvolutionSignal{
		Task:            task,
		Result:          &reef.TaskResult{Text: result},
		AttemptHistory:  rt.Attempts,
		ToolCallSummary: rt.ToolCalls,
	}

	events, err := r.observer.ObserveTaskCompleted(context.Background(), signal)
	if err != nil {
		r.logger.Warn("observer failed on task completion", slog.String("task_id", rt.TaskID), slog.String("error", err.Error()))
		return
	}

	r.recordEvents(events)
}

// recordEvolutionFailure builds an EvolutionSignal for a failed task,
// calls the observer and recorder if configured. Errors are logged but never
// propagated.
func (r *TaskRunner) recordEvolutionFailure(rt *RunningTask, taskErr error) {
	if r.observer == nil {
		return
	}

	task := r.buildTaskFromRunning(rt)
	signal := &evolution.EvolutionSignal{
		Task:            task,
		TaskErr:         &reef.TaskError{Type: "escalated", Message: taskErr.Error()},
		AttemptHistory:  rt.Attempts,
		ToolCallSummary: rt.ToolCalls,
	}

	events, err := r.observer.ObserveTaskFailed(context.Background(), signal)
	if err != nil {
		r.logger.Warn("observer failed on task failure", slog.String("task_id", rt.TaskID), slog.String("error", err.Error()))
		return
	}

	r.recordEvents(events)
}

// recordEvents sends events to the recorder. Each Record call is independent;
// errors are logged but do not fail the task.
func (r *TaskRunner) recordEvents(events []*evolution.EvolutionEvent) {
	if r.recorder == nil {
		return
	}
	for _, event := range events {
		if err := r.recorder.Record(event); err != nil {
			r.logger.Warn("recorder failed to record event",
				slog.String("event_id", event.ID),
				slog.String("error", err.Error()))
		}
	}
}

// buildTaskFromRunning constructs a minimal reef.Task from a RunningTask
// for use in EvolutionSignal. It is a shallow copy with only the fields
// needed by the observer.
func (r *TaskRunner) buildTaskFromRunning(rt *RunningTask) *reef.Task {
	return &reef.Task{
		ID:             rt.TaskID,
		Instruction:    rt.Instruction,
		Status:         reef.TaskStatus(rt.Status),
		AssignedClient: "", // filled by caller if needed
		AttemptHistory: rt.Attempts,
	}
}

// ActiveTaskIDs returns the IDs of tasks this client is currently executing.
//
// The connector reports these on every heartbeat so the server can renew their
// leases. Filtering on Status matters: the tasks map retains finished entries
// (for query_task), but a finished task must not keep a lease alive.
func (r *TaskRunner) ActiveTaskIDs() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.tasks))
	for id, rt := range r.tasks {
		if rt == nil {
			continue
		}
		rt.mu.Lock()
		st := rt.Status
		rt.mu.Unlock()
		if st == "running" || st == "paused" {
			out = append(out, id)
		}
	}
	return out
}
