package seahorse

import "time"

// Short-term memory configuration constants — all are experience-based defaults.

const (
	// OrdinalStep is the gap between ordinals in context_items.
	// Insert at midpoint; resequence only when precision exhausted.
	OrdinalStep = 100

	// ContextThreshold is the compaction trigger for the context window.
	ContextThreshold float64 = 0.75 // Compact at 75% of context window
	FreshTailCount   int     = 32   // Recent messages protected from compaction

	// LeafMinFanout is the fanout parameter.
	// Local tuning: upstream 8. Each leaf chunk costs one full LLM call, so a
	// larger fanout means fewer, bigger summaries — roughly 3x fewer calls for
	// the same backlog. Safe because LeafChunkTokens still caps chunk size.
	LeafMinFanout          int = 24 // Min messages per leaf summary
	CondensedMinFanout     int = 4 // Min summaries per condensed
	CondensedMinFanoutHard int = 2 // Min for forced compaction

	// LeafChunkTokens is the token target.
	// Local tuning: upstream 20000. Raised so a single summarization call
	// covers more backlog instead of paying per-chunk latency repeatedly.
	LeafChunkTokens       int = 60000 // Max tokens per leaf chunk
	LeafTargetTokens      int = 1200  // Target tokens for leaf summaries
	CondensedTargetTokens int = 2000  // Target tokens for condensed summaries
	MaxExpandTokens       int = 4000  // Token cap for expansion queries

	// MaxCompactIterations caps CompactUntilUnder to prevent infinite loops.
	// Each iteration reduces ~4x tokens via leaf (8:1) or condensed (4:1) compaction.
	// With a 200k token context window and 75% threshold, ~20 iterations is enough
	// for any realistic scenario. If exceeded, the issue is logged as a warning.
	MaxCompactIterations int = 20

	// CompactUntilUnderSyncRounds is how many compaction rounds run inline on
	// the request path. Two rounds covers the common "just slightly over" case;
	// everything beyond that continues in the background instead of making the
	// user wait. Measured: 20 rounds x ~40s = 10+ minutes of silence.
	CompactUntilUnderSyncRounds int = 2

	// CompactUntilUnderTimeout bounds the inline part of one CompactUntilUnder
	// call. MaxCompactIterations alone is a round count, not a time bound:
	// 20 rounds x 40s = 13 minutes of silence.
	CompactUntilUnderTimeout = 90 * time.Second

	// CompactBackgroundDeadline bounds the background continuation. After this
	// the goroutine stops even if still over budget; the next turn will pick
	// the work up again from wherever it left off.
	CompactBackgroundDeadline = 10 * time.Minute
)
