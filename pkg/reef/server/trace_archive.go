package server

// trace_archive.go — 把任务的会话文件归档成 zstd，并写一条 trace_archived 事件。
//
// 为什么需要：账本里 task_completed 只有结果摘要，没有过程。会话 jsonl 是唯一的
// 完整过程记录，而它会被清空（已真实发生两次：.reef/workspace/sessions 只剩 5 个
// 文件，而同尺寸的 home/sessions 有 840 个）。会话丢了就是永久丢，账本补不回来。
//
// 设计约束（与 d1 决策 P1-A 一致）：
//   - 同步在 task_completed 之后触发，但 **fail-open**：任何失败只记 WARN，
//     绝不改变 task_completed 的处理结果。
//   - **只读**会话文件：不删、不移、不改写原始 jsonl。
//   - **幂等**：archive/<task_id>.jsonl.zst 已存在即视为已归档；重复触发不覆盖
//     已有归档件，也不写第二条 trace_archived 事件。
//   - **未配置即禁用**：不设 REEF_TRACE_SESSION_DIRS 时整个功能不启用，
//     现有部署行为逐字节不变（与 board 的 "空目录 = 禁用" 约定一致）。
//
// 配置（环境变量）：
//
//	REEF_TRACE_SESSION_DIRS   会话根目录，冒号分隔；空 = 禁用
//	REEF_TRACE_ARCHIVE_DIR    归档输出目录；空 = 第一个 session dir 的同级 archive/
//	REEF_TRACE_MAX_AGE_HOURS  只扫 mtime 在 N 小时内的会话文件（默认 24）
//	REEF_TRACE_SWEEP_HOUR     每日 sweeper 的执行小时，本地时间（默认 3；负数 = 不启动）
//
// 关于"为什么不用 board 的 /record"：/record 只接受 flow_ 前缀（board_serve.go
// 的 handleRecord），而 trace_archived 是独立语义。这里沿用 board.Client 的
// 窄接口 + 各自的实现（本地调 Board.Record，远端 POST /record），并在
// board_serve 的白名单里加 trace_ 前缀 —— 与 11-21 加 flow_ 前缀同一手法。

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/zhazhaku/reef/pkg/reef/ledger"
)

const (
	envTraceSessionDirs = "REEF_TRACE_SESSION_DIRS"
	envTraceArchiveDir  = "REEF_TRACE_ARCHIVE_DIR"
	envTraceMaxAgeHrs   = "REEF_TRACE_MAX_AGE_HOURS"
	envTraceSweepHour   = "REEF_TRACE_SWEEP_HOUR"

	// traceEventSidecarSuffix 是归档件旁边的事件副本后缀。
	// 它不是第二真源：账本仍是权威，sidecar 只用于「账本暂时写不进时仍有索引」
	// 以及「判据脚本能在账本未更新时核对字段完整性」。
	traceEventSidecarSuffix = ".event.json"
)

// TraceArchiver 负责把一个 task 的会话文件归档。
//
// 零值不可用；用 NewTraceArchiver 构造。nil 值表示功能禁用，所有方法安全返回。
type TraceArchiver struct {
	sessionDirs []string
	archiveDir  string
	maxAge      time.Duration
	sweepHour   int
	logger      *slog.Logger
	board       traceArchiveBoard // 可为 nil：只落文件，不写事件

	mu       sync.Mutex // 串行化：避免同一 task 并发归档写出两个文件
	inflight sync.Map   // taskID -> struct{}，防同一进程内重复处理
	now      func() time.Time

	stopOnce sync.Once
	stopCh   chan struct{}
}

// traceArchiveBoard 是归档模块对白板的最小依赖。
//
// 用窄接口而不是直接用 BoardClient：BoardClient 是 10 个方法的契约，
// 归档只需要「写一条事件」和「查一条事件」，不应该为了这两件事去扩
// 那个已经被三处实现的接口。
type traceArchiveBoard interface {
	RecordTraceArchived(taskID, clientID string, payload map[string]any) error
	HasTraceArchived(taskID string) (bool, error)
}

// NewTraceArchiver 构造归档器。archiveDir 为空时返回 nil（禁用）。
func NewTraceArchiver(sessionDirs []string, archiveDir string, maxAge time.Duration, logger *slog.Logger, board traceArchiveBoard) *TraceArchiver {
	dirs := make([]string, 0, len(sessionDirs))
	for _, d := range sessionDirs {
		d = strings.TrimSpace(d)
		if d != "" {
			dirs = append(dirs, d)
		}
	}
	if len(dirs) == 0 || archiveDir == "" {
		return nil
	}
	if maxAge <= 0 {
		maxAge = 24 * time.Hour
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &TraceArchiver{
		sessionDirs: dirs,
		archiveDir:  archiveDir,
		maxAge:      maxAge,
		sweepHour:   3,
		logger:      logger,
		board:       board,
		now:         time.Now,
		stopCh:      make(chan struct{}),
	}
}

// NewTraceArchiverFromEnv 从环境变量构造。未配置返回 nil。
func NewTraceArchiverFromEnv(board traceArchiveBoard, logger *slog.Logger) *TraceArchiver {
	raw := os.Getenv(envTraceSessionDirs)
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	dirs := strings.Split(raw, ":")
	archiveDir := strings.TrimSpace(os.Getenv(envTraceArchiveDir))
	if archiveDir == "" && len(dirs) > 0 {
		archiveDir = filepath.Join(filepath.Dir(strings.TrimSpace(dirs[0])), "archive")
	}
	maxAge := 24 * time.Hour
	if v := strings.TrimSpace(os.Getenv(envTraceMaxAgeHrs)); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			maxAge = time.Duration(n) * time.Hour
		}
	}
	a := NewTraceArchiver(dirs, archiveDir, maxAge, logger, board)
	if a == nil {
		return nil
	}
	if v := strings.TrimSpace(os.Getenv(envTraceSweepHour)); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			a.sweepHour = n
		}
	}
	return a
}

// ArchiveDir 返回归档输出目录（空表示禁用）。
func (a *TraceArchiver) ArchiveDir() string {
	if a == nil {
		return ""
	}
	return a.archiveDir
}

// ArchivePath 返回某任务的归档件路径。
func (a *TraceArchiver) ArchivePath(taskID string) string {
	if a == nil {
		return ""
	}
	return filepath.Join(a.archiveDir, taskID+".jsonl.zst")
}

// ArchiveForTask 归档一个任务的会话文件。
//
// **fail-open**：任何失败都只记 WARN 并返回 nil —— 调用方在 task_completed 的
// 热路径上，归档坏了不能让任务完成失败。
func (a *TraceArchiver) ArchiveForTask(taskID, clientID string) error {
	if a == nil || strings.TrimSpace(taskID) == "" {
		return nil
	}
	if _, loaded := a.inflight.LoadOrStore(taskID, struct{}{}); loaded {
		return nil
	}
	defer a.inflight.Delete(taskID)

	if err := a.archive(taskID, clientID); err != nil {
		a.logger.Warn("trace archive: failed",
			slog.String("task_id", taskID),
			slog.String("client_id", clientID),
			slog.String("error", err.Error()))
	}
	return nil
}

// archive 是真正会返回错误的内核，便于单测断言。
func (a *TraceArchiver) archive(taskID, clientID string) error {
	a.mu.Lock()
	defer a.mu.Unlock()

	dst := a.ArchivePath(taskID)
	if fi, err := os.Stat(dst); err == nil && fi.Size() > 0 {
		// 已归档：不覆盖、不重复写事件。
		// 如果账本里还没有这条事件（上次写事件失败），用 sidecar 补一次。
		return a.ensureEvent(taskID, clientID, dst)
	}

	src, err := a.locateSession(taskID)
	if err != nil {
		return err
	}

	if err := os.MkdirAll(a.archiveDir, 0o755); err != nil {
		return fmt.Errorf("mkdir archive dir: %w", err)
	}

	srcSHA, srcBytes, arcSHA, arcBytes, err := compressFile(src, dst)
	if err != nil {
		return err
	}

	payload := map[string]any{
		"task_id":        taskID,
		"session_key":    strings.TrimSuffix(filepath.Base(src), ".jsonl"),
		"archive_path":   dst,
		"src_sha256":     srcSHA,
		"archive_sha256": arcSHA,
		"src_bytes":      srcBytes,
		"archive_bytes":  arcBytes,
		"archived_at":    a.now().UnixMilli(),
	}
	if err := a.writeSidecar(dst, payload); err != nil {
		// sidecar 失败不阻断：事件才是主索引。
		a.logger.Warn("trace archive: sidecar write failed",
			slog.String("task_id", taskID), slog.String("error", err.Error()))
	}
	return a.recordEvent(taskID, clientID, payload)
}

// ensureEvent 在归档件已存在时，确保事件至少被尝试写过一次。
func (a *TraceArchiver) ensureEvent(taskID, clientID, dst string) error {
	if a.board == nil {
		return nil
	}
	ok, err := a.board.HasTraceArchived(taskID)
	if err == nil && ok {
		return nil
	}
	payload, perr := a.readSidecar(dst)
	if perr != nil {
		// 没有 sidecar 就无法在不重算指纹的情况下补事件；
		// 重算要解压 20MB+，这里选择记 WARN 而不是阻塞。
		a.logger.Warn("trace archive: archive exists but no sidecar; skip event",
			slog.String("task_id", taskID), slog.String("error", perr.Error()))
		return nil
	}
	return a.recordEvent(taskID, clientID, payload)
}

func (a *TraceArchiver) recordEvent(taskID, clientID string, payload map[string]any) error {
	if a.board == nil {
		return nil
	}
	if err := a.board.RecordTraceArchived(taskID, clientID, payload); err != nil {
		return fmt.Errorf("record %s: %w", ledger.EvTraceArchived, err)
	}
	// 回读确认：远端白板模式下 HTTP 200 不代表落账（见 20261124 记录的坑 2）。
	if ok, err := a.board.HasTraceArchived(taskID); err == nil && !ok {
		return fmt.Errorf("record %s: not visible after write", ledger.EvTraceArchived)
	}
	return nil
}

func (a *TraceArchiver) writeSidecar(dst string, payload map[string]any) error {
	body := map[string]any{
		"version": 1,
		"type":    ledger.EvTraceArchived,
		"payload": payload,
	}
	b, err := json.MarshalIndent(body, "", "  ")
	if err != nil {
		return err
	}
	tmp := dst + traceEventSidecarSuffix + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, dst+traceEventSidecarSuffix)
}

func (a *TraceArchiver) readSidecar(dst string) (map[string]any, error) {
	b, err := os.ReadFile(dst + traceEventSidecarSuffix)
	if err != nil {
		return nil, err
	}
	var body struct {
		Payload map[string]any `json:"payload"`
	}
	if err := json.Unmarshal(b, &body); err != nil {
		return nil, err
	}
	if len(body.Payload) == 0 {
		return nil, fmt.Errorf("sidecar payload is empty")
	}
	return body.Payload, nil
}

// locateSession 在 sessionDirs 里找「内容含 taskID 且 mtime 在窗口内」的会话文件。
//
// 为什么用内容而不是文件名：会话文件名是 sk_v1_<hash>，与 task 无关；
// 而 task_id 会作为工具输出里的普通文本出现在 jsonl 中（实测 .reef 的会话
// 有 149 行命中）。取 mtime 最新的那个：一个任务通常只在一个会话里跑，
// 多个命中时最新的是最可能的那份。
func (a *TraceArchiver) locateSession(taskID string) (string, error) {
	needle := []byte(taskID)
	cutoff := a.now().Add(-a.maxAge)

	type cand struct {
		path string
		mod  time.Time
	}
	var cands []cand

	for _, dir := range a.sessionDirs {
		ents, err := os.ReadDir(dir)
		if err != nil {
			continue // 目录不存在/不可读：跳过，不算错误
		}
		for _, ent := range ents {
			if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".jsonl") {
				continue
			}
			info, err := ent.Info()
			if err != nil || info.ModTime().Before(cutoff) {
				continue
			}
			p := filepath.Join(dir, ent.Name())
			ok, err := fileContains(p, needle)
			if err != nil || !ok {
				continue
			}
			cands = append(cands, cand{p, info.ModTime()})
		}
	}

	if len(cands) == 0 {
		return "", fmt.Errorf("no session file references task %s within %s", taskID, a.maxAge)
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].mod.After(cands[j].mod) })
	if len(cands) > 1 {
		a.logger.Warn("trace archive: task appears in multiple sessions; using newest",
			slog.String("task_id", taskID),
			slog.Int("candidates", len(cands)),
			slog.String("chosen", cands[0].path))
	}
	return cands[0].path, nil
}

// fileContains 流式扫描文件是否包含 needle，避免把 50 MB 会话整个读进内存。
func fileContains(path string, needle []byte) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()

	const chunk = 256 * 1024
	buf := make([]byte, chunk)
	overlap := len(needle) - 1
	if overlap < 0 {
		overlap = 0
	}
	var tail []byte
	for {
		n, err := f.Read(buf)
		if n > 0 {
			window := buf[:n]
			if len(tail) > 0 {
				joined := make([]byte, 0, len(tail)+n)
				joined = append(joined, tail...)
				joined = append(joined, window...)
				window = joined
			}
			if bytes.Contains(window, needle) {
				return true, nil
			}
			if len(window) > overlap {
				tail = append(tail[:0], window[len(window)-overlap:]...)
			} else {
				tail = append(tail[:0], window...)
			}
		}
		if err == io.EOF {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
}

// compressFile 单次读取完成「算源哈希 + zstd 压缩 + 算压缩件哈希」。
// 返回 (srcSHA256, srcBytes, archiveSHA256, archiveBytes, err)。
func compressFile(src, dst string) (string, int64, string, int64, error) {
	in, err := os.Open(src)
	if err != nil {
		return "", 0, "", 0, fmt.Errorf("open session: %w", err)
	}
	defer in.Close()

	st, err := in.Stat()
	if err != nil {
		return "", 0, "", 0, fmt.Errorf("stat session: %w", err)
	}

	tmp, err := os.CreateTemp(filepath.Dir(dst), ".trace-archive-*.tmp")
	if err != nil {
		return "", 0, "", 0, fmt.Errorf("create temp: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	srcHasher := sha256.New()
	arcHasher := sha256.New()
	enc, err := zstd.NewWriter(io.MultiWriter(tmp, arcHasher), zstd.WithEncoderLevel(zstd.SpeedDefault))
	if err != nil {
		tmp.Close()
		return "", 0, "", 0, fmt.Errorf("zstd writer: %w", err)
	}
	if _, err := io.Copy(enc, io.TeeReader(in, srcHasher)); err != nil {
		enc.Close()
		tmp.Close()
		return "", 0, "", 0, fmt.Errorf("compress: %w", err)
	}
	if err := enc.Close(); err != nil {
		tmp.Close()
		return "", 0, "", 0, fmt.Errorf("zstd close: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return "", 0, "", 0, fmt.Errorf("fsync: %w", err)
	}
	arcBytes, err := tmp.Seek(0, io.SeekEnd)
	if err != nil {
		tmp.Close()
		return "", 0, "", 0, fmt.Errorf("seek: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", 0, "", 0, fmt.Errorf("close temp: %w", err)
	}
	// 原子改名：要么没有归档件，要么是完整的一份 —— 绝不留下半个。
	if err := os.Rename(tmpPath, dst); err != nil {
		return "", 0, "", 0, fmt.Errorf("rename archive: %w", err)
	}
	cleanup = false

	return hex.EncodeToString(srcHasher.Sum(nil)), st.Size(),
		hex.EncodeToString(arcHasher.Sum(nil)), arcBytes, nil
}

// ---------------------------------------------------------------------------
// Sweeper
// ---------------------------------------------------------------------------

// StartDailySweeper 启动每日补档循环（默认 03:00 本地时间）。
// sweepHour < 0 时不启动。返回后立即继续，不阻塞调用方。
func (a *TraceArchiver) StartDailySweeper() {
	if a == nil || a.sweepHour < 0 {
		return
	}
	go a.sweepLoop()
}

func (a *TraceArchiver) sweepLoop() {
	for {
		next := nextSweepTime(a.now(), a.sweepHour)
		timer := time.NewTimer(time.Until(next))
		select {
		case <-a.stopCh:
			timer.Stop()
			return
		case <-timer.C:
			a.SweepOnce()
		}
	}
}

// Stop 停止 sweeper（归档器本身无状态，停止后仍可手动 ArchiveForTask）。
func (a *TraceArchiver) Stop() {
	if a == nil {
		return
	}
	a.stopOnce.Do(func() { close(a.stopCh) })
}

func nextSweepTime(now time.Time, hour int) time.Time {
	y, m, d := now.Date()
	next := time.Date(y, m, d, hour, 0, 0, 0, now.Location())
	if !next.After(now) {
		next = next.Add(24 * time.Hour)
	}
	return next
}

// SweepOnce 扫一遍会话目录，把「出现过但没归档」的 task 补上。
//
// 它不读账本：sweeper 的目标是补漏，多归档几个未完成任务的代价是几 MB 磁盘，
// 漏归档的代价是永久丢失。这个方向性取舍写在这里，避免后来者改成"先查账本
// 再归档"——那会让账本不可达时 sweeper 完全失效。
func (a *TraceArchiver) SweepOnce() (int, error) {
	if a == nil {
		return 0, nil
	}
	ids := map[string]struct{}{}
	re := taskIDPattern
	cutoff := a.now().Add(-a.maxAge)

	for _, dir := range a.sessionDirs {
		ents, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, ent := range ents {
			if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".jsonl") {
				continue
			}
			info, err := ent.Info()
			if err != nil || info.ModTime().Before(cutoff) {
				continue
			}
			found, err := scanTaskIDs(filepath.Join(dir, ent.Name()), re)
			if err != nil {
				a.logger.Warn("trace sweep: scan failed",
					slog.String("file", ent.Name()), slog.String("error", err.Error()))
				continue
			}
			for _, id := range found {
				ids[id] = struct{}{}
			}
		}
	}

	recovered := 0
	for id := range ids {
		if _, err := os.Stat(a.ArchivePath(id)); err == nil {
			continue
		}
		if err := a.archive(id, ""); err != nil {
			a.logger.Warn("trace sweep: archive failed",
				slog.String("task_id", id), slog.String("error", err.Error()))
			continue
		}
		recovered++
	}
	if recovered > 0 {
		a.logger.Info("trace sweep: recovered tasks", slog.Int("count", recovered))
	}
	return recovered, nil
}

func scanTaskIDs(path string, re *regexp.Regexp) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	seen := map[string]struct{}{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024) // 单行可达数 MB
	for sc.Scan() {
		for _, m := range re.FindAllString(sc.Text(), -1) {
			seen[m] = struct{}{}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(seen))
	for id := range seen {
		out = append(out, id)
	}
	sort.Strings(out)
	return out, nil
}

// 会话里出现的 task id 形态：task-<n>-m<8 hex>（与账本一致）。
var taskIDPattern = regexp.MustCompile(`task-\d+-m[0-9a-z]{8}`)

// ---------------------------------------------------------------------------
// 白板侧的两种实现
// ---------------------------------------------------------------------------

// traceArchiveBoardFrom 把 BoardClient 收窄成归档需要的窄接口。
// 两种实现都满足时返回它；都不满足（理论上不会发生）时返回 nil，
// 归档退化为「只落文件、不写事件」。
func traceArchiveBoardFrom(b BoardClient) traceArchiveBoard {
	if tb, ok := b.(traceArchiveBoard); ok {
		return tb
	}
	return nil
}

// RecordTraceArchived 把归档事件写进本地账本。
func (b *Board) RecordTraceArchived(taskID, clientID string, payload map[string]any) error {
	_, err := b.Record(ledger.EvTraceArchived, taskID, clientID, "server", payload)
	return err
}

// HasTraceArchived 查本地账本里是否已有该任务的归档事件。
func (b *Board) HasTraceArchived(taskID string) (bool, error) {
	for _, ev := range b.ledger.Since(1) {
		if ev.Type == ledger.EvTraceArchived && ev.TaskID == taskID {
			return true, nil
		}
	}
	return false, nil
}

// RecordTraceArchived 把归档事件写到远端白板。
func (r *RemoteBoard) RecordTraceArchived(taskID, clientID string, payload map[string]any) error {
	body := map[string]any{
		"type":      ledger.EvTraceArchived,
		"task_id":   taskID,
		"client_id": clientID,
		"actor":     "server",
		"payload":   payload,
	}
	var out struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := r.postJSON("/api/v2/board/record", body, &out); err != nil {
		return err
	}
	if !out.OK {
		return fmt.Errorf("remote board rejected: %s", out.Error)
	}
	return nil
}

// HasTraceArchived 查远端白板里是否已有该任务的归档事件。
// 走带 task_id 的查询：该形态下 type 过滤才生效（无 task_id 时 type 被忽略）。
func (r *RemoteBoard) HasTraceArchived(taskID string) (bool, error) {
	var out struct {
		Events []struct {
			Type   string `json:"type"`
			TaskID string `json:"task_id"`
		} `json:"events"`
	}
	path := "/api/v2/board/events?task_id=" + urlQueryEscape(taskID) + "&type=" + ledger.EvTraceArchived + "&limit=10"
	if err := r.getJSON(path, &out); err != nil {
		return false, err
	}
	return len(out.Events) > 0, nil
}

func urlQueryEscape(s string) string {
	// 任务 id 只含 [A-Za-z0-9_-]，不需要完整转义；这里做最小实现避免多引一个包。
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteString(fmt.Sprintf("%%%02X", r))
		}
	}
	return b.String()
}
