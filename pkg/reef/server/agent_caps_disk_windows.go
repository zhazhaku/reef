//go:build windows

package server

// readDiskFreeGB 在 Windows 上不可用，恒返回 (0, false)。
//
// 理由：syscall.Statfs / Statfs_t 是 POSIX 专属，Windows 需要走
// GetDiskFreeSpaceEx（UTF-16 路径 + unsafe 指针转换），而 disk_free_gb
// 只是 caps 里给白板展示的一个可读字段（board.go: caps 注释），
// 缺少它不影响任何调度决策。为零收益的实现引入 unsafe 不值得。
//
// 调用方（agent_caps.go:50）用 ok 判断是否写入该字段，false 时会自动跳过。
func readDiskFreeGB() (int, bool) {
	return 0, false
}
