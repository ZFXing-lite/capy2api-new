package gateway

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/ZFXing-lite/capy2api/internal/capy"
)

// ---------------------------------------------------------------- 请求解析

type responsesItem struct {
	Type string `json:"type"`
	Role string `json:"role,omitempty"`
	// message
	Content json.RawMessage `json:"content,omitempty"`
	// function_call
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
	CallID    string `json:"call_id,omitempty"`
	ID        string `json:"id,omitempty"`
	// function_call_output
	Output string `json:"output,omitempty"`
}

type responsesInputPart struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

// ResponsesRequest 是 POST /v1/responses 的请求体。
type ResponsesRequest struct {
	Model        string          `json:"model"`
	Input        json.RawMessage `json:"input,omitempty"`
	Instructions string          `json:"instructions,omitempty"`
	Stream       bool            `json:"stream,omitempty"`
	Tools        []struct {
		Type        string          `json:"type"`
		Name        string          `json:"name"`
		Description string          `json:"description,omitempty"`
		Parameters  json.RawMessage `json:"parameters,omitempty"`
	} `json:"tools,omitempty"`
	ToolChoice        json.RawMessage `json:"tool_choice,omitempty"`
	ParallelToolCalls *bool           `json:"parallel_tool_calls,omitempty"`
	Reasoning         *struct {
		Effort string `json:"effort,omitempty"`
	} `json:"reasoning,omitempty"`
	MaxOutputTokens    int    `json:"max_output_tokens,omitempty"`
	PreviousResponseID string `json:"previous_response_id,omitempty"`
	User               string `json:"user,omitempty"`
}

// ParseResponses 把 Responses 请求转成内部请求。
func ParseResponses(raw []byte) (*URequest, error) {
	var in ResponsesRequest
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, fmt.Errorf("请求体不是合法 JSON: %w", err)
	}
	req := &URequest{
		Model: in.Model, Stream: in.Stream, Parallel: true,
		System: in.Instructions, MaxTokens: in.MaxOutputTokens, User: in.User,
		ToolChoice: in.ToolChoice,
	}
	if in.ParallelToolCalls != nil {
		req.Parallel = *in.ParallelToolCalls
	}
	if in.Reasoning != nil {
		req.Reasoning = in.Reasoning.Effort
	}
	req.ConversationKey = in.PreviousResponseID
	for _, t := range in.Tools {
		// 只接受 function 类型；web_search/computer_use 等宿主工具上游无法执行。
		if t.Type != "" && t.Type != "function" {
			continue
		}
		var def capy.ToolDef
		def.Type = "function"
		def.Function.Name = t.Name
		def.Function.Description = t.Description
		if len(t.Parameters) > 0 {
			def.Function.Parameters = t.Parameters
		} else {
			def.Function.Parameters = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		if strings.TrimSpace(t.Name) != "" {
			req.Tools = append(req.Tools, def)
		}
	}

	if len(in.Input) == 0 {
		return nil, fmt.Errorf("input 不能为空")
	}
	// input 可以是字符串，也可以是 item 数组。
	var plain string
	if err := json.Unmarshal(in.Input, &plain); err == nil {
		req.Messages = append(req.Messages, UMessage{Role: "user", Text: plain})
		return req, nil
	}
	var items []responsesItem
	if err := json.Unmarshal(in.Input, &items); err != nil {
		return nil, fmt.Errorf("input 只支持字符串或 item 数组")
	}
	for _, it := range items {
		switch it.Type {
		case "message", "":
			text, err := responsesContent(it.Content)
			if err != nil {
				return nil, err
			}
			role := it.Role
			if role == "" {
				role = "user"
			}
			if role == "system" || role == "developer" {
				if req.System == "" {
					req.System = text
				} else {
					req.System += "\n\n" + text
				}
				continue
			}
			req.Messages = append(req.Messages, UMessage{Role: role, Text: text})
		case "function_call":
			call := capy.ToolCall{ID: firstNonEmpty(it.CallID, it.ID, "call_"+capy.ShortID()), Type: "function"}
			call.Function.Name = it.Name
			args := strings.TrimSpace(it.Arguments)
			if args == "" {
				args = "{}"
			}
			call.Function.Arguments = args
			// 挂到最后一条 assistant 消息上；没有就新建。
			if n := len(req.Messages); n > 0 && req.Messages[n-1].Role == "assistant" {
				req.Messages[n-1].ToolCalls = append(req.Messages[n-1].ToolCalls, call)
			} else {
				req.Messages = append(req.Messages, UMessage{Role: "assistant", ToolCalls: []capy.ToolCall{call}})
			}
		case "function_call_output":
			req.Messages = append(req.Messages, UMessage{
				Role: "tool", Text: it.Output, ToolCallID: it.CallID,
			})
		case "reasoning":
			// 历史推理不回灌。
		default:
			return nil, fmt.Errorf("不支持的 input item 类型 %q", it.Type)
		}
	}
	if len(req.Messages) == 0 && req.System == "" {
		return nil, fmt.Errorf("input 里没有可用消息")
	}
	return req, nil
}

// responsesContent 拍平 message 的 content。
func responsesContent(raw json.RawMessage) (string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s, nil
	}
	var parts []responsesInputPart
	if err := json.Unmarshal(raw, &parts); err != nil {
		return "", fmt.Errorf("content 只支持字符串或 [{type:input_text,text:...}]")
	}
	var b strings.Builder
	for _, p := range parts {
		switch p.Type {
		case "input_text", "output_text", "text", "":
			b.WriteString(p.Text)
		case "input_image":
			return "", fmt.Errorf("不支持 input_image（本通道只处理文本）")
		}
	}
	return b.String(), nil
}

// ---------------------------------------------------------------- 响应

// ResponsesResponse 是 Responses 响应体。
type ResponsesResponse struct {
	ID        string         `json:"id"`
	Object    string         `json:"object"`
	CreatedAt int64          `json:"created_at"`
	Status    string         `json:"status"`
	Model     string         `json:"model"`
	Output    []ResponseItem `json:"output"`
	Usage     *ResponseUsage `json:"usage,omitempty"`
	Capy      *Meta          `json:"capy,omitempty"`
}

// ResponseItem 是输出条目。
type ResponseItem struct {
	Type    string             `json:"type"`
	ID      string             `json:"id"`
	Status  string             `json:"status,omitempty"`
	Role    string             `json:"role,omitempty"`
	Content []ResponseTextPart `json:"content,omitempty"`
	// function_call
	CallID    string `json:"call_id,omitempty"`
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
	// reasoning
	Summary []ResponseTextPart `json:"summary,omitempty"`
}

// ResponseTextPart 是文本片段。
type ResponseTextPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// ResponseUsage 是 Responses usage。
type ResponseUsage struct {
	InputTokens         int                   `json:"input_tokens"`
	InputTokensDetails  *ResponseTokenDetails `json:"input_tokens_details,omitempty"`
	OutputTokens        int                   `json:"output_tokens"`
	OutputTokensDetails *ResponseTokenDetails `json:"output_tokens_details,omitempty"`
	TotalTokens         int                   `json:"total_tokens"`
}

// ResponseTokenDetails 是 token 明细。
type ResponseTokenDetails struct {
	CachedTokens    int `json:"cached_tokens,omitempty"`
	ReasoningTokens int `json:"reasoning_tokens,omitempty"`
}

// BuildResponses 生成非流式响应。
func BuildResponses(reply *UReply, model string, created int64) *ResponsesResponse {
	res := &ResponsesResponse{
		ID: "resp_" + capy.ShortID(), Object: "response", CreatedAt: created,
		Status: "completed", Model: model, Capy: &reply.Meta,
	}
	if reply.Reasoning != "" {
		res.Output = append(res.Output, ResponseItem{
			Type: "reasoning", ID: "rs_" + capy.ShortID(),
			Summary: []ResponseTextPart{{Type: "summary_text", Text: reply.Reasoning}},
		})
	}
	if reply.Text != "" {
		res.Output = append(res.Output, ResponseItem{
			Type: "message", ID: "msg_" + capy.ShortID(), Status: "completed", Role: "assistant",
			Content: []ResponseTextPart{{Type: "output_text", Text: reply.Text}},
		})
	}
	for _, c := range reply.ToolCalls {
		res.Output = append(res.Output, ResponseItem{
			Type: "function_call", ID: "fc_" + capy.ShortID(), Status: "completed",
			CallID: c.ID, Name: c.Function.Name, Arguments: c.Function.Arguments,
		})
	}
	u := &ResponseUsage{
		InputTokens: reply.Usage.InputTokens, OutputTokens: reply.Usage.OutputTokens,
		TotalTokens: reply.Usage.TotalTokens,
	}
	if u.TotalTokens == 0 {
		u.TotalTokens = u.InputTokens + u.OutputTokens
	}
	if reply.Usage.CacheReadTokens > 0 {
		u.InputTokensDetails = &ResponseTokenDetails{CachedTokens: reply.Usage.CacheReadTokens}
	}
	if reply.Usage.ReasoningTokens > 0 {
		u.OutputTokensDetails = &ResponseTokenDetails{ReasoningTokens: reply.Usage.ReasoningTokens}
	}
	res.Usage = u
	return res
}

// ---------------------------------------------------------------- SSE

// ResponsesSink 写 Responses SSE 帧。
//
// 事件序列（Codex 严格依赖）：
// response.created → response.in_progress →
// response.output_item.added → response.content_part.added →
// response.output_text.delta* → response.output_text.done →
// response.content_part.done → response.output_item.done →
// response.completed
type ResponsesSink struct {
	emit     func(event, data string) error
	id       string
	model    string
	created  int64
	seq      int
	msgID    string
	msgOpen  bool
	reasonID string
	text     strings.Builder
	reason   strings.Builder
	started  bool
}

// NewResponsesSink 构造 Responses SSE 输出器。
func NewResponsesSink(emit func(event, data string) error, model string, created int64) *ResponsesSink {
	return &ResponsesSink{
		emit: emit, id: "resp_" + capy.ShortID(), model: model, created: created,
		msgID: "msg_" + capy.ShortID(), reasonID: "rs_" + capy.ShortID(),
	}
}

func (s *ResponsesSink) send(event string, payload map[string]any) error {
	s.seq++
	payload["sequence_number"] = s.seq
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return s.emit(event, string(raw))
}

func (s *ResponsesSink) shell(status string, output []ResponseItem) map[string]any {
	if output == nil {
		output = []ResponseItem{}
	}
	return map[string]any{
		"type": "response", "id": s.id, "object": "response",
		"created_at": s.created, "status": status, "model": s.model, "output": output,
	}
}

// Start 写创建与进行中事件。
func (s *ResponsesSink) Start() error {
	s.started = true
	if err := s.send("response.created", map[string]any{"type": "response.created", "response": s.shell("in_progress", nil)}); err != nil {
		return err
	}
	return s.send("response.in_progress", map[string]any{"type": "response.in_progress", "response": s.shell("in_progress", nil)})
}

// openMessage 开启 assistant 消息条目。
func (s *ResponsesSink) openMessage() error {
	if s.msgOpen {
		return nil
	}
	if err := s.closeReasoning(); err != nil {
		return err
	}
	s.msgOpen = true
	item := ResponseItem{Type: "message", ID: s.msgID, Status: "in_progress", Role: "assistant", Content: []ResponseTextPart{}}
	if err := s.send("response.output_item.added", map[string]any{
		"type": "response.output_item.added", "output_index": 0, "item": item,
	}); err != nil {
		return err
	}
	return s.send("response.content_part.added", map[string]any{
		"type": "response.content_part.added", "item_id": s.msgID, "output_index": 0,
		"content_index": 0, "part": ResponseTextPart{Type: "output_text", Text: ""},
	})
}

// closeReasoning 关闭推理条目。
func (s *ResponsesSink) closeReasoning() error {
	if s.reason.Len() == 0 {
		return nil
	}
	txt := s.reason.String()
	s.reason.Reset()
	item := ResponseItem{Type: "reasoning", ID: s.reasonID, Summary: []ResponseTextPart{{Type: "summary_text", Text: txt}}}
	return s.send("response.output_item.done", map[string]any{
		"type": "response.output_item.done", "output_index": 0, "item": item,
	})
}

// Text 写正文增量。
func (s *ResponsesSink) Text(t string) error {
	if t == "" {
		return nil
	}
	if err := s.openMessage(); err != nil {
		return err
	}
	s.text.WriteString(t)
	return s.send("response.output_text.delta", map[string]any{
		"type": "response.output_text.delta", "item_id": s.msgID,
		"output_index": 0, "content_index": 0, "delta": t,
	})
}

// Reasoning 写思考增量。
func (s *ResponsesSink) Reasoning(t string) error {
	if t == "" {
		return nil
	}
	if s.msgOpen {
		return nil // 已经有正文了，迟到的不再补推理条目
	}
	s.reason.WriteString(t)
	return s.send("response.reasoning_summary_text.delta", map[string]any{
		"type": "response.reasoning_summary_text.delta", "item_id": s.reasonID, "delta": t,
	})
}

// ToolCall 写一个函数调用条目。
func (s *ResponsesSink) ToolCall(c capy.ToolCall) error {
	item := ResponseItem{
		Type: "function_call", ID: "fc_" + capy.ShortID(), Status: "completed",
		CallID: c.ID, Name: c.Function.Name, Arguments: c.Function.Arguments,
	}
	return s.send("response.output_item.done", map[string]any{
		"type": "response.output_item.done", "output_index": 1, "item": item,
	})
}

// Finish 写完成事件。
func (s *ResponsesSink) Finish(reply *UReply) error {
	if s.msgOpen {
		txt := s.text.String()
		if err := s.send("response.output_text.done", map[string]any{
			"type": "response.output_text.done", "item_id": s.msgID,
			"output_index": 0, "content_index": 0, "text": txt,
		}); err != nil {
			return err
		}
		if err := s.send("response.content_part.done", map[string]any{
			"type": "response.content_part.done", "item_id": s.msgID,
			"output_index": 0, "content_index": 0,
			"part": ResponseTextPart{Type: "output_text", Text: txt},
		}); err != nil {
			return err
		}
		if err := s.send("response.output_item.done", map[string]any{
			"type": "response.output_item.done", "output_index": 0,
			"item": ResponseItem{
				Type: "message", ID: s.msgID, Status: "completed", Role: "assistant",
				Content: []ResponseTextPart{{Type: "output_text", Text: txt}},
			},
		}); err != nil {
			return err
		}
	}
	if err := s.closeReasoning(); err != nil {
		return err
	}
	final := BuildResponses(reply, s.model, s.created)
	return s.send("response.completed", map[string]any{
		"type": "response.completed", "response": final,
	})
}

// Fail 在开流之后报错。
func (s *ResponsesSink) Fail(msg string) error {
	return s.send("response.failed", map[string]any{
		"type": "response.failed",
		"response": map[string]any{
			"id": s.id, "object": "response", "status": "failed", "model": s.model,
			"error": map[string]any{"code": "upstream_error", "message": msg},
		},
	})
}
