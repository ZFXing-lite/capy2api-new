package gateway

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/ZFXing-lite/capy2api/internal/capy"
)

// ---------------------------------------------------------------- 请求解析

type anthropicContent struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
	// tool_use
	ID    string          `json:"id,omitempty"`
	Name  string          `json:"name,omitempty"`
	Input json.RawMessage `json:"input,omitempty"`
	// tool_result
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Content   json.RawMessage `json:"content,omitempty"`
	IsError   bool            `json:"is_error,omitempty"`
}

type anthropicMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

// AnthropicRequest 是 POST /v1/messages 的请求体。
type AnthropicRequest struct {
	Model         string             `json:"model"`
	Messages      []anthropicMessage `json:"messages"`
	System        json.RawMessage    `json:"system,omitempty"`
	MaxTokens     int                `json:"max_tokens,omitempty"`
	Stream        bool               `json:"stream,omitempty"`
	Temperature   *float64           `json:"temperature,omitempty"`
	TopP          *float64           `json:"top_p,omitempty"`
	StopSequences []string           `json:"stop_sequences,omitempty"`
	Tools         []struct {
		Name        string          `json:"name"`
		Description string          `json:"description,omitempty"`
		InputSchema json.RawMessage `json:"input_schema,omitempty"`
	} `json:"tools,omitempty"`
	ToolChoice *struct {
		Type                   string `json:"type"`
		Name                   string `json:"name,omitempty"`
		DisableParallelToolUse *bool  `json:"disable_parallel_tool_use,omitempty"`
	} `json:"tool_choice,omitempty"`
	Thinking *struct {
		Type         string `json:"type"`
		BudgetTokens int    `json:"budget_tokens,omitempty"`
	} `json:"thinking,omitempty"`
	Metadata *struct {
		UserID string `json:"user_id,omitempty"`
	} `json:"metadata,omitempty"`
}

// ParseAnthropic 把 Anthropic 请求转成内部请求。
func ParseAnthropic(raw []byte) (*URequest, error) {
	var in AnthropicRequest
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, fmt.Errorf("请求体不是合法 JSON: %w", err)
	}
	if len(in.Messages) == 0 {
		return nil, fmt.Errorf("messages 不能为空")
	}
	req := &URequest{Model: in.Model, Stream: in.Stream, Parallel: true, MaxTokens: in.MaxTokens}
	req.System = anthropicSystem(in.System)

	// thinking → reasoning 档位：预算是硬指标，按档位粗映射。
	if in.Thinking != nil && in.Thinking.Type == "enabled" {
		switch {
		case in.Thinking.BudgetTokens >= 16000:
			req.Reasoning = "high"
		case in.Thinking.BudgetTokens >= 4000:
			req.Reasoning = "medium"
		default:
			req.Reasoning = "low"
		}
	}
	if in.Metadata != nil {
		req.User = in.Metadata.UserID
	}

	for _, t := range in.Tools {
		var def capy.ToolDef
		def.Type = "function"
		def.Function.Name = t.Name
		def.Function.Description = t.Description
		if len(t.InputSchema) > 0 {
			def.Function.Parameters = t.InputSchema
		} else {
			def.Function.Parameters = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		if strings.TrimSpace(t.Name) != "" {
			req.Tools = append(req.Tools, def)
		}
	}
	if in.ToolChoice != nil {
		switch in.ToolChoice.Type {
		case "auto":
			req.ToolChoice = json.RawMessage(`"auto"`)
		case "any":
			req.ToolChoice = json.RawMessage(`"required"`)
		case "none":
			req.ToolChoice = json.RawMessage(`"none"`)
		case "tool":
			b, _ := json.Marshal(map[string]any{
				"type": "function", "function": map[string]any{"name": in.ToolChoice.Name},
			})
			req.ToolChoice = b
		}
		if in.ToolChoice.DisableParallelToolUse != nil && *in.ToolChoice.DisableParallelToolUse {
			req.Parallel = false
		}
	}

	for _, m := range in.Messages {
		msgs, err := anthropicToU(m)
		if err != nil {
			return nil, err
		}
		req.Messages = append(req.Messages, msgs...)
	}
	return req, nil
}

// anthropicSystem 把 system 字段（字符串或文本块数组）拍平。
func anthropicSystem(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var blocks []anthropicContent
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return ""
	}
	var parts []string
	for _, b := range blocks {
		if b.Text != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n\n")
}

// anthropicToU 把一条 Anthropic 消息拆成内部消息。
//
// 关键映射：content 数组里的 tool_use 块变成 assistant.tool_calls，
// tool_result 块变成独立的 role=tool 消息——上游提示里这两者必须分开，
// 否则模型分不清「我发起的调用」和「拿到的结果」。
func anthropicToU(m anthropicMessage) ([]UMessage, error) {
	var asString string
	if err := json.Unmarshal(m.Content, &asString); err == nil {
		return []UMessage{{Role: m.Role, Text: asString}}, nil
	}
	var blocks []anthropicContent
	if err := json.Unmarshal(m.Content, &blocks); err != nil {
		return nil, fmt.Errorf("content 只支持字符串或内容块数组")
	}

	var text strings.Builder
	var calls []capy.ToolCall
	var results []UMessage

	for _, b := range blocks {
		switch b.Type {
		case "text":
			text.WriteString(b.Text)
		case "thinking", "redacted_thinking":
			// 历史里的思考块不回流给上游，避免污染提示。
		case "image", "document":
			return nil, fmt.Errorf("不支持的内容块类型 %q（本通道只处理文本）", b.Type)
		case "tool_use":
			call := capy.ToolCall{ID: firstNonEmpty(b.ID, "call_"+capy.ShortID()), Type: "function"}
			call.Function.Name = b.Name
			args := strings.TrimSpace(string(b.Input))
			if args == "" || args == "null" {
				args = "{}"
			}
			call.Function.Arguments = args
			calls = append(calls, call)
		case "tool_result":
			results = append(results, UMessage{
				Role: "tool", Text: toolResultText(b.Content),
				ToolCallID: b.ToolUseID,
			})
		}
	}

	out := make([]UMessage, 0, 1+len(results))
	if text.Len() > 0 || len(calls) > 0 {
		out = append(out, UMessage{Role: m.Role, Text: text.String(), ToolCalls: calls})
	}
	out = append(out, results...)
	return out, nil
}

// toolResultText 把 tool_result 的 content 拍平成文本。
func toolResultText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var blocks []anthropicContent
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return string(raw)
	}
	var parts []string
	for _, b := range blocks {
		if b.Text != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// ---------------------------------------------------------------- 响应

// AnthropicResponse 是 Messages 响应体。
type AnthropicResponse struct {
	ID           string           `json:"id"`
	Type         string           `json:"type"`
	Role         string           `json:"role"`
	Model        string           `json:"model"`
	Content      []AnthropicBlock `json:"content"`
	StopReason   string           `json:"stop_reason"`
	StopSequence *string          `json:"stop_sequence"`
	Usage        AnthropicUsage   `json:"usage"`
	Capy         *Meta            `json:"capy,omitempty"`
}

// AnthropicBlock 是响应内容块。
type AnthropicBlock struct {
	Type     string          `json:"type"`
	Text     string          `json:"text,omitempty"`
	Thinking string          `json:"thinking,omitempty"`
	ID       string          `json:"id,omitempty"`
	Name     string          `json:"name,omitempty"`
	Input    json.RawMessage `json:"input,omitempty"`
}

// AnthropicUsage 是 Anthropic usage。
type AnthropicUsage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens,omitempty"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens,omitempty"`
}

// anthropicUsageOf 转换 usage。
func anthropicUsageOf(u capy.Usage) AnthropicUsage {
	return AnthropicUsage{
		InputTokens: u.InputTokens, OutputTokens: u.OutputTokens,
		CacheReadInputTokens: u.CacheReadTokens, CacheCreationInputTokens: u.CacheWriteTokens,
	}
}

// anthropicStop 映射 stop_reason。
func anthropicStop(reply *UReply) string {
	if len(reply.ToolCalls) > 0 {
		return "tool_use"
	}
	switch strings.ToLower(reply.FinishReason) {
	case "length", "max_tokens", "max_output_tokens":
		return "max_tokens"
	case "content_filter", "refusal":
		return "refusal"
	}
	return "end_turn"
}

// BuildAnthropic 生成非流式响应。
func BuildAnthropic(reply *UReply, model string) *AnthropicResponse {
	res := &AnthropicResponse{
		ID: "msg_" + capy.ShortID(), Type: "message", Role: "assistant",
		Model: model, StopReason: anthropicStop(reply),
		Usage: anthropicUsageOf(reply.Usage), Capy: &reply.Meta,
	}
	if reply.Reasoning != "" {
		res.Content = append(res.Content, AnthropicBlock{Type: "thinking", Thinking: reply.Reasoning})
	}
	if reply.Text != "" {
		res.Content = append(res.Content, AnthropicBlock{Type: "text", Text: reply.Text})
	}
	for _, c := range reply.ToolCalls {
		res.Content = append(res.Content, AnthropicBlock{
			Type: "tool_use", ID: c.ID, Name: c.Function.Name,
			Input: json.RawMessage(c.Function.Arguments),
		})
	}
	return res
}

// ---------------------------------------------------------------- SSE

// AnthropicSink 写 Anthropic SSE 帧。
//
// 事件顺序必须严格：message_start → content_block_start/delta/stop（可多块）
// → message_delta(含 stop_reason) → message_stop。Claude Code 依赖这个顺序。
type AnthropicSink struct {
	emit      func(string, string) error
	id        string
	model     string
	blockIdx  int
	blockOpen bool
	blockKind string
	started   bool
}

// NewAnthropicSink 构造 Anthropic SSE 输出器。
func NewAnthropicSink(emit func(event, data string) error, model string) *AnthropicSink {
	return &AnthropicSink{emit: emit, id: "msg_" + capy.ShortID(), model: model}
}

func (s *AnthropicSink) send(event string, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return s.emit(event, string(raw))
}

// closeBlock 结束当前内容块。
func (s *AnthropicSink) closeBlock() error {
	if !s.blockOpen {
		return nil
	}
	s.blockOpen = false
	return s.send("content_block_stop", map[string]any{"type": "content_block_stop", "index": s.blockIdx})
}

// openBlock 开启一个内容块。
func (s *AnthropicSink) openBlock(kind string, block map[string]any) error {
	if err := s.closeBlock(); err != nil {
		return err
	}
	s.blockIdx++
	s.blockOpen = true
	s.blockKind = kind
	payload := map[string]any{
		"type": "content_block_start", "index": s.blockIdx,
		"content_block": block,
	}
	return s.send("content_block_start", payload)
}

// Start 写 message_start。
func (s *AnthropicSink) Start() error {
	s.started = true
	return s.send("message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id": s.id, "type": "message", "role": "assistant",
			"model": s.model, "content": []any{},
			"stop_reason": nil, "stop_sequence": nil,
			"usage": map[string]any{"input_tokens": 0, "output_tokens": 0},
		},
	})
}

// Text 写正文增量。
func (s *AnthropicSink) Text(t string) error {
	if t == "" {
		return nil
	}
	if !s.blockOpen || s.blockKind != "text" {
		if err := s.openBlock("text", map[string]any{"type": "text", "text": ""}); err != nil {
			return err
		}
	}
	return s.send("content_block_delta", map[string]any{
		"type": "content_block_delta", "index": s.blockIdx,
		"delta": map[string]any{"type": "text_delta", "text": t},
	})
}

// Reasoning 写思考增量。
func (s *AnthropicSink) Reasoning(t string) error {
	if t == "" {
		return nil
	}
	if !s.blockOpen || s.blockKind != "thinking" {
		if err := s.openBlock("thinking", map[string]any{"type": "thinking", "thinking": ""}); err != nil {
			return err
		}
	}
	return s.send("content_block_delta", map[string]any{
		"type": "content_block_delta", "index": s.blockIdx,
		"delta": map[string]any{"type": "thinking_delta", "thinking": t},
	})
}

// ToolCall 写一个工具调用块（input 一次性给全）。
func (s *AnthropicSink) ToolCall(c capy.ToolCall) error {
	if err := s.openBlock("tool_use", map[string]any{
		"type": "tool_use", "id": c.ID, "name": c.Function.Name, "input": map[string]any{},
	}); err != nil {
		return err
	}
	return s.send("content_block_delta", map[string]any{
		"type": "content_block_delta", "index": s.blockIdx,
		"delta": map[string]any{"type": "input_json_delta", "partial_json": c.Function.Arguments},
	})
}

// Finish 写收尾帧。
func (s *AnthropicSink) Finish(reply *UReply) error {
	if err := s.closeBlock(); err != nil {
		return err
	}
	if err := s.send("message_delta", map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": anthropicStop(reply), "stop_sequence": nil},
		"usage": map[string]any{
			"input_tokens":                reply.Usage.InputTokens,
			"output_tokens":               reply.Usage.OutputTokens,
			"cache_read_input_tokens":     reply.Usage.CacheReadTokens,
			"cache_creation_input_tokens": reply.Usage.CacheWriteTokens,
		},
	}); err != nil {
		return err
	}
	return s.send("message_stop", map[string]any{"type": "message_stop"})
}

// Fail 在开流之后报错。
func (s *AnthropicSink) Fail(msg string) error {
	return s.send("error", map[string]any{
		"type": "error", "error": map[string]any{"type": "api_error", "message": msg},
	})
}

// ---------------------------------------------------------------- 计数

// CountTokens 本地估算 token 数（Anthropic count_tokens 用）。
//
// 精确分词不可能，这里用经验比率：中文 1 字≈1 token，英文 4 字符≈1 token。
// 客户端只拿它做上下文预算，误差可接受，但必须声明这是估算。
func CountTokens(req *URequest) int {
	n := estimate(req.System)
	for _, m := range req.Messages {
		n += estimate(m.Text) + 4
		for _, c := range m.ToolCalls {
			n += estimate(c.Function.Name) + estimate(c.Function.Arguments) + 8
		}
	}
	for _, t := range req.Tools {
		n += estimate(t.Function.Name) + estimate(t.Function.Description) + estimate(string(t.Function.Parameters)) + 6
	}
	return n
}

func estimate(s string) int {
	if s == "" {
		return 0
	}
	cjk, other := 0, 0
	for _, r := range s {
		if r > 0x2E80 {
			cjk++
		} else {
			other++
		}
	}
	return cjk + (other+3)/4
}
