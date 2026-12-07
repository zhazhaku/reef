//go:build !windows

package server

import (
	"os"
	"syscall"
)

// readDiskFreeGB 取当前工作目录所在文件系统的可用空间。
// 当前目录就是 server 的工作区 —— 「这块盘还剩多少」比「根分区还剩多少」更有意义。
//
// 平台相关：Unix 用 syscall.Statfs 取 Bavail * Bsize；
// Windows 上没有 Statfs，见 agent_caps_disk_windows.go。
func readDiskFreeGB() (int, bool) {
	wd, err := os.Getwd()
	if err != nil {
		return 0, false
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(wd, &st); err != nil {
		return 0, false
	}
	free := st.Bavail * uint64(st.Bsize)
	return int(free / (1024 * 1024 * 1024)), true
}
