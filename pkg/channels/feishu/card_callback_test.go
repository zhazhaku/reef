//go:build amd64 || arm64 || arm || riscv64 || mips64 || ppc64

package feishu

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zhazhaku/reef/pkg/config"
)

func TestWebhookPath(t *testing.T) {
	ch := &FeishuChannel{}
	if got := ch.WebhookPath(); got != "/feishu/card/callback" {
		t.Fatalf("WebhookPath() = %q, want %q", got, "/feishu/card/callback")
	}
}

// newCallbackBody builds a schema-2.0 card.action.trigger callback payload.
func newCallbackBody(chatID, msgID, actionVal, token string) string {
	value := `{"action":"` + actionVal + `","chat_id":"` + chatID + `","msg_id":"` + msgID + `"}`
	body := `{
		"schema":"2.0",
		"header":{"token":"` + token + `","event_type":"card.action.trigger","app_id":"cli_x"},
		"event":{
			"operator":{"open_id":"ou_x","user_id":"eu_x"},
			"action":{"value":` + value + `,"tag":"button","name":"toggle"},
			"context":{"open_message_id":"` + msgID + `","open_chat_id":"` + chatID + `","host":"im_message"}
		}
	}`
	return body
}

func TestServeHTTPToggleThinkingCard(t *testing.T) {
	ch := &FeishuChannel{
		config: &config.FeishuSettings{DeepThinkingCard: true, VerificationToken: *config.NewSecureString("vt")},
	}
	ch.thinkingCards.Store("chat-1", &thinkingCardState{
		messageID:            "msg-1",
		accumulatedReasoning: "思考过程",
		steps:                []ToolStepCard{},
		expanded:             true,
	})

	var patchedMsgID, patchedContent string
	ch.patchCardFn = func(_ context.Context, messageID, cardContent string) error {
		patchedMsgID = messageID
		patchedContent = cardContent
		return nil
	}

	req := httptest.NewRequest(http.MethodPost, "/feishu/card/callback",
		strings.NewReader(newCallbackBody("chat-1", "msg-1", "toggle_thought", "vt")))
	w := httptest.NewRecorder()
	ch.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("ServeHTTP status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	if patchedMsgID != "msg-1" {
		t.Fatalf("patch target = %q, want msg-1", patchedMsgID)
	}

	existing, ok := ch.thinkingCards.Load("chat-1")
	if !ok {
		t.Fatal("thinking card state missing after toggle")
	}
	state := existing.(*thinkingCardState)
	if state.expanded {
		t.Fatal("expected expanded flipped to false")
	}

	var card map[string]any
	if err := json.Unmarshal([]byte(patchedContent), &card); err != nil {
		t.Fatalf("patched content is invalid JSON: %v", err)
	}
	assertPanelExpanded(t, card, false)
	assertToggleButton(t, card, "展开思考")
}

func TestServeHTTPToggleFinalCard(t *testing.T) {
	ch := &FeishuChannel{
		config: &config.FeishuSettings{DeepThinkingCard: true, MergeToolSteps: true, VerificationToken: *config.NewSecureString("vt")},
	}
	ch.finalCards.Store("chat-1", &thinkingCardState{
		messageID:            "msg-1",
		accumulatedReasoning: "思考摘要",
		steps:                []ToolStepCard{{Name: "web_search", Status: "completed", Result: "ok"}},
		expanded:             false,
		final:                true,
		answer:               "最终回答",
	})

	var patchedMsgID, patchedContent string
	ch.patchCardFn = func(_ context.Context, messageID, cardContent string) error {
		patchedMsgID = messageID
		patchedContent = cardContent
		return nil
	}

	req := httptest.NewRequest(http.MethodPost, "/feishu/card/callback",
		strings.NewReader(newCallbackBody("chat-1", "msg-1", "toggle_thought", "vt")))
	w := httptest.NewRecorder()
	ch.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("ServeHTTP status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	if patchedMsgID != "msg-1" {
		t.Fatalf("patch target = %q, want msg-1", patchedMsgID)
	}

	existing, ok := ch.finalCards.Load("chat-1")
	if !ok {
		t.Fatal("final card state missing after toggle")
	}
	state := existing.(*thinkingCardState)
	if !state.expanded {
		t.Fatal("expected final card expanded flipped to true")
	}

	var card map[string]any
	if err := json.Unmarshal([]byte(patchedContent), &card); err != nil {
		t.Fatalf("patched content is invalid JSON: %v", err)
	}
	// Final card rebuild keeps answer markdown + panel now expanded=true and
	// the button label flips to "收拢思考".
	assertToggleButton(t, card, "收拢思考")
}

func TestServeHTTPUnknownAction(t *testing.T) {
	ch := &FeishuChannel{config: &config.FeishuSettings{DeepThinkingCard: true, VerificationToken: *config.NewSecureString("vt")}}
	ch.thinkingCards.Store("chat-1", &thinkingCardState{messageID: "msg-1", expanded: true})

	var patchCalled bool
	ch.patchCardFn = func(_ context.Context, _ string, _ string) error {
		patchCalled = true
		return nil
	}

	req := httptest.NewRequest(http.MethodPost, "/feishu/card/callback",
		strings.NewReader(newCallbackBody("chat-1", "msg-1", "other_action", "vt")))
	w := httptest.NewRecorder()
	ch.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("ServeHTTP status = %d, want 200", w.Code)
	}
	if patchCalled {
		t.Fatal("unknown action must not trigger a patch")
	}
}

func TestServeHTTPNoState(t *testing.T) {
	ch := &FeishuChannel{config: &config.FeishuSettings{DeepThinkingCard: true, VerificationToken: *config.NewSecureString("vt")}}
	var patchCalled bool
	ch.patchCardFn = func(_ context.Context, _ string, _ string) error {
		patchCalled = true
		return nil
	}

	req := httptest.NewRequest(http.MethodPost, "/feishu/card/callback",
		strings.NewReader(newCallbackBody("chat-missing", "msg-missing", "toggle_thought", "vt")))
	w := httptest.NewRecorder()
	ch.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("ServeHTTP status = %d, want 200", w.Code)
	}
	if patchCalled {
		t.Fatal("missing state must not trigger a patch")
	}
}

func TestServeHTTPDisabled(t *testing.T) {
	ch := &FeishuChannel{config: &config.FeishuSettings{VerificationToken: *config.NewSecureString("vt")}}
	ch.thinkingCards.Store("chat-1", &thinkingCardState{messageID: "msg-1", expanded: true})

	var patchCalled bool
	ch.patchCardFn = func(_ context.Context, _ string, _ string) error {
		patchCalled = true
		return nil
	}

	req := httptest.NewRequest(http.MethodPost, "/feishu/card/callback",
		strings.NewReader(newCallbackBody("chat-1", "msg-1", "toggle_thought", "vt")))
	w := httptest.NewRecorder()
	ch.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("ServeHTTP status = %d, want 200", w.Code)
	}
	if patchCalled {
		t.Fatal("disabled feature must not trigger a patch")
	}
}

func TestServeHTTPTokenMismatch(t *testing.T) {
	ch := &FeishuChannel{config: &config.FeishuSettings{DeepThinkingCard: true, VerificationToken: *config.NewSecureString("vt")}}
	ch.thinkingCards.Store("chat-1", &thinkingCardState{messageID: "msg-1", expanded: true})

	var patchCalled bool
	ch.patchCardFn = func(_ context.Context, _ string, _ string) error {
		patchCalled = true
		return nil
	}

	req := httptest.NewRequest(http.MethodPost, "/feishu/card/callback",
		strings.NewReader(newCallbackBody("chat-1", "msg-1", "toggle_thought", "wrong-token")))
	w := httptest.NewRecorder()
	ch.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("ServeHTTP status = %d, want 401", w.Code)
	}
	if patchCalled {
		t.Fatal("token mismatch must not trigger a patch")
	}
}

func TestServeHTTPEmptyValue(t *testing.T) {
	ch := &FeishuChannel{config: &config.FeishuSettings{DeepThinkingCard: true, VerificationToken: *config.NewSecureString("vt")}}
	req := httptest.NewRequest(http.MethodPost, "/feishu/card/callback",
		strings.NewReader(`{"schema":"2.0","header":{"token":"vt","event_type":"card.action.trigger"},"event":{"action":{"value":{}}}}`))
	w := httptest.NewRecorder()
	ch.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("ServeHTTP status = %d, want 200", w.Code)
	}
}

func TestServeHTTPMethodNotAllowed(t *testing.T) {
	ch := &FeishuChannel{config: &config.FeishuSettings{DeepThinkingCard: true}}
	req := httptest.NewRequest(http.MethodGet, "/feishu/card/callback", nil)
	w := httptest.NewRecorder()
	ch.ServeHTTP(w, req)

	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("ServeHTTP status = %d, want 405", w.Code)
	}
}

func TestServeHTTPBadBody(t *testing.T) {
	ch := &FeishuChannel{config: &config.FeishuSettings{DeepThinkingCard: true}}
	req := httptest.NewRequest(http.MethodPost, "/feishu/card/callback", strings.NewReader("not-json"))
	w := httptest.NewRecorder()
	ch.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("ServeHTTP status = %d, want 400", w.Code)
	}
}

// assertPanelExpanded walks the card JSON and checks the collapsible_panel
// expanded attribute.
func assertPanelExpanded(t *testing.T, card map[string]any, want bool) {
	t.Helper()
	body, ok := card["body"].(map[string]any)
	if !ok {
		t.Fatal("card missing body")
	}
	elements, ok := body["elements"].([]any)
	if !ok {
		t.Fatal("card body missing elements")
	}
	for _, el := range elements {
		m, ok := el.(map[string]any)
		if !ok {
			continue
		}
		if tag, _ := m["tag"].(string); tag == "collapsible_panel" {
			got, _ := m["expanded"].(bool)
			if got != want {
				t.Fatalf("collapsible_panel expanded = %v, want %v", got, want)
			}
			return
		}
	}
	t.Fatal("collapsible_panel element not found")
}

// assertToggleButton checks the last body.elements action button label and value.
func assertToggleButton(t *testing.T, card map[string]any, wantLabel string) {
	t.Helper()
	body, ok := card["body"].(map[string]any)
	if !ok {
		t.Fatal("card missing body section")
	}
	elems, ok := body["elements"].([]any)
	if !ok || len(elems) == 0 {
		t.Fatal("card body missing elements")
	}
	last := elems[len(elems)-1].(map[string]any)
	if last["tag"] != "button" {
		t.Fatalf("last body element is not tag=button, got %v", last["tag"])
	}
	buttons, ok := last["behaviors"].([]any)
	if !ok || len(buttons) == 0 {
		t.Fatal("button missing behaviors array")
	}
	behavior, ok := buttons[0].(map[string]any)
	if !ok || behavior["type"] != "callback" {
		t.Fatal("button behavior is not callback")
	}
	_, ok = behavior["value"].(map[string]any)
	if !ok {
		t.Fatal("callback value missing")
	}
	text, ok := last["text"].(map[string]any)
	if !ok || text["content"] != wantLabel {
		t.Fatalf("button label = %v, want %q", text["content"], wantLabel)
	}
}
