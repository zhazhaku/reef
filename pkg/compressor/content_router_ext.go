// content_router_ext.go — maintained by Client B 🟩
//
// This file extends the ContentRouter's available compressor set by
// registering LogCompressor and SearchCompressor during package init.
// It is intentionally separate from content_router.go to isolate
// multi-client development and avoid merge conflicts.

package compressor

func init() {
	// Register all compressors that ContentRouter can bind to a content type.
	//
	// These two were previously missing from the production registry: only the
	// test files registered them, so `compressor.Names()` never returned
	// "smart_crusher" / "code_compressor". That silently disabled the
	// application/json and text/code branches in newSeahorseContextManager's
	// name→content-type switch, which is why JSON tool output was stored
	// verbatim (and reported "no compressor registered for content type
	// application/json" on every ingest).
	Register("log_compressor", NewLogCompressor())
	Register("search_compressor", NewSearchCompressor())
	Register("smart_crusher", NewSmartCrusher())
	Register("code_compressor", NewCodeCompressor())
}
