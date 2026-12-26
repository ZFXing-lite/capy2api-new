package gateway

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ZFXing-lite/capy2api/internal/capy"
)

func TestParseChatBasics(t *testing.T) {
	raw := []byte(`{
		"model":"m1","stream":true,
		"stream_options":{"include_usage":true},
		"reasoning_effort":"high",
		"messages":[
			{"role":"system","content":"你是助手"},
			{"role":"user","content":"你好"}
		]
	}`)
	req, err := ParseChat(raw)
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	if req.System != "你是助手" {
		t.Fatalf("system=%q", req.System)
	}
	if len(req.Messages) != 1 || req.Messages[0].Role != "user" {
		t.Fatalf("messages=%v", req.Messages)
	}
	if !req.Stream || !req.StreamUsage || req.Reasoning != "high" {
		t.Fatalf("stream=%v usage=%v reasoning=%q", req.Stream, req.StreamUsage, req.Reasoning)
	}
}

func TestParseChatMultiSystem(t *testing.T) {
	raw := []byte(`{"model":"m","messages":[
		{"role":"system","content":"第一段"},
		{"role":"developer","content":"第二段"},
		{"role":"user","content":"hi"}]}`)
	req, err := ParseChat(raw)
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	if !strings.Contains(req.System, "第一段") || !strings.Contains(req.System, "第二段") {
		t.Fatalf("system=%q", req.System)
	}
}

func TestParseChatRejectsImage(t *testing.T) {
	raw := []byte(`{"model":"m","messages":[{"role":"user","content":[
		{"type":"text","text":"看图"},{"type":"image_url","image_url":{"url":"http://x"}}]}]}`)
	if _, err := ParseChat(raw); err == nil {
		t.Fatal("图片块应被明确拒绝")
	}
}

func TestParseChatContentBlocks(t *testing.T) {
	raw := []byte(`{"model":"m","messages":[{"role":"user","content":[
		{"type":"text","text":"a"},{"type":"text","text":"b"}]}]}`)
	req, err := ParseChat(raw)
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	if req.Messages[0].Text != "ab" {
		t.Fatalf("text=%q", req.Messages[0].Text)
	}
}

func TestParseAnthropic(t *testing.T) {
	raw := []byte(`{
		"model":"m","max_tokens":1024,"stream":true,
		"system":[{"type":"text","text":"系统提示"}],
		"thinking":{"type":"enabled","budget_tokens":8000},
		"tools":[{"name":"Read","description":"读文件","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}}],
		"tool_choice":{"type":"auto","disable_parallel_tool_use":true},
		"messages":[
			{"role":"user","content":"读 a.txt"},
			{"role":"assistant","content":[
				{"type":"text","text":"我来读"},
				{"type":"tool_use","id":"toolu_1","name":"Read","input":{"path":"a.txt"}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"内容"}]}
		]
	}`)
	req, err := ParseAnthropic(raw)
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	if req.System != "系统提示" {
		t.Fatalf("system=%q", req.System)
	}
	if req.Reasoning != "medium" {
		t.Fatalf("reasoning=%q（8000 预算应为 medium）", req.Reasoning)
	}
	if req.Parallel {
		t.Fatal("disable_parallel_tool_use 应关掉并行")
	}
	if len(req.Tools) != 1 || req.Tools[0].Function.Name != "Read" {
		t.Fatalf("tools=%v", req.Tools)
	}
	// 3 条消息展开成：user、assistant(含 tool_call)、tool(结果)
	if len(req.Messages) != 3 {
		t.Fatalf("messages=%d, want 3: %+v", len(req.Messages), req.Messages)
	}
	if len(req.Messages[1].ToolCalls) != 1 || req.Messages[1].ToolCalls[0].ID != "toolu_1" {
		t.Fatalf("tool_call 未正确挂到 assistant: %+v", req.Messages[1])
	}
	if req.Messages[2].Role != "tool" || req.Messages[2].ToolCallID != "toolu_1" {
		t.Fatalf("tool_result 未正确展开: %+v", req.Messages[2])
	}
	if req.Messages[2].Text != "内容" {
		t.Fatalf("tool 结果文本=%q", req.Messages[2].Text)
	}
}

func TestAnthropicToolChoiceMapping(t *testing.T) {
	m := func(choice string) *URequest {
		raw := []byte(`{"model":"m","messages":[{"role":"user","content":"x"}],
			"tools":[{"name":"T","input_schema":{"type":"object"}}],
			"tool_choice":` + choice + `}`)
		req, err := ParseAnthropic(raw)
		if err != nil {
			t.Fatalf("err=%v", err)
		}
		return req
	}
	if v, _ := capy.ToolChoice(m(`{"type":"any"}`).ToolChoice, true); v != "required" {
		t.Fatalf("any → %q", v)
	}
	if v, _ := capy.ToolChoice(m(`{"type":"none"}`).ToolChoice, true); v != "none" {
		t.Fatalf("none → %q", v)
	}
	if v, _ := capy.ToolChoice(m(`{"type":"tool","name":"T"}`).ToolChoice, true); v != "T" {
		t.Fatalf("tool → %q", v)
	}
}

func TestParseResponsesString(t *testing.T) {
	raw := []byte(`{"model":"m","input":"你好","instructions":"你是助手"}`)
	req, err := ParseResponses(raw)
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	if req.System != "你是助手" || len(req.Messages) != 1 || req.Messages[0].Text != "你好" {
		t.Fatalf("req=%+v", req)
	}
}

func TestParseResponsesItems(t *testing.T) {
	raw := []byte(`{"model":"m","input":[
		{"type":"message","role":"user","content":[{"type":"input_text","text":"读文件"}]},
		{"type":"function_call","name":"Read","arguments":"{\"path\":\"a\"}","call_id":"c1"},
		{"type":"function_call_output","call_id":"c1","output":"文件内容"}
	]}`)
	req, err := ParseResponses(raw)
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	if len(req.Messages) != 3 {
		t.Fatalf("messages=%d: %+v", len(req.Messages), req.Messages)
	}
	if len(req.Messages[1].ToolCalls) != 1 {
		t.Fatalf("function_call 未挂到 assistant")
	}
	if req.Messages[2].Role != "tool" || req.Messages[2].ToolCallID != "c1" {
		t.Fatalf("output 未展开: %+v", req.Messages[2])
	}
}

func TestParseResponsesSkipsHostedTools(t *testing.T) {
	raw := []byte(`{"model":"m","input":"x","tools":[
		{"type":"web_search"},
		{"type":"function","name":"Read","parameters":{"type":"object"}}]}`)
	req, err := ParseResponses(raw)
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	if len(req.Tools) != 1 || req.Tools[0].Function.Name != "Read" {
		t.Fatalf("宿主工具应被过滤，得到 %+v", req.Tools)
	}
}

func TestRenderPromptPlain(t *testing.T) {
	req := &URequest{
		System: "系统",
		Messages: []UMessage{
			{Role: "user", Text: "问题一"},
			{Role: "assistant", Text: "回答一"},
		},
	}
	p, err := RenderPrompt(req, "n1")
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	for _, want := range []string{"[系统]", "系统", "[对话]", "[user] 问题一", "[assistant] 回答一", "不要调用任何工具"} {
		if !strings.Contains(p, want) {
			t.Fatalf("提示缺少 %q:\n%s", want, p)
		}
	}
}

func TestRenderPromptTools(t *testing.T) {
	req := &URequest{
		Messages: []UMessage{{Role: "user", Text: "读文件"}},
		Tools:    mustTools(t),
	}
	p, err := RenderPrompt(req, "nonce9")
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	if !strings.Contains(p, capy.ToolProtocol) || !strings.Contains(p, "nonce9") {
		t.Fatalf("工具提示不完整")
	}
}

func TestTrimHistoryKeepsTail(t *testing.T) {
	var msgs []UMessage
	for i := 0; i < 10; i++ {
		msgs = append(msgs, UMessage{Role: "user", Text: strings.Repeat("x", 100)})
		msgs = append(msgs, UMessage{Role: "assistant", Text: strings.Repeat("y", 100)})
	}
	out := trimHistory(msgs, 500)
	if len(out) >= len(msgs) {
		t.Fatalf("没有裁剪: %d", len(out))
	}
	if out[0].Role != "user" {
		t.Fatalf("裁剪后第一条应是 user，实际 %q", out[0].Role)
	}
}

func TestDecideWithoutTools(t *testing.T) {
	req := &URequest{}
	content, calls, finish, err := Decide("普通回答", "n", req)
	if err != nil || content != "普通回答" || len(calls) != 0 || finish != "stop" {
		t.Fatalf("content=%q calls=%d finish=%q err=%v", content, len(calls), finish, err)
	}
}

func TestDecideWithToolsProtocolError(t *testing.T) {
	req := &URequest{Tools: mustTools(t), Parallel: true}
	_, _, _, err := Decide(`{"protocol":"capy2api.tools.v1","kind":"tool_calls","calls":[{"name":"Nope","arguments":{}}]}`, "n", req)
	if err == nil {
		t.Fatal("未知工具应报协议错误")
	}
	if _, ok := err.(*ProtocolError); !ok {
		t.Fatalf("错误类型应为 ProtocolError，实际 %T", err)
	}
}

func TestUsageMapping(t *testing.T) {
	u := capy.Usage{InputTokens: 100, OutputTokens: 20, CacheReadTokens: 80, ReasoningTokens: 5, TotalTokens: 120}
	o := usageOf(u)
	if o.PromptTokens != 100 || o.CompletionTokens != 20 || o.TotalTokens != 120 {
		t.Fatalf("o=%+v", o)
	}
	if o.PromptTokensDetails == nil || o.PromptTokensDetails.CachedTokens != 80 {
		t.Fatal("缓存命中未映射")
	}

	a := anthropicUsageOf(u)
	if a.InputTokens != 100 || a.CacheReadInputTokens != 80 {
		t.Fatalf("a=%+v", a)
	}
}

func TestFinishReasonMapping(t *testing.T) {
	cases := []struct {
		reply *UReply
		oai   string
		ant   string
	}{
		{&UReply{FinishReason: "end_turn"}, "stop", "end_turn"},
		{&UReply{FinishReason: "max_tokens"}, "length", "max_tokens"},
		{&UReply{ToolCalls: []capy.ToolCall{{ID: "c"}}}, "tool_calls", "tool_use"},
	}
	for _, c := range cases {
		if got := finishOf(c.reply); got != c.oai {
			t.Fatalf("openai finish=%q, want %q", got, c.oai)
		}
		if got := anthropicStop(c.reply); got != c.ant {
			t.Fatalf("anthropic stop=%q, want %q", got, c.ant)
		}
	}
}

func TestChatSSESequence(t *testing.T) {
	var frames []string
	sink := NewChatSink(func(f string) error { frames = append(frames, f); return nil }, "m1", 1, true)
	_ = sink.Start()
	_ = sink.Text("你好")
	reply := &UReply{Usage: capy.Usage{InputTokens: 10, OutputTokens: 2, TotalTokens: 12}, FinishReason: "end_turn"}
	if err := sink.Finish(reply); err != nil {
		t.Fatalf("err=%v", err)
	}
	all := strings.Join(frames, "")
	if !strings.Contains(all, `"role":"assistant"`) {
		t.Fatal("缺少角色帧")
	}
	if !strings.Contains(all, `"content":"你好"`) {
		t.Fatal("缺少正文增量")
	}
	if !strings.Contains(all, `"finish_reason":"stop"`) {
		t.Fatal("缺少 finish_reason")
	}
	if !strings.Contains(all, `"usage"`) {
		t.Fatal("include_usage 时应带 usage")
	}
	if !strings.HasSuffix(all, "data: [DONE]\n\n") {
		t.Fatal("缺少 [DONE]")
	}
}

func TestAnthropicSSESequence(t *testing.T) {
	var events []string
	sink := NewAnthropicSink(func(e, d string) error { events = append(events, e); return nil }, "m1")
	_ = sink.Start()
	_ = sink.Text("hi")
	_ = sink.ToolCall(capy.ToolCall{ID: "t1", Function: struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	}{Name: "Read", Arguments: `{"path":"a"}`}})
	if err := sink.Finish(&UReply{FinishReason: "end_turn"}); err != nil {
		t.Fatalf("err=%v", err)
	}
	want := []string{"message_start", "content_block_start", "content_block_delta",
		"content_block_stop", "content_block_start", "content_block_delta",
		"content_block_stop", "message_delta", "message_stop"}
	if strings.Join(events, ",") != strings.Join(want, ",") {
		t.Fatalf("事件序列错误:\n got %v\nwant %v", events, want)
	}
}

func TestResponsesSSESequence(t *testing.T) {
	var events []string
	sink := NewResponsesSink(func(e, d string) error { events = append(events, e); return nil }, "m1", 1)
	_ = sink.Start()
	_ = sink.Text("hi")
	if err := sink.Finish(&UReply{Text: "hi", FinishReason: "end_turn"}); err != nil {
		t.Fatalf("err=%v", err)
	}
	first := events[0]
	last := events[len(events)-1]
	if first != "response.created" {
		t.Fatalf("首事件=%q", first)
	}
	if last != "response.completed" {
		t.Fatalf("末事件=%q", last)
	}
	if !contains(events, "response.output_text.delta") {
		t.Fatal("缺少正文增量事件")
	}
}

func TestBuildResponsesShape(t *testing.T) {
	reply := &UReply{
		Text: "回答",
		ToolCalls: []capy.ToolCall{{ID: "c1", Function: struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		}{Name: "Read", Arguments: "{}"}}},
		Usage: capy.Usage{InputTokens: 5, OutputTokens: 3, TotalTokens: 8},
	}
	res := BuildResponses(reply, "m", 1)
	if len(res.Output) != 2 {
		t.Fatalf("output=%d", len(res.Output))
	}
	if res.Output[0].Type != "message" || res.Output[1].Type != "function_call" {
		t.Fatalf("类型错误: %+v", res.Output)
	}
	raw, _ := json.Marshal(res)
	if !strings.Contains(string(raw), `"call_id":"c1"`) {
		t.Fatal("call_id 未序列化")
	}
}

func TestCountTokensEstimate(t *testing.T) {
	req := &URequest{System: "系统提示", Messages: []UMessage{{Role: "user", Text: "hello world this is a test"}}}
	n := CountTokens(req)
	if n <= 0 {
		t.Fatal("估算不应为 0")
	}
	if n > 100 {
		t.Fatalf("估算过高: %d", n)
	}
}

// ---------------------------------------------------------------- helpers

func mustTools(t *testing.T) []capy.ToolDef {
	t.Helper()
	var d capy.ToolDef
	d.Type = "function"
	d.Function.Name = "Read"
	d.Function.Parameters = json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`)
	return []capy.ToolDef{d}
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}
