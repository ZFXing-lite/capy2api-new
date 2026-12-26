package capy

import (
	"encoding/json"
	"strings"
	"testing"
)

func testTools() []ToolDef {
	var t1 ToolDef
	t1.Type = "function"
	t1.Function.Name = "Read"
	t1.Function.Description = "读取文件"
	t1.Function.Parameters = json.RawMessage(`{
		"type":"object",
		"properties":{"path":{"type":"string","minLength":1},"limit":{"type":"integer","minimum":1}},
		"required":["path"],
		"additionalProperties":false
	}`)
	var t2 ToolDef
	t2.Type = "function"
	t2.Function.Name = "Bash"
	t2.Function.Parameters = json.RawMessage(`{
		"type":"object",
		"properties":{"cmd":{"type":"string"}},
		"required":["cmd"]
	}`)
	return []ToolDef{t1, t2}
}

func TestParseToolDecisionFinal(t *testing.T) {
	tools := testTools()
	raw := `{"protocol":"capy2api.tools.v1","request_id":"abc","kind":"final","content":"答案是 42"}`
	content, calls, finish, err := ParseToolDecision(raw, "abc", "auto", tools, true)
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	if content != "答案是 42" || len(calls) != 0 || finish != "stop" {
		t.Fatalf("content=%q calls=%d finish=%q", content, len(calls), finish)
	}
}

func TestParseToolDecisionCalls(t *testing.T) {
	tools := testTools()
	raw := `{"protocol":"capy2api.tools.v1","request_id":"abc","kind":"tool_calls",
		"calls":[{"name":"Read","arguments":{"path":"a.txt"}}]}`
	_, calls, finish, err := ParseToolDecision(raw, "abc", "auto", tools, true)
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	if finish != "tool_calls" || len(calls) != 1 {
		t.Fatalf("finish=%q calls=%d", finish, len(calls))
	}
	if calls[0].Function.Name != "Read" {
		t.Fatalf("name=%q", calls[0].Function.Name)
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(calls[0].Function.Arguments), &args); err != nil {
		t.Fatalf("arguments 不是合法 JSON: %v", err)
	}
	if args["path"] != "a.txt" {
		t.Fatalf("args=%v", args)
	}
	if !strings.HasPrefix(calls[0].ID, "call_") {
		t.Fatalf("id=%q", calls[0].ID)
	}
}

func TestParseToolDecisionMarkdownWrapped(t *testing.T) {
	tools := testTools()
	raw := "```json\n" + `{"protocol":"capy2api.tools.v1","request_id":"abc","kind":"final","content":"ok"}` + "\n```"
	content, _, _, err := ParseToolDecision(raw, "abc", "auto", tools, true)
	if err != nil || content != "ok" {
		t.Fatalf("content=%q err=%v", content, err)
	}
}

func TestParseToolDecisionProseFallback(t *testing.T) {
	tools := testTools()
	// 模型直接说了人话：auto 模式下应视为合法回答。
	content, calls, finish, err := ParseToolDecision("HTTP 302 是临时重定向。", "abc", "auto", tools, true)
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	if content != "HTTP 302 是临时重定向。" || len(calls) != 0 || finish != "stop" {
		t.Fatalf("content=%q calls=%d finish=%q", content, len(calls), finish)
	}
}

func TestParseToolDecisionTruncatedSalvage(t *testing.T) {
	tools := testTools()
	raw := `{"protocol":"capy2api.tools.v1","request_id":"abc","kind":"final","content":"被截断的回`
	content, _, _, err := ParseToolDecision(raw, "abc", "auto", tools, true)
	if err != nil {
		t.Fatalf("应该抢救出内容，实际报错: %v", err)
	}
	if content != "被截断的回" {
		t.Fatalf("content=%q", content)
	}
}

func TestParseToolDecisionRejects(t *testing.T) {
	tools := testTools()
	cases := []struct{ name, raw, choice string }{
		{"未知工具", `{"protocol":"capy2api.tools.v1","kind":"tool_calls","calls":[{"name":"Nope","arguments":{}}]}`, "auto"},
		{"缺必填参数", `{"protocol":"capy2api.tools.v1","kind":"tool_calls","calls":[{"name":"Read","arguments":{}}]}`, "auto"},
		{"多余参数", `{"protocol":"capy2api.tools.v1","kind":"tool_calls","calls":[{"name":"Read","arguments":{"path":"a","zzz":1}}]}`, "auto"},
		{"协议版本不对", `{"protocol":"other.v9","kind":"final","content":"x"}`, "auto"},
		{"none 却调工具", `{"protocol":"capy2api.tools.v1","kind":"tool_calls","calls":[{"name":"Read","arguments":{"path":"a"}}]}`, "none"},
		{"required 却回答", `{"protocol":"capy2api.tools.v1","kind":"final","content":"x"}`, "required"},
		{"并行超限", `{"protocol":"capy2api.tools.v1","kind":"tool_calls","calls":[{"name":"Read","arguments":{"path":"a"}},{"name":"Bash","arguments":{"cmd":"ls"}}]}`, "auto"},
		{"final 带 calls", `{"protocol":"capy2api.tools.v1","kind":"final","content":"x","calls":[{"name":"Read","arguments":{"path":"a"}}]}`, "auto"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			parallel := c.name != "并行超限"
			if _, _, _, err := ParseToolDecision(c.raw, "abc", c.choice, tools, parallel); err == nil {
				t.Fatal("应该报错")
			}
		})
	}
}

func TestValidateArgumentsTypes(t *testing.T) {
	tools := testTools()
	schema := ParametersOf(tools, "Read")

	if err := ValidateArguments(map[string]any{"path": "a"}, schema); err != nil {
		t.Fatalf("合法参数报错: %v", err)
	}
	if err := ValidateArguments(map[string]any{"path": ""}, schema); err == nil {
		t.Fatal("空字符串违反 minLength")
	}
	if err := ValidateArguments(map[string]any{"path": "a", "limit": 0}, schema); err == nil {
		t.Fatal("0 违反 minimum")
	}
	if err := ValidateArguments(map[string]any{"path": "a", "limit": 1.5}, schema); err == nil {
		t.Fatal("1.5 不是 integer")
	}
	if err := ValidateArguments(map[string]any{"path": 123}, schema); err == nil {
		t.Fatal("数字违反 string")
	}
	// schema 不合法时不阻塞
	if err := ValidateArguments(map[string]any{"x": 1}, json.RawMessage(`{oops`)); err != nil {
		t.Fatalf("坏 schema 不该阻塞: %v", err)
	}
}

func TestValidateArgumentsRef(t *testing.T) {
	schema := json.RawMessage(`{
		"$defs":{"p":{"type":"string"}},
		"type":"object",
		"properties":{"name":{"$ref":"#/$defs/p"}},
		"required":["name"]
	}`)
	if err := ValidateArguments(map[string]any{"name": "ok"}, schema); err != nil {
		t.Fatalf("合法报错: %v", err)
	}
	if err := ValidateArguments(map[string]any{"name": 1}, schema); err == nil {
		t.Fatal("$ref 指向 string，数字应被拒")
	}
}

func TestBuildToolPromptContainsNonceAndProtocol(t *testing.T) {
	tools := testTools()
	p := BuildToolPrompt("nonce123", "auto", true, tools, []map[string]any{
		{"role": "user", "content": "读一下 a.txt"},
	})
	for _, want := range []string{"nonce123", ToolProtocol, "Read", "Bash", "只输出一个 JSON 对象"} {
		if !strings.Contains(p, want) {
			t.Fatalf("提示缺少 %q", want)
		}
	}
	// 提示里必须明确禁止调用平台工具，否则 agent 会去 read 自己的沙箱。
	if !strings.Contains(p, "禁止调用任何平台/云端工具") {
		t.Fatal("缺少平台工具禁令")
	}
}

func TestToolChoice(t *testing.T) {
	if v, err := ToolChoice(nil, true); err != nil || v != "auto" {
		t.Fatalf("v=%q err=%v", v, err)
	}
	if v, err := ToolChoice(nil, false); err != nil || v != "none" {
		t.Fatalf("v=%q err=%v", v, err)
	}
	if v, err := ToolChoice(json.RawMessage(`"required"`), true); err != nil || v != "required" {
		t.Fatalf("v=%q err=%v", v, err)
	}
	if _, err := ToolChoice(json.RawMessage(`"required"`), false); err == nil {
		t.Fatal("无工具时 required 应报错")
	}
	v, err := ToolChoice(json.RawMessage(`{"type":"function","function":{"name":"Read"}}`), true)
	if err != nil || v != "Read" {
		t.Fatalf("v=%q err=%v", v, err)
	}
	if _, err := ToolChoice(json.RawMessage(`"bogus"`), true); err == nil {
		t.Fatal("未知取值应报错")
	}
}
