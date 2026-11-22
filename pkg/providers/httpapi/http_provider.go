// Reef - Ultra-lightweight personal AI agent
// Inspired by and based on nanobot: https://github.com/HKUDS/nanobot
// License: MIT
//
// Copyright (c) 2026 Reef contributors

package httpapi

import (
	"context"
	"time"

	"github.com/zhazhaku/reef/pkg/providers/openai_compat"
)

type HTTPProvider struct {
	delegate *openai_compat.Provider
}

func NewHTTPProvider(apiKey, apiBase, proxy string) *HTTPProvider {
	return &HTTPProvider{
		delegate: openai_compat.NewProvider(apiKey, apiBase, proxy),
	}
}

func NewHTTPProviderWithMaxTokensField(apiKey, apiBase, proxy, maxTokensField string) *HTTPProvider {
	return NewHTTPProviderWithMaxTokensFieldAndRequestTimeout(apiKey, apiBase, proxy, maxTokensField, "", 0, 0, nil, nil)
}

func NewHTTPProviderWithMaxTokensFieldAndRequestTimeout(
	apiKey, apiBase, proxy, maxTokensField, userAgent string,
	requestTimeoutSeconds int,
	streamIdleTimeoutSeconds int,
	extraBody map[string]any,
	customHeaders map[string]string,
) *HTTPProvider {
	opts := []openai_compat.Option{
		openai_compat.WithMaxTokensField(maxTokensField),
		openai_compat.WithRequestTimeout(time.Duration(requestTimeoutSeconds) * time.Second),
		openai_compat.WithExtraBody(extraBody),
		openai_compat.WithCustomHeaders(customHeaders),
		openai_compat.WithUserAgent(userAgent),
	}
	if streamIdleTimeoutSeconds > 0 {
		opts = append(opts, openai_compat.WithStreamIdleTimeout(time.Duration(streamIdleTimeoutSeconds)*time.Second))
	}
	return &HTTPProvider{
		delegate: openai_compat.NewProvider(
			apiKey,
			apiBase,
			proxy,
			opts...,
		),
	}
}

func (p *HTTPProvider) Chat(
	ctx context.Context,
	messages []Message,
	tools []ToolDefinition,
	model string,
	options map[string]any,
) (*LLMResponse, error) {
	return p.delegate.Chat(ctx, messages, tools, model, options)
}

// ChatStream implements providers.StreamingProvider by delegating to the
// OpenAI-compatible streaming endpoint (SSE with stream: true).
func (p *HTTPProvider) ChatStream(
	ctx context.Context,
	messages []Message,
	tools []ToolDefinition,
	model string,
	options map[string]any,
	onChunk func(accumulated string),
) (*LLMResponse, error) {
	return p.delegate.ChatStream(ctx, messages, tools, model, options, onChunk)
}

func (p *HTTPProvider) GetDefaultModel() string {
	return ""
}

func (p *HTTPProvider) SupportsNativeSearch() bool {
	return p.delegate.SupportsNativeSearch()
}

// SupportsThinking implements providers.ThinkingCapable by forwarding to the
// underlying OpenAI-compatible provider. This makes thinking_level reach the
// request body for DeepSeek hosts (deepseek.com), which support V4 thinking
// mode via {"thinking": {"type": "enabled"}, "reasoning_effort": "high"|"max"}.
func (p *HTTPProvider) SupportsThinking() bool {
	if p == nil || p.delegate == nil {
		return false
	}
	return p.delegate.SupportsThinking()
}

func (p *HTTPProvider) SetProviderName(providerName string) {
	if p == nil || p.delegate == nil {
		return
	}
	p.delegate.SetProviderName(providerName)
}
