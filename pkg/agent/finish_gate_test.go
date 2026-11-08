package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestFinishGateDisabled 验证未配置时完全放行（行为与改动前一致）。
func TestFinishGateDisabled(t *testing.T) {
	t.Setenv("REEF_FINISH_GATE", "")
	g := NewFinishGateFromEnv("/tmp")
	if g != nil {
		t.Fatalf("未配置时应返回 nil，得到 %+v", g)
	}
	// nil gate 的 Run 必须安全
	res := g.Run(context.Background(), "/tmp")
	if res == nil || !res.OK {
		t.Fatalf("nil gate 应返回 OK，得到 %+v", res)
	}
}

// TestFinishGateMissingScript 验证脚本不存在时放行并报错（不卡死 turn）。
func TestFinishGateMissingScript(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("REEF_FINISH_GATE", "no_such_check.sh")
	g := NewFinishGateFromEnv(dir)
	if g == nil {
		t.Fatal("应构造出 gate")
	}
	res := g.Run(context.Background(), dir)
	if !res.OK {
		t.Fatalf("脚本缺失应放行，得到 %+v", res)
	}
	if res.Err == nil {
		t.Fatal("应记录 Err")
	}
}

// TestFinishGatePass 验证脚本 exit 0 时 OK=true。
func TestFinishGatePass(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "check.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho 'OK G1 fine'\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REEF_FINISH_GATE", script)
	g := NewFinishGateFromEnv(dir)
	res := g.Run(context.Background(), dir)
	if !res.OK {
		t.Fatalf("应 PASS，得到 %+v (out=%q)", res, res.Output)
	}
	if len(res.FailedIDs) != 0 {
		t.Fatalf("不应有 failed_ids，得到 %v", res.FailedIDs)
	}
}

// TestFinishGateFailWithJSON 验证脚本写 SUMMARY_JSON 时能解析出 failed_ids。
func TestFinishGateFailWithJSON(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "check.sh")
	body := `#!/bin/sh
echo 'FAIL J1 落差仅 0.01'
printf '{"ok":false,"failed_ids":"J1,J5","items":[{"id":"J1","reason":"落差 0.01"},{"id":"J5","reason":"枪口过低"}]}\n' > "$SUMMARY_JSON"
exit 1
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REEF_FINISH_GATE", script)
	g := NewFinishGateFromEnv(dir)
	res := g.Run(context.Background(), dir)

	if res.OK {
		t.Fatal("应 FAIL")
	}
	if len(res.FailedIDs) != 2 || res.FailedIDs[0] != "J1" || res.FailedIDs[1] != "J5" {
		t.Fatalf("failed_ids 解析错误：%v", res.FailedIDs)
	}
	if len(res.Items) != 2 || res.Items[0].ID != "J1" {
		t.Fatalf("items 解析错误：%+v", res.Items)
	}
}

// TestFinishGateFailExitOnly 验证没有 SUMMARY_JSON 时回退到解析 stdout 的 FAIL 行。
func TestFinishGateFailExitOnly(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "check.sh")
	body := "#!/bin/sh\necho 'OK   G1 fine'\necho 'FAIL J3 stock 未压到下方'\nexit 1\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REEF_FINISH_GATE", script)
	g := NewFinishGateFromEnv(dir)
	res := g.Run(context.Background(), dir)

	if res.OK {
		t.Fatal("应 FAIL")
	}
	if len(res.FailedIDs) != 1 || res.FailedIDs[0] != "J3" {
		t.Fatalf("回退解析错误：%v", res.FailedIDs)
	}
}

// TestFinishGateTimeout 验证超时被正确处理（不无限挂起）。
func TestFinishGateTimeout(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "check.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nsleep 10\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REEF_FINISH_GATE", script)
	t.Setenv("REEF_FINISH_GATE_TIMEOUT", "1")
	g := NewFinishGateFromEnv(dir)
	if g.Timeout != time.Second {
		t.Fatalf("超时解析错误：%v", g.Timeout)
	}

	start := time.Now()
	res := g.Run(context.Background(), dir)
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("超时未生效，耗时 %v", elapsed)
	}
	if res.OK {
		t.Fatal("超时应视为 FAIL")
	}
}

// TestFeedbackMessage 验证回灌消息含必要的修复指引。
func TestFeedbackMessage(t *testing.T) {
	res := &FinishGateResult{
		OK:        false,
		FailedIDs: []string{"J1", "J5"},
		Items: []FinishGateItem{
			{ID: "J1", Reason: "muzzle-grip=0.010 (<0.45)"},
			{ID: "J5", Reason: "muzzle.y=-0.31 (<-0.05)"},
		},
	}
	msg := res.FeedbackMessage()

	for _, want := range []string{"[FINISH_GATE]", "J1", "J5", "muzzle-grip=0.010", "不要重新解释"} {
		if !containsStr(msg, want) {
			t.Fatalf("回灌消息缺少 %q：\n%s", want, msg)
		}
	}
}

func containsStr(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && (s == sub || indexStr(s, sub) >= 0))
}

func indexStr(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
