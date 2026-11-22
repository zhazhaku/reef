package lht

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhazhaku/reef/pkg/reef/role"
)

// tempRolesDir creates a temporary roles directory with the three LHT YAMLs.
func tempRolesDir(t *testing.T) string {
	t.Helper()

	dir, err := os.MkdirTemp("", "lht-roles-test-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })

	roles := map[string]string{
		"lht-gen.yaml": `name: lht-gen
skills:
  - go
  - github
system_prompt: |
  Generator role for testing.
`,
		"lht-eval.yaml": `name: lht-eval
skills:
  - go
system_prompt: |
  Evaluator role for testing.
`,
		"lht-rev.yaml": `name: lht-rev
skills:
  - go
  - summarize
system_prompt: |
  Reviewer role for testing.
`,
	}

	for name, content := range roles {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0644); err != nil {
			t.Fatalf("WriteFile %s: %v", name, err)
		}
	}

	return dir
}

// ────────────────────────────────────────────────────────────
// mockCommandRunner — captures command executions for testing.
// ────────────────────────────────────────────────────────────

type mockCommandRunner struct {
	calls    []commandCall
	outputs  map[string]string // key: "name arg1 arg2" → output
	failOn   map[string]error
}

type commandCall struct {
	Name string
	Args []string
}

func (m *mockCommandRunner) Run(name string, args ...string) ([]byte, error) {
	key := name
	for _, a := range args {
		key += " " + a
	}
	m.calls = append(m.calls, commandCall{Name: name, Args: append([]string{}, args...)})

	if err, ok := m.failOn[key]; ok {
		return nil, err
	}
	if out, ok := m.outputs[key]; ok {
		return []byte(out), nil
	}
	return []byte("OK"), nil
}

func newMockRunner() *mockCommandRunner {
	return &mockCommandRunner{
		outputs: make(map[string]string),
		failOn:  make(map[string]error),
	}
}

// ────────────────────────────────────────────────────────────
// T4A.1.1 — YAML 角色定义加载
// ────────────────────────────────────────────────────────────

func TestRoleYAMLLoading(t *testing.T) {
	dir := tempRolesDir(t)

	for _, name := range []string{"lht-gen", "lht-eval", "lht-rev"} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(dir, name+".yaml")
			cfg, err := role.Load(path)
			if err != nil {
				t.Fatalf("role.Load(%s): %v", path, err)
			}
			if cfg.Name != name {
				t.Errorf("config.Name = %q, want %q", cfg.Name, name)
			}
			if len(cfg.Skills) == 0 {
				t.Errorf("%s: expected at least 1 skill, got 0", name)
			}
			if cfg.SystemPrompt == "" {
				t.Errorf("%s: system_prompt is empty", name)
			}
		})
	}
}

// T4A.1.2 — RoleManager.EnsureRole 创建 roleClients 映射项
func TestRoleManagerEnsureRole(t *testing.T) {
	dir := tempRolesDir(t)
	rm := NewRoleManager(dir)

	rc, err := rm.EnsureRole("lht-gen")
	if err != nil {
		t.Fatalf("EnsureRole(lht-gen): %v", err)
	}
	if rc == nil {
		t.Fatal("EnsureRole returned nil")
	}
	if rc.Name != "lht-gen" {
		t.Errorf("rc.Name = %q, want lht-gen", rc.Name)
	}
	if rc.Config == nil {
		t.Fatal("RoleClient.Config is nil")
	}
	if rc.Config.Name != "lht-gen" {
		t.Errorf("Config.Name = %q", rc.Config.Name)
	}

	// Second call should return the same instance (no re-load).
	rc2, err := rm.EnsureRole("lht-gen")
	if err != nil {
		t.Fatalf("second EnsureRole(lht-gen): %v", err)
	}
	if rc2 != rc {
		t.Error("second EnsureRole should return the same instance")
	}
}

// T4A.1.3 — RoleManager 隔离性：不同 role 映射独立
func TestRoleManagerIsolation(t *testing.T) {
	dir := tempRolesDir(t)
	rm := NewRoleManager(dir)

	gen, err := rm.EnsureRole("lht-gen")
	if err != nil {
		t.Fatalf("EnsureRole(lht-gen): %v", err)
	}
	eval, err := rm.EnsureRole("lht-eval")
	if err != nil {
		t.Fatalf("EnsureRole(lht-eval): %v", err)
	}
	rev, err := rm.EnsureRole("lht-rev")
	if err != nil {
		t.Fatalf("EnsureRole(lht-rev): %v", err)
	}

	if gen == eval || eval == rev || gen == rev {
		t.Error("three roles must be independent instances")
	}
	if gen.Config.Name != "lht-gen" {
		t.Errorf("gen name = %q", gen.Config.Name)
	}
	if eval.Config.Name != "lht-eval" {
		t.Errorf("eval name = %q", eval.Config.Name)
	}
	if rev.Config.Name != "lht-rev" {
		t.Errorf("rev name = %q", rev.Config.Name)
	}
}

// T4A.1.4 — RoleManager.Release 释放
func TestRoleManagerRelease(t *testing.T) {
	dir := tempRolesDir(t)
	rm := NewRoleManager(dir)

	_, err := rm.EnsureRole("lht-gen")
	if err != nil {
		t.Fatalf("EnsureRole: %v", err)
	}

	// Verify it exists.
	if !rm.HasRole("lht-gen") {
		t.Fatal("HasRole should be true after EnsureRole")
	}

	err = rm.Release("lht-gen")
	if err != nil {
		t.Fatalf("Release: %v", err)
	}

	if rm.HasRole("lht-gen") {
		t.Error("HasRole should be false after Release")
	}
}

// T4A.1.5 — Release 后 EnsureRole 可重建
func TestRoleManagerReleaseThenReEnsure(t *testing.T) {
	dir := tempRolesDir(t)
	rm := NewRoleManager(dir)

	rc1, err := rm.EnsureRole("lht-gen")
	if err != nil {
		t.Fatalf("first EnsureRole: %v", err)
	}

	if err := rm.Release("lht-gen"); err != nil {
		t.Fatalf("Release: %v", err)
	}

	rc2, err := rm.EnsureRole("lht-gen")
	if err != nil {
		t.Fatalf("second EnsureRole: %v", err)
	}

	if rc2 == nil {
		t.Fatal("re-EnsureRole returned nil")
	}
	// After release and re-create, they should be different instances.
	if rc1 == rc2 {
		t.Error("re-EnsureRole should create a new instance after release")
	}
}

// T4A.1.6 — Release 不存在的 role 报错
func TestRoleManagerReleaseNonexistent(t *testing.T) {
	dir := tempRolesDir(t)
	rm := NewRoleManager(dir)

	err := rm.Release("nonexistent")
	if err == nil {
		t.Error("expected error when releasing nonexistent role")
	}
}

// T4A.1.7 — EnsureRole 不存在的 YAML 文件
func TestRoleManagerEnsureRoleMissingFile(t *testing.T) {
	dir := tempRolesDir(t)
	rm := NewRoleManager(dir)

	_, err := rm.EnsureRole("nonexistent")
	if err == nil {
		t.Error("expected error for missing YAML file")
	}
}

// T4A.1.8 — BuildCommandArgs 构造命令行参数
func TestRoleManagerBuildCommandArgs(t *testing.T) {
	dir := tempRolesDir(t)
	rm := NewRoleManager(dir)

	cfg, err := role.Load(filepath.Join(dir, "lht-gen.yaml"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	args := rm.BuildCommandArgs(cfg, "test-token", "http://localhost:8080", "/tmp/reef-home")

	// Verify required flags.
	hasRole := false
	hasSkills := false
	hasServer := false
	hasToken := false
	hasReefHome := false

	for i, a := range args {
		switch a {
		case "--role":
			if i+1 < len(args) && args[i+1] == "lht-gen" {
				hasRole = true
			}
		case "--skills":
			if i+1 < len(args) && args[i+1] == "go,github" {
				hasSkills = true
			}
		case "--server":
			if i+1 < len(args) && args[i+1] == "http://localhost:8080" {
				hasServer = true
			}
		case "--token":
			if i+1 < len(args) && args[i+1] == "test-token" {
				hasToken = true
			}
		}
		if a == "REEF_HOME=/tmp/reef-home" {
			hasReefHome = true
		}
	}

	if !hasRole {
		t.Error("missing --role flag")
	}
	if !hasSkills {
		t.Error("missing --skills flag")
	}
	if !hasServer {
		t.Error("missing --server flag")
	}
	if !hasToken {
		t.Error("missing --token flag")
	}
	if !hasReefHome {
		t.Error("missing REEF_HOME env var")
	}
}

// T4A.1.9 — RoleManager 使用 mock CommandRunner
func TestRoleManagerWithMockRunner(t *testing.T) {
	dir := tempRolesDir(t)
	runner := newMockRunner()
	rm := NewRoleManagerWithRunner(dir, runner)

	rc, err := rm.EnsureRole("lht-gen")
	if err != nil {
		t.Fatalf("EnsureRole: %v", err)
	}

	if rc.Runner != runner {
		t.Error("RoleClient should hold reference to runner")
	}
}

// T4A.1.10 — 三个角色全部加载并验证技能
func TestAllThreeRolesSkills(t *testing.T) {
	dir := tempRolesDir(t)
	rm := NewRoleManager(dir)

	wantSkills := map[string][]string{
		"lht-gen":  {"go", "github"},
		"lht-eval": {"go"},
		"lht-rev":  {"go", "summarize"},
	}

	for name, want := range wantSkills {
		rc, err := rm.EnsureRole(name)
		if err != nil {
			t.Fatalf("EnsureRole(%s): %v", name, err)
		}
		if len(rc.Config.Skills) != len(want) {
			t.Errorf("%s: got %d skills, want %d: %v", name, len(rc.Config.Skills), len(want), rc.Config.Skills)
		}
		for _, w := range want {
			found := false
			for _, s := range rc.Config.Skills {
				if s == w {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("%s: missing skill %q in %v", name, w, rc.Config.Skills)
			}
		}
	}
}

// ────────────────────────────────────────────────────────────
// P0-03 — 三角色客户端真实拉起（TDD 新增）
// ────────────────────────────────────────────────────────────

// TestOSCommandRunner verifies the real os/exec runner executes a command
// and returns its merged output.
func TestOSCommandRunner(t *testing.T) {
	r := NewOSCommandRunner()
	out, err := r.Run("echo", "hello", "reef")
	if err != nil {
		t.Fatalf("Run(echo hello reef): %v", err)
	}
	if len(out) == 0 {
		t.Fatal("expected non-empty output from echo")
	}
	if !bytes.Contains(out, []byte("hello")) {
		t.Errorf("output = %q, want it to contain %q", out, "hello")
	}
}

// TestOSCommandRunnerCommandNotFound verifies a missing executable
// surfaces an error (and does not panic).
func TestOSCommandRunnerCommandNotFound(t *testing.T) {
	r := NewOSCommandRunner()
	_, err := r.Run("reef-no-such-command-xyz-42")
	if err == nil {
		t.Error("expected error for unknown executable")
	}
}

// TestRoleClientLaunchWithNilRunner verifies the P0-03 fix: Launch must NOT
// silently no-op when Runner is nil.  It must install the default
// OSCommandRunner and attempt execution (surfacing an error when the
// binary is unreachable), instead of returning nil early.
func TestRoleClientLaunchWithNilRunner(t *testing.T) {
	dir := tempRolesDir(t)
	cfg, err := role.Load(filepath.Join(dir, "lht-gen.yaml"))
	if err != nil {
		t.Fatalf("role.Load: %v", err)
	}

	// Empty PATH guarantees the `reef` binary is not resolvable, so any
	// returned error proves an execution attempt was made (no early return).
	t.Setenv("PATH", t.TempDir())

	rc := &RoleClient{Name: "lht-gen", Config: cfg, Runner: nil}
	err = rc.Launch("test-token", "ws://localhost:9999", "/tmp/reef-home")

	if err == nil {
		t.Error("Launch with nil runner must not silently succeed (no-op bug)")
	}
	if rc.Runner == nil {
		t.Fatal("Launch must install a default OSCommandRunner when Runner is nil")
	}
	if _, ok := rc.Runner.(*OSCommandRunner); !ok {
		t.Errorf("default runner type = %T, want *OSCommandRunner", rc.Runner)
	}
}

// TestRoleClientLaunchUsesRunner verifies Launch actually invokes the
// configured runner with the constructed `reef agent --role ...` command.
func TestRoleClientLaunchUsesRunner(t *testing.T) {
	dir := tempRolesDir(t)
	cfg, err := role.Load(filepath.Join(dir, "lht-gen.yaml"))
	if err != nil {
		t.Fatalf("role.Load: %v", err)
	}

	runner := newMockRunner()
	rc := &RoleClient{Name: "lht-gen", Config: cfg, Runner: runner}
	if err := rc.Launch("test-token", "ws://localhost:9999", "/tmp/reef-home"); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	if len(runner.calls) != 1 {
		t.Fatalf("expected 1 runner call, got %d", len(runner.calls))
	}
	call := runner.calls[0]
	if call.Name != "reef" {
		t.Errorf("runner called with name %q, want %q", call.Name, "reef")
	}

	joined := strings.Join(call.Args, " ")
	for _, want := range []string{
		"REEF_HOME=/tmp/reef-home",
		"agent",
		"--role", "lht-gen",
		"--skills", "go,github",
		"--server", "ws://localhost:9999",
		"--token", "test-token",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("launch args %q missing %q", joined, want)
		}
	}
}

// TestRoleManagerEnsureAndLaunchTripleRoles loads the three real LHT role
// YAMLs from skills/roles/, ensures all three RoleClients, builds correct
// command args, and launches each through the injected runner.
func TestRoleManagerEnsureAndLaunchTripleRoles(t *testing.T) {
	// go test runs with cwd = package source dir (pkg/reef/lht),
	// so the repo-root skills/roles dir is three levels up.
	rolesDir := filepath.Join("..", "..", "..", "skills", "roles")
	if _, statErr := os.Stat(filepath.Join(rolesDir, "lht-gen.yaml")); statErr != nil {
		t.Skipf("real roles dir not found at %s: %v", rolesDir, statErr)
	}

	runner := newMockRunner()
	rm := NewRoleManagerWithRunner(rolesDir, runner)

	names := []string{"lht-gen", "lht-eval", "lht-rev"}
	clients := make(map[string]*RoleClient, len(names))
	for _, name := range names {
		rc, err := rm.EnsureRole(name)
		if err != nil {
			t.Fatalf("EnsureRole(%s): %v", name, err)
		}
		if rc == nil || rc.Config == nil {
			t.Fatalf("EnsureRole(%s) returned nil client/config", name)
		}
		clients[name] = rc
	}

	// BuildCommandArgs must carry the real role name and skills from YAML.
	wantSkills := map[string]string{
		"lht-gen":  "go,github,tmux,openspec,gsd",
		"lht-eval": "go,tmux",
		"lht-rev":  "go,summarize,web_search",
	}
	for name, wantSkillList := range wantSkills {
		args := rm.BuildCommandArgs(clients[name].Config, "test-token", "ws://localhost:9999", "/tmp/reef-home")
		joined := strings.Join(args, " ")
		if !strings.Contains(joined, "--role "+name) {
			t.Errorf("%s: BuildCommandArgs missing --role %s (args: %v)", name, name, args)
		}
		if !strings.Contains(joined, "--skills "+wantSkillList) {
			t.Errorf("%s: BuildCommandArgs missing --skills %s (args: %v)", name, wantSkillList, args)
		}
	}

	// Launch each real role through the injected mock runner (no real process).
	for _, name := range names {
		if err := clients[name].Launch("test-token", "ws://localhost:9999", "/tmp/reef-home"); err != nil {
			t.Fatalf("Launch(%s): %v", name, err)
		}
	}
	if len(runner.calls) != len(names) {
		t.Errorf("expected %d runner calls, got %d", len(names), len(runner.calls))
	}
}
