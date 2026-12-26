package server

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ZFXing-lite/capy2api/internal/capy"
	"github.com/ZFXing-lite/capy2api/internal/gateway"
	"github.com/ZFXing-lite/capy2api/internal/pool"
	"github.com/ZFXing-lite/capy2api/internal/store"
)

// fakeUpstream 是一个最小的 capy 网页端模拟器。
//
// 它只实现网关真正用到的四件事：Clerk 换票、组织列表、模型目录、线程事件。
// 目的是验证「网关 → 上游」这条链的报文形状，而不是复刻上游全部行为。
type fakeUpstream struct {
	srv      *httptest.Server
	org      string
	models   []map[string]any
	jamSeq   int
	jamText  string
	jamDone  bool
	jams     map[string]*fakeJam
	failNext bool
}

type fakeJam struct {
	id        string
	message   string
	createdAt time.Time
	answered  bool
	answer    string
}

func newFakeUpstream(t *testing.T) *fakeUpstream {
	f := &fakeUpstream{
		org:  "org_test",
		jams: map[string]*fakeJam{},
		models: []map[string]any{
			{
				"id": "deepseek/x-ads", "name": "Flash Ads", "provider": "deepseek",
				"auth": "capy", "ads": true,
				"pricing": map[string]float64{"input": 0, "output": 0, "cacheRead": 0},
				"route":   map[string]any{"kind": "capy"},
				"efforts": []string{"low", "medium", "high"}, "defaultEffort": "medium",
				"limits": map[string]int{"context": 200000, "output": 8192},
			},
			{
				"id": "paid/model", "name": "Paid", "provider": "other",
				"auth": "capy", "ads": true,
				"pricing": map[string]float64{"input": 0.01, "output": 0.02, "cacheRead": 0},
				"route":   map[string]any{"kind": "capy"},
			},
		},
	}
	mux := http.NewServeMux()

	// Clerk 换票
	mux.HandleFunc("/v1/client/sessions/", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"jwt": fakeJWT()})
	})
	mux.HandleFunc("/v1/client", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{
			"response": map[string]any{"sessions": []map[string]any{{"id": "sess_1", "status": "active"}}},
		})
	})

	// 组织 / 模型
	mux.HandleFunc("/app/organizations", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, []map[string]any{{"id": f.org, "name": "Test Org"}})
	})
	mux.HandleFunc("/app/models", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, []map[string]any(f.models))
	})
	mux.HandleFunc("/app/me", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"id": "user_1"})
	})

	// 线程创建（device 模式）
	mux.HandleFunc("/app/orgs/"+f.org+"/jams", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		msg, _ := body["message"].(string)
		id, _ := body["jamId"].(string)
		if id == "" {
			id = "jam_" + capy.NewULID()
		}
		f.jams[id] = &fakeJam{id: id, message: msg, createdAt: time.Now()}
		writeJSON(w, 200, map[string]any{"id": id, "runStatus": "working"})
	})

	// 线程状态
	mux.HandleFunc("/app/orgs/"+f.org+"/jams/", func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/app/orgs/"+f.org+"/jams/")
		parts := strings.Split(path, "/")
		id := parts[0]
		jam := f.jams[id]
		if jam == nil {
			writeJSON(w, 404, map[string]any{"_tag": "capy/ThreadNotFound"})
			return
		}
		switch {
		case path == id && r.Method == http.MethodGet:
			status := "working"
			if jam.answered {
				status = "idle"
			}
			writeJSON(w, 200, map[string]any{"id": id, "runStatus": status})
		case strings.HasSuffix(path, "/events"):
			events := f.eventsFor(jam)
			writeJSON(w, 200, map[string]any{"items": events, "cursor": nil})
		case strings.HasSuffix(path, "/interrupt"):
			writeJSON(w, 200, map[string]any{"ok": true})
		case strings.HasSuffix(path, "/ad"):
			writeJSON(w, 200, map[string]any{"adText": "sponsor"})
		case strings.HasSuffix(path, "/message"):
			writeJSON(w, 200, map[string]any{"id": "msg_1"})
		default:
			http.NotFound(w, r)
		}
	})

	// 批量删除
	mux.HandleFunc("/app/orgs/"+f.org+"/jams/delete", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			JamIDs []string `json:"jamIds"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		out := make([]map[string]any, 0, len(body.JamIDs))
		for _, id := range body.JamIDs {
			delete(f.jams, id)
			out = append(out, map[string]any{"jamId": id, "outcome": "deleted"})
		}
		writeJSON(w, 200, map[string]any{"outcomes": out})
	})

	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

// eventsFor 生成线程事件：模拟上游延迟——创建后约 100ms 才提交答案。
func (f *fakeUpstream) eventsFor(jam *fakeJam) []map[string]any {
	if time.Since(jam.createdAt) < 100*time.Millisecond {
		return []map[string]any{}
	}
	if jam.answer != "" {
		// 已提交过：返回同一份事件，模拟 REST 的累加语义。
		return f.committedEvents(jam)
	}
	// 若 prompt 里要求工具决策，就回一个决策 JSON。
	answer := "这是模拟回答"
	if strings.Contains(jam.message, capy.ToolProtocol) {
		answer = `{"protocol":"capy2api.tools.v1","kind":"tool_calls","calls":[{"name":"Read","arguments":{"path":"a.txt"}}]}`
	}
	jam.answer = answer
	return f.committedEvents(jam)
}

// committedEvents 返回该线程已提交的 assistant 事件。
func (f *fakeUpstream) committedEvents(jam *fakeJam) []map[string]any {
	answer := jam.answer
	return []map[string]any{
		{
			"id": "ev_1", "kind": "assistant", "state": "committed",
			"createdAt": jam.createdAt.Add(120 * time.Millisecond).Format(time.RFC3339Nano),
			"payload": map[string]any{
				"blocks":     []map[string]any{{"type": "text", "text": answer}},
				"usage":      map[string]any{"inputTokens": 120, "outputTokens": 8, "cacheReadTokens": 100},
				"stopReason": "end_turn",
				"model":      map[string]any{"modelId": "deepseek/x-ads", "providerModelId": "deepseek-v4.1"},
			},
		},
	}
}

func fakeJWT() string {
	// {"exp":<now+60s>}，不进真实校验，网关只读 exp。
	payload := fmt.Sprintf(`{"exp":%d}`, time.Now().Add(60*time.Second).Unix())
	return "header." + b64url(payload) + ".sig"
}

func b64url(s string) string {
	const abc = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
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
		out = append(out, abc[(n>>18)&63], abc[(n>>12)&63])
		if rem > 1 {
			out = append(out, abc[(n>>6)&63])
		}
		if rem > 2 {
			out = append(out, abc[n&63])
		}
	}
	return string(out)
}

// newTestServer 组装一个连到 fakeUpstream 的完整服务。
func newTestServer(t *testing.T) (*httptest.Server, *fakeUpstream, string) {
	t.Helper()
	f := newFakeUpstream(t)

	st, err := store.Open(t.TempDir(), "")
	if err != nil {
		t.Fatalf("打开状态目录: %v", err)
	}
	p := pool.New(2)
	tr := capy.NewTransport(f.srv.URL, f.srv.URL, "")
	acct := &pool.Account{
		ID: "acct_test", Name: "test", Org: f.org,
		Session: capy.NewSession(tr, "fake-cookie", "sess_1", ""),
	}
	p.Add(acct)

	cfg := gateway.DefaultEngineConfig()
	cfg.TurnTimeout = 5 * time.Second
	cfg.QueueTimeout = 3 * time.Second
	cfg.PollInterval = 50 * time.Millisecond
	cfg.Realtime = false // 测试里不连真实 WS
	cfg.Mode = "device"
	cfg.ReuseConversation = false
	eng := gateway.NewEngine(p, cfg)

	srv := New(st, p, eng)
	srv.AdminPassword = "adm_test"
	srv.AllowLoopbackKeyless = true

	plain, _, err := st.CreateKey("test-key", nil)
	if err != nil {
		t.Fatalf("创建密钥: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, f, plain
}

func TestChatCompletionEndToEnd(t *testing.T) {
	ts, _, key := newTestServer(t)
	body := `{"model":"deepseek/x-ads","messages":[{"role":"user","content":"你好"}]}`
	resp, err := http.Post(ts.URL+"/v1/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		var e map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&e)
		t.Fatalf("status=%d body=%v", resp.StatusCode, e)
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("解析响应: %v", err)
	}
	if len(out.Choices) != 1 || out.Choices[0].Message.Content != "这是模拟回答" {
		t.Fatalf("响应内容不对: %+v", out.Choices)
	}
	if out.Choices[0].FinishReason != "stop" {
		t.Fatalf("finish_reason=%q", out.Choices[0].FinishReason)
	}
	if out.Usage.PromptTokens != 120 || out.Usage.CompletionTokens != 8 {
		t.Fatalf("usage=%+v", out.Usage)
	}
	_ = key
}

func TestAnthropicEndToEnd(t *testing.T) {
	ts, _, _ := newTestServer(t)
	body := `{"model":"deepseek/x-ads","max_tokens":100,"messages":[{"role":"user","content":"你好"}]}`
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/messages", strings.NewReader(body))
	req.Header.Set("content-type", "application/json")
	req.Header.Set("anthropic-version", "2023-06-01")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	var out struct {
		Type    string `json:"type"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		StopReason string `json:"stop_reason"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if out.Type != "message" || out.StopReason != "end_turn" {
		t.Fatalf("out=%+v", out)
	}
	if len(out.Content) == 0 || out.Content[0].Text != "这是模拟回答" {
		t.Fatalf("content=%+v", out.Content)
	}
}

func TestResponsesEndToEnd(t *testing.T) {
	ts, _, _ := newTestServer(t)
	body := `{"model":"deepseek/x-ads","input":"你好"}`
	resp, err := http.Post(ts.URL+"/v1/responses", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	var out struct {
		Object string `json:"object"`
		Status string `json:"status"`
		Output []struct {
			Type    string `json:"type"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"output"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if out.Status != "completed" {
		t.Fatalf("status=%q", out.Status)
	}
	if len(out.Output) == 0 || out.Output[0].Type != "message" {
		t.Fatalf("output=%+v", out.Output)
	}
}

func TestToolCallingEndToEnd(t *testing.T) {
	ts, _, _ := newTestServer(t)
	body := `{"model":"deepseek/x-ads","messages":[{"role":"user","content":"读 a.txt"}],
		"tools":[{"type":"function","function":{"name":"Read","parameters":{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}}}]}`
	resp, err := http.Post(ts.URL+"/v1/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	var out struct {
		Choices []struct {
			Message struct {
				ToolCalls []struct {
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("解析: %v", err)
	}
	if resp.StatusCode != 200 {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	if len(out.Choices) == 0 {
		t.Fatal("没有 choices")
	}
	if out.Choices[0].FinishReason != "tool_calls" {
		t.Fatalf("finish_reason=%q", out.Choices[0].FinishReason)
	}
	tc := out.Choices[0].Message.ToolCalls
	if len(tc) != 1 || tc[0].Function.Name != "Read" {
		t.Fatalf("tool_calls=%+v", tc)
	}
	if !strings.Contains(tc[0].Function.Arguments, `"a.txt"`) {
		t.Fatalf("arguments=%q", tc[0].Function.Arguments)
	}
}

func TestChatStreamEndToEnd(t *testing.T) {
	ts, _, _ := newTestServer(t)
	body := `{"model":"deepseek/x-ads","stream":true,"stream_options":{"include_usage":true},
		"messages":[{"role":"user","content":"你好"}]}`
	resp, err := http.Post(ts.URL+"/v1/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("content-type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("content-type=%q", ct)
	}
	var sb strings.Builder
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		sb.WriteString(sc.Text())
		sb.WriteString("\n")
	}
	all := sb.String()
	if !strings.Contains(all, "data: [DONE]") {
		t.Fatalf("缺少 [DONE]:\n%s", all)
	}
	if !strings.Contains(all, "这是模拟回答") {
		t.Fatalf("缺少正文:\n%s", all)
	}
	if !strings.Contains(all, `"usage"`) {
		t.Fatalf("include_usage 时应带 usage")
	}
}

func TestAnthropicStreamEndToEnd(t *testing.T) {
	ts, _, _ := newTestServer(t)
	body := `{"model":"deepseek/x-ads","stream":true,"max_tokens":64,"messages":[{"role":"user","content":"你好"}]}`
	resp, err := http.Post(ts.URL+"/v1/messages", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	var sb strings.Builder
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		sb.WriteString(sc.Text())
		sb.WriteString("\n")
	}
	all := sb.String()
	for _, want := range []string{"message_start", "content_block_delta", "message_stop"} {
		if !strings.Contains(all, want) {
			t.Fatalf("缺少事件 %q:\n%s", want, all)
		}
	}
}

func TestAuthRequired(t *testing.T) {
	ts, _, key := newTestServer(t)
	body := `{"model":"deepseek/x-ads","messages":[{"role":"user","content":"hi"}]}`

	// 无密钥（回环 keyless 打开时放行，这里用错误密钥测拒绝）
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("authorization", "Bearer sk-capy-wrong")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("错误密钥应 401，实际 %d", resp.StatusCode)
	}

	// 正确密钥
	req2, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions", strings.NewReader(body))
	req2.Header.Set("authorization", "Bearer "+key)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != 200 {
		t.Fatalf("正确密钥应 200，实际 %d", resp2.StatusCode)
	}
}

func TestModelsEndpoint(t *testing.T) {
	ts, _, key := newTestServer(t)
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/models", nil)
	req.Header.Set("authorization", "Bearer "+key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	var out struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if len(out.Data) != 1 {
		t.Fatalf("只应列出免费模型，实际 %d 个: %+v", len(out.Data), out.Data)
	}
	if out.Data[0].ID != "deepseek/x-ads" {
		t.Fatalf("id=%q", out.Data[0].ID)
	}
}

func TestAdminRequiresAuth(t *testing.T) {
	ts, _, _ := newTestServer(t)
	resp, err := http.Get(ts.URL + "/admin/accounts")
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	// httptest 的 RemoteAddr 是 127.0.0.1，但服务设置了 AdminPassword，
	// 所以无口令必须拒绝。
	if resp.StatusCode != 401 {
		t.Fatalf("无口令应 401，实际 %d", resp.StatusCode)
	}

	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/admin/accounts", nil)
	req.Header.Set("authorization", "Bearer adm_test")
	resp2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != 200 {
		t.Fatalf("正确口令应 200，实际 %d", resp2.StatusCode)
	}
}

func TestHealth(t *testing.T) {
	ts, _, _ := newTestServer(t)
	resp, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status=%d", resp.StatusCode)
	}
}

func TestCountTokens(t *testing.T) {
	ts, _, key := newTestServer(t)
	body := `{"model":"deepseek/x-ads","messages":[{"role":"user","content":"hello world"}]}`
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/messages/count_tokens", strings.NewReader(body))
	req.Header.Set("authorization", "Bearer "+key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	var out struct {
		InputTokens int `json:"input_tokens"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if out.InputTokens <= 0 {
		t.Fatalf("估算为 0")
	}
}
