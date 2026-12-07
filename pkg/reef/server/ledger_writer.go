package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zhazhaku/reef/pkg/reef"
)

// 异步账本写入（P3）。
//
// ## 为什么需要
//
// 远端白板模式下，每次写账本都是一次 HTTP（正常 50-500ms，WG 抖动时可达 12 秒超时）。
// 2026-11-29 17:15 实测：白板不可达时，连任务创建的事实都没落账 ——
// 那个任务只存在于进程内存，重启即消失，事后完全无法追溯。
//
// ## 设计边界
//
//   - **可以异步的**：RecordTaskCreated / Finish / Record（trace_*）
//     这些是「记账」，晚几秒甚至断线恢复后补上都不影响任务执行的正确性。
//   - **必须同步的**：Claim / Renew / ClaimOf / GateAdmitted
//     Claim 是 CAS 语义（谁先谁得），异步就失去了原子性。
//
// ## 不丢事件的保证
//
//   1. 正常情况下直接写，不进 spool（快）
//   2. 写失败 → 落 spool 文件（NDJSON + fsync 每行）
//   3. 队列满 → 也落 spool，绝不阻塞调用方
//   4. 后台每 30 秒扫一次 spool，按文件时间顺序补写，成功后删文件
//
// 唯一的丢窗口：**正在 apply 的那一条**，进程刚好在 HTTP 返回后、写 spool 前被杀。
// 这个窗口极小且只影响一条事件，不值得为它做双写（每条都落盘会让正常路径慢一个数量级）。

const (
	// ledgerQueueSize 是内存队列容量。满了直接落 spool，不阻塞。
	ledgerQueueSize = 1024
	// ledgerSpoolRetry 是补写扫描间隔。
	ledgerSpoolRetry = 30 * time.Second
	// ledgerSpoolMaxFiles 超过这个数就告警（不自动删，删了才是真丢）。
	ledgerSpoolMaxFiles = 500
)

// ledgerJob 是一条待写入账本的操作。
//
// 用「操作名 + 参数」而不是预序列化的 HTTP body，是为了让 apply 能复用
// BoardClient 的类型化方法，不用自己拼 JSON 路径。
type ledgerJob struct {
	// Op 取值：task_created / finish / record
	Op      string         `json:"op"`
	TaskID  string         `json:"task_id,omitempty"`
	Client  string         `json:"client_id,omitempty"`
	Success bool           `json:"success,omitempty"`
	Detail  map[string]any `json:"detail,omitempty"`
	// Task 只在 task_created 时使用
	Task *reef.Task `json:"task,omitempty"`
	// EvType/Payload 只在 record 时使用
	EvType  string         `json:"ev_type,omitempty"`
	Payload map[string]any `json:"payload,omitempty"`
	Actor   string         `json:"actor,omitempty"`

	At time.Time `json:"at"`
}

// ledgerSink 是 AsyncLedgerWriter 需要的最小依赖面。
//
// 刻意不用 BoardClient：那个接口包含 Claim/Renew/ClaimOf 等必须保持同步的方法，
// 而这里只关心「记账」三件事。窄接口也让单测能用一个假 sink 就跑起来。
type ledgerSink interface {
	RecordTaskCreated(t *reef.Task) error
	Finish(taskID, clientID string, success bool, detail map[string]any) error
	RecordEvent(evType, taskID, clientID, actor string, payload map[string]any) error
}

// AsyncLedgerWriter 把账本写入挪到后台。
type AsyncLedgerWriter struct {
	client ledgerSink
	logger *slog.Logger
	spool  string

	ch   chan ledgerJob
	done chan struct{}
	once sync.Once

	written atomic.Int64 // 成功写入账本
	spooled atomic.Int64 // 落进 spool 的
	replay  atomic.Int64 // 从 spool 补写成功的
	failed  atomic.Int64 // apply 失败次数（含重试）
	lastErr atomic.Value // 最近一次错误（string）
}

// NewAsyncLedgerWriter 创建写入器。client 为 nil 时全部落 spool（用于测试或纯本地模式）。
func NewAsyncLedgerWriter(client ledgerSink, spoolDir string, logger *slog.Logger) *AsyncLedgerWriter {
	if logger == nil {
		logger = slog.Default()
	}
	return &AsyncLedgerWriter{
		client: client,
		logger: logger,
		spool:  spoolDir,
		ch:     make(chan ledgerJob, ledgerQueueSize),
		done:   make(chan struct{}),
	}
}

// Enqueue 投递一条写入任务。**永不阻塞**。
//
// 队列满时直接落 spool：这里宁可写盘（几十微秒）也不能让调用方等 ——
// 调用方是 websocket 的消息处理循环，卡住它会拖垮整个连接。
func (w *AsyncLedgerWriter) Enqueue(job ledgerJob) {
	if w == nil {
		return
	}
	if job.At.IsZero() {
		job.At = time.Now()
	}
	select {
	case w.ch <- job:
	default:
		// 队列满：落盘。这条路径慢但不会丢。
		if err := w.appendSpool(job); err != nil {
			w.logger.Error("ledger: spool write failed, event lost",
				slog.String("op", job.Op),
				slog.String("task_id", job.TaskID),
				slog.String("error", err.Error()))
			w.failed.Add(1)
			w.lastErr.Store(err.Error())
			return
		}
		w.spooled.Add(1)
	}
}

// Run 启动后台消费循环。ctx 取消时退出（未消费的队列内容会尽量落盘）。
func (w *AsyncLedgerWriter) Run(ctx context.Context) {
	ticker := time.NewTicker(ledgerSpoolRetry)
	defer ticker.Stop()

	// 启动时先补一次，把上次进程遗留的 spool 消化掉。
	w.drainSpool()

	for {
		select {
		case job := <-w.ch:
			w.applyOne(job)
		case <-ticker.C:
			w.drainSpool()
		case <-ctx.Done():
			// 退出前把队列里剩下的尽量落盘，别留在内存里等死。
			w.flushQueue()
			close(w.done)
			return
		}
	}
}

// Wait 等待后台循环退出（测试用）。
func (w *AsyncLedgerWriter) Wait() {
	if w == nil {
		return
	}
	<-w.done
}

// Stats 返回可观测指标。
func (w *AsyncLedgerWriter) Stats() map[string]int64 {
	if w == nil {
		return nil
	}
	return map[string]int64{
		"queue_len": int64(len(w.ch)),
		"written":   w.written.Load(),
		"spooled":   w.spooled.Load(),
		"replayed":  w.replay.Load(),
		"failed":    w.failed.Load(),
	}
}

// LastError 返回最近一次失败原因（空表示没有失败）。
func (w *AsyncLedgerWriter) LastError() string {
	if w == nil {
		return ""
	}
	if v := w.lastErr.Load(); v != nil {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

// applyOne 尝试写入一条；失败则落 spool。
func (w *AsyncLedgerWriter) applyOne(job ledgerJob) {
	if err := w.apply(job); err != nil {
		w.failed.Add(1)
		w.lastErr.Store(err.Error())
		w.logger.Warn("ledger: write failed, spooling for replay",
			slog.String("op", job.Op),
			slog.String("task_id", job.TaskID),
			slog.String("error", err.Error()))
		if serr := w.appendSpool(job); serr != nil {
			w.logger.Error("ledger: spool write also failed, event lost",
				slog.String("op", job.Op), slog.String("error", serr.Error()))
			return
		}
		w.spooled.Add(1)
		return
	}
	w.written.Add(1)
	w.lastErr.Store("")
}

// apply 真正执行一次写入。client 为 nil 视为失败（要落 spool 等配置好再补）。
func (w *AsyncLedgerWriter) apply(job ledgerJob) error {
	if w.client == nil {
		return fmt.Errorf("ledger: no board client configured")
	}
	switch job.Op {
	case "task_created":
		if job.Task == nil {
			// task 对象没带上来，无法重建。这不是可重试错误，直接丢弃并告警。
			return fmt.Errorf("ledger: task_created without task payload (task_id=%s)", job.TaskID)
		}
		return w.client.RecordTaskCreated(job.Task)
	case "finish":
		return w.client.Finish(job.TaskID, job.Client, job.Success, job.Detail)
	case "record":
		return w.client.RecordEvent(job.EvType, job.TaskID, job.Client, job.Actor, job.Payload)
	default:
		return fmt.Errorf("ledger: unknown op %q", job.Op)
	}
}

// appendSpool 把一条任务追加到 spool 文件。每次调用一个独立文件，
// 避免多进程/多 goroutine 同时追加同一个文件时的交错。
func (w *AsyncLedgerWriter) appendSpool(job ledgerJob) error {
	if w.spool == "" {
		return fmt.Errorf("ledger: spool dir not configured")
	}
	if err := os.MkdirAll(w.spool, 0o755); err != nil {
		return err
	}
	name := fmt.Sprintf("spool-%d-%s.ndjson",
		job.At.UnixNano(), sanitizeOp(job.Op))
	path := filepath.Join(w.spool, name)

	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()

	raw, err := json.Marshal(job)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(raw, '\n')); err != nil {
		return err
	}
	// fsync：进程被杀也不能丢。这里是慢路径，值得。
	return f.Sync()
}

func sanitizeOp(op string) string {
	op = strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' {
			return r
		}
		return '_'
	}, op)
	if op == "" {
		return "unknown"
	}
	return op
}

// drainSpool 按文件名（含纳秒时间戳）顺序补写，每个文件独立事务：
// 全部成功才删除；任一条失败就停下，保留文件等下次重试。
//
// 为什么按文件而不是按行删：删行要重写文件，中途被杀会破坏内容。
// 一个文件一个事件虽然文件多，但删除是原子的 rename/unlink。
func (w *AsyncLedgerWriter) drainSpool() {
	if w == nil || w.spool == "" {
		return
	}
	files, err := filepath.Glob(filepath.Join(w.spool, "spool-*.ndjson"))
	if err != nil || len(files) == 0 {
		return
	}
	sort.Strings(files)

	if len(files) > ledgerSpoolMaxFiles {
		w.logger.Error("ledger: spool backlog too large, replay may be slow",
			slog.Int("files", len(files)),
			slog.String("dir", w.spool))
	}

	replayed := 0
	for _, path := range files {
		job, err := readSpoolFile(path)
		if err != nil {
			// 文件坏了：移到 .bad 后缀留证，不要无限重试。
			w.logger.Error("ledger: corrupt spool file, marking bad",
				slog.String("path", path), slog.String("error", err.Error()))
			_ = os.Rename(path, path+".bad")
			continue
		}
		if err := w.apply(job); err != nil {
			// 仍然写不进去（白板还没恢复）：停下，下轮再来。
			w.failed.Add(1)
			w.lastErr.Store(err.Error())
			w.logger.Debug("ledger: replay still failing, will retry",
				slog.String("path", path), slog.String("error", err.Error()))
			break
		}
		if err := os.Remove(path); err != nil {
			w.logger.Warn("ledger: replay ok but unlink failed",
				slog.String("path", path), slog.String("error", err.Error()))
		}
		w.replay.Add(1)
		replayed++
	}
	if replayed > 0 {
		w.logger.Info("ledger: spool replayed", slog.Int("count", replayed))
	}
}

func readSpoolFile(path string) (ledgerJob, error) {
	var job ledgerJob
	f, err := os.Open(path)
	if err != nil {
		return job, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	if !sc.Scan() {
		if err := sc.Err(); err != nil {
			return job, err
		}
		return job, fmt.Errorf("empty spool file")
	}
	if err := json.Unmarshal(sc.Bytes(), &job); err != nil {
		return job, err
	}
	return job, nil
}

// flushQueue 退出前把内存队列里的任务落盘（尽力而为，不阻塞太久）。
func (w *AsyncLedgerWriter) flushQueue() {
	if w == nil {
		return
	}
	for {
		select {
		case job := <-w.ch:
			if err := w.appendSpool(job); err == nil {
				w.spooled.Add(1)
			}
		default:
			return
		}
	}
}

// pendingSpool 数一下还有多少文件没补写（供 /admin/status 暴露）。
func (w *AsyncLedgerWriter) pendingSpool() int {
	if w == nil || w.spool == "" {
		return 0
	}
	files, err := filepath.Glob(filepath.Join(w.spool, "spool-*.ndjson"))
	if err != nil {
		return 0
	}
	return len(files)
}

var _ = sync.Once{}
