// Command ledgerfix 重建账本的 seq/prev/hash 链。
//
// 用途：账本被外部工具「按类型过滤」瘦身后（保留业务事件、删掉心跳），
// 原 seq 不再连续、prev 指针指向已删除记录 —— Verify 必然失败。
// 本工具重新编号 seq=1..N 并重算整条 hash 链。
//
// ⚠️ 运行前必须停止 writer（reef-board 服务），否则并发 Append 会与重写交错。
//
// 用法：
//
//	ledgerfix -dir /home/ubuntu/.reef/board            # 备份后重写
//	ledgerfix -dir /home/ubuntu/.reef/board -backup=false
//	ledgerfix -dir /home/ubuntu/.reef/board -dry-run   # 只看现状，不改
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/zhazhaku/reef/pkg/reef/ledger"
)

func main() {
	dir := flag.String("dir", "", "ledger directory (required)")
	doBackup := flag.Bool("backup", true, "copy current shards to board.pre-rehash-<ts>/ before rewriting")
	dryRun := flag.Bool("dry-run", false, "only report current verify status, do not rewrite")
	flag.Parse()

	if *dir == "" {
		fmt.Fprintln(os.Stderr, "FATAL: -dir is required")
		os.Exit(2)
	}

	out := map[string]any{"dir": *dir, "ts": time.Now().Format(time.RFC3339)}

	lg, err := ledger.Open(*dir, ledger.Options{})
	if err != nil {
		fail(out, "open ledger: %v", err)
	}
	defer lg.Close()

	// 1. 现状
	before, verr := lg.Verify()
	out["verify_before"] = before
	if verr != nil {
		out["verify_before_err"] = verr.Error()
	}
	// 属主自检：以 root 跑过之后，分片必须仍归 board 的运行用户所有，
	// 否则 board 会 permission denied 无限重启。这里只报告，不改。
	// 放在 dry-run 之前，这样「先看一眼」也能发现属主被接管。
	if info, err := ledgerOwnership(*dir); err != nil {
		out["ownership_error"] = err.Error()
	} else {
		out["shard_owners"] = info
	}

	if *dryRun {
		emit(out)
		return
	}

	// 2. 备份
	if *doBackup {
		ts := time.Now().Format("20060102_150405")
		bdir := filepath.Join(filepath.Dir(*dir), "board.pre-rehash-"+ts)
		if err := copyShards(*dir, bdir); err != nil {
			fail(out, "backup: %v", err)
		}
		out["backup_dir"] = bdir
	}

	// 3. 重写链
	res, err := lg.RewriteChain()
	if err != nil {
		fail(out, "rewrite chain: %v", err)
	}
	out["rewrite"] = res

	// 4. 复验
	after, verr2 := lg.Verify()
	out["verify_after"] = after
	if verr2 != nil {
		out["verify_after_err"] = verr2.Error()
	}
	out["ok"] = after.OK

	emit(out)
	if !after.OK {
		os.Exit(1)
	}
}

// ledgerOwnership 汇总各分片的 uid:gid，便于一眼看出「是否被 root 接管」。
func ledgerOwnership(dir string) (map[string]int, error) {
	matches, err := filepath.Glob(filepath.Join(dir, "ledger-*.jsonl"))
	if err != nil {
		return nil, err
	}
	out := map[string]int{}
	for _, p := range matches {
		fi, err := os.Stat(p)
		if err != nil {
			continue
		}
		// 平台相关逻辑收在 ledger.FileOwner 里：Unix 取 POSIX uid/gid，
		// Windows 恒返回 -1（那里没有 syscall.Stat_t）。
		uid, gid := ledger.FileOwner(fi)
		if uid >= 0 {
			out[fmt.Sprintf("%d:%d", uid, gid)]++
		}
	}
	return out, nil
}

func copyShards(src, dst string) error {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	matches, err := filepath.Glob(filepath.Join(src, "ledger-*.jsonl"))
	if err != nil {
		return err
	}
	for _, p := range matches {
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dst, filepath.Base(p)), raw, 0o644); err != nil {
			return err
		}
	}
	return nil
}

func fail(out map[string]any, format string, args ...any) {
	out["ok"] = false
	out["error"] = fmt.Sprintf(format, args...)
	emit(out)
	os.Exit(1)
}

func emit(out map[string]any) {
	raw, _ := json.MarshalIndent(out, "", "  ")
	fmt.Println(string(raw))
}
