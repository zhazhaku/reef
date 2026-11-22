package ui

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/zhazhaku/reef/pkg/seahorse"
)

// SeahorseChatStore implements ChatStore backed by the seahorse short-term
// memory engine (U4 / A3). Messages for a task are stored under the
// independent session key "chatroom:<taskID>" so they never collide with
// agent memory sessions. The U4 sender/sender_type columns preserve the UI
// sender identity (including "system") across the SQLite round-trip.
type SeahorseChatStore struct {
	store *seahorse.Store
}

// NewSeahorseChatStore builds a chat store on top of an existing engine. The
// engine's underlying Store is shared (same SQLite DB), so chatroom messages
// live in the same database under a distinct namespace.
func NewSeahorseChatStore(engine *seahorse.Engine) *SeahorseChatStore {
	return &SeahorseChatStore{store: engine.GetRetrieval().Store()}
}

// chatroomSessionKey returns the seahorse session key namespace for a task.
func chatroomSessionKey(taskID string) string {
	return "chatroom:" + taskID
}

// Messages returns all chatroom messages for the given task in chronological
// order. Legacy rows (sender=” / sender_type='user') are mapped from the
// provider role so the frontend never sees empty sender fields.
func (s *SeahorseChatStore) Messages(taskID string) []ChatMessage {
	ctx := context.Background()
	conv, err := s.store.GetOrCreateConversation(ctx, chatroomSessionKey(taskID))
	if err != nil {
		return []ChatMessage{}
	}
	msgs, err := s.store.GetMessages(ctx, conv.ConversationID, 0, 0)
	if err != nil {
		return []ChatMessage{}
	}
	out := make([]ChatMessage, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, chatMessageFromSeahorse(taskID, m))
	}
	return out
}

// MessagesBefore returns up to limit messages older than beforeID (cursor
// pagination). beforeID is a seahorse message id string; empty returns the
// tail of the conversation.
func (s *SeahorseChatStore) MessagesBefore(taskID, beforeID string, limit int) []ChatMessage {
	ctx := context.Background()
	conv, err := s.store.GetOrCreateConversation(ctx, chatroomSessionKey(taskID))
	if err != nil {
		return []ChatMessage{}
	}
	var before int64
	if beforeID != "" {
		before, _ = strconv.ParseInt(beforeID, 10, 64)
	}
	msgs, err := s.store.GetMessages(ctx, conv.ConversationID, limit, before)
	if err != nil {
		return []ChatMessage{}
	}
	out := make([]ChatMessage, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, chatMessageFromSeahorse(taskID, m))
	}
	return out
}

// Send appends a chatroom message for the task to seahorse. When the message
// carries step metadata (B-1), the step payload is serialized into the
// step_json column so GET /chatroom can replay it.
func (s *SeahorseChatStore) Send(taskID string, msg ChatMessage) {
	ctx := context.Background()
	conv, err := s.store.GetOrCreateConversation(ctx, chatroomSessionKey(taskID))
	if err != nil {
		return
	}
	role := roleFromSenderType(msg.SenderType)
	stepJSON := ""
	if msg.Step != nil {
		if b, err := json.Marshal(msg.Step); err == nil {
			stepJSON = string(b)
		}
	}
	_, err = s.store.AddMessage(ctx, conv.ConversationID, role, msg.Content, "", false, 0,
		seahorse.SenderInfo{Sender: msg.Sender, SenderType: msg.SenderType, StepJSON: stepJSON})
	if err != nil {
		return
	}
}

// chatMessageFromSeahorse maps a stored message back to the UI ChatMessage.
// The U4 columns are used verbatim when present; legacy rows fall back to the
// provider role so the frontend contract stays stable. The B-1 step_json
// column is unmarshalled back into the Step field when present.
func chatMessageFromSeahorse(taskID string, m seahorse.Message) ChatMessage {
	senderType := m.SenderType
	if senderType == "" {
		senderType = senderTypeFromRole(m.Role)
	}
	sender := m.Sender
	if sender == "" {
		sender = senderFromRole(m.Role)
	}
	var step *AgentStepEvent
	if strings.TrimSpace(m.StepJSON) != "" {
		var evt AgentStepEvent
		if err := json.Unmarshal([]byte(m.StepJSON), &evt); err == nil {
			step = &evt
		}
	}
	return ChatMessage{
		ID:          strconv.FormatInt(m.ID, 10),
		TaskID:      taskID,
		Sender:      sender,
		SenderType:  senderType,
		Content:     m.Content,
		ContentType: "text",
		Timestamp:   m.CreatedAt,
		Step:        step,
	}
}

// roleFromSenderType maps a UI ChatMessage sender type to a seahorse role.
// user->user, agent->assistant, system->system (U4 §5.5).
func roleFromSenderType(senderType string) string {
	switch senderType {
	case "agent":
		return "assistant"
	case "system":
		return "system"
	default:
		return "user"
	}
}

// senderTypeFromRole maps a seahorse role back to a UI sender type for legacy
// rows that predate the U4 columns.
func senderTypeFromRole(role string) string {
	switch role {
	case "assistant":
		return "agent"
	case "tool":
		return "agent"
	case "system":
		return "system"
	default:
		return "user"
	}
}

// senderFromRole derives a display sender name for legacy rows.
func senderFromRole(role string) string {
	switch role {
	case "assistant":
		return "agent"
	case "tool":
		return "tool"
	case "system":
		return "system"
	default:
		return "user"
	}
}
