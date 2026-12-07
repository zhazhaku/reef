package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// dreams.go —— 反思类学习的落点（P2-A）
//
// 背景：`ApplyLearnings` 原先把 LLM 反思结果直接拼成 `## Recent Learnings`
// 整段写进 `MEMORY.md`，每轮整段覆盖。后果有两个：
//
//  1. `MEMORY.md` 变成两种东西的混合体：人工写的长期结论 + 机器每轮重写的流水账。
//     前者要稳，后者要高周转，生命周期完全冲突。
//  2. 反思产物没有任何可追溯性 —— 被下一轮覆盖就没了，也没法按类型检索。
//
// 现在改成：反思产物 append 到 `memory/dreams/YYYYMMDD.md`（只增不改），
// `MEMORY.md` 里只留一段指针。这样：
//
//   - `MEMORY.md` 恢复成纯「长期结论」，由 P1-B 的写闸管着，size 可预测
//   - dreams 是 append-only，可以回溯「某天我学到了什么」
//   - 两者的 kind 枚举统一为 finding / assumption / decision / lesson

// DreamKind* 是 dreams 条目的类型枚举。
// 来源：m2 §6.1 第 1 项（r10 的结论），四值枚举而非自由文本，理由是
// 可过滤、可统计、可断言。
const (
	DreamKindFinding    = "finding"    // 观察到的事实 / 验证过的做法
	DreamKindAssumption = "assumption" // 尚未验证的假设
	DreamKindDecision   = "decision"   // 做过的取舍
	DreamKindLesson     = "lesson"     // 踩过的坑 + 可复用规则
)

// dreamKindOf 把反射器的三值 type 映射到四值 kind。
//
// 反射器只产出 mistake / success / observation：
//   - mistake  → lesson    （有 cause + fix，是可复用规则）
//   - success  → finding   （验证过的事实）
//   - observation → finding（尚未形成规则的观察，归入 finding）
//
// assumption / decision 目前没有产出方，预留给后续（dream 审批环节会写入）。
func dreamKindOf(reflectionType string) string {
	switch strings.ToLower(strings.TrimSpace(reflectionType)) {
	case "mistake":
		return DreamKindLesson
	case "success":
		return DreamKindFinding
	case "observation":
		return DreamKindFinding
	default:
		return DreamKindFinding
	}
}

// getDreamsFile 返回今天的 dreams 文件路径：memory/dreams/YYYYMMDD.md
//
// 与 getTodayFile 的区别：日记按月分目录（memory/YYYYMM/YYYYMMDD.md），
// dreams 不分月，集中在 memory/dreams/ 下，因为它是机器产出的连续流，
// 按月再分层只会让「翻最近学了什么」多一次目录跳转。
func (ms *MemoryStore) getDreamsFile() string {
	today := time.Now().Format("20060102")
	return filepath.Join(ms.memoryDir, "dreams", today+".md")
}

// AppendDreams 把一段反思结果追加写到今天的 dreams 文件，返回文件路径与总条数。
//
// 幂等性说明：这个函数本身不幂等（每次调用都会 append）。幂等由调用方保证 ——
// `ApplyLearnings` 只在 `shouldReflect` 为真时被调用，一轮 turn 最多一次。
func (ms *MemoryStore) AppendDreams(learnings []ReflectionLearning, at time.Time) (string, int, error) {
	if len(learnings) == 0 {
		return "", 0, nil
	}

	path := ms.getDreamsFile()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", 0, fmt.Errorf("dreams: mkdir %s: %w", filepath.Dir(path), err)
	}

	// 首次创建时写文件头
	isNew := false
	if _, err := os.Stat(path); os.IsNotExist(err) {
		isNew = true
	}

	var sb strings.Builder
	if isNew {
		sb.WriteString(fmt.Sprintf("# Dreams · %s\n\n", time.Now().Format("2006-01-02")))
		sb.WriteString("> 由 reflector 自动写入，append-only。")
		sb.WriteString("kind 取值：finding / assumption / decision / lesson。\n\n")
	}

	stamp := at.Format("2006-01-02T15:04:05-07:00")
	for _, l := range learnings {
		sb.WriteString(fmt.Sprintf("## %s\n\n", stamp))
		sb.WriteString(fmt.Sprintf("- kind: %s\n", dreamKindOf(l.Type)))
		sb.WriteString(fmt.Sprintf("- type: %s\n", strings.TrimSpace(l.Type)))
		if w := strings.TrimSpace(l.What); w != "" {
			sb.WriteString(fmt.Sprintf("- what: %s\n", oneLine(w)))
		}
		if c := strings.TrimSpace(l.Cause); c != "" {
			sb.WriteString(fmt.Sprintf("- cause: %s\n", oneLine(c)))
		}
		if f := strings.TrimSpace(l.Fix); f != "" {
			sb.WriteString(fmt.Sprintf("- fix: %s\n", oneLine(f)))
		}
		if y := strings.TrimSpace(l.Why); y != "" {
			sb.WriteString(fmt.Sprintf("- why: %s\n", oneLine(y)))
		}
		sb.WriteString("\n")
	}

	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return path, 0, fmt.Errorf("dreams: open %s: %w", path, err)
	}
	defer f.Close()

	if _, err := f.WriteString(sb.String()); err != nil {
		return path, 0, fmt.Errorf("dreams: write %s: %w", path, err)
	}

	return path, len(learnings), nil
}

// CountDreamEntries 数一个 dreams 文件里有多少个 `## ` 条目。
// 用于 MEMORY.md 指针段里的计数，失败时返回 0（指针仍可指向文件）。
func CountDreamEntries(path string) int {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	return strings.Count(string(data), "\n## ")
}

// dreamPointerBlock 生成 MEMORY.md 里的指针段。
//
// 关键约束（m2 §4.2）：**数值与流水不进 MEMORY.md**。
// 这里只放「去哪找」和一个条数，不放条目正文。
func dreamPointerBlock(relPath string, todayCount, totalFiles int) string {
	var sb strings.Builder
	sb.WriteString("\n## Recent Learnings\n\n")
	sb.WriteString("> 学习产物已迁至 `memory/dreams/`（append-only，不写进本文件）。\n")
	sb.WriteString(fmt.Sprintf("> 今天：`%s`（%d 条）；dreams 文件共 %d 份。\n", relPath, todayCount, totalFiles))
	sb.WriteString("> kind 枚举：finding / assumption / decision / lesson。\n")
	return sb.String()
}

// countDreamFiles 数 memory/dreams/ 下有多少份 .md。
func (ms *MemoryStore) countDreamFiles() int {
	dir := filepath.Join(ms.memoryDir, "dreams")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".md") {
			n++
		}
	}
	return n
}

// oneLine 把多行文本压成单行，让 dreams 条目保持一行一个字段、可 grep。
func oneLine(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	return strings.Join(strings.Fields(s), " ")
}
