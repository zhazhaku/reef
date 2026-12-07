package server

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/zhazhaku/reef/pkg/reef/ledger"
)

// newBoardServeTest 起一个独立白板服务（cmd/board 用的那套 mux），
// 而不是 admin mux —— type 过滤的 bug 就在 board_serve.go 的这个 handler 里。
func newBoardServeTest(t *testing.T) (*httptest.Server, *Board) {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	board, err := NewBoard(BoardOptions{Dir: t.TempDir(), Logger: logger})
	if err != nil {
		t.Fatalf("NewBoard: %v", err)
	}
	t.Cleanup(func() { board.Close() })

	srv := httptest.NewServer(NewBoardMux(board, "", logger))
	t.Cleanup(srv.Close)
	return srv, board
}

type evResp struct {
	Events []struct {
		Seq  int64  `json:"seq"`
		Type string `json:"type"`
	} `json:"events"`
	Count     int   `json:"count"`
	Scanned   int   `json:"scanned"`
	Truncated bool  `json:"truncated"`
	TipSeq    int64 `json:"tip_seq"`
}

func getEvents(t *testing.T, base, query string) evResp {
	t.Helper()
	res, err := http.Get(base + "/api/v2/board/events" + query)
	if err != nil {
		t.Fatalf("GET %s: %v", query, err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET %s -> %d", query, res.StatusCode)
	}
	var out evResp
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		t.Fatalf("decode %s: %v", query, err)
	}
	return out
}

// seedMixed 造一份「心跳淹没」的账本：1 条 flow_created + 大量 task_lease_renewed。
func seedMixed(t *testing.T, b *Board, heartbeats int) {
	t.Helper()
	if _, err := b.Record(EvFlowCreated, "", "worker", "worker",
		map[string]any{"flow_id": "f1", "node_id": "root"}); err != nil {
		t.Fatalf("record flow_created: %v", err)
	}
	for i := 0; i < heartbeats; i++ {
		if _, err := b.Record(ledger.EvTaskLeaseRenewed, "t1", "worker", "worker",
			map[string]any{"lease_until": 1, "attempt": 1}); err != nil {
			t.Fatalf("record renew %d: %v", i, err)
		}
	}
	if _, err := b.Record(ledger.EvTaskCompleted, "t1", "worker", "worker",
		map[string]any{"result": "ok"}); err != nil {
		t.Fatalf("record completed: %v", err)
	}
}

// TestBoardEventsTypeFilter 是 task-1-mx22e0jq 超时的回归测试。
//
// 旧行为：无 task_id 时走 ReadRange(from, from+limit-1)，type 参数被完全丢弃，
// 于是「最近 5 条 flow_ 事件」返回的是 seq 1-5，跟 type 毫无关系。
func TestBoardEventsTypeFilter(t *testing.T) {
	srv, board := newBoardServeTest(t)
	seedMixed(t, board, 300)

	got := getEvents(t, srv.URL, "?type=flow_created&limit=10")

	if got.Count == 0 {
		t.Fatalf("type=flow_created 返回 0 条（应至少 1 条），scanned=%d", got.Scanned)
	}
	for _, e := range got.Events {
		if e.Type != EvFlowCreated {
			t.Fatalf("返回了 type=%s，want 只有 %s", e.Type, EvFlowCreated)
		}
	}
	if got.Scanned < 300 {
		t.Fatalf("scanned=%d，说明没有扫过心跳窗口就放弃了", got.Scanned)
	}
}

// TestBoardEventsExcludeHeartbeats 覆盖最实用的场景：
// exclude=task_lease_renewed 把 99.9% 的噪音剔掉。
func TestBoardEventsExcludeHeartbeats(t *testing.T) {
	srv, board := newBoardServeTest(t)
	seedMixed(t, board, 300)

	got := getEvents(t, srv.URL, "?exclude=task_lease_renewed&limit=50")
	if got.Count == 0 {
		t.Fatal("exclude 之后返回 0 条")
	}
	for _, e := range got.Events {
		if e.Type == ledger.EvTaskLeaseRenewed {
			t.Fatalf("exclude 未生效，仍返回了 seq=%d 的 task_lease_renewed", e.Seq)
		}
	}
	// 应该能同时看到 flow_created 和 task_completed
	seen := map[string]bool{}
	for _, e := range got.Events {
		seen[e.Type] = true
	}
	if !seen[ledger.EvTaskCompleted] {
		t.Fatalf("exclude 后没取到 task_completed（seen=%v）", seen)
	}
}

// TestBoardEventsNoFilterUnchanged 保证不带过滤时仍是原来的窗口语义，
// 且不触发额外扫描（scanned 保持 0）。
func TestBoardEventsNoFilterUnchanged(t *testing.T) {
	srv, board := newBoardServeTest(t)
	seedMixed(t, board, 10)

	got := getEvents(t, srv.URL, "?limit=5")
	if got.Count != 5 {
		t.Fatalf("无过滤 limit=5 返回 %d 条", got.Count)
	}
	if got.Scanned != 0 {
		t.Fatalf("无过滤时不该有扫描计数，scanned=%d", got.Scanned)
	}
	for i, e := range got.Events {
		want := int64(i + 1)
		if e.Seq != want {
			t.Fatalf("第 %d 条 seq=%d, want %d（窗口语义被破坏）", i, e.Seq, want)
		}
	}
}

// TestBoardEventsMultiType 支持逗号分隔多类型。
func TestBoardEventsMultiType(t *testing.T) {
	srv, board := newBoardServeTest(t)
	seedMixed(t, board, 100)

	got := getEvents(t, srv.URL, "?type=flow_created,task_completed&limit=10")
	if got.Count != 2 {
		t.Fatalf("多类型查询返回 %d 条, want 2（seen types: %v）", got.Count, func() []string {
			out := make([]string, 0, len(got.Events))
			for _, e := range got.Events {
				out = append(out, e.Type)
			}
			return out
		}())
	}
}
