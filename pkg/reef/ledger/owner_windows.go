//go:build windows

package ledger

import "os"

// FileOwner 在 Windows 上没有 POSIX 属主概念，恒返回 (-1, -1)。
//
// 调用方必须把 -1 当作「属主未知」：RewriteChain 在 uid < 0 时跳过 chown，
// 与 Unix 上「取不到 stat」的分支行为一致。
func FileOwner(fi os.FileInfo) (uid, gid int) {
	_ = fi
	return -1, -1
}
