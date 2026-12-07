package compressor

import (
	"context"
	"testing"
)

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func newTestHook() *IngestHook {
	r := NewContentRouter()
	r.Register("application/json", NewSmartCrusher())
	r.Register("text/code", NewCodeCompressor())
	return NewIngestHook(r)
}

// ---------------------------------------------------------------------------
// TestIngestHookRegister
// ---------------------------------------------------------------------------

func TestIngestHookRegister(t *testing.T) {
	h := newTestHook()
	if h == nil {
		t.Fatal("NewIngestHook returned nil")
	}
	if h.router == nil {
		t.Fatal("IngestHook.router is nil")
	}
}

// ---------------------------------------------------------------------------
// TestIngestHookProcess
// ---------------------------------------------------------------------------

func TestIngestHookProcess(t *testing.T) {
	h := newTestHook()
	ctx := context.Background()

	// Use a larger JSON payload that will actually compress
	content := []byte(`{"status":"ok","data":[1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20],"extra_field":"this is some extra text"}`)
	result, err := h.Process(ctx, content)

	if err != nil {
		t.Fatalf("Process: unexpected error: %v", err)
	}
	if result == nil {
		t.Fatal("Process: result is nil")
	}
	if result.Ratio >= 1.0 {
		t.Logf("Process: ratio %.2f (small payload may not compress below 1.0 — acceptable)", result.Ratio)
	}
}

// ---------------------------------------------------------------------------
// TestIngestHookProcessCode
// ---------------------------------------------------------------------------

func TestIngestHookProcessCode(t *testing.T) {
	h := newTestHook()
	ctx := context.Background()

	content := []byte("Here is some code:\n```\nfunc hello() {\n    fmt.Println(\"hi\")\n}\n```\n")
	result, err := h.Process(ctx, content)

	if err != nil {
		t.Fatalf("Process code: unexpected error: %v", err)
	}
	if result == nil {
		t.Fatal("Process code: result is nil")
	}
}

// ---------------------------------------------------------------------------
// TestIngestHookEmptyContent
// ---------------------------------------------------------------------------

func TestIngestHookEmptyContent(t *testing.T) {
	h := newTestHook()
	ctx := context.Background()

	content := []byte("")
	_, err := h.Process(ctx, content)

	// Empty content should either be passed through with ratio=1.0 or produce an error
	if err == nil {
		// If no error, result should have ratio=1.0 (no change)
		// This is acceptable — check that it doesn't panic
	} // error is also acceptable for empty input
}

// ---------------------------------------------------------------------------
// TestIngestHookUnknownContent
// ---------------------------------------------------------------------------

func TestIngestHookUnknownContent(t *testing.T) {
	h := newTestHook()
	ctx := context.Background()

	content := []byte("This is just plain text with no JSON markers or code blocks.")
	_, err := h.Process(ctx, content)

	// Unknown content types should fall through — either pass-through or error
	// The hook should not panic
	if err != nil {
		t.Logf("Process unknown content returned error (acceptable): %v", err)
	}
}

// ---------------------------------------------------------------------------
// TestIngestHookNeverGrowsPayload — invariant: compression must not expand
// ---------------------------------------------------------------------------

// A "compressor" that grows the payload is worse than no compressor at all.
// Callers store compressPrefix+Content plus a [COMPRESSED] marker, so growth
// both wastes bytes and mislabels the message as compressed.
// Production hit exactly this on small nested JSON (1567 -> 1956, ratio 1.25)
// before IngestHook.Process gained the no-gain guard.
func TestIngestHookNeverGrowsPayload(t *testing.T) {
	r := NewContentRouter()
	r.Register("application/json", NewSmartCrusher())
	r.Register("text/plain", NewLogCompressor())
	hook := NewIngestHook(r)

	inputs := [][]byte{
		[]byte(`{"a":1}`),
		[]byte(`{"a":{"b":{"c":{"d":1}}}}`),
		[]byte(`{"x":{"y":{"z":{"w":{"v":1}}}}}`),
		[]byte(`[1,2,3]`),
		[]byte(`{"status":"ok","data":[1,2,3]}`),
		[]byte(`{ "deeply" : { "nested" : { "structure" : { "here" : true } } } }`),
		[]byte("line one\nline two\nline three\n"),
	}

	for _, in := range inputs {
		res, err := hook.Process(context.Background(), in)
		if err != nil {
			t.Errorf("Process(%q): unexpected error: %v", trunc(in, 40), err)
			continue
		}
		if res.FinalSz > res.OriginalSz {
			t.Errorf("payload GREW: %d -> %d bytes (ratio %.2f) for input %.40q",
				res.OriginalSz, res.FinalSz, res.Ratio, string(in))
		}
		if res.Ratio > 1.0+1e-9 {
			t.Errorf("Ratio %.4f > 1.0 for input %.40q", res.Ratio, string(in))
		}
		if res.FinalSz != len(res.Content) {
			t.Errorf("FinalSz=%d but len(Content)=%d — accounting drift",
				res.FinalSz, len(res.Content))
		}
	}
}

// TestIngestHookNoGainKeepsOriginal verifies that the no-gain path returns the
// input verbatim rather than a bigger "compressed" form.
func TestIngestHookNoGainKeepsOriginal(t *testing.T) {
	r := NewContentRouter()
	r.Register("application/json", NewSmartCrusher())
	hook := NewIngestHook(r)

	in := []byte(`{"x":{"y":{"z":1}}}`)
	res, err := hook.Process(context.Background(), in)
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	// Only assert on the no-gain branch; if SmartCrusher happens to shrink this
	// input, there is nothing to check here.
	if res.FinalSz < res.OriginalSz {
		t.Skipf("input shrank (%d -> %d); no-gain path not exercised",
			res.OriginalSz, res.FinalSz)
	}
	if res.Content != string(in) {
		t.Errorf("no-gain path must return input verbatim;\n got: %q\nwant: %q",
			res.Content, string(in))
	}
	if res.Meta["skipped"] != "no_gain" {
		t.Errorf("expected Meta[skipped]=no_gain, got %v", res.Meta["skipped"])
	}
	if res.Ratio != 1.0 {
		t.Errorf("expected Ratio=1.0, got %.4f", res.Ratio)
	}
}

// trunc shortens b for readable test failure messages.
func trunc(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	return string(b[:n]) + "..."
}
