package server

// 白板的两种接入方式。
//
// 单机部署时 server 自己持有 *Board（本地账本）；多 server 部署时账本只能有
// 一个写者（append-only + hash 链，两个进程同时写会让 seq 与 prev 断裂、
// verify 直接判整本作废），所以必须有一个独立的白板服务，其余 server 通过
// HTTP 访问它 —— 这就是 *RemoteBoard。
//
// 两者的语义必须完全一致，因此抽成 BoardClient 接口：server 侧 10 处调用点
// 不区分自己用的是哪一种。

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/zhazhaku/reef/pkg/reef"
)

// GateUnreachablePrefix 标记「没问到白板」，与「白板明确拒绝」区分开。
//
// 为什么需要这个区分（P1 改动的核心）：
//   - 明确拒绝：结论可以缓存（带 TTL），同一轮派发里不必反复问
//   - 不可达：结论绝不能缓存，否则白板恢复后仍会拿旧结论拦任务
//
// 两边共用同一个常量，避免字符串字面量在 scheduler 与 board_client 之间漂移。
const GateUnreachablePrefix = "board unreachable: "

// BoardClient 是 server 对白板的全部依赖面。
type BoardClient interface {
	// Claim 原子认领。ok=false 且 holder 非空表示已被别人持有（正常结果，不是错误）。
	Claim(taskID, clientID string, attempt int) (ok bool, holder string, err error)
	// Renew 续租。返回 false 表示租约已失效。
	Renew(taskID, clientID string) (bool, error)
	// Progress 记录进度（隐式续约）。失败只记日志，不阻塞任务。
	Progress(taskID, clientID, message string, extra map[string]any)
	// Finish 记录任务终态。
	Finish(taskID, clientID string, success bool, detail map[string]any) error
	// ClaimOf 查当前持有者。
	ClaimOf(taskID string) (Claim, bool)
	// SetExpireHandler 注册租约过期回调（仅本地实现有效）。
	SetExpireHandler(fn func(taskID, holder string))
	// StartSweeper 启动过期扫描（仅本地实现有效，远端由白板服务自己扫描）。
	StartSweeper(ctx context.Context)
	// Announce 记录 agent 静态信息。幂等：静态信息未变时不写账本。
	// 失败必须返回 error —— 注册失败意味着别的 agent 查不到自己，运维要知道。
	Announce(a AgentAnnounce) error
	// AgentHeartbeat 只更新内存状态（last_seen/active_tasks/load），不写账本。
	// 失败只记日志：丢一次心跳不影响正确性，30 秒后还有下一次。
	AgentHeartbeat(agentID string, activeTasks []string, load int)

	// GateResult 记录一次任务级 gate 的执行结果，写 task_gate_result 账本事件。
	//
	// 远端实现必须做事件名 fallback：远端白板的白名单可能还没放 task_ 前缀
	// （那正是防止伪造状态机的设计），此时退到 trace_gate_result ——
	// trace_ 语义是「痕迹/观测」，与状态机无关，暂挂成立。
	// 两种名字读侧都要认（见 board.Board.gateFailureStreak 的筛选）。
	//
	// 返回的 requeue/streak 只在本地实现有意义；远端返回 0,0，由调用方决定是否退化。
	GateResult(taskID, clientID string, ok bool, failedIDs, outputTail string) (requeue bool, streak int, err error)

	// Close 释放资源。
	Close() error
}

// 编译期断言：本地 Board 必须满足接口。
var _ BoardClient = (*Board)(nil)

// 编译期断言：远端白板也必须能满足任务级 gate 的准入接口（补丁 C）。
var _ GateAdmitter = (*RemoteBoard)(nil)

// RemoteBoard 通过 HTTP 访问独立的白板服务。
//
// 设计取舍：不带本地缓存、不做本地重放。白板是唯一真相源，读到旧值比读到
// 自己编的值安全。代价是白板不可达时 Claim/Renew 会失败 —— 这由上层重试与
// （后续的）本地 outbox 处理，而不是在这里假装成功。
type RemoteBoard struct {
	baseURL  string
	token    string
	client   *http.Client
	logger   *slog.Logger
	leaseTTL time.Duration
}

// RemoteBoardOptions 配置远端白板客户端。
type RemoteBoardOptions struct {
	BaseURL  string // 例如 http://10.8.0.1:18080
	Token    string // 可选 Bearer token
	Timeout  time.Duration
	Logger   *slog.Logger
	LeaseTTL time.Duration // 仅用于日志与上层展示，实际租约由白板服务决定
}

// NewRemoteBoard 创建远端白板客户端。
//
// 构造时**不**探活：白板可能比 server 晚启动，构造期失败会让 server 起不来。
// 真正的连通性由第一次调用暴露。
func NewRemoteBoard(opts RemoteBoardOptions) *RemoteBoard {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &RemoteBoard{
		baseURL:  strings.TrimRight(opts.BaseURL, "/"),
		token:    opts.Token,
		client:   &http.Client{Timeout: timeout},
		logger:   logger,
		leaseTTL: opts.LeaseTTL,
	}
}

// Claim 把认领请求转发给白板服务。
func (r *RemoteBoard) Claim(taskID, clientID string, attempt int) (bool, string, error) {
	var out struct {
		OK     bool   `json:"ok"`
		Holder string `json:"holder"`
		Error  string `json:"error"`
	}
	body := map[string]any{
		"task_id":   taskID,
		"client_id": clientID,
		"attempt":   attempt,
	}
	if err := r.postJSON("/api/v2/board/claims", body, &out); err != nil {
		return false, "", err
	}
	if out.Error != "" && !out.OK && out.Holder == "" {
		return false, "", fmt.Errorf("board claim: %s", out.Error)
	}
	return out.OK, out.Holder, nil
}

// Renew 续租。
func (r *RemoteBoard) Renew(taskID, clientID string) (bool, error) {
	var out struct {
		OK       bool   `json:"ok"`
		Holder   string `json:"holder"`
		LeaseEnd int64  `json:"lease_until"`
		Error    string `json:"error"`
	}
	body := map[string]any{"task_id": taskID, "client_id": clientID}
	if err := r.postJSON("/api/v2/board/claims/renew", body, &out); err != nil {
		return false, err
	}
	if out.Error != "" && !out.OK && out.Holder == "" {
		return false, fmt.Errorf("board renew: %s", out.Error)
	}
	return out.OK, nil
}

// Progress 上报进度。失败只记日志 —— 进度丢一条不影响任务正确性，
// 但把错误往上抛会打断正常的执行循环。
func (r *RemoteBoard) Progress(taskID, clientID, message string, extra map[string]any) {
	body := map[string]any{
		"task_id":   taskID,
		"client_id": clientID,
		"message":   message,
	}
	if len(extra) > 0 {
		body["extra"] = extra
	}
	var out map[string]any
	if err := r.postJSON("/api/v2/board/progress", body, &out); err != nil {
		r.logger.Debug("remote board progress failed",
			slog.String("task_id", taskID),
			slog.String("error", err.Error()))
	}
}

// Finish 上报终态。
func (r *RemoteBoard) Finish(taskID, clientID string, success bool, detail map[string]any) error {
	body := map[string]any{
		"task_id":   taskID,
		"client_id": clientID,
		"success":   success,
	}
	if len(detail) > 0 {
		body["detail"] = detail
	}
	var out map[string]any
	return r.postJSON("/api/v2/board/finish", body, &out)
}

// ClaimOf 查当前持有者。白板不可达时返回 false —— 调用方随后会走
// "未知持有者" 分支，不会误判成"没人持有"。
func (r *RemoteBoard) ClaimOf(taskID string) (Claim, bool) {
	var out struct {
		Found bool  `json:"found"`
		Claim Claim `json:"claim"`
	}
	if err := r.getJSON("/api/v2/board/claims?task_id="+url.QueryEscape(taskID), &out); err != nil {
		r.logger.Debug("remote board claim query failed",
			slog.String("task_id", taskID),
			slog.String("error", err.Error()))
		return Claim{}, false
	}
	if !out.Found {
		return Claim{}, false
	}
	return out.Claim, true
}

// SetExpireHandler 对远端实现是空操作：租约扫描由白板服务自己做，
// 过期通知通过 server 侧的 RequeueExpired 路径到达。
func (r *RemoteBoard) SetExpireHandler(fn func(taskID, holder string)) {}

// StartSweeper 对远端实现是空操作。
func (r *RemoteBoard) StartSweeper(ctx context.Context) {}

// Close 关闭空闲连接。
func (r *RemoteBoard) Close() error {
	r.client.CloseIdleConnections()
	return nil
}

// ── HTTP 辅助 ────────────────────────────────────────────────────────

func (r *RemoteBoard) postJSON(path string, body any, out any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}
	req, err := http.NewRequest(http.MethodPost, r.baseURL+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if r.token != "" {
		req.Header.Set("Authorization", "Bearer "+r.token)
	}
	return r.do(req, out)
}

func (r *RemoteBoard) getJSON(path string, out any) error {
	req, err := http.NewRequest(http.MethodGet, r.baseURL+path, nil)
	if err != nil {
		return err
	}
	if r.token != "" {
		req.Header.Set("Authorization", "Bearer "+r.token)
	}
	return r.do(req, out)
}

func (r *RemoteBoard) do(req *http.Request, out any) error {
	resp, err := r.client.Do(req)
	if err != nil {
		return fmt.Errorf("board request %s: %w", req.URL.Path, err)
	}
	defer resp.Body.Close()

	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if readErr != nil {
		return fmt.Errorf("read body: %w", readErr)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// 白板用 http.Error 返回纯文本错误体，直接带出去便于定位
		return fmt.Errorf("board %s -> HTTP %d: %s", req.URL.Path, resp.StatusCode,
			strings.TrimSpace(string(raw)))
	}
	if out == nil || len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("decode %s: %w", req.URL.Path, err)
	}
	return nil
}

// ProxyHandler 返回一个把请求原样转发到白板服务的 handler。
//
// AdminServer 用它暴露 /api/v2/board/*：远端模式下 admin 不持有账本，
// 但 UI 仍然需要这些端点，所以直接透传而不是在本地再实现一遍查询逻辑。
// 这样 UI 看到的永远是账本本身的答案，不会因为本地的投影副本而漂移。
func (r *RemoteBoard) ProxyHandler() http.Handler {
	target := r.baseURL
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		outURL := target + req.URL.RequestURI()
		outReq, err := http.NewRequestWithContext(req.Context(), req.Method, outURL, req.Body)
		if err != nil {
			http.Error(w, "board proxy: "+err.Error(), http.StatusBadGateway)
			return
		}
		outReq.Header = req.Header.Clone()
		if r.token != "" {
			outReq.Header.Set("Authorization", "Bearer "+r.token)
		}

		resp, err := r.client.Do(outReq)
		if err != nil {
			http.Error(w, "board proxy: "+err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()

		for k, vs := range resp.Header {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, io.LimitReader(resp.Body, 8<<20))
	})
}

// ── 任务级 gate（补丁 C：远端白板也要拦） ──────────────────────────

// GateAdmitted 向白板询问「这个任务允许派发吗」。
//
// 判定规则仍然只在白板侧的 Board.GateAdmitted 实现一份，这里只做 HTTP 转发 ——
// 复制一份规则就有两套会漂移的判定，最终两边答案不一致时没人说得清哪个对。
//
// 🔴 白板不可达时 **fail-closed：返回 false（拒绝派发）**，不是放行。
//
// 理由：放行意味着「连不上就不管门控了」—— 那这道门在最需要它的时候恰好失效，
// 而白板挂了往往正说明集群出了状况，此时更该停手而不是抢跑。代价是任务停在
// 队列里等人处理：这是可观察、可恢复的失败，比「静默跳过一个本该拦住的检查」好。
func (r *RemoteBoard) GateAdmitted(taskID string) (bool, string) {
	var out struct {
		Admitted bool   `json:"admitted"`
		Reason   string `json:"reason"`
	}
	if err := r.getJSON("/api/v2/board/gate/admitted?task_id="+url.QueryEscape(taskID), &out); err != nil {
		r.logger.Warn("remote board unreachable, denying dispatch (fail-closed)",
			slog.String("task_id", taskID),
			slog.String("error", err.Error()))
		return false, GateUnreachablePrefix + err.Error()
	}
	return out.Admitted, out.Reason
}

// RecordEvent 把一条任意类型的事件写进远端账本。
//
// 为什么需要它：BoardClient 接口里只有类型化的方法（RecordTaskCreated / GateResult /
// RecordTraceArchived 等），但 trace_* 、dream_* 这类观测事件是动态的，不可能为每个
// 事件名都加一个方法。这个方法是 /api/v2/board/record 的薄包装。
//
// 注意：白板侧的白名单仍然生效 —— 只有 flow_* / trace_* / agent_woken / wake_failed
// 会被接受，其他类型返回 ok=false。调用方要把这个当失败处理（会进 spool 重试），
// 否则事件会静默消失。
func (r *RemoteBoard) RecordEvent(evType, taskID, clientID, actor string, payload map[string]any) error {
	if evType == "" {
		return fmt.Errorf("remote board: event type is required")
	}
	body := map[string]any{
		"type": evType,
	}
	if taskID != "" {
		body["task_id"] = taskID
	}
	if clientID != "" {
		body["client_id"] = clientID
	}
	if actor != "" {
		body["actor"] = actor
	}
	if payload != nil {
		body["payload"] = payload
	}
	var out struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := r.postJSON("/api/v2/board/record", body, &out); err != nil {
		return err
	}
	if !out.OK {
		if out.Error == "" {
			out.Error = "unknown error"
		}
		return fmt.Errorf("remote board record: %s", out.Error)
	}
	return nil
}

// RecordTaskCreated 把任务创建事实（含 gate 声明）转给白板。
//
// 返回的 error 由调用方（Scheduler.Submit）记 warn 后继续入队 —— 任务创建本身
// 不该因为账本写不进去而失败，否则任务根本进不了队列，连重试都没有对象。
//
// 注意失败后果仍是 fail-closed：白板里没有 task_created → 下一次 GateAdmitted
// 查不到该任务 → 拒绝派发。所以「写不进去」只会让任务卡在队列，不会绕过 gate。
func (r *RemoteBoard) RecordTaskCreated(t *reef.Task) error {
	if t == nil || t.ID == "" {
		return fmt.Errorf("remote board: task is required")
	}
	body := map[string]any{
		"task_id":       t.ID,
		"gate_required": t.GateRequired,
		"gate_script":   t.GateScript,
		// 依赖必须跟着过线。远端模式下属一漏这里，独立 board 上的任务就
		// 永远没有 dependencies，依赖门在多 server 部署下等于没装。
		"dependencies": t.Dependencies,
		// 派发匹配 + 预算分组维度（记忆融合 P3）。
		//
		// 这几个字段原先不过线，注释写的理由是「属于本地调度信息，账本只是留痕」。
		// 那个判断在 P3 之前是对的，但 P3 让 required_role 变成了**判定依据** ——
		// 预算建议表按「同类任务」分组算 EWMA，「同类」的定义就是 role + skills。
		// 实测后果：账本里 149 条 task_created 的 required_role 全为空、
		// instruction_len 恒为 0，建议表只能把所有任务塞进「(未声明)」。
		// instruction 全文不过线，只传长度（P3 的退化分组维度）
		"instruction_len": len(t.Instruction),
		"required_role":   t.RequiredRole,
		"required_skills": t.RequiredSkills,
		"priority":        t.Priority,
		"budget_tokens":   t.BudgetTokens,
		"max_rounds":      t.MaxRounds,
	}
	var out struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := r.postJSON("/api/v2/board/task-created", body, &out); err != nil {
		return err
	}
	if !out.OK {
		if out.Error == "" {
			out.Error = "unknown error"
		}
		return fmt.Errorf("remote board task-created: %s", out.Error)
	}
	return nil
}

// ── Agent 注册表（远端） ─────────────────────────────────────────────
//
// 与任务类方法的关键差别在失败语义：
//   Announce      失败 → 返回 error（注册不上是运维事件）
//   AgentHeartbeat 失败 → 只 debug（心跳是周期性的，丢一次无所谓）

// Announce 把 agent 静态信息转发给白板服务。
func (r *RemoteBoard) Announce(a AgentAnnounce) error {
	var out struct {
		OK      bool   `json:"ok"`
		Changed bool   `json:"changed"`
		Error   string `json:"error"`
	}
	if err := r.postJSON("/api/v2/board/agents/announce", a, &out); err != nil {
		return err
	}
	if !out.OK {
		if out.Error == "" {
			out.Error = "unknown error"
		}
		return fmt.Errorf("remote board announce: %s", out.Error)
	}
	return nil
}

// AgentHeartbeat 把心跳转给白板服务；失败只记 debug。
func (r *RemoteBoard) AgentHeartbeat(agentID string, activeTasks []string, load int) {
	body := map[string]any{
		"agent_id":     agentID,
		"active_tasks": activeTasks,
		"load":         load,
	}
	var out struct {
		OK bool `json:"ok"`
	}
	if err := r.postJSON("/api/v2/board/agents/heartbeat", body, &out); err != nil {
		r.logger.Debug("remote board heartbeat failed",
			slog.String("agent_id", agentID),
			slog.String("error", err.Error()))
	}
}

// GateResult 把任务级 gate 结果写到远端白板。
//
// 为什么必须补这一条：a13 之前 applyTaskGate 里有一句类型断言
//
//	lb, ok := s.board.(*Board); if !ok { return false, false }
//
// 远端模式下 s.board 是 *RemoteBoard，断言必然失败 —— 于是 client 明明
// 跑完了 gate（日志里有 `task gate executed ok=true`），server 侧却直接放弃，
// task_gate_result 一条都写不进去。2026-11-27 的端到端验证就是这么卡住的。
//
// 事件名 fallback：远端白名单可能只认 flow_*/trace_*。先试 task_gate_result，
// 被白名单拒绝再退到 trace_gate_result。两种名字读侧都认。
//
// requeue/streak 在远端一律返回 0：streak 要扫本任务的历史 gate 事件才能算，
// 那是白板侧的职责。远端模式下调用方应退化为「只记录不重排」，并留 warn。
func (r *RemoteBoard) GateResult(taskID, clientID string, ok bool, failedIDs, outputTail string) (bool, int, error) {
	if taskID == "" {
		return false, 0, fmt.Errorf("remote board: taskID is required")
	}
	if len(outputTail) > 2000 {
		outputTail = outputTail[len(outputTail)-2000:]
	}

	var lastErr error
	for _, evType := range []string{"task_gate_result", "trace_gate_result"} {
		body := map[string]any{
			"type":    evType,
			"task_id": taskID,
			"actor":   clientID,
			"payload": map[string]any{
				"client_id":   clientID,
				"ok":          ok,
				"failed_ids":  failedIDs,
				"output_tail": outputTail,
			},
		}
		var out struct {
			OK    bool   `json:"ok"`
			Error string `json:"error"`
		}
		if err := r.postJSON("/api/v2/board/record", body, &out); err != nil {
			return false, 0, err
		}
		if out.OK {
			return false, 0, nil
		}
		lastErr = fmt.Errorf("remote board: gate result rejected: %s", out.Error)
		if !strings.Contains(out.Error, "event types are accepted") {
			// 不是白名单问题，换名字也没用
			return false, 0, lastErr
		}
	}
	return false, 0, lastErr
}
