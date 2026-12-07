package agent

// memory_gate_test.go — MEMORY.md 写入闸门的测试（P1-B）。
//
// 这组测试的重点不是「能写进去」，而是三条容易写错的分支：
//   - 归档的必须是**最旧**段（写反了就成了「归档最新段」，新内容立刻消失）
//   - `## Recent Learnings` 必须**免疫**（否则 reflector 的下一轮替换会写到
//     一个已经被剪走的段上）
//   - 幂等必须按**内容**判（按标题判会在同名段上失效）

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// --- 构造工具 ---------------------------------------------------------------

func newGateStore(t *testing.T) *MemoryStore {
	t.Helper()
	dir := t.TempDir()
	return NewMemoryStore(dir)
}

// mkSection 生成一个 ### 段：标题 + n 行正文。
func mkSection(title string, n int) string {
	var sb strings.Builder
	sb.WriteString("### " + title + "\n\n")
	for i := 0; i < n; i++ {
		sb.WriteString("- 正文行 " + strings.Repeat("x", 20) + "\n")
	}
	sb.WriteString("\n")
	return sb.String()
}

func mustWrite(t *testing.T, ms *MemoryStore, content string) error {
	t.Helper()
	return ms.WriteLongTerm(content)
}

func readFileString(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

// --- 1) 未超阈：不归档、内容不变 -------------------------------------------

func TestMemoryGateUnderLimitNoop(t *testing.T) {
	ms := newGateStore(t)
	content := mkSection("段A", 5) + mkSection("段B", 5)

	if err := mustWrite(t, ms, content); err != nil {
		t.Fatalf("write: %v", err)
	}

	got := ms.ReadLongTerm()
	if got != content {
		t.Fatalf("内容被改动：len got=%d want=%d", len(got), len(content))
	}
	if _, err := os.Stat(ms.ArchiveDir()); err == nil {
		entries, _ := os.ReadDir(ms.ArchiveDir())
		if len(entries) != 0 {
			t.Fatalf("未超阈却产生了归档产物：%v", entries)
		}
	}
}

// --- 2) 超软阈（行数）：归档最旧段 + 指针 + 其余段不动 --------------------

func TestMemoryGateSoftLimitLines(t *testing.T) {
	ms := newGateStore(t)

	// 与真实 MEMORY.md 同构：**新段在上、旧段在下**（第 1 段是最近的，
	// 最后一段最旧）。4 段 × 60 行 ≈ 244 行，必然超过 200 行软阈。
	// 「最旧」= 位置最靠后的段，所以被归档的应该是 "最旧段"。
	content := mkSection("最新段", 60) + mkSection("较新段", 60) +
		mkSection("中间段", 60) + mkSection("最旧段", 60)

	if err := mustWrite(t, ms, content); err != nil {
		t.Fatalf("write: %v", err)
	}
	got := ms.ReadLongTerm()

	// 2a 行数降下来了
	if n := memoryLines(got); n > memorySoftMaxLines {
		t.Fatalf("行数 = %d，仍超过软阈 %d", n, memorySoftMaxLines)
	}

	// 2b 被归档的是**最旧**段（位置最靠后），最新段必须还在
	if !strings.Contains(got, "### 最新段") {
		t.Fatalf("最新段被归档了 —— 方向写反（应归档最旧段）")
	}
	if !strings.Contains(got, "### 较新段") {
		t.Fatalf("较新段被归档了，说明剪多了")
	}

	// 2c 原位置有指针，且指针里带那段标题与被归档月份
	if !strings.Contains(got, "→ 已归档 ") {
		t.Fatalf("原位置没有指针行")
	}
	if !strings.Contains(got, "最旧段") {
		t.Fatalf("指针里没有段标题")
	}
	// 2c' 被归档段的正文不该还留在 MEMORY.md 里：
	// 构造时每段 60 行正文，归档后总"正文行"数应明显少于 240。
	if n := strings.Count(got, "正文行"); n >= 240 {
		t.Fatalf("被归档段的正文仍留在 MEMORY.md（正文行 %d）", n)
	}

	// 2d 归档文件里出现了被剪掉的段
	arch := filepath.Join(ms.ArchiveDir(), mustMonth(t)+".md")
	body := readFileString(t, arch)
	if !strings.Contains(body, "### 最旧段") {
		t.Fatalf("归档文件里没有最旧段：%s", arch)
	}
	if !strings.Contains(body, "<!-- seg:") {
		t.Fatalf("归档文件缺少幂等标记")
	}

	// 2e 指针数量 == 归档段数
	if want, gotn := 1, strings.Count(got, "→ 已归档 "); gotn < want {
		t.Fatalf("指针行 %d 条，期望 ≥ %d", gotn, want)
	}
}

// --- 3) 超软阈（字节）：行数没超、字节超了，同样归档 ----------------------

func TestMemoryGateSoftLimitBytes(t *testing.T) {
	ms := newGateStore(t)

	// 每行 ~185 B，构造 ~120 行 ≈ 22 KB，再加两段推到 26 KB 以上
	// 行数保持 < 200，确保只有字节阈被触发。
	var sb strings.Builder
	for i := 0; i < 4; i++ {
		sb.WriteString("### 大段" + string(rune('A'+i)) + "\n\n")
		for j := 0; j < 40; j++ {
			sb.WriteString("- " + strings.Repeat("y", 200) + "\n")
		}
		sb.WriteString("\n")
	}
	content := sb.String()

	if n := memoryLines(content); n > memorySoftMaxLines {
		t.Fatalf("构造失败：行数 %d 已超 %d，无法单独验证字节阈", n, memorySoftMaxLines)
	}
	if len(content) <= memorySoftMaxBytes {
		t.Fatalf("构造失败：%d B 未超软阈 %d B", len(content), memorySoftMaxBytes)
	}

	if err := mustWrite(t, ms, content); err != nil {
		t.Fatalf("write: %v", err)
	}
	got := ms.ReadLongTerm()

	if len(got) > memorySoftMaxBytes {
		t.Fatalf("字节数 = %d，仍超过软阈 %d", len(got), memorySoftMaxBytes)
	}
	if !strings.Contains(got, "→ 已归档 ") {
		t.Fatalf("字节阈触发后没有留指针")
	}
	// 位置最靠后的 "大段D" 才是最旧，必须被归档；"大段A" 必须保留
	if !strings.Contains(got, "### 大段A") {
		t.Fatalf("最新段(大段A)被归档了 —— 方向写反")
	}
}

// --- 4) 超硬阈：拒写 + 内容进当日日记 -------------------------------------

func TestMemoryGateHardLimitRejects(t *testing.T) {
	ms := newGateStore(t)

	// 先写一份正常内容作为「原样」基线
	base := mkSection("基线段", 10)
	if err := mustWrite(t, ms, base); err != nil {
		t.Fatalf("baseline write: %v", err)
	}

	// 构造 > 32 KB 的内容
	var sb strings.Builder
	for i := 0; i < 40; i++ {
		sb.WriteString("### 巨段" + string(rune('A'+i%26)) + "\n\n")
		for j := 0; j < 40; j++ {
			sb.WriteString("- " + strings.Repeat("z", 30) + "\n")
		}
		sb.WriteString("\n")
	}
	huge := sb.String()
	if len(huge) <= memoryHardMaxBytes {
		t.Fatalf("构造失败：%d B 未超硬阈 %d B", len(huge), memoryHardMaxBytes)
	}

	err := mustWrite(t, ms, huge)
	if err == nil {
		t.Fatalf("超硬阈却没有返回错误")
	}
	if !errors.Is(err, ErrMemoryHardLimit) {
		t.Fatalf("错误类型不是 ErrMemoryHardLimit: %v", err)
	}

	// 4a MEMORY.md 必须保持原样（拒写）
	if got := ms.ReadLongTerm(); got != base {
		t.Fatalf("MEMORY.md 被改写了：len=%d want=%d", len(got), len(base))
	}

	// 4b 溢出内容必须出现在当日日记里
	daily := ms.ReadToday()
	if !strings.Contains(daily, "[记忆转入]") {
		t.Fatalf("当日日记里没有转入痕迹")
	}
	if !strings.Contains(daily, "### 巨段") {
		t.Fatalf("当日日记里没有溢出正文")
	}
	if !strings.Contains(daily, "超过硬阈") {
		t.Fatalf("当日日记没有说明原因")
	}
}

// --- 5) ## Recent Learnings 免疫 ------------------------------------------

func TestMemoryGateSkipsRecentLearnings(t *testing.T) {
	t.Run("Recent Learnings 在末尾时不被归档", func(t *testing.T) {
		ms := newGateStore(t)

		// 3 个可归档段 + 末尾 Recent Learnings（reflector 的真实布局）
		var sb strings.Builder
		sb.WriteString(mkSection("段A", 50))
		sb.WriteString(mkSection("段B", 50))
		sb.WriteString(mkSection("段C", 50))
		sb.WriteString("## Recent Learnings\n\n")
		sb.WriteString("*Reflected at 2026-11-25 10:00*\n\n")
		for i := 0; i < 50; i++ {
			sb.WriteString("- ❌ **Mistake**: learning " + strings.Repeat("q", 20) + "\n")
		}
		// 关键：Recent Learnings 之后还跟着一个 ### 段。
		// 这一段必须受保护 —— 删掉 protectedFrom 判断后它会被归档，用例即挂。
		sb.WriteString("\n" + mkSection("尾巴段", 10))
		content := sb.String()
		if n := memoryLines(content); n <= memorySoftMaxLines {
			t.Fatalf("构造失败：%d 行未超软阈", n)
		}

		if err := mustWrite(t, ms, content); err != nil {
			t.Fatalf("write: %v", err)
		}
		got := ms.ReadLongTerm()

		// Recent Learnings 标题与内容都必须在
		if !strings.Contains(got, "## Recent Learnings") {
			t.Fatalf("## Recent Learnings 标题被归档了")
		}
		if !strings.Contains(got, "*Reflected at 2026-11-25 10:00*") {
			t.Fatalf("Recent Learnings 的内容被剪掉了")
		}
		// Recent Learnings 之后的段也必须原样保留
		if !strings.Contains(got, "### 尾巴段") {
			t.Fatalf("Recent Learnings 之后的段被归档了（protectedFrom 失效）")
		}
		// 归档文件里不能有 Recent Learnings 的东西
		arch := filepath.Join(ms.ArchiveDir(), mustMonth(t)+".md")
		if b, err := os.ReadFile(arch); err == nil {
			if strings.Contains(string(b), "Recent Learnings") {
				t.Fatalf("归档文件里出现了 Recent Learnings（必须跳过）")
			}
			if strings.Contains(string(b), "**Mistake**") {
				t.Fatalf("归档文件里出现了 learnings 正文")
			}
		}
	})

	t.Run("Recent Learnings 在最前时，后续段全受保护", func(t *testing.T) {
		ms := newGateStore(t)

		// 病态布局：Recent Learnings 在最前面
		var sb strings.Builder
		sb.WriteString("## Recent Learnings\n\n")
		for i := 0; i < 210; i++ {
			sb.WriteString("- ❌ **Mistake**: x\n")
		}
		sb.WriteString("\n" + mkSection("后面的段", 10))
		content := sb.String()

		if err := mustWrite(t, ms, content); err != nil {
			t.Fatalf("write: %v", err)
		}
		got := ms.ReadLongTerm()

		// 一个段都不该被归档（protectedFrom=0 保护全部）
		if strings.Contains(got, "→ 已归档 ") {
			t.Fatalf("Recent Learnings 在最前时仍然归档了段（protectedFrom 逻辑失效）")
		}
		if len(got) != len(content) {
			t.Fatalf("内容被改动：len=%d want=%d", len(got), len(content))
		}
	})
}

// --- 6) 幂等：同一段只归档一次 -------------------------------------------

func TestMemoryGateIdempotentArchive(t *testing.T) {
	ms := newGateStore(t)
	arch := filepath.Join(ms.ArchiveDir(), mustMonth(t)+".md")

	// 6a 段级幂等：同一段调用两次 appendSectionToArchive，marker 只出现一次
	body := "### 重复段\n\n- 内容\n"
	sum := sectionHash(body)
	for i := 0; i < 3; i++ {
		if err := ms.appendForTest(arch, "### 重复段", body, sum); err != nil {
			t.Fatalf("append #%d: %v", i, err)
		}
	}
	if n := strings.Count(readFileString(t, arch), "<!-- seg:"+sum+" -->"); n != 1 {
		t.Fatalf("同一段被归档了 %d 次，期望 1 次", n)
	}

	// 6b 端到端幂等：连跑两次 WriteLongTerm，归档文件里段数不翻倍
	ms2 := newGateStore(t)
	content := mkSection("甲", 60) + mkSection("乙", 60) + mkSection("丙", 60) + mkSection("丁", 60)
	if err := mustWrite(t, ms2, content); err != nil {
		t.Fatalf("first write: %v", err)
	}
	arch2 := filepath.Join(ms2.ArchiveDir(), mustMonth(t)+".md")
	n1 := strings.Count(readFileString(t, arch2), "<!-- seg:")
	first := ms2.ReadLongTerm()

	if err := mustWrite(t, ms2, first); err != nil {
		t.Fatalf("second write: %v", err)
	}
	n2 := strings.Count(readFileString(t, arch2), "<!-- seg:")
	if n2 != n1 {
		t.Fatalf("第二次写入又归档了段：%d → %d", n1, n2)
	}
	if got := ms2.ReadLongTerm(); got != first {
		t.Fatalf("第二次写入改动了内容（幂等性破坏）")
	}
}

// --- 7) 备份存在且内容等于写入前 -----------------------------------------

func TestMemoryGateBackupBeforeArchive(t *testing.T) {
	ms := newGateStore(t)
	content := mkSection("甲", 60) + mkSection("乙", 60) + mkSection("丙", 60) + mkSection("丁", 60)

	if err := mustWrite(t, ms, content); err != nil {
		t.Fatalf("write: %v", err)
	}

	entries, err := os.ReadDir(ms.ArchiveDir())
	if err != nil {
		t.Fatalf("read archive dir: %v", err)
	}
	var bak string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "MEMORY.md.bak.") {
			bak = filepath.Join(ms.ArchiveDir(), e.Name())
			break
		}
	}
	if bak == "" {
		t.Fatalf("归档前没有产生备份文件")
	}
	if got := readFileString(t, bak); got != content {
		t.Fatalf("备份内容与写入前不一致：len=%d want=%d", len(got), len(content))
	}
}

// --- 辅助 ------------------------------------------------------------------

func mustMonth(t *testing.T) string {
	t.Helper()
	return time.Now().Format("200601")
}

// appendForTest 暴露 appendSectionToArchive 给测试（同一包内可直接调用，这里只是包一层便于阅读）。
func (ms *MemoryStore) appendForTest(path, heading, body, sum string) error {
	return appendSectionToArchive(path, heading, body, sum)
}
