package server

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/zhazhaku/reef/pkg/reef"
	evolutionsrv "github.com/zhazhaku/reef/pkg/reef/evolution/server"
)

// AdminServer exposes HTTP endpoints for observability and control.
type AdminServer struct {
	registry     *Registry
	scheduler    *Scheduler
	wsServer     *WebSocketServer // for sending control messages to clients
	token        string           // Bearer token for admin API authentication; empty = no auth
	logger       *slog.Logger
	evolutionHub *evolutionsrv.EvolutionHub
	skillMerger  *evolutionsrv.SkillMergerImpl
	// board is the task whiteboard (append-only ledger + lease table).
	// nil disables the /api/v2/board/* routes entirely.
	board *Board
	// boardProxy is set instead of board when the server is configured to use a
	// remote whiteboard service (Config.BoardURL). In that mode the admin's
	// /api/v2/board/* routes forward to the whiteboard service so the UI keeps
	// working against a single source of truth.
	boardProxy *RemoteBoard

	// injector / injectSt 是事件驱动唤醒的注入能力（见 agent_inject.go）。
	// nil 表示未装配 —— 端点返回 503，零行为变化。
	injector AgentInjector
	notifier Notifier
	notifySt *notifyState
	injectSt *injectState
}

// NewAdminServer creates an admin HTTP handler.
func NewAdminServer(registry *Registry, scheduler *Scheduler, token string, logger *slog.Logger) *AdminServer {
	return &AdminServer{
		registry:  registry,
		scheduler: scheduler,
		token:     token,
		logger:    logger,
	}
}

// RegisterRoutes registers admin routes on the provided ServeMux.
// UI routes are registered separately via ui.Handler.RegisterRoutes.
func (a *AdminServer) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/admin/status", a.authMiddleware(a.handleStatus))
	mux.HandleFunc("/admin/tasks", a.authMiddleware(a.handleTasks))
	// 改任务预算：改内存（下次派发生效）+ 调白板留痕（失败只 warn）。
	mux.HandleFunc("/admin/tasks/budget", a.authMiddleware(a.handleTaskBudget))
	mux.HandleFunc("/admin/evolution/status", a.authMiddleware(a.handleEvolutionStatus))
	mux.HandleFunc("/admin/skills/approve", a.authMiddleware(a.handleSkillApprove))
	mux.HandleFunc("/admin/skills/reject", a.authMiddleware(a.handleSkillReject))
	mux.HandleFunc("/admin/clients/shutdown", a.authMiddleware(a.handleClientShutdown))
	mux.HandleFunc("/admin/tasks/cancel", a.authMiddleware(a.handleTaskCancel))
	// 事件驱动唤醒（设计见 docs/EVENT_DRIVEN_DESIGN_V1.md）：
	//   POST /api/v2/agent/inject        —— 注入一条消息并起 turn
	//   GET  /api/v2/agent/inject/status —— 只读诊断（inflight / 今日次数 / 最近错误）
	mux.HandleFunc("/api/v2/agent/inject", a.authMiddleware(a.handleAgentInject))
	mux.HandleFunc("/api/v2/agent/inject/status", a.authMiddleware(a.handleAgentInjectStatus))
	// 通知端点：把「告诉人」从「让 agent 干活」里拆出来。
	//   POST /api/v2/agent/notify        —— 投递一段文本，不起 turn
	//   GET  /api/v2/agent/notify/status —— 只读诊断
	mux.HandleFunc("/api/v2/agent/notify", a.authMiddleware(a.handleAgentNotify))
	mux.HandleFunc("/api/v2/agent/notify/status", a.authMiddleware(a.handleAgentNotifyStatus))
	// P1-A：手动触发一次会话归档（用于补漏与判据 A4 的幂等验证）。
	mux.HandleFunc("/admin/trace/archive", a.authMiddleware(a.handleTraceArchive))
	mux.HandleFunc("/tasks", a.authMiddleware(a.handleSubmitTask))
	// Task whiteboard: append-only ledger + lease/claim state.
	a.boardRoutes(mux)
}

// SetEvolutionHub sets the evolution hub for the admin server.
func (a *AdminServer) SetEvolutionHub(hub *evolutionsrv.EvolutionHub) {
	a.evolutionHub = hub
}

// SetSkillMerger sets the skill merger for the admin server.
func (a *AdminServer) SetSkillMerger(merger *evolutionsrv.SkillMergerImpl) {
	a.skillMerger = merger
}

// SetWebSocketServer sets the WebSocket server for sending control messages.
// SetBoard injects the task whiteboard. Must be called before RegisterRoutes
// for the /api/v2/board/* endpoints to be available.
func (a *AdminServer) SetBoard(b *Board) {
	a.board = b
}

// SetBoardProxy makes the admin board routes forward to a remote whiteboard.
// Used when this server does not own the ledger (multi-server deployment).
// SetNotifier 装配通知投递器。未装配时 /api/v2/agent/notify 返回 503。
func (a *AdminServer) SetNotifier(n Notifier) {
	a.notifier = n
	if a.notifySt == nil {
		a.notifySt = newNotifyState()
	}
}

func (a *AdminServer) SetBoardProxy(rb *RemoteBoard) {
	a.boardProxy = rb
}

func (a *AdminServer) SetWebSocketServer(ws *WebSocketServer) {
	a.wsServer = ws
}

// authMiddleware wraps a handler with Bearer token authentication.
// If no token is configured, authentication is skipped (dev mode).
func (a *AdminServer) authMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if a.token == "" {
			next(w, r)
			return
		}
		auth := r.Header.Get("Authorization")
		if auth != "Bearer "+a.token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

// StatusResponse is the JSON shape for /admin/status.
type StatusResponse struct {
	ServerVersion     string             `json:"server_version"`
	StartTime         int64              `json:"start_time"`
	UptimeMs          int64              `json:"uptime_ms"`
	ConnectedClients  []*reef.ClientInfo `json:"connected_clients"`
	DisconnectedCount int                `json:"disconnected_count"`
	StaleCount        int                `json:"stale_count"`
}

func (a *AdminServer) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	all := a.registry.List()
	var connected []*reef.ClientInfo
	discCount, staleCount := 0, 0
	for _, c := range all {
		switch c.State {
		case reef.ClientConnected:
			connected = append(connected, c)
		case reef.ClientDisconnected:
			discCount++
		case reef.ClientStale:
			staleCount++
		}
	}

	resp := StatusResponse{
		ServerVersion:     reef.ProtocolVersion,
		StartTime:         serverStartTime.UnixMilli(),
		UptimeMs:          time.Since(serverStartTime).Milliseconds(),
		ConnectedClients:  connected,
		DisconnectedCount: discCount,
		StaleCount:        staleCount,
	}
	writeJSON(w, resp)
}

// TasksResponse is the JSON shape for /admin/tasks.
type TasksResponse struct {
	QueuedTasks    []TaskSummary `json:"queued_tasks"`
	InflightTasks  []TaskSummary `json:"inflight_tasks"`
	CompletedTasks []TaskSummary `json:"completed_tasks"`
	Stats          TaskStats     `json:"stats"`
}

// TaskSummary is a lightweight representation of a task for the API.
type TaskSummary struct {
	TaskID         string          `json:"task_id"`
	Status         reef.TaskStatus `json:"status"`
	RequiredRole   string          `json:"required_role"`
	RequiredSkills []string        `json:"required_skills"`
	Priority       int             `json:"priority"`
	AssignedClient string          `json:"assigned_client_id,omitempty"`
	CreatedAt      int64           `json:"created_at"`
	StartedAt      *int64          `json:"started_at,omitempty"`
	CompletedAt    *int64          `json:"completed_at,omitempty"`
}

// TaskStats holds aggregate statistics.
type TaskStats struct {
	Total     int `json:"total"`
	Success   int `json:"success"`
	Failed    int `json:"failed"`
	Cancelled int `json:"cancelled"`
	Queued    int `json:"queued"`
	Running   int `json:"running"`
}

func (a *AdminServer) handleTasks(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	filterStatus := r.URL.Query().Get("status")
	filterRole := r.URL.Query().Get("role")
	filterPriority := r.URL.Query().Get("priority")

	allTasks := a.scheduler.TasksSnapshot()
	var resp TasksResponse
	stats := TaskStats{Total: len(allTasks)}

	// Keep last 100 completed
	var completed []TaskSummary

	for _, t := range allTasks {
		if filterRole != "" && t.RequiredRole != filterRole {
			continue
		}
		if filterStatus != "" && string(t.Status) != filterStatus {
			continue
		}
		if filterPriority != "" {
			var p int
			fmt.Sscanf(filterPriority, "%d", &p)
			if t.Priority != p {
				continue
			}
		}

		sum := TaskSummary{
			TaskID:         t.ID,
			Status:         t.Status,
			RequiredRole:   t.RequiredRole,
			RequiredSkills: t.RequiredSkills,
			Priority:       t.Priority,
			AssignedClient: t.AssignedClient,
			CreatedAt:      t.CreatedAt.UnixMilli(),
		}
		if t.StartedAt != nil {
			ts := t.StartedAt.UnixMilli()
			sum.StartedAt = &ts
		}
		if t.CompletedAt != nil {
			ts := t.CompletedAt.UnixMilli()
			sum.CompletedAt = &ts
		}

		switch t.Status {
		case reef.TaskQueued:
			resp.QueuedTasks = append(resp.QueuedTasks, sum)
			stats.Queued++
		case reef.TaskRunning, reef.TaskAssigned, reef.TaskPaused:
			resp.InflightTasks = append(resp.InflightTasks, sum)
			if t.Status == reef.TaskRunning {
				stats.Running++
			}
		case reef.TaskCompleted:
			completed = append(completed, sum)
			stats.Success++
		case reef.TaskFailed:
			completed = append(completed, sum)
			stats.Failed++
		case reef.TaskCancelled:
			completed = append(completed, sum)
			stats.Cancelled++
		}
	}

	// Ring buffer: keep last 100
	if len(completed) > 100 {
		completed = completed[len(completed)-100:]
	}
	resp.CompletedTasks = completed
	resp.Stats = stats

	writeJSON(w, resp)
}

// SubmitTaskRequest is the payload for POST /tasks.
type SubmitTaskRequest struct {
	Instruction    string   `json:"instruction"`
	RequiredRole   string   `json:"required_role"`
	RequiredSkills []string `json:"required_skills,omitempty"`
	MaxRetries     int      `json:"max_retries,omitempty"`
	TimeoutMs      int64    `json:"timeout_ms,omitempty"`
	ModelHint      string   `json:"model_hint,omitempty"`

	// 下面四个字段以前只存在于 Task 结构体和派发协议里，但提交接口从不接收，
	// 于是通过 POST /tasks 建出来的任务永远是 GateRequired=false / BudgetTokens=0。
	// 账本里 6 条 task_no_gate 和 0 条 task_gate_result 就是这么来的 ——
	// 门控代码写完了，但没有一条任务能声明门。
	//
	// 补齐后：提交时声明 gate，派发时下发脚本，client 跑完回报结果，
	// server 写 task_gate_result —— 整条链才真正通电。
	GateRequired bool   `json:"gate_required,omitempty"`
	GateScript   string `json:"gate_script,omitempty"`
	BudgetTokens int64  `json:"budget_tokens,omitempty"`
	MaxRounds    int    `json:"max_rounds,omitempty"`
}

func (a *AdminServer) handleSubmitTask(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req SubmitTaskRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
		return
	}
	if req.Instruction == "" {
		http.Error(w, "instruction is required", http.StatusBadRequest)
		return
	}
	if req.RequiredRole == "" {
		http.Error(w, "required_role is required", http.StatusBadRequest)
		return
	}

	task := reef.NewTask(
		generateTaskID(),
		req.Instruction,
		req.RequiredRole,
		req.RequiredSkills,
	)
	if req.MaxRetries > 0 {
		task.MaxRetries = req.MaxRetries
	}
	if req.TimeoutMs > 0 {
		task.TimeoutMs = req.TimeoutMs
	}
	if req.ModelHint != "" {
		task.ModelHint = req.ModelHint
	}
	if req.GateRequired {
		task.GateRequired = true
		task.GateScript = req.GateScript
	}
	if req.BudgetTokens > 0 {
		task.BudgetTokens = req.BudgetTokens
	}
	if req.MaxRounds > 0 {
		task.MaxRounds = req.MaxRounds
	}

	if err := a.scheduler.Submit(task); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	a.logger.Info("task submitted",
		slog.String("task_id", task.ID),
		slog.String("role", task.RequiredRole))

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"task_id": task.ID,
		"status":  string(task.Status),
	})
}

// ---------------------------------------------------------------------------
// Evolution Status
// ---------------------------------------------------------------------------

// EvolutionStatusResponse is the JSON shape for /admin/evolution/status.
type EvolutionStatusResponse struct {
	Enabled bool            `json:"enabled"`
	Stats   *EvolutionStats `json:"stats,omitempty"`
}

// EvolutionStats holds evolution engine statistics.
type EvolutionStats struct {
	TotalSubmitted   int64  `json:"total_submitted"`
	TotalApproved    int64  `json:"total_approved"`
	TotalRejected    int64  `json:"total_rejected"`
	TotalBroadcasted int64  `json:"total_broadcasted"`
	LastActivity     string `json:"last_activity"`
	PendingGenes     int    `json:"pending_genes"`
	Strategy         string `json:"strategy"`
}

func (a *AdminServer) handleEvolutionStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if a.evolutionHub == nil {
		writeJSON(w, EvolutionStatusResponse{Enabled: false})
		return
	}

	hubStats := a.evolutionHub.GetStats()

	// Count pending genes (submitted or draft)
	pendingSubmitted := 0
	pendingDraft := 0
	// Try to get counts from the store. The hub exposes stats but not per-status counts.
	// We use the hub's GetPendingCount helper or fall back to available info.
	_ = pendingSubmitted
	_ = pendingDraft

	resp := EvolutionStatusResponse{
		Enabled: a.evolutionHub.IsEnabled(),
		Stats: &EvolutionStats{
			TotalSubmitted:   hubStats.TotalSubmitted,
			TotalApproved:    hubStats.TotalApproved,
			TotalRejected:    hubStats.TotalRejected,
			TotalBroadcasted: hubStats.TotalBroadcasted,
			LastActivity:     hubStats.LastActivityTime.Format(time.RFC3339),
			PendingGenes:     0,
			Strategy:         "balanced",
		},
	}

	writeJSON(w, resp)
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

var (
	serverStartTime = time.Now()
	taskIDCounter   = 0
	taskIDMu        sync.Mutex
)

func generateTaskID() string {
	taskIDMu.Lock()
	defer taskIDMu.Unlock()
	taskIDCounter++
	return "task-" + strconv.Itoa(taskIDCounter) + "-" + strconv.FormatInt(time.Now().UnixMilli(), 36)
}

// decodeJSON decodes a JSON request body with a size cap.
func decodeJSON(r *http.Request, v any) error {
	defer r.Body.Close()
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("invalid JSON body: %w", err)
	}
	return nil
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	data, err := json.Marshal(v)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Write(data)
}

// ---------------------------------------------------------------------------
// Skill draft approval/rejection endpoints
// ---------------------------------------------------------------------------

// SkillApproveRequest is the payload for POST /admin/skills/approve.
type SkillApproveRequest struct {
	DraftID string `json:"draft_id"`
}

// SkillRejectRequest is the payload for POST /admin/skills/reject.
type SkillRejectRequest struct {
	DraftID string `json:"draft_id"`
	Reason  string `json:"reason"`
}

func (a *AdminServer) handleSkillApprove(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if a.skillMerger == nil {
		http.Error(w, "skill merger not initialized", http.StatusServiceUnavailable)
		return
	}

	var req SkillApproveRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
		return
	}

	if req.DraftID == "" {
		http.Error(w, "draft_id is required", http.StatusBadRequest)
		return
	}

	if err := a.skillMerger.Approve(req.DraftID); err != nil {
		a.logger.Warn("skill approve failed",
			slog.String("draft_id", req.DraftID),
			slog.String("error", err.Error()))
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	a.logger.Info("skill approved via admin",
		slog.String("draft_id", req.DraftID))

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"status":   "approved",
		"draft_id": req.DraftID,
	})
}

func (a *AdminServer) handleSkillReject(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if a.skillMerger == nil {
		http.Error(w, "skill merger not initialized", http.StatusServiceUnavailable)
		return
	}

	var req SkillRejectRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
		return
	}

	if req.DraftID == "" {
		http.Error(w, "draft_id is required", http.StatusBadRequest)
		return
	}

	if err := a.skillMerger.Reject(req.DraftID, req.Reason); err != nil {
		a.logger.Warn("skill reject failed",
			slog.String("draft_id", req.DraftID),
			slog.String("error", err.Error()))
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	a.logger.Info("skill rejected via admin",
		slog.String("draft_id", req.DraftID),
		slog.String("reason", req.Reason))

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"status":   "rejected",
		"draft_id": req.DraftID,
	})
}

// ---------------------------------------------------------------------------
// Client Shutdown
// ---------------------------------------------------------------------------

// ShutdownRequest is the JSON body for /admin/clients/shutdown.
type ShutdownRequest struct {
	ClientID string `json:"client_id"`
	Reason   string `json:"reason,omitempty"`
}

// handleClientShutdown sends a shutdown message to one or all connected clients.
// POST /admin/clients/shutdown
//
//	{ "client_id": "xxx", "reason": "maintenance" }
func (a *AdminServer) handleClientShutdown(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if a.wsServer == nil {
		http.Error(w, "websocket server not available", http.StatusServiceUnavailable)
		return
	}

	var req ShutdownRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
		return
	}

	shutdownMsg, err := reef.NewMessage(reef.MsgShutdown, "", reef.ShutdownPayload{
		Reason: req.Reason,
	})
	if err != nil {
		http.Error(w, "internal error: "+err.Error(), http.StatusInternalServerError)
		return
	}

	// Shutdown a specific client
	if req.ClientID != "" {
		if err := a.wsServer.SendMessage(req.ClientID, shutdownMsg); err != nil {
			a.logger.Warn("shutdown send failed",
				slog.String("client_id", req.ClientID),
				slog.String("error", err.Error()))
			http.Error(w, fmt.Sprintf("failed to send shutdown to client %s: %s", req.ClientID, err.Error()), http.StatusNotFound)
			return
		}
		a.logger.Info("shutdown sent to client",
			slog.String("client_id", req.ClientID),
			slog.String("reason", req.Reason))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"status":    "shutdown_sent",
			"client_id": req.ClientID,
		})
		return
	}

	// Shutdown all connected clients
	all := a.registry.List()
	var shutdownAll []string
	var failed []string
	for _, c := range all {
		if c.State != reef.ClientConnected {
			continue
		}
		if err := a.wsServer.SendMessage(c.ID, shutdownMsg); err != nil {
			failed = append(failed, c.ID)
			a.logger.Warn("shutdown send failed",
				slog.String("client_id", c.ID),
				slog.String("error", err.Error()))
		} else {
			shutdownAll = append(shutdownAll, c.ID)
		}
	}

	a.logger.Info("shutdown broadcast",
		slog.Int("sent", len(shutdownAll)),
		slog.Int("failed", len(failed)))

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status": "shutdown_broadcast",
		"sent":   shutdownAll,
		"failed": failed,
		"reason": req.Reason,
	})
}

// handleTaskCancel cancels a queued or running task.
// POST /admin/tasks/cancel with {"task_id": "task-xxx"}
func (a *AdminServer) handleTaskCancel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		TaskID string `json:"task_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
		return
	}
	if req.TaskID == "" {
		http.Error(w, "task_id is required", http.StatusBadRequest)
		return
	}

	if err := a.scheduler.HandleTaskCancelled(req.TaskID); err != nil {
		a.logger.Warn("task cancel failed",
			slog.String("task_id", req.TaskID),
			slog.String("error", err.Error()))
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	a.logger.Info("task cancelled via admin",
		slog.String("task_id", req.TaskID))

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":  "cancelled",
		"task_id": req.TaskID,
	})
}

// POST /admin/tasks/budget
// req:  {"task_id":"...","budget_tokens":200000,"by":"human"}
// resp: {"ok":true,"task_id":"...","budget_tokens":200000}
//
// 两件事分开做：改内存是让「下次派发/后续判断」用新值；写账本是留痕。
// 留痕失败只 warn —— 否则白板一抖，改预算这个动作就失败了。
func (a *AdminServer) handleTaskBudget(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		TaskID       string `json:"task_id"`
		BudgetTokens int64  `json:"budget_tokens"`
		By           string `json:"by"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if req.TaskID == "" {
		writeJSON(w, map[string]any{"ok": false, "error": "task_id is required"})
		return
	}
	if req.BudgetTokens < 0 {
		writeJSON(w, map[string]any{"ok": false, "error": "budget_tokens must be >= 0"})
		return
	}
	if req.By == "" {
		req.By = "human"
	}

	t := a.scheduler.GetTask(req.TaskID)
	if t == nil {
		writeJSON(w, map[string]any{"ok": false, "error": "task not found: " + req.TaskID})
		return
	}
	t.BudgetTokens = req.BudgetTokens

	if err := a.recordBudgetAny(req.TaskID, req.BudgetTokens, req.By); err != nil {
		a.logger.Warn("admin: record budget update failed",
			slog.String("task_id", req.TaskID),
			slog.String("error", err.Error()))
	}
	writeJSON(w, map[string]any{
		"ok": true, "task_id": req.TaskID, "budget_tokens": req.BudgetTokens,
	})
}

// handleTraceArchive 手动触发一次会话归档。
//
// 为什么需要这个端点：sweeper 每日只跑一次，运维需要能立刻补归档；
// 判据脚本也需要一个可重复触发的入口来验证幂等（A4）。
// 未配置归档器时返回 503 而不是 200 —— 让「没开」和「开了但失败」可区分。
func (a *AdminServer) handleTraceArchive(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		TaskID   string `json:"task_id"`
		ClientID string `json:"client_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
		return
	}
	if req.TaskID == "" {
		http.Error(w, "task_id is required", http.StatusBadRequest)
		return
	}
	if a.wsServer == nil || a.wsServer.traceArchiver == nil {
		http.Error(w, "trace archive is not configured (set REEF_TRACE_SESSION_DIRS)", http.StatusServiceUnavailable)
		return
	}
	a.wsServer.traceArchiver.ArchiveForTask(req.TaskID, req.ClientID)

	path := a.wsServer.traceArchiver.ArchivePath(req.TaskID)
	resp := map[string]any{"ok": true, "task_id": req.TaskID, "archive_path": path}
	if fi, err := os.Stat(path); err == nil {
		resp["exists"] = true
		resp["archive_bytes"] = fi.Size()
		resp["archive_mtime_ms"] = fi.ModTime().UnixMilli()
	} else {
		resp["exists"] = false
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}
