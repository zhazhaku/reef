package lht

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ===================== Storage Root Checks =====================

func TestDoctorStorageRootOK(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)
	d := NewDoctor(store)

	report := d.Run(context.Background())

	chk := findCheck(report, "storage-root")
	if chk == nil {
		t.Fatal("missing storage-root check")
	}
	if chk.Status != "ok" {
		t.Errorf("expected ok, got %s: %s", chk.Status, chk.Detail)
	}
}

func TestDoctorStorageRootMissing(t *testing.T) {
	store := NewStore("/nonexistent/path/doctor-test")
	d := NewDoctor(store)

	report := d.Run(context.Background())

	chk := findCheck(report, "storage-root")
	if chk == nil {
		t.Fatal("missing storage-root check")
	}
	if chk.Status != "fail" {
		t.Errorf("expected fail for missing dir, got %s", chk.Status)
	}
}

func TestDoctorStorageRootNotDir(t *testing.T) {
	dir := t.TempDir()
	fpath := filepath.Join(dir, "not-a-dir")
	if err := os.WriteFile(fpath, []byte("hello"), 0644); err != nil {
		t.Fatal(err)
	}
	store := NewStore(fpath)
	d := NewDoctor(store)

	report := d.Run(context.Background())

	chk := findCheck(report, "storage-root")
	if chk == nil {
		t.Fatal("missing storage-root check")
	}
	if chk.Status != "fail" {
		t.Errorf("expected fail for file-not-dir, got %s", chk.Status)
	}
}

// ===================== Task Files Checks =====================

func TestDoctorTaskFilesOK(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)

	// Create a valid task directory with all 4 files.
	taskDir := filepath.Join(dir, "g-valid")
	os.MkdirAll(taskDir, 0755)

	goal := Goal{
		GoalID:      "g-valid",
		Description: "test task",
		State:       StatePlanning,
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
	}
	writeFileJSON(t, filepath.Join(taskDir, "goal.json"), goal)

	plan := Plan{
		GoalID:      "g-valid",
		PlanVersion: "1",
		Tasks:       []TaskNode{{TaskID: "t1", Description: "do it", State: StatePlanning}},
	}
	writeFileJSON(t, filepath.Join(taskDir, "plan.json"), plan)

	state := Goal{
		GoalID: "g-valid",
		State:  StatePlanning,
	}
	writeFileJSON(t, filepath.Join(taskDir, "state.json"), state)

	budget := Budget{
		MaxTokens: 1000,
		UsedTokens:   100,
	}
	writeFileJSON(t, filepath.Join(taskDir, "budget.json"), budget)

	d := NewDoctor(store)
	report := d.Run(context.Background())

	// Check that 'files' check exists and is ok for this task.
	chk := findCheck(report, "files")
	if chk == nil {
		t.Fatal("missing files check")
	}
	if chk.Status == "fail" {
		t.Errorf("files check failed: %s", chk.Detail)
	}
}

func TestDoctorTaskFilesMissingFile(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)

	taskDir := filepath.Join(dir, "g-missing")
	os.MkdirAll(taskDir, 0755)

	// Only write goal.json — plan/state/budget missing.
	goal := Goal{GoalID: "g-missing", Description: "incomplete", State: StatePlanning}
	writeFileJSON(t, filepath.Join(taskDir, "goal.json"), goal)

	d := NewDoctor(store)
	report := d.Run(context.Background())

	chk := findCheck(report, "files")
	if chk == nil {
		t.Fatal("missing files check")
	}
	if chk.Status != "fail" {
		t.Errorf("expected fail for missing files, got %s", chk.Status)
	}
}

func TestDoctorTaskFilesBadJSON(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)

	taskDir := filepath.Join(dir, "g-badjson")
	os.MkdirAll(taskDir, 0755)

	// Write invalid JSON.
	os.WriteFile(filepath.Join(taskDir, "goal.json"), []byte("{not json}"), 0644)

	d := NewDoctor(store)
	report := d.Run(context.Background())

	chk := findCheck(report, "files")
	if chk == nil {
		t.Fatal("missing files check")
	}
	if chk.Status != "fail" {
		t.Errorf("expected fail for bad JSON, got %s", chk.Status)
	}
}

// ===================== Task State Validity =====================

func TestDoctorTaskStateInvalid(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)

	taskDir := filepath.Join(dir, "g-badstate")
	os.MkdirAll(taskDir, 0755)

	goal := Goal{GoalID: "g-badstate", Description: "bad", State: StatePlanning}
	writeFileJSON(t, filepath.Join(taskDir, "goal.json"), goal)

	state := Goal{GoalID: "g-badstate", State: "NONEXISTENT_STATE"}
	writeFileJSON(t, filepath.Join(taskDir, "state.json"), state)

	// Need plan/budget too to pass files check.
	writeFileJSON(t, filepath.Join(taskDir, "plan.json"), Plan{GoalID: "g-badstate", PlanVersion: "1"})
	writeFileJSON(t, filepath.Join(taskDir, "budget.json"), Budget{})

	d := NewDoctor(store)
	report := d.Run(context.Background())

	chk := findCheck(report, "state")
	if chk == nil {
		t.Fatal("missing state check")
	}
	if chk.Status != "fail" {
		t.Errorf("expected fail for invalid state, got %s", chk.Status)
	}
}

// ===================== Task ID Match =====================

func TestDoctorTaskIDMismatch(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)

	taskDir := filepath.Join(dir, "g-mismatch")
	os.MkdirAll(taskDir, 0755)

	// goal.json has a different GoalID than the directory name.
	goal := Goal{GoalID: "g-wrong", Description: "mismatch", State: StatePlanning}
	writeFileJSON(t, filepath.Join(taskDir, "goal.json"), goal)

	writeFileJSON(t, filepath.Join(taskDir, "plan.json"), Plan{GoalID: "g-wrong", PlanVersion: "1"})
	writeFileJSON(t, filepath.Join(taskDir, "state.json"), Goal{GoalID: "g-wrong", State: StatePlanning})
	writeFileJSON(t, filepath.Join(taskDir, "budget.json"), Budget{})

	d := NewDoctor(store)
	report := d.Run(context.Background())

	chk := findCheck(report, "id")
	if chk == nil {
		t.Fatal("missing id check")
	}
	if chk.Status != "fail" {
		t.Errorf("expected fail for ID mismatch, got %s", chk.Status)
	}
}

// ===================== Report Healthy / FailCount / String =====================

func TestDoctorReportHealthy(t *testing.T) {
	r := DoctorReport{
		Timestamp: time.Now(),
		BasePath:  "/tmp/test",
		Checks: []CheckResult{
			{Name: "a", Status: "ok", Detail: ""},
			{Name: "b", Status: "warn", Detail: "warning"},
			{Name: "c", Status: "info", Detail: ""},
		},
	}
	if !r.Healthy() {
		t.Error("report with no fails should be healthy")
	}
	if r.FailCount() != 0 {
		t.Errorf("FailCount = %d, want 0", r.FailCount())
	}
}

func TestDoctorReportFailCount(t *testing.T) {
	r := DoctorReport{
		Checks: []CheckResult{
			{Status: "fail"},
			{Status: "ok"},
			{Status: "fail"},
			{Status: "warn"},
			{Status: "fail"},
		},
	}
	if r.Healthy() {
		t.Error("report with fails should not be healthy")
	}
	if r.FailCount() != 3 {
		t.Errorf("FailCount = %d, want 3", r.FailCount())
	}
}

func TestDoctorReportString(t *testing.T) {
	r := DoctorReport{
		Timestamp: time.Now(),
		BasePath:  "/tmp/test",
		Checks: []CheckResult{
			{Name: "storage-root", Status: "ok", Detail: "OK"},
			{Name: "task-scan", Status: "info", Detail: "0 tasks found"},
			{Name: "files", Status: "fail", Detail: "missing plan.json"},
		},
	}
	s := r.String()
	if !strings.Contains(s, "storage-root") {
		t.Error("String() missing check name")
	}
	if !strings.Contains(s, "ok") {
		t.Error("String() missing status")
	}
	if !strings.Contains(s, "fail") {
		t.Error("String() missing fail status")
	}
	if !strings.Contains(s, "❌") || !strings.Contains(s, "fail") {
		t.Error("String() should indicate failure")
	}
}

// ===================== Event Hook =====================

func TestDoctorEventHookWired(t *testing.T) {
	store := NewStore(t.TempDir())
	engine := NewEngine(Config{}, store, nil)
	engine.EventHook = func(eventType, goalID string, data any) {}

	d := NewDoctor(store).WithEngine(engine)
	report := d.Run(context.Background())

	chk := findCheck(report, "event-hook")
	if chk == nil {
		t.Fatal("missing event-hook check")
	}
	if chk.Status != "ok" {
		t.Errorf("expected ok when EventHook set, got %s: %s", chk.Status, chk.Detail)
	}
}

func TestDoctorEventHookNotWired(t *testing.T) {
	store := NewStore(t.TempDir())
	engine := NewEngine(Config{}, store, nil)
	// Leaving EventHook nil.

	d := NewDoctor(store).WithEngine(engine)
	report := d.Run(context.Background())

	chk := findCheck(report, "event-hook")
	if chk == nil {
		t.Fatal("missing event-hook check")
	}
	if chk.Status != "warn" {
		t.Errorf("expected warn when EventHook nil, got %s: %s", chk.Status, chk.Detail)
	}
}

// ===================== API Smoke =====================

func TestDoctorAPISmoke(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case path == "/api/v2/lht/list":
			writeRespJSON(w, http.StatusOK, map[string]interface{}{
				"tasks": []map[string]interface{}{
					{"goal_id": "g-1", "state": "WAIT_APPROVAL"},
				},
				"total": 1,
			})
		case strings.HasPrefix(path, "/api/v2/lht/g-1/logs"):
			writeRespJSON(w, http.StatusOK, map[string]interface{}{"logs": []string{}})
		case path == "/api/v2/lht/g-1":
			writeRespJSON(w, http.StatusOK, map[string]interface{}{"goal_id": "g-1"})
		default:
			// POST smoke endpoints — expect 404 for non-existent IDs.
			writeRespJSON(w, http.StatusNotFound, map[string]interface{}{"error": "not found"})
		}
	}))
	defer srv.Close()

	store := NewStore(t.TempDir())
	d := NewDoctor(store).WithBaseURL(srv.URL)
	report := d.Run(context.Background())

	chk := findCheck(report, "api-smoke")
	if chk == nil {
		t.Fatal("missing api-smoke check")
	}
	if chk.Status == "fail" {
		t.Errorf("api-smoke failed: %s", chk.Detail)
	}
}

func TestDoctorAPISmokeNoTasks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case path == "/api/v2/lht/list":
			writeRespJSON(w, http.StatusOK, map[string]interface{}{
				"tasks": []map[string]interface{}{},
				"total": 0,
			})
		default:
			writeRespJSON(w, http.StatusNotFound, map[string]interface{}{"error": "not found"})
		}
	}))
	defer srv.Close()

	store := NewStore(t.TempDir())
	d := NewDoctor(store).WithBaseURL(srv.URL)
	report := d.Run(context.Background())

	chk := findCheck(report, "api-smoke")
	if chk == nil {
		t.Fatal("missing api-smoke check")
	}
	if chk.Status == "fail" {
		t.Errorf("api-smoke with no tasks should not fail: %s", chk.Detail)
	}
}

// ===================== SSE Subscribe =====================

func TestDoctorSSESubscribe(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")

		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Fatal("no flusher")
		}
		w.Write([]byte("event: stats_update\ndata: {}\n\n"))
		flusher.Flush()
	}))
	defer srv.Close()

	store := NewStore(t.TempDir())
	d := NewDoctor(store).WithBaseURL(srv.URL)
	report := d.Run(context.Background())

	chk := findCheck(report, "sse-subscribe")
	if chk == nil {
		t.Fatal("missing sse-subscribe check")
	}
	if chk.Status != "ok" {
		t.Errorf("expected ok for SSE, got %s: %s", chk.Status, chk.Detail)
	}
}

// ===================== No BaseURL Skips =====================

func TestDoctorNoBaseURLSkipsSmoke(t *testing.T) {
	store := NewStore(t.TempDir())
	d := NewDoctor(store)
	report := d.Run(context.Background())

	chk := findCheck(report, "api-smoke")
	if chk == nil {
		t.Fatal("missing api-smoke check")
	}
	if chk.Status != "info" {
		t.Errorf("expected info when no baseURL, got %s", chk.Status)
	}
	if !strings.Contains(chk.Detail, "skip") {
		t.Errorf("expected skip in detail, got: %s", chk.Detail)
	}

	chk2 := findCheck(report, "sse-subscribe")
	if chk2 == nil {
		t.Fatal("missing sse-subscribe check")
	}
	if chk2.Status != "info" {
		t.Errorf("expected info when no baseURL for SSE, got %s", chk2.Status)
	}
}

// ===================== Helpers =====================

func findCheck(r DoctorReport, name string) *CheckResult {
	for i := range r.Checks {
		if r.Checks[i].Name == name {
			return &r.Checks[i]
		}
	}
	return nil
}

func writeFileJSON(t testing.TB, path string, v interface{}) {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Fatalf("write: %v", err)
	}
}

func writeRespJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		// Log but don't fail — body already written.
	}
}
