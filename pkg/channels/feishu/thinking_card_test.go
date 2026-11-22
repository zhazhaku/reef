package feishu

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/zhazhaku/reef/pkg/config"
)

func TestBuildThinkingCard(t *testing.T) {
	result, err := buildThinkingCard("正在分析需求...\n正在搜索资料...")
	if err != nil {
		t.Fatalf("buildThinkingCard failed: %v", err)
	}

	var m map[string]any
	if err := json.Unmarshal([]byte(result), &m); err != nil {
		t.Fatalf("Invalid JSON: %v", err)
	}

	// Check schema
	if m["schema"] != "2.0" {
		t.Errorf("Expected schema 2.0, got %v", m["schema"])
	}

	// Check header
	header, ok := m["header"].(map[string]any)
	if !ok {
		t.Fatal("Missing header")
	}
	title, ok := header["title"].(map[string]any)
	if !ok {
		t.Fatal("Missing header.title")
	}
	if title["content"] != "💭 思考过程" {
		t.Errorf("Expected header title '💭 思考过程', got %v", title["content"])
	}
	if header["template"] != "blue" {
		t.Errorf("Expected blue template, got %v", header["template"])
	}

	// Check body has markdown with reasoning
	body := m["body"].(map[string]any)
	elements := body["elements"].([]any)
	if len(elements) != 1 {
		t.Fatalf("Expected 1 element, got %d", len(elements))
	}
	e0 := elements[0].(map[string]any)
	if e0["tag"] != "markdown" {
		t.Errorf("Expected markdown element, got %s", e0["tag"])
	}
	if !strings.Contains(e0["content"].(string), "正在分析需求") {
		t.Errorf("Content missing reasoning text")
	}

	t.Logf("Thinking card JSON:\n%s", result)
}

func TestBuildFinalCard(t *testing.T) {
	answer := "**最终回复**\n\n分析结果：没有问题。"
	reasoning := "第一步检查了配置，第二步检查了代码，第三步验证了数据流。"

	result, err := buildFinalCard(answer, reasoning)
	if err != nil {
		t.Fatalf("buildFinalCard failed: %v", err)
	}

	var m map[string]any
	if err := json.Unmarshal([]byte(result), &m); err != nil {
		t.Fatalf("Invalid JSON: %v", err)
	}

	if m["schema"] != "2.0" {
		t.Errorf("Expected schema 2.0, got %v", m["schema"])
	}

	body := m["body"].(map[string]any)
	elements := body["elements"].([]any)

	// Should have: markdown (answer), markdown (reasoning summary)
	if len(elements) != 2 {
		t.Fatalf("Expected 2 elements (markdown, markdown), got %d", len(elements))
	}

	e0 := elements[0].(map[string]any)
	if e0["tag"] != "markdown" {
		t.Errorf("First element should be markdown (answer), got %s", e0["tag"])
	}
	if e0["content"] != answer {
		t.Errorf("Answer content mismatch")
	}

	e1 := elements[1].(map[string]any)
	if e1["tag"] != "markdown" {
		t.Errorf("Second element should be markdown (reasoning), got %s", e1["tag"])
	}
	if !strings.Contains(e1["content"].(string), "💭") || !strings.Contains(e1["content"].(string), "思考过程") {
		t.Errorf("Second element missing thinking label, got: %s", e1["content"].(string))
	}

	t.Logf("Final card JSON:\n%s", result)
}

func TestBuildFinalCardNoReasoning(t *testing.T) {
	result, err := buildFinalCard("just answer", "")
	if err != nil {
		t.Fatalf("buildFinalCard failed: %v", err)
	}

	var m map[string]any
	json.Unmarshal([]byte(result), &m)

	body := m["body"].(map[string]any)
	elements := body["elements"].([]any)

	// No reasoning → only markdown element
	if len(elements) != 1 {
		t.Errorf("Expected 1 element when no reasoning, got %d", len(elements))
	}
}

func TestBuildThinkingCardTruncation(t *testing.T) {
	// Build a very long reasoning string
	longReasoning := strings.Repeat("这是一个很长的思考过程文本。", 300) // ~4500 runes

	result, err := buildThinkingCard(longReasoning)
	if err != nil {
		t.Fatalf("buildThinkingCard failed: %v", err)
	}

	var m map[string]any
	json.Unmarshal([]byte(result), &m)

	body := m["body"].(map[string]any)
	elements := body["elements"].([]any)
	content := elements[0].(map[string]any)["content"].(string)

	runes := []rune(content)
	if len(runes) > 4500 {
		t.Errorf("Thinking content should be truncated to 4500 runes, got %d", len(runes))
	}
}

func TestBuildDeepThinkingCard(t *testing.T) {
	result, err := buildDeepThinkingCard("逐步分析中...\n继续推理...", true)
	if err != nil {
		t.Fatalf("buildDeepThinkingCard failed: %v", err)
	}

	var m map[string]any
	if err := json.Unmarshal([]byte(result), &m); err != nil {
		t.Fatalf("Invalid JSON: %v", err)
	}

	if m["schema"] != "2.0" {
		t.Errorf("Expected schema 2.0, got %v", m["schema"])
	}

	// Card header should be the deep thinking title.
	header, ok := m["header"].(map[string]any)
	if !ok {
		t.Fatal("Missing header")
	}
	title, ok := header["title"].(map[string]any)
	if !ok {
		t.Fatal("Missing header.title")
	}
	if title["content"] != "🤔 深度思考" {
		t.Errorf("Expected header title '🤔 深度思考', got %v", title["content"])
	}

	// Body should contain exactly one collapsible_panel element.
	body := m["body"].(map[string]any)
	elements := body["elements"].([]any)
	if len(elements) != 1 {
		t.Fatalf("Expected 1 element, got %d", len(elements))
	}
	panel := elements[0].(map[string]any)
	if panel["tag"] != "collapsible_panel" {
		t.Fatalf("Expected collapsible_panel element, got %s", panel["tag"])
	}
	if panel["expanded"] != true {
		t.Errorf("Expected expanded=true while thinking, got %v", panel["expanded"])
	}

	// Panel header should carry the thinking-process title.
	panelHeader, ok := panel["header"].(map[string]any)
	if !ok {
		t.Fatal("Missing collapsible_panel.header")
	}
	panelTitle, ok := panelHeader["title"].(map[string]any)
	if !ok {
		t.Fatal("Missing collapsible_panel.header.title")
	}
	if panelTitle["content"] != "💭 思考过程" {
		t.Errorf("Expected panel header title '💭 思考过程', got %v", panelTitle["content"])
	}

	// Panel body should contain the reasoning markdown.
	panelElements := panel["elements"].([]any)
	if len(panelElements) != 1 {
		t.Fatalf("Expected 1 panel element, got %d", len(panelElements))
	}
	pe := panelElements[0].(map[string]any)
	if pe["tag"] != "markdown" {
		t.Errorf("Expected markdown panel element, got %s", pe["tag"])
	}
	if !strings.Contains(pe["content"].(string), "逐步分析中") {
		t.Errorf("Panel content missing reasoning text")
	}

	t.Logf("Deep thinking card JSON:\n%s", result)
}

func TestBuildDeepThinkingCardTruncation(t *testing.T) {
	longReasoning := strings.Repeat("这是一个很长的思考过程文本。", 300) // ~4500 runes

	result, err := buildDeepThinkingCard(longReasoning, true)
	if err != nil {
		t.Fatalf("buildDeepThinkingCard failed: %v", err)
	}

	var m map[string]any
	json.Unmarshal([]byte(result), &m)
	body := m["body"].(map[string]any)
	elements := body["elements"].([]any)
	panel := elements[0].(map[string]any)
	panelElements := panel["elements"].([]any)
	content := panelElements[0].(map[string]any)["content"].(string)

	runes := []rune(content)
	if len(runes) > 4500 {
		t.Errorf("Deep thinking content should be truncated to 4500 runes, got %d", len(runes))
	}
}

func TestBuildDeepFinalCard(t *testing.T) {
	answer := "**最终回复**\n\n没有问题。"
	reasoning := "第一步检查配置，第二步验证数据流。"

	result, err := buildDeepFinalCard(answer, reasoning)
	if err != nil {
		t.Fatalf("buildDeepFinalCard failed: %v", err)
	}

	var m map[string]any
	if err := json.Unmarshal([]byte(result), &m); err != nil {
		t.Fatalf("Invalid JSON: %v", err)
	}

	if m["schema"] != "2.0" {
		t.Errorf("Expected schema 2.0, got %v", m["schema"])
	}

	// Card header should be the deep thinking title.
	header, ok := m["header"].(map[string]any)
	if !ok {
		t.Fatal("Missing header")
	}
	title, ok := header["title"].(map[string]any)
	if !ok {
		t.Fatal("Missing header.title")
	}
	if title["content"] != "🤔 深度思考" {
		t.Errorf("Expected header title '🤔 深度思考', got %v", title["content"])
	}

	// Body should have 2 top-level elements: answer markdown + collapsible_panel.
	body := m["body"].(map[string]any)
	elements := body["elements"].([]any)
	if len(elements) != 2 {
		t.Fatalf("Expected 2 top-level elements, got %d", len(elements))
	}

	e0 := elements[0].(map[string]any)
	if e0["tag"] != "markdown" {
		t.Errorf("First element should be markdown (answer), got %s", e0["tag"])
	}
	if e0["content"] != answer {
		t.Errorf("Answer content mismatch")
	}

	panel := elements[1].(map[string]any)
	if panel["tag"] != "collapsible_panel" {
		t.Fatalf("Second element should be collapsible_panel, got %s", panel["tag"])
	}
	if panel["expanded"] != false {
		t.Errorf("Expected expanded=false for final card, got %v", panel["expanded"])
	}

	// Panel body should carry the reasoning summary.
	panelElements := panel["elements"].([]any)
	if len(panelElements) != 1 {
		t.Fatalf("Expected 1 panel element, got %d", len(panelElements))
	}
	pe := panelElements[0].(map[string]any)
	if pe["tag"] != "markdown" {
		t.Errorf("Expected markdown panel element, got %s", pe["tag"])
	}
	if !strings.Contains(pe["content"].(string), "第一步检查配置") {
		t.Errorf("Panel content missing reasoning summary")
	}

	t.Logf("Deep final card JSON:\n%s", result)
}

func TestBuildDeepFinalCardSummaryTruncation(t *testing.T) {
	answer := "answer"
	longReasoning := strings.Repeat("这是一个很长的思考过程文本。", 60) // ~4500 runes > 800

	result, err := buildDeepFinalCard(answer, longReasoning)
	if err != nil {
		t.Fatalf("buildDeepFinalCard failed: %v", err)
	}

	var m map[string]any
	json.Unmarshal([]byte(result), &m)
	body := m["body"].(map[string]any)
	elements := body["elements"].([]any)
	if len(elements) != 2 {
		t.Fatalf("Expected 2 elements with reasoning, got %d", len(elements))
	}
	panel := elements[1].(map[string]any)
	panelElements := panel["elements"].([]any)
	content := panelElements[0].(map[string]any)["content"].(string)

	runes := []rune(content)
	if len(runes) > 800 {
		t.Errorf("Deep final reasoning summary should be truncated to 800 runes, got %d", len(runes))
	}
}

func TestBuildDeepFinalCardNoReasoning(t *testing.T) {
	result, err := buildDeepFinalCard("just answer", "")
	if err != nil {
		t.Fatalf("buildDeepFinalCard failed: %v", err)
	}

	var m map[string]any
	json.Unmarshal([]byte(result), &m)
	body := m["body"].(map[string]any)
	elements := body["elements"].([]any)

	// No reasoning → only the answer markdown element (no collapsible panel).
	if len(elements) != 1 {
		t.Errorf("Expected 1 element when no reasoning, got %d", len(elements))
	}
	e0 := elements[0].(map[string]any)
	if e0["tag"] != "markdown" {
		t.Errorf("Expected markdown answer element, got %s", e0["tag"])
	}
}

func TestBuildDeepThinkingCardWithSteps(t *testing.T) {
	// With steps: card should contain the execution area.
	result, err := buildDeepThinkingCardWithSteps("思考中", []ToolStepCard{
		{Name: "web_search", Status: "running", Args: `{"query":"reef"}`},
		{Name: "read_file", Status: "completed", Result: "ok"},
	}, true)
	if err != nil {
		t.Fatalf("buildDeepThinkingCardWithSteps failed: %v", err)
	}

	var m map[string]any
	if err := json.Unmarshal([]byte(result), &m); err != nil {
		t.Fatalf("Invalid JSON: %v", err)
	}
	if m["schema"] != "2.0" {
		t.Errorf("Expected schema 2.0, got %v", m["schema"])
	}

	body := m["body"].(map[string]any)
	elements := body["elements"].([]any)
	// collapsible_panel + "执行过程" heading + rendered steps = 3 elements.
	if len(elements) != 3 {
		t.Fatalf("Expected 3 body elements with steps, got %d", len(elements))
	}
	panel := elements[0].(map[string]any)
	if panel["tag"] != "collapsible_panel" {
		t.Errorf("First element should be collapsible_panel, got %s", panel["tag"])
	}
	if panel["expanded"] != true {
		t.Errorf("Expected expanded=true while thinking, got %v", panel["expanded"])
	}
	heading := elements[1].(map[string]any)
	if !strings.Contains(heading["content"].(string), "执行过程") {
		t.Errorf("Expected execution heading, got %s", heading["content"])
	}
	steps := elements[2].(map[string]any)
	stepContent := steps["content"].(string)
	if !strings.Contains(stepContent, "🔧 `web_search` ⏳ 执行中") {
		t.Errorf("Expected running step render, got: %s", stepContent)
	}
	if !strings.Contains(stepContent, "🔧 `read_file` ✅ 完成") {
		t.Errorf("Expected completed step render, got: %s", stepContent)
	}

	// With no steps: structure matches Phase 1 buildDeepThinkingCard (1 element).
	emptyResult, err := buildDeepThinkingCardWithSteps("思考中", nil, true)
	if err != nil {
		t.Fatalf("buildDeepThinkingCardWithSteps(nil steps) failed: %v", err)
	}
	var em map[string]any
	json.Unmarshal([]byte(emptyResult), &em)
	ebody := em["body"].(map[string]any)
	eelements := ebody["elements"].([]any)
	if len(eelements) != 1 {
		t.Fatalf("Expected 1 body element with no steps, got %d", len(eelements))
	}
	if eelements[0].(map[string]any)["tag"] != "collapsible_panel" {
		t.Errorf("Expected single collapsible_panel with no steps")
	}
}

func TestBuildDeepFinalCardWithSteps(t *testing.T) {
	answer := "最终回答"
	reasoning := "思考摘要"
	steps := []ToolStepCard{
		{Name: "web_search", Status: "completed", Result: `{"hits":3}`},
	}

	result, err := buildDeepFinalCardWithSteps(answer, reasoning, steps)
	if err != nil {
		t.Fatalf("buildDeepFinalCardWithSteps failed: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(result), &m); err != nil {
		t.Fatalf("Invalid JSON: %v", err)
	}
	body := m["body"].(map[string]any)
	elements := body["elements"].([]any)
	// answer markdown + collapsible_panel + heading + steps = 4 elements.
	if len(elements) != 4 {
		t.Fatalf("Expected 4 body elements, got %d", len(elements))
	}
	e0 := elements[0].(map[string]any)
	if e0["tag"] != "markdown" || e0["content"] != answer {
		t.Errorf("First element should be answer markdown, got %v", e0)
	}
	panel := elements[1].(map[string]any)
	if panel["tag"] != "collapsible_panel" || panel["expanded"] != false {
		t.Errorf("Second element should be collapsed panel, got %v", panel)
	}
	stepsContent := elements[3].(map[string]any)["content"].(string)
	if !strings.Contains(stepsContent, "🔧 `web_search` ✅ 完成") {
		t.Errorf("Expected completed step in final card, got: %s", stepsContent)
	}

	// With no steps: structure matches Phase 1 buildDeepFinalCard (answer + panel only).
	emptyResult, err := buildDeepFinalCardWithSteps(answer, reasoning, nil)
	if err != nil {
		t.Fatalf("buildDeepFinalCardWithSteps(nil) failed: %v", err)
	}
	var em map[string]any
	json.Unmarshal([]byte(emptyResult), &em)
	ebody := em["body"].(map[string]any)
	eelements := ebody["elements"].([]any)
	if len(eelements) != 2 {
		t.Fatalf("Expected 2 elements with no steps, got %d", len(eelements))
	}
	if eelements[0].(map[string]any)["tag"] != "markdown" || eelements[1].(map[string]any)["tag"] != "collapsible_panel" {
		t.Errorf("Expected [markdown, collapsible_panel] structure with no steps")
	}
}

func TestParseToolFeedbackStep(t *testing.T) {
	content := "🔧 `web_search`\n正在搜索资料\n```json\n{\"query\":\"reef\",\"count\":5}\n```"
	step := parseToolFeedbackStep(content)
	if step.Name != "web_search" {
		t.Errorf("Expected Name=web_search, got %q", step.Name)
	}
	if step.Status != "running" {
		t.Errorf("Expected Status=running, got %q", step.Status)
	}
	if !strings.Contains(step.Args, `"query":"reef"`) {
		t.Errorf("Expected args preview in step.Args, got %q", step.Args)
	}

	// Bare tool name without backticks.
	step2 := parseToolFeedbackStep("🔧 bash\n运行脚本")
	if step2.Name != "bash" {
		t.Errorf("Expected Name=bash, got %q", step2.Name)
	}
	if step2.Status != "running" {
		t.Errorf("Expected Status=running for step2, got %q", step2.Status)
	}

	// Empty / malformed content should not panic and yields empty name.
	step3 := parseToolFeedbackStep("")
	if step3.Name != "" || step3.Status != "running" {
		t.Errorf("Expected empty name + running for empty content, got %+v", step3)
	}
}

func TestRenderToolSteps(t *testing.T) {
	steps := []ToolStepCard{
		{Name: "web_search", Status: "running", Args: `{"q":"x"}`},
		{Name: "bash", Status: "completed", Result: "ok"},
		{Name: "fetch", Status: "error", Args: `{"url":"http://x"}`},
	}
	out := renderToolSteps(steps)
	if !strings.Contains(out, "🔧 `web_search` ⏳ 执行中") {
		t.Errorf("Missing running step render")
	}
	if !strings.Contains(out, "🔧 `bash` ✅ 完成") {
		t.Errorf("Missing completed step render")
	}
	if !strings.Contains(out, "🔧 `fetch` ❌ 失败") {
		t.Errorf("Missing error step render")
	}
	if !strings.Contains(out, "```json") {
		t.Errorf("Expected json code blocks")
	}

	// Long args/result should be truncated to 200 runes.
	long := strings.Repeat("长", 500)
	truncated := renderToolSteps([]ToolStepCard{{Name: "tool", Status: "completed", Result: long}})
	if len([]rune(truncated)) > 3000 {
		t.Errorf("Rendered steps should be truncated to 3000 runes, got %d", len([]rune(truncated)))
	}
	// Per-field truncation check: the result field is limited to 200 runes.
	if strings.Contains(truncated, strings.Repeat("长", 500)) {
		t.Errorf("Expected long result to be truncated")
	}
}

func TestWithCardActions(t *testing.T) {
	base, err := buildDeepThinkingCard("思考中", true)
	if err != nil {
		t.Fatalf("buildDeepThinkingCard failed: %v", err)
	}

	// expanded=true -> "收拢思考"
	withActions, err := withCardActions(base, "chat-1", "msg-1", true, false)
	if err != nil {
		t.Fatalf("withCardActions(expanded=true) failed: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(withActions), &m); err != nil {
		t.Fatalf("Invalid JSON: %v", err)
	}
	body := m["body"].(map[string]any)
	elems := body["elements"].([]any)
	last := elems[len(elems)-1].(map[string]any)
	if last["tag"] != "button" {
		t.Fatalf("Expected last body element tag=button, got %v", last["tag"])
	}
	btn := last
	text := btn["text"].(map[string]any)
	if text["content"] != "收拢思考" {
		t.Errorf("expanded=true label = %v, want 收拢思考", text["content"])
	}
	behavior := btn["behaviors"].([]any)[0].(map[string]any)
	value := behavior["value"].(map[string]any)
	if value["action"] != "toggle_thought" {
		t.Errorf("callback action = %v, want toggle_thought", value["action"])
	}
	if value["chat_id"] != "chat-1" || value["msg_id"] != "msg-1" {
		t.Errorf("callback value mismatch: %v", value)
	}

	// expanded=false (thinking card) -> "展开思考"
	withCollapsed, err := withCardActions(base, "chat-2", "msg-2", false, false)
	if err != nil {
		t.Fatalf("withCardActions(expanded=false) failed: %v", err)
	}
	json.Unmarshal([]byte(withCollapsed), &m)
	label := m["body"].(map[string]any)["elements"].([]any)[1].(map[string]any)["text"].(map[string]any)["content"]
	if label != "展开思考" {
		t.Errorf("expanded=false label = %v, want 展开思考", label)
	}

	// expanded=false + final=true -> "展开完整思考"
	withFinal, err := withCardActions(base, "chat-3", "msg-3", false, true)
	if err != nil {
		t.Fatalf("withCardActions(final) failed: %v", err)
	}
	json.Unmarshal([]byte(withFinal), &m)
	label = m["body"].(map[string]any)["elements"].([]any)[1].(map[string]any)["text"].(map[string]any)["content"]
	if label != "展开完整思考" {
		t.Errorf("final label = %v, want 展开完整思考", label)
	}

	// msg_id is omitted when empty (P2-2: create-time attach relies on the
	// callback falling back to CardAction.OpenMessageID).
	withNoMsg, err := withCardActions(base, "chat-4", "", true, false)
	if err != nil {
		t.Fatalf("withCardActions(empty msg_id) failed: %v", err)
	}
	json.Unmarshal([]byte(withNoMsg), &m)
	group := m["body"].(map[string]any)["elements"].([]any)[1].(map[string]any)
	btn = group
	behavior = btn["behaviors"].([]any)[0].(map[string]any)
	value = behavior["value"].(map[string]any)
	if value["action"] != "toggle_thought" {
		t.Errorf("empty-msg callback action = %v, want toggle_thought", value["action"])
	}
	if value["chat_id"] != "chat-4" {
		t.Errorf("empty-msg callback chat_id = %v, want chat-4", value["chat_id"])
	}
	if _, exists := value["msg_id"]; exists {
		t.Errorf("expected msg_id to be omitted when empty, got %v", value["msg_id"])
	}

	// Invalid JSON returns error.
	if _, err := withCardActions("not json", "c", "m", true, false); err == nil {
		t.Errorf("Expected error for invalid JSON input")
	}
}

func TestBuildCompletedThinkingCard(t *testing.T) {
	ch := &FeishuChannel{config: &config.FeishuSettings{DeepThinkingCard: true}}
	state := &thinkingCardState{
		messageID:            "om_completed",
		accumulatedReasoning: "full reasoning chain kept",
		steps:                []ToolStepCard{{Name: "web_search", Status: "completed"}},
		expanded:             true,
	}

	content, err := ch.buildCompletedThinkingCard("chat-1", state)
	if err != nil {
		t.Fatalf("buildCompletedThinkingCard failed: %v", err)
	}

	var m map[string]any
	if err := json.Unmarshal([]byte(content), &m); err != nil {
		t.Fatalf("Invalid JSON: %v", err)
	}

	// Header carries the ✅ complete marker.
	header := m["header"].(map[string]any)
	title := header["title"].(map[string]any)
	if !strings.Contains(title["content"].(string), "✅") {
		t.Errorf("completed card header missing ✅ marker, got %v", title["content"])
	}

	// Deep card: collapsible panel collapsed, full reasoning preserved.
	body := m["body"].(map[string]any)
	elements := body["elements"].([]any)
	panel := elements[0].(map[string]any)
	if panel["tag"] != "collapsible_panel" {
		t.Fatalf("expected collapsible_panel element, got %v", panel["tag"])
	}
	if panel["expanded"] != false {
		t.Errorf("completed card should be collapsed, got expanded=%v", panel["expanded"])
	}
	panelElements := panel["elements"].([]any)
	pe := panelElements[0].(map[string]any)
	if !strings.Contains(pe["content"].(string), "full reasoning chain kept") {
		t.Errorf("completed card must preserve the full reasoning, got: %s", pe["content"].(string))
	}

	// Toggle button is appended (withCardActions fold style).
	last := elements[len(elements)-1].(map[string]any)
	if last["tag"] != "button" {
		t.Fatalf("expected toggle button as last element, got %v", last["tag"])
	}
	btnText := last["text"].(map[string]any)
	if btnText["content"] != "展开完整思考" {
		t.Errorf("completed card button label = %v, want 展开完整思考", btnText["content"])
	}

	// Legacy (non-deep) mode still marks the card complete with the ✅ header.
	legacyCh := &FeishuChannel{config: &config.FeishuSettings{}}
	legacy, err := legacyCh.buildCompletedThinkingCard("chat-1", &thinkingCardState{
		messageID:            "om_legacy_completed",
		accumulatedReasoning: "legacy reasoning",
	})
	if err != nil {
		t.Fatalf("legacy buildCompletedThinkingCard failed: %v", err)
	}
	var lm map[string]any
	json.Unmarshal([]byte(legacy), &lm)
	lheader := lm["header"].(map[string]any)
	ltitle := lheader["title"].(map[string]any)
	if !strings.Contains(ltitle["content"].(string), "✅") {
		t.Errorf("legacy completed card header missing ✅ marker, got %v", ltitle["content"])
	}
}

func TestSetCardHeaderTitle(t *testing.T) {
	base := `{"schema":"2.0","header":{"title":{"tag":"plain_text","content":"🤔 深度思考"},"template":"blue"},"body":{"elements":[]}}`
	out := setCardHeaderTitle(base, "✅ 思考完成")
	var m map[string]any
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("setCardHeaderTitle produced invalid JSON: %v", err)
	}
	title := m["header"].(map[string]any)["title"].(map[string]any)
	if title["content"] != "✅ 思考完成" {
		t.Errorf("header title = %v, want ✅ 思考完成", title["content"])
	}
	// Invalid JSON falls back to the original content.
	if got := setCardHeaderTitle("not json", "x"); got != "not json" {
		t.Errorf("invalid JSON should return input unchanged, got %q", got)
	}
}
