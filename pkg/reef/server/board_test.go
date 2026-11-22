package server

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"sync"
	"testing"
	"time"

	"github.com/zhazhaku/reef/pkg/reef"
	"github.com/zhazhaku/reef/pkg/reef/ledger"
)

func newTestBoard(t *testing.T) *Board {
	t.Helper()
	b, err := NewBoard(BoardOptions{Dir: t.TempDir(), LeaseTTL: 15 * time.Minute})
	if err != nil {
		t.Fatalf("NewBoard: %v", err)
	}
	t.Cleanup(func() { b.Close() })
	return b
}

// TestClaimIsAtomic is the core guarantee behind "who runs this task": with no
// pre-assigned ownership, the claim itself must be the single adjudication
// point. If two clients could both win, the whole pull model is unsafe.
func TestClaimIsAtomic(t *testing.T) {
	b := newTestBoard(t)
	const n = 16
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		wins  []string
		loses int
	)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			client := "client-" + string(rune('A'+i))
			<-start
			ok, _, err := b.Claim("task-1", client, 0)
			if err != nil {
				t.Errorf("claim err: %v", err)
				return
			}
			mu.Lock()
			if ok {
				wins = append(wins, client)
			} else {
				loses++
			}
			mu.Unlock()
		}(i)
	}
	close(start)
	wg.Wait()

	if len(wins) != 1 {
		t.Fatalf("%d clients won the same claim, want exactly 1 (winners=%v)", len(wins), wins)
	}
	if loses != n-1 {
		t.Fatalf("losers = %d, want %d", loses, n-1)
	}
	claim, ok := b.ClaimOf("task-1")
	if !ok || claim.ClientID != wins[0] {
		t.Fatalf("stored claim = %+v (want %s)", claim, wins[0])
	}
	if claim.LeaseUntil <= time.Now().UnixMilli() {
		t.Fatalf("lease_until is not in the future: %d", claim.LeaseUntil)
	}
}

// TestProgressRenewsLease — a working client must never need a separate
// heartbeat; progress IS the heartbeat.
func TestProgressRenewsLease(t *testing.T) {
	b := newTestBoard(t)
	if ok, _, err := b.Claim("t", "c1", 0); err != nil || !ok {
		t.Fatalf("claim: ok=%v err=%v", ok, err)
	}
	before, _ := b.ClaimOf("t")

	// Progress inside the throttle window still renews the lease even when the
	// event itself is not persisted — renewal must not depend on throttling.
	b.Progress("t", "c1", "still working", nil)

	after, _ := b.ClaimOf("t")
	if after.LeaseUntil < before.LeaseUntil {
		t.Fatalf("lease went backwards: %d -> %d", before.LeaseUntil, after.LeaseUntil)
	}
	if after.LastRenew < before.LastRenew {
		t.Fatalf("last_renew went backwards")
	}
}

// TestProgressFromWrongClientDoesNotRenew guards against a stale client
// extending a lease it no longer owns.
func TestProgressFromWrongClientDoesNotRenew(t *testing.T) {
	b := newTestBoard(t)
	if ok, _, _ := b.Claim("t", "c1", 0); !ok {
		t.Fatal("claim failed")
	}
	before, _ := b.ClaimOf("t")
	b.Progress("t", "intruder", "hello", nil)
	after, _ := b.ClaimOf("t")
	if after.LeaseUntil != before.LeaseUntil {
		t.Fatalf("lease extended by a non-owner: %d -> %d", before.LeaseUntil, after.LeaseUntil)
	}
	if after.ClientID != "c1" {
		t.Fatalf("owner changed to %s", after.ClientID)
	}
}

// TestSweepExpiredReclaims simulates the "client died mid-task" case that
// currently requires manual cancellation.
func TestSweepExpiredReclaims(t *testing.T) {
	b := newTestBoard(t)
	if ok, _, _ := b.Claim("t", "dead-client", 0); !ok {
		t.Fatal("claim failed")
	}
	// Sweep at a time far past the lease.
	expired := b.SweepExpired(time.Now().Add(20 * time.Minute).UnixMilli())
	if len(expired) != 1 || expired[0] != "t" {
		t.Fatalf("expired = %v, want [t]", expired)
	}
	if _, ok := b.ClaimOf("t"); ok {
		t.Fatal("claim survived expiry")
	}
	// A second sweep must be a no-op (no double expiry events).
	if again := b.SweepExpired(time.Now().Add(30 * time.Minute).UnixMilli()); len(again) != 0 {
		t.Fatalf("second sweep expired %v, want none", again)
	}
	// And someone else can now take it.
	if ok, holder, _ := b.Claim("t", "alive-client", 0); !ok {
		t.Fatalf("re-claim failed, holder=%s", holder)
	}
}

// TestRestartRebuildsClaims is what makes a server restart non-destructive.
func TestRestartRebuildsClaims(t *testing.T) {
	dir := t.TempDir()
	b1, err := NewBoard(BoardOptions{Dir: dir, LeaseTTL: 15 * time.Minute})
	if err != nil {
		t.Fatalf("NewBoard: %v", err)
	}
	if ok, _, _ := b1.Claim("task-r", "worker-7", 0); !ok {
		t.Fatal("claim failed")
	}
	want, _ := b1.ClaimOf("task-r")
	if err := b1.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	b2, err := NewBoard(BoardOptions{Dir: dir, LeaseTTL: 15 * time.Minute})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer b2.Close()

	got, ok := b2.ClaimOf("task-r")
	if !ok {
		t.Fatal("claim lost across restart — ledger replay is broken")
	}
	if got.ClientID != want.ClientID || got.LeaseUntil != want.LeaseUntil {
		t.Fatalf("replayed claim = %+v, want %+v", got, want)
	}
}

// TestFinishClearsClaim ensures a completed task does not keep a lease alive.
func TestFinishClearsClaim(t *testing.T) {
	b := newTestBoard(t)
	if ok, _, _ := b.Claim("t", "c1", 0); !ok {
		t.Fatal("claim failed")
	}
	if err := b.Finish("t", "c1", true, map[string]any{"result_len": 42}); err != nil {
		t.Fatalf("finish: %v", err)
	}
	if _, ok := b.ClaimOf("t"); ok {
		t.Fatal("claim survived completion")
	}
	sum, ok := b.TaskSummary("t")
	if !ok {
		t.Fatal("task missing from ledger")
	}
	if sum.State != "done" {
		t.Fatalf("state = %q, want done", sum.State)
	}
}

// TestTaskSummaryStateMachine walks a task through its lifecycle and checks the
// derived state matches at each step. State is computed, never stored, so a
// regression here means the log no longer tells the truth.
func TestTaskSummaryStateMachine(t *testing.T) {
	b := newTestBoard(t)
	must := func(err error) {
		if err != nil {
			t.Fatalf("record: %v", err)
		}
	}

	must(func() error {
		_, err := b.Record(ledger.EvTaskCreated, "s1", "", "server", map[string]any{"instruction_len": 100})
		return err
	}())
	if s, _ := b.TaskSummary("s1"); s.State != "pending" {
		t.Fatalf("after create: %q", s.State)
	}

	if ok, _, _ := b.Claim("s1", "cA", 0); !ok {
		t.Fatal("claim failed")
	}
	if s, _ := b.TaskSummary("s1"); s.State != "running" || s.Owner != "cA" {
		t.Fatalf("after claim: state=%q owner=%q", s.State, s.Owner)
	}

	b.Progress("s1", "cA", "half way", map[string]any{"progress_percent": 50})
	if s, _ := b.TaskSummary("s1"); s.State != "running" {
		t.Fatalf("after progress: %q", s.State)
	}

	// Lease expires -> back to pending, owner cleared.
	b.SweepExpired(time.Now().Add(30 * time.Minute).UnixMilli())
	if s, _ := b.TaskSummary("s1"); s.State != "pending" || s.Owner != "" {
		t.Fatalf("after expiry: state=%q owner=%q", s.State, s.Owner)
	}
	// Attempt number must have advanced, so "how many workers tried this" is
	// answerable from the log rather than guessed.
	if s, _ := b.TaskSummary("s1"); s.Attempt < 1 {
		t.Fatalf("attempt = %d, want >=1", s.Attempt)
	}

	if ok, _, _ := b.Claim("s1", "cB", 0); !ok {
		t.Fatal("re-claim failed")
	}
	if err := b.Finish("s1", "cB", true, nil); err != nil {
		t.Fatalf("finish: %v", err)
	}
	if s, _ := b.TaskSummary("s1"); s.State != "done" {
		t.Fatalf("after finish: %q", s.State)
	}
	if s, _ := b.TaskSummary("s1"); s.Attempt < 2 {
		t.Fatalf("attempt after retry = %d, want >=2", s.Attempt)
	}
}

// TestNeedsHumanGateEscape is the escape hatch the user asked for: when a gate
// cannot decide, the task must surface for a human instead of the server
// quietly picking an answer.
func TestNeedsHumanGateEscape(t *testing.T) {
	b := newTestBoard(t)
	if ok, _, _ := b.Claim("h1", "c1", 0); !ok {
		t.Fatal("claim failed")
	}
	if err := b.NeedsHuman("h1", "gate cannot decide: two artifacts both pass", map[string]any{
		"candidates": []any{"hash-abc", "hash-def"},
	}); err != nil {
		t.Fatalf("NeedsHuman: %v", err)
	}

	pending := b.PendingHumanDecisions()
	if len(pending) != 1 || pending[0].TaskID != "h1" {
		t.Fatalf("pending = %+v", pending)
	}
	if pending[0].HumanReason == "" {
		t.Fatal("human_reason is empty")
	}

	if err := b.Decide("h1", "pick", "hash-abc", "user"); err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if got := b.PendingHumanDecisions(); len(got) != 0 {
		t.Fatalf("still pending after decision: %+v", got)
	}
}

// TestProgressThrottle keeps the ledger readable: a chatty worker must not be
// able to bury real events under progress spam.
func TestProgressThrottle(t *testing.T) {
	b, err := NewBoard(BoardOptions{
		Dir:         t.TempDir(),
		LeaseTTL:    15 * time.Minute,
		ProgressGap: time.Hour, // guarantee throttling within the test
	})
	if err != nil {
		t.Fatalf("NewBoard: %v", err)
	}
	defer b.Close()

	if ok, _, _ := b.Claim("p", "c1", 0); !ok {
		t.Fatal("claim failed")
	}
	before := len(b.Ledger().Since(0))
	for i := 0; i < 20; i++ {
		b.Progress("p", "c1", "tick", nil)
	}
	after := len(b.Ledger().Since(0))
	// Exactly one progress event should have been persisted.
	if after-before != 1 {
		t.Fatalf("persisted %d progress events, want 1", after-before)
	}
}

// TestAllTaskSummariesGroupsByTask makes sure one task's events never leak into
// another's derived state.
func TestAllTaskSummariesGroupsByTask(t *testing.T) {
	b := newTestBoard(t)
	if ok, _, _ := b.Claim("A", "c1", 0); !ok {
		t.Fatal("claim A failed")
	}
	if ok, _, _ := b.Claim("B", "c2", 0); !ok {
		t.Fatal("claim B failed")
	}
	if err := b.Finish("A", "c1", true, nil); err != nil {
		t.Fatal(err)
	}

	sums := b.AllTaskSummaries()
	byID := map[string]BoardTaskSummary{}
	for _, s := range sums {
		byID[s.TaskID] = s
	}
	if byID["A"].State != "done" {
		t.Fatalf("A state = %q", byID["A"].State)
	}
	if byID["B"].State != "running" || byID["B"].Owner != "c2" {
		t.Fatalf("B state=%q owner=%q", byID["B"].State, byID["B"].Owner)
	}
}

// TestRenewPreventsReclaim proves the heartbeat path does what it is for:
// a live worker that keeps renewing is never reclaimed, even past the original
// lease deadline. Without this, a 30-minute task would be stolen at minute 15.
func TestRenewPreventsReclaim(t *testing.T) {
	b := newTestBoard(t)
	if ok, _, _ := b.Claim("long", "worker", 0); !ok {
		t.Fatal("claim failed")
	}
	original, _ := b.ClaimOf("long")

	// Advance 10 minutes and renew (as a heartbeat would).
	ok, err := b.Renew("long", "worker")
	if err != nil || !ok {
		t.Fatalf("renew: ok=%v err=%v", ok, err)
	}
	renewed, _ := b.ClaimOf("long")
	if renewed.LeaseUntil < original.LeaseUntil {
		t.Fatalf("renew shortened the lease")
	}

	// The original deadline has passed, but the renewed one has not.
	atOriginalDeadline := original.LeaseUntil + 1
	expired := b.SweepExpired(atOriginalDeadline)
	if len(expired) != 0 {
		t.Fatalf("renewed claim was reclaimed: %v", expired)
	}
	if _, still := b.ClaimOf("long"); !still {
		t.Fatal("claim disappeared despite renewal")
	}
}

// TestRenewAfterExpiryIsRejected makes sure a worker that comes back too late
// learns it lost the task instead of silently continuing to write results.
func TestRenewAfterExpiryIsRejected(t *testing.T) {
	b := newTestBoard(t)
	if ok, _, _ := b.Claim("gone", "slow-worker", 0); !ok {
		t.Fatal("claim failed")
	}
	b.SweepExpired(time.Now().Add(20 * time.Minute).UnixMilli())

	ok, err := b.Renew("gone", "slow-worker")
	if err != nil {
		t.Fatalf("renew err: %v", err)
	}
	if ok {
		t.Fatal("renew succeeded on an expired claim — the worker would keep writing into a task it lost")
	}
	// And the task is claimable by someone else, with attempt advanced.
	if ok, _, _ := b.Claim("gone", "fast-worker", 0); !ok {
		t.Fatal("re-claim failed")
	}
	sum, _ := b.TaskSummary("gone")
	if sum.Attempt < 2 {
		t.Fatalf("attempt = %d, want >=2", sum.Attempt)
	}
}

// ============================================================================
// 任务换执行者：Pause / Resume / Reassign / Cancel + fencing
// ============================================================================

func mustClaim(t *testing.T, b *Board, taskID, clientID string) {
	t.Helper()
	ok, holder, err := b.Claim(taskID, clientID, 0)
	if err != nil {
		t.Fatalf("claim %s/%s: %v", taskID, clientID, err)
	}
	if !ok {
		t.Fatalf("claim %s by %s lost to %q", taskID, clientID, holder)
	}
}

// 1. pause 后 claim 还在、Paused=true、lease 被延长到 > now + 29 天
func TestPauseKeepsClaim(t *testing.T) {
	b := newTestBoard(t)
	mustClaim(t, b, "t", "A")

	ok, err := b.Pause("t", "", "ran", "checking something")
	if err != nil || !ok {
		t.Fatalf("Pause = (%v,%v), want (true,nil)", ok, err)
	}
	c, exists := b.ClaimOf("t")
	if !exists {
		t.Fatal("claim disappeared after pause — paused 态将推导不出来")
	}
	if !c.Paused {
		t.Fatal("claim.Paused = false, want true")
	}
	if c.ClientID != "A" {
		t.Fatalf("owner changed to %q", c.ClientID)
	}
	cutoff := time.Now().Add(29 * 24 * time.Hour).UnixMilli()
	if c.LeaseUntil <= cutoff {
		t.Fatalf("lease_until = %d, want > now+29d = %d (sweeper 会回收暂停任务)", c.LeaseUntil, cutoff)
	}
}

// 2. 连续 pause 两次只写一条事件
func TestPauseIdempotent(t *testing.T) {
	b := newTestBoard(t)
	mustClaim(t, b, "t", "A")

	if ok, _ := b.Pause("t", "", "ran", "first"); !ok {
		t.Fatal("first pause rejected")
	}
	if ok, err := b.Pause("t", "", "ran", "second"); ok || err != nil {
		t.Fatalf("second pause = (%v,%v), want (false,nil)", ok, err)
	}
	if n := countEventsOfType(t, b, "t", ledger.EvTaskPaused); n != 1 {
		t.Fatalf("task_paused events = %d, want 1", n)
	}
}

// 3. clientID 不匹配 → false 且无事件
func TestPauseRejectsWrongClient(t *testing.T) {
	b := newTestBoard(t)
	mustClaim(t, b, "t", "A")

	ok, err := b.Pause("t", "B", "ran", "")
	if ok || err != nil {
		t.Fatalf("wrong-client pause = (%v,%v), want (false,nil)", ok, err)
	}
	if n := countEventsOfType(t, b, "t", ledger.EvTaskPaused); n != 0 {
		t.Fatalf("task_paused events = %d, want 0", n)
	}
	if c, _ := b.ClaimOf("t"); c.Paused {
		t.Fatal("claim was paused despite wrong client")
	}
}

// 4. resume 后 Paused=false、lease 约等于 now + 15min
func TestResumeRestoresLease(t *testing.T) {
	b := newTestBoard(t)
	mustClaim(t, b, "t", "A")
	if ok, _ := b.Pause("t", "", "ran", ""); !ok {
		t.Fatal("pause failed")
	}

	before := time.Now().UnixMilli()
	ok, err := b.Resume("t", "", "ran")
	if err != nil || !ok {
		t.Fatalf("Resume = (%v,%v), want (true,nil)", ok, err)
	}
	c, _ := b.ClaimOf("t")
	if c.Paused {
		t.Fatal("Paused still true after resume")
	}
	want := before + (15 * time.Minute).Milliseconds()
	if c.LeaseUntil < want-5000 || c.LeaseUntil > want+5000 {
		t.Fatalf("lease_until = %d, want ≈ %d (now+15min ±5s)", c.LeaseUntil, want)
	}
	if n := countEventsOfType(t, b, "t", ledger.EvTaskResumed); n != 1 {
		t.Fatalf("task_resumed events = %d, want 1", n)
	}
}

// 5. 未暂停直接 reassign → error 且无事件（用户规则核心判据）
func TestReassignRequiresPaused(t *testing.T) {
	b := newTestBoard(t)
	mustClaim(t, b, "t", "A")

	attempt, err := b.Reassign("t", "A", "B", "ran", "")
	if err == nil {
		t.Fatalf("reassign without pause succeeded (attempt=%d) — 运行中不支持换人", attempt)
	}
	if !containsSub(err.Error(), "not paused") {
		t.Fatalf("error = %q, want substring \"not paused\"", err.Error())
	}
	if n := countEventsOfType(t, b, "t", ledger.EvTaskReassigned); n != 0 {
		t.Fatalf("task_reassigned events = %d, want 0（拒绝时必须 write nothing）", n)
	}
	if c, _ := b.ClaimOf("t"); c.ClientID != "A" {
		t.Fatalf("owner changed to %q despite rejection", c.ClientID)
	}
}

// 6. to_client="" → claim 被删、attempt 递增
func TestReassignToEmptyClearsOwner(t *testing.T) {
	b := newTestBoard(t)
	mustClaim(t, b, "t", "A")
	if ok, _ := b.Pause("t", "", "ran", ""); !ok {
		t.Fatal("pause failed")
	}

	attempt, err := b.Reassign("t", "A", "", "ran", "让集群自己挑")
	if err != nil {
		t.Fatalf("reassign to empty: %v", err)
	}
	if attempt <= 1 {
		t.Fatalf("attempt = %d, want > 1 (claim 已占 1)", attempt)
	}
	if _, exists := b.ClaimOf("t"); exists {
		t.Fatal("claim still exists after reassign to empty")
	}
	sum, ok := b.TaskSummary("t")
	if !ok {
		t.Fatal("task summary missing")
	}
	if sum.State != "pending" {
		t.Fatalf("state = %q, want pending", sum.State)
	}
	if sum.Owner != "" {
		t.Fatalf("owner = %q, want empty", sum.Owner)
	}
	if sum.Attempt != attempt {
		t.Fatalf("summary attempt = %d, want %d", sum.Attempt, attempt)
	}
}

// 7. to_client="B" → claim.ClientID=="B"、Paused=false、attempt 递增
func TestReassignToClientSwapsOwner(t *testing.T) {
	b := newTestBoard(t)
	mustClaim(t, b, "t", "A")
	if ok, _ := b.Pause("t", "", "ran", ""); !ok {
		t.Fatal("pause failed")
	}

	attempt, err := b.Reassign("t", "A", "B", "ran", "A 卡住了")
	if err != nil {
		t.Fatalf("reassign: %v", err)
	}
	c, exists := b.ClaimOf("t")
	if !exists {
		t.Fatal("claim missing after reassign to B")
	}
	if c.ClientID != "B" {
		t.Fatalf("owner = %q, want B", c.ClientID)
	}
	if c.Paused {
		t.Fatal("Paused still true after reassign")
	}
	if c.Attempt != attempt {
		t.Fatalf("claim.Attempt = %d, want %d", c.Attempt, attempt)
	}
	if c.LeaseUntil <= time.Now().UnixMilli() {
		t.Fatalf("lease_until = %d is not in the future", c.LeaseUntil)
	}
	sum, _ := b.TaskSummary("t")
	if sum.Owner != "B" || sum.State != "running" {
		t.Fatalf("summary = owner %q state %q, want B/running", sum.Owner, sum.State)
	}
}

// 8. attempt 严格大于之前所有 attempt
func TestReassignAttemptHighWater(t *testing.T) {
	b := newTestBoard(t)
	mustClaim(t, b, "t", "A")
	a1 := 1
	if c, _ := b.ClaimOf("t"); c.Attempt != a1 {
		t.Fatalf("initial attempt = %d, want %d", c.Attempt, a1)
	}

	if _, err := b.Pause("t", "", "ran", ""); err != nil {
		t.Fatalf("pause: %v", err)
	}
	a2, err := b.Reassign("t", "A", "B", "ran", "")
	if err != nil {
		t.Fatalf("reassign 1: %v", err)
	}
	if a2 <= a1 {
		t.Fatalf("attempt after first reassign = %d, want > %d", a2, a1)
	}

	if _, err := b.Pause("t", "", "ran", ""); err != nil {
		t.Fatalf("pause 2: %v", err)
	}
	a3, err := b.Reassign("t", "B", "C", "ran", "")
	if err != nil {
		t.Fatalf("reassign 2: %v", err)
	}
	if a3 <= a2 {
		t.Fatalf("attempt after second reassign = %d, want > %d（高水位失效）", a3, a2)
	}
	if c, _ := b.ClaimOf("t"); c.Attempt != a3 {
		t.Fatalf("claim.Attempt = %d, want %d", c.Attempt, a3)
	}
}

// 9. A 被换成 B 后，A 调 Progress 不产生事件
func TestFencingProgressFromOldOwner(t *testing.T) {
	b := newTestBoard(t)
	mustClaim(t, b, "t", "A")
	if _, err := b.Pause("t", "", "ran", ""); err != nil {
		t.Fatalf("pause: %v", err)
	}
	if _, err := b.Reassign("t", "A", "B", "ran", ""); err != nil {
		t.Fatalf("reassign: %v", err)
	}

	before := countEventsOfType(t, b, "t", ledger.EvTaskProgress)
	b.Progress("t", "A", "我还在跑", nil)
	if after := countEventsOfType(t, b, "t", ledger.EvTaskProgress); after != before {
		t.Fatalf("old owner wrote a progress event (%d → %d)", before, after)
	}
	// 新 owner 的进度必须能写
	b.Progress("t", "B", "我在跑", nil)
	if after := countEventsOfType(t, b, "t", ledger.EvTaskProgress); after != before+1 {
		t.Fatalf("new owner progress was dropped (%d → %d)", before, after)
	}
}

// 10. A 被换成 B 后，A 调 Finish 返回 error，且 B 的 claim 没被删（防本轮修的那个 bug）
func TestFencingFinishFromOldOwner(t *testing.T) {
	b := newTestBoard(t)
	mustClaim(t, b, "t", "A")
	if _, err := b.Pause("t", "", "ran", ""); err != nil {
		t.Fatalf("pause: %v", err)
	}
	if _, err := b.Reassign("t", "A", "B", "ran", ""); err != nil {
		t.Fatalf("reassign: %v", err)
	}

	err := b.Finish("t", "A", true, nil)
	if err == nil {
		t.Fatal("old owner Finish returned nil, want error")
	}
	c, exists := b.ClaimOf("t")
	if !exists {
		t.Fatal("B's claim was deleted by A's Finish — 这就是本轮要修的 bug")
	}
	if c.ClientID != "B" {
		t.Fatalf("owner = %q, want B", c.ClientID)
	}
	if n := countEventsOfType(t, b, "t", ledger.EvTaskCompleted); n != 0 {
		t.Fatalf("task_completed events = %d, want 0（老执行者不能结账）", n)
	}
	// B 自己能正常结账
	if err := b.Finish("t", "B", true, nil); err != nil {
		t.Fatalf("new owner Finish: %v", err)
	}
	if _, exists := b.ClaimOf("t"); exists {
		t.Fatal("claim survived the real completion")
	}
}

// 11. cancel 后 claim 消失、状态 cancelled
func TestCancelRemovesClaim(t *testing.T) {
	b := newTestBoard(t)
	mustClaim(t, b, "t", "A")

	if err := b.Cancel("t", "ran", "不再需要"); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if _, exists := b.ClaimOf("t"); exists {
		t.Fatal("claim survived cancel")
	}
	sum, ok := b.TaskSummary("t")
	if !ok {
		t.Fatal("summary missing")
	}
	if sum.State != "cancelled" {
		t.Fatalf("state = %q, want cancelled", sum.State)
	}
	if sum.Owner != "" {
		t.Fatalf("owner = %q, want empty", sum.Owner)
	}
	// 无 claim 的任务也能取消（终止还没人认领的任务）
	if err := b.Cancel("never-claimed", "ran", "cleanup"); err != nil {
		t.Fatalf("cancel without claim: %v", err)
	}
}

// 12. 重放账本能恢复 Paused 标志与 owner
func TestReplayRestoresPausedState(t *testing.T) {
	dir := t.TempDir()
	b1, err := NewBoard(BoardOptions{Dir: dir, LeaseTTL: 15 * time.Minute})
	if err != nil {
		t.Fatalf("NewBoard: %v", err)
	}
	mustClaim(t, b1, "t", "A")
	if ok, _ := b1.Pause("t", "", "ran", "重放验证"); !ok {
		t.Fatal("pause failed")
	}
	c1, _ := b1.ClaimOf("t")
	wantLease := c1.LeaseUntil
	if err := b1.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	b2, err := NewBoard(BoardOptions{Dir: dir, LeaseTTL: 15 * time.Minute})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = b2.Close() }()

	c2, exists := b2.ClaimOf("t")
	if !exists {
		t.Fatal("claim lost after replay")
	}
	if !c2.Paused {
		t.Fatal("Paused flag lost after replay")
	}
	if c2.ClientID != "A" {
		t.Fatalf("owner after replay = %q, want A", c2.ClientID)
	}
	if c2.LeaseUntil != wantLease {
		t.Fatalf("lease after replay = %d, want %d", c2.LeaseUntil, wantLease)
	}
	if sum, _ := b2.TaskSummary("t"); sum.State != "paused" {
		t.Fatalf("state after replay = %q, want paused", sum.State)
	}

	// 再换一次人并重放：owner 必须是 B
	if _, err := b2.Reassign("t", "A", "B", "ran", ""); err != nil {
		t.Fatalf("reassign: %v", err)
	}
	if err := b2.Close(); err != nil {
		t.Fatalf("close2: %v", err)
	}
	b3, err := NewBoard(BoardOptions{Dir: dir, LeaseTTL: 15 * time.Minute})
	if err != nil {
		t.Fatalf("reopen2: %v", err)
	}
	defer func() { _ = b3.Close() }()
	c3, exists := b3.ClaimOf("t")
	if !exists || c3.ClientID != "B" {
		t.Fatalf("owner after second replay = %+v (want B)", c3)
	}
	if c3.Paused {
		t.Fatal("Paused should be cleared by reassign, and replay must reflect that")
	}
}

// ============================================================================
// Agent 注册表
// ============================================================================

func testAnnounce(agentID string) AgentAnnounce {
	return AgentAnnounce{
		AgentID: agentID,
		Display: "小兮",
		Addresses: []AgentAddress{
			{Kind: "wg", Host: "10.8.0.1", Port: 8081, Priority: 1},
		},
		Skills:    []string{"go", "git", "jq"},
		Executors: []string{"xiaoxi-coder"},
		Version:   "dev+go1.26.2/arm64",
		Caps:      map[string]any{"nproc": 2, "mem_mb": 954},
	}
}

// countAgentEvents 数账本里某类 agent 事件。
// 注意：agent 事件不带 TaskID（agent_id 在 payload 里），所以不能用
// countEventsOfType（那个按 taskID 过滤）。
func countAgentEvents(t *testing.T, b *Board, evType string) int {
	t.Helper()
	all, err := b.Ledger().ReadRange(0, 0)
	if err != nil {
		t.Fatalf("ReadRange: %v", err)
	}
	n := 0
	for _, ev := range all {
		if ev.Type == evType {
			n++
		}
	}
	return n
}

func countAllEvents(t *testing.T, b *Board) int {
	t.Helper()
	all, err := b.Ledger().ReadRange(0, 0)
	if err != nil {
		t.Fatalf("ReadRange: %v", err)
	}
	return len(all)
}

// 1. 首次 announce 写一条 agent_announced
func TestAgentAnnounceWritesEvent(t *testing.T) {
	b := newTestBoard(t)
	if err := b.Announce(testAnnounce("xiaoxi")); err != nil {
		t.Fatalf("Announce: %v", err)
	}
	if n := countAgentEvents(t, b, ledger.EvAgentAnnounced); n != 1 {
		t.Fatalf("agent_announced events = %d, want 1", n)
	}
	v, ok := b.Agent("xiaoxi")
	if !ok {
		t.Fatal("Agent() 查不到刚 announce 的 agent")
	}
	if v.Display != "小兮" {
		t.Fatalf("display = %q", v.Display)
	}
	if len(v.Addresses) != 1 || v.Addresses[0].Kind != "wg" {
		t.Fatalf("addresses = %+v", v.Addresses)
	}
	if len(v.Skills) != 3 {
		t.Fatalf("skills = %v", v.Skills)
	}
	if v.AnnouncedAt <= 0 {
		t.Fatalf("announced_at = %d", v.AnnouncedAt)
	}
}

// 2. 同信息再 announce：事件数不变、changed=false（幂等）
func TestAgentAnnounceIdempotent(t *testing.T) {
	b := newTestBoard(t)
	a := testAnnounce("xiaoxi")

	changed1, err := b.announce(a)
	if err != nil || !changed1 {
		t.Fatalf("first announce = (%v,%v), want (true,nil)", changed1, err)
	}
	changed2, err := b.announce(a)
	if err != nil {
		t.Fatalf("second announce: %v", err)
	}
	if changed2 {
		t.Fatal("第二次相同 announce 报了 changed=true —— 幂等失效（重启 100 次就会写 100 条垃圾事件）")
	}
	if n := countAgentEvents(t, b, ledger.EvAgentAnnounced); n != 1 {
		t.Fatalf("agent_announced events = %d, want 1", n)
	}
	// 再 announce 5 次也一样
	for i := 0; i < 5; i++ {
		if _, err := b.announce(a); err != nil {
			t.Fatalf("announce %d: %v", i, err)
		}
	}
	if n := countAgentEvents(t, b, ledger.EvAgentAnnounced); n != 1 {
		t.Fatalf("after 7 announces, events = %d, want 1", n)
	}
}

// 3. 改了 skills → 写第二条事件
func TestAgentAnnounceChangedWritesEvent(t *testing.T) {
	b := newTestBoard(t)
	a := testAnnounce("xiaoxi")
	if _, err := b.announce(a); err != nil {
		t.Fatalf("first: %v", err)
	}
	a.Skills = []string{"go", "git", "jq", "blender"}
	changed, err := b.announce(a)
	if err != nil || !changed {
		t.Fatalf("changed announce = (%v,%v), want (true,nil)", changed, err)
	}
	if n := countAgentEvents(t, b, ledger.EvAgentAnnounced); n != 2 {
		t.Fatalf("agent_announced events = %d, want 2（变更日志）", n)
	}
	v, _ := b.Agent("xiaoxi")
	if len(v.Skills) != 4 {
		t.Fatalf("skills after change = %v", v.Skills)
	}
}

// 4. 10 次心跳不写账本
func TestAgentHeartbeatDoesNotWriteLedger(t *testing.T) {
	b := newTestBoard(t)
	if err := b.Announce(testAnnounce("xiaoxi")); err != nil {
		t.Fatalf("announce: %v", err)
	}
	before := countAllEvents(t, b)
	for i := 0; i < 10; i++ {
		b.AgentHeartbeat("xiaoxi", []string{"task-1"}, i)
	}
	if after := countAllEvents(t, b); after != before {
		t.Fatalf("心跳写了账本：%d → %d 条事件（应为 0 增长）", before, after)
	}
}

// 5. 在线窗口：90 秒内 online=true，超时 false
func TestAgentOnlineWindow(t *testing.T) {
	b := newTestBoard(t)
	if err := b.Announce(testAnnounce("xiaoxi")); err != nil {
		t.Fatalf("announce: %v", err)
	}
	if v, _ := b.Agent("xiaoxi"); !v.Online {
		t.Fatal("刚 announce 完应为 online")
	}

	b.mu.Lock()
	b.agents["xiaoxi"].LastSeen = time.Now().Add(-89 * time.Second).UnixMilli()
	b.mu.Unlock()
	if v, _ := b.Agent("xiaoxi"); !v.Online {
		t.Fatal("last_seen 89 秒前应为 online（窗口 90s）")
	}

	b.mu.Lock()
	b.agents["xiaoxi"].LastSeen = time.Now().Add(-2 * time.Minute).UnixMilli()
	b.mu.Unlock()
	if v, _ := b.Agent("xiaoxi"); v.Online {
		t.Fatal("last_seen 2 分钟前应为 offline")
	}
}

// 6. view 同时含静态字段与心跳来的动态字段
func TestAgentViewMergesStaticAndLive(t *testing.T) {
	b := newTestBoard(t)
	if err := b.Announce(testAnnounce("xiaoxi")); err != nil {
		t.Fatalf("announce: %v", err)
	}
	b.AgentHeartbeat("xiaoxi", []string{"task-1-x", "task-2-y"}, 2)

	v, ok := b.Agent("xiaoxi")
	if !ok {
		t.Fatal("Agent() 查不到")
	}
	// 静态
	if v.Display != "小兮" || len(v.Skills) != 3 || v.Version == "" {
		t.Fatalf("静态字段丢失: %+v", v)
	}
	if v.Caps["nproc"] != 2 {
		t.Fatalf("caps 丢失: %+v", v.Caps)
	}
	// 动态
	if v.Load != 2 {
		t.Fatalf("load = %d, want 2", v.Load)
	}
	if len(v.ActiveTasks) != 2 || v.ActiveTasks[0] != "task-1-x" {
		t.Fatalf("active_tasks = %v（用户 Q1=b 要求含正在跑的任务 ID）", v.ActiveTasks)
	}
	if !v.Online {
		t.Fatal("心跳后应为 online")
	}
}

// 7. retire 后不再出现在列表里
func TestAgentRetiredRemoved(t *testing.T) {
	b := newTestBoard(t)
	if err := b.Announce(testAnnounce("xiaoxi")); err != nil {
		t.Fatalf("announce: %v", err)
	}
	if len(b.Agents()) != 1 {
		t.Fatalf("agents = %d, want 1", len(b.Agents()))
	}
	if err := b.Retire("xiaoxi", "decommissioned"); err != nil {
		t.Fatalf("Retire: %v", err)
	}
	if len(b.Agents()) != 0 {
		t.Fatalf("retire 后 Agents() 仍有 %d 个", len(b.Agents()))
	}
	if _, ok := b.Agent("xiaoxi"); ok {
		t.Fatal("retire 后 Agent() 仍能查到")
	}
	if n := countAgentEvents(t, b, ledger.EvAgentRetired); n != 1 {
		t.Fatalf("agent_retired events = %d, want 1", n)
	}
}

// 8. 真实 mux：announce → GET /agents 有 1 个 → GET ?id 命中
func TestAgentsHTTP(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	board, err := NewBoard(BoardOptions{Dir: t.TempDir(), Logger: logger})
	if err != nil {
		t.Fatalf("NewBoard: %v", err)
	}
	t.Cleanup(func() { _ = board.Close() })
	srv := httptest.NewServer(NewBoardMux(board, "", logger))
	t.Cleanup(srv.Close)

	var annResp struct {
		OK      bool   `json:"ok"`
		AgentID string `json:"agent_id"`
		Changed bool   `json:"changed"`
		Error   string `json:"error"`
	}
	if code := doJSON(t, http.MethodPost, srv.URL+"/api/v2/board/agents/announce",
		testAnnounce("xiaoxi"), &annResp); code != http.StatusOK || !annResp.OK || !annResp.Changed {
		t.Fatalf("announce: code=%d resp=%+v", code, annResp)
	}

	var listResp struct {
		Agents []AgentView `json:"agents"`
		Count  int         `json:"count"`
	}
	if code := doJSON(t, http.MethodGet, srv.URL+"/api/v2/board/agents", nil, &listResp); code != http.StatusOK {
		t.Fatalf("GET /agents code=%d", code)
	}
	if listResp.Count != 1 || len(listResp.Agents) != 1 || listResp.Agents[0].AgentID != "xiaoxi" {
		t.Fatalf("list = %+v", listResp)
	}

	var one AgentView
	if code := doJSON(t, http.MethodGet, srv.URL+"/api/v2/board/agents?id=xiaoxi", nil, &one); code != http.StatusOK {
		t.Fatalf("GET ?id code=%d", code)
	}
	if one.AgentID != "xiaoxi" || one.Display != "小兮" {
		t.Fatalf("single = %+v", one)
	}

	var miss struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if code := doJSON(t, http.MethodGet, srv.URL+"/api/v2/board/agents?id=nobody", nil, &miss); code != http.StatusOK || miss.OK {
		t.Fatalf("unknown agent: code=%d resp=%+v", code, miss)
	}
	if !containsSub(miss.Error, "unknown agent") {
		t.Fatalf("error = %q", miss.Error)
	}

	// 心跳端点：200 且不改账本
	before := countAgentEvents(t, board, ledger.EvAgentAnnounced)
	if code := doJSON(t, http.MethodPost, srv.URL+"/api/v2/board/agents/heartbeat", map[string]any{
		"agent_id": "xiaoxi", "active_tasks": []string{"task-9"}, "load": 1,
	}, nil); code != http.StatusOK {
		t.Fatalf("heartbeat code=%d", code)
	}
	if after := countAgentEvents(t, board, ledger.EvAgentAnnounced); after != before {
		t.Fatalf("HTTP 心跳写了账本：%d → %d", before, after)
	}
	if v, _ := board.Agent("xiaoxi"); len(v.ActiveTasks) != 1 {
		t.Fatalf("HTTP 心跳没更新 active_tasks: %v", v.ActiveTasks)
	}
}

// 9. 未知 agent 打心跳：不 panic、不建记录、不写账本
func TestAgentHeartbeatUnknownIDIgnored(t *testing.T) {
	b := newTestBoard(t)
	before := countAllEvents(t, b)
	b.AgentHeartbeat("ghost", []string{"t"}, 3)
	b.AgentHeartbeat("", []string{"t"}, 3)
	if after := countAllEvents(t, b); after != before {
		t.Fatalf("未知 agent 心跳写了账本：%d → %d", before, after)
	}
	if len(b.Agents()) != 0 {
		t.Fatalf("未知 agent 心跳建了记录：%v", b.Agents())
	}
}

// 10. 重开 Board：Agents() 仍能返回（从账本折叠）
func TestAgentAnnounceSurvivesReplay(t *testing.T) {
	dir := t.TempDir()
	b1, err := NewBoard(BoardOptions{Dir: dir, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatalf("NewBoard: %v", err)
	}
	a := testAnnounce("xiaoxi")
	if _, err := b1.announce(a); err != nil {
		t.Fatalf("announce: %v", err)
	}
	wantHash := b1.agents["xiaoxi"].StaticHash
	if err := b1.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	b2, err := NewBoard(BoardOptions{Dir: dir, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = b2.Close() }()

	list := b2.Agents()
	if len(list) != 1 || list[0].AgentID != "xiaoxi" {
		t.Fatalf("重开后 agents = %+v, want [xiaoxi]", list)
	}
	if got := b2.agents["xiaoxi"].StaticHash; got != wantHash {
		t.Fatalf("重开后 static_hash = %q, want %q", got, wantHash)
	}
	// 重开后同一份 announce 仍应幂等（hash 从账本恢复，不是靠内存）
	if changed, err := b2.announce(a); err != nil || changed {
		t.Fatalf("重放后 announce = (%v,%v), want (false,nil)", changed, err)
	}
	if n := countAgentEvents(t, b2, ledger.EvAgentAnnounced); n != 1 {
		t.Fatalf("重放后再 announce，事件数 = %d, want 1", n)
	}
}

// 11. 能力实测：collectCaps 必须返回真实资源与（在本机）非空工具集
func TestAgentCapsProbe(t *testing.T) {
	caps := collectCaps()
	if caps.Resources == nil {
		t.Fatal("Resources 为 nil")
	}
	if _, ok := caps.Resources["nproc"]; !ok {
		t.Fatalf("缺 nproc: %v", caps.Resources)
	}
	if _, ok := caps.Resources["os"]; !ok {
		t.Fatalf("缺 os: %v", caps.Resources)
	}
	// 工具集可以为空（极简容器），但不能包含「不存在」的工具
	for _, tool := range caps.Tools {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("collectCaps 报告了不存在的工具 %q", tool)
		}
	}
	t.Logf("measured caps: tools=%v resources=%v", caps.Tools, caps.Resources)
}

// ============================================================================
// 预算熔断（P2）白板侧：T7-T10
// ============================================================================

// newBudgetBoard 建一个带预算声明的 Board（走真实的 RecordTaskCreated）。
func newBudgetBoard(t *testing.T, taskID string, budgetTokens int64, maxRounds int) *Board {
	t.Helper()
	b := newTestBoard(t)
	task := reef.NewTask(taskID, "do the thing", "", nil)
	task.BudgetTokens = budgetTokens
	task.MaxRounds = maxRounds
	task.BudgetBy = "ran"
	if err := b.RecordTaskCreated(task); err != nil {
		t.Fatalf("RecordTaskCreated: %v", err)
	}
	return b
}

// T7：上报 100% → 账本写 task_budget_exceeded，状态变 budget_hold，任务被暂停
func TestProgressWritesExceededEvent(t *testing.T) {
	b := newBudgetBoard(t, "t-budget", 1000, 0)
	mustClaim(t, b, "t-budget", "c1")

	b.Progress("t-budget", "c1", "done spending", map[string]any{
		"tokens_used": int64(1000),
	})

	if n := countEventsOfType(t, b, "t-budget", ledger.EvTaskBudgetExceeded); n != 1 {
		t.Fatalf("task_budget_exceeded events = %d, want 1", n)
	}
	sum, ok := b.TaskSummary("t-budget")
	if !ok {
		t.Fatal("task summary missing")
	}
	if sum.State != "budget_hold" {
		t.Fatalf("state = %q, want budget_hold", sum.State)
	}
	if !sum.NeedsHuman {
		t.Fatal("NeedsHuman = false, want true（熔断要人裁决）")
	}
	// 熔断后应顺手 Pause（规格 §4.2）—— 重新派发也拿不到这个任务
	if c, ok := b.ClaimOf("t-budget"); !ok || !c.Paused {
		t.Fatalf("claim after budget exceeded = %+v, want paused claim", c)
	}
}

// T8：连续报 96% → 只有 1 条 warning，且不熔断
func TestProgressWarnThrottled(t *testing.T) {
	b := newBudgetBoard(t, "t-warn", 1000, 0)

	for i := 0; i < 3; i++ {
		b.Progress("t-warn", "", "almost there", map[string]any{
			"tokens_used": int64(960), // 96%
		})
	}

	if n := countEventsOfType(t, b, "t-warn", ledger.EvTaskBudgetWarning); n != 1 {
		t.Fatalf("task_budget_warning events = %d, want 1（节流失效）", n)
	}
	if n := countEventsOfType(t, b, "t-warn", ledger.EvTaskBudgetExceeded); n != 0 {
		t.Fatalf("task_budget_exceeded events = %d, want 0（96%% 不该熔断）", n)
	}
}

// T9：见到 exceeded 事件 → State=budget_hold + NeedsHuman
func TestSummarizeBudgetHold(t *testing.T) {
	b := newTestBoard(t)
	if _, err := b.Record(ledger.EvTaskBudgetExceeded, "t-hold", "c1", "system", map[string]any{
		"budget": 1000,
		"used":   1200,
		"reason": "tokens",
	}); err != nil {
		t.Fatalf("record exceeded: %v", err)
	}

	sum, ok := b.TaskSummary("t-hold")
	if !ok {
		t.Fatal("task summary missing")
	}
	if sum.State != "budget_hold" {
		t.Fatalf("state = %q, want budget_hold", sum.State)
	}
	if !sum.NeedsHuman {
		t.Fatal("NeedsHuman = false, want true")
	}
	if !containsSub(sum.HumanReason, "used=1200") || !containsSub(sum.HumanReason, "budget=1000") {
		t.Fatalf("human_reason = %q, want used/budget 都在里面", sum.HumanReason)
	}

	// budget_hold 不能被随后的 task_paused 覆盖（Progress 熔断后会顺手 Pause）
	if _, err := b.Record(ledger.EvTaskPaused, "t-hold", "c1", "system", map[string]any{
		"reason": "budget exceeded",
	}); err != nil {
		t.Fatalf("record paused: %v", err)
	}
	sum2, _ := b.TaskSummary("t-hold")
	if sum2.State != "budget_hold" {
		t.Fatalf("state after task_paused = %q, want budget_hold（被 paused 覆盖了）", sum2.State)
	}
}

// T10：attempts ≥ MaxRounds → claim 失败，且只写一条熔断事件
func TestClaimRejectsOverMaxRounds(t *testing.T) {
	b := newBudgetBoard(t, "t-rounds", 0, 2)

	ok1, _, err := b.Claim("t-rounds", "c1", 0)
	if err != nil || !ok1 {
		t.Fatalf("claim#1 = (%v,%v), want (true,nil)", ok1, err)
	}
	if err := b.Release("t-rounds", "c1", "test release"); err != nil {
		t.Fatalf("release: %v", err)
	}

	ok2, _, err := b.Claim("t-rounds", "c1", 0)
	if err != nil || !ok2 {
		t.Fatalf("claim#2 = (%v,%v), want (true,nil)", ok2, err)
	}
	if err := b.Release("t-rounds", "c1", "test release"); err != nil {
		t.Fatalf("release: %v", err)
	}

	// 第三次：attempts=2 >= MaxRounds=2 → 拒绝
	ok3, holder, err := b.Claim("t-rounds", "c1", 0)
	if err != nil {
		t.Fatalf("claim#3 returned error: %v", err)
	}
	if ok3 {
		t.Fatal("claim#3 succeeded, want rejected (attempts >= MaxRounds)")
	}
	if holder != "max rounds reached" {
		t.Fatalf("holder = %q, want \"max rounds reached\"", holder)
	}
	if n := countEventsOfType(t, b, "t-rounds", ledger.EvTaskBudgetExceeded); n != 1 {
		t.Fatalf("task_budget_exceeded events = %d, want 1", n)
	}
	if sum, _ := b.TaskSummary("t-rounds"); sum.State != "budget_hold" {
		t.Fatalf("state = %q, want budget_hold", sum.State)
	}

	// 再撞一次不应重复写事件（账本噪音）
	if ok4, _, _ := b.Claim("t-rounds", "c2", 0); ok4 {
		t.Fatal("claim#4 succeeded, want rejected")
	}
	if n := countEventsOfType(t, b, "t-rounds", ledger.EvTaskBudgetExceeded); n != 1 {
		t.Fatalf("after repeated claim, events = %d, want 1（重复写事件）", n)
	}
}
