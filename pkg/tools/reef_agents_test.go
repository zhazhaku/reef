package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// 这组测试补的是 reef_agents 工具的空白：它此前没有单元测试，
// 而在补上 agent 工具表注册后就会真正暴露给模型，必须证明
// 它打对了 URL、解析对了响应、并且在没配白板时给出明确错误。

func agentsFixture() map[string]any {
	return map[string]any{
		"agents": []any{
			map[string]any{
				"agent_id":     "xiaoxi",
				"display":      "小兮",
				"addresses":    []any{map[string]any{"kind": "wg", "host": "10.8.0.1", "port": 8081, "priority": 1}},
				"skills":       []any{"go", "python3", "git"},
				"executors":    []any{"xiaoxi-coder"},
				"online":       true,
				"load":         0,
				"active_tasks": []any{},
			},
			map[string]any{
				"agent_id":     "xiaolan",
				"display":      "小蓝",
				"addresses":    []any{map[string]any{"kind": "wg", "host": "10.8.0.3", "port": 8081, "priority": 1}},
				"skills":       []any{"python3", "bash"},
				"executors":    []any{"xiaolan-coder"},
				"online":       false,
				"load":         1,
				"active_tasks": []any{"task-3-mwx1a2b"},
			},
		},
		"count": 2,
	}
}

// TestReefAgentsTool_ListOK 验证 list 打 /api/v2/board/agents 并把两个 agent 都渲染出来。
func TestReefAgentsTool_ListOK(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(agentsFixture())
	}))
	defer srv.Close()

	tool := NewReefAgentsToolWithURL(srv.URL)
	if tool.Name() != "reef_agents" {
		t.Fatalf("expected reef_agents, got %s", tool.Name())
	}

	res := tool.Execute(context.Background(), map[string]any{"action": "list"})
	if res.IsError {
		t.Fatalf("unexpected error: %s", res.ForLLM)
	}
	if gotPath != "/api/v2/board/agents" {
		t.Fatalf("wrong path: %s", gotPath)
	}
	for _, want := range []string{"小兮", "小蓝", "xiaoxi", "xiaolan"} {
		if !strings.Contains(res.ForLLM, want) {
			t.Fatalf("output missing %q:\n%s", want, res.ForLLM)
		}
	}
}

// TestReefAgentsTool_InfoOK 验证 info 走 ?id= 并把单条记录渲染出来。
func TestReefAgentsTool_InfoOK(t *testing.T) {
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"agent_id":     "xiaoxi",
			"display":      "小兮",
			"addresses":    []any{map[string]any{"kind": "wg", "host": "10.8.0.1", "port": 8081, "priority": 1}},
			"skills":       []any{"go"},
			"executors":    []any{"xiaoxi-coder"},
			"online":       true,
			"load":         2,
			"active_tasks": []any{"task-9-zzz"},
		})
	}))
	defer srv.Close()

	tool := NewReefAgentsToolWithURL(srv.URL)
	res := tool.Execute(context.Background(), map[string]any{"action": "info", "agent_id": "xiaoxi"})
	if res.IsError {
		t.Fatalf("unexpected error: %s", res.ForLLM)
	}
	if !strings.Contains(gotQuery, "id=xiaoxi") {
		t.Fatalf("expected ?id=xiaoxi, got %q", gotQuery)
	}
	if !strings.Contains(res.ForLLM, "小兮") {
		t.Fatalf("output missing agent name:\n%s", res.ForLLM)
	}
}

// TestReefAgentsTool_EmptyURL 验证没有白板地址时给的是明确错误而不是空结果。
// 注意：这条测试同时固定了「无 REEF_BOARD_URL 时不注册」的上游决策 ——
// 工具本身必须能自己说清楚为什么用不了。
func TestReefAgentsTool_EmptyURL(t *testing.T) {
	t.Setenv("REEF_BOARD_URL", "")
	tool := NewReefAgentsTool()
	res := tool.Execute(context.Background(), map[string]any{"action": "list"})
	if !res.IsError {
		t.Fatal("expected error when REEF_BOARD_URL is unset")
	}
	if !strings.Contains(res.ForLLM, "REEF_BOARD_URL") {
		t.Fatalf("error should mention REEF_BOARD_URL, got: %s", res.ForLLM)
	}
}

// TestReefAgentsTool_EnvFallback 验证无参构造会回落读环境变量。
func TestReefAgentsTool_EnvFallback(t *testing.T) {
	var hit bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit = true
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(agentsFixture())
	}))
	defer srv.Close()

	t.Setenv("REEF_BOARD_URL", srv.URL)
	tool := NewReefAgentsTool()
	res := tool.Execute(context.Background(), map[string]any{"action": "list"})
	if res.IsError {
		t.Fatalf("unexpected error: %s", res.ForLLM)
	}
	if !hit {
		t.Fatal("server was not called — env fallback failed")
	}
}

// TestReefAgentsTool_UnknownAction 防止拼错 action 时静默返回空。
func TestReefAgentsTool_UnknownAction(t *testing.T) {
	t.Setenv("REEF_BOARD_URL", "http://127.0.0.1:1") // 不会真的被调用
	tool := NewReefAgentsTool()
	res := tool.Execute(context.Background(), map[string]any{"action": "bogus"})
	if !res.IsError {
		t.Fatal("expected error for unknown action")
	}
	if !strings.Contains(res.ForLLM, "unknown action") {
		t.Fatalf("error should mention unknown action, got: %s", res.ForLLM)
	}
}

// TestReefAgentsTool_BoardError 验证白板返回 5xx 时是 IsError，不是空列表。
func TestReefAgentsTool_BoardError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	tool := NewReefAgentsToolWithURL(srv.URL)
	res := tool.Execute(context.Background(), map[string]any{"action": "list"})
	if !res.IsError {
		t.Fatalf("expected error on 500, got: %s", res.ForLLM)
	}
}

// 让 os 的 import 在只跑部分测试时也被用到（t.Setenv 已在上面覆盖，这里仅作编译期保险）。
var _ = os.Getenv
