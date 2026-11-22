// Package ui implements the in-process UI channel. The UI channel is the
// session entry point for the browser dashboard: each UI chat session is
// addressed by a session id (ChatID) and turns are self-produced/self-consumed
// through the MessageBus exactly like the swarm channel model — a message sent
// from the UI is published as an inbound turn, and the agent reply flows back
// through Send().
package ui

import (
	"context"
	"log/slog"
	"sync"

	"github.com/zhazhaku/reef/pkg/bus"
	"github.com/zhazhaku/reef/pkg/channels"
	"github.com/zhazhaku/reef/pkg/config"
)

const channelName = "ui"

// defaultSenderID is the canonical sender for UI sessions (single user for
// now; the field is reserved for multi-user support later).
const defaultSenderID = "ui-user"

// UIChannel bridges the MessageBus with UI chat sessions.
type UIChannel struct {
	*channels.BaseChannel
	bc     *config.Channel
	msgBus *bus.MessageBus
	logger *slog.Logger

	mu       sync.RWMutex
	chatLogs map[string][]string // chatID -> outbound message contents (echo)

	// sessionKeys maps a UI session id (ChatID) to its canonical opaque
	// session key (sk_v1_<sha256>). It is populated when a session is created
	// via the sessions API (RegisterSession) so that SendInbound can hand the
	// exact key to the agent routing layer; the agent's resolveScopeKey adopts
	// it because sk_v1_ keys are explicit session keys (P1-4 fix).
	sessionKeys map[string]string

	ctx    context.Context
	cancel context.CancelFunc
}

// NewUIChannel creates a new UI channel.
func NewUIChannel(bc *config.Channel, cfg *config.UISettings, msgBus *bus.MessageBus) (*UIChannel, error) {
	base := channels.NewBaseChannel(
		channelName,
		cfg,
		msgBus,
		bc.AllowFrom,
	)
	ch := &UIChannel{
		BaseChannel: base,
		bc:          bc,
		msgBus:      msgBus,
		logger:      slog.Default(),
		chatLogs:    make(map[string][]string),
		sessionKeys: make(map[string]string),
	}
	ch.SetOwner(ch)
	return ch, nil
}

// Start implements channels.Channel. The UI channel has no upstream platform
// connection to dial; it only flips the running flag so the Manager can route
// inbound/outbound messages through it.
func (c *UIChannel) Start(ctx context.Context) error {
	c.ctx, c.cancel = context.WithCancel(ctx)
	c.SetRunning(true)
	c.logger.Info("ui channel started")
	return nil
}

// Stop implements channels.Channel.
func (c *UIChannel) Stop(ctx context.Context) error {
	c.SetRunning(false)
	if c.cancel != nil {
		c.cancel()
	}
	c.logger.Info("ui channel stopped")
	return nil
}

// Send implements channels.Channel — receives outbound messages from the
// agent and records them in the session message log. The HTTP layer reads the
// log to render chatroom messages; a ChatStore-backed implementation may
// replace this echo map in a later phase.
func (c *UIChannel) Send(ctx context.Context, msg bus.OutboundMessage) ([]string, error) {
	if !c.IsRunning() {
		return nil, channels.ErrNotRunning
	}
	if msg.Context.Channel != channelName {
		return nil, nil
	}
	chatID := msg.Context.ChatID
	if chatID == "" {
		chatID = msg.ChatID
	}
	if chatID == "" {
		return nil, nil
	}

	content := msg.Content
	if msg.Thought != "" && content == "" {
		content = msg.Thought
	}

	c.mu.Lock()
	c.chatLogs[chatID] = append(c.chatLogs[chatID], content)
	c.mu.Unlock()

	return []string{chatID}, nil
}

// Messages returns the recorded outbound messages for a session.
func (c *UIChannel) Messages(chatID string) []string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]string, len(c.chatLogs[chatID]))
	copy(out, c.chatLogs[chatID])
	return out
}

// RegisterSession records the canonical session key for a UI session id. The
// sessions API calls this after creating a session so that subsequent inbound
// turns carry the exact sk_v1_<sha256> key to the agent router (P1-4 fix).
func (c *UIChannel) RegisterSession(chatID, sessionKey string) {
	if chatID == "" || sessionKey == "" {
		return
	}
	c.mu.Lock()
	c.sessionKeys[chatID] = sessionKey
	c.mu.Unlock()
}

// SessionKey returns the registered canonical session key for a UI session id.
func (c *UIChannel) SessionKey(chatID string) string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.sessionKeys[chatID]
}

// SendInbound publishes a UI chat message as an inbound turn. chatID is the UI
// session id; raw carries the UI session and (optionally) the reef task id.
// When the session was registered with a canonical sk_v1_ key, that key is
// used verbatim so the agent routes under the exact key the sessions API
// returned (resolveScopeKey honors explicit sk_v1_ keys). Otherwise the legacy
// "ui:<chatID>" marker is used and the agent derives the key from scope.
func (c *UIChannel) SendInbound(ctx context.Context, chatID, content string, reefTaskID string) error {
	if !c.IsRunning() {
		return channels.ErrNotRunning
	}
	if chatID == "" {
		return channels.ErrSendFailed
	}

	sessionKey := c.SessionKey(chatID)
	if sessionKey == "" {
		// No registered key: fall back to the legacy marker so existing
		// behaviour (agent-side scope derivation) is preserved.
		sessionKey = "ui:" + chatID
	}

	inboundCtx := bus.InboundContext{
		Channel:  channelName,
		ChatID:   chatID,
		ChatType: "direct",
		SenderID: defaultSenderID,
		Raw: map[string]string{
			"ui_session": chatID,
		},
	}
	if reefTaskID != "" {
		inboundCtx.Raw["reef_task_id"] = reefTaskID
	}

	inboundMsg := bus.InboundMessage{
		Context:    inboundCtx,
		Content:    content,
		Channel:    channelName,
		SenderID:   defaultSenderID,
		ChatID:     chatID,
		SessionKey: sessionKey,
	}
	inboundMsg = bus.NormalizeInboundMessage(inboundMsg)

	return c.msgBus.PublishInbound(ctx, inboundMsg)
}

// SendMedia is not implemented by the UI channel (browser sessions render
// media through the dashboard, not through the channel).
func (c *UIChannel) SendMedia(ctx context.Context, msg bus.OutboundMediaMessage) ([]string, error) {
	return nil, nil
}
