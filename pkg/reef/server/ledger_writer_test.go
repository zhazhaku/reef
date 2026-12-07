package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhazhaku/reef/pkg/reef"
)

// P3 异步账本写入的单测。
//
// 要验证的核心命题：**白板写不进去时事件不会丢，恢复后能补上**。
//
// 背景（2026-11-29 17:15 CST 实测）：白板不可达期间提交的两个任务，
// 在账本里一条记录都没有 —— 它们只存在于进程内存，重启即消失。
// 这正是本文件要锁住的行为。

// fakeSink 是可编程的 ledgerSink。
type fakeSink struct {
	mu        sync.Mutex
	failTimes int          // 还需要失败几次；0 表示成功
	err       error        // 失败时返回的错误
	records   []ledgerJob  // 成功写入的记录（重放顺序可见）
	calls     atomic.Int64 // 总调用次数
}

func (f *fakeSink) RecordTaskCreated(t *reef.Task) error {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failTimes > 0 {
		f.failTimes--
		if f.err == nil {
			return errors.New("board unreachable: dial tcp 10.8.0.1:18080: i/o timeout")
		}
		return f.err
	}
	tid := ""
	if t != nil {
		tid = t.ID
	}
	f.records = append(f.records, ledgerJob{Op: "task_created", TaskID: tid})
	return nil
}

func (f *fakeSink) Finish(taskID, clientID string, success bool, detail map[string]any) error {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failTimes > 0 {
		f.failTimes--
		if f.err == nil {
			return errors.New("board unreachable: dial tcp 10.8.0.1:18080: i/o timeout")
		}
		return f.err
	}
	f.records = append(f.records, ledgerJob{Op: "finish", TaskID: taskID, Client: clientID, Success: success})
	return nil
}

func (f *fakeSink) RecordEvent(evType, taskID, clientID, actor string, payload map[string]any) error {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failTimes > 0 {
		f.failTimes--
		if f.err == nil {
			return errors.New("board unreachable: dial tcp 10.8.0.1:18080: i/o timeout")
		}
		return f.err
	}
	f.records = append(f.records, ledgerJob{Op: "record", EvType: evType, TaskID: taskID})
	return nil
}

func (f *fakeSink) got() []ledgerJob {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]ledgerJob, len(f.records))
	copy(out, f.records)
	return out
}

// runWriter 起一个后台 writer，测试结束时确保退出。
func runWriter(t *testing.T, w *AsyncLedgerWriter) context.CancelFunc {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		w.Run(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Logf("writer 未在 3 秒内退出（可能卡在 flushQueue）")
		}
	})
	return cancel
}

func waitLedger(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("等待超时: %s", what)
}

// L1：白板正常 → 直接写入，不产生 spool 文件。
func TestLedgerWriter_HappyPathNoSpool(t *testing.T) {
	dir := t.TempDir()
	sink := &fakeSink{}
	w := NewAsyncLedgerWriter(sink, dir, nilLogger)
	runWriter(t, w)

	for i := 0; i < 5; i++ {
		w.Enqueue(ledgerJob{Op: "finish", TaskID: "t1", Client: "c1", Success: true})
	}

	waitLedger(t, "5 条都写入", func() bool { return w.written.Load() == 5 })

	if got := w.spooled.Load(); got != 0 {
		t.Fatalf("L1 FAIL: 正常路径不该产生 spool，实际 spooled=%d", got)
	}
	if n := w.pendingSpool(); n != 0 {
		t.Fatalf("L1 FAIL: spool 目录应空，实际 %d 个文件", n)
	}
	if len(sink.got()) != 5 {
		t.Fatalf("L1 FAIL: sink 收到 %d 条，期望 5", len(sink.got()))
	}
}

// L2：白板不可达 → 事件落 spool，不丢。
func TestLedgerWriter_UnreachableSpoolsEvent(t *testing.T) {
	dir := t.TempDir()
	sink := &fakeSink{failTimes: 1000} // 一直失败
	w := NewAsyncLedgerWriter(sink, dir, nilLogger)
	runWriter(t, w)

	w.Enqueue(ledgerJob{Op: "task_created", TaskID: "t-lost", Task: &reef.Task{ID: "t-lost"}})

	waitLedger(t, "落 spool", func() bool { return w.spooled.Load() == 1 && w.pendingSpool() == 1 })

	if got := w.spooled.Load(); got != 1 {
		t.Fatalf("L2 FAIL: spooled=%d，期望 1", got)
	}

	// 检查文件内容可读且 op 正确
	files, _ := filepath.Glob(filepath.Join(dir, "spool-*.ndjson"))
	if len(files) != 1 {
		t.Fatalf("L2 FAIL: 期望 1 个 spool 文件，实际 %d", len(files))
	}
	job, err := readSpoolFile(files[0])
	if err != nil {
		t.Fatalf("L2 FAIL: spool 文件读不回来: %v", err)
	}
	if job.Op != "task_created" || job.TaskID != "t-lost" {
		t.Fatalf("L2 FAIL: spool 内容不对: %+v", job)
	}
	if job.Task == nil || job.Task.ID != "t-lost" {
		t.Fatalf("L2 FAIL: task 对象没被序列化进 spool（重放时无法重建）")
	}
}

// L3：白板恢复 → 补写成功、文件被删除、事件确实到了 sink。
//
// 这是整个 P3 的核心判据：断线期间的事件在恢复后能补上。
func TestLedgerWriter_ReplayAfterRecovery(t *testing.T) {
	dir := t.TempDir()

	// 阶段一：造 3 个 spool 文件（模拟断线期间）
	sink := &fakeSink{failTimes: 1000}
	w := NewAsyncLedgerWriter(sink, dir, nilLogger)
	for i := 0; i < 3; i++ {
		if err := w.appendSpool(ledgerJob{
			Op: "finish", TaskID: "t" + string(rune('a'+i)), Client: "c1", Success: true,
			At: time.Now().Add(time.Duration(i) * time.Millisecond),
		}); err != nil {
			t.Fatalf("造 spool 失败: %v", err)
		}
	}
	if n := w.pendingSpool(); n != 3 {
		t.Fatalf("L3 前置条件不成立: spool 文件 %d 个，期望 3", n)
	}

	// 阶段二：白板恢复，新 writer 启动时会 drainSpool
	healthy := &fakeSink{}
	w2 := NewAsyncLedgerWriter(healthy, dir, nilLogger)
	runWriter(t, w2)

	waitLedger(t, "补写完成", func() bool { return w2.pendingSpool() == 0 })

	if got := w2.replay.Load(); got != 3 {
		t.Fatalf("L3 FAIL: replay=%d，期望 3", got)
	}
	recs := healthy.got()
	if len(recs) != 3 {
		t.Fatalf("L3 FAIL: sink 收到 %d 条，期望 3", len(recs))
	}
	// 顺序必须按 At 升序（文件名含纳秒时间戳，sort.Strings 保证）
	want := []string{"ta", "tb", "tc"}
	for i, r := range recs {
		if r.TaskID != want[i] {
			t.Fatalf("L3 FAIL: 第 %d 条是 %s，期望 %s（补写顺序错了）", i, r.TaskID, want[i])
		}
	}
}

// L4：sink 反复失败时，spool 应保留、不被误删。
func TestLedgerWriter_KeepsSpoolWhenStillFailing(t *testing.T) {
	dir := t.TempDir()
	sink := &fakeSink{failTimes: 1000}
	w := NewAsyncLedgerWriter(sink, dir, nilLogger)

	if err := w.appendSpool(ledgerJob{Op: "finish", TaskID: "t1", At: time.Now()}); err != nil {
		t.Fatalf("造 spool 失败: %v", err)
	}

	w.drainSpool() // 白板还没恢复

	if n := w.pendingSpool(); n != 1 {
		t.Fatalf("L4 FAIL: 补写失败时不该删文件，实际剩 %d 个", n)
	}
}

// L5：spool 文件损坏 → 标 .bad 留证，不无限重试。
func TestLedgerWriter_CorruptSpoolMarkedBad(t *testing.T) {
	dir := t.TempDir()
	sink := &fakeSink{}
	w := NewAsyncLedgerWriter(sink, dir, nilLogger)

	bad := filepath.Join(dir, "spool-123-broken.ndjson")
	if err := os.WriteFile(bad, []byte("{not valid json\n"), 0o644); err != nil {
		t.Fatalf("写坏文件失败: %v", err)
	}

	w.drainSpool()

	if _, err := os.Stat(bad); !os.IsNotExist(err) {
		t.Fatalf("L5 FAIL: 坏文件应被改名，实际还在")
	}
	if _, err := os.Stat(bad + ".bad"); err != nil {
		t.Fatalf("L5 FAIL: 应留下 .bad 作为证据: %v", err)
	}
}

// L6：Enqueue 永不阻塞 —— 队列满时落 spool 而不是卡住调用方。
//
// 这是设计要求里最硬的一条：调用方是 websocket 消息循环。
//
// 注意：writer 不启动（没有消费者），所以队列一定会满。
func TestLedgerWriter_EnqueueNeverBlocks(t *testing.T) {
	dir := t.TempDir()
	sink := &fakeSink{}
	w := NewAsyncLedgerWriter(sink, dir, nilLogger)
	// 刻意不 Run()：队列无人消费

	done := make(chan struct{})
	go func() {
		defer close(done)
		// 投 3 倍容量，必然溢出
		for i := 0; i < ledgerQueueSize*3; i++ {
			w.Enqueue(ledgerJob{Op: "record", EvType: "trace_x", TaskID: "t1", At: time.Now()})
		}
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("L6 FAIL: Enqueue 阻塞了（队列满时应该落 spool 而不是等）")
	}

	spooled := w.spooled.Load()
	if spooled == 0 {
		t.Fatalf("L6 FAIL: 溢出的事件应落 spool，实际 spooled=0")
	}
	// 队列容量 1024，投了 3072 条，至少 2048 条该落盘
	if spooled < int64(ledgerQueueSize*2) {
		t.Fatalf("L6 FAIL: spooled=%d，期望至少 %d", spooled, ledgerQueueSize*2)
	}
	if n := w.pendingSpool(); n < ledgerQueueSize*2 {
		t.Fatalf("L6 FAIL: spool 文件数 %d，期望至少 %d", n, ledgerQueueSize*2)
	}
}

// L7：ctx 取消时，内存队列里剩下的要落盘，不能直接丢。
func TestLedgerWriter_FlushQueueOnShutdown(t *testing.T) {
	dir := t.TempDir()
	sink := &fakeSink{failTimes: 1000} // 让所有写入都失败，逼它进 spool
	w := NewAsyncLedgerWriter(sink, dir, nilLogger)

	// 塞 10 条但不启动 Run，然后手动 flushQueue 模拟退出路径
	for i := 0; i < 10; i++ {
		w.Enqueue(ledgerJob{Op: "finish", TaskID: "t1", At: time.Now()})
	}
	before := w.pendingSpool()
	w.flushQueue()
	after := w.pendingSpool()

	if after <= before {
		t.Fatalf("L7 FAIL: flushQueue 前 %d 个文件，后 %d 个 —— 队列里的没落盘", before, after)
	}
}

// L8：nil writer 不 panic（server 可能在未配置白板时也有调用路径）。
func TestLedgerWriter_NilSafe(t *testing.T) {
	var w *AsyncLedgerWriter
	w.Enqueue(ledgerJob{Op: "finish", TaskID: "t1"})
	if s := w.Stats(); s != nil {
		t.Fatalf("L8 FAIL: nil writer 的 Stats 应返回 nil，实际 %v", s)
	}
	if e := w.LastError(); e != "" {
		t.Fatalf("L8 FAIL: nil writer 的 LastError 应为空，实际 %q", e)
	}
	w.drainSpool()
	w.flushQueue()
}
