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

// e2eEnv 是「真实 admin mux + 真实 Board + 真实 Scheduler」的最小可运行装配。
// 不 mock HTTP 层：E1/E3 要验的正是「派发前有没有拦住」，mock 掉就失去意义。
type e2eEnv struct {
	board *Board
	sched *Scheduler
	srv   *httptest.Server
	token string
}

func newE2E(t *testing.T) *e2eEnv {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	board, err := NewBoard(BoardOptions{Dir: t.TempDir(), LeaseTTL: time.Minute, Logger: logger})
	if err != nil {
		t.Fatalf("NewBoard: %v", err)
	}

	reg := NewRegistry(nil)
	reg.Register(&reef.ClientInfo{
		ID:            "c1",
		Role:          "worker",
		Capacity:      4,
		State:         reef.ClientConnected,
		LastHeartbeat: time.Now(),
	})

	sched := NewScheduler(reg, NewPriorityQueue(64, time.Hour), SchedulerOptions{Logger: logger})
	sched.SetGateBoard(board)

	admin := NewAdminServer(reg, sched, "tok", logger)
	admin.SetBoard(board)
	mux := http.NewServeMux()
	admin.RegisterRoutes(mux)

	srv := httptest.NewServer(mux)
	t.Cleanup(func() {
		srv.Close()
		_ = board.Close()
	})
	return &e2eEnv{board: board, sched: sched, srv: srv, token: "tok"}
}

func (e *e2eEnv) submit(t *testing.T, id string, gateRequired bool) {
	t.Helper()
	task := reef.NewTask(id, "do the thing", "worker", nil)
	task.GateRequired = gateRequired
	if gateRequired {
		task.GateScript = "/tmp/check.sh"
	}
	if err := e.sched.Submit(task); err != nil {
		t.Fatalf("submit %s: %v", id, err)
	}
}

func (e *e2eEnv) do(t *testing.T, method, path string, body any) *http.Response {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, e.srv.URL+path, rdr)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+e.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	return resp
}

// taskFromAPI 通过 GET /admin/tasks 查一个任务，返回 (summary, found)。
func (e *e2eEnv) taskFromAPI(t *testing.T, id string) (TaskSummary, bool) {
	t.Helper()
	resp := e.do(t, http.MethodGet, "/admin/tasks", nil)
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin/tasks status = %d", resp.StatusCode)
	}
	var out TasksResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode /admin/tasks: %v", err)
	}
	for _, list := range [][]TaskSummary{out.QueuedTasks, out.InflightTasks, out.CompletedTasks} {
		for _, s := range list {
			if s.TaskID == id {
				return s, true
			}
		}
	}
	return TaskSummary{}, false
}

// E1：GateRequired=true 且没有人类审批 → 不派发，任务停在 Queued、无 assigned client。
func TestE1_GatedTaskNotDispatchedWithoutApproval(t *testing.T) {
	e := newE2E(t)
	e.submit(t, "e1-gated", true)

	sum, ok := e.taskFromAPI(t, "e1-gated")
	if !ok {
		t.Fatalf("E1: task not visible via /admin/tasks")
	}
	if sum.Status != reef.TaskQueued {
		t.Fatalf("E1: status = %s, want %s (派发被拒时应留在队列)", sum.Status, reef.TaskQueued)
	}
	if sum.AssignedClient != "" {
		t.Fatalf("E1: assigned_client = %q, want empty", sum.AssignedClient)
	}
}

// E2：审批之后同一条任务能被派发（assigned_client 非空）。
func TestE2_ApprovedTaskGetsDispatched(t *testing.T) {
	e := newE2E(t)
	e.submit(t, "e2-gated", true)

	if sum, _ := e.taskFromAPI(t, "e2-gated"); sum.AssignedClient != "" {
		t.Fatalf("E2: dispatched before approval (assigned=%q)", sum.AssignedClient)
	}

	resp := e.do(t, http.MethodPost, "/api/v2/board/gate/approve", map[string]any{
		"task_id": "e2-gated",
		"by":      "ran",
		"script":  "/tmp/check.sh",
		"note":    "同意按此判据",
	})
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("E2: approve status = %d", resp.StatusCode)
	}
	var ar map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&ar); err != nil {
		t.Fatalf("E2: decode approve: %v", err)
	}
	if okv, _ := ar["ok"].(bool); !okv {
		t.Fatalf("E2: approve returned ok=false: %v", ar)
	}

	// GET /api/v2/board/gate/status 必须能反映审批结果（人审计的入口）。
	sresp := e.do(t, http.MethodGet, "/api/v2/board/gate/status?task_id=e2-gated", nil)
	defer func() { _ = sresp.Body.Close() }()
	if sresp.StatusCode != http.StatusOK {
		t.Fatalf("E2: gate/status http = %d", sresp.StatusCode)
	}
	var st map[string]any
	if err := json.NewDecoder(sresp.Body).Decode(&st); err != nil {
		t.Fatalf("E2: decode gate/status: %v", err)
	}
	if reqv, _ := st["gate_required"].(bool); !reqv {
		t.Fatalf("E2: gate/status gate_required = %v, want true", st["gate_required"])
	}
	if appv, _ := st["approved"].(bool); !appv {
		t.Fatalf("E2: gate/status approved = %v, want true", st["approved"])
	}
	if by, _ := st["approved_by"].(string); by != "ran" {
		t.Fatalf("E2: gate/status approved_by = %q, want \"ran\"", by)
	}

	// 审批只写事件，不主动触发调度；生产里下一次 TryDispatch/心跳会捡起它。
	e.sched.TryDispatch()

	sum, ok := e.taskFromAPI(t, "e2-gated")
	if !ok {
		t.Fatalf("E2: task disappeared from /admin/tasks")
	}
	if sum.AssignedClient == "" {
		t.Fatalf("E2: still not dispatched after approval (status=%s)", sum.Status)
	}
}

// E3：GateRequired=false → 立即派发（不拦截）。这是与 E1 对照的行为分界。
func TestE3_UngatedTaskDispatchedImmediately(t *testing.T) {
	e := newE2E(t)
	e.submit(t, "e3-plain", false)

	sum, ok := e.taskFromAPI(t, "e3-plain")
	if !ok {
		t.Fatalf("E3: task not visible via /admin/tasks")
	}
	if sum.AssignedClient == "" {
		t.Fatalf("E3: un-gated task was not dispatched (status=%s)", sum.Status)
	}
	// 未声明门控的任务必须留痕，否则「哪些活儿没门」事后无法审计。
	if n := countEventsOfType(t, e.board, "e3-plain", "task_no_gate"); n != 1 {
		t.Fatalf("E3: task_no_gate count = %d, want 1", n)
	}
}

// ============================================================================
// 补丁 C 的端到端：远端白板模式（server 无本地账本）
// ============================================================================

// remoteE2E 装配「独立白板服务 + 远端 server」的真实两进程拓扑（用两个 httptest 模拟）。
// 关键点：scheduler 的 gateBoard 是 *RemoteBoard，所有准入判断都要跨一次 HTTP。
type remoteE2E struct {
	whiteboard *Board           // 白板侧的账本（唯一真相源）
	sched      *Scheduler       // server 侧调度器
	adminSrv   *httptest.Server // server 侧 admin mux
	token      string
}

func newRemoteE2E(t *testing.T) *remoteE2E {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	wb, err := NewBoard(BoardOptions{Dir: t.TempDir(), LeaseTTL: time.Minute, Logger: logger})
	if err != nil {
		t.Fatalf("whiteboard NewBoard: %v", err)
	}
	wbSrv := httptest.NewServer(NewBoardMux(wb, "", logger))
	remote := NewRemoteBoard(RemoteBoardOptions{
		BaseURL: wbSrv.URL,
		Timeout: 2 * time.Second,
		Logger:  logger,
	})

	reg := NewRegistry(nil)
	reg.Register(&reef.ClientInfo{
		ID:            "c1",
		Role:          "worker",
		Capacity:      4,
		State:         reef.ClientConnected,
		LastHeartbeat: time.Now(),
	})
	sched := NewScheduler(reg, NewPriorityQueue(64, time.Hour), SchedulerOptions{Logger: logger})
	sched.SetGateBoard(remote) // ← 补丁 C 的核心：gateBoard 是远端实现

	admin := NewAdminServer(reg, sched, "tok", logger)
	admin.SetBoardProxy(remote)
	mux := http.NewServeMux()
	admin.RegisterRoutes(mux)
	adminSrv := httptest.NewServer(mux)

	t.Cleanup(func() {
		adminSrv.Close()
		wbSrv.Close()
		_ = wb.Close()
	})
	return &remoteE2E{whiteboard: wb, sched: sched, adminSrv: adminSrv, token: "tok"}
}

// taskFromAPIOn 是 e2eEnv.taskFromAPI 的「不依赖具体 env」版本，供远端拓扑复用。
func taskFromAPIOn(t *testing.T, srv *httptest.Server, token, id string) (TaskSummary, bool) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, srv.URL+"/admin/tasks", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /admin/tasks: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin/tasks status = %d", resp.StatusCode)
	}
	var out TasksResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode /admin/tasks: %v", err)
	}
	for _, list := range [][]TaskSummary{out.QueuedTasks, out.InflightTasks, out.CompletedTasks} {
		for _, s := range list {
			if s.TaskID == id {
				return s, true
			}
		}
	}
	return TaskSummary{}, false
}

// E4：远端模式 + GateRequired 无审批 → 派发被拒（status=Queued / assigned 空）
func TestE4_RemoteModeGatedTaskNotDispatched(t *testing.T) {
	e := newRemoteE2E(t)

	task := reef.NewTask("e4-gated", "do the thing", "worker", nil)
	task.GateRequired = true
	task.GateScript = "/tmp/check.sh"
	if err := e.sched.Submit(task); err != nil {
		t.Fatalf("E4: submit: %v", err)
	}

	// 任务创建事实必须已经过 HTTP 落到白板账本（否则 GateAdmitted 会判 not found）
	if n := countEventsOfType(t, e.whiteboard, "e4-gated", "task_created"); n != 1 {
		t.Fatalf("E4: whiteboard task_created count = %d, want 1", n)
	}

	sum, ok := taskFromAPIOn(t, e.adminSrv, e.token, "e4-gated")
	if !ok {
		t.Fatalf("E4: task not visible via /admin/tasks")
	}
	if sum.Status != reef.TaskQueued {
		t.Fatalf("E4: status = %s, want %s（远端未审批应留在队列）", sum.Status, reef.TaskQueued)
	}
	if sum.AssignedClient != "" {
		t.Fatalf("E4: assigned_client = %q, want empty", sum.AssignedClient)
	}
}

// E5：远端模式 + 审批后 → 被派发
func TestE5_RemoteModeApprovedTaskGetsDispatched(t *testing.T) {
	e := newRemoteE2E(t)

	task := reef.NewTask("e5-gated", "do the thing", "worker", nil)
	task.GateRequired = true
	task.GateScript = "/tmp/check.sh"
	if err := e.sched.Submit(task); err != nil {
		t.Fatalf("E5: submit: %v", err)
	}
	if sum, _ := taskFromAPIOn(t, e.adminSrv, e.token, "e5-gated"); sum.AssignedClient != "" {
		t.Fatalf("E5: dispatched before approval (assigned=%q)", sum.AssignedClient)
	}

	// 审批写在白板侧（唯一真相源）。远端 server 通过 HTTP 读到它。
	if err := e.whiteboard.GateApprove("e5-gated", "ran", "/tmp/check.sh", "deadbeef", "ok"); err != nil {
		t.Fatalf("E5: GateApprove: %v", err)
	}
	e.sched.TryDispatch()

	sum, ok := taskFromAPIOn(t, e.adminSrv, e.token, "e5-gated")
	if !ok {
		t.Fatalf("E5: task disappeared from /admin/tasks")
	}
	if sum.AssignedClient == "" {
		t.Fatalf("E5: still not dispatched after remote approval (status=%s)", sum.Status)
	}
}
