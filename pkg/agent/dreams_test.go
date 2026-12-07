package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// dreams_test.go —— P2-A 的验收测试。
//
// 验收标准（对应 m2 §6.1 第 1 项）：
//   D1 反思产物写进 memory/dreams/YYYYMMDD.md，不是 MEMORY.md
//   D2 MEMORY.md 只留指针段，不含任何条目正文
//   D3 两次反思是 append，不是覆盖（第一轮内容仍在）
//   D4 kind 映射正确：mistake→lesson / success→finding / observation→finding
//   D5 MEMORY.md 里原本的长期结论不被破坏

func writeLongTermRaw(t *testing.T, ms *MemoryStore, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(ms.memoryFile), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(ms.memoryFile, []byte(content), 0o644); err != nil {
		t.Fatalf("write MEMORY.md: %v", err)
	}
}

func sampleLearning() []ReflectionLearning {
	return []ReflectionLearning{
		{
			Type:  "mistake",
			What:  "判据的样本选择逻辑与判据条件不同源",
			Cause: "选了最近的完成任务而不是带目标事件的任务",
			Fix:   "选样本时锚定判据要断言的那个事件",
		},
		{
			Type: "success",
			What: "LAN 直连 33MB 一次传完",
			Why:  "同网段、0% 丢包、12ms RTT",
		},
		{
			Type:  "observation",
			What:  "watcher 跑了 22 小时 0 唤醒",
			Cause: "",
			Fix:   "",
		},
	}
}

// D1 + D2 + D4：写 dreams，MEMORY.md 只有指针
func TestApplyLearnings_WritesDreamsNotMemory(t *testing.T) {
	ws := t.TempDir()
	ms := NewMemoryStore(ws)

	writeLongTermRaw(t, ms, "# Long-term Memory\n\n### 【既有长期结论】\n某条三个月后还有用的结论。\n")

	out := &TurnReflectionOutput{Learnings: sampleLearning()}
	if err := ApplyLearnings(out, ms); err != nil {
		t.Fatalf("ApplyLearnings: %v", err)
	}

	// D1: dreams 文件存在且有内容
	dreamPath := ms.getDreamsFile()
	data, err := os.ReadFile(dreamPath)
	if err != nil {
		t.Fatalf("dreams file missing: %v", err)
	}
	body := string(data)
	if !strings.Contains(body, "判据的样本选择逻辑与判据条件不同源") {
		t.Errorf("D1: dreams 里没有 mistake 正文")
	}
	if !strings.Contains(body, "LAN 直连 33MB 一次传完") {
		t.Errorf("D1: dreams 里没有 success 正文")
	}

	// D4: kind 映射
	for _, want := range []string{"- kind: lesson", "- kind: finding"} {
		if !strings.Contains(body, want) {
			t.Errorf("D4: dreams 缺少 %q", want)
		}
	}

	// D2: MEMORY.md 只有指针
	mem := ms.ReadLongTerm()
	if !strings.Contains(mem, "## Recent Learnings") {
		t.Errorf("D2: MEMORY.md 缺少指针段")
	}
	if !strings.Contains(mem, "memory/dreams/") {
		t.Errorf("D2: 指针段没有指向 memory/dreams/")
	}
	if strings.Contains(mem, "判据的样本选择逻辑与判据条件不同源") {
		t.Errorf("D2: 正文泄漏进 MEMORY.md")
	}
	if strings.Contains(mem, "*Reflected at") {
		t.Errorf("D2: MEMORY.md 里还有旧的 Reflected at 头")
	}

	// D5: 原有长期结论保留
	if !strings.Contains(mem, "某条三个月后还有用的结论") {
		t.Errorf("D5: 既有长期结论被破坏")
	}
}

// D3：两次反思是 append
func TestApplyLearnings_AppendNotOverwrite(t *testing.T) {
	ws := t.TempDir()
	ms := NewMemoryStore(ws)

	first := &TurnReflectionOutput{Learnings: []ReflectionLearning{
		{Type: "mistake", What: "第一条教训", Cause: "c1", Fix: "f1"},
	}}
	if err := ApplyLearnings(first, ms); err != nil {
		t.Fatalf("first: %v", err)
	}

	second := &TurnReflectionOutput{Learnings: []ReflectionLearning{
		{Type: "mistake", What: "第二条教训", Cause: "c2", Fix: "f2"},
	}}
	if err := ApplyLearnings(second, ms); err != nil {
		t.Fatalf("second: %v", err)
	}

	data, err := os.ReadFile(ms.getDreamsFile())
	if err != nil {
		t.Fatalf("read dreams: %v", err)
	}
	body := string(data)
	if !strings.Contains(body, "第一条教训") {
		t.Errorf("D3: 第一轮内容被覆盖掉了")
	}
	if !strings.Contains(body, "第二条教训") {
		t.Errorf("D3: 第二轮内容没写进去")
	}
}

// D2 边界：MEMORY.md 没有 Recent Learnings 段时要能追加
func TestApplyLearnings_NoExistingSection(t *testing.T) {
	ws := t.TempDir()
	ms := NewMemoryStore(ws)
	writeLongTermRaw(t, ms, "# Long-term Memory\n\n### 【结论】\n正文。\n")

	out := &TurnReflectionOutput{Learnings: []ReflectionLearning{
		{Type: "success", What: "某件成功的事", Why: "因为"},
	}}
	if err := ApplyLearnings(out, ms); err != nil {
		t.Fatalf("ApplyLearnings: %v", err)
	}

	mem := ms.ReadLongTerm()
	if !strings.Contains(mem, "## Recent Learnings") {
		t.Errorf("没有原有段时应追加，实际没追加")
	}
	if !strings.Contains(mem, "### 【结论】") {
		t.Errorf("原有内容丢了")
	}
}

// 指针段在中间时，后面的二级标题必须保留（replaceSection 的边界）
func TestReplaceSection_PreservesFollowingSection(t *testing.T) {
	content := "### A\n正文A\n\n## Recent Learnings\n\n旧内容\n\n## 运行环境\n\nenv-body\n"
	got := replaceSection(content, "## Recent Learnings", "\n## Recent Learnings\n\n> 新指针\n")

	if !strings.Contains(got, "### A") || !strings.Contains(got, "正文A") {
		t.Errorf("前面的段丢了：%q", got)
	}
	if !strings.Contains(got, "> 新指针") {
		t.Errorf("新指针没写进去：%q", got)
	}
	if !strings.Contains(got, "## 运行环境") || !strings.Contains(got, "env-body") {
		t.Errorf("后面的段丢了：%q", got)
	}
	if strings.Contains(got, "旧内容") {
		t.Errorf("旧内容没被替换：%q", got)
	}
}

// kind 映射表
func TestDreamKindOf(t *testing.T) {
	cases := map[string]string{
		"mistake":     DreamKindLesson,
		"success":     DreamKindFinding,
		"observation": DreamKindFinding,
		"MISTAKE":     DreamKindLesson,
		"":            DreamKindFinding,
		"unknown":     DreamKindFinding,
	}
	for in, want := range cases {
		if got := dreamKindOf(in); got != want {
			t.Errorf("dreamKindOf(%q)=%q want %q", in, got, want)
		}
	}
}

// oneLine 必须把多行压成一行（否则 dreams 条目会破坏「一行一字段」可 grep 性）
func TestOneLine(t *testing.T) {
	in := "第一行\n第二行\r\n第三行\t带制表符"
	got := oneLine(in)
	if strings.ContainsAny(got, "\n\r") {
		t.Errorf("仍有换行：%q", got)
	}
	if !strings.Contains(got, "第一行 第二行 第三行") {
		t.Errorf("压平结果不符：%q", got)
	}
}

// AppendDreams 空输入不应创建文件
func TestAppendDreams_EmptyNoFile(t *testing.T) {
	ws := t.TempDir()
	ms := NewMemoryStore(ws)
	path, n, err := ms.AppendDreams(nil, time.Now())
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if n != 0 || path != "" {
		t.Errorf("空输入应返回 (\"\",0)，实际 (%q,%d)", path, n)
	}
	if _, err := os.Stat(ms.getDreamsFile()); !os.IsNotExist(err) {
		t.Errorf("空输入不应创建 dreams 文件")
	}
}
