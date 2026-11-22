package server

// deps_remote_test.go — 远端白板链路的依赖透传测试
//
// 为什么必须有这一条：生产部署是 server(REEF_BOARD_URL) → 独立 board 服务。
// 那条链路上 dependencies 要连过三跳（RemoteBoard body → HTTP JSON → board 侧
// Task 重建），任何一跳漏了字段，依赖门就静默失效 ——
// 单元测试全绿，生产上一个都不拦。
//
// 所以这里不测函数，测的是「HTTP 过一遍之后依赖还在不在」。

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/zhazhaku/reef/pkg/reef"
)

func TestRemoteBoardCarriesDependencies(t *testing.T) {
	// 真实 board（本地账本）
	lb, err := NewBoard(BoardOptions{Dir: t.TempDir(), LeaseTTL: 15 * time.Minute})
	if err != nil {
		t.Fatalf("NewBoard: %v", err)
	}
	t.Cleanup(func() { lb.Close() })

	// 真实 HTTP 服务（board_serve 的 mux）
	mux := NewBoardMux(lb, "", nil)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	rb := NewRemoteBoard(RemoteBoardOptions{BaseURL: srv.URL})

	// 两个任务：a1 无依赖，a2 依赖 a1
	if err := rb.RecordTaskCreated(&reef.Task{ID: "a1", Instruction: "x"}); err != nil {
		t.Fatalf("remote RecordTaskCreated a1: %v", err)
	}
	if err := rb.RecordTaskCreated(&reef.Task{
		ID:           "a2",
		Instruction:  "y",
		Dependencies: []string{"a1"},
	}); err != nil {
		t.Fatalf("remote RecordTaskCreated a2: %v", err)
	}

	// 依赖没完成 → 远端判定必须拦住
	ok, reason := rb.GateAdmitted("a2")
	if ok {
		t.Fatalf("远端模式下 dependencies 丢了：a1 还是 pending，a2 却放行（reason=%q）", reason)
	}
	if reason == "" {
		t.Fatal("拦截时必须给出原因")
	}

	// 无依赖的 a1 不受影响
	if ok, reason := rb.GateAdmitted("a1"); !ok {
		t.Fatalf("无依赖任务在远端模式下被误拦：%s", reason)
	}

	// a1 完成后 a2 应放行
	if _, err := lb.Record("task_completed", "a1", "c1", "server", map[string]any{"ok": true}); err != nil {
		t.Fatalf("complete a1: %v", err)
	}
	ok, reason = rb.GateAdmitted("a2")
	if !ok {
		t.Fatalf("a1 已完成，a2 应放行，却被拦：%s", reason)
	}
}

// 账本里必须真的写下 dependencies —— 否则 board 自己重启后（replay 事件）
// 依赖信息就没了，门会突然大开。
func TestTaskCreatedEventStoresDependencies(t *testing.T) {
	b := newTestBoard(t)
	if err := b.RecordTaskCreated(&reef.Task{
		ID:           "z1",
		Instruction:  "x",
		Dependencies: []string{"p1", "p2"},
	}); err != nil {
		t.Fatalf("RecordTaskCreated: %v", err)
	}

	evs, err := b.TaskEvents("z1")
	if err != nil || len(evs) == 0 {
		t.Fatalf("TaskEvents: %v (n=%d)", err, len(evs))
	}
	var got []any
	for _, ev := range evs {
		if ev.Type == "task_created" {
			got, _ = ev.Payload["dependencies"].([]any)
		}
	}
	if len(got) != 2 {
		t.Fatalf("账本里 dependencies 应为 2 条，得到 %v", got)
	}
}
