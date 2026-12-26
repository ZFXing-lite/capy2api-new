package gateway

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/ZFXing-lite/capy2api/internal/capy"
)

// ---------------------------------------------------------------- 请求解析

type contentBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type chatMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCalls  []capy.ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	Name       string          `json:"name,omitempty"`
}

// ChatRequest 是 OpenAI /v1/chat/completions 的请求体。
type ChatRequest struct {
	Model               string          `json:"model"`
	Messages            []chatMessage   `json:"messages"`
	Stream              bool            `json:"stream"`
	StreamOptions       *streamOptions  `json:"stream_options,omitempty"`
	ReasoningEffort     string          `json:"reasoning_effort,omitempty"`
	Reasoning           *reasoningOpt   `json:"reasoning,omitempty"`
	Tools               []capy.ToolDef  `json:"tools,omitempty"`
	ToolChoice          json.RawMessage `json:"tool_choice,omitempty"`
	ParallelToolCalls   *bool           `json:"parallel_tool_calls,omitempty"`
	User                string          `json:"user,omitempty"`
	MaxTokens           *int            `json:"max_tokens,omitempty"`
	MaxCompletionTokens *int            `json:"max_completion_tokens,omitempty"`
	ConversationID      string          `json:"conversation_id,omitempty"`
	ConversationIDCamel string          `json:"conversationId,omitempty"`
	PromptCacheKey      string          `json:"prompt_cache_key,omitempty"`
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type reasoningOpt struct {
	Effort string `json:"effort"`
}

// ParseChat 把 OpenAI 请求转成内部请求。
func ParseChat(raw []byte) (*URequest, error) {
	var in ChatRequest
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, fmt.Errorf("请求体不是合法 JSON: %w", err)
	}
	if len(in.Messages) == 0 {
		return nil, fmt.Errorf("messages 不能为空")
	}
	req := &URequest{
		Model:      in.Model,
		Stream:     in.Stream,
		ToolChoice: in.ToolChoice,
		Parallel:   true,
		User:       in.User,
	}
	if in.ParallelToolCalls != nil {
		req.Parallel = *in.ParallelToolCalls
	}
	if in.StreamOptions != nil {
		req.StreamUsage = in.StreamOptions.IncludeUsage
	}
	req.Reasoning = in.ReasoningEffort
	if req.Reasoning == "" && in.Reasoning != nil {
		req.Reasoning = in.Reasoning.Effort
	}
	if in.MaxTokens != nil {
		req.MaxTokens = *in.MaxTokens
	} else if in.MaxCompletionTokens != nil {
		req.MaxTokens = *in.MaxCompletionTokens
	}
	req.Tools = normalizeTools(in.Tools)

	for _, m := range in.Messages {
		text, err := renderContent(m.Content)
		if err != nil {
			return nil, err
		}
		switch m.Role {
		case "system", "developer":
			if strings.TrimSpace(text) != "" {
				if req.System != "" {
					req.System += "\n\n"
				}
				req.System += text
			}
		default:
			req.Messages = append(req.Messages, UMessage{
				Role: m.Role, Text: text, ToolCalls: m.ToolCalls,
				ToolCallID: m.ToolCallID, Name: m.Name,
			})
		}
	}
	req.ConversationKey = firstNonEmpty(in.PromptCacheKey, in.ConversationID, in.ConversationIDCamel)
	return req, nil
}

// renderContent 兼容字符串与内容块数组两种写法。
func renderContent(raw json.RawMessage) (string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s, nil
	}
	var blocks []contentBlock
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return "", fmt.Errorf("content 只支持字符串或 [{type:text,text:...}] 数组")
	}
	var b strings.Builder
	for _, blk := range blocks {
		switch blk.Type {
		case "", "text", "input_text", "output_text":
			b.WriteString(blk.Text)
		default:
			// 图片等非文本块：上游文本通道处理不了，明确拒绝而不是静默丢弃。
			return "", fmt.Errorf("不支持的内容块类型 %q（本通道只处理文本，请先用视觉工具转成文字）", blk.Type)
		}
	}
	return b.String(), nil
}

// normalizeTools 过滤掉非 function 类型的工具。
func normalizeTools(in []capy.ToolDef) []capy.ToolDef {
	out := make([]capy.ToolDef, 0, len(in))
	for _, t := range in {
		if t.Type != "" && t.Type != "function" {
			continue
		}
		if strings.TrimSpace(t.Function.Name) == "" {
			continue
		}
		out = append(out, t)
	}
	return out
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// ---------------------------------------------------------------- 响应

// ChatCompletion 是 OpenAI 非流式响应。
type ChatCompletion struct {
	ID      string   `json:"id"`
	Object  string   `json:"object"`
	Created int64    `json:"created"`
	Model   string   `json:"model"`
	Choices []Choice `json:"choices"`
	Usage   Usage    `json:"usage"`
	Capy    *Meta    `json:"capy,omitempty"`
}

// Choice 是一条候选。
type Choice struct {
	Index        int          `json:"index"`
	Message      *RespMessage `json:"message,omitempty"`
	Delta        *RespMessage `json:"delta,omitempty"`
	FinishReason *string      `json:"finish_reason"`
}

// RespMessage 是响应消息体。
type RespMessage struct {
	Role             string          `json:"role,omitempty"`
	Content          *string         `json:"content"`
	ReasoningContent string          `json:"reasoning_content,omitempty"`
	ToolCalls        []capy.ToolCall `json:"tool_calls,omitempty"`
}

// Usage 是 OpenAI usage 结构。
type Usage struct {
	PromptTokens            int                 `json:"prompt_tokens"`
	CompletionTokens        int                 `json:"completion_tokens"`
	TotalTokens             int                 `json:"total_tokens"`
	PromptTokensDetails     *UsagePromptDetails `json:"prompt_tokens_details,omitempty"`
	CompletionTokensDetails *UsageCompDetails   `json:"completion_tokens_details,omitempty"`
}

// UsagePromptDetails 是输入明细。
type UsagePromptDetails struct {
	CachedTokens int `json:"cached_tokens"`
}

// UsageCompDetails 是输出明细。
type UsageCompDetails struct {
	ReasoningTokens int `json:"reasoning_tokens"`
}

// usageOf 把上游 usage 转成 OpenAI 形状。
func usageOf(u capy.Usage) Usage {
	out := Usage{PromptTokens: u.InputTokens, CompletionTokens: u.OutputTokens, TotalTokens: u.TotalTokens}
	if out.TotalTokens == 0 {
		out.TotalTokens = out.PromptTokens + out.CompletionTokens
	}
	if u.CacheReadTokens > 0 {
		out.PromptTokensDetails = &UsagePromptDetails{CachedTokens: u.CacheReadTokens}
	}
	if u.ReasoningTokens > 0 {
		out.CompletionTokensDetails = &UsageCompDetails{ReasoningTokens: u.ReasoningTokens}
	}
	return out
}

// finishOf 把上游 stop 原因映射成 OpenAI finish_reason。
func finishOf(reply *UReply) string {
	if len(reply.ToolCalls) > 0 {
		return "tool_calls"
	}
	switch strings.ToLower(reply.FinishReason) {
	case "length", "max_tokens", "max_output_tokens":
		return "length"
	case "content_filter", "refusal":
		return "content_filter"
	case "aborted", "dropped", "interrupted":
		return "stop"
	}
	return "stop"
}

// BuildChatCompletion 生成非流式响应。
func BuildChatCompletion(reply *UReply, model string, created int64) *ChatCompletion {
	text := reply.Text
	msg := &RespMessage{Role: "assistant", ReasoningContent: reply.Reasoning, ToolCalls: reply.ToolCalls}
	if text != "" || len(reply.ToolCalls) == 0 {
		msg.Content = &text
	}
	fr := finishOf(reply)
	return &ChatCompletion{
		ID: "chatcmpl-" + capy.ShortID(), Object: "chat.completion",
		Created: created, Model: model,
		Choices: []Choice{{Index: 0, Message: msg, FinishReason: &fr}},
		Usage:   usageOf(reply.Usage),
		Capy:    &reply.Meta,
	}
}

// ---------------------------------------------------------------- SSE

// ChatSink 写 OpenAI SSE 帧。
type ChatSink struct {
	emit    func(string) error
	id      string
	model   string
	created int64
	include bool
	started bool
}

// NewChatSink 构造 OpenAI SSE 输出器。
func NewChatSink(emit func(string) error, model string, created int64, includeUsage bool) *ChatSink {
	return &ChatSink{emit: emit, id: "chatcmpl-" + capy.ShortID(), model: model, created: created, include: includeUsage}
}

func (s *ChatSink) chunk(delta *RespMessage, finish *string) error {
	c := map[string]any{
		"id": s.id, "object": "chat.completion.chunk",
		"created": s.created, "model": s.model,
		"choices": []map[string]any{{"index": 0, "delta": delta, "finish_reason": finish}},
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return err
	}
	return s.emit("data: " + string(raw) + "\n\n")
}

// Start 写角色帧。
func (s *ChatSink) Start() error {
	s.started = true
	return s.chunk(&RespMessage{Role: "assistant"}, nil)
}

// Text 写正文增量。
func (s *ChatSink) Text(t string) error {
	if t == "" {
		return nil
	}
	return s.chunk(&RespMessage{Content: &t}, nil)
}

// Reasoning 写思考增量。
func (s *ChatSink) Reasoning(t string) error {
	if t == "" {
		return nil
	}
	return s.chunk(&RespMessage{ReasoningContent: t}, nil)
}

// ToolCall 写一个完整工具调用。
func (s *ChatSink) ToolCall(c capy.ToolCall) error {
	return s.chunk(&RespMessage{ToolCalls: []capy.ToolCall{c}}, nil)
}

// Finish 写收尾帧与 usage。
func (s *ChatSink) Finish(reply *UReply) error {
	fr := finishOf(reply)
	if err := s.chunk(&RespMessage{}, &fr); err != nil {
		return err
	}
	if s.include {
		raw, err := json.Marshal(map[string]any{
			"id": s.id, "object": "chat.completion.chunk",
			"created": s.created, "model": s.model,
			"choices": []any{}, "usage": usageOf(reply.Usage),
		})
		if err != nil {
			return err
		}
		if err := s.emit("data: " + string(raw) + "\n\n"); err != nil {
			return err
		}
	}
	return s.emit("data: [DONE]\n\n")
}

// Fail 在开流之后报错。
func (s *ChatSink) Fail(msg string) error {
	raw, _ := json.Marshal(map[string]any{"error": map[string]any{"message": msg, "type": "upstream_error"}})
	if err := s.emit("data: " + string(raw) + "\n\n"); err != nil {
		return err
	}
	return s.emit("data: [DONE]\n\n")
}
