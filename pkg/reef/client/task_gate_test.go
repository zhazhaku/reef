package client

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// runTaskGate 的验收（task_gate_result 账本落地的 client 侧一半）。
//
// 要证明的三件事：
//   G1 脚本 exit 0        → ok=true，failed 为空
//   G2 脚本 exit != 0     → ok=false，且从 `FAIL <id>` 行提取出 failed_ids
//   G3 脚本不存在          → ok=false（宁可卡住让人看，也不能静默放行）
//
// 反向验证：把 `if err == nil { return true... }` 改成永远返回 true → G2 必须 FAIL。

func writeScript(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "check.sh")
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
		t.Fatalf("write script: %v", err)
	}
	return p
}

// G1：通过
func TestRunTaskGate_Pass(t *testing.T) {
	script := writeScript(t, "#!/bin/sh\necho \"PASS (3/3)\"\nexit 0\n")
	ok, failed, tail := runTaskGate(script)
	if !ok {
		t.Errorf("G1: 应 PASS，实际 ok=false tail=%q", tail)
	}
	if failed != "" {
		t.Errorf("G1: PASS 时 failed 应为空，实际 %q", failed)
	}
	if !strings.Contains(tail, "PASS") {
		t.Errorf("G1: 输出没带上，tail=%q", tail)
	}
}

// G2：失败且能提取 failed_ids
func TestRunTaskGate_FailExtractsIDs(t *testing.T) {
	script := writeScript(t, "#!/bin/sh\necho \"FAIL J1\"\necho \"FAIL J5\"\necho \"GATE-R FAIL (2/6)\"\nexit 1\n")
	ok, failed, tail := runTaskGate(script)
	if ok {
		t.Errorf("G2: exit 1 却判 PASS")
	}
	if failed != "J1,J5" {
		t.Errorf("G2: failed_ids 应为 \"J1,J5\"，实际 %q (tail=%q)", failed, tail)
	}
}

// G3：脚本不存在 → 失败（不能静默放行）
func TestRunTaskGate_MissingScript(t *testing.T) {
	ok, _, tail := runTaskGate(filepath.Join(t.TempDir(), "no-such-check.sh"))
	if ok {
		t.Errorf("G3: 脚本不存在却判 PASS，这是最危险的失败模式")
	}
	if tail == "" {
		t.Logf("G3: 无输出（sh 会往 stderr 写 'No such file'，CombinedOutput 应抓到）")
	}
}

// 空脚本路径：调用方应自己短路，但函数本身也要能安全处理
func TestRunTaskGate_EmptyScriptPath(t *testing.T) {
	ok, _, _ := runTaskGate("")
	// sh "" 会失败；这里只断言不 panic
	_ = ok
}
