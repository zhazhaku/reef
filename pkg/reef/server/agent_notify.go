package server

// 通知端点：把「告诉人」从「让 agent 干活」里拆出来。
//
// 为什么不能复用 /api/v2/agent/inject：
//   inject 会起一个完整 turn（实测 20-60 秒、1-3 万 token）。
//   而「部署完成 / 任务失败 / 预算熔断」这类事不需要 agent 思考 ——
//   只需要一句话送到人手上。用 inject 做通知，等于每次通知都开一场会。
//
// 为什么通知是独立的一等公民：
//   任务链是 研究 → 分析 → 设计 → 开发 → 验证 → 部署 → 重启 → 验证结果 → 通知。
//   最后一环不是「agent 干活」，是「把结果说出来」。
//   把它做成 inject 的副作用，就会出现「部署成功但没人知道」——
//   2026-11-26 那次重启就是：二进制换了、进程起来了，
//   但通知链路只做了 inject 一半，于是人只能从后台日志发现。
//
// 幂等：调用方可传 idempotency_key，同一 key 在进程内只发一次。
// 跨重启的幂等由调用方（watcher state）负责，与 inject 端点同一策略。

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// Notifier 把一段文本投递到指定的 channel。
//
// 实现方是 gateway 的 channels.Manager —— server 不直接持有飞书凭据，
// 也就不需要在 server 里复制一套鉴权逻辑。
type Notifier interface {
	Notify(ctx context.Context, channel, chatID, text string) error
}

// notifyRequest 是 POST /api/v2/agent/notify 的请求体。
type notifyRequest struct {
	Text    string `json:"text"`
	Channel string `json:"channel"`
	ChatID  string `json:"chat_id"`
	// IdempotencyKey 可选。同一 key 进程内只投递一次。
	IdempotencyKey string `json:"idempotency_key"`
	// Event / RefSeq 仅用于日志与排障：标出这条通知是被哪个事件触发的。
	Event  string `json:"event"`
	RefSeq int64  `json:"ref_seq"`
}

// notifyState 是通知端点的运行时状态。
type notifyState struct {
	mu      sync.Mutex
	seen    map[string]int64 // idempotency_key -> unix ms
	sent    int64            // 累计成功投递数
	lastAt  time.Time
	lastErr string
	maxSeen int
}

func newNotifyState() *notifyState {
	return &notifyState{seen: map[string]int64{}, maxSeen: 2000}
}

// handleAgentNotify 投递一条通知，不起 turn。
func (a *AdminServer) handleAgentNotify(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeInjectJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST only"})
		return
	}
	if a.notifier == nil {
		writeInjectJSON(w, http.StatusServiceUnavailable, map[string]any{
			"ok": false, "error": "notifier not configured",
		})
		return
	}

	var req notifyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeInjectJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid json"})
		return
	}
	text := strings.TrimSpace(req.Text)
	if text == "" {
		writeInjectJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "text required"})
		return
	}

	channel := req.Channel
	if channel == "" {
		channel = "feishu"
	}
	chatID := req.ChatID
	if chatID == "" {
		chatID = os.Getenv("REEF_DEFAULT_CHAT_ID")
	}
	if chatID == "" {
		writeInjectJSON(w, http.StatusBadRequest, map[string]any{
			"ok": false, "error": "chat_id required (or set REEF_DEFAULT_CHAT_ID)",
		})
		return
	}

	st := a.notifySt
	if st == nil {
		st = newNotifyState()
		a.notifySt = st
	}

	// 幂等闸：同 key 直接返回 duplicate，不重复打扰人。
	key := strings.TrimSpace(req.IdempotencyKey)
	if key != "" {
		st.mu.Lock()
		if _, ok := st.seen[key]; ok {
			st.mu.Unlock()
			writeInjectJSON(w, http.StatusOK, map[string]any{
				"ok": true, "duplicate": true, "idempotency_key": key,
			})
			return
		}
		st.seen[key] = time.Now().UnixMilli()
		st.mu.Unlock()
	}

	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()

	err := a.notifier.Notify(ctx, channel, chatID, text)

	st.mu.Lock()
	st.lastAt = time.Now()
	if err != nil {
		st.lastErr = err.Error()
		// 失败要放开 key，让调用方重试同一条通知
		if key != "" {
			delete(st.seen, key)
		}
	}
	if err == nil {
		st.sent++
	}
	// 简单的上限保护：key 表无限增长会吃内存
	if len(st.seen) > st.maxSeen {
		cut := len(st.seen) - st.maxSeen
		for k := range st.seen {
			if cut <= 0 {
				break
			}
			delete(st.seen, k)
			cut--
		}
	}
	sent := st.sent
	st.mu.Unlock()

	if err != nil {
		writeInjectJSON(w, http.StatusBadGateway, map[string]any{
			"ok": false, "error": "send failed: " + err.Error(),
		})
		return
	}

	writeInjectJSON(w, http.StatusOK, map[string]any{
		"ok": true, "sent": true, "total_sent": sent,
		"channel": channel, "event": req.Event, "ref_seq": req.RefSeq,
	})
}

// handleAgentNotifyStatus 只读诊断。
func (a *AdminServer) handleAgentNotifyStatus(w http.ResponseWriter, r *http.Request) {
	st := a.notifySt
	out := map[string]any{"configured": a.notifier != nil}
	if st != nil {
		st.mu.Lock()
		out["total_sent"] = st.sent
		out["last_error"] = st.lastErr
		if !st.lastAt.IsZero() {
			out["last_at"] = st.lastAt.UTC().Format(time.RFC3339)
		}
		out["seen_keys"] = len(st.seen)
		st.mu.Unlock()
	}
	writeInjectJSON(w, http.StatusOK, out)
}
