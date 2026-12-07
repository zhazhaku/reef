package client

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/zhazhaku/reef/pkg/reef"
	"github.com/zhazhaku/reef/pkg/reef/evolution"
	"os/exec"
	"strings"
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

	// GateRequired / GateScript 是任务级验收脚本（随派发下发）。
	// 与 agent 侧的 finish_gate 区别：
	//   finish_gate 管「这个 turn 有没有资格结束」（每轮都跑）
	//   task gate   管「这个任务的产物够不够格」（只在任务完成时跑一次）
	GateRequired bool
	GateScript   string
	// gate 执行结果，由 runOnce 填，reportCompleted 读
	GateOK     bool
	GateFailed string

	mu sync.Mutex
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
	r.StartTaskGate(taskID, instruction, maxRetries, budgetTokens, false, "")
}

// StartTaskGate 是 StartTaskBudget 的超集：额外接收任务级验收脚本。
//
// 为什么要单独开一个方法而不是改签名：StartTaskBudget 已在多处被调用，
// 改签名会把所有调用点都卷进来；新增方法 + 旧方法委托，改动面最小。
//
// gate 的执行时机是「任务成功之后、上报 completed 之前」——
// 因为判据要看的是这个任务产出的文件，产物没出来跑 gate 没有意义。
func (r *TaskRunner) StartTaskGate(taskID, instruction string, maxRetries int, budgetTokens int64, gateRequired bool, gateScript string) {
	if maxRetries <= 0 {
		maxRetries = r.maxRetries
	}

	ctx, cancel := context.WithCancel(context.Background())
	// 预算先建、再挂 ctx：agent 主循环与所有 sub-turn 共用同一个指针，
	// atomic 计数因此是全局唯一的（多 goroutine 也不会各记各的）。
	//
	// 无论是否设限额都要构造：Limit=0 表示「不熔断但记账」。
	// 旧实现 budgetTokens<=0 时 budget 为 nil，于是不限额任务完全不采集
	// token 消耗 —— 那是 2026-12-02 做预算建议表时发现的数据空洞。
	var budget *reef.Budget = &reef.Budget{Limit: budgetTokens}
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

		GateRequired: gateRequired,
		GateScript:   gateScript,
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

			// 任务级 gate：产物出来了才跑，失败就上报 false（server 侧决定重排还是升级）
			if rt.GateRequired && rt.GateScript != "" {
				ok, failed, tail := runTaskGate(rt.GateScript)
				rt.mu.Lock()
				rt.GateOK = ok
				rt.GateFailed = failed
				rt.mu.Unlock()
				r.logger.Info("task gate executed",
					"task_id", rt.TaskID,
					"script", rt.GateScript,
					"ok", ok,
					"failed_ids", failed,
					"output_tail", tail)
			}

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
	// gate 结果从 RunningTask 里取（runOnce 已填）
	var gateOK bool
	var gateFailed string
	var tokensUsed int64
	r.mu.Lock()
	if rt, ok := r.tasks[taskID]; ok {
		rt.mu.Lock()
		gateOK = rt.GateOK
		gateFailed = rt.GateFailed
		rt.mu.Unlock()
		// 任务级累计消耗（含所有 sub-turn）。Budget 现在总是非 nil，
		// 所以不限额任务也能上报真实用量 —— 这是预算建议表的数据源。
		if rt.Budget != nil {
			tokensUsed = rt.Budget.Used()
		}
	}
	r.mu.Unlock()

	// 任务结束时补一条 progress，把最终累计 token 交给白板。
	//
	// 为什么必须有这条：reportProgress 原本只在 started / paused / resumed
	// 三个时刻调用，而 started 时 tokens 必然还是 0 —— 于是 board 侧的
	// 预算软闸（95% 预警 / 100% 熔断，board.go 的预算段）从来没有拿到过
	// 非零的 tokens_used，**实际上从未生效过**。实测 task-7-mx5obdm2 消耗
	// 5,208 tokens，但账本里 task_progress 的 payload 只有 {"status":"started"}。
	//
	// 这条补发同时解决两件事：
	//   ① 即使 server 还是旧版本（不认识 TaskCompletedPayload.TokensUsed），
	//      用量也能通过 progress 通道落进账本 —— P3 的数据源不再空
	//   ② 软闸的 tokens_used 判据终于有输入（它在 progressGap 节流之前判定，
	//      所以即使这条 progress 被节流丢弃，熔断逻辑照样生效）
	if tokensUsed > 0 {
		r.reportProgress(taskID, "running", 100, "")
	}

	msg, _ := reef.NewMessage(reef.MsgTaskCompleted, taskID, reef.TaskCompletedPayload{
		TaskID:          taskID,
		Result:          map[string]any{"text": result},
		ExecutionTimeMs: execTimeMs,
		TokensUsed:      tokensUsed,
		GateOK:          gateOK,
		GateFailed:      gateFailed,
	})
	_ = r.connector.Send(msg)
}

// runTaskGate 执行任务级验收脚本，返回 (ok, failedIDs, outputTail)。
//
// 判据约定（与 .reef/gates/*/check.sh 一致）：
//
//	exit 0            → 通过
//	exit != 0         → 失败，输出里的 `FAIL <id>` 行提供 failed_ids
//	脚本不存在/超时    → 视为失败（宁可卡住让人看一眼，也不能静默放行）
//
// 为什么要 30 秒兜底超时：判据脚本里可能有 curl/ping 之类的网络操作，
// 隧道抖动时会卡很久，把整个任务的完成上报一起拖住。
func runTaskGate(script string) (bool, string, string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, "sh", script)
	out, err := cmd.CombinedOutput()
	text := string(out)
	tail := text
	if len(tail) > 500 {
		tail = tail[len(tail)-500:]
	}

	if err == nil {
		return true, "", tail
	}

	ids := make([]string, 0, 4)
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "FAIL ") {
			if id := strings.TrimSpace(strings.TrimPrefix(line, "FAIL ")); id != "" {
				ids = append(ids, id)
			}
		}
	}
	return false, strings.Join(ids, ","), tail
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
