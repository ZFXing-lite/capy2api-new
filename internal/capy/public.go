package capy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// PublicClient 是官方公开 API（api.capy.ai/api/v1）的客户端。
//
// 与网页端 /app/* 是两套完全不同的接口：
//   - 认证：capy_ 开头的组织级 API key，长期有效，不需要 Clerk cookie
//   - 线程：/threads，status 是 working/waiting/idle/failed/archived
//   - 流式：/threads/{id}/stream 标准 SSE，assistant 帧直接给增量正文
//   - 工具：tool_call 帧是 agent 自己的工具，不是客户端的 function call
//
// 这条通道给的是真正的逐字流，网页端只能拿到「预览 + 已提交」两段。
type PublicClient struct {
	BaseURL string
	APIKey  string
	HTTP    *http.Client
}

// NewPublicClient 构造官方 API 客户端。
func NewPublicClient(baseURL, apiKey string) *PublicClient {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = "https://api.capy.ai/api/v1"
	}
	return &PublicClient{
		BaseURL: strings.TrimRight(baseURL, "/"),
		APIKey:  strings.TrimSpace(apiKey),
		HTTP: &http.Client{
			Timeout: 60 * time.Second,
			Transport: &http.Transport{
				MaxIdleConns:        64,
				MaxIdleConnsPerHost: 16,
				IdleConnTimeout:     90 * time.Second,
			},
		},
	}
}

// do 发起一次 JSON 请求。
func (c *PublicClient) do(ctx context.Context, method, path string, body, out any) error {
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, rdr)
	if err != nil {
		return err
	}
	req.Header.Set("authorization", "Bearer "+c.APIKey)
	req.Header.Set("accept", "application/json")
	req.Header.Set("user-agent", "capy2api")
	if body != nil {
		req.Header.Set("content-type", "application/json")
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return &Error{Tag: "capy/Transport", Message: err.Error(), Retryable: true}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return parseError(resp, raw)
	}
	if out == nil || len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return &Error{Status: 502, Tag: "capy/Decode", Message: "解析官方 API 响应失败", Body: truncate(string(raw), 400)}
	}
	return nil
}

// PublicModel 是官方 GET /models 的条目。
type PublicModel struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	Billing        string   `json:"billing"`
	Route          string   `json:"route"`
	ReasoningModes []string `json:"reasoningModes"`
	Fast           bool     `json:"fast"`
	Pro            bool     `json:"pro"`
	Ultrafast      bool     `json:"ultrafast"`
}

// Models 列出官方 API 可见的模型。
func (c *PublicClient) Models(ctx context.Context) ([]PublicModel, error) {
	var out struct {
		Items   []PublicModel `json:"items"`
		Default *struct {
			ModelID string `json:"modelId"`
			Source  string `json:"source"`
		} `json:"default"`
	}
	if err := c.do(ctx, http.MethodGet, "/models", nil, &out); err != nil {
		return nil, err
	}
	res := make([]PublicModel, 0, len(out.Items))
	for _, m := range out.Items {
		if m.ID != "" {
			res = append(res, m)
		}
	}
	return res, nil
}

// Projects 列出项目。
func (c *PublicClient) Projects(ctx context.Context) ([]Project, error) {
	var out struct {
		Items []Project `json:"items"`
	}
	if err := c.do(ctx, http.MethodGet, "/projects", nil, &out); err != nil {
		return nil, err
	}
	return out.Items, nil
}

// CreateThreadRequest 是 POST /threads 的请求体。
type CreateThreadRequest struct {
	RequestID  string `json:"requestId"`
	ProjectID  string `json:"projectId,omitempty"`
	Title      string `json:"title,omitempty"`
	Message    string `json:"message,omitempty"`
	AuthorID   string `json:"authorId,omitempty"`
	Visibility string `json:"visibility,omitempty"`
	Model      *struct {
		ModelID       string `json:"modelId"`
		ReasoningMode string `json:"reasoningMode,omitempty"`
	} `json:"model,omitempty"`
}

// CreateThread 创建线程。
func (c *PublicClient) CreateThread(ctx context.Context, req CreateThreadRequest) (*Thread, error) {
	if req.RequestID == "" {
		req.RequestID = NewUUID()
	}
	var t Thread
	if err := c.do(ctx, http.MethodPost, "/threads", req, &t); err != nil {
		return nil, err
	}
	return &t, nil
}

// GetThread 读取线程状态。
func (c *PublicClient) GetThread(ctx context.Context, id string) (*Thread, error) {
	var t Thread
	if err := c.do(ctx, http.MethodGet, "/threads/"+id, nil, &t); err != nil {
		return nil, err
	}
	return &t, nil
}

// SendMessage 向线程发消息。
func (c *PublicClient) SendMessage(ctx context.Context, threadID, text, delivery string) error {
	body := map[string]any{"text": text}
	if delivery != "" {
		body["delivery"] = delivery
	}
	return c.do(ctx, http.MethodPost, "/threads/"+threadID+"/message", body, nil)
}

// Archive 归档线程（官方 API 用归档代替删除）。
func (c *PublicClient) Archive(ctx context.Context, threadID string) error {
	return c.do(ctx, http.MethodPost, "/threads/"+threadID+"/archive", nil, nil)
}

// Transcript 读取全量消息（跟随 cursor）。
func (c *PublicClient) Transcript(ctx context.Context, threadID string) ([]TranscriptMessage, error) {
	var all []TranscriptMessage
	var out struct {
		Items  []TranscriptMessage `json:"items"`
		Cursor *string             `json:"cursor"`
	}
	after := ""
	for i := 0; i < 50; i++ {
		path := "/threads/" + threadID + "/messages"
		if after != "" {
			path += "?after=" + after
		}
		out.Items, out.Cursor = nil, nil
		if err := c.do(ctx, http.MethodGet, path, nil, &out); err != nil {
			return nil, err
		}
		all = append(all, out.Items...)
		if out.Cursor == nil || *out.Cursor == "" || *out.Cursor == after {
			break
		}
		after = *out.Cursor
	}
	return all, nil
}

// TranscriptMessage 是官方 transcript 的一条。
type TranscriptMessage struct {
	ID        string `json:"id"`
	Source    string `json:"source"`
	Tool      string `json:"tool"`
	Text      string `json:"text"`
	CallID    string `json:"callId"`
	Model     string `json:"model"`
	CreatedAt string `json:"createdAt"`
}

// StreamEvent 是官方 SSE 的一帧。
type StreamEvent struct {
	Event string          `json:"event"`
	ID    string          `json:"id"`
	Data  json.RawMessage `json:"data"`
}

// RunPublicTurn 用官方 API 跑一次回合。
//
// 关键点：status=idle 时再发消息会有一段时间仍读到 idle，
// 所以先用 Last-Event-ID 记基线，再发消息，然后开流直到 done。
func (c *PublicClient) RunPublicTurn(ctx context.Context, req TurnRequest) (*TurnResult, error) {
	if strings.TrimSpace(req.Prompt) == "" {
		return nil, errors.New("prompt 为空")
	}
	if req.Timeout <= 0 {
		req.Timeout = 300 * time.Second
	}
	turnCtx, cancel := context.WithTimeout(ctx, req.Timeout)
	defer cancel()

	started := time.Now()
	res := &TurnResult{}
	var threadID string

	if strings.TrimSpace(req.ExistingJam) != "" {
		threadID = req.ExistingJam
		msgs, err := c.Transcript(turnCtx, threadID)
		if err != nil {
			return nil, err
		}
		baseline := ""
		if n := len(msgs); n > 0 {
			baseline = msgs[n-1].ID
		}
		if err := c.SendMessage(turnCtx, threadID, req.Prompt, "queue"); err != nil {
			return nil, fmt.Errorf("发送消息失败: %w", err)
		}
		return c.follow(turnCtx, threadID, baseline, started, req, res)
	}

	body := CreateThreadRequest{
		RequestID: NewUUID(),
		ProjectID: req.ProjectID,
		Title:     req.Title,
		Message:   req.Prompt,
	}
	if req.Model != "" {
		body.Model = &struct {
			ModelID       string `json:"modelId"`
			ReasoningMode string `json:"reasoningMode,omitempty"`
		}{ModelID: req.Model, ReasoningMode: req.Reasoning}
	}
	th, err := c.CreateThread(turnCtx, body)
	if err != nil {
		return nil, fmt.Errorf("创建线程失败: %w", err)
	}
	threadID = th.ID
	res.JamID = threadID
	return c.follow(turnCtx, threadID, "", started, req, res)
}

// follow 开 SSE 跟随一次 run，直到 done。
func (c *PublicClient) follow(ctx context.Context, threadID, lastEventID string, started time.Time,
	req TurnRequest, res *TurnResult) (*TurnResult, error) {

	path := c.BaseURL + "/threads/" + threadID + "/stream?until=run"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("authorization", "Bearer "+c.APIKey)
	httpReq.Header.Set("accept", "text/event-stream")
	if lastEventID != "" {
		httpReq.Header.Set("last-event-id", lastEventID)
	}
	// SSE 不能带全局超时，单独给一个只限制握手的 client。
	streamer := &http.Client{Transport: c.HTTP.Transport}
	resp, err := streamer.Do(httpReq)
	if err != nil {
		return nil, &Error{Tag: "capy/Stream", Message: err.Error(), Retryable: true}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<14))
		return nil, parseError(resp, raw)
	}

	var (
		text      strings.Builder
		reasoning strings.Builder
		liveByID  = map[string]*strings.Builder{}
		lastAsst  string
		steps     int
		stop      string
		firstAt   time.Time
	)
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64<<10), 8<<20)
	var evName string
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "":
			evName = ""
			continue
		case strings.HasPrefix(line, "event:"):
			evName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			continue
		case strings.HasPrefix(line, "retry:"), strings.HasPrefix(line, ":"):
			continue
		case !strings.HasPrefix(line, "data:"):
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" {
			continue
		}
		switch evName {
		case "assistant":
			var f struct {
				CallID string `json:"callId"`
				Text   string `json:"text"`
			}
			if json.Unmarshal([]byte(payload), &f) == nil && f.Text != "" {
				if firstAt.IsZero() {
					firstAt = time.Now()
				}
				b := liveByID[f.CallID]
				if b == nil {
					b = &strings.Builder{}
					liveByID[f.CallID] = b
				}
				b.WriteString(f.Text)
				lastAsst = f.CallID
				if req.OnText != nil {
					req.OnText(f.Text)
				}
			}
		case "tool_call":
			var f struct {
				Name string `json:"name"`
				Text string `json:"text"`
			}
			if json.Unmarshal([]byte(payload), &f) == nil && f.Name != "" && req.OnTool != nil {
				req.OnTool(f.Name)
			}
		case "turn":
			var f struct {
				Phase   string `json:"phase"`
				Outcome string `json:"outcome"`
			}
			_ = json.Unmarshal([]byte(payload), &f)
			if f.Phase == "start" {
				steps++
			}
			if f.Phase == "end" && f.Outcome != "" {
				stop = f.Outcome
			}
		case "transcript":
			var m TranscriptMessage
			if json.Unmarshal([]byte(payload), &m) != nil {
				continue
			}
			switch m.Source {
			case "assistant":
				// 已提交的整段替换同 callId 的增量累加，避免重复。
				text.Reset()
				text.WriteString(m.Text)
				if b := liveByID[m.CallID]; b != nil {
					b.Reset()
					b.WriteString(m.Text)
				}
			case "tool":
				if m.Tool != "" && m.Tool != "message_user" {
					res.ToolsUsed = appendUnique(res.ToolsUsed, m.Tool)
				}
			}
		case "done":
			goto finished
		case "error":
			var f struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			}
			_ = json.Unmarshal([]byte(payload), &f)
			goto finished
		}
	}
finished:
	// 没有已提交帧时回落到增量累加。
	if text.Len() == 0 && lastAsst != "" {
		if b := liveByID[lastAsst]; b != nil {
			text.WriteString(b.String())
		}
	}
	res.Text = text.String()
	res.Reasoning = strings.TrimSpace(reasoning.String())
	res.Steps = steps
	res.StopReason = stop
	if !firstAt.IsZero() {
		res.TTFB = firstAt.Sub(started)
	}
	res.Duration = time.Since(started)
	if strings.TrimSpace(res.Text) == "" {
		// 流没拿到正文时兜底读一次 transcript。
		if msgs, err := c.Transcript(context.WithoutCancel(ctx), threadID); err == nil {
			for i := len(msgs) - 1; i >= 0; i-- {
				if msgs[i].Source == "assistant" && strings.TrimSpace(msgs[i].Text) != "" {
					res.Text = msgs[i].Text
					break
				}
			}
		}
	}
	if strings.TrimSpace(res.Text) == "" {
		return nil, errors.New("回合结束但没有拿到正文")
	}
	return res, nil
}

func appendUnique(list []string, v string) []string {
	for _, x := range list {
		if x == v {
			return list
		}
	}
	return append(list, v)
}
