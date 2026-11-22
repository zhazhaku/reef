package ui

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/zhazhaku/reef/pkg/bus"
)

func TestEvtEventName(t *testing.T) {
	cases := []struct {
		kind string
		want string
	}{
		{"thought", EventAgentThought},
		{"thinking_card", EventAgentThought},
		{"tool_calls", EventAgentToolCall},
		{"tool_feedback", EventAgentToolResult},
		{"", EventChatMessage},
		{"anything_else", EventChatMessage},
	}
	for _, c := range cases {
		if got := evtEventName(c.kind); got != c.want {
			t.Errorf("evtEventName(%q) = %q, want %q", c.kind, got, c.want)
		}
	}
}

func TestMapOutboundToAgentEvent(t *testing.T) {
	base := bus.OutboundMessage{
		Channel: "ui",
		ChatID:  "ui_sess1",
		Context: bus.InboundContext{
			Channel: "ui",
			ChatID:  "ui_sess1",
			Raw:     map[string]string{"reef_task_id": "task-1"},
		},
		SessionKey: "sk_v1_abc",
	}

	t.Run("thought", func(t *testing.T) {
		msg := base
		msg.Content = "thinking..."
		msg.Context.Raw["message_kind"] = "thought"
		evt, ok := mapOutboundToAgentEvent(msg, "thought", "step_1_1", 1)
		if !ok {
			t.Fatal("expected ok")
		}
		if evt.Kind != stepKindThought || evt.Status != stepStatusDone {
			t.Fatalf("kind/status = %s/%s", evt.Kind, evt.Status)
		}
		if evt.SessionID != "ui_sess1" {
			t.Fatalf("sessionId = %q, want ui_sess1", evt.SessionID)
		}
		if evt.TaskID != "task-1" {
			t.Fatalf("taskId = %q, want task-1", evt.TaskID)
		}
		if evt.StepID != "step_1_1" || evt.Sequence != 1 {
			t.Fatalf("stepId/seq = %s/%d", evt.StepID, evt.Sequence)
		}
	})

	t.Run("tool_calls", func(t *testing.T) {
		msg := base
		msg.Context.Raw["message_kind"] = "tool_calls"
		raw, _ := json.Marshal([]visibleToolCall{
			{ID: "call_1", Function: &visibleToolCallFunc{Name: "edit_file", Arguments: `{"path":"a.go"}`}},
		})
		msg.Context.Raw["tool_calls"] = string(raw)
		evt, ok := mapOutboundToAgentEvent(msg, "tool_calls", "step_1_2", 2)
		if !ok {
			t.Fatal("expected ok")
		}
		if evt.Kind != stepKindToolCall || evt.Status != stepStatusRunning {
			t.Fatalf("kind/status = %s/%s", evt.Kind, evt.Status)
		}
		if evt.Name != "edit_file" || evt.Arguments != `{"path":"a.go"}` {
			t.Fatalf("name/args = %q/%q", evt.Name, evt.Arguments)
		}
	})

	t.Run("tool_feedback_error", func(t *testing.T) {
		msg := base
		msg.Content = "🔧 edit_file 执行失败: boom"
		msg.Context.Raw["message_kind"] = "tool_feedback"
		evt, ok := mapOutboundToAgentEvent(msg, "tool_feedback", "step_1_3", 3)
		if !ok {
			t.Fatal("expected ok")
		}
		if evt.Status != stepStatusError {
			t.Fatalf("status = %s, want error", evt.Status)
		}
	})

	t.Run("tool_feedback_done", func(t *testing.T) {
		msg := base
		msg.Content = "🔧 edit_file 执行完成"
		msg.Context.Raw["message_kind"] = "tool_feedback"
		evt, ok := mapOutboundToAgentEvent(msg, "tool_feedback", "step_1_4", 4)
		if !ok {
			t.Fatal("expected ok")
		}
		if evt.Status != stepStatusDone {
			t.Fatalf("status = %s, want done", evt.Status)
		}
	})

	t.Run("chat_message_no_kind", func(t *testing.T) {
		msg := base
		msg.Content = "final answer"
		evt, ok := mapOutboundToAgentEvent(msg, "", "step_2_0", 5)
		if !ok {
			t.Fatal("expected ok")
		}
		if evt.Kind != stepKindAssistant || evt.Status != stepStatusDone {
			t.Fatalf("kind/status = %s/%s", evt.Kind, evt.Status)
		}
	})

	t.Run("empty_no_kind_skipped", func(t *testing.T) {
		msg := base
		msg.Content = ""
		msg.Thought = ""
		if _, ok := mapOutboundToAgentEvent(msg, "", "step_2_0", 6); ok {
			t.Fatal("expected skip for empty no-kind message")
		}
	})

	t.Run("task_id_falls_back_to_chat_id (A-1)", func(t *testing.T) {
		msg := base
		// No reef_task_id in Raw; the ChatID must be used so the SSE event
		// carries a correlatable taskId for UI sessions.
		delete(msg.Context.Raw, "reef_task_id")
		msg.Content = "final answer"
		evt, ok := mapOutboundToAgentEvent(msg, "", "step_3_0", 7)
		if !ok {
			t.Fatal("expected ok")
		}
		if evt.TaskID != "ui_sess1" {
			t.Fatalf("taskId = %q, want ui_sess1 (ChatID fallback)", evt.TaskID)
		}
	})

	t.Run("message_id_generated_when_empty (A-1)", func(t *testing.T) {
		msg := base
		msg.Content = "thinking trace"
		evt, ok := mapOutboundToAgentEvent(msg, "thought", "step_4_1", 8)
		if !ok {
			t.Fatal("expected ok")
		}
		if evt.MessageID == "" {
			t.Fatal("messageId is empty, want generated msg_<nano>")
		}
	})

	t.Run("message_id_preserved_when_set (A-1)", func(t *testing.T) {
		msg := base
		msg.Content = "thinking trace"
		msg.Context.MessageID = "preserved-msg-42"
		evt, ok := mapOutboundToAgentEvent(msg, "thought", "step_4_2", 9)
		if !ok {
			t.Fatal("expected ok")
		}
		if evt.MessageID != "preserved-msg-42" {
			t.Fatalf("messageId = %q, want preserved-msg-42", evt.MessageID)
		}
	})

	t.Run("non_ui_session_empty", func(t *testing.T) {
		msg := base
		msg.Channel = "telegram"
		msg.ChatID = "tg-1"
		msg.Context.Raw["message_kind"] = "thought"
		msg.Content = "thinking"
		evt, ok := mapOutboundToAgentEvent(msg, "thought", "step_1_1", 7)
		if !ok {
			t.Fatal("expected ok")
		}
		if evt.SessionID != "" {
			t.Fatalf("sessionId = %q, want empty for non-ui channel", evt.SessionID)
		}
	})
}

func TestStepIDFor(t *testing.T) {
	h := &Handler{bridgeTurn: make(map[string]*bridgeTurnState)}
	chat := bus.OutboundMessage{Channel: "ui", ChatID: "ui_sess1"}

	if got := h.stepIDFor(chat, "thought"); got != "step_1_1" {
		t.Fatalf("first step = %q, want step_1_1", got)
	}
	if got := h.stepIDFor(chat, "tool_calls"); got != "step_1_2" {
		t.Fatalf("second step = %q, want step_1_2", got)
	}
	if got := h.stepIDFor(chat, "tool_feedback"); got != "step_1_3" {
		t.Fatalf("third step = %q, want step_1_3", got)
	}
	// Final response advances the turn.
	if got := h.stepIDFor(chat, ""); got != "step_2_0" {
		t.Fatalf("final = %q, want step_2_0", got)
	}
	// Next turn resets n.
	if got := h.stepIDFor(chat, "thought"); got != "step_2_1" {
		t.Fatalf("turn2 step = %q, want step_2_1", got)
	}
}

// TestBridgeEndToEnd verifies the full loop: publish outbound on the bus →
// tap mirror → bridge goroutine → eventBus event.
func TestBridgeEndToEnd(t *testing.T) {
	msgBus := bus.NewMessageBus()
	h := NewHandler(nil, nil, time.Now(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	h.StartBridge(msgBus)
	defer h.StopBridge()

	sub := h.EventBus().Subscribe()
	defer h.EventBus().Unsubscribe(sub)

	// Publish a thought message for the ui channel.
	err := msgBus.PublishOutbound(context.Background(), bus.OutboundMessage{
		Channel: "ui",
		ChatID:  "ui_sess1",
		Context: bus.InboundContext{
			Channel: "ui",
			ChatID:  "ui_sess1",
			Raw:     map[string]string{"message_kind": "thought", "reef_task_id": "task-1"},
		},
		SessionKey: "sk_v1_abc",
		Content:    "thinking trace",
	})
	if err != nil {
		t.Fatalf("publish: %v", err)
	}

	select {
	case evt := <-sub:
		if evt.Type != EventAgentThought {
			t.Fatalf("event type = %q, want %q", evt.Type, EventAgentThought)
		}
		data, ok := evt.Data.(AgentStepEvent)
		if !ok {
			t.Fatalf("data type = %T", evt.Data)
		}
		if data.SessionID != "ui_sess1" || data.Kind != stepKindThought {
			t.Fatalf("payload = %+v", data)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for bridge event")
	}

	// Publish a no-kind final message → chat_message.
	_ = msgBus.PublishOutbound(context.Background(), bus.OutboundMessage{
		Channel: "ui",
		ChatID:  "ui_sess1",
		Context: bus.InboundContext{Channel: "ui", ChatID: "ui_sess1"},
		Content: "final answer",
	})
	select {
	case evt := <-sub:
		if evt.Type != EventChatMessage {
			t.Fatalf("event type = %q, want %q", evt.Type, EventChatMessage)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for chat_message event")
	}
}

// mockChatStore records Send calls for bridge persistence verification.
type mockChatStore struct {
	sent []ChatMessage
}

func (m *mockChatStore) Messages(taskID string) []ChatMessage { return nil }
func (m *mockChatStore) MessagesBefore(taskID, beforeID string, limit int) []ChatMessage {
	return nil
}
func (m *mockChatStore) Send(taskID string, msg ChatMessage) {
	msg.TaskID = taskID
	m.sent = append(m.sent, msg)
}

func TestBridgePersistChatMessage(t *testing.T) {
	newHandler := func(store ChatStore) *Handler {
		h := NewHandler(nil, nil, time.Now(), slog.New(slog.NewTextHandler(io.Discard, nil)))
		h.chatStore = store
		return h
	}

	t.Run("ui final response persisted", func(t *testing.T) {
		mock := &mockChatStore{}
		h := newHandler(mock)
		h.bridgeOutboundMessage(bus.OutboundMessage{
			Channel: "ui",
			ChatID:  "ui_sess1",
			Context: bus.InboundContext{
				Channel: "ui",
				ChatID:  "ui_sess1",
				Raw:     map[string]string{"reef_task_id": "task-1"},
			},
			Content: "final answer",
		})
		if len(mock.sent) != 1 {
			t.Fatalf("sent count = %d, want 1", len(mock.sent))
		}
		got := mock.sent[0]
		if got.TaskID != "task-1" {
			t.Errorf("TaskID = %q, want task-1", got.TaskID)
		}
		if got.Sender != "Agent" || got.SenderType != "agent" {
			t.Errorf("sender = %q/%q, want Agent/agent", got.Sender, got.SenderType)
		}
		if got.Content != "final answer" {
			t.Errorf("Content = %q, want final answer", got.Content)
		}
		if got.ContentType != "text" {
			t.Errorf("ContentType = %q, want text", got.ContentType)
		}
		if got.ID == "" {
			t.Error("ID should be non-empty")
		}
		if got.Timestamp.IsZero() {
			t.Error("Timestamp should be set")
		}
	})

	t.Run("combined content with thought", func(t *testing.T) {
		mock := &mockChatStore{}
		h := newHandler(mock)
		h.bridgeOutboundMessage(bus.OutboundMessage{
			Channel: "ui",
			ChatID:  "ui_sess2",
			Context: bus.InboundContext{
				Channel: "ui",
				ChatID:  "ui_sess2",
				Raw:     map[string]string{"reef_task_id": "task-2"},
			},
			Thought: "thought trace",
			Content: "final answer",
		})
		if len(mock.sent) != 1 {
			t.Fatalf("sent count = %d, want 1", len(mock.sent))
		}
		want := "thought trace\n\nfinal answer"
		if mock.sent[0].Content != want {
			t.Errorf("Content = %q, want %q", mock.sent[0].Content, want)
		}
	})

	t.Run("non ui channel not persisted", func(t *testing.T) {
		mock := &mockChatStore{}
		h := newHandler(mock)
		h.bridgeOutboundMessage(bus.OutboundMessage{
			Channel: "telegram",
			ChatID:  "tg-1",
			Context: bus.InboundContext{
				Channel: "telegram",
				ChatID:  "tg-1",
				Raw:     map[string]string{"reef_task_id": "task-9"},
			},
			Content: "final answer",
		})
		if len(mock.sent) != 0 {
			t.Fatalf("sent count = %d, want 0 for non-ui channel", len(mock.sent))
		}
	})

	t.Run("empty content not persisted", func(t *testing.T) {
		mock := &mockChatStore{}
		h := newHandler(mock)
		h.bridgeOutboundMessage(bus.OutboundMessage{
			Channel: "ui",
			ChatID:  "ui_sess3",
			Context: bus.InboundContext{
				Channel: "ui",
				ChatID:  "ui_sess3",
				Raw:     map[string]string{"reef_task_id": "task-3"},
			},
			Content: "",
			Thought: "",
		})
		if len(mock.sent) != 0 {
			t.Fatalf("sent count = %d, want 0 for empty content", len(mock.sent))
		}
	})

	t.Run("taskID falls back to chat id", func(t *testing.T) {
		mock := &mockChatStore{}
		h := newHandler(mock)
		h.bridgeOutboundMessage(bus.OutboundMessage{
			Channel: "ui",
			ChatID:  "ui_sess4",
			Context: bus.InboundContext{
				Channel: "ui",
				ChatID:  "ui_sess4",
			},
			Content: "final answer",
		})
		if len(mock.sent) != 1 {
			t.Fatalf("sent count = %d, want 1", len(mock.sent))
		}
		if mock.sent[0].TaskID != "ui_sess4" {
			t.Errorf("TaskID = %q, want ui_sess4 fallback", mock.sent[0].TaskID)
		}
	})

	t.Run("step kinds persisted with step metadata (B-1)", func(t *testing.T) {
		mock := &mockChatStore{}
		h := newHandler(mock)
		h.bridgeOutboundMessage(bus.OutboundMessage{
			Channel: "ui",
			ChatID:  "ui_sess5",
			Context: bus.InboundContext{
				Channel: "ui",
				ChatID:  "ui_sess5",
				Raw:     map[string]string{"message_kind": "thought", "reef_task_id": "task-5"},
			},
			Content: "thinking trace",
		})
		if len(mock.sent) != 1 {
			t.Fatalf("sent count = %d, want 1 for thought kind (B-1 step persistence)", len(mock.sent))
		}
		cm := mock.sent[0]
		if cm.TaskID != "task-5" {
			t.Errorf("TaskID = %q, want task-5", cm.TaskID)
		}
		if cm.Step == nil {
			t.Fatalf("Step = nil, want step metadata attached")
		}
		if cm.Step.Kind != "thought" {
			t.Errorf("Step.Kind = %q, want thought", cm.Step.Kind)
		}
		if cm.Step.StepID == "" {
			t.Errorf("Step.StepID is empty, want allocated step id")
		}
		if cm.Step.Sequence == 0 {
			t.Errorf("Step.Sequence = 0, want allocated sequence")
		}
	})
}
