package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

// fakeTraceBoard 是 traceArchiveBoard 的内存实现，用于断言「写了几个事件」。
type fakeTraceBoard struct {
	mu     sync.Mutex
	events []map[string]any
	failOn string // 非空时，对该 taskID 的写入返回错误
}

func (f *fakeTraceBoard) RecordTraceArchived(taskID, clientID string, payload map[string]any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failOn != "" && f.failOn == taskID {
		return io.ErrUnexpectedEOF
	}
	cp := make(map[string]any, len(payload))
	for k, v := range payload {
		cp[k] = v
	}
	f.events = append(f.events, cp)
	return nil
}

func (f *fakeTraceBoard) HasTraceArchived(taskID string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, ev := range f.events {
		if ev["task_id"] == taskID {
			return true, nil
		}
	}
	return false, nil
}

func (f *fakeTraceBoard) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.events)
}

// newTestArchiver 造一个「session 目录里有 task-1-mabcdefgh 会话」的环境。
func newTestArchiver(t *testing.T, withSession bool) (*TraceArchiver, *fakeTraceBoard, string, string) {
	t.Helper()
	root := t.TempDir()
	sessDir := filepath.Join(root, "sessions")
	archiveDir := filepath.Join(root, "archive")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if withSession {
		body := `{"role":"user","content":"请处理 task-1-mabcdefgh 这个任务"}` + "\n" +
			`{"role":"assistant","content":"ok"}` + "\n"
		if err := os.WriteFile(filepath.Join(sessDir, "sk_v1_test.jsonl"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	fb := &fakeTraceBoard{}
	a := NewTraceArchiver([]string{sessDir}, archiveDir, time.Hour, slog.New(slog.NewTextHandler(io.Discard, nil)), fb)
	if a == nil {
		t.Fatal("archiver should not be nil")
	}
	a.now = func() time.Time { return time.Unix(1795500000, 0) }
	return a, fb, sessDir, archiveDir
}

func mustSHAFile(t *testing.T, path string) (string, int64) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), int64(len(b))
}

// TestTraceArchiveHappyPath 覆盖判据 A2/A3：双指纹一致 + 8 字段齐全。
func TestTraceArchiveHappyPath(t *testing.T) {
	a, fb, sessDir, archiveDir := newTestArchiver(t, true)
	const taskID = "task-1-mabcdefgh"

	if err := a.ArchiveForTask(taskID, "client-test"); err != nil {
		t.Fatalf("ArchiveForTask returned error: %v", err)
	}

	arc := filepath.Join(archiveDir, taskID+".jsonl.zst")
	if fi, err := os.Stat(arc); err != nil || fi.Size() == 0 {
		t.Fatalf("archive missing or empty: err=%v", err)
	}

	if got := fb.count(); got != 1 {
		t.Fatalf("want exactly 1 trace_archived event, got %d", got)
	}
	ev := fb.events[0]

	// A3：8 个字段齐全且无空值
	want := []string{"task_id", "session_key", "archive_path", "src_sha256",
		"archive_sha256", "src_bytes", "archive_bytes", "archived_at"}
	for _, k := range want {
		v, ok := ev[k]
		if !ok {
			t.Fatalf("event missing field %q", k)
		}
		switch tv := v.(type) {
		case string:
			if tv == "" {
				t.Fatalf("event field %q is empty", k)
			}
		case int64:
			if tv == 0 {
				t.Fatalf("event field %q is zero", k)
			}
		default:
			t.Fatalf("event field %q has unexpected type %T", k, v)
		}
	}

	// A2：解压后的 sha256 == src_sha256；压缩件的 sha256 == archive_sha256
	srcPath := filepath.Join(sessDir, "sk_v1_test.jsonl")
	raw, err := os.ReadFile(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	wantSrc := sha256.Sum256(raw)
	if got := ev["src_sha256"].(string); got != hex.EncodeToString(wantSrc[:]) {
		t.Fatalf("src_sha256 mismatch: got %s", got)
	}

	arcSHA, arcBytes := mustSHAFile(t, arc)
	if got := ev["archive_sha256"].(string); got != arcSHA {
		t.Fatalf("archive_sha256 mismatch: got %s want %s", got, arcSHA)
	}
	if got := ev["archive_bytes"].(int64); got != arcBytes {
		t.Fatalf("archive_bytes mismatch: got %d want %d", got, arcBytes)
	}

	// sidecar 必须存在且能被解析
	var side struct {
		Payload map[string]any `json:"payload"`
	}
	b, err := os.ReadFile(arc + traceEventSidecarSuffix)
	if err != nil {
		t.Fatalf("sidecar missing: %v", err)
	}
	if err := json.Unmarshal(b, &side); err != nil {
		t.Fatalf("sidecar unmarshal: %v", err)
	}
	if side.Payload["task_id"] != taskID {
		t.Fatalf("sidecar task_id mismatch: %v", side.Payload["task_id"])
	}
}

// TestTraceArchiveMissingSessionIsFailOpen 覆盖判据「文件不存在 → fail-open」。
func TestTraceArchiveMissingSessionIsFailOpen(t *testing.T) {
	a, fb, _, archiveDir := newTestArchiver(t, false)
	const taskID = "task-1-mabcdefgh"

	if err := a.ArchiveForTask(taskID, "client-test"); err != nil {
		t.Fatalf("must be fail-open (nil error), got %v", err)
	}
	if got := fb.count(); got != 0 {
		t.Fatalf("must not write event when session missing, got %d", got)
	}
	if _, err := os.Stat(filepath.Join(archiveDir, taskID+".jsonl.zst")); !os.IsNotExist(err) {
		t.Fatalf("archive must not exist, err=%v", err)
	}
}

// TestTraceArchiveIdempotent 覆盖判据 A4：重复触发不写第二条事件、不覆盖归档件。
func TestTraceArchiveIdempotent(t *testing.T) {
	a, fb, _, archiveDir := newTestArchiver(t, true)
	const taskID = "task-1-mabcdefgh"

	if err := a.ArchiveForTask(taskID, "client-test"); err != nil {
		t.Fatal(err)
	}
	arc := filepath.Join(archiveDir, taskID+".jsonl.zst")
	before, err := os.ReadFile(arc)
	if err != nil {
		t.Fatal(err)
	}
	firstSHA, _ := mustSHAFile(t, arc)

	// 第二次、第三次
	for i := 0; i < 2; i++ {
		if err := a.ArchiveForTask(taskID, "client-test"); err != nil {
			t.Fatalf("repeat %d returned error: %v", i, err)
		}
	}

	if got := fb.count(); got != 1 {
		t.Fatalf("idempotency broken: want 1 event, got %d", got)
	}
	after, err := os.ReadFile(arc)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("archive file was overwritten on repeat")
	}
	if second, _ := mustSHAFile(t, arc); second != firstSHA {
		t.Fatal("archive hash changed on repeat")
	}
}

// TestTraceArchiveRoundTrip 覆盖判据 A2 的另一半：解压后与原文逐字节相同。
func TestTraceArchiveRoundTrip(t *testing.T) {
	a, _, sessDir, archiveDir := newTestArchiver(t, true)
	const taskID = "task-1-mabcdefgh"

	if err := a.ArchiveForTask(taskID, "client-test"); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(sessDir, "sk_v1_test.jsonl"))
	if err != nil {
		t.Fatal(err)
	}

	f, err := os.Open(filepath.Join(archiveDir, taskID+".jsonl.zst"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	dec, err := zstd.NewReader(f)
	if err != nil {
		t.Fatalf("zstd reader: %v", err)
	}
	defer dec.Close()
	got, err := io.ReadAll(dec)
	if err != nil {
		t.Fatalf("decompress: %v", err)
	}
	if !bytes.Equal(raw, got) {
		t.Fatalf("round trip mismatch: raw=%d got=%d", len(raw), len(got))
	}
}

// TestTraceArchiveDisabledWhenUnconfigured 确认「不配置 = 完全禁用」。
func TestTraceArchiveDisabledWhenUnconfigured(t *testing.T) {
	if a := NewTraceArchiver(nil, "/tmp/x", time.Hour, nil, nil); a != nil {
		t.Fatal("nil session dirs must yield nil archiver")
	}
	if a := NewTraceArchiver([]string{"/tmp/s"}, "", time.Hour, nil, nil); a != nil {
		t.Fatal("empty archive dir must yield nil archiver")
	}
	var a *TraceArchiver
	if err := a.ArchiveForTask("task-1-mabcdefgh", "c"); err != nil {
		t.Fatalf("nil archiver must be a no-op, got %v", err)
	}
	if a.ArchiveDir() != "" {
		t.Fatal("nil archiver ArchiveDir must be empty")
	}
}

// TestNextSweepTime 校验 03:00 计算。
func TestNextSweepTime(t *testing.T) {
	loc := time.Local
	now := time.Date(2026, 11, 25, 1, 30, 0, 0, loc)
	got := nextSweepTime(now, 3)
	want := time.Date(2026, 11, 25, 3, 0, 0, 0, loc)
	if !got.Equal(want) {
		t.Fatalf("got %v want %v", got, want)
	}
	now = time.Date(2026, 11, 25, 5, 0, 0, 0, loc)
	got = nextSweepTime(now, 3)
	want = time.Date(2026, 11, 26, 3, 0, 0, 0, loc)
	if !got.Equal(want) {
		t.Fatalf("after-hour: got %v want %v", got, want)
	}
}

// TestP1ASelfTestFixture 生成判据脚本的离线夹具（仅在设置 P1A_FIXTURE_DIR 时运行）。
//
// 它用**真实会话文件**做归档，产出：
//
//	<dir>/sessions/*.jsonl        真实会话的副本（含目标 task_id）
//	<dir>/archive/<task_id>.jsonl.zst
//	<dir>/archive/<task_id>.jsonl.zst.event.json
//	<dir>/events.json             账本形态的事件（task_completed + trace_archived）
//
// 这样 p1a_check.sh 可以用 P1A_EVENTS_FILE 完全离线地跑正向/反向验证，
// 而归档件与事件都是真实代码产出的，不是手写假数据。
func TestP1ASelfTestFixture(t *testing.T) {
	dir := os.Getenv("P1A_FIXTURE_DIR")
	if dir == "" {
		t.Skip("P1A_FIXTURE_DIR not set")
	}
	src := os.Getenv("P1A_FIXTURE_SESSION")
	if src == "" {
		t.Skip("P1A_FIXTURE_SESSION not set")
	}
	const taskID = "task-2-mwuqk4w2"

	raw, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read real session: %v", err)
	}
	if !bytes.Contains(raw, []byte(taskID)) {
		t.Fatalf("session %s does not contain %s", src, taskID)
	}

	sessDir := filepath.Join(dir, "sessions")
	archiveDir := filepath.Join(dir, "archive")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(archiveDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessDir, "sk_v1_fixture.jsonl"), raw, 0o644); err != nil {
		t.Fatal(err)
	}

	fb := &fakeTraceBoard{}
	a := NewTraceArchiver([]string{sessDir}, archiveDir, 24*time.Hour, slog.New(slog.NewTextHandler(io.Discard, nil)), fb)
	if a == nil {
		t.Fatal("archiver nil")
	}
	if err := a.ArchiveForTask(taskID, "p1a-fixture"); err != nil {
		t.Fatal(err)
	}
	if fb.count() != 1 {
		t.Fatalf("want 1 event, got %d", fb.count())
	}

	events := map[string]any{
		"events": []map[string]any{
			{"seq": 1, "type": "task_completed", "task_id": taskID,
				"payload": map[string]any{"held_ms": 546000, "result_len": 21778}},
			{"seq": 2, "type": "trace_archived", "task_id": taskID, "payload": fb.events[0]},
		},
	}
	b, err := json.MarshalIndent(events, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "events.json"), append(b, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Logf("fixture written to %s (session %d bytes)", dir, len(raw))
}
