package compressor

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
)

// TestRegistryHasAllRoutedCompressors is a regression guard for init().
//
// newSeahorseContextManager (pkg/agent/context_seahorse.go) maps compressor
// names to content types in a switch:
//
//	smart_crusher   -> application/json
//	code_compressor -> text/code
//	log_compressor  -> text/plain
//
// That switch iterates compressor.Names(). If a name is missing from the
// global registry, the branch never fires and the content type is left
// unrouted — tool output of that type is then stored verbatim and every
// ingest logs "no compressor registered for content type ...".
//
// This actually happened: smart_crusher and code_compressor were implemented
// and covered by tests, but only the *test* files called Register(), so in
// production the registry held just log_compressor and search_compressor.
func TestRegistryHasAllRoutedCompressors(t *testing.T) {
	routed := map[string]string{
		"smart_crusher":   "application/json",
		"code_compressor": "text/code",
		"log_compressor":  "text/plain",
	}
	for name, contentType := range routed {
		if Get(name) == nil {
			t.Errorf("compressor %q is not registered by init(); "+
				"the %q branch in newSeahorseContextManager can never fire",
				name, contentType)
		}
	}
}

// TestJSONToolOutputIsCompressed exercises the full path the agent uses:
// detect content type -> pick compressor by name -> route -> shrink.
// It reproduces the shape of a typical JSON tool result (array of records
// with long string fields) and asserts it actually gets smaller.
func TestJSONToolOutputIsCompressed(t *testing.T) {
	// Build a payload that hits all three SmartCrusher strategies:
	//   12 array items (> maxArrayItems=10), deep nesting (> maxDepth=3),
	//   and a string longer than maxStringLen=1000.
	records := make([]map[string]any, 0, 12)
	long := ""
	for i := 0; i < 1500; i++ {
		long += "x"
	}
	for i := 0; i < 12; i++ {
		records = append(records, map[string]any{
			"id":    i,
			"name":  fmt.Sprintf("record-%d", i),
			"blob":  long,
			"inner": map[string]any{"a": map[string]any{"b": map[string]any{"c": "deep"}}},
		})
	}
	raw, err := json.Marshal(records)
	if err != nil {
		t.Fatalf("marshal fixture: %v", err)
	}

	if ct := DetectContentType(raw); ct != "application/json" {
		t.Fatalf("DetectContentType = %q, want application/json", ct)
	}

	// Mirror the production wiring in newSeahorseContextManager.
	router := NewContentRouter()
	for _, name := range Names() {
		c := Get(name)
		if c == nil {
			continue
		}
		switch name {
		case "smart_crusher":
			router.Register("application/json", c)
		case "code_compressor":
			router.Register("text/code", c)
		case "log_compressor":
			router.Register("text/plain", c)
		}
	}

	res, err := router.Route(context.Background(), raw, CompressOptions{})
	if err != nil {
		t.Fatalf("Route(application/json) = %v; "+
			"this is the error seen on every seahorse ingest before the registry fix", err)
	}
	if res == nil {
		t.Fatal("Route returned nil result")
	}
	if res.FinalSz >= res.OriginalSz {
		t.Errorf("JSON was not compressed: original=%d final=%d ratio=%.3f",
			res.OriginalSz, res.FinalSz, res.Ratio)
	}
	t.Logf("JSON compressed: %d -> %d bytes (ratio %.4f)",
		res.OriginalSz, res.FinalSz, res.Ratio)

	// A structural compressor must keep the payload parseable.
	var roundTrip any
	if err := json.Unmarshal([]byte(res.Content), &roundTrip); err != nil {
		t.Errorf("compressed output is not valid JSON: %v", err)
	}
}
