package session

import (
	"encoding/json"
	"reflect"
	"testing"
)

// TestScopeEncodeRoundTrip verifies EncodeScope + SessionScopeFromJSON are
// inverses (P2-3: canonical scope wire format shared by pkg/session and
// pkg/reef/server/ui).
func TestScopeEncodeRoundTrip(t *testing.T) {
	in := SessionScope{
		Version:    ScopeVersionV1,
		AgentID:    "agent-x",
		Channel:    "ui",
		Account:    "default",
		Dimensions: []string{"chat", "space"},
		Values: map[string]string{
			"chat":            "direct:abc123",
			"space":           "space:team-a",
			"permission_mode": "supervised",
		},
	}

	raw, err := EncodeScope(in)
	if err != nil {
		t.Fatalf("EncodeScope: %v", err)
	}
	if len(raw) == 0 {
		t.Fatal("EncodeScope returned empty bytes")
	}

	out, err := SessionScopeFromJSON(raw)
	if err != nil {
		t.Fatalf("SessionScopeFromJSON: %v", err)
	}
	if out == nil {
		t.Fatal("SessionScopeFromJSON returned nil scope")
	}
	if !reflect.DeepEqual(*out, in) {
		t.Errorf("round-trip mismatch:\n got  %+v\n want %+v", *out, in)
	}
}

// TestSessionScopeFromJSONEmpty verifies an empty blob yields (nil, nil) so
// callers can apply their own default.
func TestSessionScopeFromJSONEmpty(t *testing.T) {
	sc, err := SessionScopeFromJSON(nil)
	if err != nil {
		t.Fatalf("SessionScopeFromJSON(nil): %v", err)
	}
	if sc != nil {
		t.Errorf("SessionScopeFromJSON(nil) = %+v, want nil", sc)
	}

	sc, err = SessionScopeFromJSON([]byte{})
	if err != nil {
		t.Fatalf("SessionScopeFromJSON(empty): %v", err)
	}
	if sc != nil {
		t.Errorf("SessionScopeFromJSON(empty) = %+v, want nil", sc)
	}
}

// TestSessionScopeFromJSONMalformed verifies malformed JSON returns an error.
func TestSessionScopeFromJSONMalformed(t *testing.T) {
	if _, err := SessionScopeFromJSON([]byte("not-json")); err == nil {
		t.Fatal("SessionScopeFromJSON(malformed) = nil error, want error")
	}
}

// TestSessionScopeJSONShapePinned pins the canonical wire format so future
// field additions don't silently change the JSON contract (P2-3).
func TestSessionScopeJSONShapePinned(t *testing.T) {
	scope := SessionScope{
		Version:    ScopeVersionV1,
		AgentID:    "a",
		Channel:    "ui",
		Account:    "default",
		Dimensions: []string{"chat"},
		Values: map[string]string{
			"chat": "direct:id",
		},
	}
	raw, err := EncodeScope(scope)
	if err != nil {
		t.Fatalf("EncodeScope: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	wantKeys := []string{"version", "agent_id", "channel", "account", "dimensions", "values"}
	for _, k := range wantKeys {
		if _, ok := decoded[k]; !ok {
			t.Errorf("encoded scope missing key %q (raw=%s)", k, string(raw))
		}
	}
}
