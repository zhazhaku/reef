package server

import (
	"testing"
	"time"

	"github.com/zhazhaku/reef/pkg/reef"
)

// verifyQueueConsistency 的验收测试（P2-B 顺带治的「队列自检告警」）。
//
// 要证明的两件事：
//   Q1 队列一致时不报警（否则每次 TryDispatch 都刷 warn，噪音淹没真问题）
//   Q2 「Queued 但不在队列」能被抓出来（这是 11-25 任务静默消失那类故障的唯一外部症状）
//
// 反向验证：把 verifyQueueConsistency 的 missing 判断删掉 → Q2 必须 FAIL。

func newConsistencyScheduler(t *testing.T) (*Scheduler, *TaskQueue) {
	t.Helper()
	q := NewTaskQueue(64, time.Hour)
	reg := NewRegistry(nil)
	sch := NewScheduler(reg, q, SchedulerOptions{Logger: nilLogger})
	return sch, q
}

// Q1：任务入队后，自检应返回空
func TestVerifyQueueConsistency_NoFalseAlarm(t *testing.T) {
	sch, q := newConsistencyScheduler(t)

	task := &reef.Task{ID: "task-q1", Status: reef.TaskQueued, Instruction: "x"}
	sch.RegisterTask(task)
	if err := q.Enqueue(task); err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	if missing := sch.verifyQueueConsistency(); len(missing) != 0 {
		t.Errorf("Q1: 队列一致却报警了，missing=%v", missing)
	}
}

// Q2：Queued 但不在队列 → 必须被抓出来
func TestVerifyQueueConsistency_DetectsMissing(t *testing.T) {
	sch, _ := newConsistencyScheduler(t)

	// 只注册不 Enqueue —— 模拟「被 Dequeue 顺手弹出后消失」
	lost := &reef.Task{ID: "task-lost", Status: reef.TaskQueued, Instruction: "x"}
	sch.RegisterTask(lost)

	missing := sch.verifyQueueConsistency()
	if len(missing) != 1 || missing[0] != "task-lost" {
		t.Errorf("Q2: 应检出 [task-lost]，实际 %v", missing)
	}
}

// 只对 Queued 报警：Running / Completed 不在队列里是正常状态
func TestVerifyQueueConsistency_IgnoresNonQueued(t *testing.T) {
	sch, _ := newConsistencyScheduler(t)

	for _, st := range []reef.TaskStatus{
		reef.TaskRunning, reef.TaskCompleted, reef.TaskFailed,
		reef.TaskCancelled, reef.TaskAssigned, reef.TaskPaused,
	} {
		sch.RegisterTask(&reef.Task{ID: "task-" + string(st), Status: st})
	}

	if missing := sch.verifyQueueConsistency(); len(missing) != 0 {
		t.Errorf("非 Queued 状态不该报警，实际 %v", missing)
	}
}
