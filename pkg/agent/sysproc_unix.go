//go:build !windows

package agent

import (
	"os/exec"
	"syscall"
)

// detachFromParent 让 client 子进程脱离父进程会话，
// 避免 supervisor 退出时把子进程一起带走。
//
// 平台相关：Setsid 是 POSIX 专属，Windows 上 SysProcAttr 没有这个字段
// （见 detach_unix_windows.go 里的 no-op 版本）。
func detachFromParent(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}
