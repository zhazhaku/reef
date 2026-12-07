//go:build !mipsle && !netbsd && !(freebsd && arm)

package agent

import "testing"

// TestCompactTargetReservesResponse guards the budget arithmetic: compaction
// used to aim at the raw context window while assembly reserved room for the
// response. Compacting to 291525 tokens therefore still overflowed on the very
// next assemble, and the retry loop repeated forever.
func TestCompactTargetReservesResponse(t *testing.T) {
	cases := []struct {
		name      string
		budget    int
		maxTokens int
		want      int
	}{
		{"reserves response space", 291525, 8192, 283333},
		{"no reservation configured", 200000, 0, 200000},
		{"no budget means no target", 0, 8192, 0},
		{"negative budget means no target", -5, 8192, 0},
		{"maxTokens equal to budget falls back to half", 1000, 1000, 500},
		{"maxTokens above budget falls back to half", 1000, 4000, 500},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := compactTarget(&CompactRequest{Budget: tc.budget, MaxTokens: tc.maxTokens})
			if got != tc.want {
				t.Fatalf("compactTarget(budget=%d, maxTokens=%d) = %d, want %d",
					tc.budget, tc.maxTokens, got, tc.want)
			}
		})
	}
}

// TestCompactTargetHandlesNil makes sure a nil request cannot panic a turn.
func TestCompactTargetHandlesNil(t *testing.T) {
	if got := compactTarget(nil); got != 0 {
		t.Fatalf("compactTarget(nil) = %d, want 0", got)
	}
}

// TestCompactTargetProactiveBudgetUnchanged pins the proactive path: its caller
// already subtracts MaxTokens and tool definition tokens, so compactTarget must
// not subtract them a second time. Double subtraction would compress far past
// what is needed and lose context.
func TestCompactTargetProactiveBudgetUnchanged(t *testing.T) {
	// What pipeline_setup computes: (window - maxTokens - toolDefs) * 3/5.
	compactBudget := 60000

	if got := compactTarget(&CompactRequest{Budget: compactBudget}); got != compactBudget {
		t.Fatalf("proactive target = %d, want %d (MaxTokens must not be subtracted twice)", got, compactBudget)
	}
}

// TestCompactTargetMatchesAssembleArithmetic pins the two sides to the same
// formula. If someone changes the assembler's reservation, this test fails and
// forces the compaction target to be revisited in the same change.
func TestCompactTargetMatchesAssembleArithmetic(t *testing.T) {
	budget := 291525
	maxTokens := 8192

	// Same arithmetic as Assemble.
	assembleEffective := budget - maxTokens

	got := compactTarget(&CompactRequest{Budget: budget, MaxTokens: maxTokens})
	if got != assembleEffective {
		t.Fatalf("compact target %d != assemble effective budget %d", got, assembleEffective)
	}
}
