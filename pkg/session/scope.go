package session

import "encoding/json"

// ScopeVersionV1 is the first structured session-scope schema version.
const ScopeVersionV1 = 1

// SessionScope describes the semantic session partition selected for a turn.
type SessionScope struct {
	Version    int               `json:"version"`
	AgentID    string            `json:"agent_id"`
	Channel    string            `json:"channel"`
	Account    string            `json:"account"`
	Dimensions []string          `json:"dimensions"`
	Values     map[string]string `json:"values"`
}

// EncodeScope serializes a SessionScope to JSON. The JSON shape is the
// canonical scope wire format shared by pkg/session and callers such as
// pkg/reef/server/ui (P2-3: single encoding path so future dimensions/fields
// don't drift between the two packages).
func EncodeScope(scope SessionScope) ([]byte, error) {
	return json.Marshal(scope)
}

// SessionScopeFromJSON parses a SessionScope from a canonical scope JSON blob.
// It returns (nil, nil) for an empty blob so callers can apply their own
// default; it returns a non-nil error for malformed JSON so callers can decide
// whether to degrade silently.
func SessionScopeFromJSON(raw []byte) (*SessionScope, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var scope SessionScope
	if err := json.Unmarshal(raw, &scope); err != nil {
		return nil, err
	}
	return &scope, nil
}

// CloneScope returns a deep copy of scope.
func CloneScope(scope *SessionScope) *SessionScope {
	if scope == nil {
		return nil
	}
	cloned := *scope
	if len(scope.Dimensions) > 0 {
		cloned.Dimensions = append([]string(nil), scope.Dimensions...)
	}
	if len(scope.Values) > 0 {
		cloned.Values = make(map[string]string, len(scope.Values))
		for key, value := range scope.Values {
			cloned.Values[key] = value
		}
	}
	return &cloned
}
