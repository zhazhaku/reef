package gateway

// 通知投递器：把 server 的通知请求接到 channels.Manager 上。
//
// 为什么不直接在 server 里调飞书 API：
//   app_secret 只活在 gateway 的配置加载路径里，server 拿不到也不该拿到 ——
//   在 server 里复制一套鉴权，等于把凭据面扩大一倍。
//   channels.Manager 已经持有所有已启用的 channel，走它就是唯一的凭据入口。

import (
	"context"
	"fmt"

	"github.com/zhazhaku/reef/pkg/channels"
	reefserver "github.com/zhazhaku/reef/pkg/reef/server"
)

type agentNotifier struct {
	mgr *channels.Manager
}

var _ reefserver.Notifier = (*agentNotifier)(nil)

func newAgentNotifier(mgr *channels.Manager) *agentNotifier {
	return &agentNotifier{mgr: mgr}
}

// Notify 把 text 投递到 channel/chatID。
//
// 注意它不写账本：通知是「投递」不是「状态」，没有 handler 依赖它。
// 跨重启的幂等由调用方（watcher 的 state.json）负责。
func (n *agentNotifier) Notify(ctx context.Context, channel, chatID, text string) error {
	if n == nil || n.mgr == nil {
		return fmt.Errorf("agent notifier: channel manager is nil")
	}
	if err := n.mgr.SendToChannel(ctx, channel, chatID, text); err != nil {
		return fmt.Errorf("agent notifier: send to %s/%s: %w", channel, chatID, err)
	}
	return nil
}
