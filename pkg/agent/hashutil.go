// Reef - Ultra-lightweight personal AI agent
// Inspired by and based on nanobot: https://github.com/HKUDS/nanobot
// License: MIT
//
// Copyright (c) 2026 Reef contributors

package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/zhazhaku/reef/pkg/providers"
)

// shortHash returns the first 8 hex chars of sha256(s). Empty string stays empty.
//
// Why 8 chars: the purpose is *change detection in logs*, not cryptographic
// identity. 32 bits makes an accidental collision between two adjacent turns
// negligible while keeping grep output readable.
func shortHash(s string) string {
	if s == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])[:8]
}

// shortHashMessages hashes the structural shape of a message slice:
// role + content + tool_call ids + tool_call_id, in order.
//
// Deliberately NOT hashed: ReasoningContent / ThoughtSignature / Media.
// Those either fluctuate per turn or are provider-internal, and hashing them
// would make the value noisy — hiding exactly what we want to observe:
// "did the cached history prefix change?"
func shortHashMessages(msgs []providers.Message) string {
	if len(msgs) == 0 {
		return ""
	}
	var b strings.Builder
	for _, m := range msgs {
		b.WriteString(m.Role)
		b.WriteByte(0)
		b.WriteString(m.Content)
		b.WriteByte(0)
		for _, tc := range m.ToolCalls {
			b.WriteString(tc.ID)
			b.WriteByte(1)
		}
		b.WriteString(m.ToolCallID)
		b.WriteByte(2)
	}
	return shortHash(b.String())
}
