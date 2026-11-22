// Command lht-bootstrap: create an LHT task on disk for E2E verification.
// It only creates the goal (GROUNDING) and persists it, then exits.
// The running reef server will pick it up via Recover() after restart.
package main

import (
	"fmt"
	"os"
	"time"

	"github.com/zhazhaku/reef/pkg/reef/lht"
)

// logNotifier implements lht.Notifier by printing to stdout.
type logNotifier struct{}

func (logNotifier) Send(channel, chatID, text string) {
	fmt.Printf("[notify %s/%s] %s\n", channel, chatID, text)
}

func main() {
	storePath := "/root/reef_server/.reef/workspace/longhorizon"
	store := lht.NewStore(storePath)
	engine := lht.NewEngine(lht.DefaultConfig(), store, logNotifier{})

	title := "LHT 端到端验证任务"
	scope := "在 /root/reef_server/.reef/workspace/picoclaw 项目中新增端到端验证探针：创建 pkg/reef/lht/testdata/e2e_probe.go，包含 Add(a, b int) int 函数与 TestAdd 单元测试，运行 go test ./pkg/reef/lht/testdata/ 全部通过，输出验证结果到 artifacts/。验收标准：文件存在且 go test 通过。"
	channel := "feishu"
	chatID := "oc_64e1c09c5bb2e6eaf7f18baf7d2f4459"

	goal, err := engine.NewGoal(title, scope, channel, chatID)
	if err != nil {
		fmt.Printf("NewGoal error: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("goal created: %s state=%s\n", goal.GoalID, goal.State)

	// Ensure persistence flush, then shutdown cleanly (task stays GROUNDING on disk).
	time.Sleep(2 * time.Second)
	engine.Shutdown()
	fmt.Println("done")
}
