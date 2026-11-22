package bus

import (
	"context"
	"testing"
	"time"
)

func TestOutboundTapMirror(t *testing.T) {
	mb := NewMessageBus()
	tap := make(chan OutboundMessage, 16)
	mb.SetOutboundTap(tap)

	msg := OutboundMessage{
		Channel: "ui",
		ChatID:  "ui_sess1",
		Context: InboundContext{Channel: "ui", ChatID: "ui_sess1", Raw: map[string]string{"message_kind": "thought"}},
		Content: "thinking",
	}
	if err := mb.PublishOutbound(context.Background(), msg); err != nil {
		t.Fatalf("publish: %v", err)
	}

	// The tap must receive the mirrored message.
	select {
	case got := <-tap:
		if got.Channel != "ui" || got.ChatID != "ui_sess1" {
			t.Fatalf("tap message = %+v", got)
		}
		if got.Context.Raw["message_kind"] != "thought" {
			t.Fatalf("tap kind = %q", got.Context.Raw["message_kind"])
		}
	case <-time.After(2 * time.Second):
		t.Fatal("tap did not receive mirrored outbound message")
	}

	// The main outbound channel still receives the message (channel dispatcher
	// is the primary consumer).
	select {
	case got := <-mb.OutboundChan():
		if got.ChatID != "ui_sess1" {
			t.Fatalf("main channel message = %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("main outbound channel did not receive message")
	}

	// Unregister: no more mirroring.
	mb.SetOutboundTap(nil)
	_ = mb.PublishOutbound(context.Background(), msg)
	select {
	case got := <-tap:
		t.Fatalf("unexpected tap message after unregister: %+v", got)
	case <-time.After(150 * time.Millisecond):
		// Expected: no mirror after unregister.
	}
}
