package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// countLedgerLines 数账本目录下所有 .jsonl 的行数（Board 用日期分片）。
func countLedgerLines(t *testing.T, dir string) int {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read ledger dir: %v", err)
	}
	n := 0
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatalf("read %s: %v", e.Name(), err)
		}
		n += strings.Count(string(data), "\n")
	}
	return n
}

// TestLeaseLogGapThrottlesRenewals 是本次 OOM 修复的回归测试。
//
// 背景：心跳驱动的续约曾经每次都 Append 一条 task_lease_renewed，
// 7 个活跃任务 × 每 20 秒一次 = 31,319 行/天，占账本 99.96%，
// 账本 8.8MB/天 → RSS 放大 ~11 倍 → Oracle 952MB 机器被 OOM kill。
//
// 断言：55 次续约只落 1 条账本（首次），但内存里的 lease 仍然被延长。
// 若有人把节流去掉，这个测试立刻失败。
func TestLeaseLogGapThrottlesRenewals(t *testing.T) {
	dir := t.TempDir()
	b, err := NewBoard(BoardOptions{Dir: dir, LeaseTTL: 15 * time.Minute})
	if err != nil {
		t.Fatalf("NewBoard: %v", err)
	}
	defer b.Close()

	if ok, _, err := b.Claim("hb", "worker", 0); !ok {
		t.Fatalf("claim failed: %v", err)
	}
	before := countLedgerLines(t, dir)

	// 模拟 55 次心跳续约（时间不前进，全部落在同一个 gap 窗口内）。
	for i := 0; i < 55; i++ {
		ok, err := b.Renew("hb", "worker")
		if err != nil || !ok {
			t.Fatalf("renew %d: ok=%v err=%v", i, ok, err)
		}
	}
	after := countLedgerLines(t, dir)

	if got := after - before; got != 1 {
		t.Fatalf("55 次心跳续约写了 %d 条账本，want 1（节流未生效，账本会被心跳淹没）", got)
	}

	c, alive := b.ClaimOf("hb")
	if !alive {
		t.Fatal("claim 在续约后消失了")
	}
	if c.LeaseUntil <= 0 {
		t.Fatalf("内存中的 lease_until 未延长: %d", c.LeaseUntil)
	}
}

// TestLeaseLogGapLegacyMode 保证逃生阀存在：LeaseLogGap=-1 时恢复旧行为
// （每次续约都落账本），便于排查「租约状态在账本里看不到」的问题。
func TestLeaseLogGapLegacyMode(t *testing.T) {
	dir := t.TempDir()
	b, err := NewBoard(BoardOptions{
		Dir:         dir,
		LeaseTTL:    15 * time.Minute,
		LeaseLogGap: -1, // 关掉节流
	})
	if err != nil {
		t.Fatalf("NewBoard: %v", err)
	}
	defer b.Close()

	if ok, _, _ := b.Claim("lg", "worker", 0); !ok {
		t.Fatal("claim failed")
	}
	before := countLedgerLines(t, dir)
	for i := 0; i < 3; i++ {
		if ok, err := b.Renew("lg", "worker"); err != nil || !ok {
			t.Fatalf("renew %d: ok=%v err=%v", i, ok, err)
		}
	}
	after := countLedgerLines(t, dir)

	if got := after - before; got != 3 {
		t.Fatalf("legacy 模式 3 次续约写了 %d 条账本，want 3", got)
	}
}

// TestLeaseLogGapDefaultIsTTLThird 确认默认值口径：不能用 0（0 在
// BoardOptions 里表示「用默认值」），默认应为 LeaseTTL/3 = 5 分钟。
func TestLeaseLogGapDefaultIsTTLThird(t *testing.T) {
	b, err := NewBoard(BoardOptions{Dir: t.TempDir(), LeaseTTL: 15 * time.Minute})
	if err != nil {
		t.Fatalf("NewBoard: %v", err)
	}
	defer b.Close()

	if want := 5 * time.Minute; b.leaseLogGap != want {
		t.Fatalf("默认 leaseLogGap = %v, want %v", b.leaseLogGap, want)
	}
	// 必须小于 TTL 的一半，否则重启后 replay 的 lease 可能已经过期。
	if b.leaseLogGap*2 >= b.leaseTTL {
		t.Fatalf("leaseLogGap=%v 相对 TTL=%v 过大，重启后租约会误判过期", b.leaseLogGap, b.leaseTTL)
	}
}
