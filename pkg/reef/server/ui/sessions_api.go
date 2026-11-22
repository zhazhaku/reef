package ui

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/zhazhaku/reef/pkg/memory"
	"github.com/zhazhaku/reef/pkg/reef/policy"
	"github.com/zhazhaku/reef/pkg/routing"
	"github.com/zhazhaku/reef/pkg/session"
)

// Stage A2: Session management API (/api/v2/sessions/*).
//
// Routes are registered from RegisterRoutes; the handlers below operate on the
// optional injected stores (JSONL metadata store + seahorse engine). When no
// store is injected the endpoints still return structurally valid responses
// backed by whatever state is available (e.g. seahorse statuses only).

// ---------------------------------------------------------------------------
// Response/request shapes
// ---------------------------------------------------------------------------

// V2SessionSummary is one entry in the session list response.
type V2SessionSummary struct {
	ID           string          `json:"id"`
	Key          string          `json:"key"`
	Title        string          `json:"title,omitempty"`
	Tags         []string        `json:"tags,omitempty"`
	Scope        json.RawMessage `json:"scope,omitempty"`
	MessageCount int             `json:"message_count"`
	TokenCount   int             `json:"token_count"`
	UpdatedAt    time.Time       `json:"updated_at"`
}

// V2SessionListResponse is the response of GET /api/v2/sessions.
type V2SessionListResponse struct {
	Sessions []V2SessionSummary `json:"sessions"`
	Total    int                `json:"total"`
	Limit    int                `json:"limit"`
	Offset   int                `json:"offset"`
}

// V2SessionDetailResponse is the response of GET /api/v2/sessions/{key}.
type V2SessionDetailResponse struct {
	SessionID      string          `json:"session_id"`
	SessionKey     string          `json:"session_key"`
	Title          string          `json:"title,omitempty"`
	Tags           []string        `json:"tags,omitempty"`
	Scope          json.RawMessage `json:"scope,omitempty"`
	PermissionMode string          `json:"permission_mode,omitempty"`
	MessageCount   int             `json:"message_count"`
	TokenCount     int             `json:"token_count"`
	Summary        string          `json:"summary,omitempty"`
}

// V2SessionCreateRequest is the body of POST /api/v2/sessions.
type V2SessionCreateRequest struct {
	Title          string   `json:"title"`
	Agent          string   `json:"agent"`
	Skills         []string `json:"skills"`
	PermissionMode string   `json:"permission_mode"`
	Tags           []string `json:"tags,omitempty"`
}

// V2SessionCreateResponse is the response of POST /api/v2/sessions.
type V2SessionCreateResponse struct {
	SessionID  string          `json:"session_id"`
	SessionKey string          `json:"session_key"`
	Title      string          `json:"title,omitempty"`
	Scope      json.RawMessage `json:"scope"`
}

// V2SessionUpdateRequest is the body of PUT /api/v2/sessions/{key}.
// Tags is a pointer so an omitted field preserves existing tags (P2-2); pass
// an empty slice explicitly to clear them.
type V2SessionUpdateRequest struct {
	Title *string   `json:"title"`
	Tags  *[]string `json:"tags"`
}

// V2SessionTagsRequest is the body of PUT /api/v2/sessions/{key}/tags.
type V2SessionTagsRequest struct {
	Tags []string `json:"tags"`
}

// V2SessionOK is a generic {ok:true} response.
type V2SessionOK struct {
	OK      bool `json:"ok"`
	Cleared bool `json:"cleared,omitempty"`
}

// ---------------------------------------------------------------------------
// Routing
// ---------------------------------------------------------------------------

// routeV2Sessions handles /api/v2/sessions (list/create).
func (h *Handler) routeV2Sessions(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		h.handleV2SessionList(w, r)
	case http.MethodPost:
		h.handleV2SessionCreate(w, r)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// routeV2SessionSub handles /api/v2/sessions/{key}[/tags|/clear|/export|/import].
func (h *Handler) routeV2SessionSub(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/v2/sessions/")
	if path == "" {
		http.NotFound(w, r)
		return
	}

	// Split the first path segment as the session key. Session keys are
	// sk_v1_<sha256> or readable ui_<...> ids and never contain '/'.
	key := path
	rest := ""
	if idx := strings.IndexByte(path, '/'); idx >= 0 {
		key = path[:idx]
		rest = path[idx+1:]
	}

	switch rest {
	case "":
		// POST /api/v2/sessions/import has no {key} segment. The first path
		// segment is literally "import", so dispatch the import handler here
		// before treating it as a session key.
		if key == "import" && r.Method == http.MethodPost {
			h.handleV2SessionImport(w, r)
			return
		}
		h.handleV2SessionRoot(w, r, key)
	case "clear":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleV2SessionClear(w, r, key)
	case "tags":
		if r.Method != http.MethodPut {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleV2SessionTags(w, r, key)
	case "export":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleV2SessionExport(w, r, key)
	default:
		http.NotFound(w, r)
	}
}

// handleV2SessionRoot dispatches detail/delete/update on /api/v2/sessions/{key}.
func (h *Handler) handleV2SessionRoot(w http.ResponseWriter, r *http.Request, key string) {
	switch r.Method {
	case http.MethodGet:
		h.handleV2SessionDetail(w, r, key)
	case http.MethodDelete:
		h.handleV2SessionDelete(w, r, key)
	case http.MethodPut:
		h.handleV2SessionUpdate(w, r, key)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// ---------------------------------------------------------------------------
// Handlers
// ---------------------------------------------------------------------------

// handleV2SessionList implements GET /api/v2/sessions?limit&offset&tag&channel.
func (h *Handler) handleV2SessionList(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, offset := 50, 0
	if v := q.Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	if v := q.Get("offset"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			offset = n
		}
	}
	tagFilter := q.Get("tag")
	channelFilter := q.Get("channel")

	all := h.buildSessionSummaries(r.Context())

	// Filter by tag / channel.
	filtered := all[:0]
	for _, s := range all {
		if tagFilter != "" && !containsString(s.Tags, tagFilter) {
			continue
		}
		if channelFilter != "" && s.Channel() != channelFilter {
			continue
		}
		filtered = append(filtered, s)
	}

	// Sort by updated_at descending (most recent first).
	sort.SliceStable(filtered, func(i, j int) bool {
		return filtered[i].UpdatedAt.After(filtered[j].UpdatedAt)
	})

	total := len(filtered)
	if offset > total {
		offset = total
	}
	end := offset + limit
	if end > total {
		end = total
	}

	writeJSON(w, V2SessionListResponse{
		Sessions: filtered[offset:end],
		Total:    total,
		Limit:    limit,
		Offset:   offset,
	})
}

// handleV2SessionDetail implements GET /api/v2/sessions/{key}.
func (h *Handler) handleV2SessionDetail(w http.ResponseWriter, r *http.Request, key string) {
	meta, ok := h.sessionMeta(r.Context(), key)
	if !ok {
		http.NotFound(w, r)
		return
	}

	resp := V2SessionDetailResponse{
		SessionID:      sessionIDFromMeta(meta),
		SessionKey:     meta.Key,
		Title:          meta.Title,
		Tags:           meta.Tags,
		Scope:          meta.Scope,
		PermissionMode: permissionModeFromScope(meta.Scope),
		Summary:        meta.Summary,
	}
	if h.sessEngine != nil {
		if st, err := h.sessEngine.Store().GetSessionStatus(r.Context(), key); err == nil && st != nil {
			resp.MessageCount = st.Messages
			resp.TokenCount = st.TotalTokens
		}
	} else if st, err := h.engineStatus(r.Context(), key); err == nil && st != nil {
		resp.MessageCount = st.Messages
		resp.TokenCount = st.TotalTokens
	}

	writeJSON(w, resp)
}

// handleV2SessionCreate implements POST /api/v2/sessions.
func (h *Handler) handleV2SessionCreate(w http.ResponseWriter, r *http.Request) {
	var req V2SessionCreateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && err.Error() != "EOF" {
		http.Error(w, "invalid body: "+err.Error(), http.StatusBadRequest)
		return
	}

	sessionID := generateUISessionID()
	// The scope mirrors pkg/session/buildSessionScope so the derived key
	// (BuildSessionKey) matches what the agent routing layer computes when it
	// allocates a session for the same ui chat id (P1-4 fix). AgentID/Account
	// are normalized exactly like routing does (empty -> DefaultAgentID
	// "main" / DefaultAccountID "default") and the chat dimension value is
	// lower-cased like allocator.go does.
	// PermissionMode drives the session policy (U6). Empty request value
	// defaults to policy.Default() (auto) so the derived scope always carries a
	// recognized permission_mode.
	if req.PermissionMode == "" {
		req.PermissionMode = string(policy.Default().Mode)
	}
	if !(policy.Policy{Mode: policy.Mode(req.PermissionMode)}).Valid() {
		http.Error(w, "invalid permission_mode: "+req.PermissionMode, http.StatusBadRequest)
		return
	}
	scope := session.SessionScope{
		Version:    session.ScopeVersionV1,
		AgentID:    routing.NormalizeAgentID(req.Agent),
		Channel:    "ui",
		Account:    routing.NormalizeAccountID("default"),
		Dimensions: []string{"chat"},
		Values: map[string]string{
			"chat":            "direct:" + strings.ToLower(sessionID),
			"permission_mode": req.PermissionMode,
		},
	}
	scopeRaw, err := session.EncodeScope(scope)
	if err != nil {
		http.Error(w, "encode scope: "+err.Error(), http.StatusInternalServerError)
		return
	}
	key := session.BuildSessionKey(scope)

	h.sessMu.Lock()
	defer h.sessMu.Unlock()

	if h.sessStore != nil {
		if err := h.sessStore.UpsertSessionMeta(r.Context(), key, scopeRaw, nil); err != nil {
			http.Error(w, "persist session meta: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if err := h.sessStore.UpdateSessionMeta(r.Context(), key, req.Title, req.Tags); err != nil {
			http.Error(w, "persist session title: "+err.Error(), http.StatusInternalServerError)
			return
		}
	}

	// Register the canonical sk_v1_ key on the UI channel so future inbound
	// turns for this session are routed under the exact key (P1-4 fix).
	if h.uiChannel != nil {
		h.uiChannel.RegisterSession(sessionID, key)
	}

	writeJSON(w, V2SessionCreateResponse{
		SessionID:  sessionID,
		SessionKey: key,
		Title:      req.Title,
		Scope:      scopeRaw,
	})
}

// handleV2SessionDelete implements DELETE /api/v2/sessions/{key}.
func (h *Handler) handleV2SessionDelete(w http.ResponseWriter, r *http.Request, key string) {
	if h.sessStore != nil {
		if err := h.sessStore.DeleteSession(r.Context(), key); err != nil {
			http.Error(w, "delete session: "+err.Error(), http.StatusInternalServerError)
			return
		}
	}
	if h.sessEngine != nil {
		if err := h.sessEngine.ClearSession(r.Context(), key); err != nil {
			http.Error(w, "clear engine session: "+err.Error(), http.StatusInternalServerError)
			return
		}
	}
	writeJSON(w, V2SessionOK{OK: true})
}

// handleV2SessionClear implements POST /api/v2/sessions/{key}/clear.
func (h *Handler) handleV2SessionClear(w http.ResponseWriter, r *http.Request, key string) {
	if h.sessEngine != nil {
		if err := h.sessEngine.ClearSession(r.Context(), key); err != nil {
			http.Error(w, "clear session: "+err.Error(), http.StatusInternalServerError)
			return
		}
	} else if h.sessStore != nil {
		if err := h.sessStore.TruncateHistory(r.Context(), key, 0); err != nil {
			http.Error(w, "clear session: "+err.Error(), http.StatusInternalServerError)
			return
		}
	}
	writeJSON(w, V2SessionOK{OK: true, Cleared: true})
}

// handleV2SessionTags implements PUT /api/v2/sessions/{key}/tags.
func (h *Handler) handleV2SessionTags(w http.ResponseWriter, r *http.Request, key string) {
	var req V2SessionTagsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid body: "+err.Error(), http.StatusBadRequest)
		return
	}
	if h.sessStore == nil {
		http.Error(w, "session store not configured", http.StatusServiceUnavailable)
		return
	}
	meta, ok := h.sessionMeta(r.Context(), key)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if err := h.sessStore.UpdateSessionMeta(r.Context(), key, meta.Title, req.Tags); err != nil {
		http.Error(w, "update tags: "+err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]any{"tags": req.Tags})
}

// handleV2SessionUpdate implements PUT /api/v2/sessions/{key}.
func (h *Handler) handleV2SessionUpdate(w http.ResponseWriter, r *http.Request, key string) {
	var req V2SessionUpdateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid body: "+err.Error(), http.StatusBadRequest)
		return
	}
	if h.sessStore == nil {
		http.Error(w, "session store not configured", http.StatusServiceUnavailable)
		return
	}
	meta, ok := h.sessionMeta(r.Context(), key)
	if !ok {
		http.NotFound(w, r)
		return
	}
	title := meta.Title
	if req.Title != nil {
		title = *req.Title
	}
	// Only update tags when the request explicitly provides them; an omitted
	// tags field preserves the existing tags instead of clearing them (P2-2).
	tags := meta.Tags
	if req.Tags != nil {
		tags = *req.Tags
	}
	if err := h.sessStore.UpdateSessionMeta(r.Context(), key, title, tags); err != nil {
		http.Error(w, "update session: "+err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]any{"title": title, "tags": tags})
}

// handleV2SessionExport implements GET /api/v2/sessions/{key}/export.
// It streams a .reefsession ZIP containing manifest.json + meta.json +
// session.jsonl + media files. Returns 503 when the import/export helper has
// not been injected.
func (h *Handler) handleV2SessionExport(w http.ResponseWriter, r *http.Request, key string) {
	if h.reefIO == nil {
		http.Error(w, "import/export not configured", http.StatusServiceUnavailable)
		return
	}
	data, err := h.reefIO.ExportSession(key)
	if err != nil {
		http.Error(w, "export session: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.reefsession"`, strings.ReplaceAll(key, "/", "_")))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// handleV2SessionImport implements POST /api/v2/sessions/import.
// It accepts a multipart form with a "mode" field (overwrite|merge|as_new) and
// a "file" field containing the .reefsession ZIP.
func (h *Handler) handleV2SessionImport(w http.ResponseWriter, r *http.Request) {
	if h.reefIO == nil {
		http.Error(w, "import/export not configured", http.StatusServiceUnavailable)
		return
	}
	if err := r.ParseMultipartForm(64 << 20); err != nil { // 64 MiB cap
		http.Error(w, "invalid multipart form: "+err.Error(), http.StatusBadRequest)
		return
	}
	mode := ImportMode(r.FormValue("mode"))
	if mode == "" {
		mode = ImportOverwrite
	}
	if mode != ImportOverwrite && mode != ImportMerge && mode != ImportAsNew {
		http.Error(w, "invalid mode: "+string(mode)+" (want overwrite|merge|as_new)", http.StatusBadRequest)
		return
	}
	file, _, err := r.FormFile("file")
	if err != nil {
		http.Error(w, "missing file: "+err.Error(), http.StatusBadRequest)
		return
	}
	defer file.Close()
	data, err := io.ReadAll(file)
	if err != nil {
		http.Error(w, "read file: "+err.Error(), http.StatusBadRequest)
		return
	}

	sessionID, sessionKey, unresolved, err := h.reefIO.ImportSession(data, mode)
	if err != nil {
		http.Error(w, "import session: "+err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]any{
		"session_id":  sessionID,
		"session_key": sessionKey,
		"mode":        string(mode),
		"unresolved":  unresolved,
	})
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// engineStatus returns a session status from the injected seahorse engine.
func (h *Handler) engineStatus(ctx context.Context, key string) (*sessionStatusView, error) {
	if h.sessEngine == nil {
		return nil, nil
	}
	st, err := h.sessEngine.Store().GetSessionStatus(ctx, key)
	if err != nil || st == nil {
		return nil, err
	}
	return &sessionStatusView{Messages: st.Messages, TotalTokens: st.TotalTokens}, nil
}

type sessionStatusView struct {
	Messages    int
	TotalTokens int
}

// sessionMeta loads session metadata from the injected store. The bool is
// false when the session has no meta file (never created / deleted).
func (h *Handler) sessionMeta(ctx context.Context, key string) (memory.SessionMeta, bool) {
	if h.sessStore == nil {
		return memory.SessionMeta{Key: key}, false
	}
	if !h.sessStore.MetaExists(key) {
		return memory.SessionMeta{Key: key}, false
	}
	meta, err := h.sessStore.GetSessionMeta(ctx, key)
	if err != nil {
		return memory.SessionMeta{Key: key}, false
	}
	return meta, true
}

// buildSessionSummaries merges JSONL metadata and seahorse statuses into the
// list response shape. Session keys come from both stores (deduplicated).
func (h *Handler) buildSessionSummaries(ctx context.Context) []V2SessionSummary {
	keys := []string{}
	seen := map[string]bool{}
	if h.sessStore != nil {
		for _, k := range h.sessStore.ListSessions() {
			// C-1: exclude chatroom: pseudo-entries. SeahorseChatStore uses
			// "chatroom:<taskID>" as an internal conversation namespace for
			// chat messages; they are not real sessions and must not appear
			// in the session list (otherwise the same UI session shows twice).
			if strings.HasPrefix(k, "chatroom:") {
				continue
			}
			if !seen[k] {
				seen[k] = true
				keys = append(keys, k)
			}
		}
	}
	if h.sessEngine != nil {
		statuses, err := h.sessEngine.Store().GetAllSessionStatuses(ctx)
		if err == nil {
			for _, st := range statuses {
				// C-1: same chatroom: exclusion for seahorse-derived keys.
				if strings.HasPrefix(st.SessionKey, "chatroom:") {
					continue
				}
				if !seen[st.SessionKey] {
					seen[st.SessionKey] = true
					keys = append(keys, st.SessionKey)
				}
			}
		}
	}

	out := make([]V2SessionSummary, 0, len(keys))
	for _, key := range keys {
		sum := V2SessionSummary{Key: key}
		if meta, ok := h.sessionMeta(ctx, key); ok {
			sum.Title = meta.Title
			sum.Tags = meta.Tags
			sum.Scope = meta.Scope
			sum.UpdatedAt = meta.UpdatedAt
			sum.ID = sessionIDFromMeta(meta)
		} else {
			sum.ID = key
		}
		if st, err := h.engineStatus(ctx, key); err == nil && st != nil {
			sum.MessageCount = st.Messages
			sum.TokenCount = st.TotalTokens
			if sum.UpdatedAt.IsZero() {
				if h.sessEngine != nil {
					if full, e2 := h.sessEngine.Store().GetSessionStatus(ctx, key); e2 == nil && full != nil {
						sum.UpdatedAt = full.NewestAt
					}
				}
			}
		}
		out = append(out, sum)
	}
	return mergeSessionIdentities(out)
}

// sessionIdentityFor derives the "real session" identity from a summary's
// scope metadata. SeahorseChatStore creates a separate "agent:cron-*" key for
// every agent turn while the true conversation lives under a single sk_v1_*
// key (or a bare agent:cron-* when the session was never registered), all
// sharing the same scope (channel + values.chat). Returning that identity lets
// the list collapse those duplicate rows into one. When scope is missing or
// cannot be parsed we fall back to the key itself so the entry is left alone.
func sessionIdentityFor(sum V2SessionSummary) string {
	scope, err := session.SessionScopeFromJSON(sum.Scope)
	if err != nil || scope == nil {
		return sum.Key
	}
	chat, ok := scope.Values["chat"]
	if !ok || chat == "" {
		return sum.Key
	}
	return scope.Channel + "|" + chat
}

// sessionRepresentativeBetter reports whether cand is a better representative
// for its identity than cur. Priority: 1) a sk_v1_* key (the real primary
// conversation), 2) a larger message count, 3) a more recent updated_at.
func sessionRepresentativeBetter(cand, cur V2SessionSummary) bool {
	candPrimary := strings.HasPrefix(cand.Key, "sk_v1_")
	curPrimary := strings.HasPrefix(cur.Key, "sk_v1_")
	if candPrimary != curPrimary {
		return candPrimary
	}
	if cand.MessageCount != cur.MessageCount {
		return cand.MessageCount > cur.MessageCount
	}
	return cand.UpdatedAt.After(cur.UpdatedAt)
}

// mergeSessionIdentities collapses summaries that share the same real-session
// identity (scope channel + values.chat) into a single representative row,
// preserving first-seen identity order. The representative carries its own
// key/id/title/tags/scope/counts — counts are NOT accumulated from the other
// agent:cron-* execution sessions so the row reflects the true conversation.
func mergeSessionIdentities(out []V2SessionSummary) []V2SessionSummary {
	if len(out) <= 1 {
		return out
	}
	order := []string{}      // identity first-seen order
	best := map[string]int{} // identity -> index in out
	for i := range out {
		id := sessionIdentityFor(out[i])
		j, ok := best[id]
		if !ok {
			best[id] = i
			order = append(order, id)
			continue
		}
		if sessionRepresentativeBetter(out[i], out[j]) {
			best[id] = i
		}
	}
	merged := make([]V2SessionSummary, 0, len(order))
	for _, id := range order {
		merged = append(merged, out[best[id]])
	}
	return merged
}

// Channel extracts the channel from the session scope (used for filtering).
func (s V2SessionSummary) Channel() string {
	// Key prefixes identify channel when scope metadata is absent.
	if strings.HasPrefix(s.Key, "chatroom:") {
		return "chatroom"
	}
	return "ui"
}

// sessionIDFromMeta extracts the readable UI session id from scope values
// ("chat": "direct:<ui-session-id>"), falling back to the session key.
// Scope decoding reuses pkg/session.SessionScopeFromJSON (P2-3) so the JSON
// shape stays in sync with the canonical session.SessionScope encoding.
func sessionIDFromMeta(meta memory.SessionMeta) string {
	sc, err := session.SessionScopeFromJSON(meta.Scope)
	if err == nil && sc != nil {
		if chat := sc.Values["chat"]; strings.HasPrefix(chat, "direct:") {
			return strings.TrimPrefix(chat, "direct:")
		}
	}
	return meta.Key
}

// permissionModeFromScope extracts the session permission mode from a scope
// JSON blob. It defaults to policy.Default().Mode (auto) when absent or
// unparseable so API responses always carry a recognized mode (C2/U6).
func permissionModeFromScope(scope json.RawMessage) string {
	sc, err := session.SessionScopeFromJSON(scope)
	if err == nil && sc != nil {
		if mode := sc.Values["permission_mode"]; mode != "" {
			if (policy.Policy{Mode: policy.Mode(mode)}).Valid() {
				return mode
			}
		}
	}
	return string(policy.Default().Mode)
}

// containsString reports whether ss contains v.
func containsString(ss []string, v string) bool {
	for _, s := range ss {
		if s == v {
			return true
		}
	}
	return false
}

// generateUISessionID creates a readable UI session id of the form
// ui_<time-base36>-<rand-hex> (front-end display / chat routing target).
func generateUISessionID() string {
	b36 := strconv.FormatInt(time.Now().UnixMilli(), 36)
	buf := make([]byte, 4)
	_, _ = rand.Read(buf)
	return "ui_" + b36 + "-" + hex.EncodeToString(buf)
}
