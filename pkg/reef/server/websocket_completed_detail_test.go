package server

import (
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/zhazhaku/reef/pkg/reef"
)

func newProbeScheduler() *Scheduler {
	return NewScheduler(NewRegistry(nil), NewPriorityQueue(16, time.Hour),
		SchedulerOptions{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
}

// TestCompletedDetailCarriesRequiredRole 是 2026-12-04 的回归测试。
//
// 背景：task_created 会偶发丢失（实测 3 条丢 1 条，server 日志无 Warn、
// ledger-spool 也是 0 个文件，纯静默）。丢了之后 budget_suggest.py 找不到
// 该任务的归属，只能计入「有消耗但无法归类」—— 建议表永远缺约 1/3 的样本。
//
// 修法不是继续追 event 链路，而是给下游加冗余：在 task_completed 里也抄一份
// required_role。数据源是 Scheduler 的内存 task，不读账本 —— 因为丢的正是
// 账本里那条 created，从账本读等于没有冗余。
func TestCompletedDetailCarriesRequiredRole(t *testing.T) {
	sched := newProbeScheduler()
	sched.RegisterTask(&reef.Task{ID: "t1", RequiredRole: "researcher"})

	s := &WebSocketServer{scheduler: sched}
	payload := &reef.TaskCompletedPayload{TaskID: "t1", ExecutionTimeMs: 1234, TokensUsed: 10734}

	got := s.completedDetail("t1", payload, 42)

	if got["required_role"] != "researcher" {
		t.Fatalf("required_role = %v, want researcher —— completed 没带上 role，下游兜不住丢失的 task_created", got["required_role"])
	}
	if got["tokens_used"] != int64(10734) {
		t.Fatalf("tokens_used = %v, want 10734", got["tokens_used"])
	}
	if got["execution_time_ms"] != int64(1234) {
		t.Fatalf("execution_time_ms = %v, want 1234", got["execution_time_ms"])
	}
	if got["result_len"] != 42 {
		t.Fatalf("result_len = %v, want 42", got["result_len"])
	}
}

// TestCompletedDetailOmitsZeroTokens 守住「只在 >0 时写 tokens_used」这条。
// 纯脚本/gate 探针不消耗 token，写 0 会把 EWMA 往小拖。
func TestCompletedDetailOmitsZeroTokens(t *testing.T) {
	s := &WebSocketServer{}
	payload := &reef.TaskCompletedPayload{TaskID: "t2", ExecutionTimeMs: 10}

	got := s.completedDetail("t2", payload, 0)

	if _, ok := got["tokens_used"]; ok {
		t.Fatalf("tokens_used 不该出现（值为 0）：%v", got["tokens_used"])
	}
	if _, ok := got["required_role"]; ok {
		t.Fatalf("没有 scheduler 时不该有 required_role")
	}
}

// TestCompletedDetailUnknownTask 覆盖「任务不在内存里」的情形：
// 不 panic、只是不写 role，下游自动退化成原来的 orphan 计数。
func TestCompletedDetailUnknownTask(t *testing.T) {
	sched := newProbeScheduler()
	s := &WebSocketServer{scheduler: sched}
	payload := &reef.TaskCompletedPayload{TaskID: "ghost", ExecutionTimeMs: 5, TokensUsed: 100}

	got := s.completedDetail("ghost", payload, 1)

	if _, ok := got["required_role"]; ok {
		t.Fatalf("未知任务不该出现 required_role")
	}
	if got["tokens_used"] != int64(100) {
		t.Fatalf("tokens_used = %v, want 100", got["tokens_used"])
	}
}

// TestCompletedDetailEmptyRole 覆盖「task 存在但 RequiredRole 为空」：
// 空字符串不该写进账本，否则 budget_suggest 会多出一个空的 role 分组。
func TestCompletedDetailEmptyRole(t *testing.T) {
	sched := newProbeScheduler()
	sched.RegisterTask(&reef.Task{ID: "t3"})
	s := &WebSocketServer{scheduler: sched}
	payload := &reef.TaskCompletedPayload{TaskID: "t3", ExecutionTimeMs: 1, TokensUsed: 1}

	got := s.completedDetail("t3", payload, 1)

	if v, ok := got["required_role"]; ok {
		t.Fatalf("role 为空时不该写 required_role，实际 = %q", v)
	}
}
