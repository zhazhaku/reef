package agent

import (
	"context"
	"testing"
	"time"

	"github.com/zhazhaku/reef/pkg/bus"
	"github.com/zhazhaku/reef/pkg/config"
)

// newTurnCleanupTestAgent builds a minimal AgentLoop for turn-teardown tests.
func newTurnCleanupTestAgent(t *testing.T) (*AgentLoop, *bus.MessageBus) {
	t.Helper()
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
	return al, msgBus
}

func drainOutbound(t *testing.T, msgBus *bus.MessageBus, n int) []bus.OutboundMessage {
	t.Helper()
	msgs := make([]bus.OutboundMessage, 0, n)
	for i := 0; i < n; i++ {
		select {
		case m := <-msgBus.OutboundChan():
			msgs = append(msgs, m)
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for outbound message %d/%d", i+1, n)
		}
	}
	return msgs
}

// TestPublishResponseOrErrorFeishuTurnEndCleanup verifies scheme B: a normal
// feishu turn publishes the final response followed by a thinking_final
// cleanup message.
func TestPublishResponseOrErrorFeishuTurnEndCleanup(t *testing.T) {
	al, msgBus := newTurnCleanupTestAgent(t)

	al.publishResponseOrError(context.Background(), "feishu", "oc_chat1", "", "answer", "thinking", nil)

	msgs := drainOutbound(t, msgBus, 2)
	var sawResponse, sawFinal bool
	for _, m := range msgs {
		switch m.Context.Raw["message_kind"] {
		case "thinking_final":
			sawFinal = true
			if m.Channel != "feishu" || m.ChatID != "oc_chat1" {
				t.Fatalf("thinking_final channel/chat = %q/%q", m.Channel, m.ChatID)
			}
		case "":
			if m.Channel == "feishu" && m.Content == "answer" {
				sawResponse = true
			}
		}
	}
	if !sawResponse {
		t.Fatal("final response not published")
	}
	if !sawFinal {
		t.Fatalf("thinking_final cleanup missing, got %+v", msgs)
	}
}

// TestPublishResponseOrErrorFeishuCanceledTurnStillCleanup verifies the
// abort path (context.Canceled) still emits the thinking_final cleanup.
func TestPublishResponseOrErrorFeishuCanceledTurnStillCleanup(t *testing.T) {
	al, msgBus := newTurnCleanupTestAgent(t)

	al.publishResponseOrError(context.Background(), "feishu", "oc_chat2", "", "unused", "thinking", context.Canceled)

	msgs := drainOutbound(t, msgBus, 1)
	if msgs[0].Context.Raw["message_kind"] != "thinking_final" {
		t.Fatalf("kind = %q, want thinking_final", msgs[0].Context.Raw["message_kind"])
	}
	if msgs[0].Channel != "feishu" || msgs[0].ChatID != "oc_chat2" {
		t.Fatalf("channel/chat = %q/%q", msgs[0].Channel, msgs[0].ChatID)
	}
}

// TestPublishResponseOrErrorFeishuEmptyResponseCleanup covers the core leak
// scenario: the turn produced no final response (e.g. interrupted turn), so
// nothing consumed the thinking card. The cleanup must still fire.
func TestPublishResponseOrErrorFeishuEmptyResponseCleanup(t *testing.T) {
	al, msgBus := newTurnCleanupTestAgent(t)

	al.publishResponseOrError(context.Background(), "feishu", "oc_chat3", "", "", "", nil)

	msgs := drainOutbound(t, msgBus, 1)
	if msgs[0].Context.Raw["message_kind"] != "thinking_final" {
		t.Fatalf("kind = %q, want thinking_final", msgs[0].Context.Raw["message_kind"])
	}
}

// TestPublishResponseOrErrorNonFeishuNoCleanup verifies non-feishu channels
// (telegram etc.) are untouched by the feishu cleanup path.
func TestPublishResponseOrErrorNonFeishuNoCleanup(t *testing.T) {
	al, msgBus := newTurnCleanupTestAgent(t)

	al.publishResponseOrError(context.Background(), "telegram", "tg-1", "", "answer", "", nil)

	msgs := drainOutbound(t, msgBus, 1)
	if msgs[0].Context.Raw["message_kind"] == "thinking_final" {
		t.Fatalf("unexpected thinking_final for non-feishu channel: %+v", msgs[0])
	}
	select {
	case m := <-msgBus.OutboundChan():
		t.Fatalf("unexpected extra outbound message for telegram: %+v", m)
	case <-time.After(300 * time.Millisecond):
	}
}

// TestFeishuThinkingCardBeforeFinal verifies publish order: the thinking_card
// updates of a turn are published before the turn-end thinking_final cleanup,
// so in-turn updates are never shadowed by the cleanup.
func TestFeishuThinkingCardBeforeFinal(t *testing.T) {
	al, msgBus := newTurnCleanupTestAgent(t)

	al.handleReasoning(context.Background(), "step1", "feishu", "oc_chat4", "")
	al.handleReasoning(context.Background(), "step2", "feishu", "oc_chat4", "")
	al.publishResponseOrError(context.Background(), "feishu", "oc_chat4", "", "answer", "thinking", nil)

	msgs := drainOutbound(t, msgBus, 4)
	var kinds []string
	for _, m := range msgs {
		if m.Channel != "feishu" || m.ChatID != "oc_chat4" {
			continue
		}
		kinds = append(kinds, m.Context.Raw["message_kind"])
	}
	// Expected sequence: thinking_card, thinking_card, ""(final response), thinking_final
	if len(kinds) != 4 {
		t.Fatalf("kinds = %v, want 4 entries", kinds)
	}
	if kinds[0] != "thinking_card" || kinds[1] != "thinking_card" {
		t.Fatalf("first two kinds = %v, want thinking_card x2", kinds[:2])
	}
	if kinds[3] != "thinking_final" {
		t.Fatalf("last kind = %q, want thinking_final", kinds[3])
	}
}

// TestPublishResponseOrErrorFeishuErrorTurnCleanup verifies the error reply
// path also ends with the thinking_final cleanup.
func TestPublishResponseOrErrorFeishuErrorTurnCleanup(t *testing.T) {
	al, msgBus := newTurnCleanupTestAgent(t)

	al.publishResponseOrError(context.Background(), "feishu", "oc_chat5", "", "", "thinking",
		context.DeadlineExceeded)

	// maybePublishError publishes "Error processing message: ..." then the
	// cleanup fires: expect 2 messages.
	msgs := drainOutbound(t, msgBus, 2)
	var sawFinal bool
	for _, m := range msgs {
		if m.Context.Raw["message_kind"] == "thinking_final" {
			sawFinal = true
		}
	}
	if !sawFinal {
		t.Fatalf("thinking_final cleanup missing on error path, got %+v", msgs)
	}
}

// =============================================================================
// Scheme B' upstream turn-id tests
// =============================================================================

// TestPublishThinkingCardUpdateCarriesTurnID verifies scheme B': the
// thinking_card outbound message carries the originating reef_turn_id read
// from the turn context, so the feishu channel can bound the card to its turn.
func TestPublishThinkingCardUpdateCarriesTurnID(t *testing.T) {
	al, msgBus := newTurnCleanupTestAgent(t)

	ctx := withTurnState(context.Background(), &turnState{turnID: "turn-42"})
	al.publishThinkingCardUpdate(ctx, "step1", "oc_chat10")

	msgs := drainOutbound(t, msgBus, 1)
	if msgs[0].Context.Raw["message_kind"] != "thinking_card" {
		t.Fatalf("kind = %q, want thinking_card", msgs[0].Context.Raw["message_kind"])
	}
	if msgs[0].Context.Raw[metadataKeyTurnID] != "turn-42" {
		t.Fatalf("reef_turn_id = %q, want turn-42", msgs[0].Context.Raw[metadataKeyTurnID])
	}
}

// TestPublishThinkingCardUpdateNoTurnContextOmitsTurnID verifies the safe
// fallback: without a turn context the reef_turn_id field is simply omitted.
func TestPublishThinkingCardUpdateNoTurnContextOmitsTurnID(t *testing.T) {
	al, msgBus := newTurnCleanupTestAgent(t)

	al.publishThinkingCardUpdate(context.Background(), "step1", "oc_chat11")

	msgs := drainOutbound(t, msgBus, 1)
	if tid, ok := msgs[0].Context.Raw[metadataKeyTurnID]; ok {
		t.Fatalf("reef_turn_id should be omitted without turn context, got %q", tid)
	}
}

// TestHandleReasoningFeishuCarriesTurnID verifies the handleReasoning ->
// publishThinkingCardUpdate path forwards the turn id end to end.
func TestHandleReasoningFeishuCarriesTurnID(t *testing.T) {
	al, msgBus := newTurnCleanupTestAgent(t)

	ctx := withTurnState(context.Background(), &turnState{turnID: "turn-9"})
	al.handleReasoning(ctx, "thinking step", "feishu", "oc_chat13", "")

	msgs := drainOutbound(t, msgBus, 1)
	if msgs[0].Context.Raw["message_kind"] != "thinking_card" {
		t.Fatalf("kind = %q, want thinking_card", msgs[0].Context.Raw["message_kind"])
	}
	if msgs[0].Context.Raw[metadataKeyTurnID] != "turn-9" {
		t.Fatalf("reef_turn_id = %q, want turn-9", msgs[0].Context.Raw[metadataKeyTurnID])
	}
}

// TestPublishResponseIfNeededCarriesTurnID verifies the final-reply outbound
// message also carries the originating reef_turn_id (scheme B' timeline).
func TestPublishResponseIfNeededCarriesTurnID(t *testing.T) {
	al, msgBus := newTurnCleanupTestAgent(t)

	ctx := withTurnState(context.Background(), &turnState{turnID: "turn-7"})
	al.PublishResponseIfNeeded(ctx, "feishu", "oc_chat12", "", "answer", "thought")

	msgs := drainOutbound(t, msgBus, 1)
	if msgs[0].Content != "answer" {
		t.Fatalf("content = %q, want answer", msgs[0].Content)
	}
	if msgs[0].Context.Raw[metadataKeyTurnID] != "turn-7" {
		t.Fatalf("reef_turn_id = %q, want turn-7", msgs[0].Context.Raw[metadataKeyTurnID])
	}
}

// TestPublishResponseIfNeededNoTurnContextOmitsTurnID verifies the fallback:
// the final reply without a turn context omits the reef_turn_id field.
func TestPublishResponseIfNeededNoTurnContextOmitsTurnID(t *testing.T) {
	al, msgBus := newTurnCleanupTestAgent(t)

	al.PublishResponseIfNeeded(context.Background(), "feishu", "oc_chat14", "", "answer", "thought")

	msgs := drainOutbound(t, msgBus, 1)
	if tid, ok := msgs[0].Context.Raw[metadataKeyTurnID]; ok {
		t.Fatalf("reef_turn_id should be omitted without turn context, got %q", tid)
	}
}
