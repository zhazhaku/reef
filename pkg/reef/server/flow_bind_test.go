package server

import (
	"testing"

	"github.com/zhazhaku/reef/pkg/reef/ledger"
)

// 绑定相关测试集中在这里。与 flow_test.go 共用 ev() 辅助函数。

// 1) 绑定生效：flow_node_bound 之后节点带上 TaskID
func TestFlowBindBasic(t *testing.T) {
	events := []ledger.Event{
		ev(1, EvFlowCreated, map[string]any{"flow_id": "f1", "name": "测试图"}),
		ev(2, EvFlowNodeAdded, map[string]any{
			"flow_id": "f1", "node_id": "a1", "title": "文科专业面", "kind": "research", "order": 1,
		}),
		ev(3, EvFlowNodeBound, map[string]any{
			"flow_id": "f1", "node_id": "a1", "task_id": "task-1-abc",
		}),
	}

	flows := FoldFlows(events)
	if len(flows) != 1 {
		t.Fatalf("flows = %d, want 1", len(flows))
	}
	if len(flows[0].Nodes) != 1 {
		t.Fatalf("nodes = %d, want 1", len(flows[0].Nodes))
	}
	if got := flows[0].Nodes[0].TaskID; got != "task-1-abc" {
		t.Fatalf("TaskID = %q, want task-1-abc", got)
	}
}

// 2) 关键：绑定之后再收到 node_added（改标题），TaskID 不能丢
//
// 这正是"绑定单独收集、最后回填"这个设计要防的情况。
// 如果把 TaskID 直接写在节点上、靠 node_added 覆盖，这里就会变成空。
func TestFlowBindSurvivesNodeUpdate(t *testing.T) {
	events := []ledger.Event{
		ev(1, EvFlowCreated, map[string]any{"flow_id": "f1"}),
		ev(2, EvFlowNodeAdded, map[string]any{
			"flow_id": "f1", "node_id": "a1", "title": "旧标题", "kind": "research", "order": 1,
		}),
		ev(3, EvFlowNodeBound, map[string]any{
			"flow_id": "f1", "node_id": "a1", "task_id": "task-1-abc",
		}),
		// 之后又改了一次标题（同 node_id 覆盖）
		ev(4, EvFlowNodeAdded, map[string]any{
			"flow_id": "f1", "node_id": "a1", "title": "新标题", "kind": "research", "order": 1,
		}),
	}

	flows := FoldFlows(events)
	n := flows[0].Nodes[0]
	if n.Title != "新标题" {
		t.Fatalf("Title = %q, want 新标题（覆盖应生效）", n.Title)
	}
	if n.TaskID != "task-1-abc" {
		t.Fatalf("TaskID = %q, want task-1-abc（绑定不能被 node_added 冲掉）", n.TaskID)
	}
}

// 3) 绑在 node_added 之前到达（乱序），仍应生效
func TestFlowBindBeforeNodeAdded(t *testing.T) {
	events := []ledger.Event{
		ev(1, EvFlowCreated, map[string]any{"flow_id": "f1"}),
		ev(2, EvFlowNodeBound, map[string]any{
			"flow_id": "f1", "node_id": "a1", "task_id": "task-1-abc",
		}),
		ev(3, EvFlowNodeAdded, map[string]any{
			"flow_id": "f1", "node_id": "a1", "title": "后到的节点", "kind": "research", "order": 1,
		}),
	}

	flows := FoldFlows(events)
	if got := flows[0].Nodes[0].TaskID; got != "task-1-abc" {
		t.Fatalf("TaskID = %q, want task-1-abc（乱序也要生效）", got)
	}
}

// 4) 解绑：task_id 传空串，绑定被清除
func TestFlowUnbind(t *testing.T) {
	events := []ledger.Event{
		ev(1, EvFlowCreated, map[string]any{"flow_id": "f1"}),
		ev(2, EvFlowNodeAdded, map[string]any{
			"flow_id": "f1", "node_id": "a1", "title": "x", "kind": "research", "order": 1,
		}),
		ev(3, EvFlowNodeBound, map[string]any{
			"flow_id": "f1", "node_id": "a1", "task_id": "task-1-abc",
		}),
		ev(4, EvFlowNodeBound, map[string]any{
			"flow_id": "f1", "node_id": "a1", "task_id": "",
		}),
	}

	flows := FoldFlows(events)
	if got := flows[0].Nodes[0].TaskID; got != "" {
		t.Fatalf("TaskID = %q, want 空（解绑应生效）", got)
	}
}

// 5) 绑定到不存在的节点 / 不存在的图 → 忽略，不造出多余节点或图
func TestFlowBindUnknownTargetIgnored(t *testing.T) {
	events := []ledger.Event{
		ev(1, EvFlowCreated, map[string]any{"flow_id": "f1"}),
		ev(2, EvFlowNodeAdded, map[string]any{
			"flow_id": "f1", "node_id": "a1", "title": "x", "kind": "research", "order": 1,
		}),
		// 绑一个不存在的节点
		ev(3, EvFlowNodeBound, map[string]any{
			"flow_id": "f1", "node_id": "ghost", "task_id": "task-x",
		}),
		// 绑一个不存在的图
		ev(4, EvFlowNodeBound, map[string]any{
			"flow_id": "no-such-flow", "node_id": "a1", "task_id": "task-y",
		}),
	}

	flows := FoldFlows(events)
	if len(flows) != 1 {
		t.Fatalf("flows = %d, want 1（绑定不能凭空造图）", len(flows))
	}
	if len(flows[0].Nodes) != 1 {
		t.Fatalf("nodes = %d, want 1（绑定不能凭空造节点）", len(flows[0].Nodes))
	}
	if got := flows[0].Nodes[0].TaskID; got != "" {
		t.Fatalf("TaskID = %q, want 空", got)
	}
}

// 6) 幂等：重复绑同一个 (node, task) 结果不变
func TestFlowBindIdempotent(t *testing.T) {
	events := []ledger.Event{
		ev(1, EvFlowCreated, map[string]any{"flow_id": "f1"}),
		ev(2, EvFlowNodeAdded, map[string]any{
			"flow_id": "f1", "node_id": "a1", "title": "x", "kind": "research", "order": 1,
		}),
		ev(3, EvFlowNodeBound, map[string]any{"flow_id": "f1", "node_id": "a1", "task_id": "t1"}),
		ev(4, EvFlowNodeBound, map[string]any{"flow_id": "f1", "node_id": "a1", "task_id": "t1"}),
		ev(5, EvFlowNodeBound, map[string]any{"flow_id": "f1", "node_id": "a1", "task_id": "t1"}),
	}

	flows := FoldFlows(events)
	if got := flows[0].Nodes[0].TaskID; got != "t1" {
		t.Fatalf("TaskID = %q, want t1", got)
	}
	if len(flows) != 1 {
		t.Fatalf("flows = %d, want 1", len(flows))
	}
}

// 7) 重绑到另一个任务：后者胜出
func TestFlowRebind(t *testing.T) {
	events := []ledger.Event{
		ev(1, EvFlowCreated, map[string]any{"flow_id": "f1"}),
		ev(2, EvFlowNodeAdded, map[string]any{
			"flow_id": "f1", "node_id": "a1", "title": "x", "kind": "research", "order": 1,
		}),
		ev(3, EvFlowNodeBound, map[string]any{"flow_id": "f1", "node_id": "a1", "task_id": "old"}),
		ev(4, EvFlowNodeBound, map[string]any{"flow_id": "f1", "node_id": "a1", "task_id": "new"}),
	}

	flows := FoldFlows(events)
	if got := flows[0].Nodes[0].TaskID; got != "new" {
		t.Fatalf("TaskID = %q, want new（后绑定的胜出）", got)
	}
}
