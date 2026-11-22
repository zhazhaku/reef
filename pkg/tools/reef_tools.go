// Reef - Ultra-lightweight personal AI agent
//
// Reef coordination tools for the Hermes Coordinator.
// These tools allow the Coordinator AgentLoop to delegate tasks
// to connected clients via the Reef Server.

package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/zhazhaku/reef/pkg/logger"
	"github.com/zhazhaku/reef/pkg/reef"
)

// ---------------------------------------------------------------------------
// ReefSubmitTaskTool — submit a task for delegation
// ---------------------------------------------------------------------------

// ReefSubmitTaskTool submits a task to the Reef Server for execution
// by a connected client. This is the primary delegation tool for the
// Hermes Coordinator.
type ReefSubmitTaskTool struct {
	bridge reef.ReefBridge
}

// NewReefSubmitTaskTool creates a new submit task tool.
func NewReefSubmitTaskTool(bridge reef.ReefBridge) *ReefSubmitTaskTool {
	return &ReefSubmitTaskTool{bridge: bridge}
}

func (t *ReefSubmitTaskTool) Name() string { return "reef_submit_task" }

func (t *ReefSubmitTaskTool) Description() string {
	return "Submit a task to a team member for execution. Use this to delegate complex tasks that require specialized capabilities (web search, code execution, file operations, etc.). The task will be assigned to the best available team member based on their skills and capacity."
}

func (t *ReefSubmitTaskTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"instruction": map[string]any{
				"type":        "string",
				"description": "The task instruction. Be specific and include all necessary context. The executor will follow this instruction directly.",
			},
			"required_role": map[string]any{
				"type":        "string",
				"description": "The role required for this task (e.g., 'executor', 'researcher', 'coder'). Must match a connected client's role.",
				"default":     "executor",
			},
			"required_skills": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "Skills required for this task (e.g., ['web_search', 'code_execution']). Used to match against client capabilities.",
			},
			"model_hint": map[string]any{
				"type":        "string",
				"description": "Optional model hint for the executor (e.g., 'gpt-4o', 'claude-3.5-sonnet').",
			},
			"dependencies": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "Optional: IDs of tasks that must complete before this task may be dispatched. The board checks these before dispatch and refuses to hand out the task while any is unfinished. Use it to express real ordering (e.g. a summary must wait for the five research tasks it aggregates).",
			},
			"gate_required": map[string]any{
				"type":        "boolean",
				"description": "Optional: require a human-approved acceptance script before the task may be dispatched. When true, the task stays queued until someone POSTs /api/v2/board/gate/approve — this is the only way to make 'do not dispatch unapproved work' enforceable. Use it for anything whose completion must be machine-verifiable.",
			},
			"gate_script": map[string]any{
				"type":        "string",
				"description": "Optional: path to the acceptance script (absolute, or relative to the agent workspace). Only meaningful when gate_required is true. The script must exit 0 on pass and print 'FAIL <id>' lines on failure.",
			},
			"timeout_ms": map[string]any{
				"type":        "integer",
				"description": "Maximum execution time in milliseconds. Default: 300000 (5 minutes).",
			},
			"reply_to_channel": map[string]any{
				"type":        "string",
				"description": "Optional: channel to send result back to (e.g., 'feishu', 'telegram').",
			},
			"reply_to_chat_id": map[string]any{
				"type":        "string",
				"description": "Optional: chat ID to send result back to.",
			},
			"reply_to_message_id": map[string]any{
				"type":        "string",
				"description": "Optional: message ID to reply to in thread.",
			},
		},
		"required": []string{"instruction"},
	}
}

func (t *ReefSubmitTaskTool) Execute(ctx context.Context, args map[string]any) *ToolResult {
	instruction, _ := args["instruction"].(string)
	if strings.TrimSpace(instruction) == "" {
		return ErrorResult("instruction is required")
	}

	requiredRole, _ := args["required_role"].(string)
	if requiredRole == "" {
		requiredRole = "executor"
	}

	var requiredSkills []string
	if skillsRaw, ok := args["required_skills"]; ok {
		switch v := skillsRaw.(type) {
		case []any:
			for _, s := range v {
				if str, ok := s.(string); ok {
					requiredSkills = append(requiredSkills, str)
				}
			}
		case []string:
			requiredSkills = v
		}
	}

	modelHint, _ := args["model_hint"].(string)

	var timeoutMs int64
	if v, ok := args["timeout_ms"]; ok {
		switch n := v.(type) {
		case float64:
			timeoutMs = int64(n)
		case int64:
			timeoutMs = n
		case int:
			timeoutMs = int64(n)
		}
	}
	if timeoutMs <= 0 {
		timeoutMs = 600_000 // 10 minutes default
	}

	replyToChannel, _ := args["reply_to_channel"].(string)
	replyToChatID, _ := args["reply_to_chat_id"].(string)
	replyToMsgID, _ := args["reply_to_message_id"].(string)

	// Fallback: if no explicit reply_to args, read from tool context
	// (automatically populated from the inbound message's channel/chatID).
	if replyToChannel == "" {
		replyToChannel = ToolChannel(ctx)
	}
	if replyToChatID == "" {
		replyToChatID = ToolChatID(ctx)
	}
	if replyToMsgID == "" {
		replyToMsgID = ToolReplyToMessageID(ctx)
	}

	opts := reef.TaskOptions{
		MaxRetries: 2,
		TimeoutMs:  timeoutMs,
		ModelHint:  modelHint,
	}
	// 门控声明由调用方显式传入，不给默认值：默认开会让所有任务卡在等审批，
	// 默认关会让「机器可验收」这件能力事实不可用。两者都错，必须显式选。
	if raw, ok := args["dependencies"].([]any); ok && len(raw) > 0 {
		for _, item := range raw {
			if d, ok := item.(string); ok && d != "" {
				opts.Dependencies = append(opts.Dependencies, d)
			}
		}
	}
	if v, ok := args["gate_required"].(bool); ok && v {
		opts.GateRequired = true
		if gs, ok := args["gate_script"].(string); ok {
			opts.GateScript = gs
		}
	}
	if replyToChannel != "" || replyToChatID != "" {
		opts.ReplyTo = &reef.ReplyToContext{
			Channel:   replyToChannel,
			ChatID:    replyToChatID,
			MessageID: replyToMsgID,
		}
	}

	taskID, err := t.bridge.SubmitTask(instruction, requiredRole, requiredSkills, opts)
	if err != nil {
		logger.WarnCF("reef", "Failed to submit task",
			map[string]any{"error": err.Error()})
		return ErrorResult(fmt.Sprintf("failed to submit task: %v", err))
	}

	logger.InfoCF("reef", "Task submitted",
		map[string]any{
			"task_id":         taskID,
			"required_role":   requiredRole,
			"required_skills": requiredSkills,
		})

	result := map[string]any{
		"task_id": taskID,
		"status":  "Queued",
		"message": fmt.Sprintf("Task %s submitted successfully. Use reef_query_task to check status.", taskID),
	}
	resultJSON, _ := json.Marshal(result)
	return NewToolResult(string(resultJSON))
}

// ---------------------------------------------------------------------------
// ReefQueryTaskTool — query task status and result
// ---------------------------------------------------------------------------

// ReefQueryTaskTool queries the status and result of a previously
// submitted task.
type ReefQueryTaskTool struct {
	bridge reef.ReefBridge
}

// NewReefQueryTaskTool creates a new query task tool.
func NewReefQueryTaskTool(bridge reef.ReefBridge) *ReefQueryTaskTool {
	return &ReefQueryTaskTool{bridge: bridge}
}

func (t *ReefQueryTaskTool) Name() string { return "reef_query_task" }

func (t *ReefQueryTaskTool) Description() string {
	return "Query the status and result of a previously submitted task. Use this to check if a delegated task has completed and retrieve its result."
}

func (t *ReefQueryTaskTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"task_id": map[string]any{
				"type":        "string",
				"description": "The task ID returned by reef_submit_task.",
			},
		},
		"required": []string{"task_id"},
	}
}

func (t *ReefQueryTaskTool) Execute(ctx context.Context, args map[string]any) *ToolResult {
	taskID, _ := args["task_id"].(string)
	if strings.TrimSpace(taskID) == "" {
		return ErrorResult("task_id is required")
	}

	snapshot, err := t.bridge.QueryTask(taskID)
	if err != nil {
		return ErrorResult(fmt.Sprintf("query failed: %v", err))
	}

	resultJSON, _ := json.Marshal(snapshot)
	return NewToolResult(string(resultJSON))
}

// ---------------------------------------------------------------------------
// ReefStatusTool — query overall system status
// ---------------------------------------------------------------------------

// ReefStatusTool queries the overall Reef system status including
// connected clients and task counts.
type ReefStatusTool struct {
	bridge reef.ReefBridge
}

// NewReefStatusTool creates a new status tool.
func NewReefStatusTool(bridge reef.ReefBridge) *ReefStatusTool {
	return &ReefStatusTool{bridge: bridge}
}

func (t *ReefStatusTool) Name() string { return "reef_status" }

func (t *ReefStatusTool) Description() string {
	return "Get the overall status of the multi-agent team. Shows connected team members, their skills, capacity, and task statistics. Use this to understand what resources are available before delegating tasks."
}

func (t *ReefStatusTool) Parameters() map[string]any {
	return map[string]any{
		"type":       "object",
		"properties": map[string]any{},
	}
}

func (t *ReefStatusTool) Execute(ctx context.Context, args map[string]any) *ToolResult {
	status, err := t.bridge.Status()
	if err != nil {
		return ErrorResult(fmt.Sprintf("status query failed: %v", err))
	}

	resultJSON, _ := json.Marshal(status)
	return NewToolResult(string(resultJSON))
}

// ---------------------------------------------------------------------------
// ReefAgentsTool — query the whiteboard agent registry
// ---------------------------------------------------------------------------

// ReefAgentsTool 查询白板注册表里的 server agent。
//
// 为什么走 HTTP 而不是 ReefBridge：bridge 只负责「任务」这一侧（提交/查询/状态），
// 注册表是白板层的只读视图，直接读 GET /api/v2/board/agents 比给 bridge 加方法
// 更小的改动面 —— 而且这个工具在 coordinator 侧独立可用。
type ReefAgentsTool struct {
	// baseURL 为空时每次从 REEF_BOARD_URL 读（便于在同一进程里改环境变量后生效）。
	baseURL string
}

// NewReefAgentsTool 创建 agent 查询工具。
func NewReefAgentsTool() *ReefAgentsTool { return &ReefAgentsTool{} }

// NewReefAgentsToolWithURL 用显式地址构造（测试与嵌入式部署用）。
func NewReefAgentsToolWithURL(baseURL string) *ReefAgentsTool {
	return &ReefAgentsTool{baseURL: strings.TrimRight(baseURL, "/")}
}

func (t *ReefAgentsTool) Name() string { return "reef_agents" }

func (t *ReefAgentsTool) Description() string {
	return "查询白板注册表里的 server agent（名字/地址/实测能力/在线状态/正在跑的任务）。用来回答「小兮在干什么」「谁装了 blender」这类问题。"
}

func (t *ReefAgentsTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action": map[string]any{
				"type":        "string",
				"description": "list = 列出全部 agent；info = 查单个 agent 的详情。",
				"enum":        []string{"list", "info"},
				"default":     "list",
			},
			"agent_id": map[string]any{
				"type":        "string",
				"description": "当 action=info 时必填，例如 xiaoxi。",
			},
		},
		"required": []string{"action"},
	}
}

// agentAddrView / agentViewLite 是注册表响应的最小解析结构。
// 刻意不复用 server.AgentView：工具层不该依赖 server 包（那会把这层焊死在
// 一种白板实现上），只解析要渲染的字段。
type agentAddrView struct {
	Kind string `json:"kind"`
	Host string `json:"host"`
	Port int    `json:"port"`
}

type agentViewLite struct {
	AgentID     string          `json:"agent_id"`
	Display     string          `json:"display"`
	Addresses   []agentAddrView `json:"addresses"`
	Skills      []string        `json:"skills"`
	Executors   []string        `json:"executors"`
	Online      bool            `json:"online"`
	Load        int             `json:"load"`
	ActiveTasks []string        `json:"active_tasks"`
}

func (t *ReefAgentsTool) Execute(ctx context.Context, args map[string]any) *ToolResult {
	action, _ := args["action"].(string)
	if action == "" {
		action = "list"
	}
	base := t.baseURL
	if base == "" {
		base = strings.TrimRight(strings.TrimSpace(os.Getenv("REEF_BOARD_URL")), "/")
	}
	if base == "" {
		return ErrorResult("REEF_BOARD_URL is not set: cannot query the agent registry")
	}

	switch action {
	case "list":
		var out struct {
			Agents []agentViewLite `json:"agents"`
			Count  int             `json:"count"`
		}
		if err := t.getJSON(ctx, base+"/api/v2/board/agents", &out); err != nil {
			return ErrorResult(fmt.Sprintf("list agents failed: %v", err))
		}
		if len(out.Agents) == 0 {
			return NewToolResult("注册表里还没有 agent（没有 server 配置 REEF_AGENT_ID，或都还没 announce）")
		}
		var sb strings.Builder
		for i, a := range out.Agents {
			if i > 0 {
				sb.WriteString("\n")
			}
			renderAgent(&sb, a)
		}
		return NewToolResult(sb.String())
	case "info":
		agentID, _ := args["agent_id"].(string)
		if strings.TrimSpace(agentID) == "" {
			return ErrorResult("agent_id is required when action=info")
		}
		var out struct {
			OK      bool            `json:"ok"`
			Error   string          `json:"error"`
			AgentID string          `json:"agent_id"`
			Display string          `json:"display"`
			Online  bool            `json:"online"`
			Load    int             `json:"load"`
			Skills  []string        `json:"skills"`
			Addrs   []agentAddrView `json:"addresses"`
			Execs   []string        `json:"executors"`
			Active  []string        `json:"active_tasks"`
		}
		if err := t.getJSON(ctx, base+"/api/v2/board/agents?id="+urlQueryEscape(agentID), &out); err != nil {
			return ErrorResult(fmt.Sprintf("query agent %s failed: %v", agentID, err))
		}
		if !out.OK && out.Error != "" {
			return ErrorResult(out.Error)
		}
		var sb strings.Builder
		renderAgent(&sb, agentViewLite{
			AgentID: out.AgentID, Display: out.Display, Addresses: out.Addrs,
			Skills: out.Skills, Executors: out.Execs,
			Online: out.Online, Load: out.Load, ActiveTasks: out.Active,
		})
		return NewToolResult(sb.String())
	default:
		return ErrorResult("unknown action: " + action + " (want list|info)")
	}
}

func (t *ReefAgentsTool) getJSON(ctx context.Context, url string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	token := strings.TrimSpace(os.Getenv("REEF_BOARD_TOKEN"))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return json.Unmarshal(body, out)
}

// renderAgent 输出给 LLM 读的紧凑格式。
func renderAgent(sb *strings.Builder, a agentViewLite) {
	state := "离线"
	if a.Online {
		state = "在线"
	}
	fmt.Fprintf(sb, "%s（%s）  %s  负载 %d\n", a.Display, a.AgentID, state, a.Load)

	if len(a.Addresses) == 0 {
		sb.WriteString("  地址   （未探测到）\n")
	} else {
		parts := make([]string, 0, len(a.Addresses))
		for _, ad := range a.Addresses {
			parts = append(parts, fmt.Sprintf("%s %s:%d", ad.Kind, ad.Host, ad.Port))
		}
		sb.WriteString("  地址   " + strings.Join(parts, " → ") + "\n")
	}

	if len(a.Skills) == 0 {
		sb.WriteString("  能力   （无）\n")
	} else {
		sb.WriteString("  能力   " + strings.Join(a.Skills, " ") + "\n")
	}
	if len(a.Executors) == 0 {
		sb.WriteString("  执行   （无）\n")
	} else {
		sb.WriteString("  执行   " + strings.Join(a.Executors, " ") + "\n")
	}
	if len(a.ActiveTasks) == 0 {
		sb.WriteString("  在跑   （空闲）\n")
	} else {
		sb.WriteString("  在跑   " + strings.Join(a.ActiveTasks, " ") + "\n")
	}
}

// urlQueryEscape 是 url.QueryEscape 的薄封装，避免在文件里再引一个包名。
func urlQueryEscape(s string) string { return url.QueryEscape(s) }
