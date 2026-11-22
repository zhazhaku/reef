package agent

// R2 (A: prefix hashes / B: memory moved out of the system prompt) tests.
//
// Everything here is local and hermetic: no network, no real workspace, no
// provider. Each test builds a ContextBuilder over t.TempDir().

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhazhaku/reef/pkg/providers"
)

// ---------------------------------------------------------------- A helpers

func TestShortHash(t *testing.T) {
	// sha256("abc") = ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad
	if got, want := shortHash("abc"), "ba7816bf"; got != want {
		t.Fatalf("shortHash(abc) = %q, want %q", got, want)
	}
	if got := shortHash(""); got != "" {
		t.Fatalf("shortHash(\"\") = %q, want empty (so an absent prompt stays absent)", got)
	}
	if shortHash("abc") != shortHash("abc") {
		t.Fatal("shortHash is not stable for identical input")
	}
	if shortHash("abc") == shortHash("abd") {
		t.Fatal("shortHash collided on a 1-char change")
	}
}

func TestShortHashMessagesTracksContent(t *testing.T) {
	base := []providers.Message{
		{Role: "user", Content: "q1"},
		{Role: "assistant", Content: "a1"},
	}
	if shortHashMessages(nil) != "" || shortHashMessages([]providers.Message{}) != "" {
		t.Fatal("empty history must hash to empty string")
	}
	h1 := shortHashMessages(base)

	// Same shape, same content -> identical hash (this is what makes the log
	// value usable as a "prefix unchanged" signal).
	if shortHashMessages(base) != h1 {
		t.Fatal("history hash is not stable")
	}

	// Content change -> different hash.
	changed := append([]providers.Message(nil), base...)
	changed[1].Content = "a2"
	if shortHashMessages(changed) == h1 {
		t.Fatal("history hash did not change on content change")
	}

	// Tool-call ids participate in the hash (they are part of the prefix that
	// DeepSeek actually caches).
	withTool := append([]providers.Message(nil), base...)
	withTool[1].ToolCalls = []providers.ToolCall{{ID: "call_1"}}
	if shortHashMessages(withTool) == h1 {
		t.Fatal("history hash ignored tool_call ids")
	}
}

// ---------------------------------------------------------------- B helpers

// newMemoryTestCB builds a ContextBuilder over a temp workspace with a
// MEMORY.md large enough to exercise the R1 truncation budget (>160 KiB).
func newMemoryTestCB(t *testing.T) *ContextBuilder {
	t.Helper()
	ws := t.TempDir()
	memDir := filepath.Join(ws, "memory")
	if err := os.MkdirAll(memDir, 0o755); err != nil {
		t.Fatalf("mkdir memory: %v", err)
	}
	var b strings.Builder
	for i := 0; i < 12000; i++ {
		b.WriteString("记忆条目 alpha beta gamma\n") // ~26 bytes/line
	}
	if err := os.WriteFile(filepath.Join(memDir, "MEMORY.md"), []byte(b.String()), 0o600); err != nil {
		t.Fatalf("write MEMORY.md: %v", err)
	}
	return NewContextBuilder(ws)
}

// B2: memory is injected as a trailing user message carrying the marker.
func TestMemoryInjectedAsTrailingUserMessage(t *testing.T) {
	cb := newMemoryTestCB(t)

	msgs := cb.BuildMessages(nil, "", "hello", nil, "telegram", "chat1", "u1", "Tester")
	if len(msgs) < 2 {
		t.Fatalf("expected at least 2 messages, got %d", len(msgs))
	}
	if msgs[0].Role != "system" {
		t.Fatalf("messages[0].Role = %q, want system", msgs[0].Role)
	}
	// B5 (also asserted separately): memory must not be in the system prompt.
	if strings.Contains(msgs[0].Content, "# Memory") {
		t.Fatal("system prompt still contains a # Memory section")
	}

	memMsg := msgs[len(msgs)-2]
	if memMsg.Role != "user" {
		t.Fatalf("memory message role = %q, want user", memMsg.Role)
	}
	if !strings.HasPrefix(memMsg.Content, memoryMessageMarker) {
		t.Fatalf("memory message does not start with %q: %.60q", memoryMessageMarker, memMsg.Content)
	}
	if !strings.Contains(memMsg.Content, "# Memory") {
		t.Fatal("memory message lost its # Memory heading")
	}
	if !strings.Contains(memMsg.Content, "记忆条目") {
		t.Fatal("memory message does not carry the actual MEMORY.md content")
	}

	// And it must sit immediately before the current user message.
	last := msgs[len(msgs)-1]
	if last.Role != "user" || !strings.Contains(last.Content, "hello") {
		t.Fatalf("last message should be the current user turn, got role=%q content=%.40q",
			last.Role, last.Content)
	}
}

// B3: stale memory messages are stripped from history, and the tool chain that
// surrounded them survives (this is the ordering-sensitive case).
func TestSanitizeHistoryDropsMemoryMessagesAndKeepsToolChain(t *testing.T) {
	hist := []providers.Message{
		{Role: "user", Content: "q1"},
		{Role: "assistant", ToolCalls: []providers.ToolCall{{ID: "call_1"}}},
		{Role: "tool", Content: "result", ToolCallID: "call_1"},
		{Role: "user", Content: memoryMessageMarker + "\n# Memory\n\nstale memory"},
		{Role: "user", Content: "q2"},
	}

	got := sanitizeHistoryForProvider(hist)

	for _, m := range got {
		if strings.HasPrefix(strings.TrimSpace(m.Content), memoryMessageMarker) {
			t.Fatalf("memory message survived sanitize: %.40q", m.Content)
		}
	}
	if len(got) != 4 {
		t.Fatalf("expected 4 messages after dropping 1 memory message, got %d: %+v", len(got), got)
	}
	// assistant(tool_calls) must still be immediately followed by its tool result.
	var idx = -1
	for i, m := range got {
		if m.Role == "assistant" && len(m.ToolCalls) > 0 {
			idx = i
			break
		}
	}
	if idx < 0 || idx+1 >= len(got) || got[idx+1].Role != "tool" || got[idx+1].ToolCallID != "call_1" {
		t.Fatalf("tool chain broken after memory strip: %+v", got)
	}
}

// B4: the rollback path still works — with memoryInSystemPrompt = true the
// system prompt carries memory again and no user memory message is injected.
func TestMemoryInSystemPromptRollback(t *testing.T) {
	cb := newMemoryTestCB(t)

	prev := memoryInSystemPrompt
	memoryInSystemPrompt = true
	t.Cleanup(func() { memoryInSystemPrompt = prev })

	msgs := cb.BuildMessages(nil, "", "hello", nil, "telegram", "chat1", "u1", "Tester")
	if !strings.Contains(msgs[0].Content, "# Memory") {
		t.Fatal("rollback path: system prompt is missing the # Memory section")
	}
	for _, m := range msgs {
		if strings.HasPrefix(strings.TrimSpace(m.Content), memoryMessageMarker) {
			t.Fatalf("rollback path: memory message was still injected: %.40q", m.Content)
		}
	}
}

// B5 + B6: BuildSystemPrompt() no longer contains "# Memory", and the system
// prompt shrinks by at least 60K chars versus the R1 layout.
func TestSystemPromptDropsMemoryAndShrinks(t *testing.T) {
	cb := newMemoryTestCB(t)

	prev := memoryInSystemPrompt
	memoryInSystemPrompt = true
	withMemory := cb.BuildSystemPrompt()
	memoryInSystemPrompt = false
	t.Cleanup(func() { memoryInSystemPrompt = prev })
	withoutMemory := cb.BuildSystemPrompt()

	// B5
	if strings.Contains(withoutMemory, "# Memory\n") {
		t.Fatal("B5 failed: BuildSystemPrompt() still contains \"# Memory\\n\"")
	}
	if !strings.Contains(withMemory, "# Memory\n") {
		t.Fatal("sanity: the rollback prompt should contain \"# Memory\\n\"")
	}

	// B6
	delta := len(withMemory) - len(withoutMemory)
	t.Logf("B6: BuildSystemPrompt() %d chars -> %d chars, delta=%d (need >= 60000)",
		len(withMemory), len(withoutMemory), delta)
	if delta < 60000 {
		t.Fatalf("B6 failed: system prompt only shrank by %d chars, need >= 60000", delta)
	}
}
