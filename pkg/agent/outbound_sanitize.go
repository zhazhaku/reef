// Reef - Ultra-lightweight personal AI agent
// Inspired by and based on nanobot: https://github.com/HKUDS/nanobot
// License: MIT
//
// Copyright (c) 2026 Reef contributors

package agent

import (
	"regexp"
	"strings"
)

// Internal-context markers that must never leak to end-user channels. When
// the LLM returns a degenerate final content that echoes the inbound reply
// wrapper (e.g. after a transient network failure, retry scheduling or a
// bad model completion) we strip these markers before publishing, otherwise
// users receive raw "[replied_message ...]/[current_message]..." text.
var (
	repliedMessageBlockRe = regexp.MustCompile(`(?s)\[replied_message[^\]]*\].*?\[/replied_message\]`)
	currentMessageBlockRe = regexp.MustCompile(`(?s)\[current_message\](.*?)\[/current_message\]`)
	toolUseBlockRe        = regexp.MustCompile(`(?s)\[tool_use:[^\]]*\]`)
	toolResultBlockRe     = regexp.MustCompile(`(?s)\[tool_result[^\]]*\]`)
	toolResultEchoRe      = regexp.MustCompile(`(?s)\[tool_result for[^\]]*\][^\[]*`)
	repliedImageRe        = regexp.MustCompile(`(?s)\[replied (image|file|audio|video|interactive card|message content unavailable)\]`)
	actionBlockRe         = regexp.MustCompile(`(?s)\[Action[^\]]*\]`)
)

// sanitizeOutboundContent removes internal conversation-context wrappers and
// tool-call echoes from content destined for an end-user channel. It returns
// the cleaned text; when nothing meaningful remains it returns "".
func sanitizeOutboundContent(content string) string {
	if content == "" {
		return ""
	}
	original := content

	// 1. Extract [current_message] body when the whole payload is a wrapper.
	if strings.Contains(content, "[current_message]") {
		if m := currentMessageBlockRe.FindStringSubmatch(content); len(m) == 2 {
			inner := strings.TrimSpace(m[1])
			if inner != "" && looksLikeInternalPayload(content) {
				content = inner
			}
		}
	}

	// 2. Drop whole replied_message blocks.
	content = repliedMessageBlockRe.ReplaceAllString(content, "")
	// 3. Drop leftover replied placeholders.
	content = repliedImageRe.ReplaceAllString(content, "")
	// 4. Drop tool call / tool result echoes.
	content = toolResultEchoRe.ReplaceAllString(content, "")
	content = toolResultBlockRe.ReplaceAllString(content, "")
	content = toolUseBlockRe.ReplaceAllString(content, "")

	// 5. Clean Action blocks used by some providers.
	content = actionBlockRe.ReplaceAllString(content, "")

	// 6. Collapse blank lines and trim.
	lines := make([]string, 0, len(content))
	for _, ln := range strings.Split(content, "\n") {
		if strings.TrimSpace(ln) != "" {
			lines = append(lines, strings.TrimSpace(ln))
		}
	}
	cleaned := strings.Join(lines, "\n")
	cleaned = strings.TrimSpace(cleaned)

	// If everything was stripped, return "" so the caller can fall back to a
	// friendly notice instead of sending the raw internal payload.
	if cleaned == "" && original != "" {
		return ""
	}
	return cleaned
}

// looksLikeInternalPayload reports whether s is dominated by the internal
// replied_message/current_message wrapper (i.e. the LLM echoed the inbound
// packaging verbatim instead of answering).
func looksLikeInternalPayload(s string) bool {
	tagCount := 0
	tagCount += strings.Count(s, "[replied_message")
	tagCount += strings.Count(s, "[/replied_message]")
	tagCount += strings.Count(s, "[current_message]")
	tagCount += strings.Count(s, "[/current_message]")
	if tagCount >= 2 {
		return true
	}
	// Tolerate an answer that merely quotes part of the wrapper in prose:
	// only treat as internal when the payload starts with the header.
	trimmed := strings.TrimSpace(s)
	return strings.HasPrefix(trimmed, "[replied_message") ||
		strings.HasPrefix(trimmed, "[current_message]")
}
