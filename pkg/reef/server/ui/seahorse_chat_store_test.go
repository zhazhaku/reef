package ui

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/zhazhaku/reef/pkg/seahorse"
)

// TestSeahorseChatStoreStepRoundTrip verifies B-1: a ChatMessage carrying
// step metadata survives the seahorse round-trip (Send → Messages) via the
// step_json column, while plain messages keep Step == nil.
func TestSeahorseChatStoreStepRoundTrip(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "seahorse.db")
	engine, err := seahorse.NewEngine(seahorse.Config{DBPath: dbPath}, nil)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	store := NewSeahorseChatStore(engine)

	taskID := "ui_sess_roundtrip"

	// Plain user message: Step must stay nil.
	store.Send(taskID, ChatMessage{
		ID:          "msg_user_1",
		TaskID:      taskID,
		Sender:      "我",
		SenderType:  "user",
		Content:     "hello",
		ContentType: "text",
		Timestamp:   time.Now(),
	})

	// Step message (thought): Step must round-trip.
	store.Send(taskID, ChatMessage{
		ID:          "msg_step_1",
		TaskID:      taskID,
		Sender:      "Agent",
		SenderType:  "agent",
		Content:     "thinking...",
		ContentType: "text",
		Timestamp:   time.Now(),
		Step: &AgentStepEvent{
			TaskID:    taskID,
			SessionID: taskID,
			MessageID: "msg_step_1",
			Kind:      stepKindThought,
			StepID:    "step_1_1",
			Sequence:  1,
			Content:   "thinking...",
			Status:    stepStatusDone,
			TS:        time.Now().UnixMilli(),
		},
	})

	// Tool call step: name/arguments must round-trip.
	store.Send(taskID, ChatMessage{
		ID:          "msg_step_2",
		TaskID:      taskID,
		Sender:      "Agent",
		SenderType:  "agent",
		Content:     "",
		ContentType: "text",
		Timestamp:   time.Now(),
		Step: &AgentStepEvent{
			TaskID:    taskID,
			SessionID: taskID,
			MessageID: "msg_step_2",
			Kind:      stepKindToolCall,
			StepID:    "step_1_2",
			Sequence:  2,
			Name:      "exec",
			Arguments: `{"action":"run","command":"ls"}`,
			Status:    stepStatusRunning,
			TS:        time.Now().UnixMilli(),
		},
	})

	msgs := store.Messages(taskID)
	if len(msgs) != 3 {
		t.Fatalf("messages count = %d, want 3", len(msgs))
	}

	// msg[0]: plain user, no step.
	if msgs[0].Step != nil {
		t.Fatalf("plain user message Step = %+v, want nil", msgs[0].Step)
	}

	// msg[1]: thought step round-tripped.
	step1 := msgs[1].Step
	if step1 == nil {
		t.Fatalf("thought message Step = nil, want round-tripped step")
	}
	if step1.Kind != stepKindThought || step1.StepID != "step_1_1" || step1.Sequence != 1 {
		t.Fatalf("thought step = %+v, want kind=thought step_1_1 seq=1", step1)
	}
	if step1.Content != "thinking..." {
		t.Fatalf("thought step Content = %q, want thinking...", step1.Content)
	}

	// msg[2]: tool_call step with name/arguments round-tripped.
	step2 := msgs[2].Step
	if step2 == nil {
		t.Fatalf("tool_call message Step = nil, want round-tripped step")
	}
	if step2.Kind != stepKindToolCall || step2.Name != "exec" {
		t.Fatalf("tool_call step = %+v, want kind=tool_call name=exec", step2)
	}
	if step2.Arguments != `{"action":"run","command":"ls"}` {
		t.Fatalf("tool_call step Arguments = %q", step2.Arguments)
	}
	if step2.Status != stepStatusRunning {
		t.Fatalf("tool_call step Status = %q, want running", step2.Status)
	}
}
