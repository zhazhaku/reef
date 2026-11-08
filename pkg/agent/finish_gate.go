// Reef - Ultra-lightweight personal AI agent
//
// Finish Gate —— turn 结束前的确定性验收闸门
//
// 设计来源：Claude Code 的 Stop Hook（"Verifies the work before Claude marks done"）
//   Exit code 0  = 允许宣布完成
//   Exit code != 0 = 阻止完成，把失败项回灌给模型继续
//
// 关键约束（与 v2 设计一致）：
//   1. 判据逻辑不在 harness 里，在外部脚本里（harness 只管"何时检查"）
//   2. 全程 0 LLM token，纯进程执行
//   3. 脚本可独立运行（agent 挂了也能手动跑）
//
// 配置方式（零 config schema 改动）：
//   REEF_FINISH_GATE          = 脚本路径（相对 agent Workspace 或绝对路径）
//   REEF_FINISH_GATE_TIMEOUT  = 超时秒数（默认 120）
package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// defaultFinishGateTimeout 是 gate 脚本的默认超时。
// 200 行 shell 在 Termux 上通常 <2s，120s 足以覆盖含 python/图像分析的判据。
const defaultFinishGateTimeout = 120 * time.Second

// maxGateInjections 限制单个 turn 内最多回灌几次 gate feedback。
// 2 次足够让模型修复一次、再给一次补救机会；超过说明判据有误或任务本身做不了，
// 强制放行避免卡死（代价是交付可能不完整，但不会静默失败）。
const maxGateInjections = 2

// FinishGateResult 是一次 gate 执行的结论。
type FinishGateResult struct {
	OK        bool
	FailedIDs []string
	Items     []FinishGateItem
	Output    string // 脚本原始输出（截断后）
	Err       error  // 执行层面的错误（非判据失败）
}

// FinishGateItem 是单条判据的结论。
type FinishGateItem struct {
	ID     string `json:"id"`
	Reason string `json:"reason"`
}

// gateSummary 对应 check.sh 写到 SUMMARY_JSON 的结构。
type gateSummary struct {
	OK        bool             `json:"ok"`
	FailedIDs string           `json:"failed_ids"`
	Items     []FinishGateItem `json:"items"`
}

// FinishGate 封装"在 turn 收口前跑一个外部验收脚本"的能力。
type FinishGate struct {
	Script  string        // 已解析为绝对路径
	Timeout time.Duration
}

// NewFinishGateFromEnv 从环境变量构造。
// 未配置时返回 nil（调用方据此跳过检查，行为与改动前完全一致）。
func NewFinishGateFromEnv(workspace string) *FinishGate {
	raw := strings.TrimSpace(os.Getenv("REEF_FINISH_GATE"))
	if raw == "" {
		return nil
	}

	script := raw
	if !filepath.IsAbs(script) && workspace != "" {
		script = filepath.Join(workspace, script)
	}

	timeout := defaultFinishGateTimeout
	if v := strings.TrimSpace(os.Getenv("REEF_FINISH_GATE_TIMEOUT")); v != "" {
		if d, err := time.ParseDuration(v + "s"); err == nil && d > 0 {
			timeout = d
		}
	}

	return &FinishGate{Script: script, Timeout: timeout}
}

// Run 执行 gate 脚本。
// 返回的 FinishGateResult.Err 只表示"没能执行"（脚本缺失/超时），
// 判据不通过一律通过 OK=false + FailedIDs 表达。
func (g *FinishGate) Run(ctx context.Context, workdir string) *FinishGateResult {
	if g == nil || g.Script == "" {
		return &FinishGateResult{OK: true}
	}

	if _, err := os.Stat(g.Script); err != nil {
		// 脚本配了但不存在 —— 视为配置错误，放行并记录，避免卡死所有 turn
		return &FinishGateResult{
			OK:  true,
			Err: fmt.Errorf("finish gate 脚本不存在：%s", g.Script),
		}
	}

	if workdir == "" {
		workdir = filepath.Dir(g.Script)
	}
	// 关键：必须转成绝对路径。
	// agent workspace 在 config 里是相对路径（".reef/workspace"），
	// 而 gate 脚本会 `cd "$SCRIPT_DIR"` 到自己的目录再写 SUMMARY_JSON。
	// 若传相对路径，脚本端解析出的位置会整体错位一层，写盘静默失败，
	// 导致 Go 侧读不到 failed_ids、只能退化成"只看 exit code"。
	if abs, err := filepath.Abs(workdir); err == nil {
		workdir = abs
	}

	// SUMMARY_JSON 落在工作区（Termux 的 /tmp 不可写）
	summaryPath := filepath.Join(workdir, "tmp", "_finish_gate_out.json")
	if err := os.MkdirAll(filepath.Dir(summaryPath), 0o755); err != nil {
		summaryPath = ""
	}
	if summaryPath != "" {
		_ = os.Remove(summaryPath)
	}

	cctx, cancel := context.WithTimeout(ctx, g.Timeout)
	defer cancel()

	cmd := exec.CommandContext(cctx, "sh", g.Script)
	cmd.Dir = workdir
	// 关键：sh 会 fork 出子进程（python/stat/find 等）。CommandContext 默认只
	// kill 直接子进程，孙进程可能存活并占住输出管道，导致超时形同虚设。
	// WaitDelay 在 ctx 取消后强制断开 IO 并 kill，保证 gate 不会挂死 turn。
	cmd.WaitDelay = 3 * time.Second
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
	cmd.Env = append(os.Environ(),
		"SUMMARY_JSON="+summaryPath,
		"MISSION_START="+os.Getenv("MISSION_START"),
	)

	raw, runErr := cmd.CombinedOutput()
	out := string(raw)
	if len(out) > 8000 {
		out = out[:4000] + "\n...[truncated]...\n" + out[len(out)-4000:]
	}

	res := &FinishGateResult{Output: out}

	// 优先读脚本写的结构化摘要
	if summaryPath != "" {
		if data, err := os.ReadFile(summaryPath); err == nil {
			var s gateSummary
			if json.Unmarshal(data, &s) == nil {
				res.OK = s.OK
				res.Items = s.Items
				if s.FailedIDs != "" {
					for _, id := range strings.Split(s.FailedIDs, ",") {
						if id = strings.TrimSpace(id); id != "" {
							res.FailedIDs = append(res.FailedIDs, id)
						}
					}
				}
				return res
			}
		}
	}

	// 回退：只看 exit code
	res.OK = runErr == nil
	if !res.OK {
		res.FailedIDs = parseFailedIDsFromOutput(out)
	}
	return res
}

// parseFailedIDsFromOutput 从 "FAIL <id> <reason>" 行里抽 id（回退路径）。
func parseFailedIDsFromOutput(out string) []string {
	var ids []string
	seen := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 && f[0] == "FAIL" && !seen[f[1]] {
			seen[f[1]] = true
			ids = append(ids, f[1])
		}
	}
	return ids
}

// FeedbackMessage 构造回灌给模型的消息内容。
//
// 设计：以 user 角色注入，与 [MEMORY_CONTEXT] 同构（末尾追加，不污染 system 前缀，
// 因此不破坏 KV 缓存）。
func (r *FinishGateResult) FeedbackMessage() string {
	var b strings.Builder

	b.WriteString("[FINISH_GATE] 完成前的确定性验收未通过，任务尚未完成。\n\n")

	if len(r.FailedIDs) > 0 {
		b.WriteString("未通过的判据：")
		b.WriteString(strings.Join(r.FailedIDs, ", "))
		b.WriteString("\n\n")
	}

	if len(r.Items) > 0 {
		b.WriteString("失败原因：\n")
		for _, it := range r.Items {
			fmt.Fprintf(&b, "  - %s: %s\n", it.ID, it.Reason)
		}
		b.WriteString("\n")
	}

	if len(r.Items) == 0 && r.Output != "" {
		b.WriteString("脚本输出：\n")
		b.WriteString(r.Output)
		b.WriteString("\n")
	}

	b.WriteString("要求：\n")
	b.WriteString("1. 逐条修复上述问题，不要重新解释或声称已完成。\n")
	b.WriteString("2. 修复后再次执行产生产物的命令。\n")
	b.WriteString("3. 若认为某条判据本身有误，明确说明理由，但不要绕过检查。\n")

	return b.String()
}

// VerdictPrefix 是 gate 始终不过时，强制收口用的醒目前缀。
const VerdictPrefix = "⚠️ 验收未通过（已重试 %d 次，强制收口）\n\n未通过的判据：%s\n\n以下内容可能不完整：\n\n"
