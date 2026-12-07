//go:build !windows

package ledger

import (
	"os"
	"syscall"
)

// FileOwner 返回文件属主的 POSIX uid/gid；取不到时返回 (-1, -1)。
//
// 存在的理由：RewriteChain 通常在 root 下执行，而它创建的新分片属主是
// 当前进程用户。rename 之后分片会变成 root:root，而 board 服务以
// User=ubuntu 运行，下一次 Append 打开当天文件直接 permission denied，
// board 起不来、systemd 每 5 秒重启一次（2026-12-01 实测 NRestarts=197）。
//
// 单独抽成带 build tag 的文件，是为了让 Windows 目标也能编译：
// syscall.Stat_t 在 Windows 上不存在（见 owner_windows.go）。
func FileOwner(fi os.FileInfo) (uid, gid int) {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return int(st.Uid), int(st.Gid)
	}
	return -1, -1
}
