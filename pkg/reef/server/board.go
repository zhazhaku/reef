package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/zhazhaku/reef/pkg/reef"
	"github.com/zhazhaku/reef/pkg/reef/ledger"
)

// Board is the task whiteboard: an append-only event ledger plus the volatile
// claim/lease table derived from it.
//
// The split of authority is deliberate and is the whole point of this type:
//
//   - The LEDGER is the source of truth. Every claim, renewal, expiry and
//     completion is appended as an immutable event before it takes effect in
//     memory. Restarting the process loses nothing.
//   - The in-memory table is a CACHE built by replaying the ledger. It exists
//     only so "who holds task X" is O(1) instead of a log scan.
//
// Consequence: there is no API here that mutates a task's owner without also
// writing an event. If you find yourself wanting one, the design is wrong.
//
// Lease semantics (user-approved 2026-11-12):
//
//	leaseTTL    15 min — a claim with no renewal for this long is void
//	renewWindow  3 min — how often a healthy worker is expected to renew
//
// A worker renews implicitly by reporting progress; there is no separate
// heartbeat message. 15/3 = 5 missed renewals before a task is reclaimed,
// which tolerates a stalled LLM call without letting a dead client hold a
// task forever.
type Board struct {
	mu     sync.RWMutex
	ledger *ledger.Ledger
	claims map[string]*Claim
	// attempts is the high-water mark of claim attempts per task, recovered
	// from the ledger. It is kept separately from claims because a claim is
	// deleted when its lease expires, but "how many workers have tried this"
	// must survive that deletion — otherwise the log cannot answer "was this
	// task retried 5 times and still failing?".
	attempts map[string]int

	leaseTTL    time.Duration
	renewWindow time.Duration
	progressGap time.Duration // min interval between persisted progress events per task
	leaseLogGap time.Duration // min interval between persisted lease renewals per task

	lastProgress map[string]int64
	lastLeaseLog map[string]int64
	logger       *slog.Logger

	// agents 是每个 agent 的折叠视图（静态信息来自账本，动态状态只在内存）。
	// 在 NewBoard 时由 replayAgents 构建，Announce/Heartbeat 时更新 ——
	// 绝不能每次查询都重放全部事件（411 条能扛，1 万条就卡）。
	agents map[string]*agentRecord

	// budgets / maxRounds 是任务级预算的折叠缓存（来自 task_created 事件）。
	// Progress 与 Claim 每次都要读它，所以不能每次扫账本。
	// 0 表示未设置（不限额/不限轮次）。
	budgets   map[string]int64
	maxRounds map[string]int
	// budgetWarned 是 95% 预警的节流表：同一任务只写一条 warning（规格 §4.2）。
	budgetWarned map[string]bool
	// roundsHalted 防止同一任务的「轮次熔断」事件被重复写入（每次 claim 都会撞闸）。
	roundsHalted map[string]bool

	// onExpire is called (outside the lock) for each task whose lease expired,
	// so the server can re-queue it. The holder is passed explicitly because
	// the claim is already deleted from the table by the time the callback runs.
	onExpire func(taskID, holder string)
}

// Claim is a derived view of the current lease holder for one task.
// It is never written to disk directly; it is rebuilt from events.
type Claim struct {
	TaskID     string `json:"task_id"`
	ClientID   string `json:"client_id"`
	ClaimedAt  int64  `json:"claimed_at"`  // unix ms
	LeaseUntil int64  `json:"lease_until"` // unix ms
	Attempt    int    `json:"attempt"`
	LastRenew  int64  `json:"last_renew"`
	// Paused 表示该 claim 被人类暂停。置位期间：
	//   - lease 被延长到 pauseLeaseTTL，sweeper 不会回收
	//   - Progress / Finish 一律拒绝（老执行者可能还在跑）
	Paused bool `json:"paused,omitempty"`
}

// AgentAddress 是一个可拨达的地址。调用方按 Priority 升序尝试。
//
// 为什么是数组而不是单个地址：手机在 4G 时只能走 wg，在家才能走 lan ——
// 单一地址会在网络切换时失效。
type AgentAddress struct {
	Kind     string `json:"kind"` // "wg" | "lan"
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Priority int    `json:"priority"` // 1 = 最优
}

// AgentAnnounce 是 announce 请求体。
type AgentAnnounce struct {
	AgentID   string         `json:"agent_id"` // 英文 id，如 "xiaoxi"
	Display   string         `json:"display"`  // 中文名，如 "小兮"
	Addresses []AgentAddress `json:"addresses"`
	Skills    []string       `json:"skills"`    // 实测工具链
	Executors []string       `json:"executors"` // 该 server 下的 client id
	Version   string         `json:"version"`
	Caps      map[string]any `json:"caps"` // {"nproc":2,"mem_mb":954,"disk_free_gb":41}
}

// AgentView 是「账本静态信息 + 内存动态状态」的合并视图。
type AgentView struct {
	AgentID     string         `json:"agent_id"`
	Display     string         `json:"display"`
	Addresses   []AgentAddress `json:"addresses"`
	Skills      []string       `json:"skills"`
	Executors   []string       `json:"executors"`
	Version     string         `json:"version"`
	Caps        map[string]any `json:"caps"`
	AnnouncedAt int64          `json:"announced_at"`
	// ── 以下来自心跳，不写账本 ──
	Online      bool     `json:"online"` // last_seen 在 90 秒内
	LastSeenMs  int64    `json:"last_seen_ms"`
	Load        int      `json:"load"`
	ActiveTasks []string `json:"active_tasks"`
}

// agentOnlineWindow 是「在线」的判定窗口。
// 30 秒心跳 + 90 秒窗口 = 允许连续丢两次心跳再判离线，避免网络抖动误报。
const agentOnlineWindow = 90 * time.Second

// agentRecord 是账本折叠出的静态信息 + 纯内存的动态状态。
//
// 动态字段（LastSeen/Load/ActiveTasks）刻意不带 JSON tag：它们永远不落盘，
// 不在账本里，也不在 append 的 payload 里。
type agentRecord struct {
	Announce    AgentAnnounce
	StaticHash  string
	AnnouncedAt int64
	LastSeen    int64
	Load        int
	ActiveTasks []string
}

// BoardOptions configures a Board.
type BoardOptions struct {
	// Dir is the ledger directory (e.g. {workspace}/board). Required.
	Dir string
	// LeaseTTL defaults to 15 minutes.
	LeaseTTL time.Duration
	// RenewWindow defaults to 3 minutes (documentation + sweeper cadence hint).
	RenewWindow time.Duration
	// ProgressGap throttles persisted task_progress events per task.
	// Defaults to 30s. Set to -1 to persist every progress event.
	ProgressGap time.Duration
	// LeaseLogGap throttles persisted task_lease_renewed events per task.
	//
	// Lease renewal is a *state* update driven by the client heartbeat, not a
	// business event: before this knob existed every heartbeat wrote one lineage
	// row per active task (~30k lines/day at 7 tasks, 99.96% of the ledger),
	// which grew the ledger 8.8MB/day and inflated RSS ~11x until the OOM killer
	// fired. The lease still extends in memory on every renewal; only the
	// persisted marker is throttled, keeping replay-accurate lease_until within
	// one gap. Defaults to LeaseTTL/3 (5m with a 15m TTL). Set to -1 to persist
	// every renewal (legacy behaviour).
	LeaseLogGap time.Duration
	Logger      *slog.Logger
}

// NewBoard opens (or creates) the board rooted at opts.Dir and rebuilds the
// claim table by replaying the ledger.
func NewBoard(opts BoardOptions) (*Board, error) {
	if opts.Dir == "" {
		return nil, fmt.Errorf("board: Dir is required")
	}
	lg, err := ledger.Open(opts.Dir, ledger.Options{})
	if err != nil {
		return nil, err
	}
	if opts.LeaseTTL <= 0 {
		opts.LeaseTTL = 15 * time.Minute
	}
	if opts.RenewWindow <= 0 {
		opts.RenewWindow = 3 * time.Minute
	}
	if opts.ProgressGap == 0 {
		opts.ProgressGap = 30 * time.Second
	}
	if opts.LeaseLogGap == 0 {
		opts.LeaseLogGap = opts.LeaseTTL / 3
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	b := &Board{
		ledger:       lg,
		claims:       make(map[string]*Claim),
		attempts:     make(map[string]int),
		leaseTTL:     opts.LeaseTTL,
		renewWindow:  opts.RenewWindow,
		progressGap:  opts.ProgressGap,
		leaseLogGap:  opts.LeaseLogGap,
		lastProgress: make(map[string]int64),
		lastLeaseLog: make(map[string]int64),
		logger:       opts.Logger,
		agents:       make(map[string]*agentRecord),
		budgets:      make(map[string]int64),
		maxRounds:    make(map[string]int),
		budgetWarned: make(map[string]bool),
		roundsHalted: make(map[string]bool),
	}
	n, err := b.replayClaims()
	if err != nil {
		_ = lg.Close()
		return nil, err
	}
	if err := b.replayAgents(); err != nil {
		_ = lg.Close()
		return nil, err
	}
	if err := b.replayTaskBudgets(); err != nil {
		_ = lg.Close()
		return nil, err
	}
	if n > 0 {
		b.logger.Info("board: rebuilt claim table from ledger",
			slog.Int("active_claims", n),
			slog.String("dir", opts.Dir))
	}
	return b, nil
}

// SetExpireHandler registers the callback invoked when a lease expires.
func (b *Board) SetExpireHandler(fn func(taskID, holder string)) {
	b.mu.Lock()
	b.onExpire = fn
	b.mu.Unlock()
}

// replayClaims rebuilds the in-memory claim table from the full ledger.
//
// This is what makes a server restart non-destructive: a task claimed by a
// live client stays claimed after a restart, because the claim event is
// replayed before the server starts accepting traffic again.
func (b *Board) replayClaims() (int, error) {
	events, err := b.ledger.ReadRange(0, 0)
	if err != nil {
		return 0, fmt.Errorf("board: replay ledger: %w", err)
	}
	now := time.Now().UnixMilli()
	for _, ev := range events {
		switch ev.Type {
		case ledger.EvTaskClaimed:
			leaseUntil, _ := numField(ev.Payload, "lease_until")
			attempt, _ := numField(ev.Payload, "attempt")
			if int(attempt) > b.attempts[ev.TaskID] {
				b.attempts[ev.TaskID] = int(attempt)
			}
			b.claims[ev.TaskID] = &Claim{
				TaskID:     ev.TaskID,
				ClientID:   ev.ClientID,
				ClaimedAt:  ev.Ts,
				LeaseUntil: int64(leaseUntil),
				Attempt:    int(attempt),
				LastRenew:  ev.Ts,
			}
		case ledger.EvTaskLeaseRenewed:
			c, ok := b.claims[ev.TaskID]
			if !ok {
				// 账本里可能缺 task_claimed（那次写入正好赶上白板不可达，
				// 或文件被截断），但 renew 的存在证明这个任务确实被某个
				// client 持有过。如果不在这里重建 claim，该 task 永远进不了
				// b.claims → SweepExpired 遍历不到 → 永远不写
				// task_lease_expired → FoldTasks 的 state 永远停在 running，
				// 变成清不掉的僵尸（实测 6 个，最长 9,229 条事件）。
				c = &Claim{
					TaskID:    ev.TaskID,
					ClientID:  ev.ClientID,
					ClaimedAt: ev.Ts,
					Attempt:   1,
				}
				b.claims[ev.TaskID] = c
			}
			leaseUntil, _ := numField(ev.Payload, "lease_until")
			c.LeaseUntil = int64(leaseUntil)
			c.LastRenew = ev.Ts
		case ledger.EvTaskPaused:
			// 暂停不释放 owner —— 释放了 paused 态就推导不出来。
			if c, ok := b.claims[ev.TaskID]; ok {
				c.Paused = true
				if v, ok := numField(ev.Payload, "lease_until"); ok {
					c.LeaseUntil = int64(v)
				}
			}
		case ledger.EvTaskResumed:
			if c, ok := b.claims[ev.TaskID]; ok {
				c.Paused = false
				if v, ok := numField(ev.Payload, "lease_until"); ok {
					c.LeaseUntil = int64(v)
				}
			}
		case ledger.EvTaskReassigned:
			to, _ := ev.Payload["to_client"].(string)
			if att, ok := numField(ev.Payload, "attempt"); ok {
				if int(att) > b.attempts[ev.TaskID] {
					b.attempts[ev.TaskID] = int(att)
				}
			}
			if to == "" {
				delete(b.claims, ev.TaskID)
				break
			}
			c, ok := b.claims[ev.TaskID]
			if !ok {
				c = &Claim{TaskID: ev.TaskID}
				b.claims[ev.TaskID] = c
			}
			c.ClientID = to
			c.Paused = false
			c.ClaimedAt = ev.Ts
			c.LastRenew = ev.Ts
			if v, ok := numField(ev.Payload, "lease_until"); ok {
				c.LeaseUntil = int64(v)
			}
			if att, ok := numField(ev.Payload, "attempt"); ok {
				c.Attempt = int(att)
			}
		case ledger.EvTaskLeaseExpired,
			ledger.EvTaskCompleted,
			ledger.EvTaskFailed,
			ledger.EvTaskCancelled:
			delete(b.claims, ev.TaskID)
		}
	}
	// Drop claims whose lease already lapsed while the server was down, and
	// record an expire event for each so FoldTasks converges back to pending.
	//
	// ⚠️ 只删不写事件会造成永久僵尸：SweepExpired 遍历的是 b.claims，删掉后
	// 就再也看不到它；而 FoldTasks 的 last_event 停在 task_lease_renewed，
	// state 永远 running。实测积了 6 个（task-4-mx0krngy 有 9,229 条事件），
	// 且因为不在 claims 里，任何 sweeper 都清不掉。
	// 这也符合本文件的设计原则：先写事件，再从事件推导状态。
	for id, c := range b.claims {
		if c.LeaseUntil > 0 && c.LeaseUntil < now {
			_, _ = b.ledger.Append(ledger.Event{
				Type:     ledger.EvTaskLeaseExpired,
				TaskID:   id,
				ClientID: c.ClientID,
				Actor:    "server",
				Payload: map[string]any{
					"client_id":   c.ClientID,
					"attempt":     c.Attempt,
					"lease_until": c.LeaseUntil,
					"overdue_ms":  now - c.LeaseUntil,
					"reason":      "lapsed_while_down",
				},
			})
			delete(b.claims, id)
		}
	}
	return len(b.claims), nil
}

// Ledger exposes the underlying event log (read-only usage).
func (b *Board) Ledger() *ledger.Ledger { return b.ledger }

// LeaseTTL returns the configured lease duration.
func (b *Board) LeaseTTL() time.Duration { return b.leaseTTL }

// RenewWindow returns the configured renewal cadence.
func (b *Board) RenewWindow() time.Duration { return b.renewWindow }

// Record appends an arbitrary event.
func (b *Board) Record(evType, taskID, clientID, actor string, payload map[string]any) (ledger.Event, error) {
	return b.ledger.Append(ledger.Event{
		Type:     evType,
		TaskID:   taskID,
		ClientID: clientID,
		Actor:    actor,
		Payload:  payload,
	})
}

// Claim attempts to take ownership of a task for clientID.
//
// It returns (true, "", nil) on success. If someone else already holds a live
// lease it returns (false, holderID, nil) — that is a normal, non-error outcome
// in a pull model and must be reported to the client as "already taken".
//
// The check-and-set happens under the write lock, so N clients claiming the
// same task simultaneously produce exactly one winner. That atomicity is the
// replacement for pre-assigned ownership: the log records only the winner,
// and the losers see task_claim_rejected.
func (b *Board) Claim(taskID, clientID string, attempt int) (bool, string, error) {
	if taskID == "" || clientID == "" {
		return false, "", fmt.Errorf("board: taskID and clientID are required")
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	now := time.Now().UnixMilli()

	// A lapsed lease may be stolen immediately.
	if cur, ok := b.claims[taskID]; ok {
		if cur.LeaseUntil > now && cur.ClientID != clientID {
			_, _ = b.ledger.Append(ledger.Event{
				Type:     ledger.EvTaskClaimRejected,
				TaskID:   taskID,
				ClientID: clientID,
				Actor:    clientID,
				Payload: map[string]any{
					"holder":      cur.ClientID,
					"lease_until": cur.LeaseUntil,
				},
			})
			return false, cur.ClientID, nil
		}
	}

	// 轮次闸（规格 §5）：同一个 task 被 claim 的次数达到 MaxRounds 就熔断。
	//
	// 直接用 attempts 高水位表 —— 它本来就回答「这个任务被 claim 过几次」，
	// 而且重启后能从账本恢复。不新增计数字段。
	// roundsHalted 只防「同一任务每次重试都再写一条熔断事件」的账本噪音。
	if max := b.maxRounds[taskID]; max > 0 && b.attempts[taskID] >= max {
		if !b.roundsHalted[taskID] {
			b.roundsHalted[taskID] = true
			_, _ = b.ledger.Append(ledger.Event{
				Type:     ledger.EvTaskBudgetExceeded,
				TaskID:   taskID,
				ClientID: clientID,
				Actor:    "system",
				Payload: map[string]any{
					"rounds":     b.attempts[taskID],
					"max_rounds": max,
					"reason":     "rounds",
				},
			})
		}
		return false, "max rounds reached", nil
	}

	if attempt <= 0 {
		// Always advance the high-water mark, never restart at 1: a task that
		// was reclaimed after a dead worker must show attempt=2, not attempt=1.
		attempt = b.attempts[taskID] + 1
	}
	if attempt > b.attempts[taskID] {
		b.attempts[taskID] = attempt
	}
	leaseUntil := now + b.leaseTTL.Milliseconds()

	ev, err := b.ledger.Append(ledger.Event{
		Type:     ledger.EvTaskClaimed,
		TaskID:   taskID,
		ClientID: clientID,
		Actor:    clientID,
		Payload: map[string]any{
			"lease_until":  leaseUntil,
			"attempt":      attempt,
			"lease_ttl_ms": b.leaseTTL.Milliseconds(),
		},
	})
	if err != nil {
		return false, "", err
	}
	b.claims[taskID] = &Claim{
		TaskID:     taskID,
		ClientID:   clientID,
		ClaimedAt:  ev.Ts,
		LeaseUntil: leaseUntil,
		Attempt:    attempt,
		LastRenew:  ev.Ts,
	}
	return true, "", nil
}

// Renew extends the lease for a task the client currently holds.
//
// Renewal is implicit: it is driven by task_progress, so a worker that is
// actively working never has to send a separate heartbeat. A worker that goes
// silent loses the task after leaseTTL.
func (b *Board) Renew(taskID, clientID string) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	cur, ok := b.claims[taskID]
	if !ok {
		return false, nil // not held (already completed or expired) — benign
	}
	if cur.ClientID != clientID {
		return false, nil // someone else holds it now
	}
	now := time.Now().UnixMilli()
	// A renewal only makes sense while the lease is still alive. If it already
	// lapsed, the honest answer is "you lost it" so the client stops working
	// on an orphaned task.
	if cur.LeaseUntil < now {
		return false, nil
	}
	leaseUntil := nextLease(now, cur.LeaseUntil, b.leaseTTL)

	// 心跳驱动的续约是**状态更新**，不是业务事件：内存里每次续约都生效，
	// 但最多每 leaseLogGap 才落一条账本。这样重启后 replay 恢复的 lease_until
	// 最多落后一个 gap（默认 LeaseTTL/3），仍留有 2/3 TTL 的余量，不会误判过期。
	// 不加这层节制时，每个 client 心跳 × 每个活跃任务 = 一行账本，
	// 实测 31,319 行/天（占账本 99.96%），是 OOM 的根本原因。
	logDue := true
	if b.leaseLogGap > 0 {
		if last, ok := b.lastLeaseLog[taskID]; ok && now-last < b.leaseLogGap.Milliseconds() {
			logDue = false
		}
	}
	if logDue {
		if _, err := b.ledger.Append(ledger.Event{
			Type:     ledger.EvTaskLeaseRenewed,
			TaskID:   taskID,
			ClientID: clientID,
			Actor:    clientID,
			Payload: map[string]any{
				"lease_until": leaseUntil,
				"attempt":     cur.Attempt,
			},
		}); err != nil {
			return false, err
		}
		b.lastLeaseLog[taskID] = now
	}
	cur.LeaseUntil = leaseUntil
	cur.LastRenew = now
	return true, nil
}

// Release gives up a claim voluntarily (e.g. the client saw an error it cannot
// recover from). Idempotent.
func (b *Board) Release(taskID, clientID, reason string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	cur, ok := b.claims[taskID]
	if !ok || (clientID != "" && cur.ClientID != clientID) {
		return nil
	}
	if _, err := b.ledger.Append(ledger.Event{
		Type:     ledger.EvTaskLeaseExpired,
		TaskID:   taskID,
		ClientID: cur.ClientID,
		Actor:    clientID,
		Payload: map[string]any{
			"reason":  reason,
			"attempt": cur.Attempt,
			"manual":  true,
		},
	}); err != nil {
		return err
	}
	delete(b.claims, taskID)
	return nil
}

// Progress records a progress event, throttled per task.
//
// Throttling matters: the ledger is meant to be readable by a human later, and
// a chatty worker emitting a progress line every second would bury the
// interesting events. Events inside the gap window are counted but not
// persisted, and the count is folded into the next persisted event.
func (b *Board) Progress(taskID, clientID, message string, extra map[string]any) {
	// 熔断判定在锁内完成，但 Pause 自己取写锁 —— 在同一把锁里调它会死锁，
	// 所以 needPause 由 progressLocked 返回，这里在释放锁之后再暂停。
	if b.progressLocked(taskID, clientID, message, extra) {
		if _, err := b.Pause(taskID, "", "system", "budget exceeded"); err != nil {
			b.logger.Warn("board: pause after budget exceeded failed",
				slog.String("task_id", taskID),
				slog.String("error", err.Error()))
		}
	}
}

// progressLocked 是 Progress 的主体（持写锁）。返回值 = 是否需要在释放锁后暂停。
func (b *Board) progressLocked(taskID, clientID, message string, extra map[string]any) (needPause bool) {
	b.mu.Lock()
	defer b.mu.Unlock()

	// Fencing：被暂停、或已被换掉的老执行者，不能再写账本。
	// claim 不存在时保持旧行为（允许写）—— 既有 e2e 有「未 claim 直接 Progress」的用例。
	if cur, ok := b.claims[taskID]; ok {
		if cur.ClientID != clientID {
			return false // 不是当前持有者，静默丢弃（不能让迟到者污染状态）
		}
		if cur.Paused {
			return false // 暂停期间不接受进度
		}
	}

	// ── 预算软闸（规格 §4.2）──
	//
	// 位置在节流之前：progress 事件本身会被 progressGap 丢弃，但「超没超
	// 预算」是安全判定，不能被节流影响。
	//
	// 只认【累计值】tokens_used：增量丢一条就永久错，累计值丢一条下次自动纠正。
	if extra != nil {
		if usedF, ok := numField(extra, "tokens_used"); ok && usedF > 0 {
			used := int64(usedF)
			if limit := b.budgets[taskID]; limit > 0 {
				if budgetReached(used, limit, 100) {
					_, _ = b.ledger.Append(ledger.Event{
						Type:     ledger.EvTaskBudgetExceeded,
						TaskID:   taskID,
						ClientID: clientID,
						Actor:    "system",
						Payload: map[string]any{
							"budget": limit,
							"used":   used,
							"reason": "tokens",
						},
					})
					return true // 交给 Progress 在锁外调 Pause
				}
				if budgetReached(used, limit, 95) && !b.budgetWarned[taskID] {
					b.budgetWarned[taskID] = true
					_, _ = b.ledger.Append(ledger.Event{
						Type:     ledger.EvTaskBudgetWarning,
						TaskID:   taskID,
						ClientID: clientID,
						Actor:    "system",
						Payload: map[string]any{
							"budget": limit,
							"used":   used,
							"reason": "tokens",
						},
					})
					// 预警不停：继续往下写 progress
				}
			}
		}
	}

	now := time.Now().UnixMilli()
	if b.progressGap > 0 {
		if last, ok := b.lastProgress[taskID]; ok && now-last < b.progressGap.Milliseconds() {
			return false
		}
	}
	b.lastProgress[taskID] = now

	if extra == nil {
		extra = map[string]any{}
	}
	if message != "" {
		extra["message"] = message
	}
	// Renewal rides on progress so workers need no separate heartbeat.
	if cur, ok := b.claims[taskID]; ok && cur.ClientID == clientID {
		leaseUntil := nextLease(now, cur.LeaseUntil, b.leaseTTL)
		extra["lease_until"] = leaseUntil
		cur.LeaseUntil = leaseUntil
		cur.LastRenew = now
	}
	_, _ = b.ledger.Append(ledger.Event{
		Type:     ledger.EvTaskProgress,
		TaskID:   taskID,
		ClientID: clientID,
		Actor:    clientID,
		Payload:  extra,
	})
	return false
}

// budgetReached 判断 used 是否达到 limit 的 pct%（pct 只会是 95 或 100）。
//
// 乘法在大 Limit 下会溢出 int64，所以极端值退化成减法比较；
// 正常值（百万级 token）走乘法，直观且无精度损失。
func budgetReached(used, limit, pct int64) bool {
	if limit <= 0 {
		return false
	}
	if limit > (1<<62)/100 {
		keep := limit / 100 * (100 - pct)
		return used >= limit-keep
	}
	return used*100 >= limit*pct
}

// Finish closes out a claim and records the terminal event.
func (b *Board) Finish(taskID, clientID string, success bool, detail map[string]any) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	evType := ledger.EvTaskFailed
	if success {
		evType = ledger.EvTaskCompleted
	}
	if detail == nil {
		detail = map[string]any{}
	}
	if cur, ok := b.claims[taskID]; ok {
		// Fencing：只有当前 owner 能结账。
		// 这是 reassign 场景下的真 bug 修复 —— 以前这里只读 attempt 就无条件
		// Append + delete，把任务从 A 换到 B 之后 A 跑完会把 B 的 claim 删掉，
		// B 的 progress 找不到 claim、lease 不再续约，15 分钟后被 sweeper 回收，
		// 任务重新入队 → 无限循环。
		if cur.ClientID != clientID {
			return fmt.Errorf("board: task %s is held by %s, not %s", taskID, cur.ClientID, clientID)
		}
		if cur.Paused {
			return fmt.Errorf("board: task %s is paused", taskID)
		}
		detail["attempt"] = cur.Attempt
		detail["held_ms"] = time.Now().UnixMilli() - cur.ClaimedAt
	}
	if _, err := b.ledger.Append(ledger.Event{
		Type:     evType,
		TaskID:   taskID,
		ClientID: clientID,
		Actor:    clientID,
		Payload:  detail,
	}); err != nil {
		return err
	}
	delete(b.claims, taskID)
	delete(b.lastProgress, taskID)
	delete(b.lastLeaseLog, taskID)
	return nil
}

// NeedsHuman records a decision request that no automated gate can settle.
//
// This is the escape hatch the user asked for: when a gate cannot adjudicate
// (ambiguous acceptance criteria, conflicting requirements, a risk that needs
// authorisation), the board records it as an explicit event and surfaces it in
// the needs-human queue rather than the server silently picking an answer.
func (b *Board) NeedsHuman(taskID, reason string, detail map[string]any) error {
	if detail == nil {
		detail = map[string]any{}
	}
	detail["reason"] = reason
	detail["status"] = "pending"
	_, err := b.ledger.Append(ledger.Event{
		Type:    ledger.EvHumanDecisionReq,
		TaskID:  taskID,
		Actor:   "server",
		Payload: detail,
	})
	return err
}

// Decide records a human decision for a pending request.
func (b *Board) Decide(taskID, decision, note, by string) error {
	_, err := b.ledger.Append(ledger.Event{
		Type:    ledger.EvHumanDecisionMade,
		TaskID:  taskID,
		Actor:   by,
		Payload: map[string]any{"decision": decision, "note": note, "status": "decided"},
	})
	return err
}

// ClaimOf returns a copy of the current claim for a task.
func (b *Board) ClaimOf(taskID string) (Claim, bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	c, ok := b.claims[taskID]
	if !ok {
		return Claim{}, false
	}
	return *c, true
}

// AllClaims returns a snapshot of every live claim.
func (b *Board) AllClaims() []Claim {
	b.mu.RLock()
	defer b.mu.RUnlock()
	out := make([]Claim, 0, len(b.claims))
	for _, c := range b.claims {
		out = append(out, *c)
	}
	return out
}

// SweepExpired reclaims every task whose lease has lapsed and returns the
// affected task IDs. The expire handler (if any) is invoked outside the lock so
// it can safely touch the queue.
func (b *Board) SweepExpired(now int64) []string {
	type expiredItem struct{ id, holder string }
	b.mu.Lock()
	var expired []string
	var items []expiredItem
	for id, c := range b.claims {
		if c.LeaseUntil > 0 && c.LeaseUntil < now {
			expired = append(expired, id)
			items = append(items, expiredItem{id: id, holder: c.ClientID})
			payload := map[string]any{
				"client_id":   c.ClientID,
				"attempt":     c.Attempt,
				"lease_until": c.LeaseUntil,
				"overdue_ms":  now - c.LeaseUntil,
			}
			_, _ = b.ledger.Append(ledger.Event{
				Type:     ledger.EvTaskLeaseExpired,
				TaskID:   id,
				ClientID: c.ClientID,
				Actor:    "server",
				Payload:  payload,
			})
			delete(b.claims, id)
			delete(b.lastProgress, id)
			delete(b.lastLeaseLog, id)
		}
	}
	handler := b.onExpire
	b.mu.Unlock()

	// Invoke outside the lock: the handler re-queues the task, which may take
	// queue locks, and holding the board lock across that would risk inversion.
	if handler != nil {
		for _, it := range items {
			handler(it.id, it.holder)
		}
	}
	return expired
}

// StartSweeper runs SweepExpired on an interval until ctx is cancelled.
// The interval is renewal/5 so a lapse is noticed well within one renew window.
func (b *Board) StartSweeper(ctx context.Context) {
	interval := b.renewWindow / 5
	if interval < time.Second {
		interval = time.Second
	}
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if ids := b.SweepExpired(time.Now().UnixMilli()); len(ids) > 0 {
					b.logger.Warn("board: leases expired",
						slog.Int("count", len(ids)),
						slog.Any("task_ids", ids))
				}
			}
		}
	}()
}

// Close closes the ledger.
func (b *Board) Close() error { return b.ledger.Close() }

// numField reads a numeric payload field regardless of whether it was encoded
// as float64 (JSON round-trip) or int64 (in-process write).
func numField(p map[string]any, key string) (float64, bool) {
	if p == nil {
		return 0, false
	}
	v, ok := p[key]
	if !ok {
		return 0, false
	}
	switch n := v.(type) {
	case float64:
		return n, true
	case int64:
		return float64(n), true
	case int:
		return float64(n), true
	}
	return 0, false
}

// ── Derived task state ───────────────────────────────────────────────────
//
// State is computed by replaying a task's events, never stored as a mutable
// field. That is what keeps "claimed_by" honest: the answer to "who owns this"
// is always "the last claim event that has not been superseded", not a value
// some code path forgot to update.

// BoardTaskSummary is a derived, read-only view of one task.
type BoardTaskSummary struct {
	TaskID      string         `json:"task_id"`
	State       string         `json:"state"` // pending | dispatched | running | done | failed | cancelled | needs_human
	Owner       string         `json:"owner,omitempty"`
	LeaseUntil  int64          `json:"lease_until,omitempty"`
	Attempt     int            `json:"attempt"`
	CreatedAt   int64          `json:"created_at"`
	UpdatedAt   int64          `json:"updated_at"`
	EventCount  int            `json:"event_count"`
	LastEvent   string         `json:"last_event"`
	NeedsHuman  bool           `json:"needs_human"`
	HumanReason string         `json:"human_reason,omitempty"`
	Detail      map[string]any `json:"detail,omitempty"`
}

// summarizeTask folds a task's events into a BoardTaskSummary.
func summarizeTask(taskID string, events []ledger.Event) BoardTaskSummary {
	sum := BoardTaskSummary{TaskID: taskID, State: "pending"}
	for _, ev := range events {
		sum.EventCount++
		sum.LastEvent = ev.Type
		sum.UpdatedAt = ev.Ts
		if sum.CreatedAt == 0 {
			sum.CreatedAt = ev.Ts
		}
		switch ev.Type {
		case ledger.EvTaskCreated:
			sum.State = "pending"
		case ledger.EvTaskDispatched:
			if sum.State != "needs_human" {
				sum.State = "dispatched"
			}
		case ledger.EvTaskClaimed:
			sum.State = "running"
			sum.Owner = ev.ClientID
			if v, ok := numField(ev.Payload, "lease_until"); ok {
				sum.LeaseUntil = int64(v)
			}
			if v, ok := numField(ev.Payload, "attempt"); ok {
				sum.Attempt = int(v)
			}
			sum.NeedsHuman = false
			sum.HumanReason = ""
		case ledger.EvTaskLeaseRenewed:
			if v, ok := numField(ev.Payload, "lease_until"); ok {
				sum.LeaseUntil = int64(v)
			}
		case ledger.EvTaskProgress:
			if sum.State == "dispatched" || sum.State == "pending" {
				sum.State = "running"
			}
			if v, ok := numField(ev.Payload, "lease_until"); ok {
				sum.LeaseUntil = int64(v)
			}
		case ledger.EvTaskLeaseExpired:
			sum.State = "pending"
			sum.Owner = ""
			sum.LeaseUntil = 0
		case ledger.EvTaskCompleted:
			sum.State = "done"
			sum.Owner = ""
			sum.LeaseUntil = 0
		case ledger.EvTaskFailed:
			sum.State = "failed"
			sum.Owner = ""
			sum.LeaseUntil = 0
		case ledger.EvTaskCancelled:
			sum.State = "cancelled"
			sum.Owner = ""
			sum.LeaseUntil = 0
		case ledger.EvTaskPaused:
			// budget_hold 优先级高于 paused：Progress 熔断后会顺手调 Pause，
			// 若让随后的 task_paused 覆盖状态，白板上就再也看不到「预算破了」。
			if sum.Owner != "" && sum.State != "budget_hold" {
				sum.State = "paused"
			}
		case ledger.EvTaskResumed:
			if sum.Owner != "" {
				sum.State = "running"
			}
		case ledger.EvTaskReassigned:
			if to, ok := ev.Payload["to_client"].(string); ok && to != "" {
				sum.Owner = to
				sum.State = "running"
				sum.LeaseUntil = 0 // 等下一次 claim/progress 事件带回真实 lease
			} else {
				sum.Owner = ""
				sum.State = "pending"
				sum.LeaseUntil = 0
			}
			if v, ok := numField(ev.Payload, "attempt"); ok {
				sum.Attempt = int(v)
			}
		case ledger.EvTaskBudgetExceeded:
			// 熔断态：与 paused 分开 —— paused 是人工暂停（可 resume 继续），
			// budget_hold 是预算破了（要么改预算、要么作废，需要人裁决）。
			sum.State = "budget_hold"
			sum.NeedsHuman = true
			reason := "budget exceeded"
			if r, ok := ev.Payload["reason"].(string); ok && r != "" {
				reason += " (" + r + ")"
			}
			if used, ok := numField(ev.Payload, "used"); ok {
				reason += fmt.Sprintf(": used=%d", int64(used))
			}
			if bv, ok := numField(ev.Payload, "budget"); ok {
				reason += fmt.Sprintf(" budget=%d", int64(bv))
			}
			sum.HumanReason = reason
		case ledger.EvHumanDecisionReq:
			sum.NeedsHuman = true
			if s, ok := ev.Payload["reason"].(string); ok {
				sum.HumanReason = s
			}
		case ledger.EvHumanDecisionMade:
			sum.NeedsHuman = false
			if s, ok := ev.Payload["decision"].(string); ok {
				if sum.Detail == nil {
					sum.Detail = map[string]any{}
				}
				sum.Detail["decision"] = s
			}
			if sum.State == "needs_human" {
				sum.State = "pending"
			}
		}
	}
	return sum
}

// TaskEvents returns the full event history for one task, oldest first.
func (b *Board) TaskEvents(taskID string) ([]ledger.Event, error) {
	all, err := b.ledger.ReadRange(0, 0)
	if err != nil {
		return nil, err
	}
	out := make([]ledger.Event, 0, 16)
	for _, ev := range all {
		if ev.TaskID == taskID {
			out = append(out, ev)
		}
	}
	return out, nil
}

// TaskSummary derives the current state of one task.
func (b *Board) TaskSummary(taskID string) (BoardTaskSummary, bool) {
	events, err := b.TaskEvents(taskID)
	if err != nil || len(events) == 0 {
		return BoardTaskSummary{}, false
	}
	return summarizeTask(taskID, events), true
}

// AllTaskSummaries derives the state of every task that appears in the ledger.
func (b *Board) AllTaskSummaries() []BoardTaskSummary {
	all, err := b.ledger.ReadRange(0, 0)
	if err != nil {
		return nil
	}
	grouped := make(map[string][]ledger.Event)
	order := make([]string, 0, 16)
	for _, ev := range all {
		if ev.TaskID == "" {
			continue
		}
		if _, seen := grouped[ev.TaskID]; !seen {
			order = append(order, ev.TaskID)
		}
		grouped[ev.TaskID] = append(grouped[ev.TaskID], ev)
	}
	out := make([]BoardTaskSummary, 0, len(order))
	for _, id := range order {
		out = append(out, summarizeTask(id, grouped[id]))
	}
	return out
}

// PendingHumanDecisions returns decision requests that have no matching
// human_decision_made event.
func (b *Board) PendingHumanDecisions() []BoardTaskSummary {
	all := b.AllTaskSummaries()
	out := make([]BoardTaskSummary, 0, 4)
	for _, s := range all {
		if s.NeedsHuman {
			out = append(out, s)
		}
	}
	return out
}

// truncateForLedger caps a string destined for an event payload.
// Ledger events are meant to stay human-readable; a 50 KB stack trace in one
// payload would make the log unreadable and inflate every read.
func truncateForLedger(s string, n int) string {
	if n <= 0 || len(s) <= n {
		return s
	}
	// Cut on a rune boundary so multi-byte UTF-8 (Chinese error messages) does
	// not end up with a broken half-character.
	cut := n
	for cut > 0 && s[cut]&0xC0 == 0x80 {
		cut--
	}
	return s[:cut] + fmt.Sprintf("...[truncated %d bytes]", len(s)-cut)
}

// nextLease computes the new lease deadline for a renewal.
//
// It is strictly greater than the previous deadline. Two renewals inside the
// same millisecond would otherwise produce an identical deadline, and a sweep
// running in that window would reclaim a task whose worker is provably alive.
// Monotonicity here is what makes "renewal implies safety" true.
func nextLease(nowMs, prevMs int64, ttl time.Duration) int64 {
	candidate := nowMs + ttl.Milliseconds()
	if candidate <= prevMs {
		return prevMs + 1
	}
	return candidate
}

// ============================================================================
// 任务级 gate（准入 + 裁决）
//
// 设计原则与上面的 claim/lease 一致：**先写事件，再从事件推导状态**，
// 不在内存里存任何可变的 gate 字段。这样 Board 重开、账本重放之后，
// 「这个任务该不该派发」「连续失败几次」的结论完全一致。
// ============================================================================

// gateStreakEscalateAt 是「连续同样失败」升级人工的阈值。
//
// 为什么是 3：failed_ids 完全不变说明模型每次都认为自己改对了、而判据每次都
// 不认 —— 这时候继续自动重试只是在烧 token，大概率是判据本身写错了。
// 连续 3 次就把决定权交回人手里。
const gateStreakEscalateAt = 3

// GateApprove 记录人类对任务门控的审批。必须在派发前调用才有意义。
//
// by 是人类标识（如 "ran"），script 是判据脚本路径，md5 是脚本内容指纹。
// 三个都为空即拒绝写入：一条没有审批人和没有判据的「审批」是审计噪声。
func (b *Board) GateApprove(taskID, by, script, md5, note string) error {
	if taskID == "" || by == "" || script == "" {
		return fmt.Errorf("board: taskID, by and script are required")
	}
	_, err := b.Record(ledger.EvTaskGateApproval, taskID, "", by, map[string]any{
		"by":         by,
		"script":     script,
		"script_md5": md5,
		"note":       note,
	})
	return err
}

// GateAdmitted 判断某任务是否允许派发。
//
// 返回 (admitted, reason)：reason 为空表示放行，非空表示拒绝原因。
//
// 判定顺序是固定的，因为每一步的语义不同：
//  1. 账本里根本没有这个任务 → 拒（未创建就派发一定是调用方 bug）
//  2. 任务没声明门控 → 放行，但**只写一次** task_no_gate 留痕
//  3. 声明了门控但没人审批 → 拒
//  4. 有审批 → 放行
//
// depsBlocked 检查前置任务是否都完成了。
//
// 返回 (reason, blocked)：blocked=false 时 reason 无意义。
//
// 三个刻意的决定：
//  1. deps 为空 → 直接放行。没声明依赖的任务，行为与改动前完全一致 ——
//     这是这次改动的安全底线：不影响任何现有任务。
//  2. 一次性读全量事件后本地分组，而不是对每个 dep 调一次 TaskSummary。
//     后者会对每个依赖各读一遍整个账本，13 个任务 × 3 个依赖 = 39 次全量读。
//  3. 依赖的任务在账本里查不到 → 判为阻塞（fail-closed）。因为这几乎必然
//     是「先派了下游、上游还没建」的顺序错误，让它静静卡在队列里比放过去
//     并发执行更安全；要排查原因可以 curl gate/admitted?task_id=xxx 看到它。
func (b *Board) depsBlocked(deps []string) (string, bool) {
	if len(deps) == 0 {
		return "", false
	}
	want := make(map[string]bool, len(deps))
	for _, d := range deps {
		if d != "" {
			want[d] = true
		}
	}
	if len(want) == 0 {
		return "", false
	}

	all, err := b.ledger.ReadRange(0, 0)
	if err != nil {
		// 账本读失败时不拦。理由：依赖是「顺序约束」，账本故障是「数据层故障」，
		// 让后者连带阻塞整个集群的派发不划算。真出问题 verify 会先报出来。
		return "", false
	}

	byTask := make(map[string][]ledger.Event, len(want))
	for _, ev := range all {
		if want[ev.TaskID] {
			byTask[ev.TaskID] = append(byTask[ev.TaskID], ev)
		}
	}

	blocked := make([]string, 0, len(deps))
	for _, d := range deps {
		if d == "" {
			continue
		}
		evs, ok := byTask[d]
		if !ok || len(evs) == 0 {
			blocked = append(blocked, d+"(unknown)")
			continue
		}
		// 用与白板列表同一个折叠函数，保证「列表上显示 done」和
		// 「这里判定为可派发」永远是同一个结论。
		if st := summarizeTask(d, evs).State; st != "done" {
			blocked = append(blocked, d+"("+st+")")
		}
	}
	if len(blocked) == 0 {
		return "", false
	}
	return "deps not done: " + strings.Join(blocked, ", "), true
}

func (b *Board) GateAdmitted(taskID string) (bool, string) {
	if taskID == "" {
		return false, "task not found in ledger"
	}
	// 锁住「读事件 → 判断是否已有 task_no_gate → 没有才写」这一整段，
	// 否则两个并发派发会各写一条，留痕就变成噪音。
	b.mu.Lock()
	defer b.mu.Unlock()

	events, err := b.TaskEvents(taskID)
	if err != nil || len(events) == 0 {
		return false, "task not found in ledger"
	}

	required := false
	gateScript := ""
	deps := make([]string, 0, 4)
	approvedBy := ""
	hasNoGateEvent := false
	for _, ev := range events {
		switch ev.Type {
		case ledger.EvTaskCreated:
			if v, ok := ev.Payload["dependencies"].([]any); ok {
				for _, item := range v {
					if d, ok := item.(string); ok && d != "" {
						deps = append(deps, d)
					}
				}
			} else if v, ok := ev.Payload["dependencies"].([]string); ok {
				deps = append(deps, v...)
			}
			if v, ok := ev.Payload["gate_required"].(bool); ok {
				required = v
			}
			if v, ok := ev.Payload["gate_script"].(string); ok {
				gateScript = v
			}
		case ledger.EvTaskGateApproval:
			if s, ok := ev.Payload["by"].(string); ok && s != "" {
				approvedBy = s
			} else if ev.Actor != "" {
				approvedBy = ev.Actor
			}
		case ledger.EvTaskNoGate:
			hasNoGateEvent = true
		}
	}

	// 依赖门放在 gate 判定之前：「还没轮到它」比「没审批」更根本。
	// deps 为空时这一步什么都不做，不影响任何现有任务。
	if reason, blocked := b.depsBlocked(deps); blocked {
		return false, reason
	}

	if !required {
		if !hasNoGateEvent {
			_, _ = b.ledger.Append(ledger.Event{
				Type:   ledger.EvTaskNoGate,
				TaskID: taskID,
				Actor:  "server",
				Payload: map[string]any{
					"reason": "task did not declare gate_required",
				},
			})
		}
		return true, ""
	}
	if approvedBy == "" {
		return false, "gate not approved by human"
	}
	// 审批存在即放行。script/gate_script 的比对留给审计端点，不在派发热路径上
	// 阻断 —— 人类可能故意批准一个改了路径的等价判据。
	_ = gateScript
	return true, ""
}

// GateResult 记录一次 gate 执行结果，并返回是否需要重新入队。
//
// 返回 (requeue, streak, err)：
//   - ok=true  → requeue=false, streak=0（任务终态，不会再被派发）
//   - ok=false → requeue=true,  streak=连续相同 failed_ids 的次数
//   - streak >= 3 → 内部调用 NeedsHuman 把任务升级人工
//
// streak 只统计**尾部连续**的 task_gate_result 且 ok=false、failed_ids 完全相同。
// failed_ids 变了说明模型在推进（改对了东西但门还没过），从 1 重新计；
// 完全不变说明模型认为自己改对了而门不认 —— 大概率判据错了，该人来判。
func (b *Board) GateResult(taskID, clientID string, ok bool, failedIDs, outputTail string) (bool, int, error) {
	if taskID == "" {
		return false, 0, fmt.Errorf("board: taskID is required")
	}
	if _, err := b.Record(ledger.EvTaskGateResult, taskID, clientID, clientID, map[string]any{
		"client_id":   clientID,
		"ok":          ok,
		"failed_ids":  failedIDs,
		"output_tail": truncateForLedger(outputTail, 2000),
	}); err != nil {
		return false, 0, err
	}
	if ok {
		return false, 0, nil
	}

	streak := b.gateFailureStreak(taskID)
	if streak >= gateStreakEscalateAt {
		reason := fmt.Sprintf(
			"gate failed %d times with identical failed_ids %q — 判据或任务描述可能有误，需人工裁决",
			streak, failedIDs)
		if err := b.NeedsHuman(taskID, reason, map[string]any{
			"failed_ids": failedIDs,
			"streak":     streak,
			"gate":       "task_level",
		}); err != nil {
			return true, streak, err
		}
	}
	return true, streak, nil
}

// gateFailureStreak 统计尾部连续、ok=false、failed_ids 相同的 gate 结果条数。
func (b *Board) gateFailureStreak(taskID string) int {
	events, err := b.TaskEvents(taskID)
	if err != nil {
		return 0
	}
	streak := 0
	firstFailed := ""
	for i := len(events) - 1; i >= 0; i-- {
		ev := events[i]
		if ev.Type != ledger.EvTaskGateResult {
			break // 尾部连续性被打断
		}
		okv, _ := ev.Payload["ok"].(bool)
		if okv {
			break // 过了门就重新计
		}
		failed, _ := ev.Payload["failed_ids"].(string)
		if streak == 0 {
			firstFailed = failed
			streak = 1
			continue
		}
		if failed != firstFailed {
			break
		}
		streak++
	}
	return streak
}

// RecordTaskCreated 把「任务被创建」这件事写进账本（含 gate 声明）。
//
// 为什么需要它：GateAdmitted 的判定完全从账本推导，如果 task_created 不存在，
// 任何任务都会被判成 "task not found in ledger" 而永远派不出去。
// 幂等：同一 task 已有 task_created 就直接返回 nil，不重复写。
// instructionLen 返回任务指令的长度。
// 远端白板模式下 Instruction 不过线（body 体积），由调用方填 InstructionLen；
// 本地模式下 Instruction 就在手上，直接量。两者都为 0 时返回 0。
func instructionLen(t *reef.Task) int {
	if t == nil {
		return 0
	}
	if n := len(t.Instruction); n > 0 {
		return n
	}
	return t.InstructionLen
}

func (b *Board) RecordTaskCreated(t *reef.Task) error {
	if t == nil || t.ID == "" {
		return fmt.Errorf("board: task is required")
	}
	if _, ok := b.TaskSummary(t.ID); ok {
		return nil
	}
	_, err := b.Record(ledger.EvTaskCreated, t.ID, "", "server", map[string]any{
		"gate_required": t.GateRequired,
		"gate_script":   t.GateScript,
		// instruction 全文不过线（远端模式），但长度要留痕。
		// 本地模式 InstructionLen 为 0，用 len(Instruction) 兜底。
		"instruction_len": instructionLen(t),
		"priority":        t.Priority,
		// 预算声明进账本：这样重启后能从事件恢复，
		// 也让人事后能回答「这个任务当初有没有设预算」。
		"budget_tokens": t.BudgetTokens,
		"max_rounds":    t.MaxRounds,
		"budget_by":     t.BudgetBy,
		// 依赖必须进账本：GateAdmitted 是从事件流读任务声明的，
		// 不落账本 = 派发时看不到依赖 = 依赖形同虚设。
		"dependencies": t.Dependencies,
		// 派发匹配维度也进账本（记忆融合 P3）：预算建议表要按「同类任务」
		// 分组，而「同类」最可靠的定义就是 required_role + required_skills。
		// 没有这两个字段，建议表只能全局取中位数，无法区分
		// 「研究类任务 4.2 万」和「改一个拼写 2 千」。
		"required_role":   t.RequiredRole,
		"required_skills": t.RequiredSkills,
	})
	if err == nil {
		b.mu.Lock()
		b.rememberBudget(t.ID, t.BudgetTokens, t.MaxRounds)
		b.mu.Unlock()
	}
	return err
}

// rememberBudget 把任务的预算声明记进内存缓存（调用方需持写锁）。
func (b *Board) rememberBudget(taskID string, budgetTokens int64, maxRounds int) {
	if taskID == "" {
		return
	}
	if budgetTokens > 0 {
		b.budgets[taskID] = budgetTokens
	}
	if maxRounds > 0 {
		b.maxRounds[taskID] = maxRounds
	}
}

// replayTaskBudgets 从账本恢复每个任务的预算声明。只在 NewBoard 时调用一次。
//
// 为什么不在 Progress 里现扫账本：progress 事件是热路径（每 30 秒一次 ×
// 所有在跑任务），O(n) 扫全账本会把白板拖垮。
func (b *Board) replayTaskBudgets() error {
	events, err := b.ledger.ReadRange(0, 0)
	if err != nil {
		return fmt.Errorf("board: replay task budgets: %w", err)
	}
	for _, ev := range events {
		switch ev.Type {
		case ledger.EvTaskCreated:
			if v, ok := numField(ev.Payload, "budget_tokens"); ok && v > 0 {
				b.budgets[ev.TaskID] = int64(v)
			}
			if v, ok := numField(ev.Payload, "max_rounds"); ok && v > 0 {
				b.maxRounds[ev.TaskID] = int(v)
			}
		case ledger.EvTaskBudgetUpdated:
			if v, ok := numField(ev.Payload, "budget"); ok && v > 0 {
				b.budgets[ev.TaskID] = int64(v)
			}
		case ledger.EvTaskBudgetExceeded:
			// 已经熔断过的任务，重启后不该再重复写一条熔断事件。
			if r, _ := ev.Payload["reason"].(string); r == "rounds" {
				b.roundsHalted[ev.TaskID] = true
			}
		}
	}
	return nil
}

// GateStatus 是 GET /api/v2/board/gate/status 的返回体（供人审计）。
type GateStatus struct {
	TaskID        string `json:"task_id"`
	GateRequired  bool   `json:"gate_required"`
	GateScript    string `json:"gate_script,omitempty"`
	Approved      bool   `json:"approved"`
	ApprovedBy    string `json:"approved_by,omitempty"`
	Streak        int    `json:"streak"`
	LastFailedIDs string `json:"last_failed_ids"`
	NeedsHuman    bool   `json:"needs_human"`
}

// GateStatusOf 从账本推导某任务的 gate 状态（只读，不写事件）。
func (b *Board) GateStatusOf(taskID string) GateStatus {
	st := GateStatus{TaskID: taskID}
	events, err := b.TaskEvents(taskID)
	if err != nil {
		return st
	}
	for _, ev := range events {
		switch ev.Type {
		case ledger.EvTaskCreated:
			if v, ok := ev.Payload["gate_required"].(bool); ok {
				st.GateRequired = v
			}
			if v, ok := ev.Payload["gate_script"].(string); ok {
				st.GateScript = v
			}
		case ledger.EvTaskGateApproval:
			st.Approved = true
			if s, ok := ev.Payload["by"].(string); ok && s != "" {
				st.ApprovedBy = s
			} else if ev.Actor != "" {
				st.ApprovedBy = ev.Actor
			}
		}
	}
	st.Streak = b.gateFailureStreak(taskID)
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Type == ledger.EvTaskGateResult {
			if s, ok := events[i].Payload["failed_ids"].(string); ok {
				st.LastFailedIDs = s
			}
			break
		}
	}
	if sum, ok := b.TaskSummary(taskID); ok {
		st.NeedsHuman = sum.NeedsHuman
	}
	return st
}

// ============================================================================
// 任务换执行者：Pause / Resume / Reassign / Cancel
//
// 生命周期：pending → running ⇄ paused → (resumed | reassigned | cancelled)
// 与 claim/lease 一样遵循同一原则：先写事件、再从事件推导状态，不存可变字段。
// ============================================================================

// pauseLeaseTTL 是暂停期间的租约。取 30 天不是「希望暂停这么久」，而是
// 「让 sweeper 永远不要回收一个人类主动按停的任务」——暂停是人的决策，
// 机器不该撤销它（规格 §10 明确不做 paused 超时自动取消）。
const pauseLeaseTTL = 30 * 24 * time.Hour

// Pause 暂停一个正在执行的任务。
//
// 语义：
//   - 保留 claim（不释放 owner），否则 paused 态推导不出来
//   - lease 延长到 pauseLeaseTTL，防止 sweeper 把暂停的任务收回
//   - 写 EvTaskPaused，payload 记录 by / reason / remaining_lease
//
// clientID 为 "" 表示人类强制暂停（不校验 owner）；非空则必须与当前 owner 一致。
func (b *Board) Pause(taskID, clientID, by, reason string) (bool, error) {
	if taskID == "" {
		return false, fmt.Errorf("board: taskID is required")
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	cur, ok := b.claims[taskID]
	if !ok {
		return false, nil // 没有 claim：幂等返回，不报错
	}
	if clientID != "" && cur.ClientID != clientID {
		return false, nil // 不是你持有的任务，静默拒绝（不写事件）
	}
	if cur.Paused {
		return false, nil // 已经暂停：幂等，不重复写事件
	}

	now := time.Now().UnixMilli()
	remaining := cur.LeaseUntil - now
	leaseUntil := now + pauseLeaseTTL.Milliseconds()
	if _, err := b.ledger.Append(ledger.Event{
		Type:     ledger.EvTaskPaused,
		TaskID:   taskID,
		ClientID: cur.ClientID,
		Actor:    by,
		Payload: map[string]any{
			"by":              by,
			"reason":          reason,
			"remaining_lease": remaining,
			"lease_until":     leaseUntil,
			"pause_ttl_ms":    pauseLeaseTTL.Milliseconds(),
		},
	}); err != nil {
		return false, err
	}
	cur.Paused = true
	cur.LeaseUntil = leaseUntil
	cur.LastRenew = now
	return true, nil
}

// Resume 恢复被暂停的任务。
//
// 语义：
//   - claim.Paused = false
//   - lease 回到正常 TTL（不是延长，是重置为 now + leaseTTL）
//   - 写 EvTaskResumed
func (b *Board) Resume(taskID, clientID, by string) (bool, error) {
	if taskID == "" {
		return false, fmt.Errorf("board: taskID is required")
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	cur, ok := b.claims[taskID]
	if !ok {
		return false, nil
	}
	if !cur.Paused {
		return false, nil // 没暂停：幂等
	}
	if clientID != "" && cur.ClientID != clientID {
		return false, nil
	}

	now := time.Now().UnixMilli()
	leaseUntil := nextLease(now, 0, b.leaseTTL)
	if _, err := b.ledger.Append(ledger.Event{
		Type:     ledger.EvTaskResumed,
		TaskID:   taskID,
		ClientID: cur.ClientID,
		Actor:    by,
		Payload: map[string]any{
			"by":           by,
			"lease_until":  leaseUntil,
			"lease_ttl_ms": b.leaseTTL.Milliseconds(),
		},
	}); err != nil {
		return false, err
	}
	cur.Paused = false
	cur.LeaseUntil = leaseUntil
	cur.LastRenew = now
	return true, nil
}

// Reassign 把一个任务换给另一个执行者。
//
// 前置条件（任一不满足即拒绝，write nothing）：
//   - claim 必须存在
//   - claim 必须处于 Paused 状态（用户规则：运行中不支持换人）
//   - fromClient 非空时必须与当前 owner 一致
//
// toClient 语义（用户确认的 c 方案）：
//   - toClient == ""  → 清空 owner，回 pending，等任意符合 role/skill 的 client 认领
//   - toClient != ""  → 直接设为新 owner，attempt+1，lease = now + leaseTTL
//
// 返回新的 attempt 号；失败返回 0 和 error。
func (b *Board) Reassign(taskID, fromClient, toClient, by, reason string) (int, error) {
	if taskID == "" {
		return 0, fmt.Errorf("board: taskID is required")
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	cur, ok := b.claims[taskID]
	if !ok {
		return 0, fmt.Errorf("board: task %s has no claim", taskID)
	}
	if !cur.Paused {
		return 0, fmt.Errorf("board: task %s is not paused (state must be paused before reassign)", taskID)
	}
	if fromClient != "" && cur.ClientID != fromClient {
		return 0, fmt.Errorf("board: task %s is held by %s, not %s", taskID, cur.ClientID, fromClient)
	}

	now := time.Now().UnixMilli()
	// attempt 走高水位表（与 Claim 一致），否则新执行者拿到的 attempt 可能比旧的小。
	attempt := b.attempts[taskID] + 1
	if attempt <= cur.Attempt {
		attempt = cur.Attempt + 1
	}
	if attempt > b.attempts[taskID] {
		b.attempts[taskID] = attempt
	}
	prev := cur.ClientID

	if toClient == "" {
		// 清回 pending：先写事件，再删本地 claim。
		if _, err := b.ledger.Append(ledger.Event{
			Type:     ledger.EvTaskReassigned,
			TaskID:   taskID,
			ClientID: "",
			Actor:    by,
			Payload: map[string]any{
				"from_client": prev,
				"to_client":   "",
				"by":          by,
				"reason":      reason,
				"attempt":     attempt,
			},
		}); err != nil {
			return 0, err
		}
		delete(b.claims, taskID)
		delete(b.lastProgress, taskID)
		delete(b.lastLeaseLog, taskID)
		return attempt, nil
	}

	leaseUntil := now + b.leaseTTL.Milliseconds()
	if _, err := b.ledger.Append(ledger.Event{
		Type:     ledger.EvTaskReassigned,
		TaskID:   taskID,
		ClientID: toClient,
		Actor:    by,
		Payload: map[string]any{
			"from_client":  prev,
			"to_client":    toClient,
			"by":           by,
			"reason":       reason,
			"attempt":      attempt,
			"lease_until":  leaseUntil,
			"lease_ttl_ms": b.leaseTTL.Milliseconds(),
		},
	}); err != nil {
		return 0, err
	}
	cur.ClientID = toClient
	cur.Paused = false
	cur.ClaimedAt = now
	cur.LastRenew = now
	cur.LeaseUntil = leaseUntil
	cur.Attempt = attempt
	return attempt, nil
}

// Cancel 终止任务（不是暂停）。与 Pause 的区别：Cancel 之后任务不可恢复。
//
// 无 claim 时也写事件 —— 用于终止还没人认领的任务。
func (b *Board) Cancel(taskID, by, reason string) error {
	if taskID == "" {
		return fmt.Errorf("board: taskID is required")
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	prev := ""
	if cur, ok := b.claims[taskID]; ok {
		prev = cur.ClientID
	}
	if _, err := b.ledger.Append(ledger.Event{
		Type:     ledger.EvTaskCancelled,
		TaskID:   taskID,
		ClientID: prev,
		Actor:    by,
		Payload: map[string]any{
			"by":              by,
			"reason":          reason,
			"previous_client": prev,
		},
	}); err != nil {
		return err
	}
	delete(b.claims, taskID)
	delete(b.lastProgress, taskID)
	delete(b.lastLeaseLog, taskID)
	return nil
}

// ============================================================================
// Agent 注册表：账本记静态信息，内存记活着/在干什么
//
// 为什么分开：三个 agent 每 30 秒一次心跳 = 一天 8640 条。心跳写账本会让
// append-only 日志变成心跳日志，verify 越来越慢，而审计价值为零 —— 谁在乎
// 三个月前某秒小兮还在线？真正要审计的是「谁什么时候加入、带什么能力、什么时候退出」。
// ============================================================================

// replayAgents 把账本里的 agent 事件折叠进 b.agents。只在 NewBoard 时调用一次。
//
// agent 事件刻意不带 TaskID（agent_id 放在 payload 里）：这样 AllTaskSummaries
// 不会把 agent 当成任务，按 task_id 过滤事件时也不会混进 agent 事件。
func (b *Board) replayAgents() error {
	events, err := b.ledger.ReadRange(0, 0)
	if err != nil {
		return fmt.Errorf("board: replay agents: %w", err)
	}
	for _, ev := range events {
		switch ev.Type {
		case ledger.EvAgentAnnounced:
			raw, mErr := json.Marshal(ev.Payload)
			if mErr != nil {
				continue
			}
			var a AgentAnnounce
			if uErr := json.Unmarshal(raw, &a); uErr != nil || a.AgentID == "" {
				continue
			}
			hash, _ := ev.Payload["static_hash"].(string)
			b.agents[a.AgentID] = &agentRecord{
				Announce:    a,
				StaticHash:  hash,
				AnnouncedAt: ev.Ts,
				// announce 本身就是一次「我还活着」的证据。
				LastSeen: ev.Ts,
			}
		case ledger.EvAgentRetired:
			id, _ := ev.Payload["agent_id"].(string)
			if id != "" {
				delete(b.agents, id)
			}
		}
	}
	return nil
}

// staticHash 是 agent 静态信息的指纹（sha256 前 16 个 hex 字符）。
//
// 只覆盖 display / addresses / skills / executors / version：
//   - Caps 会随内存/负载变化，算进去会让每次重启都写一条事件；
//   - AgentID 是主键，不参与比较。
//
// 数组先排序：LookPath 的返回顺序或配置里地址的顺序变了但集合没变，
// 不应该被当成「静态信息变了」而写一条新事件。
func (a AgentAnnounce) staticHash() string {
	type staticInfo struct {
		Display   string         `json:"display"`
		Addresses []AgentAddress `json:"addresses"`
		Skills    []string       `json:"skills"`
		Executors []string       `json:"executors"`
		Version   string         `json:"version"`
	}
	addrs := append([]AgentAddress(nil), a.Addresses...)
	sort.Slice(addrs, func(i, j int) bool {
		if addrs[i].Kind != addrs[j].Kind {
			return addrs[i].Kind < addrs[j].Kind
		}
		if addrs[i].Host != addrs[j].Host {
			return addrs[i].Host < addrs[j].Host
		}
		return addrs[i].Port < addrs[j].Port
	})
	skills := append([]string(nil), a.Skills...)
	sort.Strings(skills)
	execs := append([]string(nil), a.Executors...)
	sort.Strings(execs)
	raw, err := json.Marshal(staticInfo{
		Display:   a.Display,
		Addresses: addrs,
		Skills:    skills,
		Executors: execs,
		Version:   a.Version,
	})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])[:16]
}

// announce 是 Announce 的内部实现，额外告诉调用方「本次是否真的写了事件」。
// HTTP 端点需要 changed 字段；接口方法只需要 error。
func (b *Board) announce(a AgentAnnounce) (bool, error) {
	if a.AgentID == "" {
		return false, fmt.Errorf("board: agent_id is required")
	}
	hash := a.staticHash()

	b.mu.Lock()
	defer b.mu.Unlock()

	if cur, ok := b.agents[a.AgentID]; ok && cur.StaticHash == hash {
		// 幂等命中：静态信息一字未变。只把 last_seen 往前推（这次 announce
		// 本身就是活着 的证据），不写事件 —— 账本是「变更日志」，不是「启动日志」。
		cur.LastSeen = time.Now().UnixMilli()
		return false, nil
	}

	payload := map[string]any{
		"agent_id":    a.AgentID,
		"display":     a.Display,
		"addresses":   a.Addresses,
		"skills":      a.Skills,
		"executors":   a.Executors,
		"version":     a.Version,
		"caps":        a.Caps,
		"static_hash": hash,
	}
	ev, err := b.ledger.Append(ledger.Event{
		Type:    ledger.EvAgentAnnounced,
		Actor:   a.AgentID,
		Payload: payload,
	})
	if err != nil {
		return false, err
	}
	rec := b.agents[a.AgentID]
	if rec == nil {
		rec = &agentRecord{}
		b.agents[a.AgentID] = rec
	}
	rec.Announce = a
	rec.StaticHash = hash
	rec.AnnouncedAt = ev.Ts
	rec.LastSeen = ev.Ts
	return true, nil
}

// Announce 记录 agent 静态信息。static_hash 未变时不写事件（幂等）。
//
// 返回 error 表示账本写入失败 —— 调用方必须打日志：注册失败意味着其他 agent
// 查不到自己，这是运维要知道的事，不能静默。
func (b *Board) Announce(a AgentAnnounce) error {
	_, err := b.announce(a)
	return err
}

// AgentHeartbeat 只更新内存状态，不写账本。未知 agent 静默忽略（不报错、不建记录）。
//
// 静默忽略的原因：心跳是周期性广播，一个已经 retire 的 agent 在退出前多发一次
// 心跳是正常的竞态，把它变成错误只会制造噪音。
func (b *Board) AgentHeartbeat(agentID string, activeTasks []string, load int) {
	if agentID == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	rec, ok := b.agents[agentID]
	if !ok {
		return
	}
	rec.LastSeen = time.Now().UnixMilli()
	rec.Load = load
	// 拷贝一份：调用方可能复用同一个切片。
	rec.ActiveTasks = append([]string(nil), activeTasks...)
}

// Retire 记录 agent 主动退出，并从注册表移除。
//
// 没有独立方法的活，EvAgentRetired 常量就永远没有写入者 —— 那是死代码。
func (b *Board) Retire(agentID, reason string) error {
	if agentID == "" {
		return fmt.Errorf("board: agent_id is required")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, err := b.ledger.Append(ledger.Event{
		Type:  ledger.EvAgentRetired,
		Actor: agentID,
		Payload: map[string]any{
			"agent_id": agentID,
			"reason":   reason,
		},
	}); err != nil {
		return err
	}
	delete(b.agents, agentID)
	return nil
}

// view 把静态信息与动态状态合并成一个对外视图。
// 注意 caps/addresses 都是账本里那份的快照，不做深拷贝以外的加工。
func (r *agentRecord) view(nowMs int64) AgentView {
	v := AgentView{
		AgentID:     r.Announce.AgentID,
		Display:     r.Announce.Display,
		Addresses:   append([]AgentAddress(nil), r.Announce.Addresses...),
		Skills:      append([]string(nil), r.Announce.Skills...),
		Executors:   append([]string(nil), r.Announce.Executors...),
		Version:     r.Announce.Version,
		Caps:        r.Announce.Caps,
		AnnouncedAt: r.AnnouncedAt,
		LastSeenMs:  r.LastSeen,
		Load:        r.Load,
		ActiveTasks: append([]string{}, r.ActiveTasks...),
	}
	v.Online = r.LastSeen > 0 && nowMs-r.LastSeen <= agentOnlineWindow.Milliseconds()
	return v
}

// Agents 返回全部 agent 的合并视图，按 display 排序（同 display 用 agent_id 兜底，
// 保证输出稳定 —— 否则 map 遍历顺序会让前端每次刷新都换位置）。
func (b *Board) Agents() []AgentView {
	b.mu.RLock()
	defer b.mu.RUnlock()
	now := time.Now().UnixMilli()
	out := make([]AgentView, 0, len(b.agents))
	for _, rec := range b.agents {
		out = append(out, rec.view(now))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Display != out[j].Display {
			return out[i].Display < out[j].Display
		}
		return out[i].AgentID < out[j].AgentID
	})
	return out
}

// Agent 返回单个 agent 的视图。
func (b *Board) Agent(agentID string) (AgentView, bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	rec, ok := b.agents[agentID]
	if !ok {
		return AgentView{}, false
	}
	return rec.view(time.Now().UnixMilli()), true
}
