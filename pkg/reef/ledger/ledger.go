// Package ledger implements an append-only, tamper-evident event log for the
// Reef task board.
//
// Design constraints (deliberate):
//
//   - Append-only. No event is ever deleted or rewritten. There is no Update
//     and no Delete method on purpose.
//   - Tamper-EVIDENT, not tamper-proof. Every event carries a hash chained to
//     its predecessor, so any retroactive edit breaks Verify(). It cannot stop
//     someone with the same uid from editing the file; it only makes the edit
//     detectable.
//   - Per-day files (ledger-YYYY-MM-DD.jsonl) so a single file never grows
//     unbounded and old days can be archived independently.
//   - Zero dependencies outside the standard library.
//
// The ledger stores *what happened*, never a derived state. Task state is
// computed by replaying events, which is what makes "who owns task X right
// now" answerable from the log alone rather than from a mutable field.
package ledger

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Event types. Kept as plain strings so unknown types from newer writers are
// preserved by older readers rather than rejected.
const (
	EvTaskCreated       = "task_created"
	EvTaskDispatched    = "task_dispatched"
	EvTaskClaimed       = "task_claimed"
	EvTaskClaimRejected = "task_claim_rejected"
	EvTaskLeaseRenewed  = "task_lease_renewed"
	EvTaskLeaseExpired  = "task_lease_expired"
	EvTaskProgress      = "task_progress"
	EvTaskCompleted     = "task_completed"
	// EvTraceArchived 记录「某任务的会话文件已归档」。
	// 与 task_completed 分开：完成是事实，归档是可恢复性证据。
	EvTraceArchived = "trace_archived"
	EvTaskFailed    = "task_failed"
	EvTaskCancelled = "task_cancelled"
	// EvTaskReassigned 记录「同一个 taskID 换了执行者」。
	// 与 task_claimed 的区别：claimed 是客户端主动抢（CAS 竞争），
	// reassigned 是人在暂停后强制指派，不走 CAS，attempt 直接 +1。
	EvTaskReassigned    = "task_reassigned"
	EvTaskPaused        = "task_paused"
	EvTaskResumed       = "task_resumed"
	EvTaskBlocked       = "task_blocked"
	EvHumanDecisionReq  = "human_decision_required"
	EvHumanDecisionMade = "human_decision_made"
	// EvTaskGateApproval 记录人类对某任务门控的审批。
	// payload: {by, script, script_md5, note}
	EvTaskGateApproval = "task_gate_approval"
	// EvTaskGateResult 记录一次 gate 执行结果。
	// payload: {client_id, ok, failed_ids, output_tail}
	EvTaskGateResult = "task_gate_result"
	// EvTaskNoGate 表示该任务未声明门控（留痕，可审计「哪些活儿没门」）。
	// payload: {reason}
	EvTaskNoGate  = "task_no_gate"
	EvGateVerdict = "gate_verdict"
	// EvAgentAnnounced 记录一个 server agent 的静态信息（名字/地址/实测能力）。
	// 只在静态信息变化时写入 —— 同一 agent 重启但信息没变，不产生新事件。
	EvAgentAnnounced = "agent_announced"
	// EvAgentRetired 记录 agent 主动退出。
	EvAgentRetired = "agent_retired"
	// EvTaskBudgetWarning 是 95% 预算预警。只留痕，不停任务。
	// payload: {budget, used, percent}
	EvTaskBudgetWarning = "task_budget_warning"
	// EvTaskBudgetExceeded 是 100% 熔断。
	// payload: {budget, used, rounds, reason:"tokens|rounds"}
	EvTaskBudgetExceeded = "task_budget_exceeded"
	// EvTaskBudgetUpdated 记录「谁把预算改成了多少」。
	// 没有这条事件就回答不了"谁把预算从 50 万改到 200 万"。
	// payload: {budget, by, note}
	EvTaskBudgetUpdated = "task_budget_updated"

	// ---- P2-C：dreaming 闭环 ----
	//
	// dreams 是 reflector 自动产出的学习条目（memory/dreams/YYYYMMDD.md），
	// 但它们只是「候选」—— 要不要变成长期规则、要不要变成任务，
	// 必须经过人裁决。这条事件就是裁决的落账点。
	//
	// 为什么需要它（m2 §6.2 第 5 项）：没有裁决记录，dreams 就只是一堆
	// 越积越多的文本，既不知道哪些被采纳过，也无法回答
	// 「这条 lesson 是第几次被提出来」。有了 decided 事件，
	// 每条 dream 的处置（accept/reject/defer）都变成可查事实。
	//
	// 与 task_gate_approval 的区别：那是「任务能不能开工」，
	// 这是「学到的这条东西要不要当真」。前者拦执行，后者定认知。
	EvDreamNoteDecided = "dream_note_decided"
)

// Event is one immutable record in the log.
type Event struct {
	Seq      int64          `json:"seq"`
	Ts       int64          `json:"ts"` // unix milliseconds
	Type     string         `json:"type"`
	TaskID   string         `json:"task_id,omitempty"`
	ClientID string         `json:"client_id,omitempty"`
	Actor    string         `json:"actor,omitempty"` // "server" | client id | "human"
	Payload  map[string]any `json:"payload,omitempty"`
	Prev     string         `json:"prev"`
	Hash     string         `json:"hash"`
}

// VerifyResult reports the outcome of a chain check.
type VerifyResult struct {
	OK       bool     `json:"ok"`
	Checked  int      `json:"checked"`
	Errors   []string `json:"errors,omitempty"`
	FirstSeq int64    `json:"first_seq"`
	LastSeq  int64    `json:"last_seq"`
	// TipHash is the hash of the last event in the ledger — the head of the
	// hash chain. The UI shows its first 8 chars as a cheap "am I looking at
	// the same ledger as everyone else" fingerprint.
	//
	// It must be present even on an empty ledger (empty string), because the
	// board UI calls .slice() on it unconditionally; omitting the field makes
	// the whole view crash to a blank page.
	TipHash string `json:"tip_hash"`
}

// Options configures a Ledger.
type Options struct {
	// MaxMemory caps how many recent events are kept in RAM for fast reads.
	// Older events are still on disk and readable via ReadRange. Default 20000.
	MaxMemory int
	// Now is overridable for tests. Defaults to time.Now.
	Now func() time.Time
}

// Ledger is a concurrency-safe append-only event log.
type Ledger struct {
	mu       sync.RWMutex
	dir      string
	seq      int64
	lastHash string
	dayFile  string // current day's path
	f        *os.File
	mem      []Event // ring of recent events
	maxMem   int
	now      func() time.Time
}

// Open loads (or creates) a ledger rooted at dir.
//
// It replays every existing file in date order to recover the sequence number
// and the tip hash, which is what allows the chain to continue correctly
// across restarts.
func Open(dir string, opts Options) (*Ledger, error) {
	if dir == "" {
		return nil, errors.New("ledger: dir is required")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("ledger: mkdir %s: %w", dir, err)
	}
	l := &Ledger{
		dir:    dir,
		maxMem: opts.MaxMemory,
		now:    opts.Now,
	}
	if l.maxMem <= 0 {
		l.maxMem = 20000
	}
	if l.now == nil {
		l.now = time.Now
	}
	if err := l.replay(); err != nil {
		return nil, err
	}
	if err := l.openToday(); err != nil {
		return nil, err
	}
	return l, nil
}

// replay scans all existing day files, recovering seq + tip hash and loading
// the most recent maxMem events into memory.
func (l *Ledger) replay() error {
	files, err := l.dayFiles()
	if err != nil {
		return err
	}
	for _, path := range files {
		f, err := os.Open(path)
		if err != nil {
			return fmt.Errorf("ledger: open %s: %w", path, err)
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			var ev Event
			if err := json.Unmarshal([]byte(line), &ev); err != nil {
				// A corrupt line must not silently truncate the log; surface it.
				f.Close()
				return fmt.Errorf("ledger: corrupt line in %s: %w", filepath.Base(path), err)
			}
			if ev.Seq > l.seq {
				l.seq = ev.Seq
			}
			l.lastHash = ev.Hash
			l.mem = append(l.mem, ev)
		}
		scanErr := sc.Err()
		f.Close()
		if scanErr != nil {
			return fmt.Errorf("ledger: scan %s: %w", path, scanErr)
		}
	}
	if len(l.mem) > l.maxMem {
		l.mem = l.mem[len(l.mem)-l.maxMem:]
	}
	return nil
}

// dayFiles returns all ledger-*.jsonl paths sorted ascending by date.
func (l *Ledger) dayFiles() ([]string, error) {
	matches, err := filepath.Glob(filepath.Join(l.dir, "ledger-*.jsonl"))
	if err != nil {
		return nil, err
	}
	sort.Strings(matches) // ledger-YYYY-MM-DD sorts lexicographically = chronologically
	return matches, nil
}

func (l *Ledger) dayPath(t time.Time) string {
	return filepath.Join(l.dir, "ledger-"+t.Format("2006-01-02")+".jsonl")
}

// openToday opens (creating if needed) the file for the current day.
func (l *Ledger) openToday() error {
	p := l.dayPath(l.now())
	if l.f != nil && l.dayFile == p {
		return nil
	}
	if l.f != nil {
		_ = l.f.Close()
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("ledger: open day file %s: %w", p, err)
	}
	l.f = f
	l.dayFile = p
	return nil
}

// Append adds one event. Seq, Ts, Prev and Hash are filled in by the ledger;
// any caller-supplied values for those fields are overwritten.
func (l *Ledger) Append(ev Event) (Event, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	// Roll over to a new day file if the date changed since last write.
	if err := l.openToday(); err != nil {
		return Event{}, err
	}

	l.seq++
	ev.Seq = l.seq
	ev.Ts = now.UnixMilli()
	ev.Prev = l.lastHash
	ev.Hash = hashEvent(ev)

	raw, err := json.Marshal(ev)
	if err != nil {
		return Event{}, fmt.Errorf("ledger: marshal: %w", err)
	}
	raw = append(raw, '\n')
	if _, err := l.f.Write(raw); err != nil {
		return Event{}, fmt.Errorf("ledger: write: %w", err)
	}
	// fsync so an event survives a process kill right after Append returns.
	// This is the difference between "the log is the source of truth" and
	// "the log is a best-effort cache of the truth".
	if err := l.f.Sync(); err != nil {
		return Event{}, fmt.Errorf("ledger: sync: %w", err)
	}

	l.lastHash = ev.Hash
	l.mem = append(l.mem, ev)
	if len(l.mem) > l.maxMem {
		l.mem = l.mem[len(l.mem)-l.maxMem:]
	}
	return ev, nil
}

// Since returns in-memory events with Seq > fromSeq, oldest first.
// Returns an empty slice (not nil) when nothing matches.
func (l *Ledger) Since(fromSeq int64) []Event {
	l.mu.RLock()
	defer l.mu.RUnlock()
	out := make([]Event, 0, 16)
	for _, ev := range l.mem {
		if ev.Seq > fromSeq {
			out = append(out, ev)
		}
	}
	return out
}

// ReadRange reads events with fromSeq < Seq <= toSeq by walking the day files
// on disk. Use this for history older than the in-memory window.
func (l *Ledger) ReadRange(fromSeq, toSeq int64) ([]Event, error) {
	l.mu.RLock()
	files, err := l.dayFiles()
	l.mu.RUnlock()
	if err != nil {
		return nil, err
	}
	out := make([]Event, 0, 64)
	for _, path := range files {
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			var ev Event
			if err := json.Unmarshal([]byte(line), &ev); err != nil {
				f.Close()
				return nil, err
			}
			if ev.Seq > fromSeq && (toSeq <= 0 || ev.Seq <= toSeq) {
				out = append(out, ev)
			}
		}
		scanErr := sc.Err()
		f.Close()
		if scanErr != nil {
			return nil, scanErr
		}
	}
	return out, nil
}

// Verify walks the whole log and checks that every event's stored hash matches
// its recomputed hash and that each Prev points at its predecessor.
//
// This is the only defence the system has against retroactive edits, so it is
// cheap enough to be worth running on demand and at startup.
func (l *Ledger) Verify() (VerifyResult, error) {
	l.mu.RLock()
	files, err := l.dayFiles()
	l.mu.RUnlock()
	if err != nil {
		return VerifyResult{}, err
	}

	res := VerifyResult{OK: true}
	var (
		wantPrev = "" // genesis prev is the empty string
		first    = true
	)
	for _, path := range files {
		f, err := os.Open(path)
		if err != nil {
			return res, err
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			var ev Event
			if err := json.Unmarshal([]byte(line), &ev); err != nil {
				res.OK = false
				res.Errors = append(res.Errors, fmt.Sprintf("%s: unparsable line: %v", filepath.Base(path), err))
				continue
			}
			res.Checked++
			if first {
				res.FirstSeq = ev.Seq
				first = false
			}
			res.LastSeq = ev.Seq

			// Seq must increase by exactly 1.
			if ev.Seq != int64(res.Checked) {
				res.OK = false
				res.Errors = append(res.Errors, fmt.Sprintf("seq gap: expected %d got %d", res.Checked, ev.Seq))
			}
			// Prev must point at the previous event's hash.
			if ev.Prev != wantPrev {
				res.OK = false
				res.Errors = append(res.Errors, fmt.Sprintf("seq %d: prev mismatch (want %q got %q)", ev.Seq, wantPrev, ev.Prev))
			}
			// Hash must recompute to the stored value.
			expect := hashEvent(ev)
			if ev.Hash != expect {
				res.OK = false
				res.Errors = append(res.Errors, fmt.Sprintf("seq %d: hash mismatch (stored %s recomputed %s)", ev.Seq, ev.Hash, expect))
			}
			wantPrev = ev.Hash
		}
		scanErr := sc.Err()
		f.Close()
		if scanErr != nil {
			return res, scanErr
		}
	}
	if len(res.Errors) > 20 {
		res.Errors = append(res.Errors[:20], fmt.Sprintf("... and %d more", len(res.Errors)-20))
	}
	// wantPrev is the chain head after the loop: genesis "" on an empty ledger,
	// otherwise the hash of the last event.
	res.TipHash = wantPrev
	return res, nil
}

// Tip returns the current sequence number and tip hash.
func (l *Ledger) Tip() (int64, string) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.seq, l.lastHash
}

// Dir returns the ledger directory.
func (l *Ledger) Dir() string { return l.dir }

// Close flushes and closes the current day file.
func (l *Ledger) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return nil
	}
	err := l.f.Close()
	l.f = nil
	return err
}

// RewriteResult 描述一次链重建的结果。
type RewriteResult struct {
	Events      int    `json:"events"`
	FilesBefore int    `json:"files_before"`
	OldFirstSeq int64  `json:"old_first_seq"`
	OldLastSeq  int64  `json:"old_last_seq"`
	NewLastSeq  int64  `json:"new_last_seq"`
	OldTip      string `json:"old_tip"`
	NewTip      string `json:"new_tip"`
}

// RewriteChain 重新编号 seq（1..N）并重算 prev/hash 链，再按事件时间重写分片。
//
// 使用场景：账本被外部工具「按类型过滤」瘦身后（保留业务事件、删掉心跳），
// 原 seq 与 prev 指针都会断裂 —— Verify 要求 seq 从 1 连续递增、且 prev 指向
// 前一条的 hash，所以过滤之后必须重建链，否则 verify 永远失败。
//
// 两种修法对比：
//   - 只重算 hash 不动 seq：链能连上，但仍会报 `seq gap`，verify 照样 false
//   - 重排 seq（本函数）：seq 变 1..N，verify 可全绿；代价是历史 seq 编号变化
//     （payload 里不含自引用 seq，flow 投影由事件重算，因此无副作用）
//
// 调用前必须停止 writer（board 服务），否则并发 Append 会与重写交错。
// 原始数据应已另行归档（如 archive-YYYYMMDD/），本函数只重写 l.dir 下的分片。
func (l *Ledger) RewriteChain() (RewriteResult, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	files, err := l.dayFiles()
	if err != nil {
		return RewriteResult{}, err
	}
	var events []Event
	for _, path := range files {
		f, err := os.Open(path)
		if err != nil {
			return RewriteResult{}, fmt.Errorf("ledger: open %s: %w", filepath.Base(path), err)
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			var ev Event
			if err := json.Unmarshal([]byte(line), &ev); err != nil {
				f.Close()
				return RewriteResult{}, fmt.Errorf("ledger: corrupt line in %s: %w", filepath.Base(path), err)
			}
			events = append(events, ev)
		}
		if err := sc.Err(); err != nil {
			f.Close()
			return RewriteResult{}, err
		}
		f.Close()
	}
	if len(events) == 0 {
		return RewriteResult{}, errors.New("ledger: no events to rewrite")
	}

	res := RewriteResult{
		Events:      len(events),
		FilesBefore: len(files),
		OldFirstSeq: events[0].Seq,
		OldLastSeq:  events[len(events)-1].Seq,
		OldTip:      events[len(events)-1].Hash,
	}

	// 记录原分片的属主，写回时保留。
	//
	// 为什么必须做：本函数通常在 sudo / root 下执行（要停服务、改目录），
	// 而 os.OpenFile 创建的新文件属主是「当前进程用户」= root。rename 之后
	// 分片就变成 root:root，而 board 服务以 User=ubuntu 运行 ——
	// 下一次 Append 打开当天文件时直接 permission denied，board 起不来，
	// systemd 每 5 秒重启一次，无限循环（2026-12-01 实测 NRestarts=197）。
	ownerUID, ownerGID := -1, -1
	if len(files) > 0 {
		if fi, err := os.Stat(files[0]); err == nil {
			// 平台相关：Unix 走 syscall.Stat_t，Windows 恒返回 (-1, -1)。
			// 见 owner_unix.go / owner_windows.go。
			ownerUID, ownerGID = FileOwner(fi)
		}
	}

	// 稳定排序：先按时间，再按原 seq（同毫秒内保持原有相对顺序）
	sort.SliceStable(events, func(i, j int) bool {
		if events[i].Ts != events[j].Ts {
			return events[i].Ts < events[j].Ts
		}
		return events[i].Seq < events[j].Seq
	})

	// 重新编号 + 重算链
	prev := ""
	for i := range events {
		events[i].Seq = int64(i + 1)
		events[i].Prev = prev
		events[i].Hash = hashEvent(events[i])
		prev = events[i].Hash
	}
	res.NewLastSeq = int64(len(events))
	res.NewTip = prev

	// 按事件时间分片
	byDay := make(map[string][]Event)
	var order []string
	for _, ev := range events {
		day := time.UnixMilli(ev.Ts).Format("2006-01-02")
		if _, ok := byDay[day]; !ok {
			order = append(order, day)
		}
		byDay[day] = append(byDay[day], ev)
	}
	sort.Strings(order)

	// 先写 .tmp 再 rename，全部成功后删除不再需要的旧分片
	written := make(map[string]bool, len(order))
	for _, day := range order {
		final := filepath.Join(l.dir, "ledger-"+day+".jsonl")
		tmp := final + ".rewrite.tmp"
		f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
		if err != nil {
			return res, fmt.Errorf("ledger: create %s: %w", filepath.Base(tmp), err)
		}
		w := bufio.NewWriter(f)
		for _, ev := range byDay[day] {
			raw, err := json.Marshal(ev)
			if err != nil {
				f.Close()
				return res, err
			}
			if _, err := w.Write(append(raw, '\n')); err != nil {
				f.Close()
				return res, err
			}
		}
		if err := w.Flush(); err != nil {
			f.Close()
			return res, err
		}
		if err := f.Sync(); err != nil {
			f.Close()
			return res, err
		}
		if err := f.Close(); err != nil {
			return res, err
		}
		// 保留原属主（见上面 ownerUID 的注释）。Chown 失败不致命：
		// 以非 root 运行时本来就无法 chown，此时新文件属主就是本人，正确。
		if ownerUID >= 0 {
			if err := os.Chown(tmp, ownerUID, ownerGID); err != nil {
				// 非 root 下 EPERM 是预期的，静默；其它错误也只在最终 verify 里体现
				_ = err
			}
		}
		if err := os.Rename(tmp, final); err != nil {
			return res, err
		}
		written[final] = true
	}
	// 旧的 day 分片（本次不再有事件落在其中的）删除，避免残留旧 seq
	for _, path := range files {
		if !written[path] {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				return res, fmt.Errorf("ledger: remove stale %s: %w", filepath.Base(path), err)
			}
		}
	}

	// 更新内存态：重新加载
	if l.f != nil {
		_ = l.f.Close()
		l.f = nil
		l.dayFile = ""
	}
	l.seq = 0
	l.lastHash = ""
	l.mem = l.mem[:0]
	if err := l.replay(); err != nil {
		return res, err
	}
	if err := l.openToday(); err != nil {
		return res, err
	}
	// 当天分片也可能由本函数新建（今天是新的一天时），同样要归还属主，
	// 否则 board 从明天起就再也写不进去。
	if ownerUID >= 0 && l.dayFile != "" {
		_ = os.Chown(l.dayFile, ownerUID, ownerGID)
	}
	return res, nil
}

// hashEvent computes the chain hash for an event.
//
// Payload is canonicalised via json.Marshal of a sorted key map so that the
// same logical payload always yields the same hash regardless of Go map
// iteration order.
func hashEvent(ev Event) string {
	h := sha256.New()
	fmt.Fprintf(h, "%d\x1f%d\x1f%s\x1f%s\x1f%s\x1f%s\x1f",
		ev.Seq, ev.Ts, ev.Type, ev.TaskID, ev.ClientID, ev.Actor)
	h.Write(canonicalPayload(ev.Payload))
	fmt.Fprintf(h, "\x1f%s", ev.Prev)
	sum := h.Sum(nil)
	return hex.EncodeToString(sum[:16]) // 128-bit prefix is plenty for a chain link
}

// canonicalPayload renders a payload deterministically (sorted keys).
// canonicalPayload serialises a payload into a deterministic byte layout.
//
// The round-trip through JSON is what makes this stable. A payload built in
// memory may hold typed values (e.g. []AgentAddress), which encoding/json
// emits in *struct field declaration order*; the same payload read back from
// disk is a map tree, which encoding/json emits in *sorted key order*. Hashing
// those two directly produced different digests for byte-identical semantics,
// so any event carrying a typed sub-structure broke the chain the moment it
// was verified. Normalising through `any` makes every depth a map, and
// encoding/json sorts map keys, so both directions land on the same bytes.
func canonicalPayload(p map[string]any) []byte {
	if len(p) == 0 {
		return []byte("{}")
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return canonicalPayloadLegacy(p)
	}
	var norm any
	if err := json.Unmarshal(raw, &norm); err != nil {
		return canonicalPayloadLegacy(p)
	}
	out, err := json.Marshal(norm)
	if err != nil {
		return canonicalPayloadLegacy(p)
	}
	return out
}

// canonicalPayloadLegacy is the pre-round-trip behaviour, kept only as a
// fallback for payloads that cannot survive a JSON round-trip. It is not
// equivalent to canonicalPayload for typed values; never call it directly.
func canonicalPayloadLegacy(p map[string]any) []byte {
	keys := make([]string, 0, len(p))
	for k := range p {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var sb strings.Builder
	sb.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			sb.WriteByte(',')
		}
		kb, _ := json.Marshal(k)
		sb.Write(kb)
		sb.WriteByte(':')
		vb, err := json.Marshal(p[k])
		if err != nil {
			// Non-serialisable payloads must still hash deterministically.
			vb = []byte(fmt.Sprintf("%v", p[k]))
		}
		sb.Write(vb)
	}
	sb.WriteByte('}')
	return []byte(sb.String())
}
