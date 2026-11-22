package lht

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// CheckResult represents a single health check item.
type CheckResult struct {
	Name   string `json:"name"`
	Status string `json:"status"` // "ok" | "warn" | "fail" | "info"
	Detail string `json:"detail"`
}

// DoctorReport contains all health check results.
type DoctorReport struct {
	Timestamp time.Time     `json:"timestamp"`
	BasePath  string        `json:"base_path"`
	Checks    []CheckResult `json:"checks"`
}

// Healthy returns true if no check has status "fail".
func (r DoctorReport) Healthy() bool {
	for _, c := range r.Checks {
		if c.Status == "fail" {
			return false
		}
	}
	return true
}

// FailCount returns the number of checks with status "fail".
func (r DoctorReport) FailCount() int {
	n := 0
	for _, c := range r.Checks {
		if c.Status == "fail" {
			n++
		}
	}
	return n
}

// String returns a human-readable report with summary.
func (r DoctorReport) String() string {
	var b strings.Builder
	b.WriteString(fmt.Sprintf("LHT Doctor Report — %s\n", r.Timestamp.Format(time.RFC3339)))
	b.WriteString(fmt.Sprintf("Base: %s\n\n", r.BasePath))

	icon := map[string]string{
		"ok":   "✅",
		"warn": "⚠️",
		"fail": "❌",
		"info": "ℹ️",
	}

	for _, c := range r.Checks {
		ic := icon[c.Status]
		if ic == "" {
			ic = "•"
		}
		line := fmt.Sprintf("- [%s] %s: %s", c.Status, c.Name, c.Detail)
		b.WriteString(ic + " " + line + "\n")
	}

	// Summary
	failCount := r.FailCount()
	warnCount := 0
	for _, c := range r.Checks {
		if c.Status == "warn" {
			warnCount++
		}
	}
	b.WriteString("\n")
	if failCount == 0 && warnCount == 0 {
		b.WriteString("✅ All checks passed — system healthy.\n")
	} else if failCount == 0 {
		b.WriteString(fmt.Sprintf("⚠️ %d warning(s) — system degraded but operational.\n", warnCount))
	} else {
		b.WriteString(fmt.Sprintf("❌ %d failure(s), %d warning(s) — system unhealthy.\n", failCount, warnCount))
	}
	return b.String()
}

// Doctor runs read-only health checks against LHT storage and optionally live services.
// It never modifies files or state.
type Doctor struct {
	store   *Store
	engine  *Engine
	baseURL string
	client  *http.Client
	timeout time.Duration
}

// NewDoctor creates a Doctor with a mandatory Store.
func NewDoctor(store *Store) *Doctor {
	return &Doctor{
		store:   store,
		timeout: 5 * time.Second,
	}
}

// WithBaseURL sets the admin API base URL for HTTP smoke checks (e.g. "http://127.0.0.1:8081").
func (d *Doctor) WithBaseURL(url string) *Doctor {
	d.baseURL = url
	return d
}

// WithEngine sets the Engine reference for EventHook check.
func (d *Doctor) WithEngine(e *Engine) *Doctor {
	d.engine = e
	return d
}

// Run executes all health checks and returns a report.
func (d *Doctor) Run(ctx context.Context) DoctorReport {
	if d.client == nil {
		d.client = http.DefaultClient
	}

	report := DoctorReport{
		Timestamp: time.Now(),
		BasePath:  d.store.BasePath,
	}

	// 1. Storage root check.
	report.Checks = append(report.Checks, d.checkStorageRoot())

	// 2. Task scan.
	tasks := d.scanTasks()
	report.Checks = append(report.Checks, CheckResult{
		Name:   "task-scan",
		Status: "info",
		Detail: fmt.Sprintf("%d valid task directory(ies) found", len(tasks)),
	})

	// 3–5. Per-task checks: files, state, id.
	for _, tid := range tasks {
		d.checkTaskFiles(tid, &report)
		d.checkTaskState(tid, &report)
		d.checkTaskID(tid, &report)
	}

	// 6. API routes info.
	report.Checks = append(report.Checks, d.checkAPIRoutes())

	// 7. API smoke (HTTP).
	report.Checks = append(report.Checks, d.checkAPISmoke(ctx, tasks))

	// 8. SSE subscribe.
	report.Checks = append(report.Checks, d.checkSSE(ctx))

	// 9. EventHook.
	report.Checks = append(report.Checks, d.checkEventHook())

	return report
}

// ── Storage Root ──

func (d *Doctor) checkStorageRoot() CheckResult {
	info, err := os.Stat(d.store.BasePath)
	if err != nil {
		return CheckResult{Name: "storage-root", Status: "fail", Detail: fmt.Sprintf("cannot stat: %v", err)}
	}
	if !info.IsDir() {
		return CheckResult{Name: "storage-root", Status: "fail", Detail: fmt.Sprintf("not a directory: %s", d.store.BasePath)}
	}
	// Test readability
	if _, err := os.ReadDir(d.store.BasePath); err != nil {
		return CheckResult{Name: "storage-root", Status: "fail", Detail: fmt.Sprintf("cannot read dir: %v", err)}
	}
	return CheckResult{Name: "storage-root", Status: "ok", Detail: fmt.Sprintf("readable directory: %s", d.store.BasePath)}
}

// ── Task Scan ──

func (d *Doctor) scanTasks() []string {
	entries, err := os.ReadDir(d.store.BasePath)
	if err != nil {
		return nil
	}
	var ids []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		// Validate goal ID format.
		if err := validateGoalID(e.Name()); err != nil {
			continue
		}
		ids = append(ids, e.Name())
	}
	return ids
}

// ── Task Files ──

func (d *Doctor) checkTaskFiles(goalID string, report *DoctorReport) {
	files := []string{"goal.json", "plan.json", "state.json", "budget.json"}
	types := map[string]interface{}{
		"goal.json":   &Goal{},
		"plan.json":   &Plan{},
		"state.json":  &Goal{},
		"budget.json": &Budget{},
	}

	for _, fname := range files {
		fpath := filepath.Join(d.store.taskDir(goalID), fname)
		data, err := os.ReadFile(fpath)
		if err != nil {
			report.Checks = append(report.Checks, CheckResult{
				Name:   "files",
				Status: "fail",
				Detail: fmt.Sprintf("task %s: missing %s (%v)", goalID, fname, err),
			})
			continue
		}
		if !json.Valid(data) {
			report.Checks = append(report.Checks, CheckResult{
				Name:   "files",
				Status: "fail",
				Detail: fmt.Sprintf("task %s: %s is not valid JSON", goalID, fname),
			})
			continue
		}
		// Try to unmarshal.
		target := types[fname]
		if err := json.Unmarshal(data, target); err != nil {
			report.Checks = append(report.Checks, CheckResult{
				Name:   "files",
				Status: "fail",
				Detail: fmt.Sprintf("task %s: %s unmarshal failed: %v", goalID, fname, err),
			})
			continue
		}
	}

	// If no file-level failures were added for this task, report ok.
	// But we can't easily know that — instead, we emit one aggregate "ok" if NO fail checks
	// exist for this task. Since we don't want to add per-task ok for every file, we skip
	// adding an explicit "ok" here. The absence of fail entries is sufficient.
	// However, the test expects at least one "files" check in the report.
	// We add a single info-level entry per task if it passed.
	hadFail := false
	for _, c := range report.Checks {
		if c.Name == "files" && strings.Contains(c.Detail, goalID) && c.Status == "fail" {
			hadFail = true
			break
		}
	}
	if !hadFail {
		report.Checks = append(report.Checks, CheckResult{
			Name:   "files",
			Status: "ok",
			Detail: fmt.Sprintf("task %s: all 4 files present and valid", goalID),
		})
	}
}

// ── Task State ──

func (d *Doctor) checkTaskState(goalID string, report *DoctorReport) {
	fpath := filepath.Join(d.store.taskDir(goalID), "state.json")
	data, err := os.ReadFile(fpath)
	if err != nil {
		// Already covered by files check; skip.
		return
	}
	var goal Goal
	if err := json.Unmarshal(data, &goal); err != nil {
		return
	}

	validStates := AllStates()
	stateMap := make(map[State]bool)
	for _, s := range validStates {
		stateMap[s] = true
	}

	if _, ok := stateMap[goal.State]; !ok {
		report.Checks = append(report.Checks, CheckResult{
			Name:   "state",
			Status: "fail",
			Detail: fmt.Sprintf("task %s: state.json has invalid State=%q (not in AllStates)", goalID, goal.State),
		})
	} else {
		report.Checks = append(report.Checks, CheckResult{
			Name:   "state",
			Status: "ok",
			Detail: fmt.Sprintf("task %s: State=%s valid", goalID, goal.State),
		})
	}
}

// ── Task ID ──

func (d *Doctor) checkTaskID(goalID string, report *DoctorReport) {
	fpath := filepath.Join(d.store.taskDir(goalID), "goal.json")
	data, err := os.ReadFile(fpath)
	if err != nil {
		return
	}
	var goal Goal
	if err := json.Unmarshal(data, &goal); err != nil {
		return
	}
	if goal.GoalID != goalID {
		report.Checks = append(report.Checks, CheckResult{
			Name:   "id",
			Status: "fail",
			Detail: fmt.Sprintf("task dir %s: goal.json GoalID=%s (mismatch)", goalID, goal.GoalID),
		})
	} else {
		report.Checks = append(report.Checks, CheckResult{
			Name:   "id",
			Status: "ok",
			Detail: fmt.Sprintf("task %s: GoalID matches directory name", goalID),
		})
	}
}

// ── API Routes ──

func (d *Doctor) checkAPIRoutes() CheckResult {
	routes := []string{
		"GET  /api/v2/lht/list",
		"GET  /api/v2/lht/{id}",
		"GET  /api/v2/lht/{id}/logs",
		"POST /api/v2/lht/{id}/pause",
		"POST /api/v2/lht/{id}/resume",
		"POST /api/v2/lht/{id}/stop",
		"POST /api/v2/lht/{id}/insert",
		"POST /api/v2/lht/{id}/approve",
		"POST /api/v2/lht/{id}/reject",
		"POST /api/v2/lht/{id}/reply",
	}
	return CheckResult{
		Name:   "api-routes",
		Status: "info",
		Detail: fmt.Sprintf("%d expected endpoints (see api-smoke for liveness)", len(routes)),
	}
}

// ── API Smoke ──

func (d *Doctor) checkAPISmoke(ctx context.Context, taskIDs []string) CheckResult {
	if d.baseURL == "" {
		return CheckResult{Name: "api-smoke", Status: "info", Detail: "skipped (no base URL)"}
	}

	ctx, cancel := context.WithTimeout(ctx, d.timeout)
	defer cancel()

	// 1. GET /api/v2/lht/list
	listURL := d.baseURL + "/api/v2/lht/list"
	listResp, err := d.doGet(ctx, listURL)
	if err != nil {
		return CheckResult{Name: "api-smoke", Status: "fail", Detail: fmt.Sprintf("GET /list failed: %v", err)}
	}
	defer listResp.Body.Close()
	if listResp.StatusCode != 200 {
		return CheckResult{Name: "api-smoke", Status: "fail", Detail: fmt.Sprintf("GET /list returned %d", listResp.StatusCode)}
	}
	var listBody struct {
		Tasks []map[string]interface{} `json:"tasks"`
	}
	if err := json.NewDecoder(listResp.Body).Decode(&listBody); err != nil {
		return CheckResult{Name: "api-smoke", Status: "fail", Detail: fmt.Sprintf("GET /list JSON parse: %v", err)}
	}

	// 2–3. If there are live tasks, test detail and logs.
	hasDetail, hasLogs := false, false
	if len(listBody.Tasks) > 0 {
		if id, ok := listBody.Tasks[0]["goal_id"].(string); ok && id != "" {
			detailURL := d.baseURL + "/api/v2/lht/" + id
			dr, err := d.doGet(ctx, detailURL)
			if err != nil {
				return CheckResult{Name: "api-smoke", Status: "fail", Detail: fmt.Sprintf("GET /%s failed: %v", id, err)}
			}
			dr.Body.Close()
			if dr.StatusCode == 200 {
				hasDetail = true
			}

			logsURL := d.baseURL + "/api/v2/lht/" + id + "/logs"
			lr, err := d.doGet(ctx, logsURL)
			if err != nil {
				return CheckResult{Name: "api-smoke", Status: "fail", Detail: fmt.Sprintf("GET /%s/logs failed: %v", id, err)}
			}
			lr.Body.Close()
			if lr.StatusCode == 200 {
				hasLogs = true
			}
		}
	}

	// 4. POST smoke with non-existent goal ID.
	postActions := []string{"pause", "resume", "stop", "insert", "approve", "reject", "reply"}
	smokeID := fmt.Sprintf("doctor-smoke-%d", time.Now().UnixNano())

	for _, action := range postActions {
		postURL := d.baseURL + "/api/v2/lht/" + smokeID + "/" + action
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, postURL, strings.NewReader("{}"))
		if err != nil {
			return CheckResult{Name: "api-smoke", Status: "fail", Detail: fmt.Sprintf("POST /%s/%s request build: %v", smokeID, action, err)}
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := d.client.Do(req)
		if err != nil {
			return CheckResult{Name: "api-smoke", Status: "fail", Detail: fmt.Sprintf("POST /%s/%s: %v", smokeID, action, err)}
		}
		resp.Body.Close()
		if resp.StatusCode != 404 {
			return CheckResult{Name: "api-smoke", Status: "fail", Detail: fmt.Sprintf("POST /%s/%s returned %d (expected 404)", smokeID, action, resp.StatusCode)}
		}
	}

	// Build summary.
	parts := []string{"GET /list OK"}
	if hasDetail {
		parts = append(parts, "GET /{id} OK")
	} else {
		parts = append(parts, "GET /{id} skipped (no live tasks)")
	}
	if hasLogs {
		parts = append(parts, "GET /{id}/logs OK")
	} else {
		parts = append(parts, "GET /{id}/logs skipped (no live tasks)")
	}
	parts = append(parts, fmt.Sprintf("7 POST smoke (expect 404) OK"))
	return CheckResult{Name: "api-smoke", Status: "ok", Detail: strings.Join(parts, "; ")}
}

func (d *Doctor) doGet(ctx context.Context, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	return d.client.Do(req)
}

// ── SSE Subscribe ──

func (d *Doctor) checkSSE(ctx context.Context) CheckResult {
	if d.baseURL == "" {
		return CheckResult{Name: "sse-subscribe", Status: "info", Detail: "skipped (no base URL)"}
	}

	ctx, cancel := context.WithTimeout(ctx, d.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.baseURL+"/api/v2/events", nil)
	if err != nil {
		return CheckResult{Name: "sse-subscribe", Status: "fail", Detail: fmt.Sprintf("SSE request build: %v", err)}
	}
	req.Header.Set("Accept", "text/event-stream")

	resp, err := d.client.Do(req)
	if err != nil {
		return CheckResult{Name: "sse-subscribe", Status: "fail", Detail: fmt.Sprintf("SSE connect: %v", err)}
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return CheckResult{Name: "sse-subscribe", Status: "fail", Detail: fmt.Sprintf("SSE returned %d", resp.StatusCode)}
	}

	// Read first line looking for "event: stats_update".
	reader := bufio.NewReader(resp.Body)
	deadline := time.Now().Add(5 * time.Second)
	var found bool
	for time.Now().Before(deadline) {
		line, err := reader.ReadString('\n')
		if err != nil {
			break
		}
		if strings.HasPrefix(line, "event: stats_update") {
			found = true
			break
		}
	}

	if found {
		return CheckResult{Name: "sse-subscribe", Status: "ok", Detail: "SSE connected, stats_update event received"}
	}
	return CheckResult{Name: "sse-subscribe", Status: "fail", Detail: "SSE connected but no stats_update event in first 5s"}
}

// ── EventHook ──

func (d *Doctor) checkEventHook() CheckResult {
	if d.engine == nil {
		return CheckResult{Name: "event-hook", Status: "info", Detail: "skipped (no engine reference)"}
	}
	if d.engine.EventHook != nil {
		return CheckResult{Name: "event-hook", Status: "ok", Detail: "lht_state push pipeline wired (EventHook set)"}
	}
	return CheckResult{Name: "event-hook", Status: "warn", Detail: "lht_state push pipeline not wired (EventHook is nil)"}
}
