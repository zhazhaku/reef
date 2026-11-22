package lht

import "fmt"

// State represents a lifecycle state in the LHT engine state machine.
// Using string type for human-readable debugging and JSON serialization.
type State string

// The 7 lifecycle states after P0-2/P0-3/P0-4 gate removal.
// GROUNDING / EVALUATING / REVIEWING / FINAL_APPROVAL were removed; old saves
// holding those strings are normalized to PLANNING by the run loop's default
// branch.
const (
	StatePlanning     State = "PLANNING"
	StateWaitApproval State = "WAIT_APPROVAL"
	StateExecuting    State = "EXECUTING"
	StateCompleted    State = "COMPLETED"
	StatePaused       State = "PAUSED"
	StateEscalated    State = "ESCALATED"
	StateAborted      State = "ABORTED"
)

// ErrIllegalTransition is returned when a state transition is not allowed.
var ErrIllegalTransition = fmt.Errorf("illegal state transition")

// transitions defines all legal state transitions (7-state machine).
// Terminal states (COMPLETED, ABORTED) have no entries.
// PAUSED/ESCALATED resume via EXECUTING; the exact pre-pause/pre-escalation
// state is tracked separately by the engine (PreviousState / EscalatedFrom).
var transitions = map[State][]State{
	StatePlanning:     {StateWaitApproval, StatePaused, StateAborted},
	StateWaitApproval: {StateExecuting, StatePlanning, StatePaused, StateAborted},
	StateExecuting:    {StateCompleted, StatePaused, StateEscalated, StateAborted},
	// COMPLETED: terminal, no transitions
	StatePaused:    {StateExecuting, StateAborted},
	StateEscalated: {StateExecuting, StateAborted},
	// ABORTED: terminal, no transitions
}

// CanTransition checks whether a transition from one state to another is legal.
// Returns nil if legal, or ErrIllegalTransition if not.
func CanTransition(from, to State) error {
	if from == to {
		return fmt.Errorf("%w: cannot transition from %s to itself", ErrIllegalTransition, from)
	}

	dests, ok := transitions[from]
	if !ok {
		// Terminal state (COMPLETED, ABORTED) — no transitions allowed.
		return fmt.Errorf("%w: %s is a terminal state, cannot transition to %s", ErrIllegalTransition, from, to)
	}

	for _, d := range dests {
		if d == to {
			return nil
		}
	}

	return fmt.Errorf("%w: cannot transition from %s to %s", ErrIllegalTransition, from, to)
}

// IsTerminal returns true if the state is a terminal state (COMPLETED or ABORTED).
func IsTerminal(s State) bool {
	return s == StateCompleted || s == StateAborted
}

// AllStates returns all 7 lifecycle states in declaration order.
func AllStates() []State {
	return []State{
		StatePlanning,
		StateWaitApproval,
		StateExecuting,
		StateCompleted,
		StatePaused,
		StateEscalated,
		StateAborted,
	}
}
