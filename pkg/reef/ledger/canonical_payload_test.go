package ledger

import (
	"bytes"
	"encoding/json"
	"testing"
)

// addr 复刻 server 包里 AgentAddress 的形状：写入侧是结构体，
// 读回侧是 map。两者语义相同，hash 必须相同。
type addr struct {
	Kind     string `json:"kind"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Priority int    `json:"priority"`
}

// TestCanonicalPayloadStructVsMap 是这条 bug 的直接回归测试。
//
// 修复前：写入侧 json.Marshal([]addr) 按 struct 字段序输出
// kind,host,port,priority；读回侧是 map，encoding/json 按 key 排序输出
// host,kind,port,priority → 同一事件的 prev/hash 链在 Verify 时判为篡改。
func TestCanonicalPayloadStructVsMap(t *testing.T) {
	written := map[string]any{
		"agent_id": "xiaomo",
		"display":  "小墨",
		"addresses": []addr{
			{Kind: "lan", Host: "192.168.50.36", Port: 8081, Priority: 1},
		},
		"skills": []string{"go", "bash"},
	}

	// 读回侧：JSON 解码后的形态（嵌套全是 map[string]any / []any）
	raw, err := json.Marshal(written)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	a := canonicalPayload(written)
	b := canonicalPayload(decoded)
	if !bytes.Equal(a, b) {
		t.Fatalf("struct and map payloads hash differently:\n  written: %s\n  decoded: %s", a, b)
	}
}

// TestCanonicalPayloadFlatUnchanged 保证修复不影响"本来就是 map"的 payload：
// 历史 506 条事件必须仍然校验通过，否则补丁就是一次账本断裂。
func TestCanonicalPayloadFlatUnchanged(t *testing.T) {
	p := map[string]any{
		"message":     "working on it",
		"lease_until": int64(1794935222844),
		"nested":      map[string]any{"b": 2, "a": 1},
	}
	want := []byte(`{"lease_until":1794935222844,"message":"working on it","nested":{"a":1,"b":2}}`)
	got := canonicalPayload(p)
	if !bytes.Equal(got, want) {
		t.Fatalf("flat payload bytes changed:\n  want %s\n  got  %s", want, got)
	}
}

// TestHashEventStableAcrossRoundTrip 走完整链路：事件写入 → 序列化到磁盘
// → 读回 → 重算 hash，必须与写入时一致。
func TestHashEventStableAcrossRoundTrip(t *testing.T) {
	ev := Event{
		Seq:      1,
		Ts:       1794935222844,
		Type:     EvAgentAnnounced,
		Actor:    "xiaomo",
		ClientID: "",
		Payload: map[string]any{
			"addresses": []addr{{Kind: "wg", Host: "10.8.0.2", Port: 8081, Priority: 1}},
			"skills":    []string{"go"},
		},
		Prev: "",
	}
	writtenHash := hashEvent(ev)

	// 落盘再读回（模拟重启后 verify 的路径）
	raw, err := json.Marshal(ev)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back Event
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got := hashEvent(back); got != writtenHash {
		t.Fatalf("hash changed after round-trip: written=%s reread=%s", writtenHash, got)
	}
}

// TestCanonicalPayloadEmpty 守住空 payload 的既有约定。
func TestCanonicalPayloadEmpty(t *testing.T) {
	if got := string(canonicalPayload(nil)); got != "{}" {
		t.Fatalf("nil payload: want {}, got %s", got)
	}
	if got := string(canonicalPayload(map[string]any{})); got != "{}" {
		t.Fatalf("empty payload: want {}, got %s", got)
	}
}
