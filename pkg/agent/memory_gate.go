package agent

// memory_gate.go — MEMORY.md 的写入闸门与索引化（P1-B）。
//
// 背景：MEMORY.md 每轮进 system prompt，但此前只靠习惯维护、没有上限。
// 历史上曾涨到 235 KB / 1265 行（AGENT.md 里记着这条教训），11-08 靠人工
// 整篇重写收场。现在 101 行 / 9.5 KB，健康，但没有机制阻止它再失控。
//
// 三层结构（阈值都是常量，便于调）：
//
//	硬阈 32 KB   → 拒绝写入，全文转入当日日记，返回 ErrMemoryHardLimit
//	软阈 200 行 / 25 KB（先到者）→ 把最旧的 ### 段剪切到 memory/archive/YYYYMM.md，
//	                               原位留一行指针
//	其余         → 直接写
//
// 三条设计约束（每条都对应一次真实的坏结果）：
//
//  1. **归档前先备份**。剪切逻辑一旦有 bug 就是永久丢内容，而 MEMORY.md 没有
//     版本控制。备份到 memory/archive/MEMORY.md.bak.<TS>，代价是几百 KB。
//  2. **`## Recent Learnings` 不参与归档**。它由 reflector 每轮整段替换
//     （见 reflector.go 的 ApplyLearnings），生命周期与人工写的段完全不同；
//     把它归档掉等于让 reflector 的下一次替换写到一个已不存在的段上。
//  3. **幂等靠段内容哈希**。归档文件里每段前写一行 `<!-- seg:xxxxxxxx -->`
//     （HTML 注释，Markdown 渲染时不可见），重复触发时比对哈希而不是标题 ——
//     标题可能重复（比如两次「✅ 部署成功」），哈希不会。
//
// 关于"最旧"的判定：本实现取**位置最靠后的 `###` 段**（即 `## Recent Learnings`
// 之前的那一段）。这假设新内容写在顶部 —— 当前 MEMORY.md 就是这个形状
// （第 1 段是 11-22 的，最后一段更旧）。若将来改成尾部追加，只需把
// pickArchiveCandidate 的方向从"最后一段"改成"第一段"，是一行改动。
// 详见报告「内容策略的三个可调点」。

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/zhazhaku/reef/pkg/fileutil"
)

const (
	// memorySoftMaxLines 是行数软阈：超过就归档最旧段。
	memorySoftMaxLines = 200
	// memorySoftMaxBytes 是字节软阈：与行数先到者触发。
	memorySoftMaxBytes = 25 * 1024
	// memoryHardMaxBytes 是硬阈：超过直接拒绝写入，内容转入当日日记。
	memoryHardMaxBytes = 32 * 1024
	// memoryArchiveSubdir 是归档目录（相对 memory/）。
	memoryArchiveSubdir = "archive"
)

// ErrMemoryHardLimit 表示内容超过硬阈被拒绝写入。
// 调用方可用 errors.Is 区分「写失败」与「被闸门拦下」。
var ErrMemoryHardLimit = errors.New("memory: hard limit exceeded")

// memSection 是 MEMORY.md 里的一个 `###` 段。
type memSection struct {
	heading string // 含 `### ` 前缀的完整标题行
	start   int    // 起始行号（0 基，含）
	end     int    // 结束行号（0 基，不含）
}

// memoryGateResult 描述一次写入经过闸门后的结果，返回给日志与测试用。
type memoryGateResult struct {
	ArchivedSections int    // 本次归档的段数
	ArchivePath      string // 归档文件路径（未归档为空）
	BackupPath       string // 备份文件路径（未备份为空）
	OriginalBytes    int    // 写入前内容字节数
	FinalBytes       int    // 实际写入字节数
	DroppedToDaily   bool   // 是否因硬阈转入日记
}

// writeLongTermGated 是 WriteLongTerm 的实现，返回闸门结果。
//
// 顺序刻意是「先硬阈、后软阈」：硬阈是防爆线，超了就不再尝试归档，
// 直接拒写并把人拉进来。若反过来（先归档再判硬），一条 33 KB 的单段
// 会被"归档"成一行指针 —— 内容虽然还在 archive 里，但 MEMORY.md 会
// 静默丢掉整段，人不会知道出事了。
func (ms *MemoryStore) writeLongTermGated(content string) (memoryGateResult, error) {
	res := memoryGateResult{OriginalBytes: len(content)}

	// ── 硬阈：拒绝写入 + 全文转入当日日记 ──────────────────────────────
	if len(content) > memoryHardMaxBytes {
		lines := strings.Count(content, "\n") + 1
		dailyPath := ms.getTodayFile()
		block := fmt.Sprintf(
			"\n\n---\n\n## [记忆转入] %s MEMORY.md 写入被硬阈拒绝\n\n- 原因：新内容 %d B / %d 行，超过硬阈 %d B\n- 处理：完整内容已转存于此，MEMORY.md 保持原样（%d B）\n\n%s\n",
			time.Now().Format("2006-01-02 15:04:05"),
			len(content), lines, memoryHardMaxBytes,
			len(ms.ReadLongTerm()), content,
		)
		res.DroppedToDaily = true
		res.FinalBytes = len(ms.ReadLongTerm())
		if err := ms.AppendToday(block); err != nil {
			return res, fmt.Errorf("%w: %d B > %d B; 转入日记也失败（%s）: %v",
				ErrMemoryHardLimit, len(content), memoryHardMaxBytes, dailyPath, err)
		}
		return res, fmt.Errorf("%w: %d B / %d 行 > %d B，完整内容已转入日记 %s",
			ErrMemoryHardLimit, len(content), lines, memoryHardMaxBytes, dailyPath)
	}

	// ── 软阈：归档最旧段，直到降到阈值以下 ─────────────────────────────
	if memoryOverSoft(content) {
		archived, newContent, archivePath, backupPath, err := ms.archiveOldestSections(content)
		if err != nil {
			return res, err
		}
		if archived > 0 {
			res.ArchivedSections = archived
			res.ArchivePath = archivePath
			res.BackupPath = backupPath
			content = newContent
		}
	}

	// ── 写 ─────────────────────────────────────────────────────────────
	if err := fileutil.WriteFileAtomic(ms.memoryFile, []byte(content), 0o600); err != nil {
		return res, err
	}
	res.FinalBytes = len(content)
	return res, nil
}

// memoryOverSoft 判断内容是否超过任一软阈。
func memoryOverSoft(content string) bool {
	return strings.Count(content, "\n")+1 > memorySoftMaxLines || len(content) > memorySoftMaxBytes
}

// memoryLines 返回行数（与 wc -l 的口径对齐：末尾无换行也算最后一行）。
func memoryLines(content string) int {
	if content == "" {
		return 0
	}
	return strings.Count(content, "\n") + 1
}

// parseSections 解析出所有可归档的 `###` 段。
//
// 不可归档的情形有两类，都在这里排除：
//   - 位于 `## Recent Learnings` 之后的段（reflector 的领地）
//   - 空段（标题后没有任何正文）
func parseSections(lines []string) []memSection {
	protectedFrom := len(lines) // 默认不保护任何位置
	for i, ln := range lines {
		if strings.HasPrefix(ln, "## ") && !strings.HasPrefix(ln, "### ") {
			if strings.Contains(ln, "Recent Learnings") {
				protectedFrom = i
				break
			}
		}
	}

	var out []memSection
	for i := 0; i < len(lines); i++ {
		if i >= protectedFrom {
			break
		}
		if !strings.HasPrefix(lines[i], "### ") {
			continue
		}
		end := len(lines)
		for j := i + 1; j < len(lines); j++ {
			if strings.HasPrefix(lines[j], "### ") || strings.HasPrefix(lines[j], "## ") {
				end = j
				break
			}
		}
		if end > protectedFrom {
			end = protectedFrom
		}
		// 空段不归档：只有标题没有正文，归档它只是把噪音搬家。
		body := strings.TrimSpace(strings.Join(lines[i+1:end], ""))
		if body == "" {
			continue
		}
		out = append(out, memSection{heading: lines[i], start: i, end: end})
	}
	return out
}

// archiveOldestSections 把最旧的段剪到 archive/YYYYMM.md，原位留指针。
//
// 返回值里的 newContent 是剪完之后的内容（已经不含被剪的段）。
func (ms *MemoryStore) archiveOldestSections(content string) (archived int, newContent, archivePath, backupPath string, err error) {
	lines := strings.Split(content, "\n")

	// 先备份：剪切是不可逆操作，而 MEMORY.md 没有版本控制。
	backupPath, err = ms.backupLongTerm(content)
	if err != nil {
		return 0, content, "", "", fmt.Errorf("memory gate: backup before archive failed: %w", err)
	}

	archiveDir := filepath.Join(ms.memoryDir, memoryArchiveSubdir)
	if err := os.MkdirAll(archiveDir, 0o755); err != nil {
		return 0, content, "", backupPath, fmt.Errorf("memory gate: mkdir archive: %w", err)
	}
	month := time.Now().Format("200601")
	archivePath = filepath.Join(archiveDir, month+".md")

	// 循环：每次剪掉一个当前最旧的段，直到不再超软阈或没有可剪的段。
	for memoryOverSoft(strings.Join(lines, "\n")) {
		secs := parseSections(lines)
		if len(secs) == 0 {
			break // 没有可归档的段（全是 Recent Learnings 或空段）
		}
		// 最旧 = 位置最靠后的可归档段
		sec := secs[len(secs)-1]
		body := strings.Join(lines[sec.start:sec.end], "\n")
		sum := sectionHash(body)

		if err := appendSectionToArchive(archivePath, sec.heading, body, sum); err != nil {
			return archived, content, archivePath, backupPath, fmt.Errorf("memory gate: append archive: %w", err)
		}

		// 原位替换成一行指针
		pointer := fmt.Sprintf("→ 已归档 %s：memory/archive/%s.md（%s）",
			month, month, strings.TrimPrefix(strings.TrimSpace(sec.heading), "### "))
		newLines := make([]string, 0, len(lines)-(sec.end-sec.start)+1)
		newLines = append(newLines, lines[:sec.start]...)
		newLines = append(newLines, pointer)
		newLines = append(newLines, lines[sec.end:]...)
		lines = newLines
		archived++
	}

	return archived, strings.Join(lines, "\n"), archivePath, backupPath, nil
}

// sectionHash 计算段内容的短哈希（8 hex），用作归档幂等键。
//
// 用正文而不是标题：标题可能重复（两次「✅ 部署成功」），正文不会。
func sectionHash(body string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(body)))
	return hex.EncodeToString(sum[:])[:8]
}

// appendSectionToArchive 把一段追加到归档文件；若该段哈希已存在则跳过。
//
// 幂等的粒度是「段」，不是「文件」：同一份 MEMORY.md 连跑两次，
// 第二次时该段已被替换成指针，根本不会进入这里 —— 但若上一次归档成功、
// 删除失败（或人手工把内容贴回去），这里会拦住重复。
func appendSectionToArchive(path, heading, body, sum string) error {
	// 目录由本函数自己保证：调用方可能是测试、迁移脚本或运维工具，
	// 每个调用点都记得 MkdirAll 是不现实的。
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	marker := "<!-- seg:" + sum + " -->"

	if prev, err := os.ReadFile(path); err == nil {
		if strings.Contains(string(prev), marker) {
			return nil // 已归档过，幂等返回
		}
	} else if !os.IsNotExist(err) {
		return err
	}

	var sb strings.Builder
	if _, err := os.Stat(path); os.IsNotExist(err) {
		sb.WriteString("# MEMORY 归档 " + time.Now().Format("2006-01") + "\n\n")
	}
	sb.WriteString(marker + "\n")
	sb.WriteString(heading + "\n\n")
	sb.WriteString(strings.TrimRight(body, "\n") + "\n\n---\n\n")

	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.WriteString(sb.String()); err != nil {
		return err
	}
	return f.Sync()
}

// backupLongTerm 把当前 MEMORY.md 复制到 archive/MEMORY.md.bak.<TS>。
//
// 返回备份路径。同秒内多次调用会撞名，因此带毫秒。
func (ms *MemoryStore) backupLongTerm(content string) (string, error) {
	dir := filepath.Join(ms.memoryDir, memoryArchiveSubdir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	ts := time.Now().Format("20060102_150405_000")
	path := filepath.Join(dir, "MEMORY.md.bak."+ts)
	if err := fileutil.WriteFileAtomic(path, []byte(content), 0o600); err != nil {
		return "", err
	}
	return path, nil
}

// ArchiveDir 返回归档目录（供运维与判据脚本使用）。
func (ms *MemoryStore) ArchiveDir() string {
	return filepath.Join(ms.memoryDir, memoryArchiveSubdir)
}
