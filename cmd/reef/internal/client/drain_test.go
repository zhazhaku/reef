package client

import (
	"context"
	"testing"
	"time"

	"github.com/zhazhaku/reef/pkg/bus"
)

// mkOut 造一条最小的合法 outbound 消息（NormalizeOutboundMessage 会从
// Channel/ChatID 补齐 Context，从而通过 isZero 校验）。
func mkOut(i int) bus.OutboundMessage {
	return bus.OutboundMessage{
		Channel: "swarm",
		ChatID:  "reef-task",
		Content: "msg",
	}
}

// TestDrainOutboundPreventsBlocking 是本次「任务永不完成」故障的回归测试。
//
// 背景：client 模式下 outbound 无消费者，缓冲（64）填满后 publish 永久阻塞，
// turn 永不返回，TaskRunner 不写 task_completed。
// 实测故障：client 16:14 UTC 启动 → 16:40:24 第 64 格填满 → 之后所有任务卡死。
//
// 断言：起了 drain 之后，连发 200 条（远超 64）不应阻塞。
func TestDrainOutboundPreventsBlocking(t *testing.T) {
	mb := bus.NewMessageBus()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go drainOutbound(ctx, mb)

	const n = 200
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < n; i++ {
			if err := mb.PublishOutbound(ctx, mkOut(i)); err != nil {
				t.Errorf("publish %d: %v", i, err)
				return
			}
		}
	}()

	select {
	case <-done:
		// 通过：200 条全部发出，未被 64 缓冲卡住
	case <-time.After(5 * time.Second):
		t.Fatalf("PublishOutbound 阻塞：drain 未生效（%d 条中卡在第 64 条之后）", n)
	}
}

// TestPublishOutboundBlocksWithoutDrain 是反向验证：
// 不起 drain 时必须能复现「第 65 条永久阻塞」，否则说明假设错了，
// 上面那个测试也就失去意义（它可能只是恰好在缓冲未满时通过）。
func TestPublishOutboundBlocksWithoutDrain(t *testing.T) {
	mb := bus.NewMessageBus()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// defaultBusBufferSize = 64，前 64 条应全部成功
	for i := 0; i < 64; i++ {
		if err := mb.PublishOutbound(ctx, mkOut(i)); err != nil {
			t.Fatalf("第 %d 条就失败（缓冲应能容纳 64）：%v", i+1, err)
		}
	}

	// 第 65 条：无消费者 → 必然阻塞
	blocked := make(chan error, 1)
	go func() { blocked <- mb.PublishOutbound(ctx, mkOut(64)) }()

	select {
	case err := <-blocked:
		t.Fatalf("第 65 条没有阻塞（err=%v）—— 与「无消费者时写满即阻塞」的假设矛盾", err)
	case <-time.After(800 * time.Millisecond):
		cancel() // 预期阻塞，取消 ctx 解锁这条 goroutine
	}
}
