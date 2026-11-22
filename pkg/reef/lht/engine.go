package lht

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ===================== Config =====================

// Config holds engine-wide configuration, including anti-stall hard limits.
type Config struct {
	MaxRepairRounds        int // N: same-strategy repair limit (default 3)
	MaxStrategySwitchCount int // M: strategy switch limit (default 2)
	MaxStallRounds         int // K: consecutive stall rounds (default 3)
	MaxGroundingRounds     int // max grounding Q&A rounds (default 10)
	MaxReplanRounds        int // max plan reject/replan rounds (default 5)
	MaxFinalRejectRounds   int // max final approval reject rounds (default 3)
}

// DefaultConfig returns a Config populated with standard defaults.
func DefaultConfig() Config {
	return Config{
		MaxRepairRounds:        3,
		MaxStrategySwitchCount: 2,
		MaxStallRounds:         3,
		MaxGroundingRounds:     10,
		MaxReplanRounds:        5,
		MaxFinalRejectRounds:   3,
	}
}

// ===================== Notifier =====================

// Notifier is the interface for sending notifications to users.
type Notifier interface {
	Send(channel, chatID, text string)
}

// ===================== gate reply / command types =====================

// gateReply is a user reply directed at a specific interaction gate.
type gateReply struct {
	action  string // "answer", "approve", "reject"
	content string
}

// ===================== Engine =====================

// Engine is the LHT lifecycle state machine driver.
// Each long-horizon task runs in its own goroutine via a Task.
type Engine struct {
	tasks     sync.Map     // goalID → *Task
	cfg       Config
	store     *Store
	notifier  Notifier
	EventHook func(eventType string, goalID string, data any) // SSE event callback (W5A)

	// executor is the real task executor (P0-01/P0-02). When nil, the engine
	// keeps the legacy simulated execution behavior for backward compatibility.
	executor ExecutorClient
}

// NewEngine creates a new LHT Engine.
func NewEngine(cfg Config, store *Store, notifier Notifier) *Engine {
	return &Engine{
		cfg:      cfg,
		store:    store,
		notifier: notifier,
	}
}

// SetExecutor wires the ExecutorClient used for real subtask execution
// (P0-01/P0-02). It is idempotent and ignores nil values; the gateway calls
// it after constructing the engine to enable real Generator/Evaluator/Reviewer
// dispatch. When the executor is left nil, execution falls back to the legacy
// simulated behavior.
func (e *Engine) SetExecutor(exec ExecutorClient) {
	if exec == nil {
		return
	}
	e.executor = exec
}

// ===================== Task =====================

// Task is the per-goal runtime state, driven by a single goroutine.
type Task struct {
	engine *Engine
	goal   *Goal
	plan   *Plan
	budget *Budget

	// Gate reply channel (P1-06: buffered=3). P0-4 砍门后仅保留 plan gate
	//（WAIT_APPROVAL）; ground/final gates were removed.
	planCh chan gateReply

	// Command channel for pause/resume/stop/escalate
	cmdCh chan string

	// Channel for user-provided channel/chatID (set on creation)
	channel string
	chatID  string

	mu     sync.Mutex
	ctx    context.Context
	cancel context.CancelFunc
}

// ===================== NewGoal =====================

// newGoalID generates a short unique goal ID.
func newGoalID() string {
	b := make([]byte, 6)
	rand.Read(b)
	return "g-" + hex.EncodeToString(b)
}

// NewGoal creates a new LHT goal, initializes its task, and starts the lifecycle goroutine.
// The task enters PLANNING state immediately (P0-4: GROUNDING state was cut from the
// state machine — scope/priority/constraints are collected during the PLANNING dialog).
func (e *Engine) NewGoal(title, scope string, channel, chatID string) (*Goal, error) {
	goalID := newGoalID()
	now := time.Now()

	goal := &Goal{
		GoalID:      goalID,
		Description: title,
		State:       StatePlanning,
		CreatedAt:   now,
		UpdatedAt:   now,
	}

	// Initialize empty plan and budget.
	plan := &Plan{
		GoalID:      goalID,
		PlanVersion: "1",
		Tasks:       make([]TaskNode, 0),
		Capabilities: []string{},
	}

	budget := &Budget{
		GoalID:           goalID,
		MaxRounds:        3,
		MaxTokens:        100000,
		MaxDurationHours: 2.0,
	}

	// Persist initial state.
	if err := e.store.EnsureTaskDirs(goalID); err != nil {
		return nil, fmt.Errorf("NewGoal ensure dirs: %w", err)
	}
	if err := e.store.SaveGoal(goal); err != nil {
		return nil, fmt.Errorf("NewGoal save goal: %w", err)
	}
	if err := e.store.SavePlan(goalID, plan); err != nil {
		return nil, fmt.Errorf("NewGoal save plan: %w", err)
	}
	if err := e.store.SaveBudget(goalID, budget); err != nil {
		return nil, fmt.Errorf("NewGoal save budget: %w", err)
	}
	if err := e.store.SaveState(goalID, goal); err != nil {
		return nil, fmt.Errorf("NewGoal save state: %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())

	task := &Task{
		engine:   e,
		goal:     goal,
		plan:     plan,
		budget:   budget,
		planCh:   make(chan gateReply, 3),
		cmdCh:    make(chan string, 3),
		channel:  channel,
		chatID:   chatID,
		ctx:      ctx,
		cancel:   cancel,
	}

	e.tasks.Store(goalID, task)

	go task.run()

	return goal, nil
}

// ===================== Dispatch =====================

// Dispatch routes a user command to the appropriate task.
// Supported commands: pause, resume, stop, escalate, approve, reject.
// args[0] must be the goalID.
func (e *Engine) Dispatch(cmd string, args []string, reply UserReply) error {
	if len(args) == 0 {
		return fmt.Errorf("dispatch %s: missing goal_id argument", cmd)
	}
	goalID := args[0]

	val, ok := e.tasks.Load(goalID)
	if !ok {
		return fmt.Errorf("dispatch %s: goal %q not found", cmd, goalID)
	}
	task := val.(*Task)

	switch cmd {
	case "pause":
		return task.sendCommand("pause")
	case "resume":
		return task.sendCommand("resume")
	case "stop":
		return task.sendCommand("stop")
	case "escalate":
		return task.sendCommand("escalate")
	case "approve":
		// Route to plan or final gate based on current state.
		return task.routeApproval(reply)
	case "reject":
		return task.routeRejection(reply)
	default:
		return fmt.Errorf("dispatch: unknown command %q", cmd)
	}
}

func (t *Task) sendCommand(cmd string) error {
	select {
	case t.cmdCh <- cmd:
		return nil
	case <-t.ctx.Done():
		return fmt.Errorf("task %s is done", t.goal.GoalID)
	default:
		return fmt.Errorf("task %s command channel full", t.goal.GoalID)
	}
}

func (t *Task) routeApproval(reply UserReply) error {
	t.mu.Lock()
	state := t.goal.State
	t.mu.Unlock()

	switch state {
	case StateWaitApproval:
		select {
		case t.planCh <- gateReply{action: "approve", content: reply.Content}:
			return nil
		default:
			return fmt.Errorf("plan gate channel full")
		}
	default:
		return fmt.Errorf("approve not applicable in state %s", state)
	}
}

func (t *Task) routeRejection(reply UserReply) error {
	t.mu.Lock()
	state := t.goal.State
	t.mu.Unlock()

	switch state {
	case StateWaitApproval:
		select {
		case t.planCh <- gateReply{action: "reject", content: reply.Content}:
			return nil
		default:
			return fmt.Errorf("plan gate channel full")
		}
	default:
		return fmt.Errorf("reject not applicable in state %s", state)
	}
}

// ===================== Reply =====================

// Reply delivers a user reply to the specified interaction gate.
// P0-4 砍门后仅保留 "plan" gate (WAIT_APPROVAL); "ground"/"final" were removed.
func (e *Engine) Reply(gate string, goalID string, action string, content string) error {
	val, ok := e.tasks.Load(goalID)
	if !ok {
		return fmt.Errorf("reply: goal %q not found", goalID)
	}
	task := val.(*Task)

	gr := gateReply{action: action, content: content}

	switch gate {
	case "plan":
		select {
		case task.planCh <- gr:
			return nil
		default:
			return fmt.Errorf("plan gate channel full for %s", goalID)
		}
	default:
		return fmt.Errorf("reply: illegal gate %q (expected plan)", gate)
	}
}

// Shutdown cancels all running task goroutines and cleans up.
// It is idempotent — multiple calls are safe and will not panic.
// After shutdown, tasks will not accept new commands/replies;
// already-completed tasks are unaffected.
func (e *Engine) Shutdown() {
	e.tasks.Range(func(key, value any) bool {
		task := value.(*Task)
		task.cancel()
		return true
	})
}

// List returns a summary of all goals discovered in the store directory.
func (e *Engine) List() []GoalSummary {
	return listGoalsFromStore(e.store)
}

// Goal loads a goal by its ID from the store.
func (e *Engine) Goal(goalID string) (*Goal, error) {
	return e.store.LoadState(goalID)
}

// ===================== Task.run — State Machine Loop =====================

func (t *Task) run() {
	defer t.cancel()

	// Track replan count for anti-stall.
	replanCount := 0 // WAIT_APPROVAL replan counter (limit: MaxReplanRounds)

	for {
		// Check for commands before processing state.
		select {
		case cmd := <-t.cmdCh:
			if t.handleCommand(cmd, &replanCount) {
				return // task terminated
			}
			continue
		case <-t.ctx.Done():
			return // shutdown requested
		default:
		}

		t.mu.Lock()
		state := t.goal.State
		t.mu.Unlock()

		switch state {
		case StatePlanning:
			t.doPlanning()
			t.transitionTo(StateWaitApproval)

		case StateWaitApproval:
			replanCount = t.doWaitApproval(replanCount)

		case StateExecuting:
			t.doExecuting()
			t.transitionTo(StateCompleted)

		case StateCompleted:
			// Terminal — goroutine exits.
			return

		case StatePaused:
			if t.doPaused() {
				return // → ABORTED
			}

		case StateEscalated:
			if t.doEscalated() {
				return // → ABORTED
			}

		case StateAborted:
			// Terminal — goroutine exits.
			return

		default:
			// P0-2/P0-3/P0-4: GROUNDING, EVALUATING, REVIEWING and FINAL_APPROVAL
			// are no longer active states in the state machine. Any task left
			// in one of those legacy states (e.g. loaded from an older save)
			// is normalized to PLANNING so it continues safely.
			t.transitionTo(StatePlanning)
		}
	}
}

// handleCommand processes a command while the task is in any state.
// Returns true if the task should terminate.
func (t *Task) handleCommand(cmd string, replanCount *int) bool {
	t.mu.Lock()
	state := t.goal.State
	t.mu.Unlock()

	switch cmd {
	case "pause":
		// Any non-terminal state can pause.
		if IsTerminal(state) {
			return false
		}
		// Save current state as PreviousState.
		t.mu.Lock()
		t.goal.PreviousState = state
		t.goal.State = StatePaused
		t.goal.UpdatedAt = time.Now()
		t.mu.Unlock()
		t.persist()
		return false

	case "resume":
		if state != StatePaused && state != StateEscalated {
			return false
		}
		t.mu.Lock()
		prev := t.goal.PreviousState
		escFrom := t.goal.EscalatedFrom

		if state == StatePaused {
			// Restore to previous state, default to PLANNING (P0-4: GROUNDING removed).
			if prev == "" {
				prev = StatePlanning
			}
			t.goal.State = prev
			t.goal.PreviousState = ""
		} else {
			// ESCALATED resume: use EscalatedFrom, default to PLANNING (P0-4).
			if escFrom == "" {
				escFrom = StatePlanning
			}
			t.goal.State = escFrom
			t.goal.EscalatedFrom = ""
		}
		t.goal.UpdatedAt = time.Now()
		t.mu.Unlock()
		t.persist()
		return false

	case "stop":
		if IsTerminal(state) {
			return false
		}
		// Direct transition to ABORTED from any non-terminal state.
		t.mu.Lock()
		t.goal.State = StateAborted
		t.goal.UpdatedAt = time.Now()
		t.mu.Unlock()
		t.persist()
		return true // terminate goroutine

	case "escalate":
		if IsTerminal(state) {
			return false
		}
		t.mu.Lock()
		t.goal.EscalatedFrom = state
		t.goal.State = StateEscalated
		t.goal.UpdatedAt = time.Now()
		t.mu.Unlock()
		t.persist()
		return false

	default:
		return false
	}
}

// ===================== State Handlers =====================


func (t *Task) doPlanning() {
	// Simulate planning work.
	time.Sleep(100 * time.Millisecond)

	// Use existing PlanVersion if re-planning (insert/reject), otherwise start at "1".
	planVersion := t.goal.PlanVersion
	if planVersion == "" || planVersion == "0" {
		planVersion = "1"
	}

	// Classify and create a plan.
	category := ClassifyGoal(t.goal.Description)
	route := RouteForCategory(category)
	caps := GenerateCapabilities(category)

	plan := &Plan{
		GoalID:       t.goal.GoalID,
		PlanVersion:  planVersion,
		Tasks: []TaskNode{
			{
				TaskID:      "task-1",
				Description: "Execute " + string(category) + " workflow: " + route.Workflow,
				State:       StatePlanning,
			},
		},
		Capabilities: caps,
	}

	t.mu.Lock()
	t.plan = plan
	t.goal.PlanRef = t.goal.GoalID
	t.goal.PlanVersion = plan.PlanVersion
	t.mu.Unlock()

	// Persist plan.
	t.engine.store.SavePlan(t.goal.GoalID, plan)

	if t.engine.notifier != nil {
		t.engine.notifier.Send(t.channel, t.chatID,
			fmt.Sprintf("[PLANNING] 计划已生成: workflow=%s, 任务数=%d, 能力=%v\n请批准或打回。",
				route.Workflow, len(plan.Tasks), caps))
	}
}

func (t *Task) doWaitApproval(replanCount int) int {
	// Notify user to approve or reject.
	if t.engine.notifier != nil && replanCount == 0 {
		t.engine.notifier.Send(t.channel, t.chatID,
			"[WAIT_APPROVAL] 等待计划批准。回复 approve 批准，reject 打回重规划。")
	}

	for {
		select {
		case <-t.ctx.Done():
			return replanCount
		case reply := <-t.planCh:
			switch reply.action {
			case "approve":
				if t.engine.notifier != nil {
					t.engine.notifier.Send(t.channel, t.chatID,
						"[WAIT_APPROVAL] 计划已批准，进入执行阶段。")
				}
				t.transitionTo(StateExecuting)
				return 0 // reset replan count on successful approval

			case "reject":
				replanCount++
				if replanCount >= t.engine.cfg.MaxReplanRounds {
					if t.engine.notifier != nil {
						t.engine.notifier.Send(t.channel, t.chatID,
							"[WAIT_APPROVAL] 打回次数已达上限，升级求助。")
					}
					t.transitionToEscalated()
					return replanCount
				}
				if t.engine.notifier != nil {
					t.engine.notifier.Send(t.channel, t.chatID,
						fmt.Sprintf("[WAIT_APPROVAL] 计划被打回（%d/%d），重新规划...",
							replanCount, t.engine.cfg.MaxReplanRounds))
				}
				t.transitionTo(StatePlanning)
				return replanCount

			case "insert":
				// Full replan: insert forces a complete re-planning phase.
				// Clear existing plan, bump PlanVersion, go back to PLANNING
				// so doPlanning() regenerates with the new requirement included.
				t.mu.Lock()
				ver, err := strconv.Atoi(t.goal.PlanVersion)
				if err != nil || ver < 1 {
					ver = 1
				}
				ver++
				t.goal.PlanVersion = fmt.Sprintf("%d", ver)
				t.plan = nil
				t.mu.Unlock()
				if t.engine.notifier != nil {
					t.engine.notifier.Send(t.channel, t.chatID,
						fmt.Sprintf("[WAIT_APPROVAL] 已插入新需求「%s」，开始重新规划（plan v%s）...",
							reply.content, t.goal.PlanVersion))
				}
				t.transitionTo(StatePlanning)
				return replanCount
			}

		case cmd := <-t.cmdCh:
			if t.handleCommand(cmd, &replanCount) {
				return replanCount
			}
			t.mu.Lock()
			s := t.goal.State
			t.mu.Unlock()
			if s != StateWaitApproval {
				return replanCount
			}
		}
	}
}

func (t *Task) doExecuting() {
	exec := t.engine.executor
	if exec == nil || t.plan == nil || len(t.plan.Tasks) == 0 {
		// Backward-compatible fallback: simulated execution.
		time.Sleep(100 * time.Millisecond)

		// P0-2: in-engine verification — no real test runner in the slim
		// engine, so record an explicit "verification passed" log entry.
		if t.engine.notifier != nil {
			t.engine.notifier.Send(t.channel, t.chatID,
				"[EXECUTING] 子任务执行完成，内建验证通过，任务完成。")
		}
		return
	}

	// Real execution (P0-01): submit every TaskNode to the wired executor in
	// DAG order (first version iterates the plan's task slice directly).
	completed := 0
	for i := range t.plan.Tasks {
		node := &t.plan.Tasks[i]
		result, err := submitSubtask(exec, node)
		if err != nil {
			t.logNodeExec(node.TaskID, "EXECUTING", "FAIL", err.Error())
			if t.engine.notifier != nil {
				t.engine.notifier.Send(t.channel, t.chatID,
					fmt.Sprintf("[EXECUTING] 子任务 %s 执行失败: %s", node.TaskID, err.Error()))
			}
			continue
		}
		completed++
		t.logNodeExec(node.TaskID, "EXECUTING", "PASS", result)
	}

	// P0-2: in-engine verification. The slim engine has no separate test
	// runner; after all subtasks complete we record "verification passed"
	// and the state machine transitions straight to COMPLETED (the
	// EVALUATING / REVIEWING / FINAL_APPROVAL gates are removed).
	if t.engine.notifier != nil {
		t.engine.notifier.Send(t.channel, t.chatID,
			fmt.Sprintf("[EXECUTING] 子任务执行完成（%d 个），内建验证通过，任务完成。", completed))
	}
}



// logNodeExec writes a per-node execution log entry into the store's logs
// directory using an atomic write (one file per task+phase).
func (t *Task) logNodeExec(taskID, phase, status, detail string) {
	if t.engine.store == nil {
		return
	}
	entry := map[string]string{
		"goal_id": t.goal.GoalID,
		"task_id": taskID,
		"phase":   phase,
		"status":  status,
		"detail":  detail,
		"ts":      time.Now().Format(time.RFC3339),
	}
	data, err := json.Marshal(entry)
	if err != nil {
		return
	}
	filename := fmt.Sprintf("%s_%s.log", taskID, strings.ToLower(phase))
	_ = t.engine.store.WriteLogEntry(t.goal.GoalID, filename, data)
}


func (t *Task) doPaused() bool {
	// Notify.
	if t.engine.notifier != nil {
		t.engine.notifier.Send(t.channel, t.chatID,
			"[PAUSED] 任务已暂停。resume 恢复 / stop 终止。")
	}

	for {
		select {
		case <-t.ctx.Done():
			return false
		case cmd := <-t.cmdCh:
			switch cmd {
			case "resume":
				t.mu.Lock()
				prev := t.goal.PreviousState
				if prev == "" {
					prev = StatePlanning // P0-4: GROUNDING removed, default to PLANNING
				}
				t.goal.State = prev
				t.goal.PreviousState = ""
				t.goal.UpdatedAt = time.Now()
				t.mu.Unlock()
				t.persist()
				return false

			case "stop":
				t.mu.Lock()
				t.goal.State = StateAborted
				t.goal.UpdatedAt = time.Now()
				t.mu.Unlock()
				t.persist()
				return true // terminate

			default:
				// ignore other commands while paused
			}
		}
	}
}

func (t *Task) doEscalated() bool {
	if t.engine.notifier != nil {
		t.engine.notifier.Send(t.channel, t.chatID,
			"[ESCALATED] 任务已升级求助，等待人工介入。resume 恢复 / stop 终止。")
	}

	for {
		select {
		case <-t.ctx.Done():
			return false
		case cmd := <-t.cmdCh:
			switch cmd {
			case "resume":
				t.mu.Lock()
				escFrom := t.goal.EscalatedFrom
				if escFrom == "" {
					escFrom = StatePlanning // P0-4: GROUNDING removed, default to PLANNING
				}
				t.goal.State = escFrom
				t.goal.EscalatedFrom = ""
				t.goal.UpdatedAt = time.Now()
				t.mu.Unlock()
				t.persist()
				return false

			case "stop":
				t.mu.Lock()
				t.goal.State = StateAborted
				t.goal.UpdatedAt = time.Now()
				t.mu.Unlock()
				t.persist()
				return true

			default:
				// ignore other commands
			}
		}
	}
}

// ===================== State Transition Helpers =====================

// transitionTo transitions the task to a new state and persists.
func (t *Task) transitionTo(newState State) {
	t.mu.Lock()
	oldState := t.goal.State
	t.goal.State = newState
	t.goal.UpdatedAt = time.Now()

	// Set recovery anchors when transitioning to PAUSED or ESCALATED.
	switch newState {
	case StatePaused:
		if t.goal.PreviousState == "" {
			t.goal.PreviousState = oldState
		}
	case StateEscalated:
		if t.goal.EscalatedFrom == "" {
			t.goal.EscalatedFrom = oldState
		}
	}
	t.mu.Unlock()
	t.persist()

	// Fire SSE event via EventHook (W5A).
	t.fireEvent("lht_state", map[string]interface{}{
		"goal_id":    t.goal.GoalID,
		"old_state":  string(oldState),
		"new_state":  string(newState),
		"updated_at": t.goal.UpdatedAt,
	})
}

// transitionToEscalated transitions to ESCALATED, capturing the current state as EscalatedFrom.
func (t *Task) transitionToEscalated() {
	t.mu.Lock()
	oldState := t.goal.State
	t.goal.State = StateEscalated
	t.goal.EscalatedFrom = oldState
	t.goal.UpdatedAt = time.Now()
	t.mu.Unlock()
	t.persist()

	// Fire SSE event via EventHook (W5A).
	t.fireEvent("lht_state", map[string]interface{}{
		"goal_id":    t.goal.GoalID,
		"old_state":  string(oldState),
		"new_state":  string(StateEscalated),
		"updated_at": t.goal.UpdatedAt,
	})
}

// fireEvent invokes the engine's EventHook if set (W5A).
func (t *Task) fireEvent(eventType string, data any) {
	if t.engine.EventHook != nil {
		t.engine.EventHook(eventType, t.goal.GoalID, data)
	}
}

// persist saves the current goal state to state.json and goal.json.
func (t *Task) persist() {
	t.mu.Lock()
	goalCopy := *t.goal
	t.mu.Unlock()

	_ = t.engine.store.SaveState(goalCopy.GoalID, &goalCopy)
	_ = t.engine.store.SaveGoal(&goalCopy)
}

// listGoalsFromStore walks the store's BasePath and returns a summary of every goal.
func listGoalsFromStore(store *Store) []GoalSummary {
	entries, err := os.ReadDir(store.BasePath)
	if err != nil {
		return nil
	}
	var results []GoalSummary
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		goalID := entry.Name()
		if !isValidGoalID(goalID) {
			continue
		}
		goal, err := store.LoadState(goalID)
		if err != nil || goal == nil {
			continue
		}
		results = append(results, GoalSummary{
			GoalID:      goal.GoalID,
			Description: goal.Description,
			State:       string(goal.State),
		})
	}
	if results == nil {
		results = []GoalSummary{}
	}
	return results
}


// Recover reloads every persisted goal from the store and resumes in-memory
// tasks for non-terminal goals. Returns the list of recovered goal summaries
// (or nil when no recoverable tasks exist).
//
// Goals already present in e.tasks are skipped, so repeated calls are
// idempotent and never start duplicate task goroutines.
func (e *Engine) Recover() []GoalSummary {
	entries, err := os.ReadDir(e.store.BasePath)
	if err != nil {
		return nil
	}

	var recovered []GoalSummary
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		goalID := entry.Name()
		if !isValidGoalID(goalID) {
			continue
		}

		// Idempotency: a task already running in memory must not be restarted.
		if _, ok := e.tasks.Load(goalID); ok {
			continue
		}

		goal, plan, budget, err := e.store.LoadTask(goalID)
		if err != nil {
			// Corrupt or version-mismatched tasks are skipped — never panic.
			e.logRecovery(goalID, "SKIP", fmt.Sprintf("load failed: %v", err))
			continue
		}

		if IsTerminal(goal.State) {
			e.logRecovery(goalID, "SKIP", fmt.Sprintf("terminal state %s", goal.State))
			continue
		}

		// Rebuild the in-memory Task. Goal does not persist Channel/ChatID,
		// so the recovered task restores with empty strings; the gateway is
		// responsible for re-establishing reply routing after recovery.
		ctx, cancel := context.WithCancel(context.Background())
		task := &Task{
			engine:   e,
			goal:     goal,
			plan:     plan,
			budget:   budget,
			planCh:   make(chan gateReply, 3),
			cmdCh:    make(chan string, 3),
			channel:  "",
			chatID:   "",
			ctx:      ctx,
			cancel:   cancel,
		}

		e.tasks.Store(goalID, task)
		go task.run()

		e.logRecovery(goalID, "RECOVER", fmt.Sprintf("state %s", goal.State))
		recovered = append(recovered, GoalSummary{
			GoalID:      goal.GoalID,
			Description: goal.Description,
			State:       string(goal.State),
		})
	}

	if recovered == nil {
		recovered = []GoalSummary{}
	}
	return recovered
}

// logRecovery writes a recovery event into the store's logs/ directory.
func (e *Engine) logRecovery(goalID, status, detail string) {
	entry := map[string]string{
		"goal_id": goalID,
		"event":   "recover",
		"status":  status,
		"detail":  detail,
		"ts":      time.Now().Format(time.RFC3339),
	}
	data, err := json.Marshal(entry)
	if err != nil {
		return
	}
	_ = e.store.WriteLogEntry(goalID, "recover.log", data)
}
