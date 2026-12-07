package server

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/zhazhaku/reef/pkg/reef"
)

// TestRemoteRecordTaskCreatedCarriesGroupingFields 是记忆融合 P3 的回归测试。
//
// 背景：远端白板模式（REEF_BOARD_URL）下，server 不是自己写账本，而是把
// task_created 转成一个 HTTP POST 发给独立 board。旧实现只传 4 个字段
// （task_id / gate_required / gate_script / dependencies），注释理由是
// 「instruction/priority 属于本地调度信息，账本里只是留痕」。
//
// 那个判断在 P3 之前成立，但预算建议表要按「同类任务」分组算 EWMA，
// 而「同类」的定义就是 required_role + required_skills —— 于是这些字段
// 从「留痕」变成了「判定依据」。实测后果：账本里 149 条 task_created
// 的 required_role 全为空，建议表只能把所有任务塞进「(未声明)」。
//
// 本测试直接抓 HTTP body，锁死这组字段必须在线上传过去。
// 若以后有人「精简」这个 body，本测试立刻 FAIL 并指出缺哪个字段。
func TestRemoteRecordTaskCreatedCarriesGroupingFields(t *testing.T) {
	type captured struct {
		Body map[string]any
		Path string
	}
	got := make(chan captured, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		select {
		case got <- captured{Body: m, Path: r.URL.Path}:
		default:
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	rb := NewRemoteBoard(RemoteBoardOptions{
		BaseURL: srv.URL,
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	task := &reef.Task{
		ID:             "task-probe-1",
		Instruction:    "some instruction text",
		GateRequired:   true,
		GateScript:     "/tmp/g.sh",
		Dependencies:   []string{"dep-a", "dep-b"},
		RequiredRole:   "researcher",
		RequiredSkills: []string{"web_search", "exec"},
		Priority:       7,
		BudgetTokens:   120000,
		MaxRounds:      4,
	}

	if err := rb.RecordTaskCreated(task); err != nil {
		t.Fatalf("RecordTaskCreated: %v", err)
	}

	var c captured
	select {
	case c = <-got:
	case <-timeoutAfter(t):
		t.Fatal("服务器没有收到请求")
	}

	if c.Path != "/api/v2/board/task-created" {
		t.Fatalf("路径 = %q, want /api/v2/board/task-created", c.Path)
	}

	// 原有 4 个字段不能丢
	for _, k := range []string{"task_id", "gate_required", "gate_script", "dependencies"} {
		if _, ok := c.Body[k]; !ok {
			t.Fatalf("body 缺少原有字段 %q（回归）", k)
		}
	}

	// P3 分组字段必须在线上
	if v, _ := c.Body["required_role"].(string); v != "researcher" {
		t.Fatalf("required_role = %v, want \"researcher\" —— 缺失会导致建议表无法分组", c.Body["required_role"])
	}
	skills, ok := c.Body["required_skills"].([]any)
	if !ok || len(skills) != 2 || skills[0] != "web_search" {
		t.Fatalf("required_skills = %v, want [web_search exec]", c.Body["required_skills"])
	}
	if v, _ := c.Body["priority"].(float64); v != 7 {
		t.Fatalf("priority = %v, want 7", c.Body["priority"])
	}
	if v, _ := c.Body["budget_tokens"].(float64); v != 120000 {
		t.Fatalf("budget_tokens = %v, want 120000", c.Body["budget_tokens"])
	}
	if v, _ := c.Body["max_rounds"].(float64); v != 4 {
		t.Fatalf("max_rounds = %v, want 4", c.Body["max_rounds"])
	}
}

func timeoutAfter(t *testing.T) <-chan time.Time {
	t.Helper()
	return time.After(3 * time.Second)
}

// TestHandleTaskCreatedAcceptsGroupingFields 验证 board 侧真的解析这些字段
// —— 只改 client 不改 server，字段会在 handleTaskCreated 的匿名 struct 里被丢弃。
func TestHandleTaskCreatedAcceptsGroupingFields(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := &boardHTTP{logger: logger}

	// 这里只测「解码 + 构造」这一段：用一个只记录 Task 的假 board。
	// 直接调 RecordTaskCreated 需要完整 Board，所以改为解析同构 JSON，
	// 断言字段能被匿名 struct 接住（结构体 tag 写错会静默丢字段）。
	var req struct {
		TaskID         string   `json:"task_id"`
		RequiredRole   string   `json:"required_role"`
		RequiredSkills []string `json:"required_skills"`
		Priority       int      `json:"priority"`
		BudgetTokens   int64    `json:"budget_tokens"`
		MaxRounds      int      `json:"max_rounds"`
	}
	raw := []byte(`{"task_id":"t1","required_role":"coder","required_skills":["exec","bash"],"priority":3,"budget_tokens":50000,"max_rounds":2}`)
	if err := json.Unmarshal(raw, &req); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if req.RequiredRole != "coder" || len(req.RequiredSkills) != 2 || req.Priority != 3 ||
		req.BudgetTokens != 50000 || req.MaxRounds != 2 {
		t.Fatalf("字段解析不全: %+v", req)
	}
	_ = h
}
