package gateway

import (
	"context"
	"fmt"

	"github.com/zhazhaku/reef/pkg/agent"
)

// agentInjector 把 *agent.AgentLoop 适配成 reefserver.AgentInjector。
//
// 存在的理由：pkg/reef/server 不能 import pkg/agent（agent 侧依赖 server，
// 反过来引就成环）。适配层放在 gateway —— 它本来就同时认识两边。
type agentInjector struct {
	al *agent.AgentLoop
}

func newAgentInjector(al *agent.AgentLoop) *agentInjector {
	return &agentInjector{al: al}
}

// InjectTurn 起一个 turn 并返回回复文本。
//
// 注意这里直接调 ProcessDirectWithChannel：与 cron 走同一条路径，
// 但 sessionKey 由调用方决定 —— cron 用一次性 key（失忆），
// 事件驱动用主会话 key（有上下文）。这是两件事的关键差别。
func (x *agentInjector) InjectTurn(ctx context.Context, content, sessionKey, channel, chatID, senderID string) (string, error) {
	if x == nil || x.al == nil {
		return "", fmt.Errorf("agent injector: agent loop is nil")
	}
	if chatID == "" {
		chatID = "direct"
	}
	if channel == "" {
		channel = "cli"
	}
	return x.al.ProcessDirectWithSender(ctx, content, sessionKey, channel, chatID, senderID)
}

// MainSessionKey 故意返回空串。
//
// 为什么不是 session.BuildMainSessionKey(agentID)：
//
//	代码里有两个不同的东西 ——
//	  Allocation.SessionKey     = BuildSessionKey(scope)         // 按 channel/chatID 算 → 真实会话
//	  Allocation.MainSessionKey = BuildOpaqueSessionKey(alias)   // 按 agentID 算   → system 消息的默认会话
//	而 resolveScopeKey 的逻辑是「传了 explicit key 就直接用它，否则按 scope 算」。
//	2026-11-25 实测：传 BuildMainSessionKey 的结果，注入落进了一个 674 B 的空会话
//	（scope 是 cli/direct:direct），而真实主会话 sk_v1_f2fb... 有 14.5 MB 历史 ——
//	等于每次唤醒都失忆，正是设计文档 §4.3 里批评 cron 的那个坑。
//
// 返回空串后，resolveScopeKey 走 routeSessionKey（按 channel/chatID 的 scope 算），
// 配合调用方传正确的 chat_id，才能命中真实会话。
func (x *agentInjector) MainSessionKey() string {
	return ""
}
