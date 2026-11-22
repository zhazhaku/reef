package server

// flow_test.go — 折叠逻辑的测试。
//
// 重点不是"能折出 17 个节点"，而是几条容易错的行为：
//   1. 同 node_id 重复写入 = 更新（不是插入两条）
//   2. depends_on 指向不存在的节点 → 边被丢弃，节点保留
//   3. 事件乱序（node 先于 created）→ 仍能折出一张完整的图
//   4. payload 里数字是 float64（JSON 读回）还是 int（内存写入）→ 结果一致
//   5. 声明数量 vs 实际数量不一致时，两个值都要如实返回

import (
	"testing"

	"github.com/zhazhaku/reef/pkg/reef/ledger"
)

func ev(seq int64, typ string, payload map[string]any) ledger.Event {
	return ledger.Event{Seq: seq, Ts: 1000 + seq, Type: typ, Payload: payload}
}

func TestFoldFlowsBasic(t *testing.T) {
	events := []ledger.Event{
		ev(1, EvFlowCreated, map[string]any{
			"flow_id": "f1", "name": "测试图", "goal": "验证", "node_count": 3,
		}),
		ev(2, EvFlowNodeAdded, map[string]any{
			"flow_id": "f1", "node_id": "n0", "title": "根", "kind": "root", "order": 1,
		}),
		ev(3, EvFlowNodeAdded, map[string]any{
			"flow_id": "f1", "node_id": "a1", "title": "子", "kind": "research",
			"parent": "n0", "order": 1, "depends_on": []any{"n0"},
		}),
		ev(4, EvFlowPublished, map[string]any{
			"flow_id": "f1", "graph_hash": "deadbeef", "node_count": 2,
		}),
	}

	flows := FoldFlows(events)
	if len(flows) != 1 {
		t.Fatalf("flows = %d, want 1", len(flows))
	}
	f := flows[0]
	if f.FlowID != "f1" || f.Name != "测试图" || f.Goal != "验证" {
		t.Fatalf("头部字段错: %+v", f)
	}
	if f.ActualCount != 2 {
		t.Fatalf("ActualCount = %d, want 2", f.ActualCount)
	}
	if !f.Published || f.Status != "published" || f.GraphHash != "deadbeef" {
		t.Fatalf("published 状态错: %+v", f)
	}
	if len(f.Edges) != 1 || f.Edges[0].From != "n0" || f.Edges[0].To != "a1" {
		t.Fatalf("edges 错: %+v", f.Edges)
	}
	// 节点的 Seq 必须指向产生它的那条事件，否则"可追溯"是空话。
	// 按 node_id 取，别依赖数组下标 —— 同 order 时按 node_id 排序，a1 在 n0 前。
	seqOf := map[string]int64{}
	for _, n := range f.Nodes {
		seqOf[n.NodeID] = n.Seq
	}
	if seqOf["n0"] != 2 || seqOf["a1"] != 3 {
		t.Fatalf("节点 Seq 错: %+v", seqOf)
	}
}

func TestFoldFlowsNodeUpdate(t *testing.T) {
	events := []ledger.Event{
		ev(1, EvFlowCreated, map[string]any{"flow_id": "f1", "name": "x"}),
		ev(2, EvFlowNodeAdded, map[string]any{
			"flow_id": "f1", "node_id": "n1", "title": "旧标题", "kind": "research", "order": 1,
		}),
		ev(3, EvFlowNodeAdded, map[string]any{
			"flow_id": "f1", "node_id": "n1", "title": "新标题", "kind": "research", "order": 1,
		}),
	}
	f := FoldFlows(events)[0]
	if f.ActualCount != 1 {
		t.Fatalf("ActualCount = %d, want 1（同 node_id 应覆盖不应新增）", f.ActualCount)
	}
	if f.Nodes[0].Title != "新标题" {
		t.Fatalf("Title = %q, want 新标题", f.Nodes[0].Title)
	}
	if f.Nodes[0].Seq != 3 {
		t.Fatalf("Seq = %d, want 3（应指向最后一次更新）", f.Nodes[0].Seq)
	}
}

func TestFoldFlowsDanglingDep(t *testing.T) {
	events := []ledger.Event{
		ev(1, EvFlowCreated, map[string]any{"flow_id": "f1", "name": "x"}),
		ev(2, EvFlowNodeAdded, map[string]any{
			"flow_id": "f1", "node_id": "n1", "title": "有悬空依赖", "kind": "research", "order": 1,
			// ghost 不存在，n1 指向自己
			"depends_on": []any{"ghost", "n1"},
		}),
	}
	f := FoldFlows(events)[0]
	if f.ActualCount != 1 {
		t.Fatalf("节点应保留，ActualCount = %d", f.ActualCount)
	}
	if len(f.Edges) != 0 {
		t.Fatalf("悬空/自环边应被丢弃，得到 %+v", f.Edges)
	}
}

func TestFoldFlowsOutOfOrder(t *testing.T) {
	// node 先于 created 到达（写入方顺序错）
	events := []ledger.Event{
		ev(1, EvFlowNodeAdded, map[string]any{
			"flow_id": "f1", "node_id": "n1", "title": "先到", "kind": "root", "order": 1,
		}),
		ev(2, EvFlowCreated, map[string]any{"flow_id": "f1", "name": "后到"}),
	}
	flows := FoldFlows(events)
	if len(flows) != 1 {
		t.Fatalf("flows = %d, want 1（乱序不能把图弄丢）", len(flows))
	}
	if flows[0].ActualCount != 1 || flows[0].Name != "后到" {
		t.Fatalf("乱序折叠结果错: %+v", flows[0])
	}
}

func TestFoldFlowsNumericTypes(t *testing.T) {
	// 内存写入时是 int，JSON 读回时是 float64 —— 两种都必须能读
	a := FoldFlows([]ledger.Event{
		ev(1, EvFlowCreated, map[string]any{"flow_id": "f1", "node_count": 5}),
		ev(2, EvFlowNodeAdded, map[string]any{
			"flow_id": "f1", "node_id": "n1", "order": 3,
		}),
	})
	// 模拟从 JSON 读回后的形态
	b := FoldFlows([]ledger.Event{
		ev(1, EvFlowCreated, map[string]any{"flow_id": "f1", "node_count": float64(5)}),
		ev(2, EvFlowNodeAdded, map[string]any{
			"flow_id": "f1", "node_id": "n1", "order": float64(3)},
		),
	})
	if a[0].NodeCount != 5 || b[0].NodeCount != 5 {
		t.Fatalf("NodeCount int=%d float=%d, want 5/5", a[0].NodeCount, b[0].NodeCount)
	}
	if a[0].Nodes[0].Order != 3 || b[0].Nodes[0].Order != 3 {
		t.Fatalf("Order int=%d float=%d, want 3/3", a[0].Nodes[0].Order, b[0].Nodes[0].Order)
	}
}

func TestFoldFlowsDeclaredVsActual(t *testing.T) {
	// 写入方声明 10 个节点，实际只写了 2 个 —— 两个值都要如实返回，
	// 让 UI 能标黄。不能"帮它修正"，那等于替写入方掩盖错误。
	f := FoldFlows([]ledger.Event{
		ev(1, EvFlowCreated, map[string]any{"flow_id": "f1", "node_count": 10}),
		ev(2, EvFlowNodeAdded, map[string]any{"flow_id": "f1", "node_id": "a", "order": 1}),
		ev(3, EvFlowNodeAdded, map[string]any{"flow_id": "f1", "node_id": "b", "order": 2}),
	})[0]
	if f.NodeCount != 10 || f.ActualCount != 2 {
		t.Fatalf("declared=%d actual=%d, want 10/2", f.NodeCount, f.ActualCount)
	}
}

func TestFoldFlowsIgnoresNonFlowEvents(t *testing.T) {
	f := FoldFlows([]ledger.Event{
		ev(1, "task_claimed", map[string]any{"flow_id": "f1", "node_id": "x"}),
		ev(2, "task_progress", nil),
		ev(3, EvFlowCreated, map[string]any{"flow_id": "f1", "name": "真的"}),
	})
	if len(f) != 1 || f[0].Name != "真的" {
		t.Fatalf("非 flow_ 事件不该参与折叠: %+v", f)
	}
	if f[0].ActualCount != 0 {
		t.Fatalf("task_claimed 里的 node_id 不该被当成节点: actual=%d", f[0].ActualCount)
	}
}

func TestFoldFlowsEmpty(t *testing.T) {
	if got := FoldFlows(nil); len(got) != 0 {
		t.Fatalf("空事件应返回空列表，得到 %d", len(got))
	}
}
