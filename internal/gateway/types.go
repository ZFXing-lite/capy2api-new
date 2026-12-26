// Package gateway 把三种客户端协议（OpenAI Chat / Anthropic Messages /
// OpenAI Responses）统一成同一种内部请求，再翻译回各自的响应与 SSE 帧。
//
// 设计要点：内部只有一种 URequest/UReply，协议差异全部集中在 adapter 里。
// 这样新增协议只需要写一个 adapter，不用碰上游调用与流式骨架。
package gateway

import (
	"encoding/json"
	"time"

	"github.com/ZFXing-lite/capy2api/internal/capy"
)

// UMessage 是归一化后的消息。
type UMessage struct {
	Role       string
	Text       string
	ToolCalls  []capy.ToolCall
	ToolCallID string
	Name       string
}

// URequest 是归一化请求。
type URequest struct {
	Model       string
	Messages    []UMessage
	System      string
	Tools       []capy.ToolDef
	ToolChoice  json.RawMessage
	Parallel    bool
	Stream      bool
	StreamUsage bool
	Reasoning   string
	MaxTokens   int
	// ConversationKey 用于会话复用（同一 key 固定一条上游线程）。
	ConversationKey string
	// User 是下游标识（用于日志）。
	User string
}

// UReply 是归一化回复。
type UReply struct {
	Text         string
	Reasoning    string
	ToolCalls    []capy.ToolCall
	FinishReason string
	Usage        capy.Usage
	// Meta 是上游诊断信息（首字延迟、上下文构成等）。
	Meta Meta
}

// Meta 是回合诊断。
type Meta struct {
	Account       string              `json:"account,omitempty"`
	UpstreamJam   string              `json:"upstream_thread,omitempty"`
	ProviderModel string              `json:"provider_model,omitempty"`
	TTFBMs        int64               `json:"ttfb_ms,omitempty"`
	TotalMs       int64               `json:"total_ms,omitempty"`
	Steps         int                 `json:"steps,omitempty"`
	ToolsUsed     []string            `json:"upstream_tools,omitempty"`
	ContextTokens *capy.ContextTokens `json:"context_tokens,omitempty"`
	Chars         int                 `json:"chars,omitempty"`
	TTFB          time.Duration       `json:"-"`
	Total         time.Duration       `json:"-"`
}

// StreamSink 是流式输出目标。
//
// 单独抽出来是因为三个协议的 SSE 帧格式完全不同：
// adapter 只要实现这几个回调，流式骨架就复用了。
type StreamSink interface {
	// Start 写协议头部（首帧）。
	Start() error
	// Text 正文增量。
	Text(string) error
	// Reasoning 思考增量。
	Reasoning(string) error
	// ToolCall 工具调用（完整参数，不流式分片）。
	ToolCall(capy.ToolCall) error
	// Finish 写收尾帧（含 usage）。
	Finish(reply *UReply) error
	// Fail 在已经开流之后报错（此时 HTTP 状态码已发出）。
	Fail(msg string) error
}
