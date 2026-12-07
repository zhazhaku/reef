package server

import (
	"sync"
	"testing"
	"time"

	"github.com/zhazhaku/reef/pkg/reef"
)

// P1 单节点解阻塞的单测。
//
// 要验证的核心命题只有一句：
//   **白板不可达时，gate_required=false 的任务仍然能被派发。**
//
// 改动前这里必然 FAIL —— 因为 TryDispatch 无条件调 GateAdmitted()，
// 而 RemoteBoard 不可达时返回 false（fail-closed），把不需要门控的任务
// 也一起拦下。这条测试就是给那个缺陷上的锁。

// countingGate 是可编程的 GateAdmitter：能指定每个任务放行/拒绝/不可达，
// 并记录 GateAdmitted 被调用了几次（用来验缓存是否生效）。
type countingGate struct {
	mu       sync.Mutex
	calls    int
	deny     map[string]bool
	unreach  bool // true 时全部走「不可达」分支
	gateOpen bool // 全局开关：false 表示所有任务都未审批
}

func newCountingGate() *countingGate {
	return &countingGate{deny: make(map[string]bool)}
}

func (g *countingGate) GateAdmitted(taskID string) (bool, string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls++
	if g.unreach {
		return false, GateUnreachablePrefix + "dial tcp: i/o timeout"
	}
	if g.deny[taskID] {
		return false, "not approved yet"
	}
	return true, ""
}

func (g *countingGate) RecordTaskCreated(*reef.Task) error { return nil }

func (g *countingGate) callsCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.calls
}

// newTestScheduler 造一个能真正跑 TryDispatch 的最小 Scheduler：
// 一个注册在册、有容量、role 匹配的 client。
func newTestScheduler(t *testing.T, gate GateAdmitter) *Scheduler {
	t.Helper()
	reg := NewRegistry(nil)
	reg.Register(&reef.ClientInfo{
		ID:            "c1",
		Role:          "coder",
		Capacity:      4,
		LastHeartbeat: time.Now(),
		State:         reef.ClientConnected,
	})
	q := NewTaskQueue(64, time.Hour)
	s := NewScheduler(reg, q, SchedulerOptions{Logger: nilLogger})
	if gate != nil {
		s.SetGateBoard(gate)
	}
	return s
}

func queuedTask(id string, gateRequired bool) *reef.Task {
	t := &reef.Task{
		ID:           id,
		Instruction:  "noop",
		RequiredRole: "coder",
		Status:       reef.TaskQueued,
		GateRequired: gateRequired,
	}
	if gateRequired {
		t.GateScript = "/tmp/gate.sh"
	}
	return t
}

// G1：白板不可达 + gate_required=false → 必须仍能被派发。
//
// 这是整个 P1 的存在理由。改动前此用例 FAIL（任务被 gate 拦下）。
func TestGateCache_UnreachableDoesNotBlockNonGatedTask(t *testing.T) {
	gate := newCountingGate()
	gate.unreach = true // 白板完全不可达
	s := newTestScheduler(t, gate)

	task := queuedTask("t-nogate", false)
	if err := s.Submit(task); err != nil {
		t.Fatalf("submit: %v", err)
	}
	s.TryDispatch()

	// 任务不应留在队列里等下一轮 —— 它应该已经被派发给 c1。
	if s.queue.Len() != 0 {
		t.Fatalf("G1 FAIL: 不需要门控的任务被拦在队列里（queue_len=%d），白板不可达拖住了它", s.queue.Len())
	}

	s.mu.RLock()
	got := s.tasks["t-nogate"]
	assigned := got.AssignedClient
	status := got.Status
	s.mu.RUnlock()

	if assigned != "c1" {
		t.Fatalf("G1 FAIL: 任务未被派发（assigned=%q status=%s）", assigned, status)
	}
	// 而且根本不该问白板 —— gate_required=false 走不到 gate 分支。
	if n := gate.callsCount(); n != 0 {
		t.Fatalf("G1 FAIL: 不需要门控的任务仍调用了 GateAdmitted %d 次（应为 0 次）", n)
	}
}

// G2：白板不可达 + gate_required=true → 必须挂起（不能抢跑）。
//
// fail-closed 是刻意保留的：连不上就不该猜「可能批过了」。
// 但要确认它只挂自己，不是把整个队列按住。
func TestGateCache_UnreachableHoldsGatedTask(t *testing.T) {
	gate := newCountingGate()
	gate.unreach = true
	s := newTestScheduler(t, gate)

	if err := s.Submit(queuedTask("t-gated", true)); err != nil {
		t.Fatalf("submit: %v", err)
	}
	s.TryDispatch()

	s.mu.RLock()
	got := s.tasks["t-gated"]
	assigned := got.AssignedClient
	status := got.Status
	s.mu.RUnlock()

	if assigned == "c1" || status == reef.TaskRunning {
		t.Fatalf("G2 FAIL: 白板不可达时门控任务被放行了（assigned=%q status=%s）", assigned, status)
	}

	// 这里**故意不精确断言调用次数**。
	//
	// 首次跑这条测试时写的是 calls==1，实际得到 2 —— 因为 Submit 内部会
	// `go s.TryDispatch()`，加上测试里显式调用的一次，共两轮。
	// 而「不可达结论不缓存」正是设计意图（见 TestGateCache_UnreachableIsNotCached），
	// 所以两轮就查两次，完全正确。
	//
	// 断言「至少问过一次」就够了：真正要保证的是「问了、被拒、任务挂起」。
	if gate.callsCount() < 1 {
		t.Fatalf("G2 FAIL: 从未调用 GateAdmitted，说明门控检查被跳过了")
	}
}

// G2b：同一个队列里两种任务混排 —— 门控的挂起，不门控的照跑。
//
// 这条是「不牵连别人」的直接证据。
func TestGateCache_MixedQueueOnlyGatedHeld(t *testing.T) {
	gate := newCountingGate()
	gate.unreach = true
	s := newTestScheduler(t, gate)

	_ = s.Submit(queuedTask("t-gated", true))
	_ = s.Submit(queuedTask("t-free", false))
	s.TryDispatch()

	s.mu.RLock()
	gatedAssigned := s.tasks["t-gated"].AssignedClient
	freeAssigned := s.tasks["t-free"].AssignedClient
	s.mu.RUnlock()

	if gatedAssigned != "" {
		t.Fatalf("G2b FAIL: 门控任务不该被派发，却 assigned=%q", gatedAssigned)
	}
	if freeAssigned != "c1" {
		t.Fatalf("G2b FAIL: 不门控的任务应被派发，实际 assigned=%q", freeAssigned)
	}
}

// 缓存：放行结论命中后不再发第二次查询。
func TestGateCache_AdmitIsCached(t *testing.T) {
	gate := newCountingGate()
	s := newTestScheduler(t, gate)

	s.gateAdmit(gate, "t1")
	s.gateAdmit(gate, "t1")
	s.gateAdmit(gate, "t1")

	if n := gate.callsCount(); n != 1 {
		t.Fatalf("缓存失效：GateAdmitted 被调用 %d 次，期望 1", n)
	}
}

// 缓存：**不可达的结论绝不能缓存**。
//
// 否则白板恢复后仍会用「不可达」那次的结果继续拦任务，直到进程重启。
func TestGateCache_UnreachableIsNotCached(t *testing.T) {
	gate := newCountingGate()
	gate.unreach = true
	s := newTestScheduler(t, gate)

	s.gateAdmit(gate, "t1")
	s.gateAdmit(gate, "t1")

	if n := gate.callsCount(); n != 2 {
		t.Fatalf("G FAIL: 不可达结论被缓存了（调用 %d 次，期望 2 —— 每次都该重新问）", n)
	}

	// 白板恢复后应立即放行，而不是沿用旧的「不可达」。
	gate.mu.Lock()
	gate.unreach = false
	gate.mu.Unlock()

	admitted, _ := s.gateAdmit(gate, "t1")
	if !admitted {
		t.Fatalf("G FAIL: 白板恢复后仍拒绝（说明不可达结论被缓存了）")
	}
}

// 缓存：拒绝结论按 TTL 过期，过期后重新查白板。
func TestGateCache_DenyExpiresAfterTTL(t *testing.T) {
	gate := newCountingGate()
	gate.deny["t1"] = true
	s := newTestScheduler(t, gate)
	// 为了让测试跑得快，把 TTL 调到毫秒级。
	s.gateCache = newGateCache(30 * time.Millisecond)

	admitted, _ := s.gateAdmit(gate, "t1")
	if admitted {
		t.Fatalf("首次应拒绝")
	}
	// TTL 内不重复查
	s.gateAdmit(gate, "t1")
	if n := gate.callsCount(); n != 1 {
		t.Fatalf("TTL 内重复查询了（%d 次）", n)
	}

	time.Sleep(60 * time.Millisecond)

	// 过期后重查 —— 且此时人已经批过了，应放行。
	gate.mu.Lock()
	gate.deny["t1"] = false
	gate.mu.Unlock()

	admitted, reason := s.gateAdmit(gate, "t1")
	if !admitted {
		t.Fatalf("TTL 过期后应重查并放行，实际拒绝 reason=%q", reason)
	}
	if n := gate.callsCount(); n != 2 {
		t.Fatalf("TTL 过期后应重查（调用 %d 次，期望 2）", n)
	}
}

// 终态后缓存应被清掉，不留无界增长。
func TestGateCache_ForgetOnTerminal(t *testing.T) {
	gate := newCountingGate()
	s := newTestScheduler(t, gate)

	_ = s.Submit(queuedTask("t1", false))
	s.TryDispatch()
	s.gateCache.put("t1", true, "")
	if s.gateCache.len() != 1 {
		t.Fatalf("前置条件不成立：缓存应有 1 条，实际 %d", s.gateCache.len())
	}

	_ = s.HandleTaskCancelled("t1")

	if n := s.gateCache.len(); n != 0 {
		t.Fatalf("终态后缓存未清理（剩 %d 条）", n)
	}
}
