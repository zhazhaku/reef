package server

import (
	"testing"
	"time"

	"github.com/zhazhaku/reef/pkg/reef/ledger"
)

// TestReplayRebuildsClaimFromRenew 是僵尸任务（state 永远 running）的回归测试。
//
// 现场：账本里 task-1-mx22e0jq 首条事件是 seq 64659 的 task_progress，
// **从来没有 task_claimed**（那次写入赶上白板不可达）。于是：
//
//	replayClaims 只在 EvTaskClaimed 时建 claim → claims 里没有它
//	→ SweepExpired 遍历 claims 看不到它 → 永远不写 task_lease_expired
//	→ FoldTasks 的 last_event 停在 task_lease_renewed，state 永为 running
//
// 实测积了 6 个尸体，最大一个 9,229 条事件。
//
// 修复：replay 遇到 EvTaskLeaseRenewed 而 claim 不存在时，用事件自带的
// client_id 重建 claim（renew 的存在本身就证明任务被持有过）。
func TestReplayRebuildsClaimFromRenew(t *testing.T) {
	dir := t.TempDir()

	// 直接写账本：只造 progress + renew，故意不给 claimed
	lg, err := ledger.Open(dir, ledger.Options{})
	if err != nil {
		t.Fatalf("ledger.Open: %v", err)
	}
	past := time.Now().Add(-1 * time.Hour).UnixMilli()
	for _, ev := range []ledger.Event{
		{
			Type:     ledger.EvTaskProgress,
			TaskID:   "orphan",
			ClientID: "worker-x",
			Actor:    "worker-x",
			Payload:  map[string]any{"lease_until": past, "status": "started"},
		},
		{
			Type:     ledger.EvTaskLeaseRenewed,
			TaskID:   "orphan",
			ClientID: "worker-x",
			Actor:    "worker-x",
			Payload:  map[string]any{"lease_until": past, "attempt": 1},
		},
	} {
		if _, err := lg.Append(ev); err != nil {
			t.Fatalf("append %s: %v", ev.Type, err)
		}
	}
	if err := lg.Close(); err != nil {
		t.Fatalf("close ledger: %v", err)
	}

	// 重开 Board 触发 replay
	b, err := NewBoard(BoardOptions{Dir: dir, LeaseTTL: 15 * time.Minute})
	if err != nil {
		t.Fatalf("NewBoard: %v", err)
	}
	defer b.Close()

	// 调试：确认账本内容确实被读到了
	if all, err := b.Ledger().ReadRange(0, 0); err == nil {
		t.Logf("DEBUG 账本事件数 = %d", len(all))
		for _, e := range all {
			t.Logf("DEBUG   seq=%d type=%s task=%s", e.Seq, e.Type, e.TaskID)
		}
	} else {
		t.Logf("DEBUG ReadRange err = %v", err)
	}

	// 关键断言：replay 阶段就该把过期 claim 清掉并写 task_lease_expired，
	// 否则 FoldTasks 的 state 永远停在 running（僵尸）。
	if _, ok := b.ClaimOf("orphan"); ok {
		t.Fatal("过期的 claim 不该留在 claims 里（应被 replay 清理）")
	}
	evs, err := b.TaskEvents("orphan")
	if err != nil {
		t.Fatalf("TaskEvents: %v", err)
	}
	if len(evs) == 0 {
		t.Fatal("TaskEvents 为空")
	}
	if last := evs[len(evs)-1]; last.Type != ledger.EvTaskLeaseExpired {
		t.Fatalf("末条事件 = %s, want %s —— 僵尸未被收敛", last.Type, ledger.EvTaskLeaseExpired)
	}
	// 事件里应能看出是"重启时发现已过期"，便于运维区分
	if reason, ok := evs[len(evs)-1].Payload["reason"]; !ok || reason != "lapsed_while_down" {
		t.Fatalf("expired 事件缺少 reason=lapsed_while_down（实得 %v）", evs[len(evs)-1].Payload)
	}
}
