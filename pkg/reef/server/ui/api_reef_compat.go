package ui

// /api/reef/* 兼容层
//
// 背景：React 前端（web/frontend/src/api/reef.ts）把 BASE 写成了 "/api/reef"，
// 但服务端只提供 /api/v2/*。缺这一层时：
//   GET /api/reef/clients → 404 "404 page not found\n"
//   前端 res.json() → JSON.parse("404 page not found") → 解析出数字 404，
//   第 5 个字符 'p' 非空白 → 抛
//   "Unexpected non-whitespace character after JSON at position 4"
// 三个页面（集群概览 / 任务 / 客户端）因此全部渲染失败。
//
// 这里补一层**形状转换**，而不是简单 302 到 /api/v2：前端期望的字段名与 v2 不同
// （current_load vs load、capacity 缺失、uptime 是字符串而非毫秒数）。
// 用转换层可以让前端源码一行不改，也不用重新构建前端。

import (
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/zhazhaku/reef/pkg/reef"
)

// reefStatusResponse 对应前端 ReefStatus 接口。
type reefStatusResponse struct {
	ServerVersion    string `json:"server_version"`
	Uptime           string `json:"uptime"`
	ConnectedClients int    `json:"connected_clients"`
	QueuedTasks      int    `json:"queued_tasks"`
	RunningTasks     int    `json:"running_tasks"`
	CompletedTasks   int    `json:"completed_tasks"`
	FailedTasks      int    `json:"failed_tasks"`
	TotalTasks       int    `json:"total_tasks"`
	StartedAt        string `json:"started_at"`
}

// reefClientItem 对应前端 ReefClient 接口。
type reefClientItem struct {
	ID          string   `json:"id"`
	Role        string   `json:"role"`
	Skills      []string `json:"skills"`
	State       string   `json:"state"`
	CurrentLoad int      `json:"current_load"`
	Capacity    int      `json:"capacity"`
	LastSeenAt  string   `json:"last_seen_at"`
}

type reefClientsResponse struct {
	Clients []reefClientItem `json:"clients"`
}

// reefTaskItem 对应前端 ReefTask 接口。
type reefTaskItem struct {
	ID              string   `json:"id"`
	Instruction     string   `json:"instruction"`
	Status          string   `json:"status"`
	RequiredRole    string   `json:"required_role"`
	RequiredSkills  []string `json:"required_skills,omitempty"`
	Priority        int      `json:"priority"`
	AssignedClient  string   `json:"assigned_client,omitempty"`
	CreatedAt       string   `json:"created_at"`
	UpdatedAt       string   `json:"updated_at"`
	TimeoutMs       int64    `json:"timeout_ms"`
	MaxRetries      int      `json:"max_retries"`
	AttemptCount    int      `json:"attempt_count"`
	EscalationCount int      `json:"escalation_count"`
	ParentTaskID    string   `json:"parent_task_id,omitempty"`
	ChildCount      int      `json:"child_count"`
	DependencyCount int      `json:"dependency_count"`
}

type reefTasksResponse struct {
	Tasks []reefTaskItem `json:"tasks"`
	Total int            `json:"total"`
}

// registerReefCompat 挂载 /api/reef/* 兼容路由。
func (h *Handler) registerReefCompat(mux *http.ServeMux) {
	mux.HandleFunc("/api/reef/status", h.handleReefCompatStatus)
	mux.HandleFunc("/api/reef/clients", h.handleReefCompatClients)
	mux.HandleFunc("/api/reef/tasks", h.handleReefCompatTasks)
	// 尾部斜杠 = 前缀匹配，覆盖 /tasks/{id}、/tasks/{id}/subtasks、/tasks/{id}/cancel
	mux.HandleFunc("/api/reef/tasks/", h.handleReefCompatTaskSub)
}

func (h *Handler) handleReefCompatStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	clients := h.registry.List()
	connected := 0
	for _, c := range clients {
		if c.State == reef.ClientConnected {
			connected++
		}
	}

	var queued, running, completed, failed, cancelled int
	var total int
	for _, t := range h.scheduler.TasksSnapshot() {
		total++
		switch t.Status {
		case reef.TaskQueued:
			queued++
		case reef.TaskRunning, reef.TaskAssigned:
			running++
		case reef.TaskCompleted:
			completed++
		case reef.TaskFailed, reef.TaskEscalated:
			failed++
		case reef.TaskCancelled:
			cancelled++
		}
	}

	uptime := time.Since(h.startTime)
	writeJSON(w, reefStatusResponse{
		ServerVersion:    reef.ProtocolVersion,
		Uptime:           formatReefUptime(uptime),
		ConnectedClients: connected,
		QueuedTasks:      queued,
		RunningTasks:     running,
		CompletedTasks:   completed,
		FailedTasks:      failed,
		TotalTasks:       total,
		StartedAt:        h.startTime.Format(time.RFC3339),
	})
}

func (h *Handler) handleReefCompatClients(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	clients := h.registry.List()
	out := make([]reefClientItem, 0, len(clients))
	for _, c := range clients {
		out = append(out, toReefClientItem(c))
	}
	// 稳定排序：UI 每秒轮询，顺序跳动会让列表看起来在乱序闪烁
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	writeJSON(w, reefClientsResponse{Clients: out})
}

func (h *Handler) handleReefCompatTasks(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	q := r.URL.Query()
	statusFilter := q.Get("status")
	roleFilter := q.Get("role")
	search := strings.ToLower(q.Get("search"))
	limit := 50
	if v, err := strconv.Atoi(q.Get("limit")); err == nil && v > 0 {
		limit = v
	}
	offset := 0
	if v, err := strconv.Atoi(q.Get("offset")); err == nil && v > 0 {
		offset = v
	}

	all := h.scheduler.TasksSnapshot()
	sort.Slice(all, func(i, j int) bool { return all[i].CreatedAt.After(all[j].CreatedAt) })

	filtered := make([]*reef.Task, 0, len(all))
	for _, t := range all {
		if statusFilter != "" && !strings.EqualFold(string(t.Status), statusFilter) {
			continue
		}
		if roleFilter != "" && t.RequiredRole != roleFilter {
			continue
		}
		if search != "" && !strings.Contains(strings.ToLower(t.Instruction), search) {
			continue
		}
		filtered = append(filtered, t)
	}

	total := len(filtered)
	if offset > len(filtered) {
		filtered = nil
	} else {
		filtered = filtered[offset:]
	}
	if limit > 0 && len(filtered) > limit {
		filtered = filtered[:limit]
	}

	out := make([]reefTaskItem, 0, len(filtered))
	for _, t := range filtered {
		out = append(out, toReefTaskItem(t))
	}
	writeJSON(w, reefTasksResponse{Tasks: out, Total: total})
}

// handleReefCompatTaskSub 处理 /api/reef/tasks/{id}[/subtasks|/cancel]
func (h *Handler) handleReefCompatTaskSub(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/reef/tasks/")
	if rest == "" {
		h.handleReefCompatTasks(w, r)
		return
	}
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	id := parts[0]
	if id == "" {
		http.Error(w, "task id required", http.StatusBadRequest)
		return
	}

	task := h.scheduler.GetTask(id)
	if task == nil {
		http.Error(w, "task not found", http.StatusNotFound)
		return
	}

	switch {
	case len(parts) == 1 && r.Method == http.MethodGet:
		writeJSON(w, toReefTaskItem(task))

	case len(parts) == 2 && parts[1] == "subtasks" && r.Method == http.MethodGet:
		subs := make([]reefTaskItem, 0, len(task.SubTaskIDs))
		for _, sid := range task.SubTaskIDs {
			if st := h.scheduler.GetTask(sid); st != nil {
				subs = append(subs, toReefTaskItem(st))
			}
		}
		writeJSON(w, reefTasksResponse{Tasks: subs, Total: len(subs)})

	case len(parts) == 2 && parts[1] == "cancel":
		// ui.Handler 的 TaskScheduler 接口只有 TasksSnapshot/GetTask，没有取消能力。
		// 强行造旁路会让"取消"在两套 API 下行为不一致；返回 501 让前端显示明确错误，
		// 比假装成功安全。取消请走 /admin/tasks/cancel。
		http.Error(w, "cancel via /admin/tasks/cancel", http.StatusNotImplemented)

	default:
		http.Error(w, "not found", http.StatusNotFound)
	}
}

// formatReefUptime 把时长格式化成前端直接显示的字符串（前端 ReefStatus.uptime 是 string）。

// formatReefUptime 把时长格式化成前端直接显示的字符串（ReefStatus.uptime 是 string）。

func toReefClientItem(c *reef.ClientInfo) reefClientItem {
	if c == nil {
		return reefClientItem{}
	}
	return reefClientItem{
		ID:          c.ID,
		Role:        c.Role,
		Skills:      c.Skills,
		State:       string(c.State),
		CurrentLoad: c.CurrentLoad,
		Capacity:    c.Capacity,
		LastSeenAt:  c.LastHeartbeat.Format(time.RFC3339),
	}
}

func toReefTaskItem(t *reef.Task) reefTaskItem {
	if t == nil {
		return reefTaskItem{}
	}
	updated := t.CreatedAt
	if t.StartedAt != nil {
		updated = *t.StartedAt
	}
	if t.CompletedAt != nil {
		updated = *t.CompletedAt
	}
	return reefTaskItem{
		ID:              t.ID,
		Instruction:     t.Instruction,
		Status:          string(t.Status),
		RequiredRole:    t.RequiredRole,
		RequiredSkills:  t.RequiredSkills,
		Priority:        t.Priority,
		AssignedClient:  t.AssignedClient,
		CreatedAt:       t.CreatedAt.Format(time.RFC3339),
		UpdatedAt:       updated.Format(time.RFC3339),
		TimeoutMs:       t.TimeoutMs,
		MaxRetries:      t.MaxRetries,
		AttemptCount:    len(t.AttemptHistory),
		EscalationCount: t.EscalationCount,
		ParentTaskID:    t.ParentTaskID,
		ChildCount:      len(t.SubTaskIDs),
		DependencyCount: len(t.Dependencies),
	}
}

// formatReefUptime 把时长格式化成前端直接显示的字符串（ReefStatus.uptime 是 string）。
func formatReefUptime(d time.Duration) string {
	if d < time.Minute {
		return strconv.Itoa(int(d.Seconds())) + "s"
	}
	if d < time.Hour {
		return strconv.Itoa(int(d.Minutes())) + "m" + strconv.Itoa(int(d.Seconds())%60) + "s"
	}
	return strconv.Itoa(int(d.Hours())) + "h" + strconv.Itoa(int(d.Minutes())%60) + "m"
}
