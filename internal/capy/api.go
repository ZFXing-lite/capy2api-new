package capy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ----------------------------------------------------------------- web 通道

// Me 读取当前登录用户。
func (s *Session) Me(ctx context.Context) (map[string]any, error) {
	var out map[string]any
	err := s.Do(ctx, http.MethodGet, "/app/me", "", nil, &out)
	return out, err
}

// Organizations 读取账号所属组织。
func (s *Session) Organizations(ctx context.Context) ([]Organization, error) {
	var raw any
	if err := s.Do(ctx, http.MethodGet, "/app/organizations", "", nil, &raw); err != nil {
		return nil, err
	}
	items, err := asList(raw)
	if err != nil {
		return nil, err
	}
	out := make([]Organization, 0, len(items))
	for _, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		org := Organization{}
		org.ID, _ = m["id"].(string)
		org.Name, _ = m["name"].(string)
		if v, ok := m["defaultProjectId"].(string); ok {
			org.DefaultProjectID = v
		}
		if org.ID != "" {
			out = append(out, org)
		}
	}
	return out, nil
}

// Models 拉取模型目录（未经免费过滤）。
func (s *Session) Models(ctx context.Context, org string) ([]Model, error) {
	path := "/app/models"
	if org != "" {
		path += "?orgId=" + url.QueryEscape(org)
	}
	var raw any
	if err := s.Do(ctx, http.MethodGet, path, org, nil, &raw); err != nil {
		return nil, err
	}
	items, err := asList(raw)
	if err != nil {
		return nil, err
	}
	out := make([]Model, 0, len(items))
	for _, item := range items {
		b, err := json.Marshal(item)
		if err != nil {
			continue
		}
		var m Model
		if json.Unmarshal(b, &m) != nil || m.ID == "" {
			continue
		}
		out = append(out, m)
	}
	return out, nil
}

// FreeModels 只返回可以零费用跑通的模型。
func (s *Session) FreeModels(ctx context.Context, org string) ([]Model, error) {
	all, err := s.Models(ctx, org)
	if err != nil {
		return nil, err
	}
	out := make([]Model, 0, len(all))
	for _, m := range all {
		if m.Free() {
			out = append(out, m)
		}
	}
	return out, nil
}

// CreateJamRequest 是 POST /app/orgs/{org}/jams 的请求体。
type CreateJamRequest struct {
	JamID     string         `json:"jamId"`
	RequestID string         `json:"requestId"`
	Title     string         `json:"title,omitempty"`
	Message   string         `json:"message"`
	Model     ModelSelection `json:"model"`
	Device    *Device        `json:"device,omitempty"`
	Files     []FileRef      `json:"files,omitempty"`
	ClientKey string         `json:"clientKey,omitempty"`
}

// ModelSelection 是上游的模型选择。
type ModelSelection struct {
	ModelID       string `json:"modelId"`
	ReasoningMode string `json:"reasoningMode,omitempty"`
}

// Device 指定线程落点。
type Device struct {
	DeviceID  string    `json:"deviceId"`
	Workspace Workspace `json:"workspace"`
}

// Workspace 是设备侧工作目录策略。
type Workspace struct {
	Kind            string   `json:"kind"`
	Root            string   `json:"root"`
	Base            string   `json:"base,omitempty"`
	Repos           []string `json:"repos,omitempty"`
	StartFromOrigin bool     `json:"startFromOrigin"`
}

// CreateJam 在组织下创建线程（device 模式）。
func (s *Session) CreateJam(ctx context.Context, org string, req CreateJamRequest) (*Thread, error) {
	var t Thread
	if err := s.Do(ctx, http.MethodPost, fmt.Sprintf("/app/orgs/%s/jams", org), org, req, &t); err != nil {
		return nil, err
	}
	return &t, nil
}

// CreateJamInProject 在项目下创建线程（web 模式）。
func (s *Session) CreateJamInProject(ctx context.Context, org, projectID string, req CreateJamRequest) (*Thread, error) {
	var t Thread
	path := fmt.Sprintf("/app/orgs/%s/projects/%s/jams", org, projectID)
	if err := s.Do(ctx, http.MethodPost, path, org, req, &t); err != nil {
		return nil, err
	}
	return &t, nil
}

// GetJam 读取线程状态。
func (s *Session) GetJam(ctx context.Context, org, jamID string) (*Thread, error) {
	var t Thread
	if err := s.Do(ctx, http.MethodGet, fmt.Sprintf("/app/orgs/%s/jams/%s", org, jamID), org, nil, &t); err != nil {
		return nil, err
	}
	return &t, nil
}

// EventsPage 是事件分页响应。
type EventsPage struct {
	Items  []Event `json:"items"`
	Cursor *string `json:"cursor"`
}

// Events 读取一页事件。
func (s *Session) Events(ctx context.Context, org, jamID, cursor string) (*EventsPage, error) {
	path := fmt.Sprintf("/app/orgs/%s/jams/%s/events", org, jamID)
	if cursor != "" {
		path += "?cursor=" + url.QueryEscape(cursor)
	}
	var page EventsPage
	if err := s.Do(ctx, http.MethodGet, path, org, nil, &page); err != nil {
		return nil, err
	}
	return &page, nil
}

// AllEvents 跟随 cursor 拉全量事件（上限 50 页，防上游 cursor 异常导致死循环）。
func (s *Session) AllEvents(ctx context.Context, org, jamID string) ([]Event, error) {
	var all []Event
	cursor := ""
	for i := 0; i < 50; i++ {
		page, err := s.Events(ctx, org, jamID, cursor)
		if err != nil {
			return nil, err
		}
		all = append(all, page.Items...)
		if page.Cursor == nil || *page.Cursor == "" || *page.Cursor == cursor {
			return all, nil
		}
		cursor = *page.Cursor
	}
	return all, nil
}

// SendMessage 向线程追加消息。
func (s *Session) SendMessage(ctx context.Context, org, jamID string, body map[string]any) error {
	return s.Do(ctx, http.MethodPost, fmt.Sprintf("/app/orgs/%s/jams/%s/message", org, jamID), org, body, nil)
}

// Interrupt 打断正在运行的回合。
func (s *Session) Interrupt(ctx context.Context, org, jamID string) error {
	return s.Do(ctx, http.MethodPost, fmt.Sprintf("/app/orgs/%s/jams/%s/interrupt", org, jamID), org, map[string]any{}, nil)
}

// DeleteJams 批量删除线程，返回每条的结果。
func (s *Session) DeleteJams(ctx context.Context, org string, ids []string) (map[string]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var out struct {
		Outcomes []struct {
			JamID   string `json:"jamId"`
			Outcome string `json:"outcome"`
		} `json:"outcomes"`
	}
	err := s.Do(ctx, http.MethodPost, fmt.Sprintf("/app/orgs/%s/jams/delete", org), org,
		map[string]any{"jamIds": ids}, &out)
	if err != nil {
		return nil, err
	}
	res := make(map[string]string, len(out.Outcomes))
	for _, o := range out.Outcomes {
		res[o.JamID] = o.Outcome
	}
	return res, nil
}

// ListJams 列出线程（用于挑选模板线程）。
func (s *Session) ListJams(ctx context.Context, org string, limit int) ([]Thread, error) {
	if limit <= 0 {
		limit = 50
	}
	var raw any
	if err := s.Do(ctx, http.MethodGet, fmt.Sprintf("/app/orgs/%s/jams?limit=%d", org, limit), org, nil, &raw); err != nil {
		return nil, err
	}
	items, err := asList(raw)
	if err != nil {
		return nil, err
	}
	out := make([]Thread, 0, len(items))
	for _, item := range items {
		b, err := json.Marshal(item)
		if err != nil {
			continue
		}
		var t Thread
		if json.Unmarshal(b, &t) == nil && t.ID != "" {
			out = append(out, t)
		}
	}
	return out, nil
}

// CreateSideThread 从父线程派生子线程：继承上下文，但不需要桌面端在线。
func (s *Session) CreateSideThread(ctx context.Context, org, parentJam string) (string, error) {
	var out map[string]any
	path := fmt.Sprintf("/app/orgs/%s/jams/%s/side-threads", org, parentJam)
	if err := s.Do(ctx, http.MethodPost, path, org, map[string]any{}, &out); err != nil {
		return "", err
	}
	for _, k := range []string{"id", "jamId", "threadId"} {
		if v, ok := out[k].(string); ok && v != "" {
			return v, nil
		}
	}
	if jam, ok := out["jam"].(map[string]any); ok {
		if v, ok := jam["id"].(string); ok && v != "" {
			return v, nil
		}
	}
	return "", &Error{Status: 502, Tag: "capy/Decode", Message: "子线程响应里没有 id"}
}

// ListProjects 读取组织下的项目。
func (s *Session) ListProjects(ctx context.Context, org string) ([]Project, error) {
	var raw any
	if err := s.Do(ctx, http.MethodGet, fmt.Sprintf("/app/orgs/%s/projects", org), org, nil, &raw); err != nil {
		return nil, err
	}
	items, err := asList(raw)
	if err != nil {
		return nil, err
	}
	out := make([]Project, 0, len(items))
	for _, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		p := Project{}
		p.ID, _ = m["id"].(string)
		p.Name, _ = m["name"].(string)
		if p.ID != "" {
			out = append(out, p)
		}
	}
	return out, nil
}

// ThreadAd 读取线程广告（广告赞助模型的展示凭据）。
func (s *Session) ThreadAd(ctx context.Context, org, jamID string) (map[string]any, error) {
	var out map[string]any
	err := s.Do(ctx, http.MethodGet, fmt.Sprintf("/app/orgs/%s/jams/%s/ad", org, jamID), org, nil, &out)
	return out, err
}

// ----------------------------------------------------------------- 文件上传

// UploadFile 走三段式上传：登记 → PUT 到预签名地址 → 拿到 fileId。
func (s *Session) UploadFile(ctx context.Context, org, name, mediaType string, data []byte) (*FileRef, error) {
	body := map[string]any{
		"files": []map[string]any{{
			"name":      name,
			"mediaType": mediaType,
			"sizeBytes": len(data),
		}},
	}
	var out struct {
		Files []struct {
			FileID    string `json:"fileId"`
			Name      string `json:"name"`
			UploadURL string `json:"uploadUrl"`
			Method    string `json:"method"`
		} `json:"files"`
		Items []struct {
			FileID    string `json:"fileId"`
			Name      string `json:"name"`
			UploadURL string `json:"uploadUrl"`
		} `json:"items"`
	}
	if err := s.Do(ctx, http.MethodPost, fmt.Sprintf("/app/orgs/%s/files", org), org, body, &out); err != nil {
		return nil, err
	}
	var fileID, uploadURL string
	switch {
	case len(out.Files) > 0:
		fileID, uploadURL = out.Files[0].FileID, out.Files[0].UploadURL
	case len(out.Items) > 0:
		fileID, uploadURL = out.Items[0].FileID, out.Items[0].UploadURL
	}
	if fileID == "" {
		return nil, &Error{Status: 502, Tag: "capy/Decode", Message: "文件登记响应里没有 fileId"}
	}
	if uploadURL != "" {
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, uploadURL, bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		req.Header.Set("content-type", mediaType)
		resp, err := s.HTTP.Do(req)
		if err != nil {
			return nil, fmt.Errorf("上传文件失败: %w", err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<14))
		if resp.StatusCode < 200 || resp.StatusCode > 299 {
			return nil, &Error{Status: resp.StatusCode, Message: "文件上传被拒", Body: string(raw)}
		}
	}
	return &FileRef{FileID: fileID, Name: name, MediaType: mediaType, SizeBytes: int64(len(data))}, nil
}

// ----------------------------------------------------------------- 辅助

// asList 兼容数组与 {items:[...]} 两种返回形态。
func asList(raw any) ([]any, error) {
	switch v := raw.(type) {
	case []any:
		return v, nil
	case map[string]any:
		if items, ok := v["items"].([]any); ok {
			return items, nil
		}
		return nil, errors.New("响应里没有 items")
	default:
		return nil, errors.New("响应形态无法识别")
	}
}

// WaitIdle 阻塞到线程进入 idle/failed（用于清理前收尾）。
func (s *Session) WaitIdle(ctx context.Context, org, jamID string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		t, err := s.GetJam(ctx, org, jamID)
		if err != nil {
			return err
		}
		switch t.State() {
		case "idle", "done", "complete", "finished":
			return nil
		case "error", "failed":
			return fmt.Errorf("上游回合失败: %s", t.State())
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return errors.New("等待线程空闲超时")
}

// ping 探测上游连通性（面板「测试连接」用）。
func (s *Session) Ping(ctx context.Context) error {
	_, err := s.Organizations(ctx)
	return err
}

var _ = strings.TrimSpace
