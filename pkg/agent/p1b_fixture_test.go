package agent

// p1b_fixture_test.go — 判据脚本 p1b_check.sh 的执行器。
//
// 为什么用 Go 测试当执行器：B1–B4 都需要「构造一份 MEMORY.md → 调 WriteLongTerm
// → 检查副作用」，而唯一能调它的入口就在本包里。用 shell 复刻这套逻辑意味着
// 判据和实现会各写一份，迟早漂移。
//
// 默认 skip（只在 P1B_FIXTURE=1 时跑），避免污染常规测试。
// 输出格式固定为 `OK   B<n> ...` / `FAIL B<n> ...`，供脚本 grep。

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestP1BGateFixture(t *testing.T) {
	if os.Getenv("P1B_FIXTURE") != "1" {
		t.Skip("P1B_FIXTURE not set")
	}
	failures := 0
	ok := func(id, format string, args ...any) {
		fmt.Printf("OK   %s %s\n", id, fmt.Sprintf(format, args...))
	}
	bad := func(id, format string, args ...any) {
		failures++
		fmt.Printf("FAIL %s %s\n", id, fmt.Sprintf(format, args...))
	}

	// ── B1 软阈生效：210 行 → ≤200 行，且 archive 里出现被剪的段 ─────────
	func() {
		ms := NewMemoryStore(t.TempDir())
		content := mkSection("最新段", 40) + mkSection("中段", 40) +
			mkSection("较旧段", 40) + mkSection("最旧段", 40) +
			mkSection("最最旧段", 40)
		before := memoryLines(content)
		if before < 201 {
			bad("B1", "夹具构造失败：%d 行，不足 201", before)
			return
		}
		if err := ms.WriteLongTerm(content); err != nil {
			bad("B1", "写入失败：%v", err)
			return
		}
		after := memoryLines(ms.ReadLongTerm())
		arch := filepath.Join(ms.ArchiveDir(), mustMonth(t)+".md")
		b, aerr := os.ReadFile(arch)
		if aerr != nil {
			bad("B1", "归档文件不存在：%v", aerr)
			return
		}
		if !strings.Contains(string(b), "### 最最旧段") {
			bad("B1", "归档文件里没有被剪的段")
			return
		}
		if after > memorySoftMaxLines {
			bad("B1", "写入后 %d 行，仍超软阈 %d", after, memorySoftMaxLines)
			return
		}
		ok("B1", "行数 %d → %d（软阈 %d），归档文件含被剪段", before, after, memorySoftMaxLines)
	}()

	// ── B2 指针完整：MEMORY.md 里的指针数 == archive 里的段数 ────────────
	func() {
		ms := NewMemoryStore(t.TempDir())
		content := mkSection("最新段", 40) + mkSection("中段", 40) +
			mkSection("较旧段", 40) + mkSection("最旧段", 40) +
			mkSection("最最旧段", 40)
		if err := ms.WriteLongTerm(content); err != nil {
			bad("B2", "写入失败：%v", err)
			return
		}
		pointers := strings.Count(ms.ReadLongTerm(), "→ 已归档 ")
		arch := filepath.Join(ms.ArchiveDir(), mustMonth(t)+".md")
		b, err := os.ReadFile(arch)
		if err != nil {
			bad("B2", "归档文件不存在：%v", err)
			return
		}
		segs := strings.Count(string(b), "<!-- seg:")
		if pointers == 0 || pointers != segs {
			bad("B2", "指针 %d 条 ≠ 归档段 %d 段", pointers, segs)
			return
		}
		ok("B2", "指针 %d 条 == 归档段 %d 段", pointers, segs)
	}()

	// ── B3 硬阈拒写：33 KB → 拒写 + 日记有溢出内容 + MEMORY.md 不变 ──────
	func() {
		ms := NewMemoryStore(t.TempDir())
		base := mkSection("基线段", 10)
		if err := ms.WriteLongTerm(base); err != nil {
			bad("B3", "基线写入失败：%v", err)
			return
		}
		var sb strings.Builder
		for i := 0; i < 45; i++ {
			sb.WriteString("### 巨段" + string(rune('A'+i%26)) + "\n\n")
			for j := 0; j < 40; j++ {
				sb.WriteString("- " + strings.Repeat("z", 30) + "\n")
			}
			sb.WriteString("\n")
		}
		huge := sb.String()
		if len(huge) <= memoryHardMaxBytes {
			bad("B3", "夹具构造失败：%d B ≤ 硬阈 %d", len(huge), memoryHardMaxBytes)
			return
		}
		err := ms.WriteLongTerm(huge)
		if !errors.Is(err, ErrMemoryHardLimit) {
			bad("B3", "未返回 ErrMemoryHardLimit（err=%v）", err)
			return
		}
		if got := ms.ReadLongTerm(); got != base {
			bad("B3", "MEMORY.md 被改写（len=%d want=%d）", len(got), len(base))
			return
		}
		daily := ms.ReadToday()
		if !strings.Contains(daily, "[记忆转入]") || !strings.Contains(daily, "### 巨段") {
			bad("B3", "当日日记里没有溢出内容")
			return
		}
		ok("B3", "33KB 级内容被拒（%d B），MEMORY.md 保持 %d B，溢出 %d B 已入日记",
			len(huge), len(base), len(huge))
	}()

	// ── B4 幂等：同一份超阈内容连跑两次，archive 段数不增加 ──────────────
	func() {
		ms := NewMemoryStore(t.TempDir())
		content := mkSection("最新段", 40) + mkSection("中段", 40) +
			mkSection("较旧段", 40) + mkSection("最旧段", 40) +
			mkSection("最最旧段", 40)
		if err := ms.WriteLongTerm(content); err != nil {
			bad("B4", "第一次写入失败：%v", err)
			return
		}
		arch := filepath.Join(ms.ArchiveDir(), mustMonth(t)+".md")
		b1, err := os.ReadFile(arch)
		if err != nil {
			bad("B4", "归档文件不存在：%v", err)
			return
		}
		n1 := strings.Count(string(b1), "<!-- seg:")
		snapshot := ms.ReadLongTerm()

		if err := ms.WriteLongTerm(snapshot); err != nil {
			bad("B4", "第二次写入失败：%v", err)
			return
		}
		b2, err := os.ReadFile(arch)
		if err != nil {
			bad("B4", "第二次读取归档失败：%v", err)
			return
		}
		n2 := strings.Count(string(b2), "<!-- seg:")
		if n2 != n1 {
			bad("B4", "重复触发又归档了段：%d → %d", n1, n2)
			return
		}
		if got := ms.ReadLongTerm(); got != snapshot {
			bad("B4", "第二次写入改动了 MEMORY.md")
			return
		}
		ok("B4", "连跑两次，归档段数 %d 未增加，内容未变", n1)
	}()

	if failures > 0 {
		fmt.Printf("P1B-FIXTURE-DONE failures=%d\n", failures)
		t.Fatalf("P1-B 判据失败项 %d 个", failures)
	}
	fmt.Printf("P1B-FIXTURE-DONE failures=0\n")
}
