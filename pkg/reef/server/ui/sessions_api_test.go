package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhazhaku/reef/pkg/bus"
	channelui "github.com/zhazhaku/reef/pkg/channels/ui"
	"github.com/zhazhaku/reef/pkg/config"
	"github.com/zhazhaku/reef/pkg/memory"
	"github.com/zhazhaku/reef/pkg/routing"
	"github.com/zhazhaku/reef/pkg/session"
)

func newSessionTestHandler(t *testing.T) (*Handler, *http.ServeMux, *memory.JSONLStore) {
	t.Helper()
	h, _, _ := newTestSetup()
	dir := t.TempDir()
	store, err := memory.NewJSONLStore(dir)
	if err != nil {
		t.Fatalf("NewJSONLStore: %v", err)
	}
	h.SetSessionStore(store)
	h.SetReefSessionIO(NewReefSessionIO(dir, nil))
	return h, newTestMux(h), store
}

func doJSON(t *testing.T, mux *http.ServeMux, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var rd *bytes.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		rd = bytes.NewReader(data)
	} else {
		rd = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func createTestSession(t *testing.T, mux *http.ServeMux) (sessionID, sessionKey string) {
	t.Helper()
	rec := doJSON(t, mux, http.MethodPost, "/api/v2/sessions", map[string]any{
		"title": "测试会话",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("create session status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var resp V2SessionCreateResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode create response: %v", err)
	}
	if resp.SessionKey == "" || resp.SessionID == "" {
		t.Fatalf("create response missing session key/id: %+v", resp)
	}
	if resp.Title != "测试会话" {
		t.Fatalf("create response title = %q, want 测试会话", resp.Title)
	}
	return resp.SessionID, resp.SessionKey
}

func TestSessionCreateAndDetail(t *testing.T) {
	h, mux, _ := newSessionTestHandler(t)
	_ = h
	sid, skey := createTestSession(t, mux)

	rec := doJSON(t, mux, http.MethodGet, "/api/v2/sessions/"+skey, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("detail status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var detail V2SessionDetailResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if detail.SessionKey != skey {
		t.Errorf("detail key = %q, want %q", detail.SessionKey, skey)
	}
	if detail.SessionID != sid {
		t.Errorf("detail id = %q, want %q", detail.SessionID, sid)
	}
	if detail.Title != "测试会话" {
		t.Errorf("detail title = %q, want 测试会话", detail.Title)
	}
	if len(detail.Scope) == 0 {
		t.Errorf("detail scope empty")
	}
}

func TestSessionListPagination(t *testing.T) {
	_, mux, _ := newSessionTestHandler(t)
	createTestSession(t, mux)
	createTestSession(t, mux)

	rec := doJSON(t, mux, http.MethodGet, "/api/v2/sessions?limit=1&offset=0", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list status = %d", rec.Code)
	}
	var list V2SessionListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if list.Total != 2 {
		t.Errorf("total = %d, want 2", list.Total)
	}
	if len(list.Sessions) != 1 {
		t.Errorf("len(sessions) = %d, want 1 (limit)", len(list.Sessions))
	}
	if list.Limit != 1 || list.Offset != 0 {
		t.Errorf("pagination fields = %d/%d, want 1/0", list.Limit, list.Offset)
	}
}

func TestSessionListTagFilter(t *testing.T) {
	_, mux, _ := newSessionTestHandler(t)
	_, skey := createTestSession(t, mux)

	// Tag the first session.
	rec := doJSON(t, mux, http.MethodPut, "/api/v2/sessions/"+skey+"/tags", map[string]any{
		"tags": []string{"research", "ui"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("tags status = %d, body=%s", rec.Code, rec.Body.String())
	}

	// No filter -> 1 session.
	rec = doJSON(t, mux, http.MethodGet, "/api/v2/sessions", nil)
	var list V2SessionListResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &list)
	if list.Total != 1 {
		t.Fatalf("total = %d, want 1", list.Total)
	}

	// Filter by tag research -> 1.
	rec = doJSON(t, mux, http.MethodGet, "/api/v2/sessions?tag=research", nil)
	_ = json.Unmarshal(rec.Body.Bytes(), &list)
	if list.Total != 1 {
		t.Errorf("tag filter total = %d, want 1", list.Total)
	}

	// Filter by tag missing -> 0.
	rec = doJSON(t, mux, http.MethodGet, "/api/v2/sessions?tag=nope", nil)
	_ = json.Unmarshal(rec.Body.Bytes(), &list)
	if list.Total != 0 {
		t.Errorf("missing tag filter total = %d, want 0", list.Total)
	}
}

func TestSessionUpdateTitleAndTags(t *testing.T) {
	_, mux, _ := newSessionTestHandler(t)
	_, skey := createTestSession(t, mux)

	rec := doJSON(t, mux, http.MethodPut, "/api/v2/sessions/"+skey, map[string]any{
		"title": "新标题",
		"tags":  []string{"a", "b"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("update status = %d, body=%s", rec.Code, rec.Body.String())
	}

	rec = doJSON(t, mux, http.MethodGet, "/api/v2/sessions/"+skey, nil)
	var detail V2SessionDetailResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &detail)
	if detail.Title != "新标题" {
		t.Errorf("title = %q, want 新标题", detail.Title)
	}
	if len(detail.Tags) != 2 || detail.Tags[0] != "a" {
		t.Errorf("tags = %v, want [a b]", detail.Tags)
	}
}

func TestSessionClearAndDelete(t *testing.T) {
	_, mux, store := newSessionTestHandler(t)
	_, skey := createTestSession(t, mux)

	rec := doJSON(t, mux, http.MethodPost, "/api/v2/sessions/"+skey+"/clear", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("clear status = %d, body=%s", rec.Code, rec.Body.String())
	}
	// Session meta still exists after clear.
	if _, err := store.GetSessionMeta(context.Background(), skey); err != nil {
		t.Error("session meta should survive clear")
	}

	rec = doJSON(t, mux, http.MethodDelete, "/api/v2/sessions/"+skey, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete status = %d, body=%s", rec.Code, rec.Body.String())
	}
	// After delete the meta file is gone.
	if store.MetaExists(skey) {
		t.Error("meta should be gone after delete")
	}
}

func TestSessionDetailNotFound(t *testing.T) {
	_, mux, _ := newSessionTestHandler(t)
	rec := doJSON(t, mux, http.MethodGet, "/api/v2/sessions/sk_v1_missing", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("detail not found status = %d, want 404", rec.Code)
	}
}

func TestGenerateUISessionID(t *testing.T) {
	a := generateUISessionID()
	b := generateUISessionID()
	if !strings.HasPrefix(a, "ui_") {
		t.Fatalf("id = %q, want ui_ prefix", a)
	}
	if a == b {
		t.Fatal("ids should be unique")
	}
}

// TestSessionCreateKeyMatchesAgentAllocation verifies P1-4: the key returned
// by POST /api/v2/sessions equals the key the agent routing layer derives for
// the same ui session (mirroring pkg/session/buildSessionScope with default
// agent "main", account "default", dimensions ["chat"] and chat value
// "direct:<lowercase-session-id>").
func TestSessionCreateKeyMatchesAgentAllocation(t *testing.T) {
	h, mux, _ := newSessionTestHandler(t)
	_ = h
	sessionID, sessionKey := createTestSession(t, mux)

	agentAllocatedScope := session.SessionScope{
		Version:    session.ScopeVersionV1,
		AgentID:    routing.NormalizeAgentID(""),
		Channel:    "ui",
		Account:    routing.NormalizeAccountID(""),
		Dimensions: []string{"chat"},
		Values: map[string]string{
			"chat": "direct:" + strings.ToLower(sessionID),
		},
	}
	want := session.BuildSessionKey(agentAllocatedScope)
	if sessionKey != want {
		t.Fatalf("session key = %q, want agent-allocation key %q (scope mismatch)", sessionKey, want)
	}
}

// TestSessionCreateRegistersKeyOnUIChannel verifies that when the UI channel
// is injected, creating a session registers its canonical key so future
// inbound turns route under the exact key (P1-4 fix).
func TestSessionCreateRegistersKeyOnUIChannel(t *testing.T) {
	h, mux, _ := newSessionTestHandler(t)
	ch, err := channelui.NewUIChannel(&config.Channel{}, &config.UISettings{}, bus.NewMessageBus())
	if err != nil {
		t.Fatalf("NewUIChannel: %v", err)
	}
	h.SetUIChannel(ch)

	sessionID, sessionKey := createTestSession(t, mux)
	if got := ch.SessionKey(sessionID); got != sessionKey {
		t.Fatalf("registered session key = %q, want %q", got, sessionKey)
	}
	if got := ch.SessionKey("ui_unknown"); got != "" {
		t.Fatalf("unregistered session key = %q, want empty", got)
	}
}

func TestSessionUpdatePreservesTagsWhenOmitted(t *testing.T) {
	_, mux, store := newSessionTestHandler(t)
	_, skey := createTestSession(t, mux)

	// Seed tags.
	rec := doJSON(t, mux, http.MethodPut, "/api/v2/sessions/"+skey+"/tags", map[string]any{
		"tags": []string{"research", "ui"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("tags seed status = %d", rec.Code)
	}

	// PUT title only: existing tags must be preserved (P2-2).
	rec = doJSON(t, mux, http.MethodPut, "/api/v2/sessions/"+skey, map[string]any{
		"title": "renamed",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("update status = %d", rec.Code)
	}
	meta, _ := store.GetSessionMeta(context.Background(), skey)
	if len(meta.Tags) != 2 || meta.Tags[0] != "research" {
		t.Fatalf("tags after title-only update = %v, want [research ui]", meta.Tags)
	}

	// Explicit empty tags clears (P2-2).
	rec = doJSON(t, mux, http.MethodPut, "/api/v2/sessions/"+skey, map[string]any{
		"tags": []string{},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("clear-tags status = %d", rec.Code)
	}
	meta, _ = store.GetSessionMeta(context.Background(), skey)
	if len(meta.Tags) != 0 {
		t.Fatalf("tags after explicit clear = %v, want empty", meta.Tags)
	}
}

func TestSessionExportZIP(t *testing.T) {
	_, mux, _ := newSessionTestHandler(t)
	_, skey := createTestSession(t, mux)

	rec := doJSON(t, mux, http.MethodGet, "/api/v2/sessions/"+skey+"/export", nil)
	if rec.Code == http.StatusNotImplemented {
		t.Fatal("export should be wired (not 501)")
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("export status = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/zip" {
		t.Errorf("export content-type = %q, want application/zip", ct)
	}
	if len(rec.Body.Bytes()) == 0 {
		t.Fatal("export body empty")
	}
}

func TestSessionImportAsNewKeyConsistency(t *testing.T) {
	// Build a source session (meta + empty jsonl) and export it through the
	// helper, then import as_new and verify meta.key == returned key == file.
	srcDir := t.TempDir()
	dstDir := t.TempDir()
	srcKey := "sk_v1_src_import_test"

	store, err := memory.NewJSONLStore(srcDir)
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	if err := store.UpsertSessionMeta(context.Background(), srcKey, nil, nil); err != nil {
		t.Fatalf("upsert meta: %v", err)
	}
	if err := store.UpdateSessionMeta(context.Background(), srcKey, "imported", []string{"a"}); err != nil {
		t.Fatalf("update meta: %v", err)
	}

	srcIO := NewReefSessionIO(srcDir, nil)
	zipData, err := srcIO.ExportSession(srcKey)
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	if len(zipData) == 0 {
		t.Fatal("export empty")
	}

	dstIO := NewReefSessionIO(dstDir, nil)
	_, newKey, unresolved, err := dstIO.ImportSession(zipData, ImportAsNew)
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if newKey == "" || newKey == srcKey {
		t.Fatalf("as_new key = %q, want fresh != %q", newKey, srcKey)
	}
	// mediaStore is nil here, so the helper reports the expected downgrade token.
	if len(unresolved) != 1 || unresolved[0] != "media-store-unavailable" {
		t.Fatalf("unresolved = %v, want [media-store-unavailable]", unresolved)
	}

	// meta.key must equal the returned key and the persisted file name.
	// Use the destination store to load the imported meta.
	dstore, err := memory.NewJSONLStore(dstDir)
	if err != nil {
		t.Fatalf("dst store: %v", err)
	}
	imeta, err := dstore.GetSessionMeta(context.Background(), newKey)
	if err != nil {
		t.Fatalf("read imported meta: %v", err)
	}
	if imeta.Key != newKey {
		t.Fatalf("meta.key = %q, want %q", imeta.Key, newKey)
	}
	// Filename check: sanitized key + .meta.json must exist.
	jsonlPath := filepath.Join(dstDir, strings.ReplaceAll(newKey, ":", "_")+".jsonl")
	if _, err := os.Stat(jsonlPath); err != nil {
		t.Fatalf("imported jsonl missing: %v", err)
	}
}

// ---------------------------------------------------------------------------
// 阶段 C（C2/C3）：policy 预留 + scope 回传
// ---------------------------------------------------------------------------

func TestSessionCreateDefaultsPermissionModeAuto(t *testing.T) {
	h, mux, _ := newSessionTestHandler(t)
	_ = h
	rec := doJSON(t, mux, http.MethodPost, "/api/v2/sessions", map[string]any{
		"title": "默认权限",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("create status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var resp V2SessionCreateResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	var sc struct {
		Values map[string]string `json:"values"`
	}
	if err := json.Unmarshal(resp.Scope, &sc); err != nil {
		t.Fatalf("decode scope: %v", err)
	}
	if got := sc.Values["permission_mode"]; got != "auto" {
		t.Errorf("default permission_mode = %q, want auto", got)
	}
}

func TestSessionCreateWithPermissionMode(t *testing.T) {
	_, mux, _ := newSessionTestHandler(t)
	rec := doJSON(t, mux, http.MethodPost, "/api/v2/sessions", map[string]any{
		"title":           "审批模式",
		"permission_mode": "supervised",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("create status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var resp V2SessionCreateResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	var sc struct {
		Values map[string]string `json:"values"`
	}
	if err := json.Unmarshal(resp.Scope, &sc); err != nil {
		t.Fatalf("decode scope: %v", err)
	}
	if got := sc.Values["permission_mode"]; got != "supervised" {
		t.Errorf("permission_mode = %q, want supervised", got)
	}
}

func TestSessionCreateRejectsInvalidPermissionMode(t *testing.T) {
	_, mux, _ := newSessionTestHandler(t)
	rec := doJSON(t, mux, http.MethodPost, "/api/v2/sessions", map[string]any{
		"title":           "非法模式",
		"permission_mode": "manual",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid permission_mode status = %d, want 400, body=%s", rec.Code, rec.Body.String())
	}
}

func TestSessionListIncludesScope(t *testing.T) {
	_, mux, _ := newSessionTestHandler(t)
	createTestSession(t, mux)

	rec := doJSON(t, mux, http.MethodGet, "/api/v2/sessions", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var list V2SessionListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(list.Sessions) == 0 {
		t.Fatal("list empty")
	}
	got := false
	for _, s := range list.Sessions {
		if len(s.Scope) > 0 {
			got = true
			break
		}
	}
	if !got {
		t.Error("no session summary carries scope (C3: list must return scope)")
	}
}

func TestSessionDetailPermissionMode(t *testing.T) {
	_, mux, _ := newSessionTestHandler(t)
	_, skey := createTestSession(t, mux)

	rec := doJSON(t, mux, http.MethodGet, "/api/v2/sessions/"+skey, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("detail status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var detail V2SessionDetailResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if detail.PermissionMode != "auto" {
		t.Errorf("detail permission_mode = %q, want auto (C2/U6 default)", detail.PermissionMode)
	}
	if len(detail.Scope) == 0 {
		t.Error("detail scope empty (C3)")
	}
}

// TestSessionListExcludesChatroomPrefix verifies C-1: GET /api/v2/sessions
// must not return chatroom: pseudo-entries (the internal SeahorseChatStore
// conversation namespace), while real sessions remain present.
func TestSessionListExcludesChatroomPrefix(t *testing.T) {
	h, mux, store := newSessionTestHandler(t)
	ctx := context.Background()

	normal := "sk_v1_normal_session_abc"
	if err := store.UpsertSessionMeta(ctx, normal, nil, nil); err != nil {
		t.Fatalf("upsert normal meta: %v", err)
	}
	chatroomPseudo := "chatroom:ui_sess_test"
	if err := store.UpsertSessionMeta(ctx, chatroomPseudo, nil, nil); err != nil {
		t.Fatalf("upsert chatroom meta: %v", err)
	}

	rec := doJSON(t, mux, http.MethodGet, "/api/v2/sessions", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var list V2SessionListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode list: %v", err)
	}

	for _, s := range list.Sessions {
		if strings.HasPrefix(s.Key, "chatroom:") {
			t.Fatalf("session list contains chatroom pseudo entry: %q", s.Key)
		}
	}
	foundNormal := false
	for _, s := range list.Sessions {
		if s.Key == normal {
			foundNormal = true
			break
		}
	}
	if !foundNormal {
		t.Fatalf("real session %q not present in list (C-1 over-filtered)", normal)
	}
	_ = h
}
