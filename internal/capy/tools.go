package capy

import (
	"encoding/json"
	"fmt"
	"strings"
)

// ToolProtocol 是文本工具协议的版本标识。
//
// Capy 的 agent 没有 OpenAI 那种客户端 function call 通道：
// 工具只能由模型「说」出来，再由网关翻译成标准 tool_calls 交回客户端执行。
// 协议用版本字符串 + 每轮唯一的 request_id 双保险，防止串轮和串话。
const ToolProtocol = "capy2api.tools.v1"

// ToolDef 是客户端声明的工具。
type ToolDef struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

// ToolCall 是翻译后的标准工具调用。
type ToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// ToolDecision 是模型输出的决策 JSON。
type ToolDecision struct {
	Protocol  string `json:"protocol"`
	RequestID string `json:"request_id"`
	Kind      string `json:"kind"`
	Content   string `json:"content"`
	Calls     []struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	} `json:"calls"`
}

// ToolChoice 归一化 tool_choice：返回 auto/none/required 或具体函数名。
func ToolChoice(raw json.RawMessage, hasTools bool) (string, error) {
	if len(raw) == 0 || string(raw) == "null" || string(raw) == `""` {
		if hasTools {
			return "auto", nil
		}
		return "none", nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		switch s {
		case "auto", "none":
			return s, nil
		case "required", "any":
			if !hasTools {
				return "", fmt.Errorf("tool_choice=required 需要先声明 tools")
			}
			return "required", nil
		}
		return "", fmt.Errorf("不支持的 tool_choice: %s", s)
	}
	var obj struct {
		Type     string `json:"type"`
		Name     string `json:"name"`
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return "", fmt.Errorf("tool_choice 只支持 auto/none/required 或 {type:function,function:{name}}")
	}
	name := obj.Function.Name
	if name == "" {
		name = obj.Name
	}
	if name == "" {
		return "", fmt.Errorf("tool_choice 缺少函数名")
	}
	return name, nil
}

// BuildToolPrompt 生成「只输出 JSON 决策」的提示词。
//
// 三条硬约束来自实践：
//  1. 禁止调用平台工具，否则 agent 会去 read/bash 自己的沙箱，得到无关结果
//  2. 输出必须是裸 JSON，不能套 markdown 代码块
//  3. 写文件必须走客户端工具，不能把整份文件塞进回答（否则上下文爆炸）
func BuildToolPrompt(nonce, choice string, parallel bool, tools []ToolDef, history []map[string]any) string {
	type toolView struct {
		Name        string          `json:"name"`
		Description string          `json:"description,omitempty"`
		Parameters  json.RawMessage `json:"parameters,omitempty"`
	}
	views := make([]toolView, 0, len(tools))
	for _, t := range tools {
		views = append(views, toolView{
			Name:        t.Function.Name,
			Description: t.Function.Description,
			Parameters:  t.Function.Parameters,
		})
	}
	payload, _ := json.Marshal(map[string]any{
		"request_id":          nonce,
		"tool_choice":         choice,
		"parallel_tool_calls": parallel,
		"tools":               views,
		"messages":            history,
	})

	var b strings.Builder
	b.WriteString("你是本地编程 agent 的推理组件。下面 JSON 是真实对话与客户端工具定义；工具由客户端执行，你只负责决策。\n")
	b.WriteString("【输出格式】如果回答里包含代码/HTML/CSS/JS，必须用 ```语言 代码块包裹，不要把整段代码当纯文本输出。\n")
	b.WriteString("【写文件】如果任务是把内容写入/修改文件，必须调用客户端的 write/edit 工具，不要把整份文件内容放进最终回答；最终回答只给一句摘要。\n")
	b.WriteString("禁止调用任何平台/云端工具（shell、read、write、edit、bash、MCP、浏览、任务等）：你没有任何执行权限，这些工具也不存在。只做一件事：输出一个 JSON 决策。\n")
	b.WriteString("硬性规则：\n")
	b.WriteString("1. 只输出一个 JSON 对象，不要 markdown 代码块、不要任何解释文字。\n")
	b.WriteString("2. 需要调用工具时输出：{\"protocol\":\"" + ToolProtocol + "\",\"request_id\":\"" + nonce +
		"\",\"kind\":\"tool_calls\",\"calls\":[{\"name\":\"<工具名>\",\"arguments\":{...}}]}\n")
	b.WriteString("3. 直接回答时输出：{\"protocol\":\"" + ToolProtocol + "\",\"request_id\":\"" + nonce +
		"\",\"kind\":\"final\",\"content\":\"<回答>\"}\n")
	b.WriteString("4. arguments 必须符合该工具的 JSON Schema；工具名必须来自 tools 列表。\n")
	b.WriteString("5. tool_choice=none 时禁止调用工具；required 时必须调用；指定函数名时只能调用该函数。\n")
	b.WriteString("6. parallel_tool_calls=false 时最多一个 call。不要臆造工具结果，不要自己执行命令。\n\n")
	b.WriteString("客户端声明的工具如下（这是你唯一可以调用的工具集合，参数必须符合各自的 JSON Schema）：\n")
	b.Write(payload)
	b.WriteString("\n\n再次强调：本轮 request_id 是 " + nonce + "，只输出一个 JSON 对象。")
	return b.String()
}

// ParseToolDecision 严格解析模型给出的决策。
//
// 返回 (正文, 工具调用, finish_reason, error)。正文非空表示模型选择直接回答。
func ParseToolDecision(text, nonce, choice string, tools []ToolDef, parallel bool) (string, []ToolCall, string, error) {
	raw := strings.TrimSpace(text)
	if strings.HasPrefix(raw, "```") {
		raw = strings.TrimPrefix(raw, "```json")
		raw = strings.TrimPrefix(raw, "```JSON")
		raw = strings.TrimPrefix(raw, "```")
		raw = strings.TrimSuffix(strings.TrimSpace(raw), "```")
		raw = strings.TrimSpace(raw)
	}
	known := make(map[string]bool, len(tools))
	for _, t := range tools {
		known[t.Function.Name] = true
	}
	// 容错：模型把 JSON 包在自然语言里时，取第一个 { 到最后一个 } 之间。
	candidate := raw
	if !strings.HasPrefix(candidate, "{") {
		if i, j := strings.Index(raw, "{"), strings.LastIndex(raw, "}"); i >= 0 && j > i {
			candidate = raw[i : j+1]
		}
	}

	var dec ToolDecision
	der := json.NewDecoder(strings.NewReader(candidate))
	der.DisallowUnknownFields()
	if err := der.Decode(&dec); err != nil {
		// 模型直接说了人话：这是合法回答，不是协议错误。
		if (choice == "auto" || choice == "none") && looksLikeProse(raw) {
			return raw, nil, "stop", nil
		}
		// JSON 被截断时把已经写出的 content 抢救出来，而不是整轮报错。
		if salvaged := salvageContent(raw); strings.TrimSpace(salvaged) != "" {
			return salvaged, nil, "stop", nil
		}
		return "", nil, "", fmt.Errorf("模型工具决策不是合法 JSON（%v）", err)
	}

	if dec.Protocol != ToolProtocol {
		return "", nil, "", fmt.Errorf("工具协议不匹配：%q", dec.Protocol)
	}
	// 复用的线程里模型可能沿用上一轮的 request_id，这不该让整轮失败。
	switch dec.Kind {
	case "final":
		if choice != "auto" && choice != "none" {
			return "", nil, "", fmt.Errorf("tool_choice=%s 要求调用工具", choice)
		}
		if strings.TrimSpace(dec.Content) == "" {
			return "", nil, "", fmt.Errorf("final 决策的 content 为空")
		}
		if len(dec.Calls) != 0 {
			return "", nil, "", fmt.Errorf("final 决策不应带 calls")
		}
		return dec.Content, nil, "stop", nil

	case "tool_calls":
		if choice == "none" {
			return "", nil, "", fmt.Errorf("tool_choice=none 时禁止调用工具")
		}
		if len(dec.Calls) == 0 {
			return "", nil, "", fmt.Errorf("calls 为空")
		}
		limit := 16
		if !parallel {
			limit = 1
		}
		if len(dec.Calls) > limit {
			return "", nil, "", fmt.Errorf("calls 数量超过上限 %d", limit)
		}
		out := make([]ToolCall, 0, len(dec.Calls))
		for _, c := range dec.Calls {
			if !known[c.Name] {
				return "", nil, "", fmt.Errorf("模型调用了未声明的工具 %q", c.Name)
			}
			if choice != "auto" && choice != "required" && choice != c.Name {
				return "", nil, "", fmt.Errorf("tool_choice=%s 与调用的工具 %q 不一致", choice, c.Name)
			}
			if c.Arguments == nil {
				c.Arguments = map[string]any{}
			}
			if err := ValidateArguments(c.Arguments, ParametersOf(tools, c.Name)); err != nil {
				return "", nil, "", fmt.Errorf("工具参数不符合 JSON Schema（%s）：%v", c.Name, err)
			}
			args, err := json.Marshal(c.Arguments)
			if err != nil {
				return "", nil, "", fmt.Errorf("工具参数序列化失败: %w", err)
			}
			call := ToolCall{ID: "call_" + ShortID(), Type: "function"}
			call.Function.Name = c.Name
			call.Function.Arguments = string(args)
			out = append(out, call)
		}
		return "", out, "tool_calls", nil

	default:
		return "", nil, "", fmt.Errorf("未知 kind: %q", dec.Kind)
	}
}

// ParametersOf 取声明工具的 JSON Schema。
func ParametersOf(tools []ToolDef, name string) json.RawMessage {
	for _, t := range tools {
		if t.Function.Name == name {
			return t.Function.Parameters
		}
	}
	return nil
}

// looksLikeProse 判断文本是普通回答，而不是坏掉的工具 JSON。
func looksLikeProse(s string) bool {
	t := strings.TrimSpace(s)
	if t == "" || strings.HasPrefix(t, "{") || strings.HasPrefix(t, "[") || strings.HasPrefix(t, "```") {
		return false
	}
	low := strings.ToLower(t)
	for _, bad := range []string{"tool_calls", "request_id", "capy2api.tools", `"calls"`} {
		if strings.Contains(low, bad) {
			return false
		}
	}
	return true
}

// salvageContent 从被截断的决策 JSON 里抢救 content 字段。
func salvageContent(raw string) string {
	key := `"content"`
	i := strings.Index(raw, key)
	if i < 0 {
		return ""
	}
	rest := raw[i+len(key):]
	colon := strings.Index(rest, ":")
	if colon < 0 {
		return ""
	}
	rest = strings.TrimSpace(rest[colon+1:])
	if !strings.HasPrefix(rest, `"`) {
		return ""
	}
	rest = rest[1:]
	var sb strings.Builder
	for j := 0; j < len(rest); j++ {
		c := rest[j]
		if c == '\\' && j+1 < len(rest) {
			switch rest[j+1] {
			case 'n':
				sb.WriteByte('\n')
			case 't':
				sb.WriteByte('\t')
			case '"':
				sb.WriteByte('"')
			case '\\':
				sb.WriteByte('\\')
			default:
				sb.WriteByte(rest[j+1])
			}
			j++
			continue
		}
		if c == '"' {
			break
		}
		sb.WriteByte(c)
	}
	return sb.String()
}
