// Reef - Ultra-lightweight personal AI agent
// Inspired by and based on nanobot: https://github.com/HKUDS/nanobot
// License: MIT
//
// Copyright (c) 2026 Reef contributors

package agent

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/zhazhaku/reef/pkg/fileutil"
)

// MemoryStore manages persistent memory for the agent.
// - Long-term memory: memory/MEMORY.md
// - Daily notes: memory/YYYYMM/YYYYMMDD.md
type MemoryStore struct {
	workspace  string
	memoryDir  string
	memoryFile string
}

// NewMemoryStore creates a new MemoryStore with the given workspace path.
// It ensures the memory directory exists.
func NewMemoryStore(workspace string) *MemoryStore {
	memoryDir := filepath.Join(workspace, "memory")
	memoryFile := filepath.Join(memoryDir, "MEMORY.md")

	// Ensure memory directory exists
	os.MkdirAll(memoryDir, 0o755)

	return &MemoryStore{
		workspace:  workspace,
		memoryDir:  memoryDir,
		memoryFile: memoryFile,
	}
}

// getTodayFile returns the path to today's daily note file (memory/YYYYMM/YYYYMMDD.md).
func (ms *MemoryStore) getTodayFile() string {
	today := time.Now().Format("20060102") // YYYYMMDD
	monthDir := today[:6]                  // YYYYMM
	filePath := filepath.Join(ms.memoryDir, monthDir, today+".md")
	return filePath
}

// ReadLongTerm reads the long-term memory (MEMORY.md).
// Returns empty string if the file doesn't exist.
func (ms *MemoryStore) ReadLongTerm() string {
	if data, err := os.ReadFile(ms.memoryFile); err == nil {
		return string(data)
	}
	return ""
}

// WriteLongTerm writes content to the long-term memory file (MEMORY.md).
//
// 这是 MEMORY.md 的**唯一写入闸门**（P1-B）：内容超过软阈时把最旧的
// ### 段剪到 memory/archive/YYYYMM.md 并留指针；超过硬阈则拒绝写入、
// 全文转入当日日记并返回 ErrMemoryHardLimit。细节见 memory_gate.go。
//
// 签名保持不变：reflector.go 的两处调用无需改动。
func (ms *MemoryStore) WriteLongTerm(content string) error {
	res, err := ms.writeLongTermGated(content)

	// 归档或拒写必须留痕：这是「闸门真的动作了」的唯一外部证据。
	// 正常写入（未触发任何阈值）不记日志，否则每轮 turn 都会刷一行。
	if res.ArchivedSections > 0 || res.DroppedToDaily {
		slog.Warn("memory gate: MEMORY.md 触发阈值",
			"sections_archived", res.ArchivedSections,
			"archive_path", res.ArchivePath,
			"backup_path", res.BackupPath,
			"bytes_before", res.OriginalBytes,
			"bytes_after", res.FinalBytes,
			"dropped_to_daily", res.DroppedToDaily,
			"hard_limit_bytes", memoryHardMaxBytes,
			"soft_max_lines", memorySoftMaxLines,
			"soft_max_bytes", memorySoftMaxBytes,
		)
	}
	return err
}

// ReadToday reads today's daily note.
// Returns empty string if the file doesn't exist.
func (ms *MemoryStore) ReadToday() string {
	todayFile := ms.getTodayFile()
	if data, err := os.ReadFile(todayFile); err == nil {
		return string(data)
	}
	return ""
}

// AppendToday appends content to today's daily note.
// If the file doesn't exist, it creates a new file with a date header.
func (ms *MemoryStore) AppendToday(content string) error {
	todayFile := ms.getTodayFile()

	// Ensure month directory exists
	monthDir := filepath.Dir(todayFile)
	if err := os.MkdirAll(monthDir, 0o755); err != nil {
		return err
	}

	var existingContent string
	if data, err := os.ReadFile(todayFile); err == nil {
		existingContent = string(data)
	}

	var newContent string
	if existingContent == "" {
		// Add header for new day
		header := fmt.Sprintf("# %s\n\n", time.Now().Format("2006-01-02"))
		newContent = header + content
	} else {
		// Append to existing content
		newContent = existingContent + "\n" + content
	}

	// Use unified atomic write utility with explicit sync for flash storage reliability.
	return fileutil.WriteFileAtomic(todayFile, []byte(newContent), 0o600)
}

// GetRecentDailyNotes returns daily notes from the last N days.
// Contents are joined with "---" separator.
func (ms *MemoryStore) GetRecentDailyNotes(days int) string {
	var sb strings.Builder
	first := true

	for i := range days {
		date := time.Now().AddDate(0, 0, -i)
		dateStr := date.Format("20060102") // YYYYMMDD
		monthDir := dateStr[:6]            // YYYYMM
		filePath := filepath.Join(ms.memoryDir, monthDir, dateStr+".md")

		if data, err := os.ReadFile(filePath); err == nil {
			if !first {
				sb.WriteString("\n\n---\n\n")
			}
			sb.Write(data)
			first = false
		}
	}

	return sb.String()
}

const (
	// 注入 system prompt 的长期记忆上限。MEMORY.md 结构为「最新条目在最上面」
	// （已实测：head 是当天条目，tail 是更早的 Reflection 观测），
	// 因此超限时保留头部（最新部分），截掉尾部（最旧部分）。
	memoryLongTermBudgetBytes = 160 * 1024 // 160 KiB

	// 注入 system prompt 的每日笔记合计上限。
	// ！注意与规格草案相反的一处实测结论：GetRecentDailyNotes(days) 的循环是
	// for i := range days { time.Now().AddDate(0,0,-i) }，即 i=0 是「今天」，
	// 拼接顺序是「今天 → 昨天 → 前天」，**最新的在最前**。
	// 所以这里必须保留头部；若按「日记是追加写、最新在末尾」去保留尾部，
	// 留下的会是「前天文件的最旧 60KB」，正好丢掉最新的今天段落。
	memoryDailyBudgetBytes = 60 * 1024 // 60 KiB
)

// memoryTruncateMark 是截断标记。文案固定，便于日后 grep 与统计。
const memoryTruncateMark = "\n\n[... 已省略 %d 字节历史内容，超出注入预算 ...]\n\n"

// truncateKeepHead 保留 s 的前 n 字节；被截断时在末尾追加省略标记。
// 严格按 UTF-8 rune 边界切，不会产生半个汉字。
func truncateKeepHead(s string, n int) string {
	if n <= 0 || len(s) <= n {
		return s
	}
	// 先把标记自身占用的字节预留出来，保证「返回值整体」不超过 n，
	// 否则两段预算加起来会略微超出合计目标（标记约 50-60 字节）。
	cut := n
	for i := 0; i < 4; i++ {
		mark := fmt.Sprintf(memoryTruncateMark, len(s)-cut)
		if cut+len(mark) <= n {
			break
		}
		cut = n - len(mark)
		if cut <= 0 {
			return s
		}
	}
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + fmt.Sprintf(memoryTruncateMark, len(s)-cut)
}

// truncateKeepTail 保留 s 的后 n 字节；被截断时在开头追加省略标记。
// 严格按 UTF-8 rune 边界切。
func truncateKeepTail(s string, n int) string {
	if n <= 0 || len(s) <= n {
		return s
	}
	start := len(s) - n
	for i := 0; i < 4; i++ {
		mark := fmt.Sprintf(memoryTruncateMark, start)
		if (len(s)-start)+len(mark) <= n {
			break
		}
		start = len(s) - (n - len(mark))
		if start >= len(s) {
			return s
		}
	}
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return fmt.Sprintf(memoryTruncateMark, start) + s[start:]
}

// GetMemoryContext returns formatted memory context for the agent prompt.
// Includes long-term memory and recent daily notes.
func (ms *MemoryStore) GetMemoryContext() string {
	// P1 体积瘦身：两段都按预算截断后再注入，避免单轮 system prompt 膨胀到 480K 字符。
	// 长期记忆保留头部（最新条目在上面）；日记同样保留头部（今天在最前）。
	longTerm := truncateKeepHead(ms.ReadLongTerm(), memoryLongTermBudgetBytes)
	recentNotes := truncateKeepHead(ms.GetRecentDailyNotes(3), memoryDailyBudgetBytes)

	if longTerm == "" && recentNotes == "" {
		return ""
	}

	var sb strings.Builder

	if longTerm != "" {
		sb.WriteString("## Long-term Memory\n\n")
		sb.WriteString(longTerm)
	}

	if recentNotes != "" {
		if longTerm != "" {
			sb.WriteString("\n\n---\n\n")
		}
		sb.WriteString("## Recent Daily Notes\n\n")
		sb.WriteString(recentNotes)
	}

	return sb.String()
}
