package capy

import (
	"encoding/json"
	"testing"
	"time"
)

func TestModelFree(t *testing.T) {
	yes := true
	base := Model{
		ID: "deepseek/x-ads", Auth: "capy", Ads: &yes,
		Pricing: map[string]float64{"input": 0, "output": 0, "cacheRead": 0},
		Route:   &Route{Kind: "capy"},
	}
	cases := []struct {
		name   string
		mutate func(*Model)
		want   bool
	}{
		{"baseline free", func(m *Model) {}, true},
		{"no ads flag", func(m *Model) { m.Ads = nil }, false},
		{"ads false", func(m *Model) { f := false; m.Ads = &f }, false},
		{"byok", func(m *Model) { m.BYOK = true }, false},
		{"auth not capy", func(m *Model) { m.Auth = "byok" }, false},
		{"priced", func(m *Model) { m.Pricing["input"] = 0.001 }, false},
		{"missing price key", func(m *Model) { delete(m.Pricing, "cacheRead") }, false},
		{"route locked", func(m *Model) { m.Route.Locked = true }, false},
		{"route not capy", func(m *Model) { m.Route.Kind = "org" }, false},
		{"route skipped", func(m *Model) { m.Route.Skipped = "insufficient" }, false},
		{"unavailable", func(m *Model) { m.Unavailable = map[string]any{"reason": "quota"} }, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := base
			pricing := map[string]float64{"input": 0, "output": 0, "cacheRead": 0}
			m.Pricing = pricing
			route := Route{Kind: "capy"}
			m.Route = &route
			tc.mutate(&m)
			if got := m.Free(); got != tc.want {
				t.Fatalf("Free() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestExtractAnswer(t *testing.T) {
	events := []Event{
		{ID: "1", Kind: "assistant", State: "committed", Payload: &EventPayload{
			Blocks:     []Block{{Type: "thinking", Text: "思考不该出现"}},
			Usage:      &Usage{InputTokens: 1000, OutputTokens: 10},
			StopReason: "tool_use",
		}},
		{ID: "2", Kind: "assistant", State: "pending", Payload: &EventPayload{
			Blocks: []Block{{Type: "text", Text: "未提交，不该出现"}},
		}},
		{ID: "3", Kind: "assistant", State: "committed", Payload: &EventPayload{
			Blocks:     []Block{{Type: "tool_use", ToolName: "message_user", Args: &ToolArgs{State: "final", Text: "最终答案"}}},
			Usage:      &Usage{InputTokens: 1200, OutputTokens: 20},
			StopReason: "end_turn",
		}},
	}
	text, usage, stop, steps, ok := ExtractAnswer(events)
	if !ok || text != "最终答案" {
		t.Fatalf("text=%q ok=%v", text, ok)
	}
	if steps != 2 {
		t.Fatalf("steps=%d, want 2（只数 committed）", steps)
	}
	// 输入取最后一步快照（1200），输出跨步累加（10+20）。
	if usage.InputTokens != 1200 {
		t.Fatalf("input=%d, want 1200（最后一步快照）", usage.InputTokens)
	}
	if usage.OutputTokens != 30 {
		t.Fatalf("output=%d, want 30（跨步累加）", usage.OutputTokens)
	}
	if stop != "end_turn" {
		t.Fatalf("stop=%q", stop)
	}
}

func TestExtractAnswerFallsBackToTextBlocks(t *testing.T) {
	events := []Event{
		{ID: "1", Kind: "assistant", State: "committed", Payload: &EventPayload{
			Blocks: []Block{{Type: "text", Text: "第一段"}, {Type: "text", Text: "第二段"}},
		}},
	}
	text, _, _, _, ok := ExtractAnswer(events)
	if !ok || text != "第一段第二段" {
		t.Fatalf("text=%q", text)
	}
}

func TestExtractAnswerEmpty(t *testing.T) {
	events := []Event{{ID: "1", Kind: "assistant", State: "committed", Payload: &EventPayload{}}}
	if _, _, _, _, ok := ExtractAnswer(events); ok {
		t.Fatal("空回答不该返回 ok")
	}
}

func TestEventError(t *testing.T) {
	events := []Event{
		{ID: "1", Kind: "assistant", State: "committed"},
		{ID: "2", Kind: "error", Payload: &EventPayload{Code: "rate_limited", Message: "慢点", Retryable: true}},
	}
	err := EventError(events)
	if err == nil {
		t.Fatal("应识别出错误事件")
	}
	if StatusOf(err) != 502 {
		t.Fatalf("status=%d", StatusOf(err))
	}
}

func TestCountNativeToolUse(t *testing.T) {
	now := "2026-01-01T00:00:05Z"
	events := []Event{
		{ID: "1", Kind: "assistant", CreatedAt: now, Payload: &EventPayload{
			Blocks: []Block{
				{Type: "tool_use", ToolName: "read"},
				{Type: "tool_use", ToolName: "bash"},
				{Type: "tool_use", ToolName: "message_user"}, // 平台答复工具不算
			},
		}},
	}
	since, _ := time.Parse(time.RFC3339, "2026-01-01T00:00:00Z")
	if n := countNativeToolUse(events, since); n != 2 {
		t.Fatalf("n=%d, want 2", n)
	}
}

func TestJSONStringFieldPrefix(t *testing.T) {
	cases := []struct{ in, want string }{
		{`{"text":"你好"}`, "你好"},
		{`{"text":"你`, "你"},
		{`{"state":"final","text":"abc"}`, "abc"},
		{`{"text":"a\"b"}`, `a"b`},
		{`{"text":"line\nbreak"}`, "line\nbreak"},
		{`{"other":1}`, ""},
		{`not json`, ""},
	}
	for _, c := range cases {
		got, _ := jsonStringFieldPrefix(c.in, "text")
		if got != c.want {
			t.Fatalf("%q → %q, want %q", c.in, got, c.want)
		}
	}
}

func TestJWTExpiry(t *testing.T) {
	// {"exp":1700000000}
	tok := "x." + base64Raw(`{"exp":1700000000}`) + ".y"
	exp, ok := jwtExpiry(tok)
	if !ok || exp.Unix() != 1700000000 {
		t.Fatalf("exp=%v ok=%v", exp, ok)
	}
	if _, ok := jwtExpiry("garbage"); ok {
		t.Fatal("非法 JWT 不该解析成功")
	}
}

func TestNewULIDFormat(t *testing.T) {
	id := NewULID()
	if len(id) != 26 {
		t.Fatalf("len=%d", len(id))
	}
	for _, r := range id {
		if !containsRune(ulidAlphabet, r) {
			t.Fatalf("非法字符 %q", r)
		}
	}
	if NewULID() == id {
		t.Fatal("两次生成不该相同")
	}
}

func TestClampReasoning(t *testing.T) {
	m := Model{Efforts: []string{"low", "medium", "high"}, DefaultEffort: "medium"}
	cases := map[string]string{
		"low": "low", "medium": "medium", "high": "high",
		"minimal": "low", "max": "high", "xhigh": "high",
		"": "medium", "weird": "medium",
	}
	for want, exp := range cases {
		if got := ClampReasoning(m, want); got != exp {
			t.Fatalf("ClampReasoning(%q)=%q, want %q", want, got, exp)
		}
	}
}

func TestPickModel(t *testing.T) {
	yes := true
	free := Model{ID: "free-ads", Auth: "capy", Ads: &yes,
		Pricing: map[string]float64{"input": 0, "output": 0, "cacheRead": 0},
		Route:   &Route{Kind: "capy"}}
	paid := Model{ID: "paid", Auth: "capy", Ads: &yes,
		Pricing: map[string]float64{"input": 0.01, "output": 0.02, "cacheRead": 0},
		Route:   &Route{Kind: "capy"}}
	models := []Model{paid, free}

	if got, err := PickModel(models, "paid"); err != nil || got != "free-ads" {
		t.Fatalf("付费模型不该被选中: %q %v", got, err)
	}
	if got, err := PickModel(models, "free-ads"); err != nil || got != "free-ads" {
		t.Fatalf("got=%q err=%v", got, err)
	}
	if _, err := PickModel([]Model{paid}, ""); err == nil {
		t.Fatal("没有免费模型时应报错")
	}
}

// ---------------------------------------------------------------- helpers

func containsRune(s string, r rune) bool {
	for _, c := range s {
		if c == r {
			return true
		}
	}
	return false
}

func base64Raw(s string) string {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	var out []byte
	b := []byte(s)
	for i := 0; i < len(b); i += 3 {
		var n uint32
		rem := len(b) - i
		n = uint32(b[i]) << 16
		if rem > 1 {
			n |= uint32(b[i+1]) << 8
		}
		if rem > 2 {
			n |= uint32(b[i+2])
		}
		out = append(out, alphabet[(n>>18)&63], alphabet[(n>>12)&63])
		if rem > 1 {
			out = append(out, alphabet[(n>>6)&63])
		}
		if rem > 2 {
			out = append(out, alphabet[n&63])
		}
	}
	return string(out)
}

var _ = json.Marshal
