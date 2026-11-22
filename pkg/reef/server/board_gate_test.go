package server

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zhazhaku/reef/pkg/reef"
	"github.com/zhazhaku/reef/pkg/reef/ledger"
)

// newGateBoard 建一个真实账本目录的 Board（t.TempDir，随测试回收）。
func newGateBoard(t *testing.T) *Board {
	t.Helper()
	b, err := NewBoard(BoardOptions{Dir: t.TempDir(), LeaseTTL: time.Minute})
	if err != nil {
		t.Fatalf("NewBoard: %v", err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return b
}

// createTask 写一条 task_created，payload 形状与生产一致。
// gateNil=true 时连 "gate_required" 键都不写（验证「缺键 = 未声明门控」）。
func createTask(t *testing.T, b *Board, id string, gateRequired bool, script string, gateNil bool) {
	t.Helper()
	payload := map[string]any{"instruction_len": 10}
	if !gateNil {
		payload["gate_required"] = gateRequired
	}
	if gateRequired {
		payload["gate_script"] = script
	}
	if _, err := b.Record(ledger.EvTaskCreated, id, "", "server", payload); err != nil {
		t.Fatalf("record task_created: %v", err)
	}
}

func countEventsOfType(t *testing.T, b *Board, taskID, evType string) int {
	t.Helper()
	events, err := b.TaskEvents(taskID)
	if err != nil {
		t.Fatalf("TaskEvents(%s): %v", taskID, err)
	}
	n := 0
	for _, ev := range events {
		if ev.Type == evType {
			n++
		}
	}
	return n
}

func containsSub(s, sub string) bool { return strings.Contains(s, sub) }

// G1：查不存在任务
func TestG1_GateAdmittedUnknownTask(t *testing.T) {
	b := newGateBoard(t)
	ok, reason := b.GateAdmitted("no-such-task")
	if ok {
		t.Fatalf("G1: unknown task must not be admitted")
	}
	if !containsSub(reason, "not found") {
		t.Fatalf("G1: reason = %q, want substring \"not found\"", reason)
	}
}

// G2：GateRequired=false → 放行 + 恰好一条 task_no_gate
func TestG2_NoGateAdmitsAndLeavesTrace(t *testing.T) {
	b := newGateBoard(t)
	createTask(t, b, "t-nogate", false, "", false)

	ok, reason := b.GateAdmitted("t-nogate")
	if !ok || reason != "" {
		t.Fatalf("G2: admitted=%v reason=%q, want true/empty", ok, reason)
	}
	if n := countEventsOfType(t, b, "t-nogate", ledger.EvTaskNoGate); n != 1 {
		t.Fatalf("G2: task_no_gate count = %d, want exactly 1", n)
	}
}

// G3：再查一次 → 仍然只有一条（幂等）
func TestG3_NoGateTraceIsIdempotent(t *testing.T) {
	b := newGateBoard(t)
	createTask(t, b, "t-nogate2", false, "", false)

	for i := 0; i < 3; i++ {
		ok, _ := b.GateAdmitted("t-nogate2")
		if !ok {
			t.Fatalf("G3: call %d not admitted", i)
		}
	}
	if n := countEventsOfType(t, b, "t-nogate2", ledger.EvTaskNoGate); n != 1 {
		t.Fatalf("G3: task_no_gate count = %d after 3 calls, want 1", n)
	}
}

// G4：GateRequired=true 未审批 → 拒绝
func TestG4_GatedTaskNotAdmittedWithoutApproval(t *testing.T) {
	b := newGateBoard(t)
	createTask(t, b, "t-gate", true, "/tmp/check.sh", false)

	ok, reason := b.GateAdmitted("t-gate")
	if ok {
		t.Fatalf("G4: gated task admitted without approval")
	}
	if !containsSub(reason, "not approved") {
		t.Fatalf("G4: reason = %q, want substring \"not approved\"", reason)
	}
}

// G5：审批之后 → 放行
func TestG5_ApprovedGatedTaskAdmitted(t *testing.T) {
	b := newGateBoard(t)
	createTask(t, b, "t-gate2", true, "/tmp/check.sh", false)
	if err := b.GateApprove("t-gate2", "ran", "/tmp/check.sh", "deadbeef", "同意按此判据"); err != nil {
		t.Fatalf("G5: GateApprove: %v", err)
	}
	ok, reason := b.GateAdmitted("t-gate2")
	if !ok || reason != "" {
		t.Fatalf("G5: admitted=%v reason=%q, want true/empty", ok, reason)
	}
}

// G6：GateApprove 空 by → error 且账本无新事件
func TestG6_ApproveRejectsEmptyFields(t *testing.T) {
	b := newGateBoard(t)
	createTask(t, b, "t-gate3", true, "/tmp/check.sh", false)

	if err := b.GateApprove("t-gate3", "", "/tmp/check.sh", "x", "note"); err == nil {
		t.Fatalf("G6: empty by must be rejected")
	}
	if n := countEventsOfType(t, b, "t-gate3", ledger.EvTaskGateApproval); n != 0 {
		t.Fatalf("G6: approval events = %d, want 0", n)
	}
}

// G7：GateResult(ok=true) → 不重排、streak=0
func TestG7_GateResultPass(t *testing.T) {
	b := newGateBoard(t)
	createTask(t, b, "t-res-ok", true, "/tmp/check.sh", false)

	requeue, streak, err := b.GateResult("t-res-ok", "c1", true, "", "")
	if err != nil {
		t.Fatalf("G7: err = %v", err)
	}
	if requeue {
		t.Fatalf("G7: ok=true must not requeue")
	}
	if streak != 0 {
		t.Fatalf("G7: streak = %d, want 0", streak)
	}
}

// G8：首次失败 → requeue + streak=1
func TestG8_GateResultFirstFailure(t *testing.T) {
	b := newGateBoard(t)
	createTask(t, b, "t-res-f1", true, "/tmp/check.sh", false)

	requeue, streak, err := b.GateResult("t-res-f1", "c1", false, "J1,J5", "tail")
	if err != nil {
		t.Fatalf("G8: err = %v", err)
	}
	if !requeue || streak != 1 {
		t.Fatalf("G8: requeue=%v streak=%d, want true/1", requeue, streak)
	}
}

// G9：第二次相同 failed_ids → streak=2，且尚未升级人工
func TestG9_SecondIdenticalFailure(t *testing.T) {
	b := newGateBoard(t)
	createTask(t, b, "t-res-f2", true, "/tmp/check.sh", false)

	if _, s, _ := b.GateResult("t-res-f2", "c1", false, "J1,J5", ""); s != 1 {
		t.Fatalf("G9: first streak = %d, want 1", s)
	}
	_, streak, err := b.GateResult("t-res-f2", "c2", false, "J1,J5", "")
	if err != nil {
		t.Fatalf("G9: err = %v", err)
	}
	if streak != 2 {
		t.Fatalf("G9: second streak = %d, want 2", streak)
	}
	for _, sum := range b.PendingHumanDecisions() {
		if sum.TaskID == "t-res-f2" {
			t.Fatalf("G9: task escalated too early (streak=2)")
		}
	}
}

// G10：第三次相同 failed_ids → streak=3 且进入 needs_human 队列
func TestG10_ThirdIdenticalFailureEscalates(t *testing.T) {
	b := newGateBoard(t)
	createTask(t, b, "t-res-f3", true, "/tmp/check.sh", false)

	for i := 0; i < 3; i++ {
		if _, _, err := b.GateResult("t-res-f3", "c1", false, "J1,J5", ""); err != nil {
			t.Fatalf("G10: call %d err = %v", i, err)
		}
	}
	found := false
	for _, sum := range b.PendingHumanDecisions() {
		if sum.TaskID == "t-res-f3" {
			found = true
			if !containsSub(sum.HumanReason, "J1,J5") {
				t.Fatalf("G10: human reason %q does not mention failed_ids", sum.HumanReason)
			}
		}
	}
	if !found {
		t.Fatalf("G10: task not in PendingHumanDecisions after 3 identical failures")
	}
}

// G11：中间插入不同 failed_ids → streak 重置为 1（不是累加到 4）
func TestG11_DifferentFailedIDsResetsStreak(t *testing.T) {
	b := newGateBoard(t)
	createTask(t, b, "t-res-mix", true, "/tmp/check.sh", false)

	for i := 0; i < 3; i++ {
		_, _, _ = b.GateResult("t-res-mix", "c1", false, "J1,J5", "")
	}
	_, streak, err := b.GateResult("t-res-mix", "c1", false, "K3", "")
	if err != nil {
		t.Fatalf("G11: err = %v", err)
	}
	if streak != 1 {
		t.Fatalf("G11: streak after different failed_ids = %d, want 1", streak)
	}
}

// G12：关掉 Board 重开（重放账本）→ G4/G5 结论不变
func TestG12_StateSurvivesReplay(t *testing.T) {
	dir := t.TempDir()
	b1, err := NewBoard(BoardOptions{Dir: dir, LeaseTTL: time.Minute})
	if err != nil {
		t.Fatalf("G12: first open: %v", err)
	}
	createTask(t, b1, "t-replay", true, "/tmp/check.sh", false)
	if ok, _ := b1.GateAdmitted("t-replay"); ok {
		t.Fatalf("G12: admitted before approval")
	}
	if err := b1.Close(); err != nil {
		t.Fatalf("G12: close: %v", err)
	}

	b2, err := NewBoard(BoardOptions{Dir: dir, LeaseTTL: time.Minute})
	if err != nil {
		t.Fatalf("G12: reopen: %v", err)
	}
	defer func() { _ = b2.Close() }()

	if ok, reason := b2.GateAdmitted("t-replay"); ok {
		t.Fatalf("G12: after replay admitted=%v reason=%q, want false", ok, reason)
	}
	if err := b2.GateApprove("t-replay", "ran", "/tmp/check.sh", "deadbeef", "replay-approve"); err != nil {
		t.Fatalf("G12: approve on reopened board: %v", err)
	}
	if ok, reason := b2.GateAdmitted("t-replay"); !ok {
		t.Fatalf("G12: after replay+approve admitted=%v reason=%q, want true", ok, reason)
	}

	// 再开一次：审批结论也必须从账本恢复，而不是靠上一次进程的内存。
	if err := b2.Close(); err != nil {
		t.Fatalf("G12: close2: %v", err)
	}
	b3, err := NewBoard(BoardOptions{Dir: dir, LeaseTTL: time.Minute})
	if err != nil {
		t.Fatalf("G12: reopen2: %v", err)
	}
	defer func() { _ = b3.Close() }()
	if ok, reason := b3.GateAdmitted("t-replay"); !ok {
		t.Fatalf("G12: after second replay admitted=%v reason=%q, want true", ok, reason)
	}
}

// ============================================================================
// 补丁 B：审批后自动触发派发
// ============================================================================

// newAdminHarness 造一个「真实 Board + 可选 Scheduler + 真实 admin mux」。
// withScheduler=false 用来验 B2（AdminServer 没有 scheduler 也不能 panic）。
func newAdminHarness(t *testing.T, withScheduler bool) (*Board, *Scheduler, *httptest.Server) {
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

	var sched *Scheduler
	if withScheduler {
		sched = NewScheduler(reg, NewPriorityQueue(64, time.Hour), SchedulerOptions{Logger: logger})
		sched.SetGateBoard(board)
	}
	admin := NewAdminServer(reg, sched, "", logger)
	admin.SetBoard(board)
	mux := http.NewServeMux()
	admin.RegisterRoutes(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(func() {
		srv.Close()
		_ = board.Close()
	})
	return board, sched, srv
}

func postApprove(t *testing.T, srv *httptest.Server, taskID string) map[string]any {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"task_id": taskID,
		"by":      "ran",
		"script":  "/tmp/check.sh",
		"note":    "同意按此判据",
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	resp, err := http.Post(srv.URL+"/api/v2/board/gate/approve", "application/json", strings.NewReader(string(raw)))
	if err != nil {
		t.Fatalf("POST approve: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("approve status = %d", resp.StatusCode)
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode approve: %v", err)
	}
	return out
}

// waitAssigned 轮询等异步派发落地（handler 里是 go TryDispatch，不能同步断言）。
func waitAssigned(t *testing.T, sched *Scheduler, taskID string, limit time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		if task := sched.GetTask(taskID); task != nil && task.AssignedClient != "" {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return false
}

// B1：approve 成功后任务被派发（不必等外部调度事件）
func TestB1_ApproveTriggersDispatch(t *testing.T) {
	board, sched, srv := newAdminHarness(t, true)
	_ = board

	task := reef.NewTask("b1-task", "do the thing", "worker", nil)
	task.GateRequired = true
	task.GateScript = "/tmp/check.sh"
	if err := sched.Submit(task); err != nil {
		t.Fatalf("submit: %v", err)
	}
	// 未审批 → 应停在队列
	if got := sched.GetTask("b1-task"); got == nil || got.AssignedClient != "" {
		t.Fatalf("B1: dispatched before approval (task=%+v)", got)
	}

	out := postApprove(t, srv, "b1-task")
	if okv, _ := out["ok"].(bool); !okv {
		t.Fatalf("B1: approve returned ok=false: %v", out)
	}

	if !waitAssigned(t, sched, "b1-task", 2*time.Second) {
		t.Fatalf("B1: task not dispatched within 2s after approve (approve 没有触发派发)")
	}
}

// B2：AdminServer 没有 scheduler 时 approve 也不能 panic
func TestB2_ApproveWithoutSchedulerDoesNotPanic(t *testing.T) {
	board, _, srv := newAdminHarness(t, false)
	createTask(t, board, "b2-task", true, "/tmp/check.sh", false)

	out := postApprove(t, srv, "b2-task")
	if okv, _ := out["ok"].(bool); !okv {
		t.Fatalf("B2: approve returned ok=false: %v", out)
	}
	// 审批事件必须已经写进去（触发派发是可选动作，写账本是必须的）
	if n := countEventsOfType(t, board, "b2-task", ledger.EvTaskGateApproval); n != 1 {
		t.Fatalf("B2: approval events = %d, want 1", n)
	}
}

// B3：approve 不存在的 taskID → ok:false，且不写账本、不触发派发
func TestB3_ApproveUnknownTaskRejected(t *testing.T) {
	board, sched, srv := newAdminHarness(t, true)

	out := postApprove(t, srv, "no-such-task")
	if okv, _ := out["ok"].(bool); okv {
		t.Fatalf("B3: unknown task approve returned ok=true: %v", out)
	}
	if errStr, _ := out["error"].(string); !containsSub(errStr, "not found") {
		t.Fatalf("B3: error = %q, want substring \"not found\"", errStr)
	}
	// 账本里不能留下指向空气的审批记录
	if n := countEventsOfType(t, board, "no-such-task", ledger.EvTaskGateApproval); n != 0 {
		t.Fatalf("B3: approval events for unknown task = %d, want 0", n)
	}
	// 也不该凭空出现任务
	if n := len(sched.TasksSnapshot()); n != 0 {
		t.Fatalf("B3: scheduler created %d tasks out of nowhere", n)
	}
}

// ============================================================================
// 补丁 C：远端白板也要拦
// ============================================================================

// newWhiteboard 起一个真实的白板服务（NewBoardMux + httptest），返回其 Board 与远端客户端。
func newWhiteboard(t *testing.T) (*Board, *RemoteBoard) {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	board, err := NewBoard(BoardOptions{Dir: t.TempDir(), LeaseTTL: time.Minute, Logger: logger})
	if err != nil {
		t.Fatalf("NewBoard: %v", err)
	}
	srv := httptest.NewServer(NewBoardMux(board, "", logger))
	rb := NewRemoteBoard(RemoteBoardOptions{BaseURL: srv.URL, Timeout: 2 * time.Second, Logger: logger})
	t.Cleanup(func() {
		srv.Close()
		_ = board.Close()
	})
	return board, rb
}

// C1：远端查询未审批的门控任务 → false + "not approved"
func TestC1_RemoteGateAdmittedNotApproved(t *testing.T) {
	board, rb := newWhiteboard(t)
	createTask(t, board, "c1-task", true, "/tmp/check.sh", false)

	ok, reason := rb.GateAdmitted("c1-task")
	if ok {
		t.Fatalf("C1: remote admitted a gated task without approval")
	}
	if !containsSub(reason, "not approved") {
		t.Fatalf("C1: reason = %q, want substring \"not approved\"", reason)
	}
}

// C2：远端查询已审批的任务 → true
func TestC2_RemoteGateAdmittedAfterApproval(t *testing.T) {
	board, rb := newWhiteboard(t)
	createTask(t, board, "c2-task", true, "/tmp/check.sh", false)
	if err := board.GateApprove("c2-task", "ran", "/tmp/check.sh", "deadbeef", "ok"); err != nil {
		t.Fatalf("C2: GateApprove: %v", err)
	}
	ok, reason := rb.GateAdmitted("c2-task")
	if !ok {
		t.Fatalf("C2: admitted=false after approval (reason=%q)", reason)
	}
}

// C3：白板不可达 → fail-closed（false + "unreachable"）
func TestC3_RemoteBoardUnreachableFailsClosed(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	rb := NewRemoteBoard(RemoteBoardOptions{
		BaseURL: "http://127.0.0.1:1",
		Timeout: 500 * time.Millisecond,
		Logger:  logger,
	})
	ok, reason := rb.GateAdmitted("any-task")
	if ok {
		t.Fatalf("C3: unreachable board returned admitted=true — fail-open 是错的")
	}
	if !containsSub(reason, "unreachable") {
		t.Fatalf("C3: reason = %q, want substring \"unreachable\"", reason)
	}
}

// C4：同一 taskID 调两次 RecordTaskCreated → 账本里 task_created 只有 1 条
func TestC4_RemoteRecordTaskCreatedIsIdempotent(t *testing.T) {
	board, rb := newWhiteboard(t)
	task := reef.NewTask("c4-task", "do the thing", "worker", nil)
	task.GateRequired = true
	task.GateScript = "/tmp/check.sh"

	if err := rb.RecordTaskCreated(task); err != nil {
		t.Fatalf("C4: first RecordTaskCreated: %v", err)
	}
	if err := rb.RecordTaskCreated(task); err != nil {
		t.Fatalf("C4: second RecordTaskCreated: %v", err)
	}
	if n := countEventsOfType(t, board, "c4-task", ledger.EvTaskCreated); n != 1 {
		t.Fatalf("C4: task_created count = %d, want 1（白板侧必须幂等）", n)
	}
	// 落盘内容也要对：gate_required 必须传过去，否则 GateAdmitted 会当成未声明门控
	ok, _ := board.GateAdmitted("c4-task")
	if ok {
		t.Fatalf("C4: task 被当成未声明门控放行了，gate_required 没传到白板")
	}
}
