package agent

import (
	"context"
	"testing"
	"time"

	"github.com/zhazhaku/reef/pkg/bus"
	"github.com/zhazhaku/reef/pkg/config"
)

// TestHandleReasoningAddsThoughtKind verifies 方案 A: the generic (non-feishu,
// non-ui) reasoning path tags outbound messages with kind=thought.
func TestHandleReasoningAddsThoughtKind(t *testing.T) {
	cfg := &config.Config{
		Agents: config.AgentsConfig{
			Defaults: config.AgentDefaults{
				Workspace:         t.TempDir(),
				ModelName:         "test-model",
				MaxTokens:         4096,
				MaxToolIterations: 10,
			},
		},
	}
	msgBus := bus.NewMessageBus()
	al := NewAgentLoop(cfg, msgBus, &mockProvider{})

	done := make(chan bus.OutboundMessage, 1)
	go func() {
		select {
		case m := <-msgBus.OutboundChan():
			done <- m
		case <-time.After(3 * time.Second):
		}
	}()

	al.handleReasoning(context.Background(), "thinking", "telegram", "tg-1", "")

	select {
	case m := <-done:
		if m.Context.Raw["message_kind"] != "thought" {
			t.Fatalf("kind = %q, want thought", m.Context.Raw["message_kind"])
		}
		if m.Channel != "telegram" || m.ChatID != "tg-1" {
			t.Fatalf("channel/chat = %q/%q", m.Channel, m.ChatID)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for outbound message")
	}
}

// TestHandleReasoningUIChannel verifies 方案 B: the ui channel reasoning path
// carries kind=thought plus the session key.
func TestHandleReasoningUIChannel(t *testing.T) {
	cfg := &config.Config{
		Agents: config.AgentsConfig{
			Defaults: config.AgentDefaults{
				Workspace:         t.TempDir(),
				ModelName:         "test-model",
				MaxTokens:         4096,
				MaxToolIterations: 10,
			},
		},
	}
	msgBus := bus.NewMessageBus()
	al := NewAgentLoop(cfg, msgBus, &mockProvider{})

	done := make(chan bus.OutboundMessage, 1)
	go func() {
		select {
		case m := <-msgBus.OutboundChan():
			done <- m
		case <-time.After(3 * time.Second):
		}
	}()

	al.handleReasoning(context.Background(), "thinking", "ui", "ui_sess1", "sk_v1_deadbeef")

	select {
	case m := <-done:
		if m.Channel != "ui" || m.ChatID != "ui_sess1" {
			t.Fatalf("channel/chat = %q/%q", m.Channel, m.ChatID)
		}
		if m.Context.Raw["message_kind"] != "thought" {
			t.Fatalf("kind = %q, want thought", m.Context.Raw["message_kind"])
		}
		if m.SessionKey != "sk_v1_deadbeef" {
			t.Fatalf("sessionKey = %q, want sk_v1_deadbeef", m.SessionKey)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for ui reasoning message")
	}
}

// TestHandleReasoningFeishuUnchanged verifies the feishu path still uses
// publishThinkingCardUpdate (kind=thinking_card), not the generic thought path.
func TestHandleReasoningFeishuUnchanged(t *testing.T) {
	cfg := &config.Config{
		Agents: config.AgentsConfig{
			Defaults: config.AgentDefaults{
				Workspace:         t.TempDir(),
				ModelName:         "test-model",
				MaxTokens:         4096,
				MaxToolIterations: 10,
			},
		},
	}
	msgBus := bus.NewMessageBus()
	al := NewAgentLoop(cfg, msgBus, &mockProvider{})

	done := make(chan bus.OutboundMessage, 1)
	go func() {
		select {
		case m := <-msgBus.OutboundChan():
			done <- m
		case <-time.After(3 * time.Second):
		}
	}()

	// feishu requires a reasoning channel ID; without a manager the call is a
	// no-op (publishThinkingCardUpdate early-returns on nil channel manager),
	// so nothing should be published on the generic path.
	al.handleReasoning(context.Background(), "thinking", "feishu", "oc_chat", "")

	select {
	case m := <-done:
		if m.Context.Raw["message_kind"] == "thought" {
			t.Fatalf("feishu reasoning published generic thought kind: %+v", m)
		}
	case <-time.After(500 * time.Millisecond):
		// Expected: feishu path with no channel manager publishes nothing.
	}
}
