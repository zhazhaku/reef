package server

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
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

// gateCacheTTL 是「已被拒绝」这一结论的缓存时长。
//
// 为什么不缓存放行结论的过期：gate_approval 是单向的（批准了不会撤销），
// 所以 admitted=true 一旦成立就一直成立，可以用到任务结束。
//
// 拒绝不一样 —— 人可能刚点完 approve，缓存一分钟内的旧拒绝会让人以为按钮没生效。
// 60 秒足够短到不误导，也足够长到挡住一轮派发里的重复查询。
const gateCacheTTL = 60 * time.Second

type gateCacheEntry struct {
	admitted bool
	reason   string
	at       time.Time
}

// gateCache 是 gate 结论的进程内缓存。
//
// 存在的直接原因：TryDispatch 对每个 queued 任务都要问一次白板。远端模式下
// 那是一次 HTTP（实测 50-500ms，WG 抖动时更久）。一轮派发 20 个任务就是
// 10 秒，而结论几乎不变。
type gateCache struct {
	mu  sync.Mutex
	m   map[string]gateCacheEntry
	ttl time.Duration
}

func newGateCache(ttl time.Duration) *gateCache {
	if ttl <= 0 {
		ttl = gateCacheTTL
	}
	return &gateCache{m: make(map[string]gateCacheEntry), ttl: ttl}
}

func (c *gateCache) get(taskID string) (gateCacheEntry, bool) {
	if c == nil {
		return gateCacheEntry{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[taskID]
	if !ok {
		return gateCacheEntry{}, false
	}
	// 放行结论永不过期；拒绝结论按 TTL 过期，给人工审批留窗口。
	if !e.admitted && time.Since(e.at) > c.ttl {
		delete(c.m, taskID)
		return gateCacheEntry{}, false
	}
	return e, true
}

func (c *gateCache) put(taskID string, admitted bool, reason string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.m[taskID] = gateCacheEntry{admitted: admitted, reason: reason, at: time.Now()}
}

// forget 在任务终态时清掉，避免长期运行把无界增长。
func (c *gateCache) forget(taskID string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.m, taskID)
}

func (c *gateCache) len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.m)
}

// gateAdmit 是 GateAdmitter.GateAdmitted 的缓存包装。
//
// 🔑 它与原实现的唯一区别：**区分「白板明确拒绝」和「白板不可达」**。
//
//	明确拒绝 → 缓存（拒绝带 TTL，放行永久）
//	不可达   → 不缓存，原样返回 false
//
// 后者保证白板一恢复，任务马上能继续；前者保证一轮派发里不重复发 HTTP。
//
// 注意：这个函数只负责「问到了什么、怎么记」。至于「要不要问」，由调用方
// 根据 task.GateRequired 决定 —— gate_required=false 的任务根本不该进这里。
func (s *Scheduler) gateAdmit(gb GateAdmitter, taskID string) (bool, string) {
	if e, ok := s.gateCache.get(taskID); ok {
		return e.admitted, e.reason
	}

	admitted, reason := gb.GateAdmitted(taskID)

	// 不可达不是结论，是失败。不缓存 —— 否则白板恢复后仍会拿旧结论拦人。
	if strings.HasPrefix(reason, GateUnreachablePrefix) {
		return false, reason
	}

	s.gateCache.put(taskID, admitted, reason)
	return admitted, reason
}

type Scheduler struct {
	registry *Registry
	queue    Queue
	logger   *slog.Logger

	// dispatchMu 串行化 TryDispatch。见 TryDispatch 的注释：Peek 到取走之间
	// 隔着一次 HTTP gate 查询，多个调用点并发进来会互相错位弹出别的任务。
	dispatchMu sync.Mutex

	// gateBoard 非 nil 时，TryDispatch / ClaimAndDispatch 在挑 client 之前
	// 先问一句「这个任务允许派发吗」。
	gateBoard GateAdmitter

	// gateCache 缓存白板给出的 gate 结论，避免同一轮派发里对同一个任务
	// 反复发 HTTP。**不可达的结论不进缓存** —— 见 gateAdmit。
	gateCache *gateCache

	// ledger 非 nil 时，创建/完成这类"记账"事件走异步队列（P3）。
	// 它只在远端白板模式装配 —— 本地 *Board 是纯内存 + 本地文件，写一次是微秒级，
	// 异步反而把「写完就能读到」这个性质弄丢了。
	ledger *AsyncLedgerWriter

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
		gateCache:          newGateCache(gateCacheTTL),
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

// SetLedgerWriter 注入异步账本写入器（P3）。
//
// 传 nil 表示「记账走同步路径」，与改动前完全一致 —— 本地白板模式就是 nil。
func (s *Scheduler) SetLedgerWriter(w *AsyncLedgerWriter) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ledger = w
}

// ledgerWriter 在锁内读一次，避免调用点各自读字段（TryDispatch 不持 s.mu）。
func (s *Scheduler) ledgerWriter() *AsyncLedgerWriter {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.ledger
}

// recordTaskCreated 把任务创建事实写进账本。
//
// 配置了异步 writer 时只入队（毫秒级返回）；否则同步写（本地白板微秒级，够快）。
//
// 为什么这一步值得异步：远端模式下它是一次 HTTP，正常 50-500ms、WG 抖动时 12 秒超时。
// 2026-11-29 实测白板不可达时，任务能跑（P1 生效）但创建事实一条都没落账，
// 重启后完全无法追溯 —— P3 就是要消掉这个窗口。
func (s *Scheduler) recordTaskCreated(task *reef.Task) error {
	if lw := s.ledgerWriter(); lw != nil {
		lw.Enqueue(ledgerJob{Op: "task_created", TaskID: task.ID, Task: task})
		return nil
	}
	gb := s.gate()
	if gb == nil {
		return nil
	}
	return gb.RecordTaskCreated(task)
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
	//
	// 配置了异步 writer 时这里只入队，立刻返回 —— 大文件传输/白板抖动
	// 都不再让提交等 HTTP。没配时走同步，行为与改动前一致。
	//
	// 注意一个可观察的副作用：异步化之后，「刚提交的门控任务」可能在同一轮
	// TryDispatch 里查不到 task_created，从而被挂起到下一轮。这不是 bug ——
	// 任务没丢，只是晚几秒派发；换来的是提交路径不再被账本延迟拖住。
	if err := s.recordTaskCreated(task); err != nil {
		s.logger.Warn("record task_created failed",
			slog.String("task_id", task.ID),
			slog.String("error", err.Error()))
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
//
// 全程持 dispatchMu：这个函数有 6 个调用点（Submit / 任务完成 / gate approve /
// reassign / expire / 手动），任何两个并发进来都会出问题 —— 因为 Peek 和
// 取走之间隔着 gb.GateAdmitted() 这个 HTTP 调用（远端白板要 50-500ms），
// 窗口里别的 goroutine 完全可能把同一个任务先取走。此时本轮的 Dequeue 会弹出
// 队列里**另一个**任务，而那个任务从未被派发、也不在 unmatchable 里 → 永久消失。
// 这解释了「pending 但 queued=0」的现象（2026-11-25 复现两次）。
func (s *Scheduler) TryDispatch() {
	s.dispatchMu.Lock()
	defer s.dispatchMu.Unlock()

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

		// 任务级 gate 准入：只有**声明了门控**的任务才需要问白板。
		//
		// 🔑 P1 的关键改动：以前这里无条件调用 gb.GateAdmitted()，而
		// RemoteBoard 在白板不可达时 fail-closed 返回 false —— 结果是白板一挂，
		// 连 gate_required=false、根本不需要门控的任务也被一起拦下，整个集群停摆。
		//
		// 现在 gate_required=false 的任务完全不碰这个分支：它的派发与白板是否
		// 可达无关。需要门控的任务仍然 fail-closed（挂起而不是抢跑），但只挂
		// 它自己，不牵连别人。
		if task.GateRequired {
			if gb := s.gate(); gb != nil {
				if admitted, reason := s.gateAdmit(gb, task.ID); !admitted {
					// 按 ID 移除而不是 Dequeue()：Dequeue 弹的是堆顶，不保证是这一次
					// Peek 到的任务；Remove 精确且返回是否真的移除了。
					if !s.queue.Remove(task.ID) {
						s.logger.Debug("tryDispatch: task already taken by another path",
							slog.String("task_id", task.ID))
						continue
					}
					unmatchable = append(unmatchable, task)
					s.logger.Debug("tryDispatch: task gate not admitted",
						slog.String("task_id", task.ID),
						slog.String("reason", reason))
					continue
				}
			}
		}

		client := s.matchClient(task, excludeID)
		if client == nil {
			// Can't match this task right now — remove from queue and hold aside
			if !s.queue.Remove(task.ID) {
				s.logger.Debug("tryDispatch: task already taken by another path",
					slog.String("task_id", task.ID))
				continue
			}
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

		if !s.queue.Remove(task.ID) {
			s.logger.Debug("tryDispatch: task already taken by another path",
				slog.String("task_id", task.ID))
			continue
		}

		if err := s.dispatch(task, client); err != nil {
			// Dispatch failed — re-enqueue this task and stop.
			// Enqueue 的错误以前被丢弃，队列满（maxLen）时会静默丢任务。
			if enqErr := s.queue.Enqueue(task); enqErr != nil {
				s.logger.Error("tryDispatch: re-enqueue after dispatch failure lost the task",
					slog.String("task_id", task.ID),
					slog.String("dispatch_error", err.Error()),
					slog.String("enqueue_error", enqErr.Error()))
			}
			break
		}
	}

	// Put unmatchable tasks back into the queue (preserving order)
	for _, t := range unmatchable {
		if err := s.queue.Enqueue(t); err != nil {
			s.logger.Error("tryDispatch: failed to re-enqueue unmatchable task",
				slog.String("task_id", t.ID),
				slog.String("error", err.Error()))
		}
	}

	// 自检：Queued 状态的任务必须都在调度队列里。
	// 必须放在重入队之后 —— 否则 unmatchable 的任务会被误报。
	s.verifyQueueConsistency()
}

// verifyQueueConsistency 找出「状态是 Queued、但不在调度队列里」的任务并告警。
//
// 为什么需要这一层：2026-11-25 发现过 unmatchable 任务被 Dequeue 顺手弹出后
// 永久消失（已用 dispatchMu + Remove(taskID) 修掉），但生产上 r12 那次
// `queued=0 而 load=2/capacity=3` 的成因至今没有完全定位。
// 既然不能保证它绝不再发生，至少要让它可见 —— 否则任务静默消失，
// 人只能从「提交了但一直不动」反推，中间隔了多久全凭运气。
//
// 只告警，不自动修复：自动把任务塞回队列有重复派发的风险
// （同一任务可能正在 dispatch 的窗口里），留给日志 + 人工判断更安全。
// 返回缺失的 task_id 列表，便于单测断言；调用方一般忽略返回值。
func (s *Scheduler) verifyQueueConsistency() []string {
	inQueue := make(map[string]struct{}, s.queue.Len())
	for _, t := range s.queue.Snapshot() {
		inQueue[t.ID] = struct{}{}
	}

	missing := make([]string, 0, 4)
	for _, t := range s.TasksSnapshot() {
		if t.Status != reef.TaskQueued {
			continue
		}
		if _, ok := inQueue[t.ID]; ok {
			continue
		}
		missing = append(missing, t.ID)
	}

	if len(missing) == 0 {
		return nil
	}
	s.logger.Warn("scheduler: tasks are Queued but missing from dispatch queue",
		slog.Int("missing_count", len(missing)),
		slog.Int("queue_len", len(inQueue)),
		slog.Any("task_ids", missing))
	return missing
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
	defer s.gateCache.forget(taskID) // 终态后不再需要 gate 结论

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
	defer s.gateCache.forget(taskID) // 终态后不再需要 gate 结论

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
	defer s.gateCache.forget(taskID) // 终态后不再需要 gate 结论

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
	// 同样只看声明了门控的任务 —— 见 TryDispatch 里同一处判断的注释。
	if task.GateRequired {
		if gb := s.gateBoard; gb != nil {
			if admitted, reason := s.gateAdmit(gb, taskID); !admitted {
				// 注意：本函数用 defer s.mu.Unlock()，这里不能再显式解锁（会 double-unlock panic）。
				return false, "", fmt.Errorf("gate not approved: %s", reason)
			}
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
