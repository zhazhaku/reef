//go:build amd64 || arm64 || arm || riscv64 || mips64 || ppc64

package feishu

import (
	"context"
	"encoding/json"
	"io"
	"net/http"

	"github.com/zhazhaku/reef/pkg/logger"
)

// WebhookPath implements channels.WebhookHandler. channels.Manager discovers
// channels implementing WebhookHandler and mounts them on the shared HTTP
// server automatically (no gateway wiring needed).
func (c *FeishuChannel) WebhookPath() string {
	return "/feishu/card/callback"
}

// cardCallbackV2 mirrors the Feishu card.action.trigger callback body
// (schema "2.0"). The SDK's larkcard.CardAction struct only parses the legacy
// flat structure, and json.Unmarshal fails on the schema-2.0 "header" object
// (it collides with CardAction.EventReq.Header map[string][]string). We parse
// the new structure manually instead.
type cardCallbackV2 struct {
	Schema string `json:"schema"`
	Header struct {
		Token     string `json:"token"`
		EventType string `json:"event_type"`
		AppID     string `json:"app_id"`
	} `json:"header"`
	Event struct {
		Operator struct {
			OpenID string `json:"open_id"`
			UserID string `json:"user_id"`
		} `json:"operator"`
		Action struct {
			Value map[string]interface{} `json:"value"`
			Tag   string                 `json:"tag"`
			Name  string                 `json:"name"`
		} `json:"action"`
		Context struct {
			OpenMessageID string `json:"open_message_id"`
			OpenChatID    string `json:"open_chat_id"`
			Host          string `json:"host"`
		} `json:"context"`
	} `json:"event"`
}

// ServeHTTP implements http.Handler. It handles Feishu card action callbacks
// (card.action.trigger, schema 2.0) posted by the Feishu open platform to the
// callback URL configured in the app console. The callback is parsed manually
// (the bundled SDK v3.5.4 does not support the schema-2.0 shape) and verified
// against the configured verification token when one is set.
func (c *FeishuChannel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read body failed", http.StatusBadRequest)
		return
	}
	defer r.Body.Close()

	cb := &cardCallbackV2{}
	if err := json.Unmarshal(body, cb); err != nil {
		logger.DebugCF("feishu", "card callback parse failed", map[string]any{
			"error": err.Error(),
		})
		http.Error(w, "bad callback body", http.StatusBadRequest)
		return
	}

	// Verify the callback token when a verification token is configured.
	if c.config.VerificationToken.String() != "" && cb.Header.Token != "" {
		if cb.Header.Token != c.config.VerificationToken.String() {
			logger.DebugCF("feishu", "card callback token mismatch", map[string]any{
				"got":  cb.Header.Token,
				"want": c.config.VerificationToken.String(),
			})
			http.Error(w, "invalid token", http.StatusUnauthorized)
			return
		}
	}

	// Extract the toggle action value from event.action.value. In the
	// schema-2.0 callback the message/chat ids live under event.context.
	actionValue := cb.Event.Action.Value
	if len(actionValue) == 0 {
		// Respond OK so Feishu does not surface an error for non-toggle cards.
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"code":0,"msg":"success"}`))
		return
	}

	chatID, _ := actionValue["chat_id"].(string)
	if chatID == "" {
		chatID = cb.Event.Context.OpenChatID
	}
	msgID, _ := actionValue["msg_id"].(string)
	if msgID == "" {
		msgID = cb.Event.Context.OpenMessageID
	}

	c.handleToggle(r.Context(), cb, chatID, msgID)

	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"code":0,"msg":"success"}`))
}

// handleToggle performs the thought-panel toggle for both in-progress thinking
// cards and final deep cards. Failures are silent: a bad callback must never
// surface an error in the Feishu client.
func (c *FeishuChannel) handleToggle(ctx context.Context, cb *cardCallbackV2, chatID, msgID string) {
	if !c.config.DeepThinkingCard {
		return
	}
	actionValue := cb.Event.Action.Value
	act, _ := actionValue["action"].(string)
	if act != toggleThoughtValue {
		return
	}
	if chatID == "" || msgID == "" {
		return
	}

	// Look up the final card state first, then the in-progress thinking card.
	var state *thinkingCardState
	if existing, ok := c.finalCards.Load(chatID); ok {
		state = existing.(*thinkingCardState)
	} else if existing, ok := c.thinkingCards.Load(chatID); ok {
		state = existing.(*thinkingCardState)
	}
	if state == nil {
		return
	}

	// Flip the expanded state and rebuild the card with the toggle button.
	state.expanded = !state.expanded

	var cardContent string
	var err error
	if state.final {
		if c.config.MergeToolSteps {
			cardContent, err = buildDeepFinalCardWithSteps(state.answer, state.accumulatedReasoning, state.steps)
		} else {
			cardContent, err = buildDeepFinalCard(state.answer, state.accumulatedReasoning)
		}
	} else {
		cardContent, err = buildDeepThinkingCardWithSteps(state.accumulatedReasoning, state.steps, state.expanded)
	}
	if err != nil {
		return
	}

	if content, aerr := withCardActions(cardContent, chatID, msgID, state.expanded, state.final); aerr == nil {
		cardContent = content
	}
	// The deep final card builders hard-code the panel as collapsed, so for a
	// final-card toggle to expanded we adjust the panel attribute explicitly.
	if state.final && state.expanded {
		cardContent = setCardPanelExpanded(cardContent, true)
	}

	patchFn := c.patchCard
	if c.patchCardFn != nil {
		patchFn = c.patchCardFn
	}
	if perr := patchFn(ctx, msgID, cardContent); perr != nil {
		logger.DebugCF("feishu", "Card toggle patch failed", map[string]any{
			"chat_id": chatID, "message_id": msgID, "error": perr.Error(),
		})
	}
}
