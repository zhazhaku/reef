package server

import (
	"testing"

	"github.com/zhazhaku/reef/pkg/reef/ledger"
)

// 笔记引用相关测试。与 flow_bind_test.go 共用 ev() 辅助函数。
//
// 这组测试的重点不是"能挂上"，而是"挂上之后不会被冲掉" ——
// 顺序敏感的实现（在 case 里直接写 f.Nodes[idx].Notes）能通过用例 1，
// 但必然挂 2 和 3。所以只写用例 1 等于没测。

// 1) 基础：flow_note_linked 之后节点带上 Notes
func TestFlowNoteLinkBasic(t *testing.T) {
	events := []ledger.Event{
		ev(1, EvFlowCreated, map[string]any{"flow_id": "f1", "name": "测试图"}),
		ev(2, EvFlowNodeAdded, map[string]any{
			"flow_id": "f1", "node_id": "r1", "title": "事件矩阵", "kind": "research", "order": 1,
		}),
		ev(3, EvFlowNoteLinked, map[string]any{
			"flow_id": "f1", "node_id": "r1",
			"note_path": "/w/research/r1.md", "title": "事件矩阵报告",
		}),
	}

	flows := FoldFlows(events)
	if len(flows) != 1 || len(flows[0].Nodes) != 1 {
		t.Fatalf("flows=%d nodes=%d, want 1/1", len(flows), len(flows[0].Nodes))
	}
	notes := flows[0].Nodes[0].Notes
	if len(notes) != 1 {
		t.Fatalf("Notes = %d, want 1", len(notes))
	}
	if notes[0].NotePath != "/w/research/r1.md" {
		t.Fatalf("NotePath = %q", notes[0].NotePath)
	}
	if notes[0].Title != "事件矩阵报告" {
		t.Fatalf("Title = %q", notes[0].Title)
	}
	if notes[0].LinkedAtSeq != 3 {
		t.Fatalf("LinkedAtSeq = %d, want 3（必须取 ev.Seq，不取 payload）", notes[0].LinkedAtSeq)
	}
}

// 2) 关键顺序用例 A：先挂笔记，之后 node_added 改标题 → Notes 不能丢
//
// 这是"单独收集、最后回填"要防的核心情况。若在 case 里直接写节点，
// 后续 node_added 会用新节点整条覆盖，Notes 变空。
func TestFlowNoteSurvivesLaterNodeUpdate(t *testing.T) {
	events := []ledger.Event{
		ev(1, EvFlowCreated, map[string]any{"flow_id": "f1"}),
		ev(2, EvFlowNodeAdded, map[string]any{
			"flow_id": "f1", "node_id": "r1", "title": "旧标题", "kind": "research", "order": 1,
		}),
		ev(3, EvFlowNoteLinked, map[string]any{
			"flow_id": "f1", "node_id": "r1", "note_path": "/w/r1.md",
		}),
		// 之后有人改标题 —— 整条节点被重建，Notes 必须活下来
		ev(4, EvFlowNodeAdded, map[string]any{
			"flow_id": "f1", "node_id": "r1", "title": "新标题", "kind": "research", "order": 2,
		}),
	}

	flows := FoldFlows(events)
	n := flows[0].Nodes[0]
	if n.Title != "新标题" {
		t.Fatalf("Title = %q, want 新标题", n.Title)
	}
	if len(n.Notes) != 1 {
		t.Fatalf("Notes = %d, want 1（顺序敏感实现会丢成 0）", len(n.Notes))
	}
	if n.Notes[0].NotePath != "/w/r1.md" {
		t.Fatalf("NotePath = %q", n.Notes[0].NotePath)
	}
}

// 3) 关键顺序用例 B：笔记事件先于 node_added 到达 → 仍要生效
//
// 账本是 append-only 的，但写入方可能先写绑定再补节点（乱序）。
// 折叠必须容忍乱序，否则一条顺序错误就让整张图少一条笔记。
func TestFlowNoteBeforeNodeAdded(t *testing.T) {
	events := []ledger.Event{
		ev(1, EvFlowCreated, map[string]any{"flow_id": "f1"}),
		ev(2, EvFlowNoteLinked, map[string]any{
			"flow_id": "f1", "node_id": "r1", "note_path": "/w/r1.md",
		}),
		ev(3, EvFlowNodeAdded, map[string]any{
			"flow_id": "f1", "node_id": "r1", "title": "事件矩阵", "kind": "research", "order": 1,
		}),
	}

	flows := FoldFlows(events)
	if len(flows) != 1 || len(flows[0].Nodes) != 1 {
		t.Fatalf("flows=%d nodes=%d, want 1/1", len(flows), len(flows[0].Nodes))
	}
	if len(flows[0].Nodes[0].Notes) != 1 {
		t.Fatalf("Notes = %d, want 1（先 note 后 node 时必须仍生效）", len(flows[0].Nodes[0].Notes))
	}
}

// 4) 同一节点多条笔记 → 按 LinkedAtSeq 升序
func TestFlowNoteMultipleSortedBySeq(t *testing.T) {
	events := []ledger.Event{
		ev(1, EvFlowCreated, map[string]any{"flow_id": "f1"}),
		ev(2, EvFlowNodeAdded, map[string]any{"flow_id": "f1", "node_id": "r1", "title": "T"}),
		// 故意让路径字典序与 seq 顺序相反，证明排序用的是 seq 不是路径
		ev(5, EvFlowNoteLinked, map[string]any{"flow_id": "f1", "node_id": "r1", "note_path": "/w/aaa.md"}),
		ev(7, EvFlowNoteLinked, map[string]any{"flow_id": "f1", "node_id": "r1", "note_path": "/w/zzz.md"}),
	}

	notes := FoldFlows(events)[0].Nodes[0].Notes
	if len(notes) != 2 {
		t.Fatalf("Notes = %d, want 2", len(notes))
	}
	if notes[0].NotePath != "/w/aaa.md" || notes[0].LinkedAtSeq != 5 {
		t.Fatalf("notes[0] = %+v, want aaa.md@5", notes[0])
	}
	if notes[1].NotePath != "/w/zzz.md" || notes[1].LinkedAtSeq != 7 {
		t.Fatalf("notes[1] = %+v, want zzz.md@7", notes[1])
	}
}

// 5) 挂到不存在的节点 / 不存在的图 → 忽略，不造壳、不造节点
func TestFlowNoteUnknownTargetIgnored(t *testing.T) {
	events := []ledger.Event{
		ev(1, EvFlowCreated, map[string]any{"flow_id": "f1"}),
		ev(2, EvFlowNodeAdded, map[string]any{"flow_id": "f1", "node_id": "r1", "title": "T"}),
		// 5a) 节点不存在
		ev(3, EvFlowNoteLinked, map[string]any{"flow_id": "f1", "node_id": "nope", "note_path": "/w/x.md"}),
		// 5b) 图不存在
		ev(4, EvFlowNoteLinked, map[string]any{"flow_id": "ghost", "node_id": "r1", "note_path": "/w/y.md"}),
		// 5c) node_id 为空
		ev(5, EvFlowNoteLinked, map[string]any{"flow_id": "f1", "note_path": "/w/z.md"}),
		// 5d) note_path 为空
		ev(6, EvFlowNoteLinked, map[string]any{"flow_id": "f1", "node_id": "r1", "note_path": ""}),
	}

	flows := FoldFlows(events)
	if len(flows) != 1 {
		t.Fatalf("flows = %d, want 1（不能为 ghost 造壳）", len(flows))
	}
	if got := len(flows[0].Nodes); got != 1 {
		t.Fatalf("nodes = %d, want 1（不能为 nope 造节点）", got)
	}
	if got := len(flows[0].Nodes[0].Notes); got != 0 {
		t.Fatalf("Notes = %d, want 0（四条全是无效写入）", got)
	}
}

// 6) 幂等：同一 note_path 重复挂 → 只保留一条，LinkedAtSeq 更新为最新
//
// 设计选择：以 note_path 作幂等键，保留最后一次。
// 理由：文件才是笔记的本体；同一路径重挂是"重新确认"，不是"两份笔记"。
// 若改成保留第一条，则"笔记修订后重新挂载"永远无法更新 LinkedAtSeq。
func TestFlowNoteIdempotentByPath(t *testing.T) {
	events := []ledger.Event{
		ev(1, EvFlowCreated, map[string]any{"flow_id": "f1"}),
		ev(2, EvFlowNodeAdded, map[string]any{"flow_id": "f1", "node_id": "r1", "title": "T"}),
		ev(3, EvFlowNoteLinked, map[string]any{"flow_id": "f1", "node_id": "r1", "note_path": "/w/r1.md", "title": "旧标题"}),
		ev(9, EvFlowNoteLinked, map[string]any{"flow_id": "f1", "node_id": "r1", "note_path": "/w/r1.md", "title": "新标题"}),
	}

	notes := FoldFlows(events)[0].Nodes[0].Notes
	if len(notes) != 1 {
		t.Fatalf("Notes = %d, want 1（同路径必须去重）", len(notes))
	}
	if notes[0].LinkedAtSeq != 9 {
		t.Fatalf("LinkedAtSeq = %d, want 9（保留最后一次）", notes[0].LinkedAtSeq)
	}
	if notes[0].Title != "新标题" {
		t.Fatalf("Title = %q, want 新标题", notes[0].Title)
	}
}

// 7) 补充：笔记不影响 graph_hash 的输入（节点三元组不变）
//
// graph_hash 是 Flow.GraphHash，由写入方算好放在 flow_published 里，
// 折叠只搬运不重算。这里断言折叠后的 GraphHash 与事件里声明的一致，
// 证明挂笔记没有污染它。
func TestFlowNoteDoesNotTouchGraphHash(t *testing.T) {
	const want = "2e227837ab352ea1"
	events := []ledger.Event{
		ev(1, EvFlowCreated, map[string]any{"flow_id": "f1"}),
		ev(2, EvFlowNodeAdded, map[string]any{"flow_id": "f1", "node_id": "r1", "title": "T", "kind": "research"}),
		ev(3, EvFlowNoteLinked, map[string]any{"flow_id": "f1", "node_id": "r1", "note_path": "/w/r1.md"}),
		ev(4, EvFlowPublished, map[string]any{"flow_id": "f1", "graph_hash": want, "node_count": 1}),
	}

	if got := FoldFlows(events)[0].GraphHash; got != want {
		t.Fatalf("GraphHash = %q, want %q", got, want)
	}
}
