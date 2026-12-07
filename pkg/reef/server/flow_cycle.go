package server

import (
	"sort"
	"strings"
)

// FlowIssues 是一张图的完整性检查结果。
//
// 为什么单独一个类型而不是 []string：调用方要区分「致命」（环 → 可能无限自激）
// 和「警告」（dangling dep → 节点永远等不到）。混成一个字符串列表，
// 调用方只能靠 grep 关键字判断，迟早写错。
type FlowIssues struct {
	// SelfLoops 是依赖自己的节点（最简形式的环）。
	SelfLoops []string `json:"self_loops"`
	// Dangling 是 depends_on 指向不存在的节点。
	Dangling []DanglingDep `json:"dangling"`
	// Cycles 是依赖形成的环，每个环按遍历顺序给出 node_id。
	Cycles [][]string `json:"cycles"`
}

// HasFatal 表示这张图不能交给 watcher 自动推进。
//
// 只有环是致命的：watcher 的唤醒条件是「依赖全 done」，
// 有环时这些节点的依赖永远不会全 done（除非有人在环上提前建了任务），
// 而一旦有人在环上建了任务并完成，就会触发下一轮满足 → 无限自激。
// dangling 不致命（节点只是永远不满足），但需要人看见。
func (i FlowIssues) HasFatal() bool {
	return len(i.SelfLoops) > 0 || len(i.Cycles) > 0
}

// Empty 表示没有任何问题。
func (i FlowIssues) Empty() bool {
	return len(i.SelfLoops) == 0 && len(i.Dangling) == 0 && len(i.Cycles) == 0
}

// DanglingDep 是一条指向不存在节点的依赖。
type DanglingDep struct {
	NodeID string `json:"node_id"`
	Dep    string `json:"dep"`
}

// ValidateFlow 检查单张图的完整性。
func ValidateFlow(f Flow) FlowIssues {
	return ValidateNodes(f.Nodes)
}

// ValidateNodes 检查节点集合的完整性。
//
// 三个检查各自独立，原因不同：
//   - SelfLoops: 依赖自己，最简环，单独报是为了给出清楚的错误信息
//     （否则用户会看到 "A -> A" 这种环，容易以为是打印 bug）
//   - Dangling:  依赖指向不存在的节点。不致命但节点永远不满足，
//     属于「静默卡死」，必须报
//   - Cycles:    真正的环
func ValidateNodes(nodes []FlowNode) FlowIssues {
	var issues FlowIssues

	exists := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		exists[n.NodeID] = true
	}

	for _, n := range nodes {
		for _, dep := range n.DependsOn {
			dep = strings.TrimSpace(dep)
			if dep == "" {
				continue
			}
			if dep == n.NodeID {
				issues.SelfLoops = append(issues.SelfLoops, n.NodeID)
				continue
			}
			if !exists[dep] {
				issues.Dangling = append(issues.Dangling, DanglingDep{NodeID: n.NodeID, Dep: dep})
			}
		}
	}
	issues.Cycles = DetectCycles(nodes)

	sort.Strings(issues.SelfLoops)
	sort.Slice(issues.Dangling, func(i, j int) bool {
		if issues.Dangling[i].NodeID != issues.Dangling[j].NodeID {
			return issues.Dangling[i].NodeID < issues.Dangling[j].NodeID
		}
		return issues.Dangling[i].Dep < issues.Dangling[j].Dep
	})
	return issues
}

// DetectCycles 用三色 DFS 找出依赖图里的环。
//
// 边方向：dep -> node（被依赖者指向依赖者）。这样 DFS 沿着「谁在等谁」走，
// 回到灰色节点时栈上那段就是环的实际推进顺序 —— watcher 日志里能直接照着念。
//
// 为什么不用 Kahn 拓扑排序：它只能回答「有没有环」，答不出「环在哪」。
// 而 watcher 一旦因为环停摆，运维第一件事就是问「哪个环」，所以路径必须给出。
//
// 为什么不用 Tarjan 强连通分量：SCC 会把「多个环共享节点」合成一个大分量，
// 报出来的分量不一定是环。三色 DFS 报的是真实回边路径，对排查更有用。
// 代价是在复杂图上可能报出同一个环的多个旋转（A->B->C 与 B->C->A），
// 所以下面用排序后的 key 去重。
func DetectCycles(nodes []FlowNode) [][]string {
	exists := make(map[string]bool, len(nodes))
	ids := make([]string, 0, len(nodes))
	for _, n := range nodes {
		if n.NodeID == "" {
			continue
		}
		exists[n.NodeID] = true
		ids = append(ids, n.NodeID)
	}

	adj := make(map[string][]string, len(ids))
	for _, n := range nodes {
		if n.NodeID == "" {
			continue
		}
		for _, dep := range n.DependsOn {
			dep = strings.TrimSpace(dep)
			if dep == "" || dep == n.NodeID || !exists[dep] {
				continue // 自环单独报；dangling 单独报
			}
			adj[dep] = append(adj[dep], n.NodeID)
		}
	}

	const (
		white = 0
		gray  = 1
		black = 2
	)
	color := make(map[string]int, len(ids))
	var stack []string
	var found [][]string

	var dfs func(v string)
	dfs = func(v string) {
		color[v] = gray
		stack = append(stack, v)
		for _, w := range adj[v] {
			switch color[w] {
			case white:
				dfs(w)
			case gray:
				// 回边 → 栈上从 w 到栈顶就是环
				idx := -1
				for i := len(stack) - 1; i >= 0; i-- {
					if stack[i] == w {
						idx = i
						break
					}
				}
				if idx >= 0 {
					found = append(found, append([]string(nil), stack[idx:]...))
				}
			}
		}
		stack = stack[:len(stack)-1]
		color[v] = black
	}

	// 按 node_id 排序遍历，保证同一张图每次输出一致 ——
	// 否则日志里环的顺序随机变，人会以为图改了。
	sort.Strings(ids)
	for _, id := range ids {
		if color[id] == white {
			dfs(id)
		}
	}

	return dedupeCycles(found)
}

// dedupeCycles 去掉同一个环的旋转重复表示（A->B->C 与 B->C->A 视为同一个）。
func dedupeCycles(cycles [][]string) [][]string {
	if len(cycles) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(cycles))
	out := make([][]string, 0, len(cycles))
	for _, c := range cycles {
		key := canonicalCycleKey(c)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool {
		return canonicalCycleKey(out[i]) < canonicalCycleKey(out[j])
	})
	return out
}

func canonicalCycleKey(c []string) string {
	if len(c) == 0 {
		return ""
	}
	// 找字典序最小的起点作为规范表示
	minIdx := 0
	for i := 1; i < len(c); i++ {
		if c[i] < c[minIdx] {
			minIdx = i
		}
	}
	rotated := make([]string, 0, len(c))
	for i := 0; i < len(c); i++ {
		rotated = append(rotated, c[(minIdx+i)%len(c)])
	}
	return strings.Join(rotated, "->")
}
