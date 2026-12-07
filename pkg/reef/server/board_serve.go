package server

// 把 Board 暴露成一个独立的 HTTP 服务。
//
// 为什么单独一个文件而不是复用 board_api.go：那边的 handler 挂在 AdminServer
// 上，绑定了 registry / scheduler / 认证中间件。独立白板服务（cmd/board）只需要
// 「账本 + 租约」，不该为了跑起来去构造一个假的 AdminServer。
//
// 端点设计原则：**白板服务是唯一写者**。所有会改变账本的操作都必须能从远端
// 发起，否则多 server 部署时本地 server 无法真正共用同一份账本。
//   - admin 版已有的（events/verify/claims/tasks/needs-human/decisions）保持一致
//   - 额外补上 admin 不需要、但远端客户端必需的 renew / progress / finish

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/zhazhaku/reef/pkg/reef"
	"github.com/zhazhaku/reef/pkg/reef/ledger"
)

// NewBoardMux 返回只包含白板相关端点的 mux。
func NewBoardMux(b *Board, token string, logger *slog.Logger) *http.ServeMux {
	h := &boardHTTP{board: b, token: token, logger: logger}
	mux := http.NewServeMux()

	mux.HandleFunc("/healthz", h.auth(h.handleHealth))
	mux.HandleFunc("/api/v2/board/events", h.auth(h.handleEvents))
	mux.HandleFunc("/api/v2/board/verify", h.auth(h.handleVerify))
	mux.HandleFunc("/api/v2/board/claims", h.auth(h.handleClaims))
	mux.HandleFunc("/api/v2/board/claims/renew", h.auth(h.handleRenew))
	mux.HandleFunc("/api/v2/board/claims/release", h.auth(h.handleRelease))
	mux.HandleFunc("/api/v2/board/tasks", h.auth(h.handleTasks))
	mux.HandleFunc("/api/v2/board/progress", h.auth(h.handleProgress))
	mux.HandleFunc("/api/v2/board/finish", h.auth(h.handleFinish))
	mux.HandleFunc("/api/v2/board/needs-human", h.auth(h.handleNeedsHuman))
	mux.HandleFunc("/api/v2/board/decisions", h.auth(h.handleDecisions))
	// 任务级 gate：远端 server 派发前问准入、创建任务时补写 task_created。
	mux.HandleFunc("/api/v2/board/gate/admitted", h.auth(h.handleGateAdmitted))
	mux.HandleFunc("/api/v2/board/task-created", h.auth(h.handleTaskCreated))
	mux.HandleFunc("/api/v2/board/gate/approve", h.auth(h.handleGateApprove))
	mux.HandleFunc("/api/v2/board/gate/status", h.auth(h.handleGateStatus))
	// 任务换执行者：暂停 / 恢复 / 换人 / 终止。
	// 远端 server 也走这四条（board_api.go 的代理表里有同名路径），
	// 所以两个 mux 的参数与响应必须逐字一致。
	mux.HandleFunc("/api/v2/board/pause", h.auth(h.handlePause))
	mux.HandleFunc("/api/v2/board/resume", h.auth(h.handleResume))
	mux.HandleFunc("/api/v2/board/reassign", h.auth(h.handleReassign))
	mux.HandleFunc("/api/v2/board/cancel", h.auth(h.handleCancel))
	// Agent 注册表：announce/heartbeat 写路径，GET /agents 兼列表与单查（?id=）。
	// 心跳只更新内存，绝不写账本 —— 三个 agent 30s 一次 = 一天 8640 条。
	mux.HandleFunc("/api/v2/board/agents/announce", h.auth(h.handleAgentAnnounce))
	mux.HandleFunc("/api/v2/board/agents/heartbeat", h.auth(h.handleAgentHeartbeat))
	mux.HandleFunc("/api/v2/board/agents", h.auth(h.handleAgents))
	// 预算：人类改上限时留痕（task_budget_updated），并同步内存缓存 ——
	// 否则软闸还在拿旧上限比较，改了等于没改。
	mux.HandleFunc("/api/v2/board/budget", h.auth(h.handleBudgetUpdate))
	// 通用事件写入口：当前只为 flow_*（画布）事件开放。
	// 白板已有 task_* / gate / pause 等专用端点，但画布事件还没有专用端点；
	// Board.Record 本身是通用方法，所以先用一个薄包装把真实数据写进账本。
	// handler 内强制只接受 flow_ 前缀，避免这个口子变成伪造 task_completed 的后门。
	mux.HandleFunc("/api/v2/board/record", h.auth(h.handleRecord))
	// 画布：把 flow_* 事件折叠成图。只读 —— 写还是走上面的 /record。
	mux.HandleFunc("/api/v2/board/flows", h.auth(h.handleFlows))
	return mux
}

type boardHTTP struct {
	board  *Board
	token  string
	logger *slog.Logger
}

func (h *boardHTTP) auth(next http.HandlerFunc) http.HandlerFunc {
	if h.token == "" {
		return next
	}
	want := "Bearer " + h.token
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != want {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

func (h *boardHTTP) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeBoardJSON(w, map[string]any{
		"ok":           true,
		"lease_ttl_ms": h.board.LeaseTTL().Milliseconds(),
		"renew_win_ms": h.board.RenewWindow().Milliseconds(),
	})
}

// GET /api/v2/board/events?since=&limit=&task_id=&type=
func (h *boardHTTP) handleEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	q := r.URL.Query()
	since, _ := strconv.ParseInt(q.Get("since"), 10, 64)
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 || limit > 5000 {
		limit = 500
	}

	var events []ledger.Event
	scanned := 0
	truncated := false
	tipSeq, tipHash := h.board.Ledger().Tip()

	if tid := q.Get("task_id"); tid != "" {
		evs, err := h.board.TaskEvents(tid)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		typ := q.Get("type")
		for i := len(evs) - 1; i >= 0 && len(events) < limit; i-- {
			if typ != "" && evs[i].Type != typ {
				continue
			}
			events = append(events, evs[i])
		}
		// 与全量查询保持同一顺序（旧 -> 新）
		for i, j := 0, len(events)-1; i < j; i, j = i+1, j-1 {
			events[i], events[j] = events[j], events[i]
		}
	} else {
		// ReadRange 的参数是 (fromSeq, toSeq)，不是 (from, limit)。
		// fromSeq=0 表示从头；这里把 since 当作起点，读到 since+limit。
		from := since
		if from > 0 {
			from = from + 1 // since 是"已经见过的最后一条"，从下一条开始
		}

		include := splitCSV(q.Get("type"))
		exclude := splitCSV(q.Get("exclude"))
		if len(include) == 0 && len(exclude) == 0 {
			// 无过滤：保持原路径，一次 ReadRange 取 from 起 limit 条，
			// 不做多余扫描（这是热路径，心跳轮询都走这里）。
			evs, err := h.board.Ledger().ReadRange(from, from+int64(limit))
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			events = append(events, evs...)
		} else {
			// 有过滤：必须扫一个更大的窗口再筛。若只读 limit 条，
			// 「最近 N 条 flow_ 事件」会被占 99.9% 的 task_lease_renewed
			// 挤满，永远取不到目标类型 —— 这正是 task-1-mx22e0jq 查询
			// 超时的根因（type 参数在这个分支被完全丢弃）。
			scanMax, _ := strconv.Atoi(q.Get("scan_max"))
			if scanMax <= 0 || scanMax > 200000 {
				scanMax = 20000
			}
			evs, err := h.board.Ledger().ReadRange(from, from+int64(scanMax))
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			scanned = len(evs)
			for _, ev := range evs {
				if !matchEventType(ev.Type, include, exclude) {
					continue
				}
				events = append(events, ev)
				if len(events) >= limit {
					truncated = true
					break
				}
			}
			// 扫满了窗口但没凑够 limit：说明窗口外可能还有匹配项
			if len(events) < limit && scanned >= scanMax {
				truncated = true
			}
		}
	}
	if events == nil {
		events = []ledger.Event{}
	}

	writeBoardJSON(w, map[string]any{
		"events":    events,
		"count":     len(events),
		"scanned":   scanned,
		"truncated": truncated,
		"tip_seq":   tipSeq,
		"tip_hash":  tipHash,
	})
}

// splitCSV 把 "a,b,c" 拆成 ["a","b","c"]，忽略空白项。空串返回 nil。
func splitCSV(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// matchEventType 判断事件类型是否落进 include/exclude 集合。
// include 为空表示"不限定"，exclude 优先级高于 include。
func matchEventType(typ string, include, exclude []string) bool {
	for _, e := range exclude {
		if typ == e {
			return false
		}
	}
	if len(include) == 0 {
		return true
	}
	for _, i := range include {
		if typ == i {
			return true
		}
	}
	return false
}

// GET /api/v2/board/verify
func (h *boardHTTP) handleVerify(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeBoardJSON(w, verifyPayload(h.board))
}

// verifyPayload is the single source of truth for the /board/verify response.
//
// Two code paths serve this endpoint: the embedded admin endpoint (local board
// mode) and the standalone board service (remote mode, used when several
// servers share one ledger). They used to build the response independently,
// and the standalone one simply serialised ledger.VerifyResult — which had no
// tip_hash — while the admin one hand-assembled a map that did. The Vue board
// page reads tip_hash unconditionally while rendering, so in remote mode the
// page threw during render and went blank right after the first paint.
//
// Keeping one builder means the two paths cannot drift apart again.
func verifyPayload(b *Board) map[string]any {
	res, err := b.Ledger().Verify()
	if err != nil {
		// Never omit tip_hash, not even on the error path: the UI calls
		// .slice() on it before checking anything else.
		return map[string]any{
			"ok":        false,
			"error":     err.Error(),
			"checked":   0,
			"first_seq": 0,
			"last_seq":  0,
			"tip_seq":   0,
			"tip_hash":  "",
		}
	}
	tipSeq, tipHash := b.Ledger().Tip()
	return map[string]any{
		"ok":        res.OK,
		"checked":   res.Checked,
		"first_seq": res.FirstSeq,
		"last_seq":  res.LastSeq,
		"errors":    res.Errors,
		"tip_seq":   tipSeq,
		"tip_hash":  tipHash,
		"dir":       b.Ledger().Dir(),
	}
}

// GET  /api/v2/board/claims             -> 列表（或 ?task_id= 单查）
// POST /api/v2/board/claims             -> 认领
func (h *boardHTTP) handleClaims(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		if tid := r.URL.Query().Get("task_id"); tid != "" {
			claim, ok := h.board.ClaimOf(tid)
			writeBoardJSON(w, map[string]any{"found": ok, "claim": claim})
			return
		}
		claims := h.board.AllClaims()
		if claims == nil {
			claims = []Claim{}
		}
		writeBoardJSON(w, map[string]any{
			"claims":       claims,
			"count":        len(claims),
			"lease_ttl_ms": h.board.LeaseTTL().Milliseconds(),
			"renew_win_ms": h.board.RenewWindow().Milliseconds(),
		})

	case http.MethodPost:
		var req struct {
			TaskID   string `json:"task_id"`
			ClientID string `json:"client_id"`
			Attempt  int    `json:"attempt"`
		}
		if err := decodeJSON(r, &req); err != nil {
			http.Error(w, "bad json: "+err.Error(), http.StatusBadRequest)
			return
		}
		if req.TaskID == "" || req.ClientID == "" {
			http.Error(w, "task_id and client_id required", http.StatusBadRequest)
			return
		}
		ok, holder, err := h.board.Claim(req.TaskID, req.ClientID, req.Attempt)
		if err != nil {
			writeBoardJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		resp := map[string]any{"ok": ok, "holder": holder}
		if claim, found := h.board.ClaimOf(req.TaskID); found {
			resp["claim"] = claim
		}
		writeBoardJSON(w, resp)

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// POST /api/v2/board/claims/renew
func (h *boardHTTP) handleRenew(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		TaskID   string `json:"task_id"`
		ClientID string `json:"client_id"`
	}
	if err := decodeJSON(r, &req); err != nil {
		http.Error(w, "bad json: "+err.Error(), http.StatusBadRequest)
		return
	}
	ok, err := h.board.Renew(req.TaskID, req.ClientID)
	if err != nil {
		writeBoardJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	resp := map[string]any{"ok": ok}
	if claim, found := h.board.ClaimOf(req.TaskID); found {
		resp["lease_until"] = claim.LeaseUntil
		resp["holder"] = claim.ClientID
	}
	writeBoardJSON(w, resp)
}

// POST /api/v2/board/claims/release
func (h *boardHTTP) handleRelease(w http.ResponseWriter, r *http.Request) {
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
		http.Error(w, "bad json: "+err.Error(), http.StatusBadRequest)
		return
	}
	if err := h.board.Release(req.TaskID, req.ClientID, req.Reason); err != nil {
		writeBoardJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeBoardJSON(w, map[string]any{"ok": true})
}

// GET /api/v2/board/tasks[?id=]
func (h *boardHTTP) handleTasks(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if id := r.URL.Query().Get("id"); id != "" {
		sum, ok := h.board.TaskSummary(id)
		if !ok {
			http.Error(w, "task not found", http.StatusNotFound)
			return
		}
		evs, _ := h.board.TaskEvents(id)
		out := make([]ledger.Event, 0, len(evs))
		out = append(out, evs...)
		writeBoardJSON(w, map[string]any{
			"ok":          true,
			"task":        sum,
			"events":      out,
			"event_count": len(out),
		})
		return
	}
	tasks := h.board.AllTaskSummaries()
	if tasks == nil {
		tasks = []BoardTaskSummary{}
	}
	writeBoardJSON(w, map[string]any{"tasks": tasks, "count": len(tasks)})
}

// POST /api/v2/board/progress
func (h *boardHTTP) handleProgress(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		TaskID   string         `json:"task_id"`
		ClientID string         `json:"client_id"`
		Message  string         `json:"message"`
		Extra    map[string]any `json:"extra"`
	}
	if err := decodeJSON(r, &req); err != nil {
		http.Error(w, "bad json: "+err.Error(), http.StatusBadRequest)
		return
	}
	h.board.Progress(req.TaskID, req.ClientID, req.Message, req.Extra)
	writeBoardJSON(w, map[string]any{"ok": true})
}

// POST /api/v2/board/finish
func (h *boardHTTP) handleFinish(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		TaskID   string         `json:"task_id"`
		ClientID string         `json:"client_id"`
		Success  bool           `json:"success"`
		Detail   map[string]any `json:"detail"`
	}
	if err := decodeJSON(r, &req); err != nil {
		http.Error(w, "bad json: "+err.Error(), http.StatusBadRequest)
		return
	}
	if err := h.board.Finish(req.TaskID, req.ClientID, req.Success, req.Detail); err != nil {
		writeBoardJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeBoardJSON(w, map[string]any{"ok": true})
}

// GET /api/v2/board/needs-human
func (h *boardHTTP) handleNeedsHuman(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	pending := h.board.PendingHumanDecisions()
	if pending == nil {
		pending = []BoardTaskSummary{}
	}
	writeBoardJSON(w, map[string]any{"pending": pending, "count": len(pending)})
}

// POST /api/v2/board/decisions
func (h *boardHTTP) handleDecisions(w http.ResponseWriter, r *http.Request) {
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
		http.Error(w, "bad json: "+err.Error(), http.StatusBadRequest)
		return
	}
	if req.By == "" {
		req.By = "human"
	}
	if err := h.board.Decide(req.TaskID, req.Decision, req.Note, req.By); err != nil {
		writeBoardJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeBoardJSON(w, map[string]any{"ok": true})
}

// ── 辅助 ─────────────────────────────────────────────────────────────

func writeBoardJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

// trimSlash 去掉尾部斜杠，供 cmd 层规范化地址使用。
func trimSlash(s string) string { return strings.TrimRight(s, "/") }

// GET /api/v2/board/gate/admitted?task_id=xxx
//
// 远端 server 在派发前调它问「这个任务能不能派」。判定逻辑完全在 Board 里，
// 这里只做 HTTP 包装 —— 复制一份逻辑就会有两套会漂移的规则。
//
// 注意：任务不存在时 GateAdmitted 返回 (false,"task not found in ledger")，
// 这里原样透出。远端 server 的 RemoteBoard 会把它当成「拒绝派发」，
// 这正是想要的：账本里没有的任务不该被派出去。
func (h *boardHTTP) handleGateAdmitted(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	taskID := r.URL.Query().Get("task_id")
	if taskID == "" {
		writeBoardJSON(w, map[string]any{"admitted": false, "reason": "task_id is required"})
		return
	}
	admitted, reason := h.board.GateAdmitted(taskID)
	writeBoardJSON(w, map[string]any{"admitted": admitted, "reason": reason})
}

// POST /api/v2/board/task-created
// body: {"task_id":"...","gate_required":true,"gate_script":"/path/check.sh"}
//
// 远端模式下 server 没有本地账本，任务创建事实必须由白板记录，否则
// GateAdmitted 永远查不到这个任务 → 永远拒绝派发（fail-closed 的代价）。
//
// 幂等由 Board.RecordTaskCreated 负责（已有 task_created 就跳过），这里不重复实现。
func (h *boardHTTP) handleTaskCreated(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		TaskID       string   `json:"task_id"`
		GateRequired bool     `json:"gate_required"`
		GateScript   string   `json:"gate_script"`
		Dependencies []string `json:"dependencies"`
		// 派发匹配 + 预算分组维度（P3）：原先只有上面 4 个字段过线，
		// 导致账本里 required_role 恒空、instruction_len 恒 0。
		InstructionLen int      `json:"instruction_len"`
		RequiredRole   string   `json:"required_role"`
		RequiredSkills []string `json:"required_skills"`
		Priority       int      `json:"priority"`
		BudgetTokens   int64    `json:"budget_tokens"`
		MaxRounds      int      `json:"max_rounds"`
	}
	if err := decodeJSON(r, &req); err != nil {
		http.Error(w, "bad json: "+err.Error(), http.StatusBadRequest)
		return
	}
	if req.TaskID == "" {
		writeBoardJSON(w, map[string]any{"ok": false, "error": "task_id is required"})
		return
	}
	// instruction 全文不过线（体积大且无判定用途），但 instruction_len 要留痕：
	// 它是「任务规模」的粗略代理，P3 建议表在 role 缺失时可退化成按长度分桶。
	// dependencies 例外 —— 它是 GateAdmitted 的判据来源，缺了整个依赖门失效。
	t := &reef.Task{
		ID:             req.TaskID,
		GateRequired:   req.GateRequired,
		GateScript:     req.GateScript,
		Dependencies:   req.Dependencies,
		InstructionLen: req.InstructionLen,
		RequiredRole:   req.RequiredRole,
		RequiredSkills: req.RequiredSkills,
		Priority:       req.Priority,
		BudgetTokens:   req.BudgetTokens,
		MaxRounds:      req.MaxRounds,
	}
	if err := h.board.RecordTaskCreated(t); err != nil {
		writeBoardJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeBoardJSON(w, map[string]any{"ok": true})
}

// POST /api/v2/board/gate/approve
//
// 人类审批入口。远端白板模式（REEF_BOARD_URL）下，server 这边的 admin 只是
// 个代理，真正的账本在独立 board 服务里，所以审批必须落在这里 —— 否则
// 「声明了门控但没人审批 → 拒绝派发」这条规则在多 server 部署下会把任务
// 永久卡在队列里，人却没有入口去放行。
func (h *boardHTTP) handleGateApprove(w http.ResponseWriter, r *http.Request) {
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
		writeBoardJSON(w, map[string]any{"ok": false, "error": "bad json: " + err.Error()})
		return
	}
	if err := h.board.GateApprove(req.TaskID, req.By, req.Script, req.ScriptMD5, req.Note); err != nil {
		writeBoardJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeBoardJSON(w, map[string]any{"ok": true, "task_id": req.TaskID, "by": req.By})
}

// GET /api/v2/board/gate/status?task_id=xxx
//
// 只读查询，不写事件。返回「这个任务声明了门控吗 / 谁批的 / 连续失败几次」，
// 供 UI 和运维判断「任务是不是卡在等审批」而不是「卡在没人抢」。
func (h *boardHTTP) handleGateStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	taskID := r.URL.Query().Get("task_id")
	if taskID == "" {
		writeBoardJSON(w, map[string]any{"ok": false, "error": "task_id is required"})
		return
	}
	st := h.board.GateStatusOf(taskID)
	writeBoardJSON(w, map[string]any{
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

// ── 任务换执行者：Pause / Resume / Reassign / Cancel ──────────────────
//
// 四个端点都遵循同一套约定：
//   - 方法不是 POST → 405（与其他写端点一致）
//   - body 解不出 → 400
//   - 业务拒绝（无 claim / 未暂停 / 不是 owner）→ HTTP 200 + {"ok":false,"error":"..."}
//     理由：与其他 board 端点一致，不引入新的错误语义（规格 §7）。
//     调用方看 ok 字段，而不是 HTTP 状态码。

// POST /api/v2/board/pause
// req:  {"task_id":"...","client_id":"...","by":"human","reason":"..."}
// resp: {"ok":true,"task_id":"...","paused":true}
func (h *boardHTTP) handlePause(w http.ResponseWriter, r *http.Request) {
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
		http.Error(w, "bad json: "+err.Error(), http.StatusBadRequest)
		return
	}
	if req.By == "" {
		req.By = "human"
	}
	paused, err := h.board.Pause(req.TaskID, req.ClientID, req.By, req.Reason)
	if err != nil {
		writeBoardJSON(w, map[string]any{"ok": false, "task_id": req.TaskID, "error": err.Error()})
		return
	}
	if !paused {
		writeBoardJSON(w, map[string]any{
			"ok": false, "task_id": req.TaskID, "paused": false,
			"error": "not paused: no claim / already paused / not the owner",
		})
		return
	}
	writeBoardJSON(w, map[string]any{"ok": true, "task_id": req.TaskID, "paused": true})
}

// POST /api/v2/board/resume
// req:  {"task_id":"...","client_id":"...","by":"human"}
// resp: {"ok":true,"task_id":"...","paused":false}
func (h *boardHTTP) handleResume(w http.ResponseWriter, r *http.Request) {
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
		http.Error(w, "bad json: "+err.Error(), http.StatusBadRequest)
		return
	}
	if req.By == "" {
		req.By = "human"
	}
	resumed, err := h.board.Resume(req.TaskID, req.ClientID, req.By)
	if err != nil {
		writeBoardJSON(w, map[string]any{"ok": false, "task_id": req.TaskID, "error": err.Error()})
		return
	}
	if !resumed {
		writeBoardJSON(w, map[string]any{
			"ok": false, "task_id": req.TaskID, "paused": true,
			"error": "not resumed: no claim / not paused / not the owner",
		})
		return
	}
	writeBoardJSON(w, map[string]any{"ok": true, "task_id": req.TaskID, "paused": false})
}

// POST /api/v2/board/reassign
// req:  {"task_id":"...","from_client":"...","to_client":"...","by":"human","reason":"..."}
// resp: {"ok":true,"task_id":"...","to_client":"...","attempt":2}
func (h *boardHTTP) handleReassign(w http.ResponseWriter, r *http.Request) {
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
		http.Error(w, "bad json: "+err.Error(), http.StatusBadRequest)
		return
	}
	if req.By == "" {
		req.By = "human"
	}
	attempt, err := h.board.Reassign(req.TaskID, req.FromClient, req.ToClient, req.By, req.Reason)
	if err != nil {
		writeBoardJSON(w, map[string]any{"ok": false, "task_id": req.TaskID, "error": err.Error()})
		return
	}
	writeBoardJSON(w, map[string]any{
		"ok": true, "task_id": req.TaskID,
		"to_client": req.ToClient, "attempt": attempt,
	})
}

// POST /api/v2/board/cancel
// req:  {"task_id":"...","by":"human","reason":"..."}
// resp: {"ok":true,"task_id":"..."}
func (h *boardHTTP) handleCancel(w http.ResponseWriter, r *http.Request) {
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
		http.Error(w, "bad json: "+err.Error(), http.StatusBadRequest)
		return
	}
	if req.By == "" {
		req.By = "human"
	}
	if err := h.board.Cancel(req.TaskID, req.By, req.Reason); err != nil {
		writeBoardJSON(w, map[string]any{"ok": false, "task_id": req.TaskID, "error": err.Error()})
		return
	}
	writeBoardJSON(w, map[string]any{"ok": true, "task_id": req.TaskID})
}

// ── Agent 注册表 ────────────────────────────────────────────────────

// POST /api/v2/board/agents/announce
// req:  AgentAnnounce
// resp: {"ok":true,"agent_id":"xiaoxi","changed":true}
//
// changed=false 表示 static_hash 命中幂等：静态信息一字未变，没有写事件。
func (h *boardHTTP) handleAgentAnnounce(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req AgentAnnounce
	if err := decodeJSON(r, &req); err != nil {
		http.Error(w, "bad json: "+err.Error(), http.StatusBadRequest)
		return
	}
	changed, err := h.board.announce(req)
	if err != nil {
		writeBoardJSON(w, map[string]any{"ok": false, "agent_id": req.AgentID, "error": err.Error()})
		return
	}
	writeBoardJSON(w, map[string]any{"ok": true, "agent_id": req.AgentID, "changed": changed})
}

// POST /api/v2/board/agents/heartbeat
// req:  {"agent_id":"xiaoxi","active_tasks":["task-1-x"],"load":1}
// resp: {"ok":true}
func (h *boardHTTP) handleAgentHeartbeat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		AgentID     string   `json:"agent_id"`
		ActiveTasks []string `json:"active_tasks"`
		Load        int      `json:"load"`
	}
	if err := decodeJSON(r, &req); err != nil {
		http.Error(w, "bad json: "+err.Error(), http.StatusBadRequest)
		return
	}
	h.board.AgentHeartbeat(req.AgentID, req.ActiveTasks, req.Load)
	writeBoardJSON(w, map[string]any{"ok": true})
}

// GET /api/v2/board/agents          → {"agents":[...],"count":N}
// GET /api/v2/board/agents?id=xxx   → AgentView；未知 id → {"ok":false,"error":...}
func (h *boardHTTP) handleAgents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if id := r.URL.Query().Get("id"); id != "" {
		v, ok := h.board.Agent(id)
		if !ok {
			writeBoardJSON(w, map[string]any{"ok": false, "error": "unknown agent: " + id})
			return
		}
		writeBoardJSON(w, v)
		return
	}
	list := h.board.Agents()
	writeBoardJSON(w, map[string]any{"agents": list, "count": len(list)})
}

// ── 预算：改上限并留痕 ──────────────────────────────────────────────

// recordBudgetUpdate 写 task_budget_updated 事件，并同步 Board 的内存缓存。
//
// 为什么必须同步缓存：软闸（Board.Progress）读的是 b.budgets[taskID]，
// 只写事件不更新缓存的话，改完预算要等进程重启（replayTaskBudgets）才生效。
// 同时清掉 budgetWarned，让新上限重新获得一次 95% 预警机会。
func recordBudgetUpdate(b *Board, taskID string, budgetTokens int64, by string) error {
	if taskID == "" {
		return fmt.Errorf("task_id is required")
	}
	if budgetTokens < 0 {
		return fmt.Errorf("budget_tokens must be >= 0")
	}
	if !b.hasTask(taskID) {
		return fmt.Errorf("task not found in ledger: %s", taskID)
	}
	if _, err := b.Record(ledger.EvTaskBudgetUpdated, taskID, "", by, map[string]any{
		"budget": budgetTokens,
		"by":     by,
	}); err != nil {
		return err
	}
	b.mu.Lock()
	if budgetTokens > 0 {
		b.budgets[taskID] = budgetTokens
	} else {
		delete(b.budgets, taskID) // 0 = 取消限额
	}
	delete(b.budgetWarned, taskID)
	b.mu.Unlock()
	return nil
}

// hasTask 判断账本里是否有该任务的任何事件（只读）。
func (b *Board) hasTask(taskID string) bool {
	_, ok := b.TaskSummary(taskID)
	return ok
}

// POST /api/v2/board/budget
// req:  {"task_id":"...","budget_tokens":200000,"by":"human"}
// resp: {"ok":true,"task_id":"...","budget_tokens":200000}
func (h *boardHTTP) handleBudgetUpdate(w http.ResponseWriter, r *http.Request) {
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
		http.Error(w, "bad json: "+err.Error(), http.StatusBadRequest)
		return
	}
	if req.By == "" {
		req.By = "human"
	}
	if err := recordBudgetUpdate(h.board, req.TaskID, req.BudgetTokens, req.By); err != nil {
		writeBoardJSON(w, map[string]any{"ok": false, "task_id": req.TaskID, "error": err.Error()})
		return
	}
	writeBoardJSON(w, map[string]any{
		"ok": true, "task_id": req.TaskID, "budget_tokens": req.BudgetTokens,
	})
}

// POST /api/v2/board/record
//
// 通用事件写入口 —— 当前只为 flow_*（画布）事件开放。
//
// 为什么需要它：白板的事件端点都是按业务拆开的（claims / progress / finish /
// pause / budget ...），每类事件一个专用 handler 做语义校验。而画布事件在
// Step 1 阶段还没有自己的语义层，只有一个「原样落账本」的需求，所以这里开一个
// 薄包装，直接转给 Board.Record。
//
// 三条约束，都是为了不让这个口子变成后门：
//  1. 只接受 flow_ 前缀。否则任何人 POST 一条 task_completed 就能绕开
//     状态机直接把任务标成完成 —— 账本会如实记录，但派生状态会被骗。
//  2. payload 走 decodeJSON（有体积上限），不额外放宽。
//  3. actor 为空时落 "human"，保证每条事件都能回答「谁写的」。
//
// req:  {"type":"flow_created","task_id":"","client_id":"","actor":"",
//
//	"payload":{"flow_id":"...","name":"..."}}
//
// resp: {"ok":true,"seq":123,"hash":"ab12...","type":"flow_created"}
func (h *boardHTTP) handleRecord(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Type     string         `json:"type"`
		TaskID   string         `json:"task_id"`
		ClientID string         `json:"client_id"`
		Actor    string         `json:"actor"`
		Payload  map[string]any `json:"payload"`
	}
	if err := decodeJSON(r, &req); err != nil {
		http.Error(w, "bad json: "+err.Error(), http.StatusBadRequest)
		return
	}
	req.Type = strings.TrimSpace(req.Type)
	if req.Type == "" {
		writeBoardJSON(w, map[string]any{"ok": false, "error": "type is required"})
		return
	}
	// 白名单：flow_*（画布）、trace_*（会话归档 P1-A / 运维留痕 / 空转检测 P2-B）、
	// dream_*（dreaming 裁决 P2-C）、agent_woken / wake_failed（事件驱动唤醒的审计 A1）。
	// 为什么是显式枚举而不是任意 type：POST task_completed 就能绕开状态机伪造完成，
	// 所以外部可写的事件类型必须逐个列出来。
	// 后三类都是纯观察/裁决类事件，不参与任务状态机推导，因此与 flow_* 同级开放。
	if !strings.HasPrefix(req.Type, "flow_") && !strings.HasPrefix(req.Type, "trace_") &&
		!strings.HasPrefix(req.Type, "dream_") &&
		req.Type != "agent_woken" && req.Type != "wake_failed" {
		writeBoardJSON(w, map[string]any{
			"ok":    false,
			"error": "only flow_*/trace_*/dream_*/agent_woken/wake_failed event types are accepted here (got \"" + req.Type + "\")",
		})
		return
	}
	if req.Actor == "" {
		req.Actor = "human"
	}
	ev, err := h.board.Record(req.Type, req.TaskID, req.ClientID, req.Actor, req.Payload)
	if err != nil {
		writeBoardJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeBoardJSON(w, map[string]any{
		"ok":   true,
		"seq":  ev.Seq,
		"hash": ev.Hash,
		"type": ev.Type,
	})
}

// GET /api/v2/board/flows            列表（只读，从事件流折叠）
// GET /api/v2/board/flows?id=xxx     单张图 + 它的原始事件
//
// 为什么是读接口而不是一个可变的图对象：见 flow.go 顶部注释。一句话 ——
// 图是折叠出来的，没有"改图"这个动作，只有"追加一条事件"。
//
// 每次请求都从头折叠。当前量级（几十条 flow 事件、几百条总事件）耗时在
// 微秒级，加缓存反而引入"缓存与账本不一致"的新问题。等真慢了再说。
func (h *boardHTTP) handleFlows(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	tipSeq, tipHash := h.board.Ledger().Tip()

	var events []ledger.Event
	if tipSeq > 0 {
		evs, err := h.board.Ledger().ReadRange(1, tipSeq)
		if err != nil {
			writeBoardJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		events = evs
	}

	flows := FoldFlows(events)

	if id := r.URL.Query().Get("id"); id != "" {
		for _, f := range flows {
			if f.FlowID != id {
				continue
			}
			// 只带这张图自己的事件，免得前端拿到全量后还要自己过滤
			own := make([]ledger.Event, 0, f.ActualCount+2)
			for _, ev := range events {
				if !strings.HasPrefix(ev.Type, "flow_") {
					continue
				}
				if strField(ev.Payload, "flow_id") != id {
					continue
				}
				own = append(own, ev)
			}
			writeBoardJSON(w, map[string]any{
				"ok":       true,
				"flow":     f,
				"events":   own,
				"tip_seq":  tipSeq,
				"tip_hash": tipHash,
			})
			return
		}
		writeBoardJSON(w, map[string]any{"ok": false, "error": "flow not found: " + id})
		return
	}

	writeBoardJSON(w, map[string]any{
		"ok":       true,
		"flows":    flows,
		"count":    len(flows),
		"tip_seq":  tipSeq,
		"tip_hash": tipHash,
	})
}
