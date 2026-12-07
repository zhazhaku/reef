//go:build windows

package agent

import "os/exec"

// detachFromParent 在 Windows 上是 no-op。
//
// 理由：Windows 的 syscall.SysProcAttr 没有 Setsid 字段。
// 需要真正脱离的话应设 CreationFlags（CREATE_NEW_PROCESS_GROUP /
// CREATE_BREAKAWAY_FROM_JOB），但 client 进程在 Windows 上本就随
// supervisor 生命周期管理，脱离并非必需 —— 与 pkg/tools 的
// sysproc_windows.go 保持同一取舍。
func detachFromParent(cmd *exec.Cmd) {
	_ = cmd
}
