package server

import (
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/ZFXing-lite/capy2api/internal/store"

	"github.com/ZFXing-lite/capy2api/internal/gateway"
)

const maxBodyBytes = 32 << 20

// readBody 读取并限制请求体大小。
func readBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	if r.Method != http.MethodPost {
		writeError(w, 405, "method_not_allowed", "只支持 POST")
		return nil, false
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes))
	if err != nil {
		writeError(w, 400, "invalid_request", "读取请求体失败: "+err.Error())
		return nil, false
	}
	if len(raw) == 0 {
		writeError(w, 400, "invalid_request", "请求体为空")
		return nil, false
	}
	return raw, true
}

// ---------------------------------------------------------------- OpenAI Chat

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	k, status, msg := s.authClient(r)
	if status != 0 {
		writeError(w, status, "unauthorized", msg)
		return
	}
	raw, ok := readBody(w, r)
	if !ok {
		s.logCall(k, "openai", "", false, 400, nil, "请求体无效")
		return
	}
	req, err := gateway.ParseChat(raw)
	if err != nil {
		writeError(w, 400, "invalid_request", err.Error())
		s.logCall(k, "openai", "", false, 400, nil, err.Error())
		return
	}
	if !modelAllowed(k, req.Model) {
		writeError(w, 404, "model_not_found", fmt.Sprintf("密钥无权使用模型 %q", req.Model))
		s.logCall(k, "openai", req.Model, false, 404, nil, "模型不在白名单")
		return
	}
	s.serveChatCommon(w, r, req, "openai", k)
}

func (s *Server) serveChatCommon(w http.ResponseWriter, r *http.Request, req *gateway.URequest, protocol string, key *store.APIKey) {
	created := time.Now().Unix()

	if !req.Stream {
		reply, err := s.Engine.Run(r.Context(), req, nil)
		if err != nil {
			writeEngineError(w, err)
			s.logCall(key, protocol, req.Model, false, 500, nil, err.Error())
			return
		}
		writeJSON(w, 200, gateway.BuildChatCompletion(reply, req.Model, created))
		s.logCall(key, protocol, req.Model, false, 200, reply, "")
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, 500, "stream_unsupported", "响应不支持流式")
		return
	}
	w.Header().Set("content-type", "text/event-stream; charset=utf-8")
	w.Header().Set("cache-control", "no-cache")
	w.Header().Set("connection", "keep-alive")
	w.Header().Set("x-accel-buffering", "no")
	w.WriteHeader(http.StatusOK)

	sink := gateway.NewChatSink(func(frame string) error {
		if _, err := io.WriteString(w, frame); err != nil {
			return err
		}
		flusher.Flush()
		return nil
	}, req.Model, created, req.StreamUsage)

	// 心跳：上游首字可能要几秒，注释帧保持连接与网关存活。
	stop := make(chan struct{})
	go func() {
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
					return
				}
				flusher.Flush()
			}
		}
	}()
	defer close(stop)

	reply, err := s.Engine.Run(r.Context(), req, sink)
	if err != nil {
		_ = sink.Fail(err.Error())
		s.logCall(key, protocol, req.Model, true, 500, nil, err.Error())
		return
	}
	if err := sink.Finish(reply); err != nil {
		return
	}
	s.logCall(key, protocol, req.Model, true, 200, reply, "")
}

// ---------------------------------------------------------------- Anthropic

func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request) {
	k, status, msg := s.authClient(r)
	if status != 0 {
		writeError(w, status, "unauthorized", msg)
		return
	}
	raw, ok := readBody(w, r)
	if !ok {
		return
	}
	req, err := gateway.ParseAnthropic(raw)
	if err != nil {
		writeError(w, 400, "invalid_request", err.Error())
		s.logCall(k, "anthropic", "", false, 400, nil, err.Error())
		return
	}
	if !modelAllowed(k, req.Model) {
		writeError(w, 404, "model_not_found", fmt.Sprintf("密钥无权使用模型 %q", req.Model))
		s.logCall(k, "anthropic", req.Model, false, 404, nil, "模型不在白名单")
		return
	}

	if !req.Stream {
		reply, rerr := s.Engine.Run(r.Context(), req, nil)
		if rerr != nil {
			writeEngineError(w, rerr)
			s.logCall(k, "anthropic", req.Model, false, 500, nil, rerr.Error())
			return
		}
		writeJSON(w, 200, gateway.BuildAnthropic(reply, req.Model))
		s.logCall(k, "anthropic", req.Model, false, 200, reply, "")
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, 500, "stream_unsupported", "响应不支持流式")
		return
	}
	w.Header().Set("content-type", "text/event-stream; charset=utf-8")
	w.Header().Set("cache-control", "no-cache")
	w.Header().Set("x-accel-buffering", "no")
	w.WriteHeader(http.StatusOK)

	sink := gateway.NewAnthropicSink(func(event, data string) error {
		if _, err := io.WriteString(w, "event: "+event+"\ndata: "+data+"\n\n"); err != nil {
			return err
		}
		flusher.Flush()
		return nil
	}, req.Model)

	stop := make(chan struct{})
	go func() {
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
					return
				}
				flusher.Flush()
			}
		}
	}()
	defer close(stop)

	reply, rerr := s.Engine.Run(r.Context(), req, sink)
	if rerr != nil {
		_ = sink.Fail(rerr.Error())
		s.logCall(k, "anthropic", req.Model, true, 500, nil, rerr.Error())
		return
	}
	if err := sink.Finish(reply); err != nil {
		return
	}
	s.logCall(k, "anthropic", req.Model, true, 200, reply, "")
}

// handleCountTokens 本地估算（不调上游，无费用）。
func (s *Server) handleCountTokens(w http.ResponseWriter, r *http.Request) {
	if _, status, msg := s.authClient(r); status != 0 {
		writeError(w, status, "unauthorized", msg)
		return
	}
	raw, ok := readBody(w, r)
	if !ok {
		return
	}
	req, err := gateway.ParseAnthropic(raw)
	if err != nil {
		writeError(w, 400, "invalid_request", err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"input_tokens": gateway.CountTokens(req)})
}

// ---------------------------------------------------------------- Responses

func (s *Server) handleResponses(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		// 老客户端会用 GET 试探，明确回落语义。
		writeError(w, 405, "unsupported", "请使用 POST /v1/responses")
		return
	}
	k, status, msg := s.authClient(r)
	if status != 0 {
		writeError(w, status, "unauthorized", msg)
		return
	}
	raw, ok := readBody(w, r)
	if !ok {
		return
	}
	req, err := gateway.ParseResponses(raw)
	if err != nil {
		writeError(w, 400, "invalid_request", err.Error())
		s.logCall(k, "responses", "", false, 400, nil, err.Error())
		return
	}
	if !modelAllowed(k, req.Model) {
		writeError(w, 404, "model_not_found", fmt.Sprintf("密钥无权使用模型 %q", req.Model))
		s.logCall(k, "responses", req.Model, false, 404, nil, "模型不在白名单")
		return
	}
	created := time.Now().Unix()

	if !req.Stream {
		reply, rerr := s.Engine.Run(r.Context(), req, nil)
		if rerr != nil {
			writeEngineError(w, rerr)
			s.logCall(k, "responses", req.Model, false, 500, nil, rerr.Error())
			return
		}
		writeJSON(w, 200, gateway.BuildResponses(reply, req.Model, created))
		s.logCall(k, "responses", req.Model, false, 200, reply, "")
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, 500, "stream_unsupported", "响应不支持流式")
		return
	}
	w.Header().Set("content-type", "text/event-stream; charset=utf-8")
	w.Header().Set("cache-control", "no-cache")
	w.Header().Set("x-accel-buffering", "no")
	w.WriteHeader(http.StatusOK)

	sink := gateway.NewResponsesSink(func(event, data string) error {
		if _, err := io.WriteString(w, "event: "+event+"\ndata: "+data+"\n\n"); err != nil {
			return err
		}
		flusher.Flush()
		return nil
	}, req.Model, created)

	stop := make(chan struct{})
	go func() {
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
					return
				}
				flusher.Flush()
			}
		}
	}()
	defer close(stop)

	reply, rerr := s.Engine.Run(r.Context(), req, sink)
	if rerr != nil {
		_ = sink.Fail(rerr.Error())
		s.logCall(k, "responses", req.Model, true, 500, nil, rerr.Error())
		return
	}
	if err := sink.Finish(reply); err != nil {
		return
	}
	s.logCall(k, "responses", req.Model, true, 200, reply, "")
}

// ---------------------------------------------------------------- 模型列表

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	k, status, msg := s.authClient(r)
	if status != 0 {
		writeError(w, status, "unauthorized", msg)
		return
	}
	models, err := s.Pool.Models(r.Context(), false)
	if err != nil {
		writeError(w, 503, "catalog_unavailable", err.Error())
		return
	}
	data := make([]map[string]any, 0, len(models))
	for _, m := range models {
		if k != nil && len(k.Models) > 0 && !modelAllowed(k, m.ID) {
			continue
		}
		item := map[string]any{
			"id": m.ID, "object": "model", "created": s.StartedAt.Unix(), "owned_by": m.Provider,
			"capy": map[string]any{
				"name": m.Name, "free": true, "reasoning_efforts": m.Efforts,
				"default_effort": m.DefaultEffort,
			},
		}
		if m.Limits != nil {
			item["context_window"] = m.Limits.Context
			item["max_output_tokens"] = m.Limits.Output
		}
		data = append(data, item)
	}
	writeJSON(w, 200, map[string]any{"object": "list", "data": data})
}

// ---------------------------------------------------------------- 观测

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{
		"status": "ok", "version": Version,
		"uptime_sec": int(time.Since(s.StartedAt).Seconds()),
		"accounts":   s.Pool.Len(),
	})
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if _, status, msg := s.authClient(r); status != 0 && !s.authAdmin(r) {
		writeError(w, status, "unauthorized", msg)
		return
	}
	models, _ := s.Pool.Models(r.Context(), false)
	ids := make([]string, 0, len(models))
	for _, m := range models {
		ids = append(ids, m.ID)
	}
	writeJSON(w, 200, map[string]any{
		"version": Version,
		"uptime":  int(time.Since(s.StartedAt).Seconds()),
		"pool":    s.Pool.Snapshot(),
		"models":  ids,
		"engine": map[string]any{
			"turn_timeout_sec": int(s.Engine.Cfg.TurnTimeout.Seconds()),
			"mode":             s.Engine.Cfg.Mode,
			"realtime":         s.Engine.Cfg.Realtime,
			"reuse":            s.Engine.Cfg.ReuseConversation,
		},
	})
}
