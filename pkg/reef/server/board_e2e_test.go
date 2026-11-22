package server

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/zhazhaku/reef/pkg/reef"
)

// boardE2E spins up the real admin mux with the real Board wired in, so the
// test exercises the same routing and handlers that production uses.
func boardE2E(t *testing.T) (*httptest.Server, *Board) {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	board, err := NewBoard(BoardOptions{Dir: t.TempDir(), Logger: logger})
	if err != nil {
		t.Fatalf("NewBoard: %v", err)
	}
	t.Cleanup(func() { board.Close() })

	registry := NewRegistry(nil)
	queue := NewPriorityQueue(0, 0)
	sched := NewScheduler(registry, queue, SchedulerOptions{Logger: logger})
	admin := NewAdminServer(registry, sched, "", logger)
	admin.SetBoard(board)

	mux := http.NewServeMux()
	admin.RegisterRoutes(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, board
}

func doJSON(t *testing.T, method, url string, body any, out any) int {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			t.Fatalf("decode %s %s: %v", method, url, err)
		}
	}
	return resp.StatusCode
}

// TestBoardHTTPClaimContention walks the exact scenario the user cares about:
// two agents both want the same subtask, exactly one gets it, and the loser
// learns who won instead of silently duplicating work.
func TestBoardHTTPClaimContention(t *testing.T) {
	srv, board := boardE2E(t)

	// Seed a task into the ledger so state derivation has something to chew on.
	if _, err := board.Record("task_created", "sub-1", "", "server", map[string]any{
		"parent_task_id": "plan-7",
		"instruction":    "render stage B movement shot",
	}); err != nil {
		t.Fatalf("record create: %v", err)
	}

	var r1 map[string]any
	code := doJSON(t, http.MethodPost, srv.URL+"/api/v2/board/claims", map[string]any{
		"task_id":   "sub-1",
		"client_id": "phone-coder",
	}, &r1)
	if code != 200 || r1["ok"] != true {
		t.Fatalf("first claim: code=%d resp=%+v", code, r1)
	}

	var r2 map[string]any
	code = doJSON(t, http.MethodPost, srv.URL+"/api/v2/board/claims", map[string]any{
		"task_id":   "sub-1",
		"client_id": "oracle-coder",
	}, &r2)
	if code != 200 {
		t.Fatalf("second claim status = %d", code)
	}
	if r2["ok"] != false {
		t.Fatalf("second claim won but should have lost: %+v", r2)
	}
	if r2["holder"] != "phone-coder" {
		t.Fatalf("holder = %v, want phone-coder", r2["holder"])
	}

	// The derived state must show the winner as owner.
	var tasks map[string]any
	doJSON(t, http.MethodGet, srv.URL+"/api/v2/board/tasks?id=sub-1", nil, &tasks)
	task, _ := tasks["task"].(map[string]any)
	if task == nil {
		t.Fatalf("task missing: %+v", tasks)
	}
	if task["state"] != "running" || task["owner"] != "phone-coder" {
		t.Fatalf("derived state = %+v", task)
	}
}

// TestBoardHTTPEventsAndVerify proves the log is queryable and the chain
// validates through the API, which is how an operator would check it.
func TestBoardHTTPEventsAndVerify(t *testing.T) {
	srv, board := boardE2E(t)

	if _, err := board.Record("task_created", "t-9", "", "server", nil); err != nil {
		t.Fatalf("record: %v", err)
	}
	if ok, _, err := board.Claim("t-9", "c1", 0); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}

	var evs map[string]any
	doJSON(t, http.MethodGet, srv.URL+"/api/v2/board/events?task_id=t-9", nil, &evs)
	if n, _ := evs["count"].(float64); n < 2 {
		t.Fatalf("event count = %v, want >=2", evs["count"])
	}
	list, _ := evs["events"].([]any)
	if len(list) < 2 {
		t.Fatalf("events = %+v", evs["events"])
	}
	first, _ := list[0].(map[string]any)
	if first["type"] != "task_created" {
		t.Fatalf("first event type = %v", first["type"])
	}
	if _, ok := first["hash"]; !ok {
		t.Fatal("event has no hash field")
	}

	var ver map[string]any
	doJSON(t, http.MethodGet, srv.URL+"/api/v2/board/verify", nil, &ver)
	if ver["ok"] != true {
		t.Fatalf("verify failed: %+v", ver)
	}
	if n, _ := ver["checked"].(float64); n < 2 {
		t.Fatalf("checked = %v", ver["checked"])
	}
}

// TestBoardHTTPHumanDecision is the escape hatch: a gate that cannot decide
// must land in the needs-human queue and leave it only on an explicit decision.
func TestBoardHTTPHumanDecision(t *testing.T) {
	srv, board := boardE2E(t)

	if ok, _, err := board.Claim("gate-2", "c9", 0); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if err := board.NeedsHuman("gate-2", "two candidate artifacts both pass the gate", map[string]any{
		"candidates": []any{"a1b2", "c3d4"},
	}); err != nil {
		t.Fatalf("needs human: %v", err)
	}

	var pending map[string]any
	doJSON(t, http.MethodGet, srv.URL+"/api/v2/board/needs-human", nil, &pending)
	if n, _ := pending["count"].(float64); n != 1 {
		t.Fatalf("pending count = %v, want 1 (%+v)", pending["count"], pending)
	}

	var dec map[string]any
	code := doJSON(t, http.MethodPost, srv.URL+"/api/v2/board/decisions", map[string]any{
		"task_id":  "gate-2",
		"decision": "accept",
		"note":     "a1b2 is the newer artifact",
		"by":       "user",
	}, &dec)
	if code != 200 || dec["ok"] != true {
		t.Fatalf("decision: code=%d resp=%+v", code, dec)
	}

	doJSON(t, http.MethodGet, srv.URL+"/api/v2/board/needs-human", nil, &pending)
	if n, _ := pending["count"].(float64); n != 0 {
		t.Fatalf("still pending after decision: %+v", pending)
	}
}

// TestBoardHTTPLeaseReclaimE2E is the headline behaviour: a worker dies, its
// lease lapses, the API shows the task available again, and another worker can
// take it — with attempt incremented so the retry is visible in the log.
func TestBoardHTTPLeaseReclaimE2E(t *testing.T) {
	srv, board := boardE2E(t)

	if _, err := board.Record("task_created", "mov-3", "", "server", nil); err != nil {
		t.Fatalf("record: %v", err)
	}
	if ok, _, _ := board.Claim("mov-3", "phone", 0); !ok {
		t.Fatal("phone claim failed")
	}

	// Simulate the phone dying: no renewals, then time passes.
	expired := board.SweepExpired(time.Now().Add(20 * time.Minute).UnixMilli())
	if len(expired) != 1 {
		t.Fatalf("expired = %v", expired)
	}

	var st map[string]any
	doJSON(t, http.MethodGet, srv.URL+"/api/v2/board/tasks?id=mov-3", nil, &st)
	task, _ := st["task"].(map[string]any)
	if task["state"] != "pending" {
		t.Fatalf("state after reclaim = %v, want pending", task["state"])
	}
	if task["owner"] != nil && task["owner"] != "" {
		t.Fatalf("owner after reclaim = %v, want empty", task["owner"])
	}

	// Another worker picks it up.
	var r map[string]any
	doJSON(t, http.MethodPost, srv.URL+"/api/v2/board/claims", map[string]any{
		"task_id":   "mov-3",
		"client_id": "oracle",
	}, &r)
	if r["ok"] != true {
		t.Fatalf("oracle claim failed: %+v", r)
	}

	doJSON(t, http.MethodGet, srv.URL+"/api/v2/board/tasks?id=mov-3", nil, &st)
	task, _ = st["task"].(map[string]any)
	if task["owner"] != "oracle" {
		t.Fatalf("owner = %v", task["owner"])
	}
	if att, _ := task["attempt"].(float64); att < 2 {
		t.Fatalf("attempt = %v, want >=2 (retry must be recorded)", task["attempt"])
	}
}

// TestBoardDisabledWhenNil ensures the feature is strictly opt-in: a server
// built without BoardDir must expose no board routes at all.
func TestBoardDisabledWhenNil(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	registry := NewRegistry(nil)
	queue := NewPriorityQueue(0, 0)
	sched := NewScheduler(registry, queue, SchedulerOptions{Logger: logger})
	admin := NewAdminServer(registry, sched, "", logger)
	// Deliberately no SetBoard.
	mux := http.NewServeMux()
	admin.RegisterRoutes(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/api/v2/board/verify")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 when board is disabled", resp.StatusCode)
	}
	_ = reef.ProtocolVersion
}

// TestBoardVerifyContract pins the exact JSON shape the Vue board page
// consumes, on BOTH paths that serve /api/v2/board/verify:
//
//  1. the embedded admin endpoint   (local board mode, one server owns the ledger)
//  2. the standalone board service  (remote mode, several servers share a ledger
//     through REEF_BOARD_URL — this is what the Oracle deployment uses)
//
// The two paths used to build the response independently. The standalone one
// serialised ledger.VerifyResult, which had no tip_hash, while the admin one
// hand-assembled a map that did. The Vue page calls verify.tip_hash.slice(0, 8)
// on every render, so in remote mode it threw during render and the whole page
// went blank right after the first paint — a blank board that looked like a
// routing bug and was actually a missing JSON key.
//
// TypeScript could not catch it: an interface is only an assertion about a
// runtime value that nobody validates. Hence a test on raw wire keys.
func TestBoardVerifyContract(t *testing.T) {
	for _, tc := range []struct {
		name string
		url  string
	}{
		{"admin (local mode)", ""},
		{"board service (remote mode)", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			board, err := NewBoard(BoardOptions{Dir: t.TempDir(),
				Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			if err != nil {
				t.Fatalf("NewBoard: %v", err)
			}
			t.Cleanup(func() { board.Close() })

			var srv *httptest.Server
			if tc.name == "admin (local mode)" {
				registry := NewRegistry(nil)
				queue := NewPriorityQueue(0, 0)
				sched := NewScheduler(registry, queue, SchedulerOptions{
					Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
				admin := NewAdminServer(registry, sched, "",
					slog.New(slog.NewTextHandler(io.Discard, nil)))
				admin.SetBoard(board)
				mux := http.NewServeMux()
				admin.RegisterRoutes(mux)
				srv = httptest.NewServer(mux)
			} else {
				srv = httptest.NewServer(NewBoardMux(board, "",
					slog.New(slog.NewTextHandler(io.Discard, nil))))
			}
			t.Cleanup(srv.Close)

			// Empty ledger: tip_hash must exist as an empty string, because the
			// UI's .slice() has to have something to operate on.
			raw := getRawJSON(t, srv.URL+"/api/v2/board/verify")
			if v, ok := raw["tip_hash"]; !ok {
				t.Fatalf("empty ledger: missing tip_hash; keys=%v", keysOf(raw))
			} else if v != "" {
				t.Fatalf("empty ledger: tip_hash=%v, want empty string", v)
			}

			if ok, _, err := board.Claim("task-1", "client-a", 0); err != nil || !ok {
				t.Fatalf("claim: ok=%v err=%v", ok, err)
			}
			raw = getRawJSON(t, srv.URL+"/api/v2/board/verify")

			// Every key the Vue page touches.
			for _, k := range []string{
				"ok", "checked", "first_seq", "last_seq", "tip_hash",
			} {
				if _, ok := raw[k]; !ok {
					t.Errorf("missing %q; keys=%v", k, keysOf(raw))
				}
			}

			tip, _ := raw["tip_hash"].(string)
			if tip == "" {
				t.Fatalf("tip_hash empty after events")
			}
			_, wantTip := board.Ledger().Tip()
			if tip != wantTip {
				t.Errorf("tip_hash=%q, want ledger tip %q", tip, wantTip)
			}
		})
	}
}

// getRawJSON fetches a URL and returns the decoded object as map[string]any so
// tests can assert on wire-format keys rather than Go struct fields.
func getRawJSON(t *testing.T, url string) map[string]any {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: status %d body %s", url, resp.StatusCode, body)
	}
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("decode %s: %v (body %s)", url, err, body)
	}
	return m
}

func keysOf(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// ============================================================================
// 任务换执行者：HTTP 端到端
// ============================================================================

func seedTask(t *testing.T, b *Board, taskID string) {
	t.Helper()
	if _, err := b.Record("task_created", taskID, "", "server", map[string]any{
		"instruction": "reassign e2e",
	}); err != nil {
		t.Fatalf("seed task_created: %v", err)
	}
}

// 13. claim → pause → resume → pause → reassign(B) → tasks 接口 owner==B、state==running
func TestBoardPauseResumeReassignHTTP(t *testing.T) {
	srv, board := boardE2E(t)
	seedTask(t, board, "t-e2e")

	// claim A
	var claimResp struct {
		OK     bool   `json:"ok"`
		Holder string `json:"holder"`
	}
	if code := doJSON(t, http.MethodPost, srv.URL+"/api/v2/board/claims", map[string]any{
		"task_id": "t-e2e", "client_id": "A",
	}, &claimResp); code != http.StatusOK || !claimResp.OK {
		t.Fatalf("claim: code=%d ok=%v holder=%q", code, claimResp.OK, claimResp.Holder)
	}

	// pause
	var pauseResp struct {
		OK     bool   `json:"ok"`
		Paused bool   `json:"paused"`
		Error  string `json:"error"`
	}
	if code := doJSON(t, http.MethodPost, srv.URL+"/api/v2/board/pause", map[string]any{
		"task_id": "t-e2e", "by": "ran", "reason": "e2e",
	}, &pauseResp); code != http.StatusOK || !pauseResp.OK || !pauseResp.Paused {
		t.Fatalf("pause: code=%d resp=%+v", code, pauseResp)
	}

	// resume
	var resumeResp struct {
		OK     bool   `json:"ok"`
		Paused bool   `json:"paused"`
		Error  string `json:"error"`
	}
	if code := doJSON(t, http.MethodPost, srv.URL+"/api/v2/board/resume", map[string]any{
		"task_id": "t-e2e", "by": "ran",
	}, &resumeResp); code != http.StatusOK || !resumeResp.OK || resumeResp.Paused {
		t.Fatalf("resume: code=%d resp=%+v", code, resumeResp)
	}

	// 再 pause 一次，然后换给 B
	if code := doJSON(t, http.MethodPost, srv.URL+"/api/v2/board/pause", map[string]any{
		"task_id": "t-e2e", "by": "ran",
	}, &pauseResp); code != http.StatusOK || !pauseResp.OK {
		t.Fatalf("pause#2: code=%d resp=%+v", code, pauseResp)
	}

	var reResp struct {
		OK       bool   `json:"ok"`
		ToClient string `json:"to_client"`
		Attempt  int    `json:"attempt"`
		Error    string `json:"error"`
	}
	if code := doJSON(t, http.MethodPost, srv.URL+"/api/v2/board/reassign", map[string]any{
		"task_id": "t-e2e", "from_client": "A", "to_client": "B", "by": "ran", "reason": "A 卡住",
	}, &reResp); code != http.StatusOK || !reResp.OK {
		t.Fatalf("reassign: code=%d resp=%+v", code, reResp)
	}
	if reResp.ToClient != "B" || reResp.Attempt < 2 {
		t.Fatalf("reassign resp = %+v, want to_client=B attempt>=2", reResp)
	}

	// tasks 接口必须反映新 owner
	var taskResp struct {
		OK   bool             `json:"ok"`
		Task BoardTaskSummary `json:"task"`
	}
	if code := doJSON(t, http.MethodGet, srv.URL+"/api/v2/board/tasks?id=t-e2e", nil, &taskResp); code != http.StatusOK || !taskResp.OK {
		t.Fatalf("tasks: code=%d ok=%v", code, taskResp.OK)
	}
	if taskResp.Task.Owner != "B" {
		t.Fatalf("owner = %q, want B", taskResp.Task.Owner)
	}
	if taskResp.Task.State != "running" {
		t.Fatalf("state = %q, want running", taskResp.Task.State)
	}
	if taskResp.Task.Attempt != reResp.Attempt {
		t.Fatalf("summary attempt = %d, want %d", taskResp.Task.Attempt, reResp.Attempt)
	}

	// cancel 冒烟（第四个端点）：终止后 owner 清空、状态 cancelled
	var cancelResp struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if code := doJSON(t, http.MethodPost, srv.URL+"/api/v2/board/cancel", map[string]any{
		"task_id": "t-e2e", "by": "ran", "reason": "e2e cleanup",
	}, &cancelResp); code != http.StatusOK || !cancelResp.OK {
		t.Fatalf("cancel: code=%d resp=%+v", code, cancelResp)
	}
	var afterCancel struct {
		OK   bool             `json:"ok"`
		Task BoardTaskSummary `json:"task"`
	}
	if code := doJSON(t, http.MethodGet, srv.URL+"/api/v2/board/tasks?id=t-e2e", nil, &afterCancel); code != http.StatusOK || !afterCancel.OK {
		t.Fatalf("tasks after cancel: code=%d ok=%v", code, afterCancel.OK)
	}
	if afterCancel.Task.State != "cancelled" || afterCancel.Task.Owner != "" {
		t.Fatalf("after cancel: state=%q owner=%q, want cancelled/空", afterCancel.Task.State, afterCancel.Task.Owner)
	}
}

// 14. 未暂停直接 reassign → ok:false 且错误信息含 "not paused"
func TestBoardReassignNotPausedHTTP(t *testing.T) {
	srv, board := boardE2E(t)
	seedTask(t, board, "t-e2e2")

	var claimResp struct {
		OK bool `json:"ok"`
	}
	if code := doJSON(t, http.MethodPost, srv.URL+"/api/v2/board/claims", map[string]any{
		"task_id": "t-e2e2", "client_id": "A",
	}, &claimResp); code != http.StatusOK || !claimResp.OK {
		t.Fatalf("claim failed: code=%d ok=%v", code, claimResp.OK)
	}

	var reResp struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	code := doJSON(t, http.MethodPost, srv.URL+"/api/v2/board/reassign", map[string]any{
		"task_id": "t-e2e2", "from_client": "A", "to_client": "B", "by": "ran",
	}, &reResp)
	if code != http.StatusOK {
		t.Fatalf("reassign code = %d, want 200（业务拒绝不改 HTTP 语义）", code)
	}
	if reResp.OK {
		t.Fatal("reassign without pause returned ok:true — 运行中不应支持换人")
	}
	if !containsSub(reResp.Error, "not paused") {
		t.Fatalf("error = %q, want substring \"not paused\"", reResp.Error)
	}
	// owner 必须还是 A
	if c, ok := board.ClaimOf("t-e2e2"); !ok || c.ClientID != "A" {
		t.Fatalf("claim after rejected reassign = %+v (want A)", c)
	}
}

// 15. 独立白板服务（NewBoardMux）上的四条端点必须与 admin 侧逐字一致。
// 这一条防的是「本地能暂停、独立白板服务里 404/字段名不同」——多 server 部署
// 走的正是这个 mux。
func TestBoardWhiteboardMuxPauseReassign(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	board, err := NewBoard(BoardOptions{Dir: t.TempDir(), LeaseTTL: 15 * time.Minute, Logger: logger})
	if err != nil {
		t.Fatalf("NewBoard: %v", err)
	}
	t.Cleanup(func() { _ = board.Close() })
	srv := httptest.NewServer(NewBoardMux(board, "", logger))
	t.Cleanup(srv.Close)

	seedTask(t, board, "wb-1")

	var claimResp struct {
		OK bool `json:"ok"`
	}
	if code := doJSON(t, http.MethodPost, srv.URL+"/api/v2/board/claims", map[string]any{
		"task_id": "wb-1", "client_id": "A",
	}, &claimResp); code != http.StatusOK || !claimResp.OK {
		t.Fatalf("whiteboard claim: code=%d ok=%v", code, claimResp.OK)
	}

	var pauseResp struct {
		OK     bool   `json:"ok"`
		Paused bool   `json:"paused"`
		Error  string `json:"error"`
	}
	if code := doJSON(t, http.MethodPost, srv.URL+"/api/v2/board/pause", map[string]any{
		"task_id": "wb-1", "by": "ran",
	}, &pauseResp); code != http.StatusOK || !pauseResp.OK || !pauseResp.Paused {
		t.Fatalf("whiteboard pause: code=%d resp=%+v", code, pauseResp)
	}

	var reResp struct {
		OK       bool   `json:"ok"`
		ToClient string `json:"to_client"`
		Attempt  int    `json:"attempt"`
		Error    string `json:"error"`
	}
	if code := doJSON(t, http.MethodPost, srv.URL+"/api/v2/board/reassign", map[string]any{
		"task_id": "wb-1", "from_client": "A", "to_client": "B", "by": "ran",
	}, &reResp); code != http.StatusOK || !reResp.OK || reResp.ToClient != "B" {
		t.Fatalf("whiteboard reassign: code=%d resp=%+v", code, reResp)
	}
	if c, ok := board.ClaimOf("wb-1"); !ok || c.ClientID != "B" {
		t.Fatalf("whiteboard claim after reassign = %+v (want B)", c)
	}

	var resumeResp struct {
		OK     bool `json:"ok"`
		Paused bool `json:"paused"`
	}
	// 换人后已不是 paused，resume 应幂等拒绝（ok:false）且不 panic
	if code := doJSON(t, http.MethodPost, srv.URL+"/api/v2/board/resume", map[string]any{
		"task_id": "wb-1", "by": "ran",
	}, &resumeResp); code != http.StatusOK || resumeResp.OK {
		t.Fatalf("whiteboard resume on non-paused: code=%d resp=%+v", code, resumeResp)
	}
}
