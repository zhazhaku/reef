package protocoltypes

import (
	"encoding/json"
	"testing"
)

// TestUsageInfoCacheFieldsDeepSeek 用一个纯本地 JSON（DeepSeek 响应体 usage 段的真实形状）
// 证明 prompt_cache_hit_tokens / prompt_cache_miss_tokens 能被正确反序列化到 UsageInfo。
// 不触网、不依赖任何外部服务。
func TestUsageInfoCacheFieldsDeepSeek(t *testing.T) {
	const payload = `{
		"prompt_tokens": 131072,
		"completion_tokens": 512,
		"total_tokens": 131584,
		"prompt_cache_hit_tokens": 120000,
		"prompt_cache_miss_tokens": 11072,
		"prompt_tokens_details": {"cached_tokens": 120000}
	}`

	var u UsageInfo
	if err := json.Unmarshal([]byte(payload), &u); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if u.PromptTokens != 131072 || u.CompletionTokens != 512 || u.TotalTokens != 131584 {
		t.Fatalf("legacy 3 fields broken: %+v", u)
	}
	if u.PromptCacheHitTokens != 120000 {
		t.Fatalf("PromptCacheHitTokens = %d, want 120000", u.PromptCacheHitTokens)
	}
	if u.PromptCacheMissTokens != 11072 {
		t.Fatalf("PromptCacheMissTokens = %d, want 11072", u.PromptCacheMissTokens)
	}

	// 命中率复算（与 pipeline_llm.go 的写法一致）
	denom := u.PromptCacheHitTokens + u.PromptCacheMissTokens
	if denom != 131072 {
		t.Fatalf("hit+miss = %d, want 131072 (应等于 prompt_tokens)", denom)
	}
	rate := float64(u.PromptCacheHitTokens) / float64(denom)
	if rate < 0.915 || rate > 0.916 {
		t.Fatalf("hit rate = %f, want ~0.9155", rate)
	}
}

// TestUsageInfoCacheFieldsAbsent 非 DeepSeek 供应商不返回这两个字段时，必须保持 0，
// 且 omitempty 保证回写 JSON 不会凭空多出 key（否则会把「未提供」误报成 0% 命中）。
func TestUsageInfoCacheFieldsAbsent(t *testing.T) {
	const payload = `{"prompt_tokens": 100, "completion_tokens": 20, "total_tokens": 120}`

	var u UsageInfo
	if err := json.Unmarshal([]byte(payload), &u); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if u.PromptCacheHitTokens != 0 || u.PromptCacheMissTokens != 0 {
		t.Fatalf("absent fields must stay 0: %+v", u)
	}

	b, err := json.Marshal(u)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back map[string]any
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatalf("unmarshal back: %v", err)
	}
	if _, ok := back["prompt_cache_hit_tokens"]; ok {
		t.Fatalf("omitempty violated: %s", string(b))
	}
}
