package server

import (
	"testing"

	"github.com/zhazhaku/reef/pkg/reef"
	"github.com/zhazhaku/reef/pkg/reef/ledger"
)

// TestFoldFlowsReadsNodeStatus 是 2026-12-03 的回归测试。
//
// 背景：写侧（POST /record + flow_node_added）一直可以带 status，
// 但 FoldFlows 的主循环里没有 `Status: strField(p, "status")` 这一行 ——
// 于是 impl 节点在图上分不出 done / todo，8 个实施节点长得一模一样。
//
// 这个 bug 的特点是**写成功、读丢弃**：API 返回 ok:true，事件也进账本，
// 只有 GET /flows 的返回里少了字段。所以测试必须走「折叠 → 断言字段」，
// 只看写入返回值是发现不了的。
func TestFoldFlowsReadsNodeStatus(t *testing.T) {
	evs := []ledger.Event{
		{Seq: 1, Ts: 1000, Type: EvFlowCreated, Payload: map[string]any{
			"flow_id": "f1", "name": "test",
		}},
		{Seq: 2, Ts: 1001, Type: EvFlowNodeAdded, Payload: map[string]any{
			"flow_id": "f1", "node_id": "impl1",
			"title": "已完成的节点", "kind": "impl", "status": "done",
		}},
		{Seq: 3, Ts: 1002, Type: EvFlowNodeAdded, Payload: map[string]any{
			"flow_id": "f1", "node_id": "impl2",
			"title": "还没做的节点", "kind": "impl", "status": "todo",
		}},
	}

	flows := FoldFlows(evs)
	if len(flows) != 1 {
		t.Fatalf("flows = %d, want 1", len(flows))
	}
	f := flows[0]

	got := map[string]string{}
	for _, n := range f.Nodes {
		got[n.NodeID] = n.Status
	}

	if got["impl1"] != "done" {
		t.Fatalf("impl1.Status = %q, want \"done\" —— FoldFlows 没读 status 字段？", got["impl1"])
	}
	if got["impl2"] != "todo" {
		t.Fatalf("impl2.Status = %q, want \"todo\"", got["impl2"])
	}
}

// TestFoldFlowsStatusUpdateOverwrites 验证同 node_id 重复写入 = 更新（后者覆盖）。
//
// 这条不是为了测 FoldFlows 的新逻辑，而是保证「用同 node_id 重发一次带新 status
// 的事件」这个升级手段真的有效 —— 2026-12-03 补 status 字段时就是靠它
// 把已写入的 8 个 impl 节点补上状态的。
func TestFoldFlowsStatusUpdateOverwrites(t *testing.T) {
	evs := []ledger.Event{
		{Seq: 1, Ts: 1000, Type: EvFlowCreated, Payload: map[string]any{"flow_id": "f2"}},
		{Seq: 2, Ts: 1001, Type: EvFlowNodeAdded, Payload: map[string]any{
			"flow_id": "f2", "node_id": "n1", "title": "v1", "kind": "impl", "status": "todo",
		}},
		{Seq: 3, Ts: 1002, Type: EvFlowNodeAdded, Payload: map[string]any{
			"flow_id": "f2", "node_id": "n1", "title": "v2", "kind": "impl", "status": "done",
		}},
	}
	f := FoldFlows(evs)[0]
	if len(f.Nodes) != 1 {
		t.Fatalf("nodes = %d, want 1（同 node_id 应覆盖而非追加）", len(f.Nodes))
	}
	if f.Nodes[0].Status != "done" {
		t.Fatalf("Status = %q, want \"done\"（后者应覆盖前者）", f.Nodes[0].Status)
	}
	if f.Nodes[0].Title != "v2" {
		t.Fatalf("Title = %q, want \"v2\"", f.Nodes[0].Title)
	}
}

// TestInstructionLenFallback 锁住 instruction_len 的两条取值路径：
//
//	本地模式：Task.Instruction 有值时用它
//	远端模式：Instruction 为空，用调用方填的 InstructionLen
//
// 两者都为 0 时返回 0（纯脚本任务确实没有指令长度可言）。
func TestInstructionLenFallback(t *testing.T) {
	cases := []struct {
		name string
		task *reef.Task
		want int
	}{
		{"nil", nil, 0},
		{"本地模式用 Instruction", &reef.Task{Instruction: "12345"}, 5},
		{"远端模式用 InstructionLen", &reef.Task{InstructionLen: 42}, 42},
		{"两者都有时优先 Instruction", &reef.Task{Instruction: "abc", InstructionLen: 99}, 3},
		{"都没有", &reef.Task{}, 0},
	}
	for _, c := range cases {
		if got := instructionLen(c.task); got != c.want {
			t.Errorf("%s: instructionLen() = %d, want %d", c.name, got, c.want)
		}
	}
}
