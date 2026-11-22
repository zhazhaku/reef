// Package policy defines the session-level permission policy interface.
//
// U6 (工具级审批) reserves only this interface; supervised per-tool approval is
// intentionally NOT implemented in the MVP. The default mode is "auto" (all
// tools allowed without human approval). Future extensions (rules, per-tool
// approval lists, escalation hooks) can be added to Policy without changing
// the Mode contract.
package policy

// Mode identifies a session permission mode.
type Mode string

const (
	// ModeAuto allows all tool executions without human approval.
	ModeAuto Mode = "auto"
	// ModeSupervised requires human approval before tool execution (reserved,
	// not implemented in MVP — see U6).
	ModeSupervised Mode = "supervised"
)

// Policy is the session permission policy. Only Mode is defined today; the
// struct is the reserved extension point for per-tool rules (U6).
type Policy struct {
	Mode Mode `json:"mode"`
}

// Default returns the default policy: auto mode.
func Default() Policy {
	return Policy{Mode: ModeAuto}
}

// Valid reports whether the policy uses a known mode.
func (p Policy) Valid() bool {
	switch p.Mode {
	case ModeAuto, ModeSupervised:
		return true
	default:
		return false
	}
}

// Allowed reports whether an operation with the given required mode is allowed
// under this policy without further human intervention.
//
//   - auto: all operations are allowed (returns true for any required mode).
//   - supervised: an operation that itself requires supervised approval is NOT
//     yet allowed (returns false) — it must wait for human approval; ordinary
//     auto operations remain allowed.
func (p Policy) Allowed(required Mode) bool {
	if p.Mode == ModeSupervised {
		return required != ModeSupervised
	}
	return true
}
