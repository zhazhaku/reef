package lht

import (
	"errors"
	"testing"
)

// C1-01: State enumeration completeness and transition table correctness.
// P0-2/P0-3/P0-4 gate removal: the state machine is slimmed from 11 to 7 states
// (GROUNDING / EVALUATING / REVIEWING / FINAL_APPROVAL are removed).

func TestStateEnumCompleteness(t *testing.T) {
	// All 7 states must be defined as distinct values
	states := []State{
		StatePlanning,
		StateWaitApproval,
		StateExecuting,
		StateCompleted,
		StatePaused,
		StateEscalated,
		StateAborted,
	}

	seen := make(map[State]bool)
	for i, s := range states {
		if s == "" {
			t.Errorf("state at index %d is empty string", i)
		}
		if seen[s] {
			t.Errorf("duplicate state value: %q", s)
		}
		seen[s] = true
	}

	if len(states) != 7 {
		t.Errorf("expected 7 states, got %d", len(states))
	}
}

func TestTransitionTablePlanning(t *testing.T) {
	// PLANNING → WAIT_APPROVAL | PAUSED | ABORTED
	expected := []State{StateWaitApproval, StatePaused, StateAborted}
	assertTransitions(t, StatePlanning, expected)
}

func TestTransitionTableWaitApproval(t *testing.T) {
	// WAIT_APPROVAL → EXECUTING | PLANNING(打回) | PAUSED | ABORTED
	expected := []State{StateExecuting, StatePlanning, StatePaused, StateAborted}
	assertTransitions(t, StateWaitApproval, expected)
}

func TestTransitionTableExecuting(t *testing.T) {
	// EXECUTING → COMPLETED (P0-2/P0-3: 内建验证后直接完成) | PAUSED | ESCALATED | ABORTED
	expected := []State{StateCompleted, StatePaused, StateEscalated, StateAborted}
	assertTransitions(t, StateExecuting, expected)
}

func TestTransitionTableCompleted(t *testing.T) {
	// COMPLETED → (terminal, no out-edges)
	assertTerminal(t, StateCompleted)
}

func TestTransitionTablePaused(t *testing.T) {
	// PAUSED → EXECUTING (resume) | ABORTED
	expected := []State{StateExecuting, StateAborted}
	assertTransitions(t, StatePaused, expected)
}

func TestTransitionTableEscalated(t *testing.T) {
	// ESCALATED → EXECUTING (resume) | ABORTED
	expected := []State{StateExecuting, StateAborted}
	assertTransitions(t, StateEscalated, expected)
}

func TestTransitionTableAborted(t *testing.T) {
	// ABORTED → (terminal, no out-edges)
	assertTerminal(t, StateAborted)
}

// --- Illegal transition tests ---

func TestIllegalTransitionCompletedToExecuting(t *testing.T) {
	err := CanTransition(StateCompleted, StateExecuting)
	if err == nil {
		t.Fatal("expected error for COMPLETED → EXECUTING, got nil")
	}
	if !errors.Is(err, ErrIllegalTransition) {
		t.Errorf("expected ErrIllegalTransition, got %v", err)
	}
}

func TestIllegalTransitionAbortedToPlanning(t *testing.T) {
	err := CanTransition(StateAborted, StatePlanning)
	if err == nil {
		t.Fatal("expected error for ABORTED → PLANNING, got nil")
	}
	if !errors.Is(err, ErrIllegalTransition) {
		t.Errorf("expected ErrIllegalTransition, got %v", err)
	}
}

func TestIllegalTransitionExecutingToPlanning(t *testing.T) {
	err := CanTransition(StateExecuting, StatePlanning)
	if err == nil {
		t.Fatal("expected error for EXECUTING → PLANNING, got nil")
	}
	if !errors.Is(err, ErrIllegalTransition) {
		t.Errorf("expected ErrIllegalTransition, got %v", err)
	}
}

func TestIllegalTransitionCompletedToAborted(t *testing.T) {
	err := CanTransition(StateCompleted, StateAborted)
	if err == nil {
		t.Fatal("expected error for COMPLETED → ABORTED, got nil")
	}
}

func TestIllegalTransitionSameState(t *testing.T) {
	// Self-loops should be rejected.
	err := CanTransition(StateExecuting, StateExecuting)
	if err == nil {
		t.Fatal("expected error for EXECUTING → EXECUTING (self-loop), got nil")
	}
}

// --- PAUSED/ESCALATED → ABORTED explicit termination ---

func TestPausedCanAbort(t *testing.T) {
	err := CanTransition(StatePaused, StateAborted)
	if err != nil {
		t.Errorf("PAUSED → ABORTED should be allowed (explicit termination path): %v", err)
	}
}

func TestEscalatedCanAbort(t *testing.T) {
	err := CanTransition(StateEscalated, StateAborted)
	if err != nil {
		t.Errorf("ESCALATED → ABORTED should be allowed (explicit termination path): %v", err)
	}
}

// --- CAN transition (positive cases, 7-state table) ---

func TestCanTransitionValid(t *testing.T) {
	cases := []struct {
		from, to State
	}{
		{StatePlanning, StateWaitApproval},
		{StatePlanning, StatePaused},
		{StatePlanning, StateAborted},
		{StateWaitApproval, StateExecuting},
		{StateWaitApproval, StatePlanning}, // 打回
		{StateWaitApproval, StatePaused},
		{StateWaitApproval, StateAborted},
		{StateExecuting, StateCompleted},
		{StateExecuting, StatePaused},
		{StateExecuting, StateEscalated},
		{StateExecuting, StateAborted},
		{StatePaused, StateExecuting}, // resume
		{StatePaused, StateAborted},
		{StateEscalated, StateExecuting}, // resume
		{StateEscalated, StateAborted},
	}

	for _, c := range cases {
		t.Run(string(c.from)+"→"+string(c.to), func(t *testing.T) {
			err := CanTransition(c.from, c.to)
			if err != nil {
				t.Errorf("%s → %s should be valid, got: %v", c.from, c.to, err)
			}
		})
	}
}

// --- Error type check ---

func TestErrIllegalTransitionIsError(t *testing.T) {
	var err error = ErrIllegalTransition
	if err.Error() == "" {
		t.Error("ErrIllegalTransition should have a non-empty error message")
	}
}

// --- Self-transition rejection (P2-01) ---

func TestIllegalTransitionSelf(t *testing.T) {
	for _, s := range AllStates() {
		t.Run(string(s), func(t *testing.T) {
			err := CanTransition(s, s)
			if err == nil {
				t.Errorf("self-transition %s → %s should be rejected", s, s)
			}
			if !errors.Is(err, ErrIllegalTransition) {
				t.Errorf("expected ErrIllegalTransition for self-transition %s, got %v", s, err)
			}
		})
	}
}

// --- Helpers ---

func assertTransitions(t *testing.T, from State, expected []State) {
	t.Helper()
	dests, ok := transitions[from]
	if !ok {
		t.Fatalf("no transitions defined for %s", from)
	}
	if len(dests) != len(expected) {
		t.Fatalf("%s transitions = %v (len %d), want %v (len %d)", from, dests, len(dests), expected, len(expected))
	}
	gotSet := make(map[State]bool)
	for _, d := range dests {
		gotSet[d] = true
	}
	for _, e := range expected {
		if !gotSet[e] {
			t.Errorf("%s: missing expected destination %q in %v", from, e, dests)
		}
	}
}

func assertTerminal(t *testing.T, s State) {
	t.Helper()
	dests, ok := transitions[s]
	if ok && len(dests) > 0 {
		t.Errorf("%s should be terminal (no transitions), got %v", s, dests)
	}
}

func canTransitionDirect(from, to State) bool {
	for _, d := range transitions[from] {
		if d == to {
			return true
		}
	}
	return false
}
