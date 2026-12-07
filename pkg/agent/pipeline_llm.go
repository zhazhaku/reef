// Reef - Ultra-lightweight personal AI agent

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/zhazhaku/reef/pkg/constants"
	"github.com/zhazhaku/reef/pkg/logger"
	"github.com/zhazhaku/reef/pkg/providers"
)

// CallLLM performs an LLM call with fallback support, hook invocation, and retry logic.
// It handles PreLLM setup, the actual LLM invocation with retry, and AfterLLM processing.
// Returns Control indicating what the coordinator should do next.
func (p *Pipeline) CallLLM(
	ctx context.Context,
	turnCtx context.Context,
	ts *turnState,
	exec *turnExecution,
	iteration int,
) (Control, error) {
	// 预算入口闸：已到/超上限就一个字节都不再发出去。
	//
	// 放在函数最顶上 —— 早于任何 p.al / ts / exec 的解引用。这样「已超限时
	// 连请求都构造不出来」是结构性保证而不是约定（T6 用 nil ts/exec 验证：
	// 能返回 ErrBudgetExceeded 且不 panic，就说明它真的没往下走）。
	if budget := budgetFromAny(ctx, turnCtx); budget != nil && budget.Exhausted() {
		return ControlBreak, fmt.Errorf("%w: used=%d limit=%d (pre-call)",
			ErrBudgetExceeded, budget.Used(), budget.Limit)
	}
	al := p.al
	maxMediaSize := p.Cfg.Agents.Defaults.GetMaxMediaSize()

	// PreLLM: resolve media refs (except on iteration 1 where user media is already resolved)
	if iteration > 1 {
		exec.messages = resolveMediaRefs(exec.messages, p.MediaStore, maxMediaSize)
	}

	// PreLLM: graceful terminal handling
	exec.gracefulTerminal, _ = ts.gracefulInterruptRequested()
	exec.providerToolDefs = ts.agent.Tools.ToProviderDefs()

	// Native web search support
	webSearchEnabled := al.cfg.Tools.IsToolEnabled("web")
	exec.useNativeSearch = webSearchEnabled && al.cfg.Tools.Web.PreferNative &&
		func() bool {
			if ns, ok := ts.agent.Provider.(providers.NativeSearchCapable); ok {
				return ns.SupportsNativeSearch()
			}
			return false
		}()

	if exec.useNativeSearch {
		filtered := make([]providers.ToolDefinition, 0, len(exec.providerToolDefs))
		for _, td := range exec.providerToolDefs {
			if td.Function.Name != "web_search" {
				filtered = append(filtered, td)
			}
		}
		exec.providerToolDefs = filtered
	}

	exec.callMessages = exec.messages
	if exec.gracefulTerminal {
		exec.callMessages = append(append([]providers.Message(nil), exec.messages...), ts.interruptHintMessage())
		exec.providerToolDefs = nil
		ts.markGracefulTerminalUsed()
	}

	exec.llmOpts = map[string]any{
		"max_tokens":       ts.agent.MaxTokens,
		"temperature":      ts.agent.Temperature,
		"prompt_cache_key": ts.agent.ID,
	}
	if exec.useNativeSearch {
		exec.llmOpts["native_search"] = true
	}
	if ts.agent.ThinkingLevel != ThinkingOff {
		if tc, ok := ts.agent.Provider.(providers.ThinkingCapable); ok && tc.SupportsThinking() {
			exec.llmOpts["thinking_level"] = string(ts.agent.ThinkingLevel)
		} else {
			logger.WarnCF("agent", "thinking_level is set but current provider does not support it, ignoring",
				map[string]any{"agent_id": ts.agent.ID, "thinking_level": string(ts.agent.ThinkingLevel)})
		}
	}

	exec.llmModel = exec.activeModel

	// BeforeLLM hook
	if p.Hooks != nil {
		llmReq, decision := p.Hooks.BeforeLLM(turnCtx, &LLMHookRequest{
			Meta:             ts.eventMeta("runTurn", "turn.llm.request"),
			Context:          cloneTurnContext(ts.turnCtx),
			Model:            exec.llmModel,
			Messages:         exec.callMessages,
			Tools:            exec.providerToolDefs,
			Options:          exec.llmOpts,
			GracefulTerminal: exec.gracefulTerminal,
		})
		switch decision.normalizedAction() {
		case HookActionContinue, HookActionModify:
			if llmReq != nil {
				exec.llmModel = llmReq.Model
				exec.callMessages = llmReq.Messages
				exec.providerToolDefs = llmReq.Tools
				exec.llmOpts = llmReq.Options
			}
		case HookActionAbortTurn:
			exec.abortedByHook = true
			return ControlBreak, nil
		case HookActionHardAbort:
			_ = ts.requestHardAbort()
			exec.abortedByHardAbort = true
			return ControlBreak, nil
		}
	}

	al.emitEvent(
		EventKindLLMRequest,
		ts.eventMeta("runTurn", "turn.llm.request"),
		LLMRequestPayload{
			Model:         exec.llmModel,
			MessagesCount: len(exec.callMessages),
			ToolsCount:    len(exec.providerToolDefs),
			MaxTokens:     ts.agent.MaxTokens,
			Temperature:   ts.agent.Temperature,
		},
	)

	logger.DebugCF("agent", "LLM request",
		map[string]any{
			"agent_id":           ts.agent.ID,
			"turn_id":            ts.turnID,
			"iteration":          iteration,
			"model":              exec.llmModel,
			"messages_count":     len(exec.callMessages),
			"tools_count":        len(exec.providerToolDefs),
			"max_tokens":         ts.agent.MaxTokens,
			"temperature":        ts.agent.Temperature,
			"system_prompt_len":  len(exec.callMessages[0].Content),
			"system_prompt_sha8": shortHash(exec.callMessages[0].Content),
		})
	logger.DebugCF("agent", "Full LLM request",
		map[string]any{
			"iteration":     iteration,
			"messages_json": formatMessagesForLog(exec.callMessages),
			"tools_json":    formatToolsForLog(exec.providerToolDefs),
		})

	// LLM call closure with fallback support
	callLLM := func(messagesForCall []providers.Message, toolDefsForCall []providers.ToolDefinition) (*providers.LLMResponse, error) {
		providerCtx, providerCancel := context.WithCancel(turnCtx)
		ts.setProviderCancel(providerCancel)
		defer func() {
			providerCancel()
			ts.clearProviderCancel(providerCancel)
		}()

		al.activeRequests.Add(1)
		defer al.activeRequests.Done()

		if len(exec.activeCandidates) > 1 && p.Fallback != nil {
			fbResult, fbErr := p.Fallback.Execute(
				providerCtx,
				exec.activeCandidates,
				func(ctx context.Context, provider, model string) (*providers.LLMResponse, error) {
					candidateProvider := exec.activeProvider
					if cp, ok := ts.agent.CandidateProviders[providers.ModelKey(provider, model)]; ok {
						candidateProvider = cp
					}
					// Use ChatStream (streaming) when available to avoid response-header timeouts
					// on slow-to-respond APIs (e.g., mimo-pro). ChatStream sends stream: true so the
					// server returns HTTP headers immediately, then streams tokens.
					if sp, ok := candidateProvider.(providers.StreamingProvider); ok {
						return sp.ChatStream(ctx, messagesForCall, toolDefsForCall, model, exec.llmOpts, nil)
					}
					return candidateProvider.Chat(ctx, messagesForCall, toolDefsForCall, model, exec.llmOpts)
				},
			)
			if fbErr != nil {
				return nil, fbErr
			}
			if fbResult.Provider != "" && len(fbResult.Attempts) > 0 {
				logger.InfoCF(
					"agent",
					fmt.Sprintf("Fallback: succeeded with %s/%s after %d attempts",
						fbResult.Provider, fbResult.Model, len(fbResult.Attempts)+1),
					map[string]any{"agent_id": ts.agent.ID, "iteration": iteration},
				)
			}
			return fbResult.Response, nil
		}
		if sp, ok := exec.activeProvider.(providers.StreamingProvider); ok {
			return sp.ChatStream(providerCtx, messagesForCall, toolDefsForCall, exec.llmModel, exec.llmOpts, nil)
		}
		return exec.activeProvider.Chat(providerCtx, messagesForCall, toolDefsForCall, exec.llmModel, exec.llmOpts)
	}

	// Retry loop
	var err error
	maxRetries := 2
	if p.Cfg != nil && p.Cfg.Agents.Defaults.LLMRetryMaxAttempts > 0 {
		maxRetries = p.Cfg.Agents.Defaults.LLMRetryMaxAttempts
	}
	baseDelay := 5 * time.Second
	if p.Cfg != nil && p.Cfg.Agents.Defaults.LLMRetryBaseDelaySeconds > 0 {
		baseDelay = time.Duration(p.Cfg.Agents.Defaults.LLMRetryBaseDelaySeconds) * time.Second
	}
	scheduledInterval := 10 * time.Minute
	if p.Cfg != nil && p.Cfg.Agents.Defaults.ScheduledRetryIntervalMinutes > 0 {
		scheduledInterval = time.Duration(p.Cfg.Agents.Defaults.ScheduledRetryIntervalMinutes) * time.Minute
	}
	llmCallStart := time.Now()
	for retry := 0; retry <= maxRetries; retry++ {
		exec.response, err = callLLM(exec.callMessages, exec.providerToolDefs)
		if err == nil {
			break
		}
		if ts.hardAbortRequested() && errors.Is(err, context.Canceled) {
			_ = ts.requestHardAbort()
			exec.abortedByHardAbort = true
			return ControlBreak, nil
		}

		// Retry without media if vision is unsupported
		if hasMediaRefs(exec.callMessages) && isVisionUnsupportedError(err) && retry < maxRetries {
			al.emitEvent(
				EventKindLLMRetry,
				ts.eventMeta("runTurn", "turn.llm.retry"),
				LLMRetryPayload{
					Attempt:    retry + 1,
					MaxRetries: maxRetries,
					Reason:     "vision_unsupported",
					Error:      err.Error(),
					Backoff:    0,
				},
			)
			logger.WarnCF("agent", "Vision unsupported, retrying without media", map[string]any{
				"error": err.Error(),
				"retry": retry,
			})
			exec.callMessages = stripMessageMedia(exec.callMessages)
			exec.messages = stripMessageMedia(exec.messages)
			if !ts.opts.NoHistory {
				exec.history = stripMessageMedia(exec.history)
				ts.agent.Sessions.SetHistory(ts.sessionKey, exec.history)
				for i := range ts.persistedMessages {
					ts.persistedMessages[i].Media = nil
				}
				ts.refreshRestorePointFromSession(ts.agent)
			}
			continue
		}

		errMsg := strings.ToLower(err.Error())
		isTimeoutError := errors.Is(err, context.DeadlineExceeded) ||
			strings.Contains(errMsg, "deadline exceeded") ||
			strings.Contains(errMsg, "client.timeout") ||
			strings.Contains(errMsg, "timed out") ||
			strings.Contains(errMsg, "timeout exceeded")

		isContextError := !isTimeoutError && (strings.Contains(errMsg, "context_length_exceeded") ||
			strings.Contains(errMsg, "context window") ||
			strings.Contains(errMsg, "context_window") ||
			strings.Contains(errMsg, "maximum context length") ||
			strings.Contains(errMsg, "token limit") ||
			strings.Contains(errMsg, "too many tokens") ||
			strings.Contains(errMsg, "max_tokens") ||
			strings.Contains(errMsg, "invalidparameter") ||
			strings.Contains(errMsg, "prompt is too long") ||
			strings.Contains(errMsg, "request too large"))

		if isTimeoutError && retry < maxRetries {
			backoff := time.Duration(retry+1) * baseDelay
			al.emitEvent(
				EventKindLLMRetry,
				ts.eventMeta("runTurn", "turn.llm.retry"),
				LLMRetryPayload{
					Attempt:    retry + 1,
					MaxRetries: maxRetries,
					Reason:     "timeout",
					Error:      err.Error(),
					Backoff:    backoff,
				},
			)
			logger.WarnCF("agent", "Timeout error, retrying after backoff", map[string]any{
				"error":   err.Error(),
				"retry":   retry,
				"backoff": backoff.String(),
			})
			if sleepErr := sleepWithContext(turnCtx, backoff); sleepErr != nil {
				if ts.hardAbortRequested() {
					_ = ts.requestHardAbort()
					return ControlBreak, nil
				}
				err = sleepErr
				break
			}
			continue
		}

		if isContextError && retry < maxRetries && !ts.opts.NoHistory {
			al.emitEvent(
				EventKindLLMRetry,
				ts.eventMeta("runTurn", "turn.llm.retry"),
				LLMRetryPayload{
					Attempt:    retry + 1,
					MaxRetries: maxRetries,
					Reason:     "context_limit",
					Error:      err.Error(),
				},
			)
			logger.WarnCF(
				"agent",
				"Context window error detected, attempting compression",
				map[string]any{
					"error": err.Error(),
					"retry": retry,
				},
			)

			if retry == 0 && !constants.IsInternalChannel(ts.channel) {
				al.bus.PublishOutbound(ctx, outboundMessageForTurn(
					ts,
					"Context window exceeded. Compressing history and retrying...",
				))
			}

			if compactErr := p.ContextManager.Compact(ctx, &CompactRequest{
				SessionKey: ts.sessionKey,
				Reason:     ContextCompressReasonRetry,
				Budget:     ts.agent.ContextWindow,
				MaxTokens:  ts.agent.MaxTokens,
			}); compactErr != nil {
				logger.WarnCF("agent", "Context overflow compact failed", map[string]any{
					"session_key": ts.sessionKey,
					"error":       compactErr.Error(),
				})
			}
			ts.refreshRestorePointFromSession(ts.agent)
			if asmResp, asmErr := p.ContextManager.Assemble(ctx, &AssembleRequest{
				SessionKey: ts.sessionKey,
				Budget:     ts.agent.ContextWindow,
				MaxTokens:  ts.agent.MaxTokens,
			}); asmErr == nil && asmResp != nil {
				exec.history = asmResp.History
				exec.summary = asmResp.Summary
			}
			exec.messages = ts.agent.ContextBuilder.BuildMessagesFromPrompt(
				promptBuildRequestForTurn(ts, exec.history, exec.summary, "", nil),
			)
			exec.callMessages = exec.messages
			if exec.gracefulTerminal {
				msgs := append([]providers.Message(nil), exec.messages...)
				exec.callMessages = append(msgs, ts.interruptHintMessage())
			}
			continue
		}

		// Generic transient error (connection abort, reset, broken pipe, etc.)
		isTransient := providers.IsRetryable(err)
		if isTransient && retry < maxRetries {
			backoff := time.Duration(retry+1) * baseDelay
			al.emitEvent(
				EventKindLLMRetry,
				ts.eventMeta("runTurn", "turn.llm.retry"),
				LLMRetryPayload{
					Attempt:    retry + 1,
					MaxRetries: maxRetries,
					Reason:     "transient",
					Error:      err.Error(),
					Backoff:    backoff,
				},
			)
			logger.WarnCF("agent", "Transient network error, retrying after backoff", map[string]any{
				"error":   err.Error(),
				"retry":   retry,
				"backoff": backoff.String(),
			})
			if sleepErr := sleepWithContext(turnCtx, backoff); sleepErr != nil {
				if ts.hardAbortRequested() {
					_ = ts.requestHardAbort()
					return ControlBreak, nil
				}
				err = sleepErr
				break
			}
			continue
		}
		break
	}

	// If all retries exhausted and the error is retryable, schedule a re-attempt
	if err != nil && providers.IsRetryable(err) && !ts.hardAbortRequested() {
		logger.WarnCF("agent", "All LLM retries exhausted, scheduling re-attempt", map[string]any{
			"error":       err.Error(),
			"max_retries": maxRetries,
			"interval":    scheduledInterval.String(),
			"session_key": ts.sessionKey,
		})
		al.emitEvent(
			EventKindLLMRetry,
			ts.eventMeta("runTurn", "turn.llm.retry"),
			LLMRetryPayload{
				Attempt:    maxRetries + 1,
				MaxRetries: maxRetries,
				Reason:     "scheduled",
				Error:      err.Error(),
				Backoff:    scheduledInterval,
			},
		)
	}

	if err != nil {
		al.emitEvent(
			EventKindError,
			ts.eventMeta("runTurn", "turn.error"),
			ErrorPayload{
				Stage:   "llm",
				Message: err.Error(),
			},
		)
		logger.ErrorCF("agent", "LLM call failed",
			map[string]any{
				"agent_id":  ts.agent.ID,
				"iteration": iteration,
				"model":     exec.llmModel,
				"error":     err.Error(),
			})
		return ControlBreak, fmt.Errorf("LLM call failed after retries: %w", err)
	}

	// 预算扣费：拿到 usage 之后、返回内容之前。
	//
	// Charge 内部是「先记账再判断」：超限那一次的 token 也真花掉了，必须
	// 计入（T5 锁这条）。同时超限时立刻返回 ErrBudgetExceeded —— 那一次
	// 响应虽然拿到了，但预算已破，继续往下走（工具调用/下一轮）就是继续烧钱。
	if budget := budgetFromAny(ctx, turnCtx); budget != nil && exec.response != nil && exec.response.Usage != nil {
		allowed, used, warn := budget.Charge(int64(exec.response.Usage.TotalTokens))
		if warn {
			logger.WarnCF("agent", "budget warning: 95% consumed", map[string]any{
				"used":     used,
				"limit":    budget.Limit,
				"agent_id": ts.agent.ID,
				"turn_id":  ts.turnID,
			})
		}
		if !allowed {
			return ControlBreak, fmt.Errorf("%w: used=%d limit=%d",
				ErrBudgetExceeded, used, budget.Limit)
		}
	}

	// Repetition loop guard: detect when the LLM gets stuck in a degenerate
	// repetition loop that consumes context budget without producing useful output.
	// Caused by the model entering a toxic repetition state (e.g. 50+ copies of
	// the same phrase), which silently fills the context window and leads to
	// indefinite hang. We abort the turn immediately to preserve context budget.
	if detectRepetitionLoop(exec.response.Content) {
		logger.WarnCF("agent", "Repetition loop detected in LLM response, aborting turn",
			map[string]any{
				"agent_id":    ts.agent.ID,
				"iteration":   iteration,
				"content_len": len(exec.response.Content),
			})
		exec.finalContent = "检测到输出异常（重复循环），已自动中断。请重新提问。"
		return ControlBreak, nil
	}

	// AfterLLM hook
	if p.Hooks != nil {
		llmResp, decision := p.Hooks.AfterLLM(turnCtx, &LLMHookResponse{
			Meta:     ts.eventMeta("runTurn", "turn.llm.response"),
			Context:  cloneTurnContext(ts.turnCtx),
			Model:    exec.llmModel,
			Response: exec.response,
		})
		switch decision.normalizedAction() {
		case HookActionContinue, HookActionModify:
			if llmResp != nil && llmResp.Response != nil {
				exec.response = llmResp.Response
			}
		case HookActionAbortTurn:
			exec.abortedByHook = true
			return ControlBreak, nil
		case HookActionHardAbort:
			_ = ts.requestHardAbort()
			exec.abortedByHardAbort = true
			return ControlBreak, nil
		}
	}

	// Save finishReason to turnState for SubTurn truncation detection
	if innerTS := turnStateFromContext(ctx); innerTS != nil {
		innerTS.SetLastFinishReason(exec.response.FinishReason)
		if exec.response.Usage != nil {
			innerTS.SetLastUsage(exec.response.Usage)
		}
	}

	reasoningContent := responseReasoningContent(exec.response)

	// Accumulate reasoning across iterations for final thought display
	if reasoningContent != "" {
		if exec.reasoningContent != "" {
			exec.reasoningContent += "\n\n"
		}
		exec.reasoningContent += reasoningContent
	}

	shouldPublishPicoToolCallInterim := ts.channel == "pico" && len(exec.response.ToolCalls) > 0
	if shouldPublishPicoToolCallInterim {
		// Pico tool-call turns publish their reasoning/content/tool summary as a
		// structured sequence after the tool-call payload is normalized below.
	} else if ts.channel == "pico" {
		go al.publishPicoReasoning(turnCtx, reasoningContent, ts.chatID)
	} else {
		al.handleReasoning(
			turnCtx,
			reasoningContent,
			ts.channel,
			ts.chatID,
			ts.sessionKey,
		)
	}
	al.emitEvent(
		EventKindLLMResponse,
		ts.eventMeta("runTurn", "turn.llm.response"),
		LLMResponsePayload{
			ContentLen:   len(exec.response.Content),
			ToolCalls:    len(exec.response.ToolCalls),
			HasReasoning: exec.response.Reasoning != "" || exec.response.ReasoningContent != "",
		},
	)

	llmResponseFields := map[string]any{
		"agent_id":       ts.agent.ID,
		"turn_id":        ts.turnID,
		"iteration":      iteration,
		"content_chars":  len(exec.response.Content),
		"tool_calls":     len(exec.response.ToolCalls),
		"reasoning":      exec.response.Reasoning,
		"target_channel": al.targetReasoningChannelID(ts.channel),
		"channel":        ts.channel,
	}
	if exec.response.Usage != nil {
		llmResponseFields["prompt_tokens"] = exec.response.Usage.PromptTokens
		llmResponseFields["completion_tokens"] = exec.response.Usage.CompletionTokens
		llmResponseFields["total_tokens"] = exec.response.Usage.TotalTokens
		hit := exec.response.Usage.PromptCacheHitTokens
		miss := exec.response.Usage.PromptCacheMissTokens
		if hit > 0 || miss > 0 {
			llmResponseFields["cache_hit_tokens"] = hit
			llmResponseFields["cache_miss_tokens"] = miss
			if denom := hit + miss; denom > 0 {
				llmResponseFields["cache_hit_rate"] = float64(hit) / float64(denom)
			}
		}
	}
	llmResponseFields["latency_ms"] = time.Since(llmCallStart).Milliseconds()
	logger.DebugCF("agent", "LLM response", llmResponseFields)

	// Token breakdown probe (token optimization research)
	tokenBreakdown := computeTokenBreakdown(exec.callMessages, exec.providerToolDefs, ts.agent.ContextBuilder.latestCacheMetrics)
	tokenBreakdown["agent_id"] = ts.agent.ID
	tokenBreakdown["turn_id"] = ts.turnID
	tokenBreakdown["iteration"] = iteration
	if exec.response.Usage != nil {
		tokenBreakdown["api_prompt_tokens"] = exec.response.Usage.PromptTokens
		tokenBreakdown["api_completion_tokens"] = exec.response.Usage.CompletionTokens
		tokenBreakdown["api_total_tokens"] = exec.response.Usage.TotalTokens
		// P0：DeepSeek 自动前缀缓存实测值。供应商不返回时（两者皆 0）不写 key，
		// 避免把「未提供」混进「命中率 0%」的统计里。
		hit := exec.response.Usage.PromptCacheHitTokens
		miss := exec.response.Usage.PromptCacheMissTokens
		if hit > 0 || miss > 0 {
			tokenBreakdown["api_cache_hit_tokens"] = hit
			tokenBreakdown["api_cache_miss_tokens"] = miss
			if denom := hit + miss; denom > 0 {
				tokenBreakdown["api_cache_hit_rate"] = float64(hit) / float64(denom)
			}
		}
	}
	logger.InfoCF("agent", "Token breakdown", tokenBreakdown)

	// DeepSeek V4 thinking mode compatibility: clean inline tool call markers
	// (e.g. "[tool_use: name, args: {...}]") from Content. DeepSeek may emit
	// these markers alongside structured ToolCalls; unconditionally strip them
	// to avoid raw markers leaking to users or into cached history.
	// Only promote extracted calls to structured ToolCalls when none exist.
	if !exec.gracefulTerminal {
		extracted, cleanContent := extractInlineToolCalls(exec.response.Content)
		exec.response.Content = cleanContent
		if len(extracted) > 0 && len(exec.response.ToolCalls) == 0 {
			logger.InfoCF("agent", "Promoted extracted inline tool calls (no structured calls present)",
				map[string]any{
					"agent_id":   ts.agent.ID,
					"iteration":  iteration,
					"tool_count": len(extracted),
				})
			exec.response.ToolCalls = extracted
		} else if len(extracted) > 0 {
			logger.DebugCF("agent", "Cleaned inline tool call markers from content (structured calls present)",
				map[string]any{
					"agent_id":      ts.agent.ID,
					"iteration":     iteration,
					"markers_found": len(extracted),
				})
		}
	}

	// No-tool-call path: steering check and direct response
	if len(exec.response.ToolCalls) == 0 || exec.gracefulTerminal {
		responseContent := exec.response.Content
		if responseContent == "" && exec.response.ReasoningContent != "" && ts.channel != "pico" {
			responseContent = exec.response.ReasoningContent
		}
		if steerMsgs := al.dequeueSteeringMessagesForScope(ts.sessionKey); len(steerMsgs) > 0 {
			logger.InfoCF("agent", "Steering arrived after direct LLM response; continuing turn",
				map[string]any{
					"agent_id":       ts.agent.ID,
					"iteration":      iteration,
					"steering_count": len(steerMsgs),
				})
			exec.pendingMessages = append(exec.pendingMessages, steerMsgs...)
			return ControlContinue, nil
		}
		exec.finalContent = responseContent
		logger.InfoCF("agent", "LLM response without tool calls (direct answer)",
			map[string]any{
				"agent_id":      ts.agent.ID,
				"iteration":     iteration,
				"content_chars": len(exec.finalContent),
			})
		return ControlBreak, nil
	}

	// Tool-call path: normalize and prepare for tool execution
	exec.normalizedToolCalls = make([]providers.ToolCall, 0, len(exec.response.ToolCalls))
	for _, tc := range exec.response.ToolCalls {
		exec.normalizedToolCalls = append(exec.normalizedToolCalls, providers.NormalizeToolCall(tc))
	}

	toolNames := make([]string, 0, len(exec.normalizedToolCalls))
	for _, tc := range exec.normalizedToolCalls {
		toolNames = append(toolNames, tc.Name)
	}
	logger.InfoCF("agent", "LLM requested tool calls",
		map[string]any{
			"agent_id":  ts.agent.ID,
			"tools":     toolNames,
			"count":     len(exec.normalizedToolCalls),
			"iteration": iteration,
		})

	exec.allResponsesHandled = len(exec.normalizedToolCalls) > 0
	assistantMsg := providers.Message{
		Role:                    "assistant",
		Content:                 exec.response.Content,
		ReasoningContent:        reasoningContent,
		ReasoningContentPresent: exec.response.ReasoningContentPresent,
	}
	for _, tc := range exec.normalizedToolCalls {
		argumentsJSON, _ := json.Marshal(tc.Arguments)
		toolFeedbackExplanation := toolFeedbackExplanationForToolCall(
			exec.response,
			tc,
			exec.messages,
		)
		extraContent := tc.ExtraContent
		if strings.TrimSpace(toolFeedbackExplanation) != "" {
			if extraContent == nil {
				extraContent = &providers.ExtraContent{}
			}
			extraContent.ToolFeedbackExplanation = toolFeedbackExplanation
		}
		thoughtSignature := ""
		if tc.Function != nil {
			thoughtSignature = tc.Function.ThoughtSignature
		}
		assistantMsg.ToolCalls = append(assistantMsg.ToolCalls, providers.ToolCall{
			ID:   tc.ID,
			Type: "function",
			Name: tc.Name,
			Function: &providers.FunctionCall{
				Name:             tc.Name,
				Arguments:        string(argumentsJSON),
				ThoughtSignature: thoughtSignature,
			},
			ExtraContent:     extraContent,
			ThoughtSignature: thoughtSignature,
		})
	}
	exec.messages = append(exec.messages, assistantMsg)
	if !ts.opts.NoHistory {
		ts.agent.Sessions.AddFullMessage(ts.sessionKey, assistantMsg)
		ts.recordPersistedMessage(assistantMsg)
		ts.ingestMessage(turnCtx, al, assistantMsg)
	}
	if shouldPublishPicoToolCallInterim {
		al.publishPicoToolCallInterim(
			turnCtx,
			ts,
			reasoningContent,
			exec.response.Content,
			assistantMsg.ToolCalls,
		)
	}
	if ts.channel == "ui" && len(assistantMsg.ToolCalls) > 0 {
		// UI channel: publish structured tool_calls (VisibleToolCall JSON) so
		// the UI bridge can emit agent_tool_call steps (阶段 B B1 结构化补齐).
		al.publishUIToolCalls(turnCtx, ts, assistantMsg.ToolCalls)
	}

	return ControlToolLoop, nil
}

// extractInlineToolCalls parses inline tool call markers from LLM content text.
// DeepSeek V4 thinking mode sometimes outputs tool calls as text markers like:
//
//	[tool_use: edit_file, args: {"new_text": "...", "old_text": "...", "path": "..."}]
//
// This function extracts them into structured ToolCall objects and returns the
// remaining content with the markers removed.
func extractInlineToolCalls(content string) ([]providers.ToolCall, string) {
	if content == "" {
		return nil, content
	}

	var toolCalls []providers.ToolCall
	var cleanBuf strings.Builder
	i := 0
	for i < len(content) {
		// Look for [tool_use:
		if strings.HasPrefix(content[i:], "[tool_use:") {
			// Find the matching closing bracket
			start := i + len("[tool_use:")
			// Parse: tool_name, args: {json}]
			rest := content[start:]
			commaIdx := strings.Index(rest, ",")
			if commaIdx == -1 {
				cleanBuf.WriteByte(content[i])
				i++
				continue
			}
			toolName := strings.TrimSpace(rest[:commaIdx])

			argsStart := strings.Index(rest, "args:")
			if argsStart == -1 {
				cleanBuf.WriteByte(content[i])
				i++
				continue
			}
			argsSection := rest[argsStart+len("args:"):]

			// Find the JSON object by tracking brace depth
			trimmed := strings.TrimSpace(argsSection)
			if len(trimmed) == 0 || trimmed[0] != '{' {
				cleanBuf.WriteByte(content[i])
				i++
				continue
			}

			depth := 0
			jsonEnd := -1
			for j := 0; j < len(trimmed); j++ {
				switch trimmed[j] {
				case '{':
					depth++
				case '}':
					depth--
					if depth == 0 {
						jsonEnd = j + 1
						goto foundJSON
					}
				case '"':
					// Skip string content
					k := j + 1
					for k < len(trimmed) {
						if trimmed[k] == '\\' && k+1 < len(trimmed) {
							k += 2
							continue
						}
						if trimmed[k] == '"' {
							j = k
							break
						}
						k++
					}
				}
			}
		foundJSON:

			if jsonEnd == -1 {
				cleanBuf.WriteByte(content[i])
				i++
				continue
			}

			jsonStr := trimmed[:jsonEnd]
			var args map[string]any
			if err := json.Unmarshal([]byte(jsonStr), &args); err != nil {
				// Failed to parse JSON, skip this marker
				cleanBuf.WriteByte(content[i])
				i++
				continue
			}

			// Find the closing ] after the JSON
			afterJSON := trimmed[jsonEnd:]
			closeBracket := strings.Index(afterJSON, "]")
			totalLen := start - i + commaIdx + argsStart + len("args:") + len(argsSection) - len(trimmed) + jsonEnd + closeBracket + 1

			tc := providers.ToolCall{
				ID:   fmt.Sprintf("inline_%d", len(toolCalls)),
				Name: toolName,
				Function: &providers.FunctionCall{
					Name:      toolName,
					Arguments: jsonStr,
				},
				Arguments: args,
			}
			toolCalls = append(toolCalls, tc)

			// Skip past the entire [tool_use: ... ] block
			// Calculate how many chars to skip from position i
			i += totalLen
			if i > len(content) {
				i = len(content)
			}
			continue
		}

		cleanBuf.WriteByte(content[i])
		i++
	}

	cleanContent := strings.TrimSpace(cleanBuf.String())
	return toolCalls, cleanContent
}

// computeTokenBreakdown analyzes callMessages to produce a categorized token
// distribution report for the token optimization research initiative.
// Categories: static system, dynamic context, summary, history, tool defs, reasoning.
func computeTokenBreakdown(
	msgs []providers.Message,
	toolDefs []providers.ToolDefinition,
	cm CacheMetrics,
) map[string]any {
	breakdown := map[string]any{}

	// 1. System message token breakdown (now purely static after P1+P2).
	// Dynamic runtime/summary are in the last user message, not in system.
	if len(msgs) > 0 && msgs[0].Role == "system" {
		sysContent := msgs[0].Content
		breakdown["system_total_chars"] = len(sysContent)
		breakdown["system_total_tokens"] = EstimateMessageTokens(msgs[0])

		// After P1+P2, the entire system message is static.
		// CacheMetrics gives us the authoritative breakdown.
		breakdown["static_chars"] = cm.StaticChars
		breakdown["static_tokens"] = cm.StaticChars * 2 / 5
		breakdown["dynamic_chars"] = cm.DynamicChars
		breakdown["dynamic_tokens"] = cm.DynamicChars * 2 / 5
		breakdown["summary_chars"] = 0 // summary is part of dynamic suffix now
		breakdown["summary_tokens"] = 0

		if len(sysContent) > 0 {
			breakdown["static_pct"] = cm.StaticChars * 100 / len(sysContent)
			breakdown["dynamic_pct"] = cm.DynamicChars * 100 / len(sysContent)
			breakdown["summary_pct"] = 0
		}
	} else {
		breakdown["system_total_chars"] = 0
		breakdown["system_total_tokens"] = 0
		breakdown["static_chars"] = 0
		breakdown["static_tokens"] = 0
		breakdown["dynamic_chars"] = 0
		breakdown["dynamic_tokens"] = 0
		breakdown["summary_chars"] = 0
		breakdown["summary_tokens"] = 0
	}

	// 2. History messages token count
	historyTokens := 0
	reasoningTokens := 0
	historyCount := 0
	for i := 1; i < len(msgs)-1; i++ { // skip system and last user
		msg := msgs[i]
		historyTokens += EstimateMessageTokens(msg)
		if len(msg.ReasoningContent) > 0 {
			reasoningTokens += len(msg.ReasoningContent) * 2 / 5
		}
		historyCount++
	}
	breakdown["history_count"] = historyCount
	breakdown["history_tokens"] = historyTokens
	breakdown["reasoning_tokens"] = reasoningTokens

	// 3. Tool definitions
	toolDefsTokens := EstimateToolDefsTokens(toolDefs)
	breakdown["tool_defs_count"] = len(toolDefs)
	breakdown["tool_defs_tokens"] = toolDefsTokens

	// 4. Current user message
	if len(msgs) > 0 && msgs[len(msgs)-1].Role == "user" {
		breakdown["user_msg_tokens"] = EstimateMessageTokens(msgs[len(msgs)-1])
	}

	// 5. Totals
	totalChars := 0
	for _, m := range msgs {
		totalChars += len(m.Content)
	}
	totalTokens := historyTokens + toolDefsTokens
	if len(msgs) > 0 {
		totalTokens += EstimateMessageTokens(msgs[0]) // system
		if len(msgs) > 1 && msgs[len(msgs)-1].Role == "user" {
			totalTokens += EstimateMessageTokens(msgs[len(msgs)-1])
		}
	}
	breakdown["total_chars"] = totalChars
	breakdown["total_tokens_est"] = totalTokens

	// 6. Cache hit estimate from authoritative CacheMetrics (P1+P2+P5).
	breakdown["cacheable_prefix_tokens_est"] = cm.StaticChars * 2 / 5
	if totalTokens > 0 {
		breakdown["cacheable_pct_est"] = (cm.StaticChars * 2 / 5) * 100 / totalTokens
	}
	breakdown["cache_hit_estimate"] = fmt.Sprintf("%.1f%%", cm.CacheHitEstimate*100)
	breakdown["tool_result_chars"] = cm.ToolResultChars
	breakdown["reasoning_chars"] = cm.ReasoningChars

	return breakdown
}

// detectRepetitionLoop checks whether an LLM response has entered a
// pathological repetition state — the same non-empty line repeated
// consecutively 8+ times. This is a leading indicator of "toxic
// repetition" that silently fills the context window without producing
// useful tool calls or content, eventually causing an indefinite hang.
func detectRepetitionLoop(content string) bool {
	lines := strings.Split(content, "\n")
	if len(lines) < 8 {
		return false
	}
	streak := 0
	var lastLine string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if trimmed == lastLine {
			streak++
			if streak >= 7 { // 8 consecutive identical lines
				return true
			}
		} else {
			streak = 1
			lastLine = trimmed
		}
	}
	return false
}
