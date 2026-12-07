package seahorse

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

// =============================================================================
// CompactUntilUnder iteration cap
// =============================================================================

func TestCompactUntilUnderIterationCap(t *testing.T) {
	// Setup: create a conversation with so many tokens that compaction
	// will never reach the budget. The iteration cap prevents infinite loops.
	//
	// We use a mock CompleteFn that always returns the same content,
	// and a budget of 0 which tokens can never reach.
	// Without the cap, this would loop forever.

	db := openTestDB(t)
	if err := runSchema(db); err != nil {
		t.Fatalf("migration: %v", err)
	}
	s := &Store{db: db}

	conv, _ := s.GetOrCreateConversation(context.Background(), "agent:iter-cap")
	convID := conv.ConversationID

	// Add many messages to ensure there's plenty to compact
	for i := 0; i < 40; i++ {
		m, _ := s.AddMessage(context.Background(), convID, "user",
			"this is a long message with lots of tokens to push context over budget", "", false, 100)
		s.AppendContextMessage(context.Background(), convID, m.ID)
	}

	// A completeFn that always succeeds but returns non-reducing content
	mockComplete := func(ctx context.Context, prompt string, opts CompleteOptions) (string, error) {
		return "Summary that doesn't reduce tokens much.", nil
	}

	ce, cancel := newTestCompactionEngineWithStore(s, mockComplete)
	defer cancel()

	// Use budget=1 so tokens can never reach budget
	// (each message is 100 tokens, so 40 messages = 4000 tokens, budget 1 is unreachable)
	// The function should stop after maxCompactIterations, not loop forever
	ce.config = Config{} // ensure defaults

	result, err := ce.CompactUntilUnder(context.Background(), convID, 1)
	if err != nil {
		// Should not error — should stop gracefully
		t.Fatalf("CompactUntilUnder with budget=0: %v", err)
	}

	// The function should have completed within reasonable time
	// If it exceeded the cap, it would still return (not hang)
	_ = result
}

// =============================================================================
// CompactUntilUnderLimited: wall-clock and round bounds
// =============================================================================

// seedContext fills a conversation with n messages of tokensPerMsg tokens each.
// Tokens matter, not text: compactLeaf accumulates a chunk until LeafChunkTokens
// (20000), so large per-message counts keep each round down to LeafMinFanout (8)
// messages and make multi-round behaviour observable.
func seedContext(t *testing.T, s *Store, sessionKey string, n, tokensPerMsg int) int64 {
	t.Helper()
	conv, err := s.GetOrCreateConversation(context.Background(), sessionKey)
	if err != nil {
		t.Fatalf("conversation: %v", err)
	}
	for i := 0; i < n; i++ {
		m, err := s.AddMessage(context.Background(), conv.ConversationID, "user",
			"message body used to push the context over any budget", "", false, tokensPerMsg)
		if err != nil {
			t.Fatalf("add message: %v", err)
		}
		if err := s.AppendContextMessage(context.Background(), conv.ConversationID, m.ID); err != nil {
			t.Fatalf("append message: %v", err)
		}
	}
	return conv.ConversationID
}

// countingSlowComplete counts calls and honours context cancellation, the way a
// real LLM call does.
func countingSlowComplete(calls *int32, delay time.Duration) CompleteFn {
	return func(ctx context.Context, prompt string, opts CompleteOptions) (string, error) {
		atomic.AddInt32(calls, 1)
		select {
		case <-time.After(delay):
			return "A summary that is long enough to be stored as a leaf summary.", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
}

// TestCompactUntilUnderLimitedRespectsTimeout guards the wall-clock bound: a
// round cap alone is not a time bound. 20 rounds x ~40s of summarization blocked
// a turn for ten-plus minutes — users saw that as "the bot is stuck".
//
// The assertion compares against a control run with a generous deadline: the
// bounded run must make strictly fewer summary calls, which can only happen if
// the deadline actually cut the loop short.
func TestCompactUntilUnderLimitedRespectsTimeout(t *testing.T) {
	db := openTestDB(t)
	if err := runSchema(db); err != nil {
		t.Fatalf("migration: %v", err)
	}
	s := &Store{db: db}

	const perMsg = 2000
	const msgs = 200 // 168 evictable / 24 per leaf => 7 rounds; each round costs 40ms
	var boundedCalls int32
	convID := seedContext(t, s, "agent:limited-timeout", msgs, perMsg)

	ce, cancel := newTestCompactionEngineWithStore(s, countingSlowComplete(&boundedCalls, 40*time.Millisecond))
	defer cancel()

	started := time.Now()
	result, err := ce.CompactUntilUnderLimited(context.Background(), convID, 1, 20, 100*time.Millisecond)
	elapsed := time.Since(started)
	if err != nil {
		t.Fatalf("deadline abort must not be reported as failure: %v", err)
	}
	if result == nil {
		t.Fatal("expected a result even when the deadline hit")
	}
	if result.BelowBudget {
		t.Fatalf("budget 1 is unreachable, BelowBudget must be false")
	}
	if elapsed > 400*time.Millisecond {
		t.Fatalf("deadline not respected: elapsed=%v, want well under 8 rounds x 40ms", elapsed)
	}

	// Control: same shape, generous deadline -> more rounds, more calls.
	var controlCalls int32
	db2 := openTestDB(t)
	if err := runSchema(db2); err != nil {
		t.Fatalf("migration: %v", err)
	}
	s2 := &Store{db: db2}
	convID2 := seedContext(t, s2, "agent:limited-control", msgs, perMsg)
	ce2, cancel2 := newTestCompactionEngineWithStore(s2, countingSlowComplete(&controlCalls, 40*time.Millisecond))
	defer cancel2()

	if _, err := ce2.CompactUntilUnderLimited(context.Background(), convID2, 1, 20, 30*time.Second); err != nil {
		t.Fatalf("control run: %v", err)
	}
	got, ctrl := atomic.LoadInt32(&boundedCalls), atomic.LoadInt32(&controlCalls)
	if got >= ctrl {
		t.Fatalf("deadline had no effect: bounded=%d calls, control=%d calls (bounded must be fewer)", got, ctrl)
	}
}

// TestCompactUntilUnderLimitedRespectsRoundCap is the counterpart: with a
// generous deadline the round cap must stop the loop on its own.
func TestCompactUntilUnderLimitedRespectsRoundCap(t *testing.T) {
	db := openTestDB(t)
	if err := runSchema(db); err != nil {
		t.Fatalf("migration: %v", err)
	}
	s := &Store{db: db}

	const perMsg = 2000
	const msgs = 200 // 20 rounds of 10 messages: enough that only the cap can stop it
	var calls int32
	convID := seedContext(t, s, "agent:limited-cap", msgs, perMsg)

	ce, cancel := newTestCompactionEngineWithStore(s, countingSlowComplete(&calls, 0))
	defer cancel()

	if _, err := ce.CompactUntilUnderLimited(context.Background(), convID, 1, 2, 30*time.Second); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if n := atomic.LoadInt32(&calls); n > 4 {
		t.Fatalf("round cap not respected: %d summarizer calls with maxRounds=2, want <= 4", n)
	}
}
