package feishu

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"

	"github.com/zhazhaku/reef/pkg/channels"
)

// mentionPlaceholderRegex matches @_user_N placeholders inserted by Feishu for mentions.
var mentionPlaceholderRegex = regexp.MustCompile(`@_user_\d+`)

// stringValue safely dereferences a *string pointer.
func stringValue(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

// buildMarkdownCard builds a Feishu Interactive Card JSON 2.0 string with markdown content.
// JSON 2.0 cards support full CommonMark standard markdown syntax.
func buildMarkdownCard(content string) (string, error) {
	card := map[string]any{
		"schema": "2.0",
		"body": map[string]any{
			"elements": []map[string]any{
				{
					"tag":     "markdown",
					"content": content,
				},
			},
		},
	}
	data, err := json.Marshal(card)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// buildDivExtraCard builds a Feishu Interactive Card with a foldable thinking process section.
// The main content is shown prominently, and the thinking/thought process is displayed
// in a div+extra foldable panel that users can tap to expand.
func buildDivExtraCard(content, thought string) (string, error) {
	elements := []map[string]any{
		{
			"tag":     "markdown",
			"content": content,
		},
	}

	// Add thinking process section if thought content is present
	if strings.TrimSpace(thought) != "" {
		// Truncate thought to avoid exceeding card element limits (5000 runes max)
		thoughtRunes := []rune(thought)
		const maxThoughtRunes = 5000
		if len(thoughtRunes) > maxThoughtRunes {
			thought = string(thoughtRunes[:maxThoughtRunes-3]) + "..."
		}

		elements = append(elements, map[string]any{
			"tag":     "markdown",
			"content": "\n\n---\n💭 **思考过程**\n\n" + thought,
		})
	}

	card := map[string]any{
		"schema": "2.0",
		"body": map[string]any{
			"elements": elements,
		},
	}
	data, err := json.Marshal(card)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// extractJSONStringField unmarshals content as JSON and returns the value of the given string field.
// Returns "" if the content is invalid JSON or the field is missing/empty.
func extractJSONStringField(content, field string) string {
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(content), &m); err != nil {
		return ""
	}
	raw, ok := m[field]
	if !ok {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return ""
	}
	return s
}

// extractImageKey extracts the image_key from a Feishu image message content JSON.
// Format: {"image_key": "img_xxx"}
func extractImageKey(content string) string { return extractJSONStringField(content, "image_key") }

// extractFileKey extracts the file_key from a Feishu file/audio message content JSON.
// Format: {"file_key": "file_xxx", "file_name": "...", ...}
func extractFileKey(content string) string { return extractJSONStringField(content, "file_key") }

// extractFileName extracts the file_name from a Feishu file message content JSON.
func extractFileName(content string) string { return extractJSONStringField(content, "file_name") }

// stripMentionPlaceholders removes @_user_N placeholders from the text content.
// These are inserted by Feishu when users @mention someone in a message.
func stripMentionPlaceholders(content string, mentions []*larkim.MentionEvent) string {
	if len(mentions) == 0 {
		return content
	}
	for _, m := range mentions {
		if m.Key != nil && *m.Key != "" {
			content = strings.ReplaceAll(content, *m.Key, "")
		}
	}
	// Also clean up any remaining @_user_N patterns
	content = mentionPlaceholderRegex.ReplaceAllString(content, "")
	return strings.TrimSpace(content)
}

// extractCardImageKeys recursively extracts all image keys from a Feishu interactive card.
// Image keys are used to download images from Feishu API.
// Returns two slices: Feishu-hosted keys and external URLs.
func extractCardImageKeys(rawContent string) (feishuKeys []string, externalURLs []string) {
	if rawContent == "" {
		return nil, nil
	}

	var card map[string]any
	if err := json.Unmarshal([]byte(rawContent), &card); err != nil {
		return nil, nil
	}

	extractImageKeysRecursive(card, &feishuKeys, &externalURLs)
	return feishuKeys, externalURLs
}

// isExternalURL returns true if the string is an external HTTP/HTTPS URL.
func isExternalURL(s string) bool {
	return strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://")
}

// extractImageKeysRecursive traverses card structure to find all image keys.
// Collects both Feishu-hosted keys and external URLs separately.
func extractImageKeysRecursive(v any, feishuKeys, externalURLs *[]string) {
	switch val := v.(type) {
	case map[string]any:
		// Check if this is an img element
		if tag, ok := val["tag"].(string); ok {
			switch tag {
			case "img":
				// Try img_key first (always Feishu-hosted)
				if imgKey, ok := val["img_key"].(string); ok && imgKey != "" {
					*feishuKeys = append(*feishuKeys, imgKey)
				}
				// Check src - could be Feishu key or external URL
				if src, ok := val["src"].(string); ok && src != "" {
					if isExternalURL(src) {
						*externalURLs = append(*externalURLs, src)
					} else {
						*feishuKeys = append(*feishuKeys, src)
					}
				}
			case "icon":
				// Icon elements use icon_key
				if iconKey, ok := val["icon_key"].(string); ok && iconKey != "" {
					*feishuKeys = append(*feishuKeys, iconKey)
				}
			}
		}
		// Recurse into all nested structures
		for _, child := range val {
			extractImageKeysRecursive(child, feishuKeys, externalURLs)
		}
	case []any:
		for _, item := range val {
			extractImageKeysRecursive(item, feishuKeys, externalURLs)
		}
	}
}

// VoiceCapabilities returns the voice capabilities of the channel.
func (c *FeishuChannel) VoiceCapabilities() channels.VoiceCapabilities {
	return channels.VoiceCapabilities{ASR: true, TTS: true}
}

// buildThinkingCard builds a Feishu Interactive Card for progressive thinking display.
// The thinking content is shown as the primary card body with a "💭 思考中..." header.
// This card is intended to be patched (PatchMessage) as reasoning accumulates.
func buildThinkingCard(reasoning string) (string, error) {
	// Truncate reasoning to reasonable length
	reasoningRunes := []rune(reasoning)
	const maxRunes = 4500
	if len(reasoningRunes) > maxRunes {
		reasoning = string(reasoningRunes[:maxRunes-3]) + "..."
	}

	card := map[string]any{
		"schema": "2.0",
		"header": map[string]any{
			"title": map[string]any{
				"tag":     "plain_text",
				"content": "💭 思考过程",
			},
			"template": "blue",
		},
		"body": map[string]any{
			"elements": []map[string]any{
				{
					"tag":     "markdown",
					"content": reasoning,
				},
			},
		},
	}
	data, err := json.Marshal(card)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// buildFinalCard builds the final Feishu Interactive Card after all thinking
// is complete.  The answer is shown in the body, and a condensed thinking
// summary is placed in the note element at the bottom.
func buildFinalCard(answer, reasoningSummary string) (string, error) {
	elements := []map[string]any{
		{
			"tag":     "markdown",
			"content": answer,
		},
	}

	if strings.TrimSpace(reasoningSummary) != "" {
		// Truncate reasoning summary
		summaryRunes := []rune(reasoningSummary)
		const maxSummaryRunes = 800
		if len(summaryRunes) > maxSummaryRunes {
			reasoningSummary = string(summaryRunes[:maxSummaryRunes-3]) + "..."
		}

		elements = append(elements, map[string]any{
			"tag":     "markdown",
			"content": "\n\n---\n💭 **思考过程**：\n\n" + reasoningSummary,
		})
	}

	card := map[string]any{
		"schema": "2.0",
		"body": map[string]any{
			"elements": elements,
		},
	}
	data, err := json.Marshal(card)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// deepPanelHeader builds the collapsible_panel header map shared by the deep
// thinking cards. The user can tap the title to expand/collapse natively.
func deepPanelHeader() map[string]any {
	return map[string]any{
		"title": map[string]any{
			"tag":     "plain_text",
			"content": "💭 思考过程",
		},
		"vertical_align":      "center",
		"icon":                map[string]any{"tag": "standard_icon", "token": "down-small-ccm_outlined", "size": "16px 16px"},
		"icon_position":       "right",
		"icon_expanded_angle": -180,
	}
}

// buildDeepThinkingCard builds a progressive thinking card using the native
// Feishu JSON 2.0 collapsible_panel container. reasoning is the FULLY
// accumulated reasoning text (not just the latest increment); expanded=true is
// used while thinking is in progress so the user can watch the chain of thought
// in real time and collapse it manually.
func buildDeepThinkingCard(reasoning string, expanded bool) (string, error) {
	// Truncate reasoning to a reasonable length (same limit as buildThinkingCard)
	// to stay well under the 30KB card size cap.
	reasoningRunes := []rune(reasoning)
	const maxRunes = 4500
	if len(reasoningRunes) > maxRunes {
		reasoning = string(reasoningRunes[:maxRunes-3]) + "..."
	}

	card := map[string]any{
		"schema": "2.0",
		"header": map[string]any{
			"title": map[string]any{
				"tag":     "plain_text",
				"content": "🤔 深度思考",
			},
			"template": "blue",
		},
		"body": map[string]any{
			"elements": []map[string]any{
				{
					"tag":      "collapsible_panel",
					"expanded": expanded,
					"header":   deepPanelHeader(),
					"border": map[string]any{
						"color":         "grey",
						"corner_radius": "5px",
					},
					"elements": []map[string]any{
						{
							"tag":     "markdown",
							"content": reasoning,
						},
					},
				},
			},
		},
	}
	data, err := json.Marshal(card)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// buildDeepFinalCard builds the final card for a deep thinking response: the
// answer is shown as the primary markdown element and a condensed reasoning
// summary is placed inside a collapsible_panel (expanded=false, collapsed by
// default) so the user can expand the full chain of thought on demand.
func buildDeepFinalCard(answer, reasoningSummary string) (string, error) {
	elements := []map[string]any{
		{
			"tag":     "markdown",
			"content": answer,
		},
	}

	if strings.TrimSpace(reasoningSummary) != "" {
		// Truncate reasoning summary (same limit as buildFinalCard)
		summaryRunes := []rune(reasoningSummary)
		const maxSummaryRunes = 800
		if len(summaryRunes) > maxSummaryRunes {
			reasoningSummary = string(summaryRunes[:maxSummaryRunes-3]) + "..."
		}

		elements = append(elements, map[string]any{
			"tag":      "collapsible_panel",
			"expanded": false,
			"header":   deepPanelHeader(),
			"border": map[string]any{
				"color":         "grey",
				"corner_radius": "5px",
			},
			"elements": []map[string]any{
				{
					"tag":     "markdown",
					"content": reasoningSummary,
				},
			},
		})
	}

	card := map[string]any{
		"schema": "2.0",
		"header": map[string]any{
			"title": map[string]any{
				"tag":     "plain_text",
				"content": "🤔 深度思考",
			},
			"template": "blue",
		},
		"body": map[string]any{
			"elements": elements,
		},
	}
	data, err := json.Marshal(card)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// ToolStepCard describes one tool execution step rendered in the deep
// thinking card. Status is one of "running" / "completed" / "error".
type ToolStepCard struct {
	Name   string // 工具名
	Status string // running / completed / error
	Args   string // 参数预览（截断）
	Result string // 结果摘要（截断；仅 completed/error 时）
}

// stepStatusLabel maps a ToolStepCard status to its rendered label.
func stepStatusLabel(status string) string {
	switch status {
	case "running":
		return "⏳ 执行中"
	case "error":
		return "❌ 失败"
	default:
		return "✅ 完成"
	}
}

// truncateRunes keeps at most max runes of s (appending "..." when truncated).
func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	if max <= 3 {
		return string(r[:max])
	}
	return string(r[:max-3]) + "..."
}

// renderToolSteps renders the tool execution steps as a markdown block. Each
// step shows the tool name + status and a json code block with the truncated
// args/result. The whole block is truncated to maxToolStepsRunes to keep the
// card well under Feishu size limits.
func renderToolSteps(steps []ToolStepCard) string {
	const maxArgRunes = 200
	const maxToolStepsRunes = 3000

	var b strings.Builder
	for _, s := range steps {
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString("🔧 `" + s.Name + "` " + stepStatusLabel(s.Status))
		if strings.TrimSpace(s.Args) != "" {
			b.WriteString("\n```json\n" + truncateRunes(s.Args, maxArgRunes) + "\n```")
		}
		if strings.TrimSpace(s.Result) != "" {
			b.WriteString("\n```json\n" + truncateRunes(s.Result, maxArgRunes) + "\n```")
		}
	}

	out := b.String()
	outRunes := []rune(out)
	if len(outRunes) > maxToolStepsRunes {
		out = string(outRunes[:maxToolStepsRunes-3]) + "..."
	}
	return out
}

// buildDeepThinkingCardWithSteps builds the deep thinking card with an optional
// tool execution section. body.elements = [collapsible_panel(思考过程)] plus, when
// steps is non-empty, a "执行过程" heading markdown and the rendered steps
// markdown. With empty steps the rendered card is identical to Phase 1's
// buildDeepThinkingCard (no execution area).
func buildDeepThinkingCardWithSteps(reasoning string, steps []ToolStepCard, expanded bool) (string, error) {
	reasoningRunes := []rune(reasoning)
	const maxRunes = 4500
	if len(reasoningRunes) > maxRunes {
		reasoning = string(reasoningRunes[:maxRunes-3]) + "..."
	}

	elements := []map[string]any{
		{
			"tag":      "collapsible_panel",
			"expanded": expanded,
			"header":   deepPanelHeader(),
			"border": map[string]any{
				"color":         "grey",
				"corner_radius": "5px",
			},
			"elements": []map[string]any{
				{
					"tag":     "markdown",
					"content": reasoning,
				},
			},
		},
	}

	if len(steps) > 0 {
		elements = append(elements,
			map[string]any{
				"tag":     "markdown",
				"content": "\n\n---\n**执行过程**",
			},
			map[string]any{
				"tag":     "markdown",
				"content": renderToolSteps(steps),
			},
		)
	}

	card := map[string]any{
		"schema": "2.0",
		"header": map[string]any{
			"title": map[string]any{
				"tag":     "plain_text",
				"content": "🤔 深度思考",
			},
			"template": "blue",
		},
		"body": map[string]any{
			"elements": elements,
		},
	}
	data, err := json.Marshal(card)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// buildDeepFinalCardWithSteps builds the final deep thinking card with an
// optional tool execution section: [answer markdown, collapsible_panel(思考过程),
// 执行过程区]. When steps is empty the structure matches Phase 1's
// buildDeepFinalCard (answer + collapsible panel only).
func buildDeepFinalCardWithSteps(answer, reasoningSummary string, steps []ToolStepCard) (string, error) {
	elements := []map[string]any{
		{
			"tag":     "markdown",
			"content": answer,
		},
	}

	if strings.TrimSpace(reasoningSummary) != "" {
		summaryRunes := []rune(reasoningSummary)
		const maxSummaryRunes = 800
		if len(summaryRunes) > maxSummaryRunes {
			reasoningSummary = string(summaryRunes[:maxSummaryRunes-3]) + "..."
		}

		elements = append(elements, map[string]any{
			"tag":      "collapsible_panel",
			"expanded": false,
			"header":   deepPanelHeader(),
			"border": map[string]any{
				"color":         "grey",
				"corner_radius": "5px",
			},
			"elements": []map[string]any{
				{
					"tag":     "markdown",
					"content": reasoningSummary,
				},
			},
		})
	}

	if len(steps) > 0 {
		elements = append(elements,
			map[string]any{
				"tag":     "markdown",
				"content": "\n\n---\n**执行过程**",
			},
			map[string]any{
				"tag":     "markdown",
				"content": renderToolSteps(steps),
			},
		)
	}

	card := map[string]any{
		"schema": "2.0",
		"header": map[string]any{
			"title": map[string]any{
				"tag":     "plain_text",
				"content": "🤔 深度思考",
			},
			"template": "blue",
		},
		"body": map[string]any{
			"elements": elements,
		},
	}
	data, err := json.Marshal(card)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// parseToolFeedbackStep extracts a ToolStepCard from a tool_feedback message.
// The content format (see utils.FormatToolFeedbackMessage) puts the tool name
// on the first line ("🔧 `name`" or "🔧 name") and the JSON args preview in a
// ```json ... ``` code block. The step always starts in "running" status.
func parseToolFeedbackStep(content string) ToolStepCard {
	step := ToolStepCard{Status: "running"}

	firstLine := content
	if idx := strings.Index(content, "\n"); idx >= 0 {
		firstLine = content[:idx]
	}
	firstLine = strings.TrimSpace(firstLine)
	firstLine = strings.TrimPrefix(firstLine, "\U0001f527") // 🔧
	firstLine = strings.TrimSpace(firstLine)
	firstLine = strings.Trim(firstLine, "`")
	step.Name = strings.TrimSpace(firstLine)

	// Extract the JSON args preview code block if present.
	if start := strings.Index(content, "```json"); start >= 0 {
		start += len("```json")
		if end := strings.Index(content[start:], "```"); end >= 0 {
			args := strings.TrimSpace(content[start : start+end])
			if args != "" {
				step.Args = args
			}
		}
	}
	return step
}

// hasRunningStep reports whether any step is still in "running" status.
func hasRunningStep(steps []ToolStepCard) bool {
	for _, s := range steps {
		if s.Status == "running" {
			return true
		}
	}
	return false
}

// markLastRunningStepCompleted flips the last "running" step to "completed"
// and attaches a truncated result summary (≤200 runes) taken from the message
// that follows the tool execution.
func markLastRunningStepCompleted(steps *[]ToolStepCard, resultContent string) {
	if steps == nil {
		return
	}
	for i := len(*steps) - 1; i >= 0; i-- {
		if (*steps)[i].Status == "running" {
			(*steps)[i].Status = "completed"
			(*steps)[i].Result = truncateRunes(strings.TrimSpace(resultContent), 200)
			return
		}
	}
}

// toggleThoughtValue is the card callback action name used by the deep
// thinking card toggle button (Phase 3).
const toggleThoughtValue = "toggle_thought"

// withCardActions appends a callback button actions section to an existing
// card JSON (top-level "actions"). The button toggles the thought panel via a
// card.action.trigger callback. expanded controls the button label ("收拢思考"
// when the panel is currently expanded; "展开思考" / "展开完整思考" when
// collapsed — final cards use "展开完整思考"). The callback value carries
// {action: "toggle_thought", chat_id, msg_id}.
func withCardActions(cardContent string, chatID, msgID string, expanded, final bool) (string, error) {
	var card map[string]any
	if err := json.Unmarshal([]byte(cardContent), &card); err != nil {
		return "", err
	}

	label := "收拢思考"
	if !expanded {
		label = "展开思考"
		if final {
			label = "展开完整思考"
		}
	}

	// value carries chat_id and (when known) msg_id. At create time the
	// message id is not yet returned, so it is omitted and the card callback
	// handler falls back to CardAction.OpenMessageID — this lets the toggle
	// button be attached during the create itself (P2-2: one-shot create, no
	// extra PATCH just to append the button).
	value := map[string]any{
		"action":  toggleThoughtValue,
		"chat_id": chatID,
	}
	if msgID != "" {
		value["msg_id"] = msgID
	}

	// Feishu card JSON 2.0: NO top-level "actions", NO "tag":"action"
	// container (removed in 2.0) — buttons are plain body.elements, and
	// the callback config field is "behaviors" (array), not "behavior".
	body, ok := card["body"].(map[string]any)
	if !ok {
		return "", fmt.Errorf("card has no body object")
	}
	elements, ok := body["elements"].([]map[string]any)
	if !ok {
		// fallback for JSON-decoded []any
		raw, ok := body["elements"].([]any)
		if !ok {
			return "", fmt.Errorf("card body has no elements array")
		}
		for _, e := range raw {
			if em, ok := e.(map[string]any); ok {
				elements = append(elements, em)
			}
		}
	}
	elements = append(elements, map[string]any{
		"tag": "button",
		"text": map[string]any{
			"tag":     "plain_text",
			"content": label,
		},
		"type": "primary",
		"behaviors": []map[string]any{
			{
				"type":  "callback",
				"value": value,
			},
		},
	})
	body["elements"] = elements

	data, err := json.Marshal(card)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// setCardPanelExpanded updates the collapsible_panel element's expanded
// attribute in an existing card JSON. It walks body.elements for the first
// element with tag "collapsible_panel" and sets its "expanded" field. If the
// card cannot be parsed or no panel is found, the original content is returned
// unchanged (no error) so the card stays valid.
func setCardPanelExpanded(cardContent string, expanded bool) string {
	var card map[string]any
	if err := json.Unmarshal([]byte(cardContent), &card); err != nil {
		return cardContent
	}
	body, ok := card["body"].(map[string]any)
	if !ok {
		return cardContent
	}
	elements, ok := body["elements"].([]any)
	if !ok {
		return cardContent
	}
	for _, el := range elements {
		m, ok := el.(map[string]any)
		if !ok {
			continue
		}
		if tag, _ := m["tag"].(string); tag == "collapsible_panel" {
			m["expanded"] = expanded
			break
		}
	}
	data, err := json.Marshal(card)
	if err != nil {
		return cardContent
	}
	return string(data)
}
