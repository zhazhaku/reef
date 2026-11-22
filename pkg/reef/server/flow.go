package server

// flow.go — 把 flow_* 事件折叠成一张图。
//
// 设计前提：图不是"对象"，而是"事件流折叠出来的结果"。这跟 board.go 里
// summarizeTask 的思路完全一致 —— 任务状态没人赋值，是从 claim / progress /
// finish 事件推出来的；同理，画布的节点和边也没人赋值，是从 flow_node_added
// 事件推出来的。
//
// 为什么不存一张可变的图：
//   1. 账本是 append-only + hash 链，任何"改"都必须表达成一条新事件，
//      否则 hash 链断裂、verify 立刻报错。
//   2. 前端拖一个节点、改一个标题，如果直接 UPDATE 一张表，历史就没了 ——
//      而这套系统的核心卖点恰恰是"能回溯"。
//   3. 折叠是纯函数，没有时序 bug：同一批事件，任何时候跑都得到同一张图。
//
// 代价：事件会无限增长。折叠成本随事件数线性上升。当前量级（几十条 flow 事件）
// 完全无所谓；将来真到几十万条再谈快照压缩。现在做快照是过度设计。

import (
	"sort"

	"github.com/zhazhaku/reef/pkg/reef/ledger"
)

// 事件类型常量。Step 1 只开了 /api/v2/board/record 这个通用写入口，
// 事件类型由写入方自己定（服务端只校验 flow_ 前缀），所以常量放在这里
// 而不是 ledger.go —— ledger.go 负责"怎么记账"，这里负责"账里写了什么"。
const (
	// EvFlowCreated 一条 flow 的诞生。payload: flow_id, name, goal, node_count。
	EvFlowCreated = "flow_created"
	// EvFlowNodeAdded 新增/覆盖一个节点。payload: flow_id, node_id, title, kind,
	// parent, order, depends_on, note。
	// 同一 node_id 重复写入 = 更新（后者覆盖前者），这样"改标题"也是一条新事件。
	EvFlowNodeAdded = "flow_node_added"
	// EvFlowPublished 冻结一个版本。payload: flow_id, graph_hash, node_count, note。
	// graph_hash 由写入方计算（口径见 docs/CANVAS_FLOW_DESIGN_V2.md），
	// 这里只负责存和展示 —— 服务端不重算，因为重算就需要知道"哪些字段参与哈希"，
	// 那是写入方的契约，不是账本的知识。
	EvFlowPublished = "flow_published"
)

// FlowNode 是折叠出来的一个节点。
//
// Seq 记录"这个节点是哪条账本事件产生的"。UI 上点一个节点，就能顺着 Seq
// 回溯到原始事件 —— 这是"可追溯"落到具体像素的方式。
type FlowNode struct {
	NodeID    string   `json:"node_id"`
	Title     string   `json:"title"`
	Kind      string   `json:"kind"`
	Parent    string   `json:"parent,omitempty"`
	Order     int      `json:"order"`
	DependsOn []string `json:"depends_on,omitempty"`
	Note      string   `json:"note,omitempty"`
	Seq       int64    `json:"seq"`
}

// FlowEdge 是从节点的 depends_on 反向推导出来的边。
//
// 为什么不在账本里单独存边：depends_on 已经表达了同样的信息，再存一份边
// 就有两个真相来源，迟早不一致。前端要画线，后端折一次给它即可。
type FlowEdge struct {
	From string `json:"from"` // 前置节点
	To   string `json:"to"`   // 依赖方
}

// Flow 是折叠出来的一张图。
type Flow struct {
	FlowID string     `json:"flow_id"`
	Name   string     `json:"name"`
	Goal   string     `json:"goal,omitempty"`
	Nodes  []FlowNode `json:"nodes"`
	Edges  []FlowEdge `json:"edges"`
	// NodeCount 是 flow_created 里声明的数量（写入方的意图）。
	NodeCount int `json:"node_count"`
	// ActualCount 是折叠出来的实际数量。两个值不一样就说明写入方漏写了节点，
	// UI 可以据此标黄提醒 —— 这是"声明 vs 实际"的自检，不需要额外的校验器。
	ActualCount int  `json:"actual_count"`
	Published   bool `json:"published"`
	// GraphHash 只在 published 之后有值。
	GraphHash  string `json:"graph_hash,omitempty"`
	Status     string `json:"status"` // draft | published
	CreatedSeq int64  `json:"created_seq"`
	UpdatedSeq int64  `json:"updated_seq"`
	CreatedAt  int64  `json:"created_at"`
	UpdatedAt  int64  `json:"updated_at"`
}

// FoldFlows 把事件流折叠成图列表。
//
// 顺序保证：返回的 flows 按 created_seq 升序（老的在前），节点按 (order, node_id)
// 升序。UI 直接按数组顺序画即可，不需要再排一次 —— 排序逻辑放两处必然漂移。
func FoldFlows(events []ledger.Event) []Flow {
	byID := map[string]*Flow{}
	index := map[string]map[string]int{} // flow_id -> node_id -> nodes 下标

	for _, ev := range events {
		p := ev.Payload
		flowID := strField(p, "flow_id")
		if flowID == "" {
			continue
		}

		switch ev.Type {
		case EvFlowCreated:
			f, ok := byID[flowID]
			if !ok {
				f = &Flow{FlowID: flowID, CreatedSeq: ev.Seq, CreatedAt: ev.Ts}
				byID[flowID] = f
				index[flowID] = map[string]int{}
			}
			f.Name = strField(p, "name")
			f.Goal = strField(p, "goal")
			f.NodeCount = intField(p, "node_count")
			f.Status = "draft"

		case EvFlowNodeAdded:
			f, ok := byID[flowID]
			if !ok {
				// 节点先于 created 到达（写入方顺序错乱）。不报错，补一个壳 ——
				// 账本是真源，折叠要能容忍乱序，否则一条顺序错误就让整张图消失。
				f = &Flow{FlowID: flowID, CreatedSeq: ev.Seq, CreatedAt: ev.Ts}
				byID[flowID] = f
				index[flowID] = map[string]int{}
			}
			nodeID := strField(p, "node_id")
			if nodeID == "" {
				continue
			}
			node := FlowNode{
				NodeID:    nodeID,
				Title:     strField(p, "title"),
				Kind:      strField(p, "kind"),
				Parent:    strField(p, "parent"),
				Order:     intField(p, "order"),
				DependsOn: strSliceField(p, "depends_on"),
				Note:      strField(p, "note"),
				Seq:       ev.Seq,
			}
			if i, exists := index[flowID][nodeID]; exists {
				f.Nodes[i] = node // 同 node_id 后者覆盖前者 = 更新
			} else {
				index[flowID][nodeID] = len(f.Nodes)
				f.Nodes = append(f.Nodes, node)
			}

		case EvFlowPublished:
			f, ok := byID[flowID]
			if !ok {
				f = &Flow{FlowID: flowID, CreatedSeq: ev.Seq, CreatedAt: ev.Ts}
				byID[flowID] = f
				index[flowID] = map[string]int{}
			}
			f.Published = true
			f.Status = "published"
			f.GraphHash = strField(p, "graph_hash")
			if n := intField(p, "node_count"); n > 0 {
				f.NodeCount = n
			}
		}

		if f, ok := byID[flowID]; ok {
			f.UpdatedSeq = ev.Seq
			f.UpdatedAt = ev.Ts
		}
	}

	out := make([]Flow, 0, len(byID))
	for _, f := range byID {
		// 没有节点的 flow（只写了 flow_created）不能让 Nodes 留成 nil ——
		// nil 序列化成 null，前端一读 .length 就崩。空数组才是正确形状。
		if f.Nodes == nil {
			f.Nodes = make([]FlowNode, 0)
		}
		f.ActualCount = len(f.Nodes)
		sort.SliceStable(f.Nodes, func(i, j int) bool {
			if f.Nodes[i].Order != f.Nodes[j].Order {
				return f.Nodes[i].Order < f.Nodes[j].Order
			}
			return f.Nodes[i].NodeID < f.Nodes[j].NodeID
		})
		f.Edges = edgesOf(f.Nodes)
		out = append(out, *f)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedSeq < out[j].CreatedSeq })
	return out
}

// edgesOf 从节点的 depends_on 推导边。去重、去自环、去悬空。
//
// 悬空依赖（depends_on 指向一个不存在的节点）会被丢掉 —— 账本里这条依赖
// 就是错的，画出来会误导人。要暴露这个错误，看 flow 折叠的 ActualCount
// 和节点表即可，而不是在画布上画一条指向空气的线。
func edgesOf(nodes []FlowNode) []FlowEdge {
	exists := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		exists[n.NodeID] = true
	}
	seen := map[FlowEdge]bool{}
	edges := make([]FlowEdge, 0, len(nodes))
	for _, n := range nodes {
		for _, dep := range n.DependsOn {
			if dep == "" || dep == n.NodeID || !exists[dep] {
				continue
			}
			e := FlowEdge{From: dep, To: n.NodeID}
			if seen[e] {
				continue
			}
			seen[e] = true
			edges = append(edges, e)
		}
	}
	sort.SliceStable(edges, func(i, j int) bool {
		if edges[i].From != edges[j].From {
			return edges[i].From < edges[j].From
		}
		return edges[i].To < edges[j].To
	})
	return edges
}

// ── payload 取值辅助 ────────────────────────────────────────────────────
//
// 账本从 JSON 读回来后，payload 里的数字是 float64（encoding/json 的默认），
// 从内存直接写的可能是 int。所以不能直接类型断言，否则同一份数据
// "刚写完能读、重启后读不出" —— 这类 bug 极难查。

func strField(p map[string]any, key string) string {
	if p == nil {
		return ""
	}
	if v, ok := p[key].(string); ok {
		return v
	}
	return ""
}

func intField(p map[string]any, key string) int {
	if p == nil {
		return 0
	}
	switch v := p[key].(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	}
	return 0
}

func strSliceField(p map[string]any, key string) []string {
	if p == nil {
		return nil
	}
	raw, ok := p[key]
	if !ok {
		return nil
	}
	switch v := raw.(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}
