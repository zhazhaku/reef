package server

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/zhazhaku/reef/pkg/reef/ledger"
)

// boardRoutes registers the /api/v2/board/* endpoints on the admin mux.
//
// These endpoints are what make the ledger useful to a human: without them the
// event log is write-only, and "what is happening right now" could only be
// answered by grepping JSONL on disk.
func (a *AdminServer) boardRoutes(mux *http.ServeMux) {
	// 远端白板模式：本进程不持有账本，原样转发给白板服务。
	// 必须在注册本地 handler 之前分流，否则 a.board 为 nil 会让所有端点 500。
	if a.board == nil && a.boardProxy != nil {
		proxy := a.boardProxy.ProxyHandler()
		for _, p := range []string{
			"/api/v2/board/events",
			"/api/v2/board/verify",
			"/api/v2/board/claims",
			"/api/v2/board/claims/renew",
			"/api/v2/board/claims/release",
			"/api/v2/board/tasks",
			"/api/v2/board/progress",
			"/api/v2/board/finish",
			"/api/v2/board/needs-human",
			"/api/v2/board/decisions",
			// 任务级 gate：远端模式下这四条也必须在代理表里。
			// 漏掉它们时表现为「本地模式能审批、多 server 部署下全是 404」——
			// 门控在那种部署里会静默失效，因为人根本点不到审批按钮。
			"/api/v2/board/gate/admitted",
			"/api/v2/board/gate/approve",
			"/api/v2/board/gate/status",
			"/api/v2/board/task-created",
			// 任务换执行者：远端模式下这四条也必须在代理表里，
			// 否则「本地能暂停、多 server 部署下 404」。
			"/api/v2/board/pause",
			"/api/v2/board/resume",
			"/api/v2/board/reassign",
			"/api/v2/board/cancel",
			// Agent 注册表：远端模式下这三条也必须转发，否则
			// 「本地能看名册、多 server 部署下 404」。
			"/api/v2/board/agents",
			"/api/v2/board/agents/announce",
			"/api/v2/board/agents/heartbeat",
			// 预算留痕：远端模式下 admin 改预算要能写到白板。
			"/api/v2/board/budget",
			// 通用事件写入口（当前只放行 flow_*）：远端模式下画布事件
			// 也必须能转给白板，否则多 server 部署下画布只能读不能写。
			"/api/v2/board/record",
			// 画布折叠结果（只读）：远端模式下 UI 也要能拿到图。
			"/api/v2/board/flows",
		} {
			path := p
			mux.HandleFunc(path, a.authMiddleware(func(w http.ResponseWriter, r *http.Request) {
				proxy.ServeHTTP(w, r)
				// 远端白板模式下，审批事件写进了远端账本，但本地调度器毫不知情 ——
				// 于是出现「批准了却永远不派发，必须再提交一个任务才会动」。
				// 这里补一次派发扫描：approve 是人的动作，派发是机器的动作，
				// 两者不能靠「恰好有人又提交了任务」来串联。
				// 只在 POST 且路径是 gate/approve 时触发；TryDispatch 本身幂等、空扫代价极小。
				if a.scheduler != nil && r.Method == http.MethodPost &&
					path == "/api/v2/board/gate/approve" {
					go a.scheduler.TryDispatch()
				}
			}))
		}
		return
	}
	if a.board == nil {
		return
	}

	if a.board == nil {
		return
	}
	mux.HandleFunc("/api/v2/board/events", a.authMiddleware(a.handleBoardEvents))
	mux.HandleFunc("/api/v2/board/verify", a.authMiddleware(a.handleBoardVerify))
	mux.HandleFunc("/api/v2/board/claims", a.authMiddleware(a.handleBoardClaims))
	mux.HandleFunc("/api/v2/board/claims/release", a.authMiddleware(a.handleBoardRelease))
	mux.HandleFunc("/api/v2/board/tasks", a.authMiddleware(a.handleBoardTasks))
	mux.HandleFunc("/api/v2/board/needs-human", a.authMiddleware(a.handleBoardNeedsHuman))
	mux.HandleFunc("/api/v2/board/decisions", a.authMiddleware(a.handleBoardDecisions))
	mux.HandleFunc("/api/v2/board/gate/approve", a.authMiddleware(a.handleBoardGateApprove))
	mux.HandleFunc("/api/v2/board/gate/status", a.authMiddleware(a.handleBoardGateStatus))
	mux.HandleFunc("/api/v2/board/pause", a.authMiddleware(a.handleBoardPause))
	mux.HandleFunc("/api/v2/board/resume", a.authMiddleware(a.handleBoardResume))
	mux.HandleFunc("/api/v2/board/reassign", a.authMiddleware(a.handleBoardReassign))
	mux.HandleFunc("/api/v2/board/cancel", a.authMiddleware(a.handleBoardCancel))
	mux.HandleFunc("/api/v2/board/budget", a.authMiddleware(a.handleBoardBudget))
}

// GET /api/v2/board/events?since=<seq>&limit=<n>&task_id=<id>&type=<type>
func (a *AdminServer) handleBoardEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	q := r.URL.Query()
	since, _ := strconv.ParseInt(q.Get("since"), 10, 64)
	limit := 200
	if v, err := strconv.Atoi(q.Get("limit")); err == nil && v > 0 {
		limit = v
	}
	if limit > 5000 {
		limit = 5000
	}
	taskID := q.Get("task_id")
	evType := q.Get("type")

	events := a.board.Ledger().Since(since)
	if taskID != "" || evType != "" {
		filtered := make([]ledger.Event, 0, len(events))
		for _, ev := range events {
			if taskID != "" && ev.TaskID != taskID {
				continue
			}
			if evType != "" && ev.Type != evType {
				continue
			}
			filtered = append(filtered, ev)
		}
		events = filtered
	}
	// Return the newest `limit` events but in chronological order, so a caller
	// that asks for "the last 50" does not have to re-sort.
	if len(events) > limit {
		events = events[len(events)-limit:]
	}
	tipSeq, tipHash := a.board.Ledger().Tip()
	writeJSON(w, map[string]any{
		"events":   events,
		"count":    len(events),
		"tip_seq":  tipSeq,
		"tip_hash": tipHash,
	})
}

// GET /api/v2/board/verify — recompute the whole hash chain.
func (a *AdminServer) handleBoardVerify(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// Shared with the standalone board service so local and remote modes return
	// the same field set. See verifyPayload in board_serve.go.
	writeJSON(w, verifyPayload(a.board))
}

// GET /api/v2/board/claims — live leases.
func (a *AdminServer) handleBoardClaims(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		claims := a.board.AllClaims()
		writeJSON(w, map[string]any{
			"claims":       claims,
			"count":        len(claims),
			"lease_ttl_ms": a.board.LeaseTTL().Milliseconds(),
			"renew_win_ms": a.board.RenewWindow().Milliseconds(),
		})
	case http.MethodPost:
		var req struct {
			TaskID   string `json:"task_id"`
			ClientID string `json:"client_id"`
			Attempt  int    `json:"attempt"`
		}
		if err := decodeJSON(r, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		ok, holder, err := a.board.Claim(req.TaskID, req.ClientID, req.Attempt)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": ok, "holder": holder, "task_id": req.TaskID, "client_id": req.ClientID})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// POST /api/v2/board/claims/release {task_id, client_id, reason}
func (a *AdminServer) handleBoardRelease(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		TaskID   string `json:"task_id"`
		ClientID string `json:"client_id"`
		Reason   string `json:"reason"`
	}
	if err := decodeJSON(r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := a.board.Release(req.TaskID, req.ClientID, req.Reason); err != nil {
		writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, map[string]any{"ok": true, "task_id": req.TaskID})
}

// GET /api/v2/board/tasks           — derived state of every task seen in the log
// GET /api/v2/board/tasks?id=<id>   — one task with its full event history
func (a *AdminServer) handleBoardTasks(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	id := r.URL.Query().Get("id")
	if id != "" {
		sum, ok := a.board.TaskSummary(id)
		if !ok {
			writeJSON(w, map[string]any{"ok": false, "error": "task not found in ledger", "task_id": id})
			return
		}
		events, err := a.board.TaskEvents(id)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "task": sum, "events": events, "event_count": len(events)})
		return
	}
	sums := a.board.AllTaskSummaries()
	writeJSON(w, map[string]any{"tasks": sums, "count": len(sums)})
}

// GET /api/v2/board/needs-human — decisions waiting on a human.
func (a *AdminServer) handleBoardNeedsHuman(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	pending := a.board.PendingHumanDecisions()
	writeJSON(w, map[string]any{"pending": pending, "count": len(pending)})
}

// POST /api/v2/board/decisions {task_id, decision, note, by}
func (a *AdminServer) handleBoardDecisions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		TaskID   string `json:"task_id"`
		Decision string `json:"decision"`
		Note     string `json:"note"`
		By       string `json:"by"`
	}
	if err := decodeJSON(r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.Decision) == "" {
		http.Error(w, "decision is required", http.StatusBadRequest)
		return
	}
	if req.By == "" {
		req.By = "human"
	}
	if err := a.board.Decide(req.TaskID, req.Decision, req.Note, req.By); err != nil {
		writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, map[string]any{"ok": true, "task_id": req.TaskID, "decision": req.Decision})
}

// POST /api/v2/board/gate/approve
//
// body: {"task_id":"...","by":"ran","script":"/path/to/check.sh","note":"同意按此判据"}
// 200:  {"ok":true}
// 400:  {"ok":false,"error":"..."}
//
// 为什么要人填 script：审批的是「这个任务用这份判据」，不是「这个任务随便过」。
// 脚本指纹（md5）由调用方算好带上，账本里存一份，事后能对上「当时批的是哪一版」。
func (a *AdminServer) handleBoardGateApprove(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		TaskID    string `json:"task_id"`
		By        string `json:"by"`
		Script    string `json:"script"`
		ScriptMD5 string `json:"script_md5"`
		Note      string `json:"note"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	// 先确认任务真的在账本里。
	//
	// Board.GateApprove 只校验三个必填字段非空，不查任务是否存在 —— 给一个
	// 拼错的 task_id 也会「审批成功」，在账本里留下一条指向空气的审批记录。
	// 审批是人的动作，错一次要能当场看见，所以在这里挡掉。
	if _, ok := a.board.TaskSummary(req.TaskID); !ok {
		writeJSON(w, map[string]any{"ok": false, "error": "task not found in ledger"})
		return
	}
	if err := a.board.GateApprove(req.TaskID, req.By, req.Script, req.ScriptMD5, req.Note); err != nil {
		writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}

	// [B] 审批写完账本之后，主动踢一次派发扫描。
	//
	// 决策是人的动作，派发是机器的动作 —— 两者不能在同一把锁里耦合：
	//   · 这个端点会被 Web UI 轮询调用，同步调 TryDispatch 会让 HTTP 响应
	//     等完整个匹配扫描；
	//   · TryDispatch 内部取 Scheduler 的写锁，与 handler 的调用栈叠加，
	//     后续改动里很容易制造死锁。
	// 所以必须 go（异步）。scheduler 为 nil 时跳过：某些测试/只读部署只挂
	// 白板不给调度器，approve 仍应成功。
	if a.scheduler != nil {
		go a.scheduler.TryDispatch()
	}

	writeJSON(w, map[string]any{"ok": true, "task_id": req.TaskID, "by": req.By})
}

// GET /api/v2/board/gate/status?task_id=xxx
//
// 返回该任务的 gate 现状（全部从账本推导，不读内存）。
func (a *AdminServer) handleBoardGateStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	taskID := r.URL.Query().Get("task_id")
	if taskID == "" {
		writeJSON(w, map[string]any{"ok": false, "error": "task_id is required"})
		return
	}
	st := a.board.GateStatusOf(taskID)
	writeJSON(w, map[string]any{
		"task_id":         st.TaskID,
		"gate_required":   st.GateRequired,
		"gate_script":     st.GateScript,
		"approved":        st.Approved,
		"approved_by":     st.ApprovedBy,
		"streak":          st.Streak,
		"last_failed_ids": st.LastFailedIDs,
		"needs_human":     st.NeedsHuman,
	})
}

// ── 任务换执行者（本地模式） ─────────────────────────────────────────
//
// 与 board_serve.go 的同名端点参数、响应逐字一致；差别只有认证中间件
// 与「本地 Board 直连 / 远端由上面的代理表转发」。

// POST /api/v2/board/pause
func (a *AdminServer) handleBoardPause(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		TaskID   string `json:"task_id"`
		ClientID string `json:"client_id"`
		By       string `json:"by"`
		Reason   string `json:"reason"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if req.By == "" {
		req.By = "human"
	}
	paused, err := a.board.Pause(req.TaskID, req.ClientID, req.By, req.Reason)
	if err != nil {
		writeJSON(w, map[string]any{"ok": false, "task_id": req.TaskID, "error": err.Error()})
		return
	}
	if !paused {
		writeJSON(w, map[string]any{
			"ok": false, "task_id": req.TaskID, "paused": false,
			"error": "not paused: no claim / already paused / not the owner",
		})
		return
	}
	writeJSON(w, map[string]any{"ok": true, "task_id": req.TaskID, "paused": true})
}

// POST /api/v2/board/resume
func (a *AdminServer) handleBoardResume(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		TaskID   string `json:"task_id"`
		ClientID string `json:"client_id"`
		By       string `json:"by"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if req.By == "" {
		req.By = "human"
	}
	resumed, err := a.board.Resume(req.TaskID, req.ClientID, req.By)
	if err != nil {
		writeJSON(w, map[string]any{"ok": false, "task_id": req.TaskID, "error": err.Error()})
		return
	}
	if !resumed {
		writeJSON(w, map[string]any{
			"ok": false, "task_id": req.TaskID, "paused": true,
			"error": "not resumed: no claim / not paused / not the owner",
		})
		return
	}
	writeJSON(w, map[string]any{"ok": true, "task_id": req.TaskID, "paused": false})
}

// POST /api/v2/board/reassign
func (a *AdminServer) handleBoardReassign(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		TaskID     string `json:"task_id"`
		FromClient string `json:"from_client"`
		ToClient   string `json:"to_client"`
		By         string `json:"by"`
		Reason     string `json:"reason"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if req.By == "" {
		req.By = "human"
	}
	attempt, err := a.board.Reassign(req.TaskID, req.FromClient, req.ToClient, req.By, req.Reason)
	if err != nil {
		writeJSON(w, map[string]any{"ok": false, "task_id": req.TaskID, "error": err.Error()})
		return
	}
	writeJSON(w, map[string]any{
		"ok": true, "task_id": req.TaskID,
		"to_client": req.ToClient, "attempt": attempt,
	})
}

// POST /api/v2/board/cancel
func (a *AdminServer) handleBoardCancel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		TaskID string `json:"task_id"`
		By     string `json:"by"`
		Reason string `json:"reason"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if req.By == "" {
		req.By = "human"
	}
	if err := a.board.Cancel(req.TaskID, req.By, req.Reason); err != nil {
		writeJSON(w, map[string]any{"ok": false, "task_id": req.TaskID, "error": err.Error()})
		return
	}
	writeJSON(w, map[string]any{"ok": true, "task_id": req.TaskID})
}

// ── 预算 ───────────────────────────────────────────────────────────

// POST /api/v2/board/budget — 只写账本 + 同步缓存（本地模式）。
func (a *AdminServer) handleBoardBudget(w http.ResponseWriter, r *http.Request) {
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
	if req.By == "" {
		req.By = "human"
	}
	if err := recordBudgetUpdate(a.board, req.TaskID, req.BudgetTokens, req.By); err != nil {
		writeJSON(w, map[string]any{"ok": false, "task_id": req.TaskID, "error": err.Error()})
		return
	}
	writeJSON(w, map[string]any{"ok": true, "task_id": req.TaskID, "budget_tokens": req.BudgetTokens})
}

// recordBudgetAny 把「改预算」留痕到当前模式的白板。
// 失败由调用方记 warn —— 留痕失败不该让改预算本身失败。
func (a *AdminServer) recordBudgetAny(taskID string, budgetTokens int64, by string) error {
	if a.board != nil {
		return recordBudgetUpdate(a.board, taskID, budgetTokens, by)
	}
	if a.boardProxy != nil {
		body := map[string]any{"task_id": taskID, "budget_tokens": budgetTokens, "by": by}
		var out struct {
			OK    bool   `json:"ok"`
			Error string `json:"error"`
		}
		if err := a.boardProxy.postJSON("/api/v2/board/budget", body, &out); err != nil {
			return err
		}
		if !out.OK {
			if out.Error == "" {
				out.Error = "unknown error"
			}
			return fmt.Errorf("board budget: %s", out.Error)
		}
		return nil
	}
	return fmt.Errorf("no board configured")
}
