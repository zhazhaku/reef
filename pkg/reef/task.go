package reef

import (
	"context"
	"fmt"
	"time"
)

// TaskStatus represents the lifecycle state of a task.
type TaskStatus string

const (
	TaskCreated     TaskStatus = "Created"
	TaskQueued      TaskStatus = "Queued"
	TaskAssigned    TaskStatus = "Assigned"
	TaskRunning     TaskStatus = "Running"
	TaskPaused      TaskStatus = "Paused"
	TaskBlocked     TaskStatus = "Blocked"
	TaskRecovering  TaskStatus = "Recovering"
	TaskAggregating TaskStatus = "Aggregating"
	TaskCompleted   TaskStatus = "Completed"
	TaskFailed      TaskStatus = "Failed"
	TaskCancelled   TaskStatus = "Cancelled"
	TaskEscalated   TaskStatus = "Escalated"
)

// IsTerminal returns true if the status is a terminal state.
func (s TaskStatus) IsTerminal() bool {
	switch s {
	case TaskCompleted, TaskFailed, TaskCancelled:
		return true
	}
	return false
}

// IsBlocked returns true if the task is in a blocked state.
func (s TaskStatus) IsBlocked() bool {
	return s == TaskBlocked
}

// CanTransitionTo returns true if a transition from the current status
// to the target status is valid according to the state machine rules.
func (s TaskStatus) CanTransitionTo(target TaskStatus) bool {
	valid := map[TaskStatus][]TaskStatus{
		TaskCreated:     {TaskQueued, TaskAssigned, TaskFailed, TaskBlocked, TaskAggregating},
		TaskQueued:      {TaskAssigned, TaskFailed, TaskAggregating},
		TaskAssigned:    {TaskRunning, TaskFailed, TaskQueued},
		TaskRunning:     {TaskCompleted, TaskFailed, TaskPaused, TaskCancelled, TaskQueued},
		TaskPaused:      {TaskRunning, TaskFailed, TaskCancelled},
		TaskBlocked:     {TaskQueued, TaskFailed, TaskCancelled, TaskRecovering},
		TaskRecovering:  {TaskQueued, TaskFailed, TaskCancelled, TaskBlocked},
		TaskAggregating: {TaskCompleted, TaskFailed, TaskCancelled},
		TaskCompleted:   {},
		TaskFailed:      {TaskQueued, TaskEscalated},
		TaskEscalated:   {TaskQueued, TaskFailed, TaskCancelled},
		TaskCancelled:   {},
	}
	allowed, ok := valid[s]
	if !ok {
		return false
	}
	for _, a := range allowed {
		if a == target {
			return true
		}
	}
	return false
}

// TaskResult holds the output of a successfully completed task.
type TaskResult struct {
	Text     string         `json:"text,omitempty"`
	Files    []string       `json:"files,omitempty"`
	Metadata map[string]any `json:"metadata,omitempty"`
}

// TaskError holds details about a task failure.
type TaskError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
	Detail  string `json:"detail,omitempty"`
}

// BlockReport captures diagnostic information when a task enters the Blocked state.
type BlockReport struct {
	Type    string `json:"type"`    // "tool_error", "context_corruption", "resource_unavailable", "unknown"
	Message string `json:"message"` // Human-readable description of the block
	Context string `json:"context"` // Additional diagnostic context (tool name, stack trace snippet, etc.)
}

// IsValid returns false if Type is empty, Message is empty, or Type is not one of the 4 known values.
// Context field is optional and may be empty.
func (br BlockReport) IsValid() bool {
	if br.Type == "" || br.Message == "" {
		return false
	}
	switch br.Type {
	case "tool_error", "context_corruption", "resource_unavailable", "unknown":
		return true
	}
	return false
}

// TaskQuality aggregates quality signals about a task's execution.
// It is set by the EvolutionRecorder after task completion and used by
// the LocalGeneEvolver to calculate event importance.
type TaskQuality struct {
	Score        float64 `json:"score"`         // 0.0-1.0 overall quality score
	SignalsCount int     `json:"signals_count"` // Number of evolution signals extracted
	Evolved      bool    `json:"evolved"`       // Whether a Gene was generated from this task
}

// IsZero returns true if Score == 0, SignalsCount == 0, and Evolved == false.
// Used to skip serialization of zero-valued TaskQuality.
// Note: SignalsCount may be 0 even if Evolved is true (evolver ran but produced no usable signal).
func (tq TaskQuality) IsZero() bool {
	return tq.Score == 0 && tq.SignalsCount == 0 && !tq.Evolved
}

// AttemptRecord tracks a single execution attempt.
type AttemptRecord struct {
	AttemptNumber int       `json:"attempt_number"`
	StartedAt     time.Time `json:"started_at"`
	EndedAt       time.Time `json:"ended_at"`
	Status        string    `json:"status"` // "success" or "failed"
	ErrorMessage  string    `json:"error_message,omitempty"`
	ClientID      string    `json:"client_id,omitempty"`
}

// Task is the domain object representing a unit of work in Reef.
type Task struct {
	ID             string
	Status         TaskStatus
	Instruction    string
	RequiredRole   string
	RequiredSkills []string
	MaxRetries     int
	TimeoutMs      int64
	ModelHint      string   // optional: preferred model for execution
	Priority       int      // 1-10, higher = more urgent, default 5
	ParentTaskID   string   // ID of parent task (empty if root)
	SubTaskIDs     []string // IDs of child sub-tasks
	Dependencies   []string // IDs of tasks this task depends on

	// GateRequired 表示该任务完成前必须过外部验收脚本。
	// true 时派发前要求账本里存在 task_gate_approval 事件（人类审批），
	// 否则不派发。false 时不拦截，但会记一条 task_no_gate 留痕。
	GateRequired bool `json:"gate_required,omitempty"`
	// GateScript 是判据脚本路径（绝对路径或相对 workspace）。
	// 仅在 GateRequired=true 时有意义。
	GateScript string `json:"gate_script,omitempty"`

	// BudgetTokens 是任务的 token 硬上限。0 = 不限额（探索期）。
	// 超过即熔断：agent 侧 CallLLM 返回 ErrBudgetExceeded，
	// 白板侧写 task_budget_exceeded 并置 budget_hold（等人类裁决）。
	// 注意：这里只记 token，不记金额 —— 金额是显示层派生（token × 单价），
	// 存进任务里会和 token 打架（改汇率就要改历史记录）。
	BudgetTokens int64 `json:"budget_tokens,omitempty"`
	// MaxRounds 是同一任务的重试轮次上限。0 = 不限。
	// 计数点 = 该任务被 claim 的次数（Board.attempts 高水位表），
	// 与 maxGateInjections（管"门拦了几次"）不是一回事。
	MaxRounds int `json:"max_rounds,omitempty"`
	// BudgetBy 记录谁设的预算（人 / agent id），仅审计用。
	BudgetBy string `json:"budget_by,omitempty"`
	// InstructionLen 只在「远端白板模式」下由调用方填写：instruction 全文不
	// 过线（体积大且无判定用途），但长度要留痕 —— 它是「任务规模」的粗略代理，
	// 预算建议表在 required_role 缺失时可退化成按长度分桶。
	// 本地模式下为空，RecordTaskCreated 会用 len(Instruction) 兜底。
	InstructionLen int `json:"instruction_len,omitempty"`

	ReplyTo         *ReplyToContext // routing info for result delivery
	AssignedClient  string
	Result          *TaskResult
	Error           *TaskError
	AttemptHistory  []AttemptRecord
	CreatedAt       time.Time
	AssignedAt      *time.Time
	StartedAt       *time.Time
	CompletedAt     *time.Time
	EscalationCount int
	PauseReason     string // e.g. "user_request", "disconnect"

	// BlockReport captures diagnostic info when a task is blocked.
	// It is set by the caller after Transition(TaskBlocked).
	// When non-nil but Status != TaskBlocked, it serves as an audit trail
	// (e.g., after recovery the report remains for post-mortem analysis).
	BlockReport *BlockReport `json:"block_report,omitempty"`

	// Quality aggregates evolution quality signals set by EvolutionRecorder
	// after task completion.
	Quality *TaskQuality `json:"quality,omitempty"`
}

// NewTask creates a new task with default values.
func NewTask(id, instruction, requiredRole string, requiredSkills []string) *Task {
	return &Task{
		ID:             id,
		Status:         TaskCreated,
		Instruction:    instruction,
		RequiredRole:   requiredRole,
		RequiredSkills: requiredSkills,
		MaxRetries:     3,
		TimeoutMs:      600_000, // 10 minutes
		Priority:       5,       // default medium priority
		CreatedAt:      time.Now(),
	}
}

// Transition attempts to move the task to a new status.
// It returns an error if the transition is invalid.
func (t *Task) Transition(to TaskStatus) error {
	if !t.Status.CanTransitionTo(to) {
		return fmt.Errorf("invalid transition from %s to %s", t.Status, to)
	}
	t.Status = to
	now := time.Now()
	switch to {
	case TaskQueued:
		// no-op
	case TaskAssigned:
		t.AssignedAt = &now
	case TaskRunning:
		t.StartedAt = &now
	case TaskCompleted, TaskFailed, TaskCancelled:
		t.CompletedAt = &now
	}
	return nil
}

// AddAttempt appends a new attempt record.
func (t *Task) AddAttempt(a AttemptRecord) {
	t.AttemptHistory = append(t.AttemptHistory, a)
}

// ---------------------------------------------------------------------------
// TaskContext — injected into AgentLoop execution
// ---------------------------------------------------------------------------

// taskContextKey is the type-safe key for context values.
type taskContextKey struct{}

// TaskContext carries per-task control signals into the AgentLoop.
type TaskContext struct {
	TaskID     string
	CancelFunc context.CancelFunc
	PauseCh    chan struct{}
	ResumeCh   chan struct{}
}

// NewTaskContext creates a TaskContext with initialized channels.
func NewTaskContext(taskID string, cancel context.CancelFunc) *TaskContext {
	return &TaskContext{
		TaskID:     taskID,
		CancelFunc: cancel,
		PauseCh:    make(chan struct{}, 1),
		ResumeCh:   make(chan struct{}, 1),
	}
}

// WithContext embeds the TaskContext into a context.Context.
func (tc *TaskContext) WithContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, taskContextKey{}, tc)
}

// TaskContextFrom extracts a TaskContext from a context.Context.
// Returns nil if not present.
func TaskContextFrom(ctx context.Context) *TaskContext {
	if tc, ok := ctx.Value(taskContextKey{}).(*TaskContext); ok {
		return tc
	}
	return nil
}

// IsPaused returns a channel that receives when pause is requested.
func (tc *TaskContext) IsPaused() <-chan struct{} {
	return tc.PauseCh
}

// IsResumed returns a channel that receives when resume is requested.
func (tc *TaskContext) IsResumed() <-chan struct{} {
	return tc.ResumeCh
}
