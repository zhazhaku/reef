// Reef - Ultra-lightweight personal AI agent

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/zhazhaku/reef/pkg/bus"
	"github.com/zhazhaku/reef/pkg/logger"
	"github.com/zhazhaku/reef/pkg/providers"
	"github.com/zhazhaku/reef/pkg/tools"
	"github.com/zhazhaku/reef/pkg/utils"
)

// metadataKeyTurnID is the outbound Context.Raw key carrying the originating
// turn id. The feishu channel uses it to bound progressive thinking-card
// increments to the turn that created the card (scheme B' cross-turn leakage
// fix): an increment from a different turn creates a fresh card instead of
// being patched into the previous turn's card.
const metadataKeyTurnID = "reef_turn_id"

// turnIDFromContext extracts the current turn id from ctx when available. The
// turn context carries the turnState (withTurnState), so the turn id is
// recoverable without changing call sites. Empty when unknown — callers treat
// it as an optional, best-effort field.
func turnIDFromContext(ctx context.Context) string {
	if ts := turnStateFromContext(ctx); ts != nil {
		return ts.turnID
	}
	return ""
}

func (al *AgentLoop) maybePublishError(ctx context.Context, channel, chatID, sessionKey string, err error) bool {
	if errors.Is(err, context.Canceled) {
		return false
	}
	// Do not surface raw error strings (which may embed inbound context) to
	// end users; send a short friendly notice instead.
	al.PublishResponseIfNeeded(ctx, channel, chatID, sessionKey, "刚才处理请求时出了点问题（网络或服务临时异常），请稍后重试或换个说法再发一次。", "")
	return true
}

func (al *AgentLoop) publishResponseOrError(
	ctx context.Context,
	channel, chatID, sessionKey string,
	response string,
	thought string,
	err error,
) {
	if err != nil {
		if !al.maybePublishError(ctx, channel, chatID, sessionKey, err) {
			// Turn was aborted (e.g. context.Canceled) without publishing
			// anything: still clean up the feishu thinking card so a stale card
			// cannot leak into the next turn.
			al.cleanupFeishuThinkingCard(channel, chatID, thought)
			return
		}
		response = ""
		thought = ""
	}
	al.PublishResponseIfNeeded(ctx, channel, chatID, sessionKey, response, thought)
	// Turn teardown: unconditionally force-clean the feishu thinking card for
	// this chatID, regardless of whether this turn consumed the card. This is
	// the scheme-B guard against cross-turn thinking card leakage.
	al.cleanupFeishuThinkingCard(channel, chatID, thought)
}

// cleanupFeishuThinkingCard publishes a thinking_final message for the feishu
// channel at turn end. The channel treats it as a forced, idempotent cleanup of
// the chatID's thinking card state: no card -> no-op; unconsumed stale card ->
// deleted. Non-feishu channels are untouched.
func (al *AgentLoop) cleanupFeishuThinkingCard(channel, chatID, thought string) {
	if channel != "feishu" {
		return
	}
	al.publishThinkingFinal(context.Background(), chatID, thought)
}

func (al *AgentLoop) PublishResponseIfNeeded(ctx context.Context, channel, chatID, sessionKey, response, thought string) {
	if response == "" {
		return
	}

	alreadySentToSameChat := false
	defaultAgent := al.GetRegistry().GetDefaultAgent()
	if defaultAgent != nil {
		if tool, ok := defaultAgent.Tools.Get("message"); ok {
			if mt, ok := tool.(*tools.MessageTool); ok {
				alreadySentToSameChat = mt.HasSentTo(sessionKey, channel, chatID)
			}
		}
	}

	if alreadySentToSameChat {
		logger.DebugCF(
			"agent",
			"Skipped outbound (message tool already sent to same chat)",
			map[string]any{"channel": channel, "chat_id": chatID},
		)
		return
	}

	// Guard against internal-context leakage: when a degraded LLM completion
	// echoes the inbound reply wrapper or tool-call text as its final answer
	// (observed after transient network failures / scheduled retries), strip
	// it here so end users never see raw [replied_message]/[current_message]
	// tags. When nothing meaningful remains we fall back to a friendly notice.
	if cleaned := sanitizeOutboundContent(response); cleaned != "" {
		response = cleaned
	} else if response != "" {
		response = "处理时遇到了一点问题，回复内容为空，请重试或换个说法再发一次。"
	}

	msg := bus.OutboundMessage{
		Context: bus.NewOutboundContext(channel, chatID, ""),
		Content: response,
		Thought: thought,
	}
	// Carry the originating turn id (scheme B') so the feishu channel can
	// associate the final reply with the turn's thinking card and keep the
	// "对话 → 思考卡 → 回复" timeline per turn. Best-effort: when the context
	// carries no turn id the field is simply omitted.
	if tid := turnIDFromContext(ctx); tid != "" {
		if msg.Context.Raw == nil {
			msg.Context.Raw = map[string]string{}
		}
		msg.Context.Raw[metadataKeyTurnID] = tid
	}
	if sessionKey != "" {
		msg.ContextUsage = computeContextUsage(al.agentForSession(sessionKey), sessionKey)
	}
	al.bus.PublishOutbound(ctx, msg)
	logger.InfoCF("agent", "Published outbound response",
		map[string]any{
			"channel":     channel,
			"chat_id":     chatID,
			"content_len": len(response),
		})
}

func (al *AgentLoop) targetReasoningChannelID(channelName string) (chatID string) {
	if al.channelManager == nil {
		return ""
	}
	if ch, ok := al.channelManager.GetChannel(channelName); ok {
		return ch.ReasoningChannelID()
	}
	return ""
}

func (al *AgentLoop) publishPicoReasoning(ctx context.Context, reasoningContent, chatID string) {
	if reasoningContent == "" || chatID == "" {
		return
	}

	if ctx.Err() != nil {
		return
	}

	pubCtx, pubCancel := context.WithTimeout(ctx, 5*time.Second)
	defer pubCancel()

	if err := al.bus.PublishOutbound(pubCtx, bus.OutboundMessage{
		Context: bus.InboundContext{
			Channel: "pico",
			ChatID:  chatID,
			Raw: map[string]string{
				metadataKeyMessageKind: messageKindThought,
			},
		},
		Content: reasoningContent,
	}); err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) ||
			errors.Is(err, bus.ErrBusClosed) {
			logger.DebugCF("agent", "Pico reasoning publish skipped (timeout/cancel)", map[string]any{
				"channel": "pico",
				"error":   err.Error(),
			})
		} else {
			logger.WarnCF("agent", "Failed to publish pico reasoning (best-effort)", map[string]any{
				"channel": "pico",
				"error":   err.Error(),
			})
		}
	}
}

func (al *AgentLoop) publishPicoToolCallInterim(
	ctx context.Context,
	ts *turnState,
	reasoningContent string,
	content string,
	toolCalls []providers.ToolCall,
) {
	if ts == nil || ts.chatID == "" || al == nil || al.bus == nil {
		return
	}

	if strings.TrimSpace(reasoningContent) != "" {
		pubCtx, pubCancel := context.WithTimeout(ctx, 3*time.Second)
		err := al.bus.PublishOutbound(
			pubCtx,
			outboundMessageForTurnWithKind(ts, reasoningContent, messageKindThought),
		)
		pubCancel()
		if err != nil && !errors.Is(err, context.DeadlineExceeded) &&
			!errors.Is(err, context.Canceled) &&
			!errors.Is(err, bus.ErrBusClosed) {
			logger.WarnCF("agent", "Failed to publish pico reasoning", map[string]any{
				"channel": ts.channel,
				"chat_id": ts.chatID,
				"error":   err.Error(),
			})
		}
	}

	if !ts.opts.AllowInterimPicoPublish {
		return
	}

	visibleToolCalls := utils.BuildVisibleToolCalls(
		toolCalls,
		al.cfg.Agents.Defaults.GetToolFeedbackMaxArgsLength(),
	)
	duplicateToolCallContent := len(visibleToolCalls) > 0 &&
		utils.ToolCallExplanationDuplicatesContent(content, toolCalls)

	if strings.TrimSpace(content) != "" && !duplicateToolCallContent {
		pubCtx, pubCancel := context.WithTimeout(ctx, 3*time.Second)
		err := al.bus.PublishOutbound(pubCtx, outboundMessageForTurn(ts, content))
		pubCancel()
		if err != nil && !errors.Is(err, context.DeadlineExceeded) &&
			!errors.Is(err, context.Canceled) &&
			!errors.Is(err, bus.ErrBusClosed) {
			logger.WarnCF("agent", "Failed to publish pico interim assistant content", map[string]any{
				"channel": ts.channel,
				"chat_id": ts.chatID,
				"error":   err.Error(),
			})
		}
	}

	if len(visibleToolCalls) == 0 {
		return
	}

	rawToolCalls, err := json.Marshal(visibleToolCalls)
	if err != nil {
		logger.WarnCF("agent", "Failed to serialize pico tool calls", map[string]any{
			"channel": ts.channel,
			"chat_id": ts.chatID,
			"error":   err.Error(),
		})
		return
	}

	msg := outboundMessageForTurnWithKind(ts, "", messageKindToolCalls)
	if msg.Context.Raw == nil {
		msg.Context.Raw = map[string]string{}
	}
	msg.Context.Raw[metadataKeyToolCalls] = string(rawToolCalls)

	pubCtx, pubCancel := context.WithTimeout(ctx, 3*time.Second)
	err = al.bus.PublishOutbound(pubCtx, msg)
	pubCancel()
	if err != nil && !errors.Is(err, context.DeadlineExceeded) &&
		!errors.Is(err, context.Canceled) &&
		!errors.Is(err, bus.ErrBusClosed) {
		logger.WarnCF("agent", "Failed to publish pico tool calls", map[string]any{
			"channel": ts.channel,
			"chat_id": ts.chatID,
			"error":   err.Error(),
		})
	}
}

func (al *AgentLoop) handleReasoning(
	ctx context.Context,
	reasoningContent, channelName, channelID, sessionKey string,
) {
	if reasoningContent == "" || channelName == "" || channelID == "" {
		return
	}

	// For feishu channel: publish as thinking_card so the channel can
	// progressively update a dedicated thinking card (PatchMessage).
	if channelName == "feishu" {
		al.publishThinkingCardUpdate(ctx, reasoningContent, channelID)
		return
	}

	// UI channel: publish a kind-tagged reasoning message so the UI bridge can
	// forward it as an agent_thought SSE event. The session key is attached
	// when known so the bridge can correlate the step with a UI session.
	if channelName == "ui" {
		al.publishUIReasoning(ctx, reasoningContent, channelID, sessionKey)
		return
	}

	// Check context cancellation before attempting to publish.
	if ctx.Err() != nil {
		return
	}

	// Kind-tag the reasoning message so observers (e.g. the UI bridge) can
	// distinguish thought content from the final response (U1 方案 A).
	msg := bus.OutboundMessage{
		Context: bus.NewOutboundContext(channelName, channelID, ""),
		Content: reasoningContent,
	}
	if msg.Context.Raw == nil {
		msg.Context.Raw = make(map[string]string, 1)
	}
	msg.Context.Raw[metadataKeyMessageKind] = messageKindThought

	pubCtx, pubCancel := context.WithTimeout(ctx, 5*time.Second)
	defer pubCancel()

	if err := al.bus.PublishOutbound(pubCtx, msg); err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) ||
			errors.Is(err, bus.ErrBusClosed) {
			logger.DebugCF("agent", "Reasoning publish skipped (timeout/cancel)", map[string]any{
				"channel": channelName,
				"error":   err.Error(),
			})
		} else {
			logger.WarnCF("agent", "Failed to publish reasoning (best-effort)", map[string]any{
				"channel": channelName,
				"error":   err.Error(),
			})
		}
	}
}

// publishUIReasoning publishes a kind-tagged reasoning message for the UI
// channel so the UI bridge can forward it as an agent_thought SSE event. The
// session key is attached when known so the bridge can correlate the step with
// a UI session (U1 方案 B).
func (al *AgentLoop) publishUIReasoning(ctx context.Context, reasoningContent, chatID, sessionKey string) {
	if reasoningContent == "" || chatID == "" {
		return
	}

	if ctx.Err() != nil {
		return
	}

	msg := bus.OutboundMessage{
		Channel: "ui",
		ChatID:  chatID,
		Context: bus.InboundContext{
			Channel: "ui",
			ChatID:  chatID,
			Raw: map[string]string{
				metadataKeyMessageKind: messageKindThought,
			},
		},
		SessionKey: sessionKey,
		Content:    reasoningContent,
	}

	pubCtx, pubCancel := context.WithTimeout(ctx, 5*time.Second)
	defer pubCancel()

	if err := al.bus.PublishOutbound(pubCtx, msg); err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) ||
			errors.Is(err, bus.ErrBusClosed) {
			logger.DebugCF("agent", "UI reasoning publish skipped (timeout/cancel)", map[string]any{
				"channel": "ui",
				"error":   err.Error(),
			})
		} else {
			logger.WarnCF("agent", "Failed to publish UI reasoning (best-effort)", map[string]any{
				"channel": "ui",
				"error":   err.Error(),
			})
		}
	}
}

// publishUIToolCalls publishes a structured tool_calls message (VisibleToolCall
// JSON) for the UI channel so the UI bridge can emit agent_tool_call steps.
// tool_feedback for UI is already published on the generic turn path with kind
// "tool_feedback"; this function closes the gap for the structured tool-call
// payload (阶段 B B1 结构化补齐).
func (al *AgentLoop) publishUIToolCalls(
	ctx context.Context,
	ts *turnState,
	toolCalls []providers.ToolCall,
) {
	if ts == nil || ts.chatID == "" || al == nil || al.bus == nil || len(toolCalls) == 0 {
		return
	}

	visibleToolCalls := utils.BuildVisibleToolCalls(
		toolCalls,
		al.cfg.Agents.Defaults.GetToolFeedbackMaxArgsLength(),
	)
	if len(visibleToolCalls) == 0 {
		return
	}

	rawToolCalls, err := json.Marshal(visibleToolCalls)
	if err != nil {
		logger.WarnCF("agent", "Failed to serialize UI tool calls", map[string]any{
			"channel": ts.channel,
			"chat_id": ts.chatID,
			"error":   err.Error(),
		})
		return
	}

	msg := outboundMessageForTurnWithKind(ts, "", messageKindToolCalls)
	if msg.Context.Raw == nil {
		msg.Context.Raw = map[string]string{}
	}
	msg.Context.Raw[metadataKeyToolCalls] = string(rawToolCalls)

	pubCtx, pubCancel := context.WithTimeout(ctx, 3*time.Second)
	defer pubCancel()

	if err := al.bus.PublishOutbound(pubCtx, msg); err != nil &&
		!errors.Is(err, context.DeadlineExceeded) &&
		!errors.Is(err, context.Canceled) &&
		!errors.Is(err, bus.ErrBusClosed) {
		logger.WarnCF("agent", "Failed to publish UI tool calls", map[string]any{
			"channel": ts.channel,
			"chat_id": ts.chatID,
			"error":   err.Error(),
		})
	}
}

// publishThinkingCardUpdate sends a thinking-card update message for the
// feishu channel.  The channel maintains a per-chat thinking card that is
// created on first message and patched on subsequent messages.
func (al *AgentLoop) publishThinkingCardUpdate(ctx context.Context, reasoningContent, chatID string) {
	if ctx.Err() != nil {
		return
	}

	pubCtx, pubCancel := context.WithTimeout(ctx, 5*time.Second)
	defer pubCancel()

	raw := map[string]string{
		metadataKeyMessageKind: messageKindThinkingCard,
	}
	// Carry the originating turn id (scheme B'): the feishu channel bounds the
	// thinking card to the turn that created it, so a stale card from a
	// previous turn is never patched by the next turn's increments.
	if tid := turnIDFromContext(ctx); tid != "" {
		raw[metadataKeyTurnID] = tid
	}

	if err := al.bus.PublishOutbound(pubCtx, bus.OutboundMessage{
		Context: bus.InboundContext{
			Channel: "feishu",
			ChatID:  chatID,
			Raw:     raw,
		},
		Content: reasoningContent,
	}); err != nil {
		if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) &&
			!errors.Is(err, bus.ErrBusClosed) {
			logger.WarnCF("agent", "Failed to publish thinking card update", map[string]any{
				"error": err.Error(),
			})
		}
	}
}

// publishThinkingFinal sends a thinking_final message to the feishu channel
// so it can replace the progressive thinking card with the final answer.
func (al *AgentLoop) publishThinkingFinal(ctx context.Context, chatID, reasoningSummary string) {
	if chatID == "" {
		return
	}
	pubCtx, pubCancel := context.WithTimeout(ctx, 5*time.Second)
	defer pubCancel()

	if err := al.bus.PublishOutbound(pubCtx, bus.OutboundMessage{
		Context: bus.InboundContext{
			Channel: "feishu",
			ChatID:  chatID,
			Raw: map[string]string{
				metadataKeyMessageKind: messageKindThinkingFinal,
			},
		},
		Content: reasoningSummary,
	}); err != nil {
		if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) &&
			!errors.Is(err, bus.ErrBusClosed) {
			logger.WarnCF("agent", "Failed to publish thinking final", map[string]any{
				"error": err.Error(),
			})
		}
	}
}
