package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeInjector 记录调用次数，可选择性阻塞以测试忙检测。
type fakeInjector struct {
	mu          sync.Mutex
	calls       int
	lastBody    string
	lastKey     string
	lastSender  string
	lastChannel string
	lastChatID  string
	err         error
	release     chan struct{} // 非 nil 时 InjectTurn 阻塞到 close
	enteredCh   chan struct{} // 非 nil 时每次进入 InjectTurn 发一个信号
}

func (f *fakeInjector) InjectTurn(ctx context.Context, content, sessionKey, channel, chatID, senderID string) (string, error) {
	f.mu.Lock()
	f.calls++
	f.lastBody = content
	f.lastKey = sessionKey
	f.lastSender = senderID
	f.lastChannel = channel
	f.lastChatID = chatID
	rel := f.release
	ent := f.enteredCh
	err := f.err
	f.mu.Unlock()
	if ent != nil {
		select {
		case ent <- struct{}{}:
		default:
		}
	}
	if rel != nil {
		select {
		case <-rel:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	if err != nil {
		return "", err
	}
	return "ok", nil
}

// 与真实 adapter 一致：返回空串，让下游按 channel/chatID 的 scope 路由。
// 2026-11-25 生产实测：传 BuildMainSessionKey(agentID) 会让注入落进空会话（失忆）。
func (f *fakeInjector) MainSessionKey() string { return "" }

func (f *fakeInjector) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func newInjectTestServer(maxPerDay int) (*AdminServer, *fakeInjector) {
	a := &AdminServer{}
	f := &fakeInjector{}
	a.SetAgentInjector(f, maxPerDay)
	return a, f
}

func doInject(t *testing.T, a *AdminServer, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/api/v2/agent/inject", strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	a.handleAgentInject(rec, req)
	return rec
}

func decodeRec(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode response: %v (body=%q)", err, rec.Body.String())
	}
	return out
}

// 未装配 injector 时必须是 503，不能是 200 也不能 panic。
// 这条保证「老二进制 + 新配置」不会变成静默失败。
func TestAgentInject_NotConfigured(t *testing.T) {
	a := &AdminServer{}
	rec := doInject(t, a, map[string]any{"content": "x", "idempotency_key": "k1"})
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("want 503 got %d", rec.Code)
	}
}

// 缺 content 或缺 idempotency_key 都必须 400。
func TestAgentInject_RequiresContentAndKey(t *testing.T) {
	a, f := newInjectTestServer(50)

	rec := doInject(t, a, map[string]any{"idempotency_key": "k1"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing content: want 400 got %d", rec.Code)
	}
	rec = doInject(t, a, map[string]any{"content": "x"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing key: want 400 got %d", rec.Code)
	}
	if f.callCount() != 0 {
		t.Fatalf("no turn should start on bad input, got %d", f.callCount())
	}
}

// 正常注入：200 + woken:true，且 turn 真的被调用了一次。
func TestAgentInject_HappyPath(t *testing.T) {
	a, f := newInjectTestServer(50)
	rec := doInject(t, a, map[string]any{
		"content": "【自动推进】继续", "idempotency_key": "wake:f:n:abc",
		"reason": "deps_satisfied", "flow_id": "f", "node_id": "n",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("want 200 got %d body=%s", rec.Code, rec.Body.String())
	}
	out := decodeRec(t, rec)
	if out["woken"] != true {
		t.Fatalf("want woken=true got %v", out["woken"])
	}
	if out["session_key"] != "" {
		t.Fatalf("want empty session_key (route by scope), got %v", out["session_key"])
	}
	waitFor(t, func() bool { return f.callCount() == 1 })
}

// 幂等：同 key 第二次必须返回 duplicate，且不产生第二个 turn。
// 这是整条链路最重要的一条 —— watcher 重试时不能把 agent 唤醒两次。
func TestAgentInject_Idempotent(t *testing.T) {
	a, f := newInjectTestServer(50)
	body := map[string]any{"content": "x", "idempotency_key": "same-key"}

	rec1 := doInject(t, a, body)
	if rec1.Code != http.StatusOK {
		t.Fatalf("first: want 200 got %d", rec1.Code)
	}
	waitFor(t, func() bool { return f.callCount() == 1 })

	rec2 := doInject(t, a, body)
	if rec2.Code != http.StatusOK {
		t.Fatalf("second: want 200 got %d", rec2.Code)
	}
	out := decodeRec(t, rec2)
	if out["duplicate"] != true {
		t.Fatalf("second call: want duplicate=true got %v", out)
	}
	// 再等一会儿，确认没有第二次调用
	time.Sleep(120 * time.Millisecond)
	if n := f.callCount(); n != 1 {
		t.Fatalf("duplicate must not start a second turn, calls=%d", n)
	}
}

// 忙检测：上一个 turn 还没结束，新请求（不同 key）必须 429 而不是排队。
func TestAgentInject_BusyReturns429(t *testing.T) {
	a, f := newInjectTestServer(50)
	f.release = make(chan struct{})
	f.enteredCh = make(chan struct{}, 1)

	rec1 := doInject(t, a, map[string]any{"content": "a", "idempotency_key": "k-a"})
	if rec1.Code != http.StatusOK {
		t.Fatalf("first: want 200 got %d", rec1.Code)
	}
	// 等 turn 真的进入（否则 inflight 可能还没置位就被读到）
	select {
	case <-f.enteredCh:
	case <-time.After(2 * time.Second):
		t.Fatal("turn never entered")
	}

	rec2 := doInject(t, a, map[string]any{"content": "b", "idempotency_key": "k-b"})
	if rec2.Code != http.StatusTooManyRequests {
		t.Fatalf("busy: want 429 got %d body=%s", rec2.Code, rec2.Body.String())
	}
	out := decodeRec(t, rec2)
	if out["reason"] != "agent_busy" {
		t.Fatalf("want reason=agent_busy got %v", out["reason"])
	}

	close(f.release)
	waitFor(t, func() bool {
		st := a.injectorStatus()
		return st["inflight"] == false
	})
}

// 日上限：超过上限后 429，且不再起 turn。
func TestAgentInject_DailyCap(t *testing.T) {
	a, f := newInjectTestServer(2)
	for i := 0; i < 2; i++ {
		rec := doInject(t, a, map[string]any{
			"content": "x", "idempotency_key": "k" + string(rune('a'+i)),
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("call %d: want 200 got %d", i, rec.Code)
		}
		waitFor(t, func() bool { return a.injectorStatus()["inflight"] == false })
	}
	rec := doInject(t, a, map[string]any{"content": "x", "idempotency_key": "k3"})
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("over cap: want 429 got %d", rec.Code)
	}
	out := decodeRec(t, rec)
	if out["reason"] != "daily_budget_exceeded" {
		t.Fatalf("want reason=daily_budget_exceeded got %v", out["reason"])
	}
	if n := f.callCount(); n != 2 {
		t.Fatalf("cap must block the third turn, calls=%d", n)
	}
}

// 失败必须释放幂等键 —— 否则 watcher 永远无法重试同一个条件。
func TestAgentInject_FailureReleasesKey(t *testing.T) {
	a, f := newInjectTestServer(50)
	f.err = context.DeadlineExceeded

	rec1 := doInject(t, a, map[string]any{"content": "x", "idempotency_key": "retry-me"})
	if rec1.Code != http.StatusOK {
		t.Fatalf("first: want 200 got %d", rec1.Code)
	}
	waitFor(t, func() bool { return f.callCount() == 1 })
	waitFor(t, func() bool { return a.injectorStatus()["inflight"] == false })

	// 同一个 key 再来一次：不能是 duplicate，要真的重试
	f.mu.Lock()
	f.err = nil
	f.mu.Unlock()
	rec2 := doInject(t, a, map[string]any{"content": "x", "idempotency_key": "retry-me"})
	out := decodeRec(t, rec2)
	if out["duplicate"] == true {
		t.Fatalf("failed key must be retryable, got duplicate")
	}
	waitFor(t, func() bool { return f.callCount() == 2 })
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not met within 3s")
}
