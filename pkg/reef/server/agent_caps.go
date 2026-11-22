package server

// Agent 能力实测。
//
// 为什么必须实测而不是读配置：如果小蓝声称自己有 blender 但 Pi 上没装，
// 注册表就是假信息，调度（下一轮）会把 Blender 任务派给一台 1 GB 内存的 Pi。
// 配置里只放名字和地址；「有什么能力」只能由机器自己回答。
//
// 铁律：只用 exec.LookPath 判断存在性，绝不跑 `blender --version` 这类命令 ——
// Blender 冷启动 3 秒，三个 agent 每次重启都要卡 3 秒不可接受。

import (
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

// Caps 是启动时实测出来的能力。
type Caps struct {
	Tools     []string       // 真实存在的可执行工具（12 个候选里命中的）
	Resources map[string]any // nproc / mem_mb / disk_free_gb / go_version / os / arch
}

// agentSkillCandidates 是能力探测的候选清单。
// 顺序固定：staticHash 会对它排序，但固定顺序让日志更可读。
var agentSkillCandidates = []string{
	"go", "python3", "git", "bash", "blender", "godot",
	"jq", "curl", "ffmpeg", "docker", "adb", "sshpass",
}

// collectCaps 实测本机能力。永不 panic、永不阻塞在慢命令上。
func collectCaps() Caps {
	c := Caps{Resources: map[string]any{}}

	for _, tool := range agentSkillCandidates {
		if _, err := exec.LookPath(tool); err == nil {
			c.Tools = append(c.Tools, tool)
		}
	}

	c.Resources["nproc"] = runtime.NumCPU()
	c.Resources["os"] = runtime.GOOS
	c.Resources["arch"] = runtime.GOARCH
	if mb, ok := readMemTotalMB(); ok {
		c.Resources["mem_mb"] = mb
	}
	if gb, ok := readDiskFreeGB(); ok {
		c.Resources["disk_free_gb"] = gb
	}
	if v, ok := goVersionLine(); ok {
		c.Resources["go_version"] = v
	}
	return c
}

// readMemTotalMB 读 /proc/meminfo 的 MemTotal（kB → MB）。
func readMemTotalMB() (int, bool) {
	raw, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if !strings.HasPrefix(line, "MemTotal:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return 0, false
		}
		kb, err := strconv.Atoi(fields[1])
		if err != nil {
			return 0, false
		}
		return kb / 1024, true
	}
	return 0, false
}

// readDiskFreeGB 取当前工作目录所在文件系统的可用空间。
// 当前目录就是 server 的工作区 —— 「这块盘还剩多少」比「根分区还剩多少」更有意义。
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

// goVersionLine 取 `go version` 首行。只有 go 在 PATH 里才跑 ——
// 这条命令是毫秒级的，与 blender/godot 的冷启动完全不是一个量级。
func goVersionLine() (string, bool) {
	if _, err := exec.LookPath("go"); err != nil {
		return "", false
	}
	out, err := exec.Command("go", "version").Output()
	if err != nil {
		return "", false
	}
	line := strings.TrimSpace(string(out))
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = line[:i]
	}
	if line == "" {
		return "", false
	}
	return line, true
}
