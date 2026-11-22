package lht

import (
	"context"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// mockNotifier records sent messages for test assertions.
type mockNotifier struct {
	mu       sync.Mutex
	messages []string
}

func (m *mockNotifier) Send(channel, chatID, text string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.messages = append(m.messages, text)
}

func (m *mockNotifier) lastMsg() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.messages) == 0 {
		return ""
	}
	return m.messages[len(m.messages)-1]
}

func (m *mockNotifier) allMsgs() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, len(m.messages))
	copy(out, m.messages)
	return out
}

func tempStore(t *testing.T) *Store {
	t.Helper()
	dir, err := os.MkdirTemp("", "lht-engine-test-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return NewStore(dir)
}

// ===================== T3A.1.1: NewEngine initialization =====================

func TestEngineNewEngineInit(t *testing.T) {
	store := tempStore(t)
	notifier := &mockNotifier{}
	cfg := Config{
		MaxRepairRounds:        3,
		MaxStrategySwitchCount: 2,
		MaxStallRounds:         3,
		MaxGroundingRounds:     10,
		MaxReplanRounds:        5,
		MaxFinalRejectRounds:   3,
	}

	e := NewEngine(cfg, store, notifier)
	t.Cleanup(func() { e.Shutdown() })

	if e == nil {
		t.Fatal("NewEngine returned nil")
	}
	if e.store != store {
		t.Error("store not set correctly")
	}
	if e.cfg.MaxRepairRounds != 3 {
		t.Errorf("cfg.MaxRepairRounds = %d, want 3", e.cfg.MaxRepairRounds)
	}
	// tasks sync.Map should be empty initially
	count := 0
	e.tasks.Range(func(_, _ interface{}) bool {
		count++
		return true
	})
	if count != 0 {
		t.Errorf("tasks map has %d entries, want 0", count)
	}
}

// ===================== T3A.1.2: NewGoal creates task in PLANNING =====================

func TestEngineNewGoalCreatesPlanning(t *testing.T) {
	store := tempStore(t)
	notifier := &mockNotifier{}
	cfg := Config{
		MaxRepairRounds:        3,
		MaxStrategySwitchCount: 2,
		MaxStallRounds:         3,
		MaxGroundingRounds:     10,
		MaxReplanRounds:        5,
		MaxFinalRejectRounds:   3,
	}
	e := NewEngine(cfg, store, notifier)
	t.Cleanup(func() { e.Shutdown() })

	g, err := e.NewGoal("test scope of work", "project", "telegram", "chat-42")
	if err != nil {
		t.Fatalf("NewGoal: %v", err)
	}
	if g == nil {
		t.Fatal("NewGoal returned nil goal")
	}
	if g.GoalID == "" {
		t.Error("GoalID is empty")
	}
	// P0-4: GROUNDING removed — NewGoal starts directly in PLANNING.
	if g.State != StatePlanning {
		t.Errorf("initial state = %s, want %s", g.State, StatePlanning)
	}
	if g.Description != "test scope of work" {
		t.Errorf("Description = %s, want 'test scope of work'", g.Description)
	}

	// Verify state.json was persisted
	loaded, err := store.LoadState(g.GoalID)
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	if loaded.State != StatePlanning {
		t.Errorf("persisted state = %s, want %s", loaded.State, StatePlanning)
	}
}

// ===================== T3A.1.3: Full happy-path lifecycle =====================

func TestEngineFullLifecycleHappyPath(t *testing.T) {
	store := tempStore(t)
	notifier := &mockNotifier{}
	cfg := Config{
		MaxRepairRounds:        3,
		MaxStrategySwitchCount: 2,
		MaxStallRounds:         3,
		MaxGroundingRounds:     10,
		MaxReplanRounds:        5,
		MaxFinalRejectRounds:   3,
	}
	e := NewEngine(cfg, store, notifier)
	t.Cleanup(func() { e.Shutdown() })

	g, err := e.NewGoal("build a web server", "code", "telegram", "chat-1")
	if err != nil {
		t.Fatalf("NewGoal: %v", err)
	}
	goalID := g.GoalID

	// Step 1: NewGoal → PLANNING (P0-4: GROUNDING removed, no 4-question gate).
	// The goroutine plans automatically and reaches WAIT_APPROVAL.
	if !waitForState(t, store, goalID, StateWaitApproval, 10*time.Second) {
		t.Fatal("task did not reach WAIT_APPROVAL after planning")
	}

	// Step 2: WAIT_APPROVAL → approve → EXECUTING
	err = e.Reply("plan", goalID, "approve", "looks good")
	if err != nil {
		t.Fatalf("Reply approve: %v", err)
	}

	if !waitForState(t, store, goalID, StateExecuting, 5*time.Second) {
		t.Fatal("task did not reach EXECUTING after approval")
	}

	// Step 3: EXECUTING → COMPLETED directly (P0-2/P0-3: EVALUATING, REVIEWING
	// and FINAL_APPROVAL gates removed — in-engine verification passes).
	if !waitForState(t, store, goalID, StateCompleted, 10*time.Second) {
		t.Fatal("task did not reach COMPLETED after executing")
	}

	// Verify COMPLETED is terminal
	if !IsTerminal(StateCompleted) {
		t.Error("COMPLETED should be terminal")
	}
}

// ===================== T3A.1.4: WAIT_APPROVAL MUST NOT execute without approval =====================

func TestEngineWaitApprovalBlocksExecution(t *testing.T) {
	store := tempStore(t)
	notifier := &mockNotifier{}
	cfg := Config{
		MaxRepairRounds:        3,
		MaxStrategySwitchCount: 2,
		MaxStallRounds:         3,
		MaxGroundingRounds:     10,
		MaxReplanRounds:        5,
		MaxFinalRejectRounds:   3,
	}
	e := NewEngine(cfg, store, notifier)
	t.Cleanup(func() { e.Shutdown() })

	g, _ := e.NewGoal("test block", "code", "telegram", "chat-2")

	// P0-4: NewGoal → PLANNING → WAIT_APPROVAL directly (no GROUNDING gate).
	if !waitForState(t, store, g.GoalID, StateWaitApproval, 10*time.Second) {
		t.Fatal("task did not reach WAIT_APPROVAL")
	}

	// Wait a bit and ensure it does NOT move to EXECUTING (blocks waiting for approval)
	time.Sleep(500 * time.Millisecond)

	loaded, _ := store.LoadState(g.GoalID)
	if loaded.State != StateWaitApproval {
		t.Errorf("state moved to %s without approval, want %s", loaded.State, StateWaitApproval)
	}
}

// ===================== T3A.1.5: Reject sends back to PLANNING =====================

func TestEngineRejectReturnsToPlanning(t *testing.T) {
	store := tempStore(t)
	notifier := &mockNotifier{}
	cfg := Config{
		MaxRepairRounds:        3,
		MaxStrategySwitchCount: 2,
		MaxStallRounds:         3,
		MaxGroundingRounds:     10,
		MaxReplanRounds:        5,
		MaxFinalRejectRounds:   3,
	}
	e := NewEngine(cfg, store, notifier)
	t.Cleanup(func() { e.Shutdown() })

	g, _ := e.NewGoal("reject test", "code", "telegram", "chat-3")

	// P0-4: NewGoal → PLANNING → WAIT_APPROVAL directly (no GROUNDING gate).
	if !waitForState(t, store, g.GoalID, StateWaitApproval, 10*time.Second) {
		t.Fatal("task did not reach WAIT_APPROVAL")
	}

	// Reject → PLANNING
	err := e.Reply("plan", g.GoalID, "reject", "needs more detail")
	if err != nil {
		t.Fatalf("Reply reject: %v", err)
	}

	if !waitForState(t, store, g.GoalID, StatePlanning, 5*time.Second) {
		t.Fatal("task did not return to PLANNING after reject")
	}

	// After replanning, should reach WAIT_APPROVAL again
	if !waitForState(t, store, g.GoalID, StateWaitApproval, 10*time.Second) {
		t.Fatal("task did not reach WAIT_APPROVAL after replanning")
	}
}

// ===================== T3A.1.6: Persist after each state transition =====================

func TestEnginePersistOnEachTransition(t *testing.T) {
	store := tempStore(t)
	notifier := &mockNotifier{}
	cfg := Config{
		MaxRepairRounds:        3,
		MaxStrategySwitchCount: 2,
		MaxStallRounds:         3,
		MaxGroundingRounds:     10,
		MaxReplanRounds:        5,
		MaxFinalRejectRounds:   3,
	}
	e := NewEngine(cfg, store, notifier)
	t.Cleanup(func() { e.Shutdown() })

	g, _ := e.NewGoal("persist test", "code", "telegram", "chat-4")

	// P0-4: NewGoal → PLANNING persisted (no GROUNDING gate).
	if !waitForPersistedState(t, store, g.GoalID, StatePlanning, 5*time.Second) {
		t.Fatal("PLANNING not persisted after NewGoal")
	}

	// PLANNING → WAIT_APPROVAL persisted
	if !waitForPersistedState(t, store, g.GoalID, StateWaitApproval, 10*time.Second) {
		t.Fatal("WAIT_APPROVAL not persisted after planning")
	}

	// Approve → EXECUTING persisted
	e.Reply("plan", g.GoalID, "approve", "ok")
	if !waitForPersistedState(t, store, g.GoalID, StateExecuting, 5*time.Second) {
		t.Fatal("EXECUTING not persisted")
	}
}

// waitForPersistedState polls store.LoadState until the state matches or timeout.
func waitForPersistedState(t *testing.T, store *Store, goalID string, want State, timeout time.Duration) bool {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case <-deadline:
			return false
		default:
			loaded, err := store.LoadState(goalID)
			if err == nil && loaded.State == want {
				return true
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
}

// ===================== T3A.1.7: Gate reply mechanisms =====================

func TestEngineGateReplyGrounding(t *testing.T) {
	store := tempStore(t)
	notifier := &mockNotifier{}
	cfg := Config{
		MaxRepairRounds:        3,
		MaxStrategySwitchCount: 2,
		MaxStallRounds:         3,
		MaxGroundingRounds:     10,
		MaxReplanRounds:        5,
		MaxFinalRejectRounds:   3,
	}
	e := NewEngine(cfg, store, notifier)
	t.Cleanup(func() { e.Shutdown() })

	g, _ := e.NewGoal("gate test", "code", "telegram", "chat-5")

	// P0-4: GROUNDING state is removed — the task must NOT enter GROUNDING.
	// It plans automatically and reaches WAIT_APPROVAL directly.
	if !waitForState(t, store, g.GoalID, StateWaitApproval, 10*time.Second) {
		t.Fatal("task did not reach WAIT_APPROVAL (should skip GROUNDING)")
	}

	// P0-4 砍门: the "ground" gate no longer exists — replies must be rejected.
	if err := e.Reply("ground", g.GoalID, "answer", "ok"); err == nil {
		t.Fatal("expected error for removed ground gate")
	}

	// Flow still proceeds normally.
	if !waitForState(t, store, g.GoalID, StateWaitApproval, 3*time.Second) {
		t.Fatal("task moved unexpectedly after ground-gate rejection")
	}
}

func TestEngineGateReplyWaitApproval(t *testing.T) {
	store := tempStore(t)
	notifier := &mockNotifier{}
	cfg := Config{
		MaxRepairRounds:        3,
		MaxStrategySwitchCount: 2,
		MaxStallRounds:         3,
		MaxGroundingRounds:     10,
		MaxReplanRounds:        5,
		MaxFinalRejectRounds:   3,
	}
	e := NewEngine(cfg, store, notifier)
	t.Cleanup(func() { e.Shutdown() })

	g, _ := e.NewGoal("plan gate test", "code", "telegram", "chat-6")

	// P0-4: NewGoal → PLANNING → WAIT_APPROVAL directly (no GROUNDING gate).
	if !waitForState(t, store, g.GoalID, StateWaitApproval, 10*time.Second) {
		t.Fatal("task did not reach WAIT_APPROVAL")
	}

	// approve via plan gate
	err := e.Reply("plan", g.GoalID, "approve", "approved")
	if err != nil {
		t.Fatalf("Reply approve: %v", err)
	}
	if !waitForState(t, store, g.GoalID, StateExecuting, 5*time.Second) {
		t.Fatal("task did not move to EXECUTING after approve")
	}
}

// ===================== T3A.1.8: PAUSED/ESCALATED + Dispatch stop → ABORTED =====================

func TestEnginePausedStopToAborted(t *testing.T) {
	store := tempStore(t)
	notifier := &mockNotifier{}
	cfg := Config{
		MaxRepairRounds:        3,
		MaxStrategySwitchCount: 2,
		MaxStallRounds:         3,
		MaxGroundingRounds:     10,
		MaxReplanRounds:        5,
		MaxFinalRejectRounds:   3,
	}
	e := NewEngine(cfg, store, notifier)
	t.Cleanup(func() { e.Shutdown() })

	g, _ := e.NewGoal("pause test", "code", "telegram", "chat-7")

	// P0-4: NewGoal → PLANNING → WAIT_APPROVAL directly (no GROUNDING gate).
	if !waitForState(t, store, g.GoalID, StateWaitApproval, 10*time.Second) {
		t.Fatal("task did not reach WAIT_APPROVAL")
	}

	// Pause
	err := e.Dispatch("pause", []string{g.GoalID}, UserReply{})
	if err != nil {
		t.Fatalf("Dispatch pause: %v", err)
	}
	if !waitForState(t, store, g.GoalID, StatePaused, 5*time.Second) {
		t.Fatal("task did not enter PAUSED")
	}

	// Stop from PAUSED → ABORTED
	err = e.Dispatch("stop", []string{g.GoalID}, UserReply{})
	if err != nil {
		t.Fatalf("Dispatch stop: %v", err)
	}
	if !waitForState(t, store, g.GoalID, StateAborted, 5*time.Second) {
		t.Fatal("PAUSED→ABORTED did not happen")
	}
}

func TestEngineEscalatedStopToAborted(t *testing.T) {
	store := tempStore(t)
	notifier := &mockNotifier{}
	cfg := Config{
		MaxRepairRounds:        3,
		MaxStrategySwitchCount: 2,
		MaxStallRounds:         3,
		MaxGroundingRounds:     10,
		MaxReplanRounds:        5,
		MaxFinalRejectRounds:   3,
	}
	e := NewEngine(cfg, store, notifier)
	t.Cleanup(func() { e.Shutdown() })

	g, _ := e.NewGoal("escalate test", "code", "telegram", "chat-8")

	// P0-4: NewGoal → PLANNING → WAIT_APPROVAL directly (no GROUNDING gate).
	if !waitForState(t, store, g.GoalID, StateWaitApproval, 10*time.Second) {
		t.Fatal("task did not reach WAIT_APPROVAL")
	}

	// Force escalate (via Dispatch)
	err := e.Dispatch("escalate", []string{g.GoalID}, UserReply{})
	if err != nil {
		t.Fatalf("Dispatch escalate: %v", err)
	}
	if !waitForState(t, store, g.GoalID, StateEscalated, 5*time.Second) {
		t.Fatal("task did not enter ESCALATED")
	}

	// Stop from ESCALATED → ABORTED
	err = e.Dispatch("stop", []string{g.GoalID}, UserReply{})
	if err != nil {
		t.Fatalf("Dispatch stop: %v", err)
	}
	if !waitForState(t, store, g.GoalID, StateAborted, 5*time.Second) {
		t.Fatal("ESCALATED→ABORTED did not happen")
	}
}

// ===================== T3A.1.9: Dispatch unknown subcommand returns error =====================

func TestEngineDispatchUnknownCommand(t *testing.T) {
	store := tempStore(t)
	notifier := &mockNotifier{}
	e := NewEngine(Config{
		MaxRepairRounds:        3,
		MaxStrategySwitchCount: 2,
		MaxStallRounds:         3,
		MaxGroundingRounds:     10,
		MaxReplanRounds:        5,
		MaxFinalRejectRounds:   3,
	}, store, notifier)

	err := e.Dispatch("fly_to_moon", []string{"g-1"}, UserReply{})
	if err == nil {
		t.Error("expected error for unknown command")
	}
}

// ===================== T3A.1.10: Reply illegal gate returns error =====================

func TestEngineReplyIllegalGate(t *testing.T) {
	store := tempStore(t)
	notifier := &mockNotifier{}
	e := NewEngine(Config{
		MaxRepairRounds:        3,
		MaxStrategySwitchCount: 2,
		MaxStallRounds:         3,
		MaxGroundingRounds:     10,
		MaxReplanRounds:        5,
		MaxFinalRejectRounds:   3,
	}, store, notifier)

	err := e.Reply("sky_gate", "g-1", "approve", "wrong gate")
	if err == nil {
		t.Error("expected error for illegal gate")
	}
}

// ===================== T3A.1.11: replyCh buffered=3 =====================

func TestEngineReplyChannelBuffered3(t *testing.T) {
	store := tempStore(t)
	notifier := &mockNotifier{}
	cfg := Config{
		MaxRepairRounds:        3,
		MaxStrategySwitchCount: 2,
		MaxStallRounds:         3,
		MaxGroundingRounds:     10,
		MaxReplanRounds:        5,
		MaxFinalRejectRounds:   3,
	}
	e := NewEngine(cfg, store, notifier)
	t.Cleanup(func() { e.Shutdown() })

	g, _ := e.NewGoal("buffer test", "code", "telegram", "chat-9")

	// P0-4: GROUNDING removed — the plan gate (WAIT_APPROVAL) keeps a buffered
	// channel (size 3), so rapid plan replies must not block.
	if !waitForState(t, store, g.GoalID, StateWaitApproval, 10*time.Second) {
		t.Fatal("task did not reach WAIT_APPROVAL")
	}

	// P1-06: Send 3 replies rapidly — must not block (channel buffered=3).
	for i := 0; i < 3; i++ {
		err := e.Reply("plan", g.GoalID, "approve", "rapid reply")
		if err != nil {
			t.Fatalf("Reply #%d blocked: %v (buffer should be 3)", i, err)
		}
	}

	// The first approve transitions to EXECUTING; extra buffered replies are
	// harmless. The task should complete without a gate (P0-2/P0-3).
	if !waitForState(t, store, g.GoalID, StateCompleted, 10*time.Second) {
		t.Fatal("task did not reach COMPLETED after plan approve")
	}
}

// ===================== T3A.1.12: PAUSED resume to previous state =====================

func TestEnginePausedResumeToPreviousState(t *testing.T) {
	store := tempStore(t)
	notifier := &mockNotifier{}
	cfg := Config{
		MaxRepairRounds:        3,
		MaxStrategySwitchCount: 2,
		MaxStallRounds:         3,
		MaxGroundingRounds:     10,
		MaxReplanRounds:        5,
		MaxFinalRejectRounds:   3,
	}
	e := NewEngine(cfg, store, notifier)
	t.Cleanup(func() { e.Shutdown() })

	g, _ := e.NewGoal("resume test", "code", "telegram", "chat-10")

	// P0-4: NewGoal → PLANNING → WAIT_APPROVAL directly (no GROUNDING gate).
	if !waitForState(t, store, g.GoalID, StateWaitApproval, 10*time.Second) {
		t.Fatal("task did not reach WAIT_APPROVAL")
	}

	// Pause during WAIT_APPROVAL
	err := e.Dispatch("pause", []string{g.GoalID}, UserReply{})
	if err != nil {
		t.Fatalf("Dispatch pause: %v", err)
	}
	if !waitForState(t, store, g.GoalID, StatePaused, 5*time.Second) {
		t.Fatal("task did not enter PAUSED")
	}

	// Verify PreviousState is set
	loaded, _ := store.LoadState(g.GoalID)
	if loaded.PreviousState != StateWaitApproval {
		t.Errorf("PreviousState = %s, want %s", loaded.PreviousState, StateWaitApproval)
	}

	// Resume → should go back to WAIT_APPROVAL
	err = e.Dispatch("resume", []string{g.GoalID}, UserReply{})
	if err != nil {
		t.Fatalf("Dispatch resume: %v", err)
	}
	if !waitForState(t, store, g.GoalID, StateWaitApproval, 5*time.Second) {
		t.Fatal("task did not resume to WAIT_APPROVAL")
	}

	// PreviousState should be cleared after resume
	loaded, _ = store.LoadState(g.GoalID)
	if loaded.PreviousState != "" {
		t.Errorf("PreviousState not cleared after resume, got %s", loaded.PreviousState)
	}
}

// ===================== T3A.1.13: ESCALATED resume to specific state =====================

func TestEngineEscalatedResume(t *testing.T) {
	store := tempStore(t)
	notifier := &mockNotifier{}
	cfg := Config{
		MaxRepairRounds:        3,
		MaxStrategySwitchCount: 2,
		MaxStallRounds:         3,
		MaxGroundingRounds:     10,
		MaxReplanRounds:        5,
		MaxFinalRejectRounds:   3,
	}
	e := NewEngine(cfg, store, notifier)
	t.Cleanup(func() { e.Shutdown() })

	g, _ := e.NewGoal("escalated resume test", "code", "telegram", "chat-11")

	// P0-4: NewGoal → PLANNING → WAIT_APPROVAL directly (no GROUNDING gate).
	if !waitForState(t, store, g.GoalID, StateWaitApproval, 10*time.Second) {
		t.Fatal("task did not reach WAIT_APPROVAL")
	}

	// Escalate
	err := e.Dispatch("escalate", []string{g.GoalID}, UserReply{})
	if err != nil {
		t.Fatalf("Dispatch escalate: %v", err)
	}
	if !waitForState(t, store, g.GoalID, StateEscalated, 5*time.Second) {
		t.Fatal("task did not enter ESCALATED")
	}

	// Verify EscalatedFrom is set (the exact state depends on timing,
	// but it should be set to whatever state the task was in before escalation).
	loaded, _ := store.LoadState(g.GoalID)
	if loaded.EscalatedFrom == "" {
		t.Error("EscalatedFrom should be set, got empty")
	}
	t.Logf("EscalatedFrom = %s", loaded.EscalatedFrom)
}

// ===================== T3A.1.14: Dispatch to non-existent goal returns error =====================

func TestEngineDispatchNonExistentGoal(t *testing.T) {
	store := tempStore(t)
	notifier := &mockNotifier{}
	e := NewEngine(Config{
		MaxRepairRounds:        3,
		MaxStrategySwitchCount: 2,
		MaxStallRounds:         3,
		MaxGroundingRounds:     10,
		MaxReplanRounds:        5,
		MaxFinalRejectRounds:   3,
	}, store, notifier)

	err := e.Dispatch("pause", []string{"nonexistent-id"}, UserReply{})
	if err == nil {
		t.Error("expected error for non-existent goal")
	}
}

// ===================== T3A.1.15: Reply to non-existent goal returns error =====================

func TestEngineReplyNonExistentGoal(t *testing.T) {
	store := tempStore(t)
	notifier := &mockNotifier{}
	e := NewEngine(Config{
		MaxRepairRounds:        3,
		MaxStrategySwitchCount: 2,
		MaxStallRounds:         3,
		MaxGroundingRounds:     10,
		MaxReplanRounds:        5,
		MaxFinalRejectRounds:   3,
	}, store, notifier)

	err := e.Reply("plan", "nonexistent-id", "answer", "hello")
	if err == nil {
		t.Error("expected error for non-existent goal")
	}
}

// ===================== T3A.1.16: Final approval removed =====================

func TestEngineFinalApprovalRemoved(t *testing.T) {
	store := tempStore(t)
	notifier := &mockNotifier{}
	cfg := Config{
		MaxRepairRounds:        3,
		MaxStrategySwitchCount: 2,
		MaxStallRounds:         3,
		MaxGroundingRounds:     10,
		MaxReplanRounds:        5,
		MaxFinalRejectRounds:   3,
	}
	e := NewEngine(cfg, store, notifier)
	t.Cleanup(func() { e.Shutdown() })

	g, _ := e.NewGoal("final removed test", "code", "telegram", "chat-12")

	// P0-4: NewGoal → PLANNING → WAIT_APPROVAL directly (no GROUNDING gate).
	if !waitForState(t, store, g.GoalID, StateWaitApproval, 15*time.Second) {
		t.Fatal("task did not reach WAIT_APPROVAL")
	}

	// Approve plan → EXECUTING → COMPLETED (P0-2/P0-3: FINAL_APPROVAL removed).
	e.Reply("plan", g.GoalID, "approve", "ok")
	if !waitForState(t, store, g.GoalID, StateCompleted, 30*time.Second) {
		t.Fatal("task did not reach COMPLETED after plan approval (should skip FINAL_APPROVAL)")
	}

	// P0-4 砍门: the "final" gate no longer exists — replies must be rejected
	// and must never move a completed task.
	if err := e.Reply("final", g.GoalID, "reject", "needs changes"); err == nil {
		t.Fatal("expected error for removed final gate")
	}
	loaded, _ := store.LoadState(g.GoalID)
	if loaded.State != StateCompleted {
		t.Fatalf("task moved to %s after final-gate rejection, want COMPLETED", loaded.State)
	}
}

// ===================== Test helpers =====================

// waitForState polls store.LoadState until the state matches the expected value or times out.
func waitForState(t *testing.T, store *Store, goalID string, want State, timeout time.Duration) bool {
	t.Helper()
	return waitForPersistedState(t, store, goalID, want, timeout)
}

// ===================== W7.1: Insert triggers re-plan in WAIT_APPROVAL =====================

func TestEngineInsertInWaitApproval(t *testing.T) {
	store := tempStore(t)
	notifier := &mockNotifier{}
	cfg := DefaultConfig()
	e := NewEngine(cfg, store, notifier)
	t.Cleanup(func() { e.Shutdown() })

	g, _ := e.NewGoal("insert test", "code", "telegram", "chat-ins")

	// P0-4: NewGoal → PLANNING → WAIT_APPROVAL directly (no GROUNDING gate).
	if !waitForState(t, store, g.GoalID, StateWaitApproval, 10*time.Second) {
		t.Fatal("did not reach WAIT_APPROVAL")
	}

	// Verify initial plan version.
	plan, err := store.LoadPlan(g.GoalID)
	if err != nil {
		t.Fatalf("load plan: %v", err)
	}
	initialVersion := plan.PlanVersion
	if initialVersion == "" {
		t.Fatal("initial PlanVersion is empty")
	}

	// Send insert via Reply("plan",...,"insert",...).
	err = e.Reply("plan", g.GoalID, "insert", "add authentication module")
	if err != nil {
		t.Fatalf("Reply plan insert: %v", err)
	}

	// After insert: full replan path → PLANNING → WAIT_APPROVAL again.
	// Give goroutine time to process insert and complete replan.
	time.Sleep(400 * time.Millisecond)
	if !waitForState(t, store, g.GoalID, StateWaitApproval, 15*time.Second) {
		t.Fatal("did not return to WAIT_APPROVAL after insert/replan")
	}

	// PlanVersion must have increased (not reset to "1").
	plan2, _ := store.LoadPlan(g.GoalID)
	if plan2.PlanVersion == initialVersion {
		t.Errorf("PlanVersion did not change after insert: %s", plan2.PlanVersion)
	}
	// After full replan, tasks should exist (regenerated by doPlanning).
	if len(plan2.Tasks) == 0 {
		t.Error("plan has no tasks after replan")
	}

	// Verify notification was sent about the insert.
	found := false
	for _, m := range notifier.allMsgs() {
		if strings.Contains(m, "已插入新需求") {
			found = true
			break
		}
	}
	if !found {
		t.Error("expected insert notification after insert")
	}

	// Task should still be able to proceed normally (P0-2/P0-3: no FINAL_APPROVAL).
	e.Reply("plan", g.GoalID, "approve", "ok")
	if !waitForState(t, store, g.GoalID, StateCompleted, 10*time.Second) {
		t.Fatal("did not complete after insert+approve")
	}
}

// ===================== W7.2: Grounding rounds limit triggers ESCALATED =====================

func TestEngineGroundingRoundsExhaustion(t *testing.T) {
	store := tempStore(t)
	notifier := &mockNotifier{}
	cfg := DefaultConfig()
	cfg.MaxGroundingRounds = 1 // escalate after 1 round
	e := NewEngine(cfg, store, notifier)
	t.Cleanup(func() { e.Shutdown() })

	g, _ := e.NewGoal("grounding rounds test", "code", "telegram", "chat-gr")

	// P0-4: GROUNDING state was removed. NewGoal → PLANNING → WAIT_APPROVAL
	// directly, and ground replies must NOT trigger any grounding escalation.
	if !waitForState(t, store, g.GoalID, StateWaitApproval, 10*time.Second) {
		t.Fatal("task did not reach WAIT_APPROVAL")
	}

	// Ground gate was removed (P0-4) — replies are rejected and must not
	// trigger any escalation.
	for i := 0; i < 4; i++ {
		_ = e.Reply("ground", g.GoalID, "answer", "answer")
	}
	time.Sleep(200 * time.Millisecond)

	loaded, _ := store.LoadState(g.GoalID)
	if loaded.State == StateEscalated {
		t.Fatal("grounding replies should no longer escalate (GROUNDING removed)")
	}
}

// ===================== W7.3: Engine Shutdown =====================

func TestEngineShutdown(t *testing.T) {
	store := tempStore(t)
	notifier := &mockNotifier{}
	cfg := DefaultConfig()
	e := NewEngine(cfg, store, notifier)
	t.Cleanup(func() { e.Shutdown() })

	g, err := e.NewGoal("shutdown test", "code", "telegram", "chat-sh")
	if err != nil {
		t.Fatalf("NewGoal: %v", err)
	}

	// The goroutine should be running (blocked in GROUNDING gate).
	// Shutdown should cancel it.
	e.Shutdown()

	// After shutdown, the goroutine should exit.
	// Verify the task is no longer in the engine's task map.
	time.Sleep(200 * time.Millisecond)

	// Shutdown must be idempotent — calling it again should not panic.
	e.Shutdown()
	e.Shutdown()

	// After shutdown, sending commands should not panic but return errors.
	// Try dispatching to the shut-down task.
	err = e.Dispatch("pause", []string{g.GoalID}, UserReply{})
	if err == nil {
		t.Log("dispatch after shutdown returned nil (acceptable — engine may still hold reference)")
	}

	// Try a reply — should fail gracefully.
	err = e.Reply("plan", g.GoalID, "answer", "test")
	if err != nil {
		t.Logf("reply after shutdown error (expected): %v", err)
	}

	// Verify a new engine with Shutdown in Cleanup works with NewGoal.
	e2 := NewEngine(cfg, tempStore(t), &mockNotifier{})
	t.Cleanup(func() { e2.Shutdown() })
	g2, err := e2.NewGoal("shutdown cleanup test", "code", "telegram", "chat-sh2")
	if err != nil {
		t.Fatalf("NewGoal after shutdown: %v", err)
	}
	_ = g2
}

// ===================== P0-01/P0-02/P0-04: Real executor + anti-stall =====================

// recordingExecutor is a mock ExecutorClient that records role/task pairs and
// returns configurable per-role outputs for tests.
type recordingExecutor struct {
	mu      sync.Mutex
	calls   []execCall
	out     string
	err     error
	perRole map[string]string // role → output
}

type execCall struct {
	role string
	task string
}

func (m *recordingExecutor) SubmitTask(role, task string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, execCall{role: role, task: task})
	if m.err != nil {
		return "", m.err
	}
	if out, ok := m.perRole[role]; ok {
		return out, nil
	}
	return m.out, nil
}

// ExecuteSync is part of the ExecutorClient contract. This mock records the
// call like SubmitTask and returns the configured output immediately (the
// engine does not yet route through ExecuteSync, so behavior stays identical).
func (m *recordingExecutor) ExecuteSync(role, task string, timeout time.Duration) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, execCall{role: role, task: task})
	if m.err != nil {
		return "", m.err
	}
	if out, ok := m.perRole[role]; ok {
		return out, nil
	}
	return m.out, nil
}

func (m *recordingExecutor) callCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.calls)
}

func (m *recordingExecutor) roles() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, len(m.calls))
	for i, c := range m.calls {
		out[i] = c.role
	}
	return out
}

// newEngineTestTask builds a Task wired to the engine for direct handler testing.
func newEngineTestTask(e *Engine, goal *Goal, plan *Plan, budget *Budget) *Task {
	ctx, cancel := context.WithCancel(context.Background())
	return &Task{
		engine:   e,
		goal:     goal,
		plan:     plan,
		budget:   budget,
		planCh:   make(chan gateReply, 3),
		cmdCh:    make(chan string, 3),
		channel:  "test-ch",
		chatID:   "test-cid",
		ctx:      ctx,
		cancel:   cancel,
	}
}

// TestEngineDoExecutingWithExecutor verifies that a wired executor is called
// once per TaskNode with role "lht-gen", and that a completion notification
// is emitted.
func TestEngineDoExecutingWithExecutor(t *testing.T) {
	store := tempStore(t)
	notifier := &mockNotifier{}
	e := NewEngine(DefaultConfig(), store, notifier)
	t.Cleanup(func() { e.Shutdown() })

	mock := &recordingExecutor{out: "executed-ok"}
	e.SetExecutor(mock)

	goal := &Goal{
		GoalID:      "g-exec",
		Description: "exec test",
		State:       StateExecuting,
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
	}
	plan := &Plan{
		GoalID:      "g-exec",
		PlanVersion: "1",
		Tasks: []TaskNode{
			{TaskID: "t1", Description: "task one", MustHaves: []string{"mh-1"}},
			{TaskID: "t2", Description: "task two", MustHaves: []string{"mh-2"}},
		},
	}
	task := newEngineTestTask(e, goal, plan, &Budget{GoalID: "g-exec", MaxRounds: 3})
	t.Cleanup(task.cancel)

	task.doExecuting()

	if got := mock.callCount(); got != 2 {
		t.Fatalf("SubmitTask calls = %d, want 2", got)
	}
	for _, r := range mock.roles() {
		if r != "lht-gen" {
			t.Errorf("executor role = %q, want lht-gen", r)
		}
	}
	msgs := notifier.allMsgs()
	if len(msgs) != 1 {
		t.Fatalf("notifier messages = %d, want 1", len(msgs))
	}
	if !strings.Contains(msgs[0], "2") {
		t.Errorf("completion message = %q, want it to mention 2 executed subtasks", msgs[0])
	}
	// Per-node execution logs should be written.
	if _, err := store.ReadLogEntry("g-exec", "t1_executing.log"); err != nil {
		t.Errorf("expected t1 execution log: %v", err)
	}
	if _, err := store.ReadLogEntry("g-exec", "t2_executing.log"); err != nil {
		t.Errorf("expected t2 execution log: %v", err)
	}
}

// TestEngineDoExecutingWithoutExecutor verifies backward compatibility: with a
// nil executor, doExecuting falls back to the simulated behavior and still
// notifies completion.
func TestEngineDoExecutingWithoutExecutor(t *testing.T) {
	store := tempStore(t)
	notifier := &mockNotifier{}
	e := NewEngine(DefaultConfig(), store, notifier)
	t.Cleanup(func() { e.Shutdown() })

	goal := &Goal{
		GoalID:      "g-exec-sim",
		Description: "sim exec",
		State:       StateExecuting,
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
	}
	plan := &Plan{GoalID: "g-exec-sim", PlanVersion: "1", Tasks: []TaskNode{
		{TaskID: "t1", Description: "task one"},
	}}
	task := newEngineTestTask(e, goal, plan, &Budget{GoalID: "g-exec-sim", MaxRounds: 3})
	t.Cleanup(task.cancel)

	task.doExecuting()

	msgs := notifier.allMsgs()
	if len(msgs) != 1 {
		t.Fatalf("notifier messages = %d, want 1 (fallback notification)", len(msgs))
	}
}

// TestEngineDoExecutingLogsResultFromExecuteSync verifies that the result text
// returned by ExecuteSync (the P0-1 sync path) is written into the per-node
// EXECUTING log as a PASS entry with the real result detail.
func TestEngineDoExecutingLogsResultFromExecuteSync(t *testing.T) {
	store := tempStore(t)
	notifier := &mockNotifier{}
	e := NewEngine(DefaultConfig(), store, notifier)
	t.Cleanup(func() { e.Shutdown() })

	mock := &recordingExecutor{out: "sync-result-xyz: 完成"}
	e.SetExecutor(mock)

	goal := &Goal{
		GoalID:      "g-sync-result",
		Description: "sync result test",
		State:       StateExecuting,
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
	}
	plan := &Plan{GoalID: "g-sync-result", PlanVersion: "1", Tasks: []TaskNode{
		{TaskID: "t1", Description: "task one", MustHaves: []string{"mh-1"}},
	}}
	task := newEngineTestTask(e, goal, plan, &Budget{GoalID: "g-sync-result", MaxRounds: 3})
	t.Cleanup(task.cancel)

	task.doExecuting()

	entry, err := store.ReadLogEntry("g-sync-result", "t1_executing.log")
	if err != nil {
		t.Fatalf("expected t1 execution log: %v", err)
	}
	text := string(entry)
	if !strings.Contains(text, `"PASS"`) {
		t.Errorf("execution log missing PASS status: %s", text)
	}
	if !strings.Contains(text, "sync-result-xyz") {
		t.Errorf("execution log missing ExecuteSync result detail: %s", text)
	}
}

// TestEngineDoExecutingErrorContinues verifies that when ExecuteSync returns an
// error, the node is recorded as FAIL, the engine does not panic, and the
// remaining TaskNodes are still executed (task continues).
func TestEngineDoExecutingErrorContinues(t *testing.T) {
	store := tempStore(t)
	notifier := &mockNotifier{}
	e := NewEngine(DefaultConfig(), store, notifier)
	t.Cleanup(func() { e.Shutdown() })

	mock := &recordingExecutor{err: &testError{"sync execution failed"}}
	e.SetExecutor(mock)

	goal := &Goal{
		GoalID:      "g-sync-fail",
		Description: "sync fail test",
		State:       StateExecuting,
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
	}
	plan := &Plan{GoalID: "g-sync-fail", PlanVersion: "1", Tasks: []TaskNode{
		{TaskID: "t1", Description: "task one", MustHaves: []string{"mh-1"}},
		{TaskID: "t2", Description: "task two", MustHaves: []string{"mh-2"}},
	}}
	task := newEngineTestTask(e, goal, plan, &Budget{GoalID: "g-sync-fail", MaxRounds: 3})
	t.Cleanup(task.cancel)

	// Must not panic; both nodes are attempted even though the first fails.
	task.doExecuting()

	if got := mock.callCount(); got != 2 {
		t.Fatalf("executor calls = %d, want 2 (task continues after failure)", got)
	}
	entry, err := store.ReadLogEntry("g-sync-fail", "t1_executing.log")
	if err != nil {
		t.Fatalf("expected t1 execution log: %v", err)
	}
	if !strings.Contains(string(entry), `"FAIL"`) {
		t.Errorf("execution log missing FAIL status: %s", string(entry))
	}
	if !strings.Contains(string(entry), "sync execution failed") {
		t.Errorf("execution log missing failure detail: %s", string(entry))
	}
	// The second node should also have an execution log (not skipped).
	if _, err := store.ReadLogEntry("g-sync-fail", "t2_executing.log"); err != nil {
		t.Errorf("expected t2 execution log (task continues): %v", err)
	}
}

// ===================== P0-05: crash recovery =====================

// crashStoreTask creates a persisted goal through a fresh engine, then
// shuts the engine down immediately to simulate a crash (disk state remains,
// in-memory task goroutine is cancelled). It returns the persisted goalID.
func crashStoreTask(t *testing.T, cfg Config, store *Store, notifier *mockNotifier) string {
	t.Helper()
	e := NewEngine(cfg, store, notifier)
	g, err := e.NewGoal("recover me", "scope", "telegram", "chat-42")
	if err != nil {
		t.Fatalf("NewGoal: %v", err)
	}
	e.Shutdown() // simulate crash: cancel goroutine, leave disk state
	return g.GoalID
}

func TestEngineRecoverNonTerminal(t *testing.T) {
	store := tempStore(t)
	notifier := &mockNotifier{}
	goalID := crashStoreTask(t, DefaultConfig(), store, notifier)

	// Rebuild the engine as if the server restarted.
	e2 := NewEngine(DefaultConfig(), store, notifier)
	t.Cleanup(func() { e2.Shutdown() })

	recovered := e2.Recover()
	if len(recovered) != 1 {
		t.Fatalf("Recover returned %d summaries, want 1: %+v", len(recovered), recovered)
	}
	if recovered[0].GoalID != goalID {
		t.Errorf("recovered goal id = %q, want %q", recovered[0].GoalID, goalID)
	}
	if recovered[0].State != string(StatePlanning) {
		t.Errorf("recovered state = %q, want %q", recovered[0].State, string(StatePlanning))
	}

	// Task must be present in memory again.
	if _, ok := e2.tasks.Load(goalID); !ok {
		t.Fatal("task not present in e.tasks after Recover")
	}

	// The resumed task goroutine must be routable: a reply to its gates should
	// no longer report "goal not found".
	if err := e2.Reply("plan", goalID, "approve", "ok"); err != nil {
		t.Errorf("Reply after Recover: %v", err)
	}

	// List() (from the store) must also report the recovered goal.
	listed := e2.List()
	if len(listed) != 1 || listed[0].GoalID != goalID {
		t.Errorf("List() after Recover = %+v, want 1 entry with id %q", listed, goalID)
	}
}

// TestEngineRecoverLegacyStateNormalizes verifies backward compatibility with
// old saves (P0-2/P0-3/P0-4): a goal.json whose state is one of the removed
// legacy states (GROUNDING/EVALUATING/REVIEWING/FINAL_APPROVAL) must load
// without panic and be normalized to PLANNING by the run loop's default branch.
func TestEngineRecoverLegacyStateNormalizes(t *testing.T) {
	legacyStates := []State{
		State("GROUNDING"),
		State("EVALUATING"),
		State("REVIEWING"),
		State("FINAL_APPROVAL"),
	}

	for _, legacy := range legacyStates {
		t.Run(string(legacy), func(t *testing.T) {
			store := tempStore(t)
			notifier := &mockNotifier{}
			goalID := "g-legacy-" + strings.ToLower(strings.ReplaceAll(string(legacy), "_", "-"))

			plan := &Plan{GoalID: goalID, PlanVersion: "legacy-v1", Tasks: []TaskNode{
				{TaskID: "t1", Description: "legacy subtask"},
			}}
			legacyGoal := &Goal{
				GoalID:      goalID,
				Description: "legacy save",
				State:       legacy, // deliberately an old-state string
				CreatedAt:   time.Now(),
				UpdatedAt:   time.Now(),
			}
			if err := store.SaveAll(goalID, legacyGoal, plan, &Budget{GoalID: goalID}); err != nil {
				t.Fatalf("SaveAll legacy save: %v", err)
			}

			e := NewEngine(DefaultConfig(), store, notifier)
			t.Cleanup(func() { e.Shutdown() })

			recovered := e.Recover()
			if len(recovered) != 1 {
				t.Fatalf("Recover returned %d summaries, want 1: %+v", len(recovered), recovered)
			}

			// The run-loop default branch must normalize the legacy state to
			// PLANNING asynchronously. Poll until the goroutine has run once.
			deadline := time.Now().Add(3 * time.Second)
			var normalized bool
			for time.Now().Before(deadline) {
				g, err := store.LoadState(goalID)
				if err == nil && g.State == StatePlanning {
					normalized = true
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if !normalized {
				g, _ := store.LoadState(goalID)
				t.Fatalf("legacy state %s not normalized to PLANNING, got %q", legacy, g.State)
			}
		})
	}
}

func TestEngineRecoverSkipsTerminal(t *testing.T) {
	store := tempStore(t)
	notifier := &mockNotifier{}
	goalID := crashStoreTask(t, DefaultConfig(), store, notifier)

	// Mark the goal terminal on disk (e.g. it completed before the crash).
	goal, err := store.LoadState(goalID)
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	goal.State = StateCompleted
	if err := store.SaveState(goalID, goal); err != nil {
		t.Fatalf("SaveState: %v", err)
	}

	e2 := NewEngine(DefaultConfig(), store, notifier)
	t.Cleanup(func() { e2.Shutdown() })

	recovered := e2.Recover()
	if len(recovered) != 0 {
		t.Fatalf("Recover returned %d summaries for terminal task, want 0", len(recovered))
	}
	if _, ok := e2.tasks.Load(goalID); ok {
		t.Fatal("terminal task was resumed in memory, want skip")
	}
}

func TestEngineRecoverSkipsCorrupt(t *testing.T) {
	store := tempStore(t)
	notifier := &mockNotifier{}
	goalID := crashStoreTask(t, DefaultConfig(), store, notifier)

	// Corrupt the plan_version invariant so LoadTask rejects the goal.
	goal, err := store.LoadState(goalID)
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	goal.PlanVersion = "999" // must mismatch plan.PlanVersion ("1")
	if err := store.SaveState(goalID, goal); err != nil {
		t.Fatalf("SaveState: %v", err)
	}

	e2 := NewEngine(DefaultConfig(), store, notifier)
	t.Cleanup(func() { e2.Shutdown() })

	// Must not panic; corrupt goal is skipped.
	recovered := e2.Recover()
	if len(recovered) != 0 {
		t.Fatalf("Recover returned %d summaries for corrupt task, want 0", len(recovered))
	}
	if _, ok := e2.tasks.Load(goalID); ok {
		t.Fatal("corrupt task was resumed in memory, want skip")
	}
}

func TestEngineRecoverIdempotent(t *testing.T) {
	store := tempStore(t)
	notifier := &mockNotifier{}
	goalID := crashStoreTask(t, DefaultConfig(), store, notifier)

	e2 := NewEngine(DefaultConfig(), store, notifier)
	t.Cleanup(func() { e2.Shutdown() })

	first := e2.Recover()
	second := e2.Recover()
	if len(first) != 1 {
		t.Fatalf("first Recover returned %d summaries, want 1", len(first))
	}
	if len(second) != 0 {
		// Second call is idempotent: the goal is already in memory and is
		// skipped, so no new summaries are returned and no goroutine starts.
		t.Fatalf("second Recover returned %d summaries, want 0 (idempotent skip)", len(second))
	}

	// Exactly one in-memory task goroutine entry must exist.
	count := 0
	e2.tasks.Range(func(key, value any) bool {
		count++
		if key != goalID {
			t.Errorf("unexpected task in memory: %v", key)
		}
		return true
	})
	if count != 1 {
		t.Errorf("in-memory tasks after double Recover = %d, want 1", count)
	}
}
