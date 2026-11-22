package ui

import (
	"context"
	"testing"
	"time"

	"github.com/zhazhaku/reef/pkg/bus"
	"github.com/zhazhaku/reef/pkg/config"
)

func newTestUIChannel(t *testing.T) (*UIChannel, *bus.MessageBus) {
	t.Helper()
	mb := bus.NewMessageBus()
	bc := &config.Channel{Type: config.ChannelUI, AllowFrom: []string{"*"}}
	ch, err := NewUIChannel(bc, &config.UISettings{Enabled: true}, mb)
	if err != nil {
		t.Fatalf("NewUIChannel: %v", err)
	}
	return ch, mb
}

func TestUIChannelStartStop(t *testing.T) {
	ch, _ := newTestUIChannel(t)
	if ch.IsRunning() {
		t.Fatal("expected not running before Start")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := ch.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !ch.IsRunning() {
		t.Fatal("expected running after Start")
	}
	if err := ch.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if ch.IsRunning() {
		t.Fatal("expected not running after Stop")
	}
}

func TestUIChannelName(t *testing.T) {
	ch, _ := newTestUIChannel(t)
	if ch.Name() != "ui" {
		t.Fatalf("Name() = %q, want ui", ch.Name())
	}
}

func TestUIChannelSendInboundPublishes(t *testing.T) {
	ch, mb := newTestUIChannel(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := ch.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Subscribe to inbound before sending.
	inbound := mb.InboundChan()

	if err := ch.SendInbound(ctx, "ui_test_abc", "hello", ""); err != nil {
		t.Fatalf("SendInbound: %v", err)
	}

	select {
	case msg := <-inbound:
		if msg.Context.Channel != "ui" {
			t.Errorf("Channel = %q, want ui", msg.Context.Channel)
		}
		if msg.Context.ChatID != "ui_test_abc" {
			t.Errorf("ChatID = %q, want ui_test_abc", msg.Context.ChatID)
		}
		if msg.Context.ChatType != "direct" {
			t.Errorf("ChatType = %q, want direct", msg.Context.ChatType)
		}
		if msg.Context.SenderID != "ui-user" {
			t.Errorf("SenderID = %q, want ui-user", msg.Context.SenderID)
		}
		if msg.Context.Raw["ui_session"] != "ui_test_abc" {
			t.Errorf("Raw[ui_session] = %q, want ui_test_abc", msg.Context.Raw["ui_session"])
		}
		if msg.Content != "hello" {
			t.Errorf("Content = %q, want hello", msg.Content)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for inbound message")
	}
}

func TestUIChannelSendRecordsLog(t *testing.T) {
	ch, _ := newTestUIChannel(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := ch.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	msg := bus.OutboundMessage{
		Channel: "ui",
		ChatID:  "ui_sess_1",
		Context: bus.InboundContext{Channel: "ui", ChatID: "ui_sess_1"},
		Content: "agent reply",
	}
	ids, err := ch.Send(ctx, msg)
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if len(ids) != 1 || ids[0] != "ui_sess_1" {
		t.Fatalf("Send ids = %v, want [ui_sess_1]", ids)
	}
	logs := ch.Messages("ui_sess_1")
	if len(logs) != 1 || logs[0] != "agent reply" {
		t.Fatalf("Messages = %v, want [agent reply]", logs)
	}
}

func TestUIChannelSendIgnoresOtherChannel(t *testing.T) {
	ch, _ := newTestUIChannel(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := ch.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	msg := bus.OutboundMessage{
		Channel: "feishu",
		ChatID:  "oc_123",
		Context: bus.InboundContext{Channel: "feishu", ChatID: "oc_123"},
		Content: "x",
	}
	ids, err := ch.Send(ctx, msg)
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if len(ids) != 0 {
		t.Fatalf("expected no ids for other channel, got %v", ids)
	}
}

// TestUIChannelRegisterSessionKey verifies that after a session key is
// registered (P1-4 fix), SendInbound carries the exact sk_v1_ key so the
// agent router adopts it as an explicit session key.
func TestUIChannelRegisterSessionKey(t *testing.T) {
	ch, mb := newTestUIChannel(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := ch.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	sk := "sk_v1_abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890"
	ch.RegisterSession("ui_abc", sk)
	if got := ch.SessionKey("ui_abc"); got != sk {
		t.Fatalf("SessionKey = %q, want %q", got, sk)
	}

	inbound := mb.InboundChan()
	if err := ch.SendInbound(ctx, "ui_abc", "hello", ""); err != nil {
		t.Fatalf("SendInbound: %v", err)
	}

	select {
	case msg := <-inbound:
		if msg.SessionKey != sk {
			t.Errorf("SessionKey = %q, want %q", msg.SessionKey, sk)
		}
		if msg.Channel != "ui" || msg.ChatID != "ui_abc" {
			t.Errorf("channel/chatID mismatch: %q/%q", msg.Channel, msg.ChatID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for inbound message")
	}
}

// TestUIChannelSessionKeyFallback verifies the legacy "ui:" marker is used
// when no canonical key has been registered (agent derives scope).
func TestUIChannelSessionKeyFallback(t *testing.T) {
	ch, mb := newTestUIChannel(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := ch.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	inbound := mb.InboundChan()
	if err := ch.SendInbound(ctx, "ui_nokey", "hello", ""); err != nil {
		t.Fatalf("SendInbound: %v", err)
	}

	select {
	case msg := <-inbound:
		if msg.SessionKey != "ui:ui_nokey" {
			t.Errorf("SessionKey = %q, want ui:ui_nokey fallback", msg.SessionKey)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for inbound message")
	}
}
