package ui

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

// scopeRaw builds a canonical SessionScope JSON blob for a channel + chat.
func scopeRaw(channel, chat string) json.RawMessage {
	raw, _ := json.Marshal(map[string]any{
		"version": 1,
		"channel": channel,
		"values":  map[string]string{"chat": chat},
	})
	return raw
}

func summary(key, channel, chat string, msgs int, updated time.Time) V2SessionSummary {
	s := V2SessionSummary{
		Key:          key,
		ID:           key,
		MessageCount: msgs,
		UpdatedAt:    updated,
	}
	if channel != "" || chat != "" {
		s.Scope = scopeRaw(channel, chat)
	}
	return s
}

func TestSessionIdentityFor(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name string
		sum  V2SessionSummary
		want string
	}{
		{"scope present", summary("agent:cron-1", "feishu", "direct:oc_x", 0, now), "feishu|direct:oc_x"},
		{"scope missing falls back to key", summary("agent:cron-1", "", "", 0, now), "agent:cron-1"},
		{"scope malformed falls back to key", V2SessionSummary{Key: "agent:cron-1", Scope: json.RawMessage(`{bad`)}, "agent:cron-1"},
		{"scope no chat falls back to key", summary("agent:cron-1", "feishu", "", 0, now), "agent:cron-1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sessionIdentityFor(tc.sum); got != tc.want {
				t.Fatalf("sessionIdentityFor() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestMergeSessionIdentities(t *testing.T) {
	now := time.Now()
	older := now.Add(-time.Hour)

	t.Run("sk_v1_ representative wins over agent:cron rows", func(t *testing.T) {
		out := []V2SessionSummary{
			summary("agent:cron-1", "feishu", "direct:oc_x", 50, older),
			summary("sk_v1_abc", "feishu", "direct:oc_x", 2015, now),
			summary("agent:cron-2", "feishu", "direct:oc_x", 30, older),
		}
		got := mergeSessionIdentities(out)
		if len(got) != 1 {
			t.Fatalf("merged len = %d, want 1 (%+v)", len(got), got)
		}
		if got[0].Key != "sk_v1_abc" {
			t.Fatalf("representative key = %q, want sk_v1_abc", got[0].Key)
		}
	})

	t.Run("largest message_count wins among pure agent:cron rows", func(t *testing.T) {
		out := []V2SessionSummary{
			summary("agent:cron-1", "feishu", "direct:oc_x", 5, older),
			summary("agent:cron-2", "feishu", "direct:oc_x", 42, now),
			summary("agent:cron-3", "feishu", "direct:oc_x", 9, older),
		}
		got := mergeSessionIdentities(out)
		if len(got) != 1 {
			t.Fatalf("merged len = %d, want 1", len(got))
		}
		if got[0].Key != "agent:cron-2" {
			t.Fatalf("representative key = %q, want agent:cron-2 (max message_count)", got[0].Key)
		}
	})

	t.Run("tie on message_count picks newest updated_at", func(t *testing.T) {
		out := []V2SessionSummary{
			summary("agent:cron-1", "feishu", "direct:oc_x", 10, older),
			summary("agent:cron-2", "feishu", "direct:oc_x", 10, now),
		}
		got := mergeSessionIdentities(out)
		if len(got) != 1 {
			t.Fatalf("merged len = %d, want 1", len(got))
		}
		if got[0].Key != "agent:cron-2" {
			t.Fatalf("representative key = %q, want agent:cron-2 (newest updated_at)", got[0].Key)
		}
	})

	t.Run("different scopes are not merged", func(t *testing.T) {
		out := []V2SessionSummary{
			summary("sk_v1_a", "feishu", "direct:oc_a", 1, now),
			summary("sk_v1_b", "feishu", "direct:oc_b", 1, now),
			summary("agent:cron-x", "feishu", "direct:oc_a", 99, older),
		}
		got := mergeSessionIdentities(out)
		if len(got) != 2 {
			t.Fatalf("merged len = %d, want 2 (oc_a merged, oc_b separate)", len(got))
		}
		// First-seen order preserved: oc_a first (sk_v1_a), then oc_b.
		if got[0].Key != "sk_v1_a" {
			t.Fatalf("first row key = %q, want sk_v1_a", got[0].Key)
		}
		if got[1].Key != "sk_v1_b" {
			t.Fatalf("second row key = %q, want sk_v1_b", got[1].Key)
		}
	})

	t.Run("missing scope never merges (key fallback)", func(t *testing.T) {
		out := []V2SessionSummary{
			summary("agent:cron-1", "", "", 1, now),
			summary("agent:cron-2", "", "", 1, now),
		}
		got := mergeSessionIdentities(out)
		if len(got) != 2 {
			t.Fatalf("merged len = %d, want 2 (no scope -> per-key identity)", len(got))
		}
	})

	t.Run("single row is untouched", func(t *testing.T) {
		out := []V2SessionSummary{summary("sk_v1_abc", "feishu", "direct:oc_x", 10, now)}
		got := mergeSessionIdentities(out)
		if len(got) != 1 || got[0].Key != "sk_v1_abc" {
			t.Fatalf("single row mutated: %+v", got)
		}
	})
}

// TestSessionListMergesSameScope exercises the merge through the real HTTP
// handler: multiple JSONL metas sharing one scope (channel + chat) collapse to
// a single sk_v1_ representative.
func TestSessionListMergesSameScope(t *testing.T) {
	h, mux, store := newSessionTestHandler(t)
	ctx := context.Background()

	keys := []string{"agent:cron-1", "sk_v1_abc", "agent:cron-2"}
	for _, k := range keys {
		if err := store.UpsertSessionMeta(ctx, k, scopeRaw("feishu", "direct:oc_x"), nil); err != nil {
			t.Fatalf("UpsertSessionMeta(%s): %v", k, err)
		}
	}
	// A genuinely different chat must stay visible.
	if err := store.UpsertSessionMeta(ctx, "sk_v1_other", scopeRaw("feishu", "direct:oc_y"), nil); err != nil {
		t.Fatalf("UpsertSessionMeta(other): %v", err)
	}

	rec := doJSON(t, mux, http.MethodGet, "/api/v2/sessions", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var list V2SessionListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode list: %v", err)
	}

	if len(list.Sessions) != 2 {
		t.Fatalf("session list len = %d, want 2 (oc_x merged to sk_v1_abc + oc_y)", len(list.Sessions))
	}
	seen := map[string]bool{}
	for _, s := range list.Sessions {
		seen[s.Key] = true
	}
	if !seen["sk_v1_abc"] {
		t.Fatalf("merged representative sk_v1_abc missing from list: %+v", list.Sessions)
	}
	if !seen["sk_v1_other"] {
		t.Fatalf("distinct chat sk_v1_other missing from list: %+v", list.Sessions)
	}
	for _, k := range []string{"agent:cron-1", "agent:cron-2"} {
		if seen[k] {
			t.Fatalf("duplicate agent:cron row %q still present after merge: %+v", k, list.Sessions)
		}
	}
	if got := h.sessStore.ListSessions(); len(got) != 4 {
		t.Fatalf("store should still hold 4 raw keys (merge is list-level), got %d: %v", len(got), got)
	}
}
