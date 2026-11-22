package server

// deps_gate_test.go — 依赖门（GateAdmitted 里的 dependencies 检查）
//
// 这个门存在的理由：Task.Dependencies 字段一直存在，但调度器从来不读
// （dag_engine.go 里有完整实现，可它一个调用方都没有）。
// 结果就是派 10 个有依赖关系的任务，它们会全部并发跑起来 ——
// 「汇总」在「明细」还没写出来时就开始汇总。
//
// 这几条测试要钉住的不是「能拦」，而是**不拦的时候和改动前一模一样**。

import (
	"strings"
	"testing"

	"github.com/zhazhaku/reef/pkg/reef"
)

func mkGateTask(id string, deps []string) *reef.Task {
	return &reef.Task{
		ID:           id,
		Instruction:  "test",
		Dependencies: deps,
	}
}

// 无依赖的任务必须立刻放行 —— 这是全部现有任务的行为，改了就是事故。
func TestDepsGateNoDepsAdmitted(t *testing.T) {
	b := newTestBoard(t)
	if err := b.RecordTaskCreated(mkGateTask("t1", nil)); err != nil {
		t.Fatalf("RecordTaskCreated: %v", err)
	}
	ok, reason := b.GateAdmitted("t1")
	if !ok {
		t.Fatalf("无依赖任务应放行，却被拦：%s", reason)
	}
	if reason != "" {
		t.Fatalf("放行时 reason 应为空，得到 %q", reason)
	}
}

// 依赖未完成 → 拦，且 reason 里要看得出是谁、什么状态。
func TestDepsGateBlocksUnfinished(t *testing.T) {
	b := newTestBoard(t)
	b.RecordTaskCreated(mkGateTask("a1", nil))
	b.RecordTaskCreated(mkGateTask("a2", []string{"a1"}))

	ok, reason := b.GateAdmitted("a2")
	if ok {
		t.Fatal("前置 a1 还是 pending，a2 不该放行")
	}
	if !strings.Contains(reason, "a1") || !strings.Contains(reason, "pending") {
		t.Fatalf("reason 应含 a1 及其状态，得到 %q", reason)
	}
}

// 依赖完成后放行。
func TestDepsGateAdmitsAfterDone(t *testing.T) {
	b := newTestBoard(t)
	b.RecordTaskCreated(mkGateTask("a1", nil))
	b.RecordTaskCreated(mkGateTask("a2", []string{"a1"}))

	if ok, _ := b.GateAdmitted("a2"); ok {
		t.Fatal("前置未完成时不该放行")
	}

	// 把 a1 标成完成
	if _, err := b.Record("task_completed", "a1", "c1", "server", map[string]any{"ok": true}); err != nil {
		t.Fatalf("Record completed: %v", err)
	}

	ok, reason := b.GateAdmitted("a2")
	if !ok {
		t.Fatalf("前置 a1 已 done，a2 应放行，却被拦：%s", reason)
	}
}

// 依赖的任务在账本里查不到 → 拦（fail-closed）。
//
// 这是刻意选的：几乎必然是「先建了下游、上游还没建」的顺序错误。
// 让它静静卡在队列里可查（curl gate/admitted），比放过去并发执行安全。
func TestDepsGateUnknownDepBlocks(t *testing.T) {
	b := newTestBoard(t)
	b.RecordTaskCreated(mkGateTask("x1", []string{"ghost"}))

	ok, reason := b.GateAdmitted("x1")
	if ok {
		t.Fatal("依赖不存在时应拦住（fail-closed）")
	}
	if !strings.Contains(reason, "ghost") || !strings.Contains(reason, "unknown") {
		t.Fatalf("reason 应标出 unknown 依赖，得到 %q", reason)
	}
}

// 多依赖：一个已完成、一个在跑 → 仍要拦，且 reason 只报没完成的那个。
func TestDepsGatePartial(t *testing.T) {
	b := newTestBoard(t)
	b.RecordTaskCreated(mkGateTask("d1", nil))
	b.RecordTaskCreated(mkGateTask("d2", nil))
	b.RecordTaskCreated(mkGateTask("m1", []string{"d1", "d2"}))

	b.Record("task_completed", "d1", "c1", "server", map[string]any{"ok": true})
	// d2 留 pending

	ok, reason := b.GateAdmitted("m1")
	if ok {
		t.Fatal("d2 还没完成，m1 不该放行")
	}
	if strings.Contains(reason, "d1") {
		t.Fatalf("已完成的 d1 不该出现在 blocked 列表里：%q", reason)
	}
	if !strings.Contains(reason, "d2") {
		t.Fatalf("reason 应含 d2，得到 %q", reason)
	}
}

// deps 里混入空串不该被当成一个依赖。
func TestDepsGateEmptyStringIgnored(t *testing.T) {
	b := newTestBoard(t)
	b.RecordTaskCreated(mkGateTask("e1", []string{"", ""}))

	ok, reason := b.GateAdmitted("e1")
	if !ok {
		t.Fatalf("只有空串的依赖列表等同于无依赖，应放行，却被拦：%s", reason)
	}
}

// 依赖 + gate 同时存在时，依赖先判：还没轮到它，谈审批没意义。
func TestDepsGateBeforeApprovalGate(t *testing.T) {
	b := newTestBoard(t)
	b.RecordTaskCreated(mkGateTask("p1", nil))

	gt := mkGateTask("p2", []string{"p1"})
	gt.GateRequired = true
	gt.GateScript = "/nonexistent/check.sh"
	b.RecordTaskCreated(gt)

	ok, reason := b.GateAdmitted("p2")
	if ok {
		t.Fatal("既没依赖又没审批，不该放行")
	}
	if !strings.Contains(reason, "deps not done") {
		t.Fatalf("应先报依赖问题而不是审批问题，得到 %q", reason)
	}
}
