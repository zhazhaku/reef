package server

// deps_declare_test.go — 依赖门的「声明端」
//
// 上一轮把门接到了 GateAdmitted（判定端），但派发入口
// （reef_submit_task → ServerBridge.SubmitTask → TaskOptions）根本没有
// Dependencies 字段。结果是：门装好了，可它永远收不到依赖。
//
// 这条测试盯的是整条声明链路：
//   TaskOptions.Dependencies
//     → SubmitTask 落到 reef.Task
//     → scheduler.Submit 写 task_created 事件
//     → GateAdmitted 读得出来并据此拦截

import (
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/zhazhaku/reef/pkg/reef"
)

func newDepsTestBridge(t *testing.T) (*ServerBridge, *Board) {
	t.Helper()
	b := newTestBoard(t)
	reg := NewRegistry(nil)
	q := NewPriorityQueue(64, time.Hour)
	sched := NewScheduler(reg, q, SchedulerOptions{
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	sched.SetGateBoard(b)
	return NewServerBridge(sched, reg), b
}

func TestSubmitTaskCarriesDependencies(t *testing.T) {
	br, b := newDepsTestBridge(t)

	depID := "fake-predecessor-xyz"
	childID, err := br.SubmitTask("下游任务", "executor", nil, reef.TaskOptions{
		Dependencies: []string{depID},
	})
	if err != nil {
		t.Fatalf("submit 下游失败: %v", err)
	}

	evs, err := b.TaskEvents(childID)
	if err != nil || len(evs) == 0 {
		t.Fatalf("TaskEvents(%s): %v (n=%d)", childID, err, len(evs))
	}
	var got []any
	for _, ev := range evs {
		if ev.Type == "task_created" {
			got, _ = ev.Payload["dependencies"].([]any)
		}
	}
	if len(got) != 1 || got[0] != depID {
		t.Fatalf("账本里 dependencies = %v，期望 [%q]", got, depID)
	}

	ok, reason := b.GateAdmitted(childID)
	if ok {
		t.Fatal("前置任务不存在（unknown），门应 fail-closed 拦住，却放行了")
	}
	if !strings.Contains(reason, "deps not done") {
		t.Fatalf("拦截原因应为 deps not done，得到 %q", reason)
	}
}

func TestSubmitTaskWithoutDependenciesStillAdmitted(t *testing.T) {
	br, b := newDepsTestBridge(t)

	id, err := br.SubmitTask("无依赖任务", "executor", nil, reef.TaskOptions{})
	if err != nil {
		t.Fatalf("submit 失败: %v", err)
	}
	ok, reason := b.GateAdmitted(id)
	if !ok {
		t.Fatalf("无依赖任务必须立即放行，却被拦：%s", reason)
	}
}

func TestSubmitTaskFiltersBlankDependencies(t *testing.T) {
	br, b := newDepsTestBridge(t)

	id, err := br.SubmitTask("含空串依赖", "executor", nil, reef.TaskOptions{
		Dependencies: []string{"", "  ", "\t"},
	})
	if err != nil {
		t.Fatalf("submit 失败: %v", err)
	}
	ok, reason := b.GateAdmitted(id)
	if !ok {
		t.Fatalf("全是空白的依赖等同无依赖，应放行，却被拦：%s", reason)
	}
}
