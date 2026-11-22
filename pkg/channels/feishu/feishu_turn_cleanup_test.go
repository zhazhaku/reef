package feishu

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/zhazhaku/reef/pkg/bus"
	"github.com/zhazhaku/reef/pkg/channels"
	"github.com/zhazhaku/reef/pkg/config"
)

// outboundWithKind builds a feishu outbound message tagged with message_kind.
func outboundWithKind(channel, chatID, kind, content string) bus.OutboundMessage {
	return bus.OutboundMessage{
		Channel: channel,
		ChatID:  chatID,
		Context: bus.InboundContext{
			Channel: channel,
			ChatID:  chatID,
			Raw:     map[string]string{"message_kind": kind},
		},
		Content: content,
	}
}

// outboundWithKindAndTurnID builds a feishu outbound message tagged with
// message_kind plus the scheme B' reef_turn_id.
func outboundWithKindAndTurnID(channel, chatID, kind, content, turnID string) bus.OutboundMessage {
	msg := outboundWithKind(channel, chatID, kind, content)
	if turnID != "" {
		msg.Context.Raw[reefTurnIDKey] = turnID
	}
	return msg
}

// newTurnCleanupChannel builds a FeishuChannel suitable for thinking-card
// cleanup tests: running state set, empty settings, no lark client (all
// exercised paths use injectable hooks).
func newTurnCleanupChannel(deleteFn func(context.Context, string, string) error) *FeishuChannel {
	ch := &FeishuChannel{
		BaseChannel:     &channels.BaseChannel{},
		config:          &config.FeishuSettings{},
		deleteMessageFn: deleteFn,
	}
	ch.SetRunning(true)
	return ch
}

// completedCardTitle extracts the card header title from a card payload.
func completedCardTitle(cardContent string) string {
	var m map[string]any
	if err := json.Unmarshal([]byte(cardContent), &m); err != nil {
		return ""
	}
	header, _ := m["header"].(map[string]any)
	title, _ := header["title"].(map[string]any)
	s, _ := title["content"].(string)
	return s
}

// TestHandleThinkingFinalPreservesStaleCardAfterTurn is the core scheme-B'
// case: a turn ends without consuming its thinking card, so thinking_final
// must COLLAPSE the card into its completed state (preserving the reasoning,
// ✅-marked) and clear the in-memory state — never delete the remote card.
func TestHandleThinkingFinalPreservesStaleCardAfterTurn(t *testing.T) {
	deleteCalls := 0
	var patchedMsgID, patchedContent string
	ch := newTurnCleanupChannel(func(_ context.Context, _, _ string) error {
		deleteCalls++
		return nil
	})
	ch.patchCardFn = func(_ context.Context, messageID, cardContent string) error {
		patchedMsgID = messageID
		patchedContent = cardContent
		return nil
	}

	ch.thinkingCards.Store("chat-A", &thinkingCardState{
		messageID:            "om_stale_card",
		accumulatedReasoning: "old turn reasoning",
		expanded:             true,
	})

	msgIDs, err := ch.handleThinkingFinal(context.Background(), "chat-A", "")
	if err != nil {
		t.Fatalf("handleThinkingFinal error: %v", err)
	}
	if msgIDs != nil {
		t.Fatalf("handleThinkingFinal msgIDs = %v, want nil", msgIDs)
	}
	if patchedMsgID != "om_stale_card" {
		t.Fatalf("patch target = %q, want om_stale_card", patchedMsgID)
	}
	if !strings.Contains(patchedContent, "old turn reasoning") {
		t.Fatalf("completed card must preserve accumulated reasoning, got: %s", patchedContent)
	}
	if title := completedCardTitle(patchedContent); !strings.Contains(title, "✅") {
		t.Fatalf("completed card header should carry the ✅ marker, got %q", title)
	}
	if deleteCalls != 0 {
		t.Fatalf("delete called %d times; scheme B' never deletes the thinking card", deleteCalls)
	}
	if _, ok := ch.thinkingCards.Load("chat-A"); ok {
		t.Fatal("thinking card state still present after turn-end cleanup")
	}
}

// TestHandleThinkingFinalNoCardIdempotent verifies cleanup is a no-op when no
// card exists: no error, no patch, no delete call.
func TestHandleThinkingFinalNoCardIdempotent(t *testing.T) {
	patchCalls := 0
	deleteCalls := 0
	ch := newTurnCleanupChannel(func(_ context.Context, _, _ string) error {
		deleteCalls++
		return nil
	})
	ch.patchCardFn = func(_ context.Context, _, _ string) error {
		patchCalls++
		return nil
	}

	for i := 0; i < 2; i++ {
		msgIDs, err := ch.handleThinkingFinal(context.Background(), "chat-empty", "")
		if err != nil {
			t.Fatalf("iter %d: handleThinkingFinal error: %v", i, err)
		}
		if msgIDs != nil {
			t.Fatalf("iter %d: msgIDs = %v, want nil", i, msgIDs)
		}
	}
	if patchCalls != 0 || deleteCalls != 0 {
		t.Fatalf("patch=%d delete=%d with no card present, want 0/0", patchCalls, deleteCalls)
	}
}

// TestHandleThinkingFinalMultiChatIsolation verifies finalizing chat-A does not
// touch chat-B's card state.
func TestHandleThinkingFinalMultiChatIsolation(t *testing.T) {
	var patchedMsgID string
	ch := newTurnCleanupChannel(func(_ context.Context, _, _ string) error { return nil })
	ch.patchCardFn = func(_ context.Context, messageID, _ string) error {
		patchedMsgID = messageID
		return nil
	}

	ch.thinkingCards.Store("chat-A", &thinkingCardState{messageID: "om_A", accumulatedReasoning: "a"})
	ch.thinkingCards.Store("chat-B", &thinkingCardState{messageID: "om_B", accumulatedReasoning: "b"})

	if _, err := ch.handleThinkingFinal(context.Background(), "chat-A", ""); err != nil {
		t.Fatalf("handleThinkingFinal(chat-A): %v", err)
	}
	if patchedMsgID != "om_A" {
		t.Fatalf("patched message = %q, want om_A", patchedMsgID)
	}
	if _, ok := ch.thinkingCards.Load("chat-A"); ok {
		t.Fatal("chat-A card not cleaned")
	}
	if state, ok := ch.thinkingCards.Load("chat-B"); !ok {
		t.Fatal("chat-B card was wrongly removed")
	} else if state.(*thinkingCardState).messageID != "om_B" {
		t.Fatalf("chat-B card state corrupted: %+v", state)
	}
}

// TestHandleThinkingFinalAfterReplyCompletedIsIdempotent verifies turn-end
// cleanup after the final reply already marked the card complete (scheme B':
// Send() leaves the completed card state in place — Load, not LoadAndDelete).
// The follow-up thinking_final patches the card again with the same completed
// content (harmless) and clears the in-memory state; never deletes.
func TestHandleThinkingFinalAfterReplyCompletedIsIdempotent(t *testing.T) {
	deleteCalls := 0
	patchCalls := 0
	ch := newTurnCleanupChannel(func(_ context.Context, _, _ string) error {
		deleteCalls++
		return nil
	})
	ch.patchCardFn = func(_ context.Context, _, _ string) error {
		patchCalls++
		return nil
	}

	ch.thinkingCards.Store("chat-C", &thinkingCardState{
		messageID:            "om_completed",
		accumulatedReasoning: "reasoning kept",
		expanded:             true,
	})

	msgIDs, err := ch.handleThinkingFinal(context.Background(), "chat-C", "")
	if err != nil {
		t.Fatalf("handleThinkingFinal after reply completed: %v", err)
	}
	if msgIDs != nil {
		t.Fatalf("msgIDs = %v, want nil", msgIDs)
	}
	if patchCalls != 1 {
		t.Fatalf("patch called %d times, want 1 (idempotent completion)", patchCalls)
	}
	if deleteCalls != 0 {
		t.Fatalf("delete called %d times on completed card, want 0", deleteCalls)
	}
	if _, ok := ch.thinkingCards.Load("chat-C"); ok {
		t.Fatal("chat-C card state still present after turn-end cleanup")
	}
}

// TestSendThinkingFinalDispatchesCompletion exercises the Send entry point:
// a kind=thinking_final message routes to handleThinkingCardMessage and
// completes (preserves) the chatID's card instead of deleting it.
func TestSendThinkingFinalDispatchesCompletion(t *testing.T) {
	deleteCalls := 0
	var patchedMsgID string
	ch := newTurnCleanupChannel(func(_ context.Context, _, _ string) error {
		deleteCalls++
		return nil
	})
	ch.patchCardFn = func(_ context.Context, messageID, _ string) error {
		patchedMsgID = messageID
		return nil
	}

	ch.thinkingCards.Store("chat-D", &thinkingCardState{messageID: "om_send_final", accumulatedReasoning: "d reasoning"})

	msg := outboundWithKind("feishu", "chat-D", "thinking_final", "summary")
	msgIDs, err := ch.Send(context.Background(), msg)
	if err != nil {
		t.Fatalf("Send(thinking_final): %v", err)
	}
	if msgIDs != nil {
		t.Fatalf("Send msgIDs = %v, want nil", msgIDs)
	}
	if patchedMsgID != "om_send_final" {
		t.Fatalf("patched message = %q, want om_send_final", patchedMsgID)
	}
	if deleteCalls != 0 {
		t.Fatalf("delete called %d times; scheme B' never deletes the thinking card", deleteCalls)
	}
	if _, ok := ch.thinkingCards.Load("chat-D"); ok {
		t.Fatal("chat-D card state still present after Send(thinking_final)")
	}
}

// TestHandleThinkingCardMessageUnknownKindErrors verifies the kind dispatch
// boundary is unchanged: unknown kinds still error out instead of being
// misrouted into the thinking-card paths.
func TestHandleThinkingCardMessageUnknownKindErrors(t *testing.T) {
	ch := newTurnCleanupChannel(func(_ context.Context, _, _ string) error { return nil })

	msg := outboundWithKind("feishu", "chat-E", "bogus_kind", "content")
	if _, err := ch.handleThinkingCardMessage(context.Background(), msg); err == nil {
		t.Fatal("expected error for unknown thinking card kind, got nil")
	}
	if _, ok := ch.thinkingCards.Load("chat-E"); ok {
		t.Fatal("card state stored for unknown kind")
	}
}

// =============================================================================
// Scheme B' cross-turn leakage tests
// =============================================================================

// TestHandleThinkingCardCrossTurnCreatesNewCard is the scheme B' leak-fix
// core: an increment from a different turn must NOT patch the previous turn's
// card. The old card is preserved untouched (no patch, no delete) and a fresh
// card is created for the new turn, overwriting the map entry.
func TestHandleThinkingCardCrossTurnCreatesNewCard(t *testing.T) {
	patchCalls := 0
	createCalls := 0
	ch := newTurnCleanupChannel(func(_ context.Context, _, _ string) error { return nil })
	ch.patchCardFn = func(_ context.Context, _, _ string) error {
		patchCalls++
		return nil
	}
	ch.createCardFn = func(_ context.Context, _ string, _ string) (string, error) {
		createCalls++
		return "om_turn2_card", nil
	}

	// Turn 1 created a card.
	ch.thinkingCards.Store("chat-X", &thinkingCardState{
		messageID:            "om_turn1_card",
		turnID:               "turn-1",
		accumulatedReasoning: "turn1 thinking",
		expanded:             true,
	})

	// Turn 2 increment hits the same chat: must create a NEW card.
	msgIDs, err := ch.handleThinkingCard(context.Background(), "chat-X", "turn2 increment", "turn-2")
	if err != nil {
		t.Fatalf("handleThinkingCard: %v", err)
	}
	if len(msgIDs) != 1 || msgIDs[0] != "om_turn2_card" {
		t.Fatalf("msgIDs = %v, want [om_turn2_card]", msgIDs)
	}
	if patchCalls != 0 {
		t.Fatalf("old card patched %d times across turns, want 0", patchCalls)
	}
	if createCalls != 1 {
		t.Fatalf("createCalls = %d, want 1", createCalls)
	}
	// The map now points at the new turn's card (old card still exists
	// remotely, untouched).
	state, ok := ch.thinkingCards.Load("chat-X")
	if !ok {
		t.Fatal("new card state missing after cross-turn create")
	}
	ts := state.(*thinkingCardState)
	if ts.messageID != "om_turn2_card" || ts.turnID != "turn-2" {
		t.Fatalf("new card state = %+v, want om_turn2_card/turn-2", ts)
	}
	if ts.accumulatedReasoning != "turn2 increment" {
		t.Fatalf("new card reasoning = %q, want only turn-2 increment", ts.accumulatedReasoning)
	}
}

// TestHandleThinkingCardSameTurnPatches verifies same-turn increments still
// accumulate and patch the existing card (unchanged behavior).
func TestHandleThinkingCardSameTurnPatches(t *testing.T) {
	patchCalls := 0
	createCalls := 0
	var patchedContent string
	ch := newTurnCleanupChannel(func(_ context.Context, _, _ string) error { return nil })
	ch.patchCardFn = func(_ context.Context, _ string, cardContent string) error {
		patchCalls++
		patchedContent = cardContent
		return nil
	}
	ch.createCardFn = func(_ context.Context, _ string, _ string) (string, error) {
		createCalls++
		return "om_new", nil
	}

	ch.thinkingCards.Store("chat-Y", &thinkingCardState{
		messageID:            "om_y_card",
		turnID:               "turn-1",
		accumulatedReasoning: "first ",
		expanded:             true,
	})

	msgIDs, err := ch.handleThinkingCard(context.Background(), "chat-Y", "second", "turn-1")
	if err != nil {
		t.Fatalf("handleThinkingCard: %v", err)
	}
	if len(msgIDs) != 1 || msgIDs[0] != "om_y_card" {
		t.Fatalf("msgIDs = %v, want [om_y_card]", msgIDs)
	}
	if patchCalls != 1 || createCalls != 0 {
		t.Fatalf("patchCalls=%d createCalls=%d, want 1/0", patchCalls, createCalls)
	}
	if !strings.Contains(patchedContent, "first") || !strings.Contains(patchedContent, "second") {
		t.Fatalf("patched card content missing accumulated reasoning: %s", patchedContent)
	}
	state, _ := ch.thinkingCards.Load("chat-Y")
	if state.(*thinkingCardState).accumulatedReasoning != "first second" {
		t.Fatalf("accumulated reasoning = %q, want 'first second'", state.(*thinkingCardState).accumulatedReasoning)
	}
}

// TestSendThinkingCardCrossTurnViaSend verifies the full Send entry point
// forwards reef_turn_id into handleThinkingCard: a different turn's increment
// creates a new card instead of patching the old one.
func TestSendThinkingCardCrossTurnViaSend(t *testing.T) {
	patchCalls := 0
	createCalls := 0
	ch := newTurnCleanupChannel(func(_ context.Context, _, _ string) error { return nil })
	ch.patchCardFn = func(_ context.Context, _, _ string) error {
		patchCalls++
		return nil
	}
	ch.createCardFn = func(_ context.Context, _ string, _ string) (string, error) {
		createCalls++
		return "om_new_turn", nil
	}

	ch.thinkingCards.Store("chat-W", &thinkingCardState{
		messageID:            "om_old_turn",
		turnID:               "turn-1",
		accumulatedReasoning: "old reasoning",
		expanded:             true,
	})

	msg := outboundWithKindAndTurnID("feishu", "chat-W", "thinking_card", "new turn thinking", "turn-2")
	msgIDs, err := ch.Send(context.Background(), msg)
	if err != nil {
		t.Fatalf("Send(thinking_card): %v", err)
	}
	if len(msgIDs) != 1 || msgIDs[0] != "om_new_turn" {
		t.Fatalf("msgIDs = %v, want [om_new_turn]", msgIDs)
	}
	if patchCalls != 0 {
		t.Fatal("old card patched across turns via Send, want 0")
	}
	if createCalls != 1 {
		t.Fatalf("createCalls = %d, want 1", createCalls)
	}
	state, _ := ch.thinkingCards.Load("chat-W")
	if state.(*thinkingCardState).turnID != "turn-2" {
		t.Fatalf("new card turnID = %q, want turn-2", state.(*thinkingCardState).turnID)
	}
}

// TestHandleThinkingCardTurnAwareIncrementHitsLegacyCard verifies the upgrade
// path: a turn-aware increment hitting a legacy turn-less card creates a fresh
// card (the old card is preserved) instead of leaking into it.
func TestHandleThinkingCardTurnAwareIncrementHitsLegacyCard(t *testing.T) {
	patchCalls := 0
	createCalls := 0
	ch := newTurnCleanupChannel(func(_ context.Context, _, _ string) error { return nil })
	ch.patchCardFn = func(_ context.Context, _, _ string) error {
		patchCalls++
		return nil
	}
	ch.createCardFn = func(_ context.Context, _ string, _ string) (string, error) {
		createCalls++
		return "om_legacy_new", nil
	}

	// Legacy card: created before reef_turn_id existed (turnID empty).
	ch.thinkingCards.Store("chat-L", &thinkingCardState{
		messageID:            "om_legacy",
		accumulatedReasoning: "legacy reasoning",
		expanded:             true,
	})

	msgIDs, err := ch.handleThinkingCard(context.Background(), "chat-L", "new reasoning", "turn-3")
	if err != nil {
		t.Fatalf("handleThinkingCard: %v", err)
	}
	if len(msgIDs) != 1 || msgIDs[0] != "om_legacy_new" {
		t.Fatalf("msgIDs = %v, want [om_legacy_new]", msgIDs)
	}
	if patchCalls != 0 || createCalls != 1 {
		t.Fatalf("patchCalls=%d createCalls=%d, want 0/1", patchCalls, createCalls)
	}
}

// =============================================================================
// Scheme B' time-line flow tests (final reply appends, never replaces)
// =============================================================================

// TestSendFinalReplyPreservesThinkingCardAndAppendsMessage is the user-facing
// core: the final reply must NOT replace the thinking card. The card is
// patched into its completed state (✅-marked, preserving the full reasoning)
// and the reply goes out as a NEW message appended after it.
func TestSendFinalReplyPreservesThinkingCardAndAppendsMessage(t *testing.T) {
	var patchedMsgID, patchedContent string
	var sentChatID, sentCardContent string
	ch := newTurnCleanupChannel(func(_ context.Context, _, _ string) error { return nil })
	ch.patchCardFn = func(_ context.Context, messageID, cardContent string) error {
		patchedMsgID = messageID
		patchedContent = cardContent
		return nil
	}
	ch.sendCardFn = func(_ context.Context, chatID, cardContent string) (string, error) {
		sentChatID = chatID
		sentCardContent = cardContent
		return "om_reply", nil
	}

	ch.thinkingCards.Store("chat-Z", &thinkingCardState{
		messageID:            "om_think",
		turnID:               "turn-1",
		accumulatedReasoning: "deep reasoning kept",
		expanded:             true,
	})

	msg := bus.OutboundMessage{
		Channel: "feishu",
		ChatID:  "chat-Z",
		Content: "final answer",
		Thought: "thought summary",
	}
	msgIDs, err := ch.Send(context.Background(), msg)
	if err != nil {
		t.Fatalf("Send(final reply): %v", err)
	}
	// The reply is a NEW message appended after the card.
	if len(msgIDs) != 1 || msgIDs[0] != "om_reply" {
		t.Fatalf("msgIDs = %v, want [om_reply] (new reply message)", msgIDs)
	}
	if patchedMsgID != "om_think" {
		t.Fatalf("patched message = %q, want om_think (card preserved & completed)", patchedMsgID)
	}
	if !strings.Contains(patchedContent, "deep reasoning kept") {
		t.Fatalf("completed card must preserve full reasoning, got: %s", patchedContent)
	}
	if title := completedCardTitle(patchedContent); !strings.Contains(title, "✅") {
		t.Fatalf("completed card header missing ✅ marker: %q", title)
	}
	// The reply card is a separate message with the answer content.
	if sentChatID != "chat-Z" || !strings.Contains(sentCardContent, "final answer") {
		t.Fatalf("reply card chat/content = %q/%s, want chat-Z with answer", sentChatID, sentCardContent)
	}
	// The thinking card state stays in the map (turn-end thinking_final will
	// clear it); it must still be bound to the original turn.
	state, ok := ch.thinkingCards.Load("chat-Z")
	if !ok {
		t.Fatal("thinking card state should remain until turn-end cleanup")
	}
	if state.(*thinkingCardState).messageID != "om_think" {
		t.Fatalf("thinking card state lost: %+v", state)
	}
}

// TestSendFinalReplyWithoutCardSendsNormally verifies the no-card path is
// unchanged: the reply is sent as a normal new message.
func TestSendFinalReplyWithoutCardSendsNormally(t *testing.T) {
	patchCalls := 0
	var sentChatID string
	ch := newTurnCleanupChannel(func(_ context.Context, _, _ string) error { return nil })
	ch.patchCardFn = func(_ context.Context, _, _ string) error {
		patchCalls++
		return nil
	}
	ch.sendCardFn = func(_ context.Context, chatID, _ string) (string, error) {
		sentChatID = chatID
		return "om_plain_reply", nil
	}

	msg := bus.OutboundMessage{
		Channel: "feishu",
		ChatID:  "chat-N",
		Content: "answer",
		Thought: "thinking",
	}
	msgIDs, err := ch.Send(context.Background(), msg)
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if len(msgIDs) != 1 || msgIDs[0] != "om_plain_reply" {
		t.Fatalf("msgIDs = %v, want [om_plain_reply]", msgIDs)
	}
	if patchCalls != 0 {
		t.Fatalf("patch called %d times without a card, want 0", patchCalls)
	}
	if sentChatID != "chat-N" {
		t.Fatalf("reply chat = %q, want chat-N", sentChatID)
	}
}

// TestSendFinalReplyPatchFailureStillSendsReply verifies the degraded path:
// when the card-completion patch fails, the thinking card is NOT deleted and
// the reply still goes out as a new message.
func TestSendFinalReplyPatchFailureStillSendsReply(t *testing.T) {
	deleteCalls := 0
	ch := newTurnCleanupChannel(func(_ context.Context, _, _ string) error {
		deleteCalls++
		return nil
	})
	ch.patchCardFn = func(_ context.Context, _, _ string) error {
		return context.DeadlineExceeded
	}
	ch.sendCardFn = func(_ context.Context, _ string, _ string) (string, error) {
		return "om_reply_anyway", nil
	}

	ch.thinkingCards.Store("chat-M", &thinkingCardState{
		messageID:            "om_think_m",
		turnID:               "turn-1",
		accumulatedReasoning: "reasoning",
		expanded:             true,
	})

	msg := bus.OutboundMessage{
		Channel: "feishu",
		ChatID:  "chat-M",
		Content: "answer",
		Thought: "thinking",
	}
	msgIDs, err := ch.Send(context.Background(), msg)
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if len(msgIDs) != 1 || msgIDs[0] != "om_reply_anyway" {
		t.Fatalf("msgIDs = %v, want [om_reply_anyway]", msgIDs)
	}
	if deleteCalls != 0 {
		t.Fatalf("delete called %d times after patch failure, want 0", deleteCalls)
	}
	if _, ok := ch.thinkingCards.Load("chat-M"); !ok {
		t.Fatal("thinking card state lost after patch failure")
	}
}
