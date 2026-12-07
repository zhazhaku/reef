package server

import (
	"sync"
	"testing"
	"time"

	"github.com/zhazhaku/reef/pkg/reef"
)

// slowGate 模拟远端白板：GateAdmitted 走 HTTP，耗时几十到几百毫秒。
// 这段延迟正是 Peek 与取走之间的窗口 —— 并发 TryDispatch 会在这里错位。
type slowGate struct {
	delay   time.Duration
	deny    map[string]bool
	mu      sync.Mutex
	calls   int
	records int
}

func (g *slowGate) GateAdmitted(taskID string) (bool, string) {
	time.Sleep(g.delay)
	g.mu.Lock()
	g.calls++
	deny := g.deny[taskID]
	g.mu.Unlock()
	if deny {
		return false, "not approved"
	}
	return true, ""
}

func (g *slowGate) RecordTaskCreated(*reef.Task) error {
	g.mu.Lock()
	g.records++
	g.mu.Unlock()
	return nil
}

// 回归测试：并发 TryDispatch 不得丢任务、也不得重复入队。
//
// 修复前的行为：三处 `_ = s.queue.Dequeue()` 忽略返回值，且 TryDispatch 无锁。
// 两个 goroutine 同时 Peek 到同一个任务时，先取走的那个派发它，后取走的那个
// 会弹出**队列里的另一个任务**并把它从队列中抹掉 —— 那个任务既没被派发，
// 也不在任何 unmatchable 列表里，永久消失（生产现象：pending 但 queued=0）。
//
// ⚠️ 只检查 queue.Len() 是抓不住这个 bug 的：丢失一个任务的同时，
// 被 Peek 而未取走的那个会被重复 Enqueue，长度恰好相互抵消。
// 必须按 task ID 逐个核对「恰好出现一次」—— 这是本用例第一版漏掉、
// 反向验证时被发现的（回退修复后仍 PASS = 用例无效）。
func TestTryDispatch_ConcurrentDoesNotLoseTasks(t *testing.T) {
	reg := NewRegistry(nil) // 无 client → matchClient 永远返回 nil
	queue := NewTaskQueue(256, time.Hour)
	gate := &slowGate{delay: 8 * time.Millisecond}

	sch := NewScheduler(reg, queue, SchedulerOptions{Logger: nilLogger})
	sch.SetGateBoard(gate)

	const n = 40
	const workers = 16
	tasks := make([]*reef.Task, 0, n)
	for i := 0; i < n; i++ {
		task := reef.NewTask(taskIDFor(i), "task", "coder", nil)
		task.Status = reef.TaskQueued
		if err := queue.Enqueue(task); err != nil {
			t.Fatalf("pre-enqueue %s: %v", task.ID, err)
		}
		sch.RegisterTask(task)
		tasks = append(tasks, task)
	}

	// 用 barrier 让所有 worker 尽量同时进入 TryDispatch —— 否则第一个
	// goroutine 会在其他 goroutine 还没启动时就把队列处理完，窗口根本打不开。
	var ready, start sync.WaitGroup
	ready.Add(workers)
	start.Add(1)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ready.Done()
			start.Wait()
			sch.TryDispatch()
		}()
	}
	ready.Wait()
	start.Done()
	wg.Wait()

	// 按 ID 计次：每个任务必须恰好出现一次。
	// 丢失 → 0 次；重复入队 → 2 次。两者都不能容忍。
	count := map[string]int{}
	for _, task := range queue.Snapshot() {
		count[task.ID]++
	}
	var lost, dup []string
	for _, task := range tasks {
		switch count[task.ID] {
		case 0:
			lost = append(lost, task.ID)
		case 1:
			// ok
		default:
			dup = append(dup, task.ID)
		}
	}
	if len(lost) > 0 {
		t.Fatalf("lost %d tasks (queue length %d, want %d): %v", len(lost), queue.Len(), n, lost)
	}
	if len(dup) > 0 {
		t.Fatalf("duplicated %d tasks in queue: %v", len(dup), dup)
	}
	if got := queue.Len(); got != n {
		t.Fatalf("queue length = %d, want %d", got, n)
	}
}

// 回归测试：gate 拒绝时只能移除被拒绝的那个任务。
//
// 修复前用 Dequeue()（弹堆顶，不保证是 Peek 到的那个），在并发或优先级
// 排序变化时会移错任务。修复后用 Remove(taskID) 精确定位。
func TestTryDispatch_GateDenyRemovesOnlyTargetedTask(t *testing.T) {
	reg := NewRegistry(nil)
	queue := NewTaskQueue(64, time.Hour)
	gate := &slowGate{delay: 0, deny: map[string]bool{"t2": true}}

	sch := NewScheduler(reg, queue, SchedulerOptions{Logger: nilLogger})
	sch.SetGateBoard(gate)

	for i := 1; i <= 3; i++ {
		id := "t" + string(rune('0'+i))
		task := reef.NewTask(id, "task", "coder", nil)
		task.Status = reef.TaskQueued
		if err := queue.Enqueue(task); err != nil {
			t.Fatalf("pre-enqueue %s: %v", id, err)
		}
		sch.RegisterTask(task)
	}

	sch.TryDispatch()

	// t2 被 gate 拒绝 → 应当回到队列（unmatchable 放回），t1/t3 因为没有
	// client 也走 unmatchable 路径。所以三个都应该还在队列里。
	if got := queue.Len(); got != 3 {
		ids := []string{}
		for _, task := range queue.Snapshot() {
			ids = append(ids, task.ID)
		}
		t.Fatalf("queue length = %d, want 3 (ids=%v)", got, ids)
	}
	if !gate.deny["t2"] {
		t.Fatal("test setup broken: t2 should be denied")
	}
}

// 回归测试：dispatch 失败时必须把任务放回队列，且不能因为队列满而静默丢弃。
func TestTryDispatch_DispatchFailureRequeues(t *testing.T) {
	reg := NewRegistry(nil)
	queue := NewTaskQueue(64, time.Hour)
	reg.Register(&reef.ClientInfo{
		ID: "c1", Role: "coder", Capacity: 2, CurrentLoad: 0,
		State: reef.ClientConnected,
	})

	sch := NewScheduler(reg, queue, SchedulerOptions{
		Logger: nilLogger,
		OnDispatch: func(*reef.Task, string) error {
			return errDispatchBoom
		},
	})

	task := reef.NewTask("t1", "task", "coder", nil)
	if err := queue.Enqueue(task); err != nil {
		t.Fatalf("pre-enqueue: %v", err)
	}
	sch.RegisterTask(task)

	sch.TryDispatch()

	if got := queue.Len(); got != 1 {
		t.Fatalf("queue length = %d, want 1 (task must be re-enqueued after dispatch failure)", got)
	}
}

func taskIDFor(i int) string {
	return "task-" + string(rune('a'+i))
}

var errDispatchBoom = &dispatchErr{}

type dispatchErr struct{}

func (e *dispatchErr) Error() string { return "boom" }
