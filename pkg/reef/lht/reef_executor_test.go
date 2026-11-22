package lht

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zhazhaku/reef/pkg/reef"
)

// ────────────────────────────────────────────────────────────
// mockReefBridge — in-memory reef.ReefBridge for tests.
// ────────────────────────────────────────────────────────────

type submittedTask struct {
	instruction string
	role        string
	skills      []string
	opts        reef.TaskOptions
}

type mockReefBridge struct {
	mu        sync.Mutex
	submitted []submittedTask
	nextID    int
	err       error

	// snapshots is the queue of snapshots returned by QueryTask in order.
	// When more queries are made than len(snapshots), the last snapshot is
	// repeated (useful to model a task that stays Running forever).
	snapshots []*reef.TaskSnapshot
	queryIdx  int
	// queryErr, when non-nil, makes QueryTask always return this error.
	queryErr error
}

func (m *mockReefBridge) SubmitTask(instruction string, requiredRole string, requiredSkills []string, opts reef.TaskOptions) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return "", m.err
	}
	m.nextID++
	id := fmt.Sprintf("task-%d", m.nextID)
	m.submitted = append(m.submitted, submittedTask{instruction: instruction, role: requiredRole, skills: requiredSkills, opts: opts})
	return id, nil
}

func (m *mockReefBridge) QueryTask(taskID string) (*reef.TaskSnapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.queryErr != nil {
		return nil, m.queryErr
	}
	if len(m.snapshots) == 0 {
		return nil, nil
	}
	idx := m.queryIdx
	if idx >= len(m.snapshots) {
		idx = len(m.snapshots) - 1
	}
	m.queryIdx++
	return m.snapshots[idx], nil
}

func (m *mockReefBridge) Status() (*reef.SystemStatus, error) { return nil, nil }

// snapshot builds a TaskSnapshot for tests.
func snapshot(status reef.TaskStatus, text, errMsg string) *reef.TaskSnapshot {
	s := &reef.TaskSnapshot{Status: string(status)}
	if text != "" {
		s.Result = &reef.TaskResult{Text: text}
	}
	if errMsg != "" {
		s.Error = &reef.TaskError{Type: "test", Message: errMsg}
	}
	return s
}

// ────────────────────────────────────────────────────────────
// BridgeExecutor — P0-03 接线测试
// ────────────────────────────────────────────────────────────

// TestBridgeExecutorImplementsInterface is a compile-time assertion that the
// production executor satisfies ExecutorClient.
func TestBridgeExecutorImplementsInterface(t *testing.T) {
	var _ ExecutorClient = (*BridgeExecutor)(nil)
}

// TestBridgeExecutorSubmitTask verifies SubmitTask delegates to the reef
// bridge, passes the target role as required_role, and returns the taskID.
func TestBridgeExecutorSubmitTask(t *testing.T) {
	bridge := &mockReefBridge{}
	exec := NewBridgeExecutor(bridge)

	taskID, err := exec.SubmitTask("lht-eval", "评估生成结果并输出 JSON")
	if err != nil {
		t.Fatalf("SubmitTask: %v", err)
	}
	if taskID == "" {
		t.Fatal("expected non-empty task ID")
	}

	bridge.mu.Lock()
	defer bridge.mu.Unlock()
	if len(bridge.submitted) != 1 {
		t.Fatalf("expected 1 submitted task, got %d", len(bridge.submitted))
	}
	sub := bridge.submitted[0]
	if sub.role != "lht-eval" {
		t.Errorf("requiredRole = %q, want %q", sub.role, "lht-eval")
	}
	if sub.instruction != "评估生成结果并输出 JSON" {
		t.Errorf("instruction = %q", sub.instruction)
	}
}

// TestBridgeExecutorRoleVariants verifies each of the three LHT roles is
// forwarded to the bridge as the required_role.
func TestBridgeExecutorRoleVariants(t *testing.T) {
	bridge := &mockReefBridge{}
	exec := NewBridgeExecutor(bridge)

	for _, role := range []string{"lht-gen", "lht-eval", "lht-rev"} {
		if _, err := exec.SubmitTask(role, "execute"); err != nil {
			t.Fatalf("SubmitTask(%s): %v", role, err)
		}
	}

	bridge.mu.Lock()
	defer bridge.mu.Unlock()
	if len(bridge.submitted) != 3 {
		t.Fatalf("expected 3 submissions, got %d", len(bridge.submitted))
	}
	for i, want := range []string{"lht-gen", "lht-eval", "lht-rev"} {
		if bridge.submitted[i].role != want {
			t.Errorf("submission %d role = %q, want %q", i, bridge.submitted[i].role, want)
		}
	}
}

// TestBridgeExecutorBridgeError verifies bridge failures are surfaced to the
// caller with the role in context.
func TestBridgeExecutorBridgeError(t *testing.T) {
	bridge := &mockReefBridge{err: errors.New("no clients available")}
	exec := NewBridgeExecutor(bridge)

	taskID, err := exec.SubmitTask("lht-gen", "do work")
	if err == nil {
		t.Fatal("expected error from bridge")
	}
	if taskID != "" {
		t.Errorf("expected empty taskID on error, got %q", taskID)
	}
}

// TestBridgeExecutorNilBridge verifies a nil bridge produces a clear error
// instead of panicking.
func TestBridgeExecutorNilBridge(t *testing.T) {
	exec := NewBridgeExecutor(nil)
	if _, err := exec.SubmitTask("lht-gen", "do work"); err == nil {
		t.Error("expected error when bridge is nil")
	}
}

// ────────────────────────────────────────────────────────────
// BridgeExecutor.ExecuteSync — P0-1 同步等待实际结果
// ────────────────────────────────────────────────────────────

// TestBridgeExecutorExecuteSyncSuccess verifies ExecuteSync submits the task,
// polls until Completed, and returns the task's result text.
func TestBridgeExecutorExecuteSyncSuccess(t *testing.T) {
	bridge := &mockReefBridge{
		snapshots: []*reef.TaskSnapshot{
			snapshot(reef.TaskRunning, "", ""),
			snapshot(reef.TaskCompleted, `{"verdict":"PASS"}`, ""),
		},
	}
	exec := NewBridgeExecutor(bridge)

	result, err := exec.ExecuteSync("lht-gen", "生成任务描述", 2*time.Second)
	if err != nil {
		t.Fatalf("ExecuteSync: %v", err)
	}
	if result != `{"verdict":"PASS"}` {
		t.Errorf("result = %q, want %q", result, `{"verdict":"PASS"}`)
	}

	// The task must have been submitted with the target role.
	bridge.mu.Lock()
	defer bridge.mu.Unlock()
	if len(bridge.submitted) != 1 {
		t.Fatalf("expected 1 submission, got %d", len(bridge.submitted))
	}
	if bridge.submitted[0].role != "lht-gen" {
		t.Errorf("requiredRole = %q, want %q", bridge.submitted[0].role, "lht-gen")
	}
	if bridge.submitted[0].instruction != "生成任务描述" {
		t.Errorf("instruction = %q", bridge.submitted[0].instruction)
	}
	// QueryTask must have been polled more than once (Running → Completed).
	if bridge.queryIdx < 2 {
		t.Errorf("expected at least 2 queries (running + completed), got %d", bridge.queryIdx)
	}
}

// TestBridgeExecutorExecuteSyncCompletedImmediately verifies a task already
// Completed on the first query returns immediately with its result.
func TestBridgeExecutorExecuteSyncCompletedImmediately(t *testing.T) {
	bridge := &mockReefBridge{
		snapshots: []*reef.TaskSnapshot{
			snapshot(reef.TaskCompleted, "done-now", ""),
		},
	}
	exec := NewBridgeExecutor(bridge)

	start := time.Now()
	result, err := exec.ExecuteSync("lht-eval", "评估", 5*time.Second)
	if err != nil {
		t.Fatalf("ExecuteSync: %v", err)
	}
	if result != "done-now" {
		t.Errorf("result = %q, want %q", result, "done-now")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("expected immediate return, took %v", elapsed)
	}
}

// TestBridgeExecutorExecuteSyncFailed verifies a Failed task surfaces the
// task's error message.
func TestBridgeExecutorExecuteSyncFailed(t *testing.T) {
	bridge := &mockReefBridge{
		snapshots: []*reef.TaskSnapshot{
			snapshot(reef.TaskRunning, "", ""),
			snapshot(reef.TaskFailed, "", "client crashed during eval"),
		},
	}
	exec := NewBridgeExecutor(bridge)

	result, err := exec.ExecuteSync("lht-eval", "评估", 2*time.Second)
	if err == nil {
		t.Fatal("expected error for failed task")
	}
	if result != "" {
		t.Errorf("result = %q, want empty", result)
	}
	if !strings.Contains(err.Error(), "client crashed during eval") {
		t.Errorf("error %q should contain task error message", err.Error())
	}
	if !strings.Contains(err.Error(), "task-1") {
		t.Errorf("error %q should contain the task ID", err.Error())
	}
}

// TestBridgeExecutorExecuteSyncEscalated verifies an Escalated task surfaces
// the task's error message.
func TestBridgeExecutorExecuteSyncEscalated(t *testing.T) {
	bridge := &mockReefBridge{
		snapshots: []*reef.TaskSnapshot{
			snapshot(reef.TaskEscalated, "", "no eligible client after retries"),
		},
	}
	exec := NewBridgeExecutor(bridge)

	_, err := exec.ExecuteSync("lht-rev", "审查", 2*time.Second)
	if err == nil {
		t.Fatal("expected error for escalated task")
	}
	if !strings.Contains(err.Error(), "no eligible client after retries") {
		t.Errorf("error %q should contain the escalation message", err.Error())
	}
}

// TestBridgeExecutorExecuteSyncTimeout verifies ExecuteSync returns a timeout
// error when the task never reaches a terminal state within the deadline.
func TestBridgeExecutorExecuteSyncTimeout(t *testing.T) {
	bridge := &mockReefBridge{
		// The task stays Running forever (last snapshot repeated).
		snapshots: []*reef.TaskSnapshot{
			snapshot(reef.TaskRunning, "", ""),
		},
	}
	exec := NewBridgeExecutor(bridge)

	start := time.Now()
	result, err := exec.ExecuteSync("lht-gen", "never finishes", 200*time.Millisecond)
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if result != "" {
		t.Errorf("result = %q, want empty", result)
	}
	if !strings.Contains(err.Error(), "timeout") {
		t.Errorf("error %q should mention timeout", err.Error())
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("timeout took too long: %v", elapsed)
	}
}

// TestBridgeExecutorExecuteSyncDefaultTimeout verifies a zero timeout falls
// back to the package default without hanging forever.
func TestBridgeExecutorExecuteSyncDefaultTimeout(t *testing.T) {
	bridge := &mockReefBridge{
		snapshots: []*reef.TaskSnapshot{
			snapshot(reef.TaskRunning, "", ""),
		},
	}
	exec := NewBridgeExecutor(bridge)

	// Override the default so the test stays fast.
	oldDefault := DefaultExecuteSyncTimeout
	DefaultExecuteSyncTimeout = 150 * time.Millisecond
	defer func() { DefaultExecuteSyncTimeout = oldDefault }()

	result, err := exec.ExecuteSync("lht-gen", "stays running", 0)
	if err == nil {
		t.Fatal("expected timeout error with default timeout")
	}
	if result != "" {
		t.Errorf("result = %q, want empty", result)
	}
}

// TestBridgeExecutorExecuteSyncNilBridge verifies a nil bridge returns an
// error immediately instead of panicking.
func TestBridgeExecutorExecuteSyncNilBridge(t *testing.T) {
	exec := NewBridgeExecutor(nil)
	result, err := exec.ExecuteSync("lht-gen", "do work", time.Second)
	if err == nil {
		t.Error("expected error when bridge is nil")
	}
	if result != "" {
		t.Errorf("result = %q, want empty", result)
	}
}

// TestBridgeExecutorExecuteSyncQueryError verifies bridge QueryTask failures
// are surfaced to the caller.
func TestBridgeExecutorExecuteSyncQueryError(t *testing.T) {
	bridge := &mockReefBridge{
		queryErr: errors.New("bridge disconnected"),
	}
	exec := NewBridgeExecutor(bridge)

	result, err := exec.ExecuteSync("lht-eval", "评估", time.Second)
	if err == nil {
		t.Fatal("expected error when QueryTask fails")
	}
	if result != "" {
		t.Errorf("result = %q, want empty", result)
	}
	if !strings.Contains(err.Error(), "bridge disconnected") {
		t.Errorf("error %q should contain the bridge error", err.Error())
	}
}

// TestBridgeExecutorSubmitTaskStillWorks is the backward-compatibility guard:
// SubmitTask remains usable alongside ExecuteSync.
func TestBridgeExecutorSubmitTaskStillWorks(t *testing.T) {
	bridge := &mockReefBridge{}
	exec := NewBridgeExecutor(bridge)

	taskID, err := exec.SubmitTask("lht-gen", "legacy submit")
	if err != nil {
		t.Fatalf("SubmitTask: %v", err)
	}
	if taskID == "" {
		t.Fatal("expected non-empty task ID")
	}

	bridge.mu.Lock()
	defer bridge.mu.Unlock()
	if len(bridge.submitted) != 1 {
		t.Fatalf("expected 1 submission, got %d", len(bridge.submitted))
	}
}
