package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/zhazhaku/reef/pkg/reef/ledger"
)

// AgentInjector 把一条消息注入 agent 的会话，起一个 turn。
//
// 为什么是接口而不是 *agent.AgentLoop：pkg/reef/server 不 import pkg/agent
// （agent 侧反过来依赖 server），直接引用会成环。用接口把接线责任推给装配方
// （pkg/gateway），server 包只认这三件事。
type AgentInjector interface {
	// InjectTurn 同步执行一个 turn 并返回回复文本。
	// 实现方必须保证 ctx 取消时能中断。
	InjectTurn(ctx context.Context, content, sessionKey, channel, chatID, senderID string) (string, error)
	// MainSessionKey 返回主会话的 session key，
	// 让注入的 turn 能加载完整历史（而不是像 cron 那样每次新开会话）。
	MainSessionKey() string
}

// errNoInjector 表示 Server 没装配注入能力（未接线 / 配置关闭）。
var errNoInjector = errors.New("agent injector not configured")

// errAgentBusy 表示上一个注入的 turn 还在跑。
var errAgentBusy = errors.New("agent busy")

// errDailyCap 表示当日唤醒次数已达上限。
var errDailyCap = errors.New("daily wake cap reached")

// injectRequest 是 POST /api/v2/agent/inject 的请求体。
type injectRequest struct {
	Content        string           `json:"content"`
	IdempotencyKey string           `json:"idempotency_key"`
	Reason         string           `json:"reason"`
	FlowID         string           `json:"flow_id"`
	NodeID         string           `json:"node_id"`
	TriggerSeq     int64            `json:"trigger_seq"`
	Deps           []map[string]any `json:"deps"`
	Channel        string           `json:"channel"`
	ChatID         string           `json:"chat_id"`
	SessionKey     string           `json:"session_key"`
	// SenderID 决定审计里这条消息的来源。空则落 "reef-watcher"。
	SenderID string `json:"sender_id"`
}

// injectState 是注入端点的运行时状态。全部进程内 —— 跨重启的幂等
// 由 watcher 的 state.json（woken_keys）负责，server 只做进程内去重 + 当日计数。
type injectState struct {
	mu        sync.Mutex
	inflight  bool
	seen      map[string]int64 // idempotency_key -> 首次见到的时间（unix ms）
	today     string
	todayN    int
	maxPerDay int
	lastErr   string
	lastAt    time.Time
}

func newInjectState(maxPerDay int) *injectState {
	if maxPerDay <= 0 {
		maxPerDay = 50
	}
	return &injectState{
		seen:      make(map[string]int64),
		maxPerDay: maxPerDay,
	}
}

// SetAgentInjector 装配注入能力。maxPerDay <= 0 时用默认 50。
// 未调用时端点返回 503，零行为变化。
func (a *AdminServer) SetAgentInjector(inj AgentInjector, maxPerDay int) {
	a.injector = inj
	a.injectSt = newInjectState(maxPerDay)
}

// injectorStatus 供 GET /api/v2/agent/inject/status 和诊断使用。
func (a *AdminServer) injectorStatus() map[string]any {
	if a.injector == nil || a.injectSt == nil {
		return map[string]any{"configured": false}
	}
	st := a.injectSt
	st.mu.Lock()
	defer st.mu.Unlock()
	a.rollDayLocked(st)
	return map[string]any{
		"configured":  true,
		"inflight":    st.inflight,
		"today":       st.today,
		"today_wakes": st.todayN,
		"max_per_day": st.maxPerDay,
		"seen_keys":   len(st.seen),
		"last_error":  st.lastErr,
		"last_at":     st.lastAt.Format(time.RFC3339),
	}
}

// rollDayLocked 在跨天时重置当日计数。调用方必须持有 st.mu。
func (a *AdminServer) rollDayLocked(st *injectState) {
	d := time.Now().Format("2006-01-02")
	if st.today != d {
		st.today = d
		st.todayN = 0
	}
	// 顺手清理 24 小时前的幂等键，避免 map 无限增长
	cutoff := time.Now().Add(-24 * time.Hour).UnixMilli()
	for k, ts := range st.seen {
		if ts < cutoff {
			delete(st.seen, k)
		}
	}
}

// handleAgentInjectStatus 是只读诊断端点。
func (a *AdminServer) handleAgentInjectStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(a.injectorStatus())
}

// handleAgentInject 是事件驱动唤醒的注入入口。
//
// 四道闸，顺序有讲究：
//  1. 幂等（同 key 重放不产生第二个 turn）—— 最便宜，先做
//  2. 忙检测（TryLock 失败直接 429，让 watcher 退避重试）
//  3. 日上限（防止图有环或死循环把 token 烧光）
//  4. 起 turn（goroutine + 独立 ctx，不用请求 ctx）
//
// 为什么第 4 步用独立 ctx：请求一返回 ctx 就被取消，turn 会被腰斩。
// 超时用 injectTurnTimeout，与 watcher 的预期一致。
const injectTurnTimeout = 30 * time.Minute

func (a *AdminServer) handleAgentInject(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if a.injector == nil || a.injectSt == nil {
		http.Error(w, "agent injector not configured", http.StatusServiceUnavailable)
		return
	}

	var req injectRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad json: "+err.Error(), http.StatusBadRequest)
		return
	}
	req.Content = strings.TrimSpace(req.Content)
	req.IdempotencyKey = strings.TrimSpace(req.IdempotencyKey)
	if req.Content == "" {
		http.Error(w, "content is required", http.StatusBadRequest)
		return
	}
	if req.IdempotencyKey == "" {
		http.Error(w, "idempotency_key is required", http.StatusBadRequest)
		return
	}
	if req.Reason == "" {
		req.Reason = "manual"
	}
	if req.Channel == "" {
		req.Channel = "feishu"
	}

	st := a.injectSt
	nowMS := time.Now().UnixMilli()

	// 闸 1：幂等
	st.mu.Lock()
	a.rollDayLocked(st)
	if _, ok := st.seen[req.IdempotencyKey]; ok {
		st.mu.Unlock()
		writeInjectJSON(w, http.StatusOK, map[string]any{
			"ok": true, "duplicate": true, "idempotency_key": req.IdempotencyKey,
		})
		return
	}
	// 闸 2：忙
	if st.inflight {
		st.mu.Unlock()
		writeInjectJSON(w, http.StatusTooManyRequests, map[string]any{
			"ok": false, "reason": "agent_busy", "retry_after_ms": 5000,
		})
		return
	}
	// 闸 3：日上限
	if st.todayN >= st.maxPerDay {
		st.mu.Unlock()
		writeInjectJSON(w, http.StatusTooManyRequests, map[string]any{
			"ok": false, "reason": "daily_budget_exceeded",
			"today_wakes": st.todayN, "max_per_day": st.maxPerDay,
		})
		return
	}
	// 占位：先标记，避免同一毫秒内两个请求都通过
	st.seen[req.IdempotencyKey] = nowMS
	st.inflight = true
	st.todayN++
	st.mu.Unlock()

	sessionKey := req.SessionKey
	if sessionKey == "" {
		sessionKey = a.injector.MainSessionKey()
	}

	// sender 默认 "reef-watcher"：不默认 "cron"，
	// 否则审计上分不清「事件驱动」和「定时任务」——两者都显示 cron。
	senderID := req.SenderID
	if senderID == "" {
		senderID = "reef-watcher"
	}
	// chat_id 为空是典型的手工调用失误：消息会落到 "<channel>/direct:direct"
	// 这个空会话里，agent 看起来醒了但其实失忆。用环境变量兜住。
	chatID := req.ChatID
	if chatID == "" {
		chatID = os.Getenv("REEF_DEFAULT_CHAT_ID")
	}
	channel := req.Channel
	if channel == "" {
		channel = "feishu"
	}

	// 闸 4：起 turn。用独立 ctx —— 请求返回不能腰斩 turn。
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), injectTurnTimeout)
		defer cancel()

		resp, err := a.injector.InjectTurn(ctx, req.Content, sessionKey, channel, chatID, senderID)

		st.mu.Lock()
		st.inflight = false
		st.lastAt = time.Now()
		if err != nil {
			st.lastErr = err.Error()
			// 失败要放开幂等键，让 watcher 能重试同一条件
			delete(st.seen, req.IdempotencyKey)
			st.todayN--
		} else {
			st.lastErr = ""
		}
		st.mu.Unlock()

		// 审计：无论成败都落账（失败落 wake_failed）。
		// 落账失败只记日志，不影响 turn 本身 —— 审计不能反过来拖垮执行。
		payload := map[string]any{
			"reason":          req.Reason,
			"flow_id":         req.FlowID,
			"node_id":         req.NodeID,
			"trigger_seq":     req.TriggerSeq,
			"idempotency_key": req.IdempotencyKey,
			"session_key":     sessionKey,
			"channel":         req.Channel,
		}
		if len(req.Deps) > 0 {
			payload["deps"] = req.Deps
		}
		if err != nil {
			payload["error"] = err.Error()
			payload["attempt"] = 1
			if _, rerr := a.recordEvent("wake_failed", payload); rerr != nil && a.logger != nil {
				a.logger.Warn("agent inject: record wake_failed failed", "err", rerr)
			}
			if a.logger != nil {
				a.logger.Error("agent inject: turn failed",
					"key", req.IdempotencyKey, "err", err)
			}
			return
		}
		payload["reply_len"] = len(resp)
		if _, rerr := a.recordEvent("agent_woken", payload); rerr != nil && a.logger != nil {
			a.logger.Warn("agent inject: record agent_woken failed", "err", rerr)
		}
		if a.logger != nil {
			a.logger.Info("agent inject: turn done",
				"key", req.IdempotencyKey, "reason", req.Reason,
				"node", req.NodeID, "reply_len", len(resp))
		}
	}()

	writeInjectJSON(w, http.StatusOK, map[string]any{
		"ok": true, "woken": true,
		"idempotency_key": req.IdempotencyKey,
		"session_key":     sessionKey,
		"today_wakes":     st.todayN,
	})
}

func writeInjectJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// recordEvent 把一条观察类事件写进账本，本地/远端模式都支持。
// 返回 seq 供调用方记录。
//
// 为什么不用 BoardClient 接口：本地是 *Board（有 Record），远端是 *RemoteBoard
// （只有 postJSON）。这里按实际持有的字段分派，比给两边加一个共同方法更省改动。
func (a *AdminServer) recordEvent(evType string, payload map[string]any) (int64, error) {
	switch {
	case a.board != nil:
		ev, err := a.board.Record(evType, "", "", "event-watcher", payload)
		if err != nil {
			return 0, err
		}
		return ev.Seq, nil
	case a.boardProxy != nil:
		var out struct {
			OK  bool  `json:"ok"`
			Seq int64 `json:"seq"`
		}
		body := map[string]any{
			"type":    evType,
			"actor":   "event-watcher",
			"payload": payload,
		}
		if err := a.boardProxy.postJSON("/api/v2/board/record", body, &out); err != nil {
			return 0, err
		}
		if !out.OK {
			return 0, errors.New("board record rejected")
		}
		return out.Seq, nil
	}
	return 0, errors.New("no board configured")
}

// 确保 ledger 包被引用（Record 返回 ledger.Event）。
var _ = ledger.Event{}
