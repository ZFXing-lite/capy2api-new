package gateway

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/ZFXing-lite/capy2api/internal/capy"
)

// 上下文预算。上游 agent 的提示是「一条消息」，整段历史都要塞进去，
// 所以必须自己控制长度：超了先截断旧历史，再不行才拒绝。
const (
	// maxPromptChars 是单次提示的硬上限（约 500k 汉字）。
	maxPromptChars = 2_000_000
	// keepTailChars 是超限后保留的尾部长度。
	keepTailChars = 1_200_000
	// maxToolSchemaChars 是工具定义序列化后的上限。
	maxToolSchemaChars = 400_000
	// maxToolResultChars 是单个工具结果的截断长度。
	maxToolResultChars = 60_000
)

// RenderPrompt 把归一化请求渲染成给上游 agent 的一条文本消息。
//
// 无工具时：system 段 + 对话 transcript。
// 有工具时：交给 tools 协议的 JSON 决策提示词（工具定义与历史都编码在 JSON 里）。
func RenderPrompt(req *URequest, nonce string) (string, error) {
	if len(req.Messages) == 0 && strings.TrimSpace(req.System) == "" {
		return "", fmt.Errorf("messages 不能为空")
	}

	if len(req.Tools) > 0 {
		choice := "auto"
		if len(req.ToolChoice) > 0 {
			if c, err := capy.ToolChoice(req.ToolChoice, true); err == nil {
				choice = c
			}
		}
		history := historyForPrompt(req)
		prompt := capy.BuildToolPrompt(nonce, choice, req.Parallel, req.Tools, history)
		if len(prompt) > maxPromptChars {
			// 工具模式超限：砍掉最旧的历史再试一次。
			req.Messages = trimHistory(req.Messages, keepTailChars)
			history = historyForPrompt(req)
			prompt = capy.BuildToolPrompt(nonce, choice, req.Parallel, req.Tools, history)
			if len(prompt) > maxPromptChars {
				return "", fmt.Errorf("提示超过上限（%d 字符），请压缩会话或减少工具定义", len(prompt))
			}
		}
		return prompt, nil
	}

	var b strings.Builder
	if s := strings.TrimSpace(req.System); s != "" {
		b.WriteString("[系统]\n")
		b.WriteString(s)
		b.WriteString("\n\n")
	}
	b.WriteString("[对话]\n")
	for _, m := range req.Messages {
		switch m.Role {
		case "user":
			b.WriteString("[user] ")
			b.WriteString(m.Text)
			b.WriteString("\n")
		case "assistant":
			b.WriteString("[assistant] ")
			b.WriteString(m.Text)
			b.WriteString("\n")
		case "tool":
			b.WriteString("[tool 结果] ")
			b.WriteString(truncate(m.Text, maxToolResultChars))
			b.WriteString("\n")
		case "system":
			b.WriteString("[系统] ")
			b.WriteString(m.Text)
			b.WriteString("\n")
		}
	}
	b.WriteString("\n请直接回答最后一条 user 消息。不要调用任何工具。")

	out := b.String()
	if len(out) > maxPromptChars {
		req.Messages = trimHistory(req.Messages, keepTailChars)
		return RenderPrompt(req, nonce)
	}
	return out, nil
}

// historyForPrompt 生成工具协议看到的历史 JSON。
//
// 这里做两件事：
//  1. tool 结果必须带 tool_call_id，否则模型无法把结果对应回自己发起的调用
//  2. assistant 正文截断到 800 字，避免上一轮的大段代码把提示撑爆
func historyForPrompt(req *URequest) []map[string]any {
	out := make([]map[string]any, 0, len(req.Messages)+1)
	if s := strings.TrimSpace(req.System); s != "" {
		out = append(out, map[string]any{"role": "system", "content": s})
	}
	for _, m := range req.Messages {
		item := map[string]any{"role": m.Role, "content": m.Text}
		switch m.Role {
		case "assistant":
			if len(m.ToolCalls) > 0 {
				item["tool_calls"] = m.ToolCalls
				item["content"] = ""
			} else if len([]rune(m.Text)) > 800 {
				item["content"] = string([]rune(m.Text)[:800]) + "…（已截断）"
			}
		case "tool":
			item["content"] = truncate(m.Text, maxToolResultChars)
			if m.ToolCallID != "" {
				item["tool_call_id"] = m.ToolCallID
			}
			if m.Name != "" {
				item["name"] = m.Name
			}
		}
		out = append(out, item)
	}
	return out
}

// trimHistory 保留尾部若干字符的消息，并保证不以 tool 结果开头。
func trimHistory(msgs []UMessage, budget int) []UMessage {
	total := 0
	cut := len(msgs)
	for i := len(msgs) - 1; i >= 0; i-- {
		total += len(msgs[i].Text)
		if total > budget {
			cut = i + 1
			break
		}
	}
	if cut <= 0 {
		return msgs
	}
	out := msgs[cut:]
	// 开头若不是 user 消息，向上补一条，避免出现孤立的 tool/assistant 片段。
	for len(out) > 0 && out[0].Role != "user" {
		if cut > 0 {
			cut--
			out = msgs[cut:]
		} else {
			break
		}
	}
	if len(out) == 0 {
		return msgs[len(msgs)-1:]
	}
	return out
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "\n…（已截断）"
}

// ParseArguments 把工具调用参数解析成 map（校验用）。
func ParseArguments(raw string) (map[string]any, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return map[string]any{}, nil
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// Decide 把上游正文翻译成最终回复。
//
// 无工具时正文即回答；有工具时正文是一个 JSON 决策，需要严格解析：
// 解析失败要区分「模型直接说了人话」和「决策真的坏了」，
// 前者是合法回答，后者必须报协议错误，不能把半截 JSON 当答案。
func Decide(text, nonce string, req *URequest) (content string, calls []capy.ToolCall, finish string, err error) {
	if len(req.Tools) == 0 {
		return text, nil, "stop", nil
	}
	choice := "auto"
	if len(req.ToolChoice) > 0 {
		if c, cerr := capy.ToolChoice(req.ToolChoice, true); cerr == nil {
			choice = c
		}
	}
	content, calls, finish, err = capy.ParseToolDecision(text, nonce, choice, req.Tools, req.Parallel)
	if err != nil {
		return "", nil, "", &ProtocolError{Msg: err.Error()}
	}
	return content, calls, finish, nil
}

// ProtocolError 表示模型工具决策不合法（HTTP 422）。
type ProtocolError struct{ Msg string }

func (e *ProtocolError) Error() string { return e.Msg }
