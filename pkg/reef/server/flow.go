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

	// EvFlowNodeBound 把一个计划节点绑定到真实任务。
	// payload: flow_id, node_id, task_id（空串 = 解绑）。
	//
	// 为什么要有它：flow_node_added 描述的是「计划长什么样」，
	// 而任务是否完成只有账本里的 task_* 事件知道。两者原本互不相识 ——
	// 17 个节点、13 个 done 任务，画布上却看不出谁跑完了。
	// 绑定事件是这条关系的唯一真源，任务状态本身仍以 task_* 事件为准，
	// 这里只存指针，不复制状态（复制就会漂移）。
	EvFlowNodeBound = "flow_node_bound"

	// EvFlowNoteLinked 把一个画布节点关联到一份产出文件（笔记）。
	// payload: flow_id, node_id, note_path, title（可选）。
	//
	// 为什么需要它：flow_node_bound 只回答「这个节点跑了哪个 task」，
	// 回答不了「这个节点得出了什么」。研究的产出是磁盘上的 md 文件，
	// 画布上点不开、看不到。这个事件是节点 → 产物的唯一指针。
	//
	// 与 flow_node_bound 的三个同构点（照它的既有实现，不另立范式）：
	//   1. 都是「节点属性之外的第二种信息」，所以都要单独收集、最后回填，
	//      否则会被后续的 flow_node_added 整条覆盖；
	//   2. 都只存指针，不复制内容（笔记正文在文件里，账本不存）；
	//   3. 绑定不能创造节点 —— 指向不存在的节点/图一律忽略，不造壳。
	//
	// 幂等键是 note_path：同一路径重复挂 = 重新确认（只更新 LinkedAtSeq），
	// 不会产生第二条。以路径而非 title 作身份，是因为文件才是笔记的本体。
	EvFlowNoteLinked = "flow_note_linked"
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
	Note      string   `json:"note"`
	Seq       int64    `json:"seq"`

	// Status 是节点自身的生命周期状态（todo / doing / done / blocked），
	// 由写入方在 flow_node_added 的 payload 里给出，同一 node_id 重复写即更新。
	//
	// 为什么需要它（2026-12-03 补）：implementation 节点（kind=impl）必须能区分
	// 「做完了」和「没做」。此前只有 TaskID + 从 task_* 折叠出的任务状态，
	// 但实施节点往往不对应任何 task（改动是人/agent 直接做的），
	// 于是 8 个 impl 节点在图上长得一模一样，看不出 Step 3 还没做。
	// 与 TaskID 的分工：Status 描述「这个节点自己」，TaskID 描述「跑它的任务」。
	Status string `json:"status,omitempty"`

	// TaskID 指向账本里的真实任务（flow_node_bound 事件写入）。
	// 空 = 这个节点还没派发（结构节点 root/branch 通常是空）。
	// 注意这里只有 id，没有 state —— 任务状态要从 task_* 事件折叠，见
	// Board.TaskSummary。前端把两者 join 起来上色，而不是让 flow 缓存一份。
	TaskID string `json:"task_id,omitempty"`

	// Notes 是该节点关联的产出文件（flow_note_linked 事件写入）。
	// 与 TaskID 同理：单独收集、最后回填，不参与节点属性的整条重建。
	// omitempty：没有笔记的节点不输出这个键，老前端读到 undefined 不报错。
	Notes []FlowNote `json:"notes,omitempty"`
}

// FlowNote 是挂在节点上的一份产出文件。账本只存指针，正文在 NotePath。
//
// 为什么不在账本里存正文：账本是 append-only 的，正文写错一个字节就永远改不掉；
// 而笔记是会反复修订的（r1-r12 这种研究报告尤其如此）。指针 + 文件系统才是
// 正确的分层：账本负责「谁在什么时候挂了哪份文件」，文件负责内容。
type FlowNote struct {
	NotePath string `json:"note_path"`
	Title    string `json:"title,omitempty"`
	// LinkedAtSeq 是最后一次绑定它的账本 seq，也是排序键。
	// 用 seq 而不是时间戳：账本 seq 是全局全序且不可伪造，时间戳可被写入方乱填。
	LinkedAtSeq int64 `json:"linked_at_seq"`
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

	// bindings[flowID][nodeID] = taskID。单独存、最后回填，
	// 避免被后续的 flow_node_added 覆盖（节点属性与绑定是两种信息）。
	bindings := map[string]map[string]string{}

	// notes[flowID][nodeID][notePath] = FlowNote。与 bindings 同一个理由：
	// 笔记引用也是「节点属性之外的信息」，必须在循环结束后统一回填，
	// 否则任何一次 flow_node_added（改标题、改依赖）都会把它冲掉。
	// 用 notePath 作最内层键，让「同一文件重复挂」天然幂等（后写覆盖先写）。
	notes := map[string]map[string]map[string]FlowNote{}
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
				// 不读 status 的话，impl 节点分不出 done/todo ——
				// 2026-12-03 实测：写侧传了 status，读侧丢弃，图上全是空白。
				Status: strField(p, "status"),
			}
			if i, exists := index[flowID][nodeID]; exists {
				f.Nodes[i] = node // 同 node_id 后者覆盖前者 = 更新
			} else {
				index[flowID][nodeID] = len(f.Nodes)
				f.Nodes = append(f.Nodes, node)
			}

		case EvFlowNodeBound:
			nodeID := strField(p, "node_id")
			if nodeID == "" {
				continue
			}
			if bindings[flowID] == nil {
				bindings[flowID] = map[string]string{}
			}
			tid := strField(p, "task_id")
			if tid == "" {
				delete(bindings[flowID], nodeID) // 解绑
			} else {
				bindings[flowID][nodeID] = tid
			}

		case EvFlowNoteLinked:
			nodeID := strField(p, "node_id")
			notePath := strField(p, "note_path")
			// 两个都是空值就直接丢：一条没有节点的笔记没有落点，
			// 一条没有路径的笔记没有内容 —— 两种都是写入方笔误，不猜。
			if nodeID == "" || notePath == "" {
				continue
			}
			if notes[flowID] == nil {
				notes[flowID] = map[string]map[string]FlowNote{}
			}
			if notes[flowID][nodeID] == nil {
				notes[flowID][nodeID] = map[string]FlowNote{}
			}
			// 时间一律取 ev.Seq，不接受 payload 里的 seq：
			// payload 里的 seq 是写入方自己填的，可伪造、可重复，一旦两处都有
			// 就是两个真相源。账本 seq 是全局全序，唯一可信。
			notes[flowID][nodeID][notePath] = FlowNote{
				NotePath:    notePath,
				Title:       strField(p, "title"),
				LinkedAtSeq: ev.Seq,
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

	// 回填绑定：账本顺序无关，折叠完再赋值。
	for fid, m := range bindings {
		f, ok := byID[fid]
		if !ok {
			continue // 绑定了不存在的图（写入方笔误），忽略，不造壳
		}
		for nid, tid := range m {
			if idx, exists := index[fid][nid]; exists {
				f.Nodes[idx].TaskID = tid
			}
			// 绑定到不存在的节点：同样忽略。绑定不能创造节点 ——
			// 否则一条手误事件就能让画布多出一个空节点。
		}
	}

	// 回填笔记引用：与 bindings 同一模式、同一条纪律 ——
	// 「图或节点不存在则忽略，绝不造壳」。
	for fid, byNode := range notes {
		f, ok := byID[fid]
		if !ok {
			continue // 挂了不存在的图（写入方笔误），忽略，不造壳
		}
		for nid, byPath := range byNode {
			idx, exists := index[fid][nid]
			if !exists {
				continue // 挂了不存在的节点：忽略，不造节点
			}
			list := make([]FlowNote, 0, len(byPath))
			for _, n := range byPath {
				list = append(list, n)
			}
			// 必须显式排序：map 遍历顺序是随机的，不排序会让同一个账本
			// 每次折叠出不同的 JSON，破掉「折叠是纯函数」这条前提。
			// 同 seq 时按路径字典序兜底，保证全序。
			sort.SliceStable(list, func(i, j int) bool {
				if list[i].LinkedAtSeq != list[j].LinkedAtSeq {
					return list[i].LinkedAtSeq < list[j].LinkedAtSeq
				}
				return list[i].NotePath < list[j].NotePath
			})
			f.Nodes[idx].Notes = list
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
