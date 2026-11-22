package ui

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/zhazhaku/reef/pkg/bus"
)

// SSE event names for the live agent step stream (阶段 B 实时推送). These are
// additive: the existing SSE events are unchanged and consumers only need to
// subscribe to the new names.
const (
	EventAgentThought    = "agent_thought"
	EventAgentToolCall   = "agent_tool_call"
	EventAgentToolResult = "agent_tool_result"
	EventChatMessage     = "chat_message"
)

// step event kinds inside the payload (frontend AgentStep.kind).
const (
	stepKindThought    = "thought"
	stepKindToolCall   = "tool_call"
	stepKindToolResult = "tool_result"
	stepKindAssistant  = "assistant"
)

// step status values.
const (
	stepStatusRunning = "running"
	stepStatusDone    = "done"
	stepStatusError   = "error"
)

// AgentStepEvent is the unified payload pushed to UI SSE consumers for agent
// step events (thought / tool_call / tool_result / assistant).
type AgentStepEvent struct {
	TaskID    string `json:"taskId"`
	SessionID string `json:"sessionId"`
	MessageID string `json:"messageId,omitempty"`
	Kind      string `json:"kind"`
	StepID    string `json:"stepId"`
	Sequence  int64  `json:"sequence"`
	Content   string `json:"content"`
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
	Status    string `json:"status"`
	TS        int64  `json:"ts"`
}

// bridgeTurnState tracks per-chat step numbering for stepId=step_<turn>_<n>.
type bridgeTurnState struct {
	turn int
	n    int
}

// StartBridge launches the outbound→SSE bridge goroutine. It subscribes to the
// bus outbound tap and publishes mapped agent_thought / agent_tool_call /
// agent_tool_result / chat_message events on the handler's event bus. Called
// by the gateway after the message bus and UI handler are both available.
// Safe to call multiple times (restarts the loop); StopBridge cancels it.
func (h *Handler) StartBridge(msgBus *bus.MessageBus) {
	h.startBridge(msgBus)
}

// StopBridge stops the bridge goroutine started by StartBridge.
func (h *Handler) StopBridge() {
	h.stopBridge()
}

// startBridge launches the outbound→SSE bridge goroutine. It subscribes to the
// bus outbound tap (see bus.MessageBus.SetOutboundTap) and publishes mapped
// agent_thought / agent_tool_call / agent_tool_result / chat_message events on
// the handler's event bus. Safe to call multiple times (restarts the loop).
func (h *Handler) startBridge(msgBus *bus.MessageBus) {
	h.bridgeMu.Lock()
	if h.bridgeCancel != nil {
		h.bridgeCancel()
		if h.bridgeDone != nil {
			<-h.bridgeDone
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	h.bridgeCancel = cancel
	h.bridgeDone = make(chan struct{})
	h.bridgeTurn = make(map[string]*bridgeTurnState)
	h.bridgeSeq = make(map[string]int64)
	h.bridgeMu.Unlock()

	// Fan-out tap: the outbound channel itself is single-consumer (channel
	// Manager dispatcher), so the bridge observes a best-effort mirror.
	tap := make(chan bus.OutboundMessage, 256)
	msgBus.SetOutboundTap(tap)

	go h.bridgeLoop(ctx, msgBus, tap)
}

func (h *Handler) stopBridge() {
	h.bridgeMu.Lock()
	cancel := h.bridgeCancel
	done := h.bridgeDone
	h.bridgeCancel = nil
	h.bridgeMu.Unlock()
	if cancel != nil {
		cancel()
		if done != nil {
			<-done
		}
	}
}

func (h *Handler) bridgeLoop(ctx context.Context, msgBus *bus.MessageBus, tap chan bus.OutboundMessage) {
	defer close(h.bridgeDone)
	defer msgBus.SetOutboundTap(nil)
	for {
		select {
		case <-ctx.Done():
			return
		case msg, ok := <-tap:
			if !ok {
				return
			}
			h.bridgeOutboundMessage(msg)
		}
	}
}

// bridgeOutboundMessage maps a single bus outbound message to an SSE event and
// publishes it. Mapping follows ui-channel-requirements-design.md §4.2:
//
//	kind=thought / thinking_card → agent_thought
//	kind=tool_calls             → agent_tool_call
//	kind=tool_feedback          → agent_tool_result
//	kind="" (no kind)           → chat_message  (final response)
//	default                     → chat_message
func (h *Handler) bridgeOutboundMessage(msg bus.OutboundMessage) {
	kind := msg.Context.Raw["message_kind"]
	stepID := h.stepIDFor(msg, kind)
	seq := h.bridgeSequence(msg)

	evt, ok := mapOutboundToAgentEvent(msg, kind, stepID, seq)
	if !ok {
		return
	}

	// Persist the agent's final response into the session chatroom so the
	// frontend can reload it via fetchChatMessages. The user message is
	// already persisted by handleV2ChatroomSend; the agent reply used to be
	// SSE-only. Only final responses (kind == "" → chat_message) from the ui
	// channel with non-empty content are persisted. Persistence is best-effort
	// and must never block the SSE publish below.
	if kind == "" && msg.Channel == "ui" && strings.TrimSpace(evt.Content) != "" {
		h.persistAgentReply(msg, evt.Content)
	}

	// B-1: persist agent step events (thought / tool_call / tool_result) with
	// their step metadata so the frontend can rebuild the execution steps
	// after switching sessions (Q1-2). Best-effort, never blocks the publish.
	if msg.Channel == "ui" && isStepKind(kind) {
		h.persistAgentStep(msg, evt)
	}

	h.eventBus.Publish(Event{Type: evtEventName(kind), Data: evt})
}

// isStepKind reports whether a raw message_kind maps to a step SSE event
// (agent_thought / agent_tool_call / agent_tool_result) as opposed to the
// final chat_message.
func isStepKind(kind string) bool {
	switch kind {
	case "thought", "thinking_card", "tool_calls", "tool_feedback":
		return true
	default:
		return false
	}
}

// persistAgentStep writes a single agent step (thought / tool_call /
// tool_result) into the chat store with the step metadata attached (B-1). The
// step is stored as a ChatMessage whose Step field mirrors the SSE payload,
// so the same structure is replayed via fetchChatMessages. taskID falls back
// to the chat id like persistAgentReply. Fire-and-forget.
func (h *Handler) persistAgentStep(msg bus.OutboundMessage, evt AgentStepEvent) {
	if h.chatStore == nil {
		h.logger.Warn("ui bridge: chat store unavailable, skipping step persistence",
			"channel", msg.Channel,
			"chat_id", msg.ChatID,
			"step_id", evt.StepID,
		)
		return
	}
	taskID := msg.Context.Raw["reef_task_id"]
	if taskID == "" {
		taskID = msg.ChatID
	}
	cm := ChatMessage{
		ID:          fmt.Sprintf("msg_%d", time.Now().UnixNano()),
		TaskID:      taskID,
		Sender:      "Agent",
		SenderType:  "agent",
		Content:     evt.Content,
		ContentType: "text",
		Timestamp:   time.Now(),
		Step:        &evt,
	}
	h.chatStore.Send(taskID, cm)
}

// persistAgentReply writes an agent final response into the chat store of the
// UI session that triggered it. taskID comes from the context reef_task_id
// (the session id), falling back to the chat id when missing. The ChatStore
// interface is fire-and-forget, so a failure only degrades history reload —
// the live SSE event is published regardless.
func (h *Handler) persistAgentReply(msg bus.OutboundMessage, combined string) {
	if h.chatStore == nil {
		h.logger.Warn("ui bridge: chat store unavailable, skipping reply persistence",
			"channel", msg.Channel,
			"chat_id", msg.ChatID,
		)
		return
	}
	taskID := msg.Context.Raw["reef_task_id"]
	if taskID == "" {
		taskID = msg.ChatID
	}
	cm := ChatMessage{
		ID:          fmt.Sprintf("msg_%d", time.Now().UnixNano()),
		TaskID:      taskID,
		Sender:      "Agent",
		SenderType:  "agent",
		Content:     combined,
		ContentType: "text",
		Timestamp:   time.Now(),
	}
	h.chatStore.Send(taskID, cm)
}

// evtEventName returns the SSE event name for a message_kind value.
func evtEventName(kind string) string {
	switch kind {
	case "thought", "thinking_card":
		return EventAgentThought
	case "tool_calls":
		return EventAgentToolCall
	case "tool_feedback":
		return EventAgentToolResult
	default:
		return EventChatMessage
	}
}

// bridgeSequence allocates the next monotonic sequence for a chat (per-session
// counter, used as a stable order key).
func (h *Handler) bridgeSequence(msg bus.OutboundMessage) int64 {
	h.bridgeMu.Lock()
	defer h.bridgeMu.Unlock()
	if h.bridgeSeq == nil {
		h.bridgeSeq = make(map[string]int64)
	}
	key := msg.Channel + "\x00" + msg.ChatID
	h.bridgeSeq[key]++
	return h.bridgeSeq[key]
}

// stepIDFor allocates step_<turn>_<n> for a chat. The turn counter advances on
// every final response (kind=="" → chat_message) so step numbers reset per
// turn; step events (thought/tool_call/tool_result) increment n within a turn.
func (h *Handler) stepIDFor(msg bus.OutboundMessage, kind string) string {
	h.bridgeMu.Lock()
	defer h.bridgeMu.Unlock()
	if h.bridgeTurn == nil {
		h.bridgeTurn = make(map[string]*bridgeTurnState)
	}
	key := msg.Channel + "\x00" + msg.ChatID
	st, ok := h.bridgeTurn[key]
	if !ok {
		st = &bridgeTurnState{turn: 1}
		h.bridgeTurn[key] = st
	}
	if kind == "" {
		// Final response: start a new turn.
		st.turn++
		st.n = 0
		return fmt.Sprintf("step_%d_0", st.turn)
	}
	st.n++
	return fmt.Sprintf("step_%d_%d", st.turn, st.n)
}

// mapOutboundToAgentEvent builds an AgentStepEvent from a bus message. Returns
// ok=false when the message is not worth forwarding (e.g. empty no-kind
// messages without content).
func mapOutboundToAgentEvent(msg bus.OutboundMessage, kind, stepID string, seq int64) (AgentStepEvent, bool) {
	ts := time.Now().UnixMilli()

	// sessionId: for the ui channel the ChatID IS the UI session id; otherwise
	// leave empty and let the frontend correlate via taskId.
	sessionID := ""
	if msg.Channel == "ui" {
		sessionID = msg.ChatID
	}

	taskID := msg.Context.Raw["reef_task_id"]
	if taskID == "" {
		// A-1: fall back to the chat id so SSE events carry a correlatable
		// taskId for UI sessions (mirrors persistAgentReply). The UI channel
		// ChatID IS the UI session id, so this makes agent_thought and
		// chat_message (final response) events match the frontend taskId.
		taskID = msg.ChatID
	}
	messageID := msg.Context.MessageID
	if messageID == "" {
		// A-1: generate a stable message id so frontend appendIncoming can
		// dedupe and convert AgentStepEvent-formatted chat_message events.
		messageID = fmt.Sprintf("msg_%d", time.Now().UnixNano())
	}
	content := msg.Content

	switch kind {
	case "thought", "thinking_card":
		if strings.TrimSpace(content) == "" {
			return AgentStepEvent{}, false
		}
		return AgentStepEvent{
			TaskID: taskID, SessionID: sessionID, MessageID: messageID,
			Kind: stepKindThought, StepID: stepID, Sequence: seq, Content: content,
			Status: stepStatusDone, TS: ts,
		}, true

	case "tool_calls":
		name, arguments := extractToolCallNameArgs(msg)
		return AgentStepEvent{
			TaskID: taskID, SessionID: sessionID, MessageID: messageID,
			Kind: stepKindToolCall, StepID: stepID, Sequence: seq,
			Content: content, Name: name, Arguments: arguments,
			Status: stepStatusRunning, TS: ts,
		}, true

	case "tool_feedback":
		status := stepStatusDone
		if toolFeedbackIsError(content) {
			status = stepStatusError
		}
		return AgentStepEvent{
			TaskID: taskID, SessionID: sessionID, MessageID: messageID,
			Kind: stepKindToolResult, StepID: stepID, Sequence: seq, Content: content,
			Status: status, TS: ts,
		}, true

	default:
		// No kind / unknown kind = final response → chat_message.
		if strings.TrimSpace(content) == "" && strings.TrimSpace(msg.Thought) == "" {
			return AgentStepEvent{}, false
		}
		combined := content
		if strings.TrimSpace(msg.Thought) != "" {
			if combined != "" {
				combined = msg.Thought + "\n\n" + combined
			} else {
				combined = msg.Thought
			}
		}
		return AgentStepEvent{
			TaskID: taskID, SessionID: sessionID, MessageID: messageID,
			Kind: stepKindAssistant, StepID: stepID, Sequence: seq, Content: combined,
			Status: stepStatusDone, TS: ts,
		}, true
	}
}

// extractToolCallNameArgs parses the structured VisibleToolCall JSON attached by
// the agent (Context.Raw["tool_calls"]) and returns the first tool's
// name/arguments for display.
func extractToolCallNameArgs(msg bus.OutboundMessage) (name, arguments string) {
	raw := msg.Context.Raw["tool_calls"]
	if strings.TrimSpace(raw) == "" {
		return "", ""
	}
	var calls []visibleToolCall
	if err := json.Unmarshal([]byte(raw), &calls); err != nil || len(calls) == 0 {
		return "", ""
	}
	c := calls[0]
	if c.Function != nil {
		return c.Function.Name, c.Function.Arguments
	}
	return "", ""
}

// visibleToolCall mirrors utils.VisibleToolCall (JSON shape only) without
// importing pkg/utils.
type visibleToolCall struct {
	ID       string               `json:"id,omitempty"`
	Type     string               `json:"type,omitempty"`
	Function *visibleToolCallFunc `json:"function,omitempty"`
}

type visibleToolCallFunc struct {
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
}

// toolFeedbackIsError heuristically detects failed tool execution from the
// feedback text (🔧 ... 失败 / error markers).
func toolFeedbackIsError(content string) bool {
	low := strings.ToLower(content)
	for _, marker := range []string{"error", "failed", "❌", "失败"} {
		if strings.Contains(low, strings.ToLower(marker)) {
			return true
		}
	}
	return false
}
