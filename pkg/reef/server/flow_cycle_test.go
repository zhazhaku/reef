package server

import (
	"reflect"
	"testing"
)

func mkNode(id string, deps ...string) FlowNode {
	return FlowNode{NodeID: id, DependsOn: deps}
}

// 正常 DAG 必须 0 环。这是基线 —— 如果这条 FAIL，说明检测器把正常图误判了。
func TestDetectCycles_DAG(t *testing.T) {
	nodes := []FlowNode{
		mkNode("r1"),
		mkNode("r2"),
		mkNode("r3"),
		mkNode("m1", "r1", "r2"),
		mkNode("m2", "r3"),
		mkNode("d1", "m1", "m2"),
	}
	if c := DetectCycles(nodes); len(c) != 0 {
		t.Fatalf("DAG must have no cycles, got %v", c)
	}
	if iss := ValidateNodes(nodes); !iss.Empty() {
		t.Fatalf("DAG must be clean, got %+v", iss)
	}
}

// 最简环：A 依赖 B，B 依赖 A。
func TestDetectCycles_TwoNode(t *testing.T) {
	nodes := []FlowNode{
		mkNode("A", "B"),
		mkNode("B", "A"),
	}
	c := DetectCycles(nodes)
	if len(c) != 1 {
		t.Fatalf("want exactly 1 cycle, got %d: %v", len(c), c)
	}
	if got := canonicalCycleKey(c[0]); got != "A->B" {
		t.Fatalf("want cycle A->B, got %q", got)
	}
}

// 三节点环必须报成一条，不是三条旋转。
func TestDetectCycles_ThreeNodeDeduped(t *testing.T) {
	nodes := []FlowNode{
		mkNode("A", "C"),
		mkNode("B", "A"),
		mkNode("C", "B"),
	}
	c := DetectCycles(nodes)
	if len(c) != 1 {
		t.Fatalf("want 1 deduped cycle, got %d: %v", len(c), c)
	}
	if got := canonicalCycleKey(c[0]); got != "A->B->C" {
		t.Fatalf("want A->B->C, got %q", got)
	}
}

// 自环必须单独报，不出现在 Cycles 里。
// 分开的理由：用户看到 "A -> A" 容易以为是打印 bug，需要一句明确的话。
func TestDetectCycles_SelfLoop(t *testing.T) {
	nodes := []FlowNode{mkNode("A", "A")}
	iss := ValidateNodes(nodes)
	if len(iss.SelfLoops) != 1 || iss.SelfLoops[0] != "A" {
		t.Fatalf("want self_loops=[A], got %v", iss.SelfLoops)
	}
	if len(iss.Cycles) != 0 {
		t.Fatalf("self loop must not appear in cycles, got %v", iss.Cycles)
	}
	if !iss.HasFatal() {
		t.Fatal("self loop must be fatal")
	}
}

// 两个互不相连的环 → 2 条。
func TestDetectCycles_TwoIndependent(t *testing.T) {
	nodes := []FlowNode{
		mkNode("A", "B"), mkNode("B", "A"),
		mkNode("X", "Y"), mkNode("Y", "X"),
	}
	c := DetectCycles(nodes)
	if len(c) != 2 {
		t.Fatalf("want 2 cycles, got %d: %v", len(c), c)
	}
}

// dangling dep 不是环，但必须报出来 —— 这类节点会静默卡死。
func TestValidate_Dangling(t *testing.T) {
	nodes := []FlowNode{
		mkNode("A"),
		mkNode("B", "A", "does-not-exist"),
	}
	iss := ValidateNodes(nodes)
	if len(iss.Cycles) != 0 {
		t.Fatalf("dangling must not be reported as cycle: %v", iss.Cycles)
	}
	if len(iss.Dangling) != 1 {
		t.Fatalf("want 1 dangling, got %v", iss.Dangling)
	}
	if iss.Dangling[0].NodeID != "B" || iss.Dangling[0].Dep != "does-not-exist" {
		t.Fatalf("wrong dangling entry: %+v", iss.Dangling[0])
	}
	if iss.HasFatal() {
		t.Fatal("dangling alone must not be fatal (node just never satisfies, no self-ignition)")
	}
	if iss.Empty() {
		t.Fatal("dangling must make Empty() false")
	}
}

// 输出必须确定：同一张图跑多次，环的顺序和内容完全一致。
// 否则日志里顺序随机变，运维会以为图被改了。
func TestDetectCycles_Deterministic(t *testing.T) {
	nodes := []FlowNode{
		mkNode("Z", "Y"), mkNode("Y", "Z"),
		mkNode("A", "B"), mkNode("B", "A"),
		mkNode("M", "M"),
	}
	first := DetectCycles(nodes)
	for i := 0; i < 20; i++ {
		got := DetectCycles(nodes)
		if !reflect.DeepEqual(first, got) {
			t.Fatalf("non-deterministic output:\nfirst=%v\ngot  =%v", first, got)
		}
	}
}

// 空图和单节点无依赖必须干净。
func TestValidate_EmptyAndSingle(t *testing.T) {
	if iss := ValidateNodes(nil); !iss.Empty() {
		t.Fatalf("nil nodes must be clean, got %+v", iss)
	}
	if iss := ValidateNodes([]FlowNode{mkNode("only")}); !iss.Empty() {
		t.Fatalf("single node must be clean, got %+v", iss)
	}
}

// 环上挂着正常节点时，只有环被报出来，不误伤外面那些。
func TestDetectCycles_CycleWithTail(t *testing.T) {
	nodes := []FlowNode{
		mkNode("root"),
		mkNode("A", "root", "C"),
		mkNode("B", "A"),
		mkNode("C", "B"),
		mkNode("leaf", "B"),
	}
	c := DetectCycles(nodes)
	if len(c) != 1 {
		t.Fatalf("want 1 cycle, got %d: %v", len(c), c)
	}
	if got := canonicalCycleKey(c[0]); got != "A->B->C" {
		t.Fatalf("want A->B->C, got %q", got)
	}
	// leaf 和 root 不在环上
	for _, id := range c[0] {
		if id == "leaf" || id == "root" {
			t.Fatalf("cycle must not contain non-cycle node %q: %v", id, c[0])
		}
	}
}
