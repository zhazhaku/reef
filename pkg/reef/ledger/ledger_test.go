package ledger

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAppendAndChain(t *testing.T) {
	dir := t.TempDir()
	l, err := Open(dir, Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer l.Close()

	for i := 0; i < 5; i++ {
		ev, err := l.Append(Event{
			Type:   EvTaskCreated,
			TaskID: "t1",
			Actor:  "server",
			Payload: map[string]any{
				"n": i,
			},
		})
		if err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
		if ev.Seq != int64(i+1) {
			t.Fatalf("seq = %d, want %d", ev.Seq, i+1)
		}
		if ev.Hash == "" {
			t.Fatal("hash is empty")
		}
	}

	res, err := l.Verify()
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if !res.OK {
		t.Fatalf("Verify not OK: %+v", res.Errors)
	}
	if res.Checked != 5 {
		t.Fatalf("checked = %d, want 5", res.Checked)
	}

	seq, hash := l.Tip()
	if seq != 5 || hash == "" {
		t.Fatalf("tip = (%d,%q)", seq, hash)
	}
}

func TestReopenContinuesChain(t *testing.T) {
	dir := t.TempDir()
	l, err := Open(dir, Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := l.Append(Event{Type: EvTaskCreated, TaskID: "a"}); err != nil {
		t.Fatalf("append: %v", err)
	}
	seqBefore, hashBefore := l.Tip()
	l.Close()

	// Reopen: must recover seq and tip hash so the chain stays contiguous.
	l2, err := Open(dir, Options{})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer l2.Close()
	seqAfter, hashAfter := l2.Tip()
	if seqAfter != seqBefore || hashAfter != hashBefore {
		t.Fatalf("tip not recovered: before=(%d,%s) after=(%d,%s)",
			seqBefore, hashBefore, seqAfter, hashAfter)
	}

	ev, err := l2.Append(Event{Type: EvTaskClaimed, TaskID: "a", ClientID: "c1"})
	if err != nil {
		t.Fatalf("append after reopen: %v", err)
	}
	if ev.Seq != seqBefore+1 {
		t.Fatalf("seq after reopen = %d, want %d", ev.Seq, seqBefore+1)
	}
	if ev.Prev != hashBefore {
		t.Fatalf("prev = %q, want %q", ev.Prev, hashBefore)
	}
	res, _ := l2.Verify()
	if !res.OK {
		t.Fatalf("chain broken after reopen: %+v", res.Errors)
	}
}

// TestTamperDetected is the whole reason the hash chain exists: editing a
// historical line must be noticeable, not silently accepted.
func TestTamperDetected(t *testing.T) {
	dir := t.TempDir()
	l, err := Open(dir, Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	for i := 0; i < 3; i++ {
		if _, err := l.Append(Event{Type: EvTaskProgress, TaskID: "tamper"}); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	l.Close()

	// Rewrite one event's payload without recomputing the hash.
	files, _ := filepath.Glob(filepath.Join(dir, "ledger-*.jsonl"))
	if len(files) != 1 {
		t.Fatalf("expected 1 ledger file, got %d", len(files))
	}
	raw, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 lines, got %d", len(lines))
	}
	// Change the second line's payload.
	lines[1] = strings.Replace(lines[1], `"tamper"`, `"forged"`, 1)
	if err := os.WriteFile(files[0], []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	l2, err := Open(dir, Options{})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer l2.Close()
	res, err := l2.Verify()
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if res.OK {
		t.Fatal("tampering was NOT detected — hash chain is useless")
	}
	found := false
	for _, e := range res.Errors {
		if strings.Contains(e, "hash mismatch") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected a hash mismatch error, got %+v", res.Errors)
	}
}

func TestSinceAndReadRange(t *testing.T) {
	dir := t.TempDir()
	l, err := Open(dir, Options{MaxMemory: 2})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer l.Close()
	for i := 0; i < 6; i++ {
		if _, err := l.Append(Event{Type: EvTaskProgress, TaskID: "x"}); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	// Only the last 2 events are in memory.
	got := l.Since(0)
	if len(got) != 2 {
		t.Fatalf("Since(0) after cap = %d events, want 2", len(got))
	}
	if got[0].Seq != 5 {
		t.Fatalf("first in-memory seq = %d, want 5", got[0].Seq)
	}
	// Disk read gets everything.
	all, err := l.ReadRange(0, 0)
	if err != nil {
		t.Fatalf("ReadRange: %v", err)
	}
	if len(all) != 6 {
		t.Fatalf("ReadRange = %d events, want 6", len(all))
	}
	// Boundary: 2 < seq <= 4.
	mid, err := l.ReadRange(2, 4)
	if err != nil {
		t.Fatalf("ReadRange: %v", err)
	}
	if len(mid) != 2 || mid[0].Seq != 3 || mid[1].Seq != 4 {
		t.Fatalf("ReadRange(2,4) = %+v", mid)
	}
}

// TestCanonicalPayloadOrder ensures map iteration order cannot change the hash,
// otherwise Verify() would produce false failures on every restart.
func TestCanonicalPayloadOrder(t *testing.T) {
	a := map[string]any{"alpha": 1, "beta": 2, "gamma": "x"}
	b := map[string]any{"gamma": "x", "beta": 2, "alpha": 1}
	base := Event{Seq: 1, Ts: 100, Type: EvTaskProgress, TaskID: "t"}
	base.Payload = a
	h1 := hashEvent(base)
	base.Payload = b
	h2 := hashEvent(base)
	if h1 != h2 {
		t.Fatalf("hash depends on map order: %s vs %s", h1, h2)
	}
}
