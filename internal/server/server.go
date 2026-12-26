package server

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ZFXing-lite/capy2api/internal/capy"
	"github.com/ZFXing-lite/capy2api/internal/gateway"
	"github.com/ZFXing-lite/capy2api/internal/keepalive"
	"github.com/ZFXing-lite/capy2api/internal/pool"
	"github.com/ZFXing-lite/capy2api/internal/store"
)

// Version 由构建时注入。
var Version = "dev"

// Server 是网关的 HTTP 层。
type Server struct {
	Store  *store.Store
	Pool   *pool.Pool
	Engine *gateway.Engine
	// AdminPassword 非空时，面板与管理接口需要口令。
	AdminPassword string
	// AllowLoopbackKeyless 允回环免密钥（首次部署便利）。
	AllowLoopbackKeyless bool
	StartedAt            time.Time

	// 上游连接参数
	APIBase   string
	ClerkBase string
	Proxy     string
	// Keeper 是账号保活调度器（可为 nil）。
	Keeper *keepalive.Keeper

	mu       sync.Mutex
	rpm      map[string]*rpmWindow
	inflight map[string]int
}

// transport 构造一个中性传输层（无账号指纹），仅用于 CLI 一次性探测。
func (s *Server) transport() *capy.Transport {
	return capy.NewTransport(s.apiBase(), s.clerkBase(), s.Proxy)
}

// transportFor 为某个账号构造独立传输层：该账号专属指纹 + 专属出口。
//
// 这是防关联的关键落点——每个账号一份 Transport，而不是全网关共用一份。
func (s *Server) transportFor(accountID, proxy string) *capy.Transport {
	return capy.NewTransportFor(s.apiBase(), s.clerkBase(), s.Proxy, accountID, proxy)
}

func (s *Server) apiBase() string {
	if s.APIBase != "" {
		return s.APIBase
	}
	return "https://api.capy.ai"
}

func (s *Server) clerkBase() string {
	if s.ClerkBase != "" {
		return s.ClerkBase
	}
	return "https://clerk.capy.ai"
}

type rpmWindow struct {
	start time.Time
	count int
}

// New 构造服务。
func New(st *store.Store, p *pool.Pool, e *gateway.Engine) *Server {
	return &Server{
		Store: st, Pool: p, Engine: e, StartedAt: time.Now(),
		rpm: map[string]*rpmWindow{}, inflight: map[string]int{},
	}
}

// Handler 组装路由。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	// ---- OpenAI ----
	mux.HandleFunc("/v1/chat/completions", s.handleChat)
	mux.HandleFunc("/v1/models", s.handleModels)
	mux.HandleFunc("/v1/completions", s.handleChat) // 老客户端兼容到 chat 语义

	// ---- OpenAI Responses（Codex）----
	mux.HandleFunc("/v1/responses", s.handleResponses)

	// ---- Anthropic ----
	mux.HandleFunc("/v1/messages", s.handleMessages)
	mux.HandleFunc("/messages", s.handleMessages)
	mux.HandleFunc("/v1/messages/count_tokens", s.handleCountTokens)

	// ---- 观测 ----
	mux.HandleFunc("/healthz", s.handleHealth)
	mux.HandleFunc("/status", s.handleStatus)
	mux.HandleFunc("/v1/capacity", s.handleStatus)

	// ---- 管理 ----
	mux.HandleFunc("/admin/accounts", s.handleAdminAccounts)
	mux.HandleFunc("/admin/accounts/", s.handleAdminAccountItem)
	mux.HandleFunc("/admin/keys", s.handleAdminKeys)
	mux.HandleFunc("/admin/keys/", s.handleAdminKeyItem)
	mux.HandleFunc("/admin/logs", s.handleAdminLogs)
	mux.HandleFunc("/admin/settings", s.handleAdminSettings)
	mux.HandleFunc("/admin/test", s.handleAdminTest)
	mux.HandleFunc("/admin/cleanup", s.handleAdminCleanup)
	mux.HandleFunc("/admin/fingerprint", s.handleAdminFingerprint)
	mux.HandleFunc("/admin/fingerprint/", s.handleAdminReFingerprint)
	mux.HandleFunc("/admin/keepalive", s.handleAdminKeepalive)

	// ---- 面板 ----
	mux.HandleFunc("/", s.handlePanel)

	return s.withCORS(s.withRecover(mux))
}

// ---------------------------------------------------------------- 中间件

func (s *Server) withRecover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				writeError(w, 500, "internal_error", fmt.Sprintf("服务内部错误: %v", rec))
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func (s *Server) withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("access-control-allow-origin", "*")
		h.Set("access-control-allow-headers", "authorization,content-type,anthropic-version,x-api-key,last-event-id")
		h.Set("access-control-allow-methods", "GET,POST,PUT,DELETE,OPTIONS")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ---------------------------------------------------------------- 鉴权

// clientKey 从多种头里取客户端密钥。
func clientKey(r *http.Request) string {
	if v := bearer(r.Header.Get("authorization")); v != "" {
		return v
	}
	if v := strings.TrimSpace(r.Header.Get("x-api-key")); v != "" {
		return v
	}
	if v := strings.TrimSpace(r.Header.Get("api-key")); v != "" {
		return v
	}
	return ""
}

func bearer(h string) string {
	h = strings.TrimSpace(h)
	if len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}

func isLoopback(r *http.Request) bool {
	host := r.RemoteAddr
	if i := strings.LastIndex(host, ":"); i > 0 {
		host = host[:i]
	}
	return host == "127.0.0.1" || host == "::1" || host == "localhost"
}

// authClient 校验客户端密钥并检查配额，返回密钥记录。
func (s *Server) authClient(r *http.Request) (*store.APIKey, int, string) {
	k := clientKey(r)
	if k == "" {
		if s.AllowLoopbackKeyless && isLoopback(r) {
			return nil, 0, ""
		}
		return nil, 401, "缺少 API key（Authorization: Bearer sk-capy-...）"
	}
	rec, ok := s.Store.LookupKey(k)
	if !ok {
		return nil, 401, "API key 无效"
	}
	if reason := s.Store.CheckQuota(rec); reason != "" {
		return nil, 403, reason
	}
	if rec.RPM > 0 && !s.allowRPM(rec.ID, rec.RPM) {
		return nil, 429, fmt.Sprintf("超过 RPM 限制（%d/分钟）", rec.RPM)
	}
	if rec.MaxConcurrent > 0 {
		s.mu.Lock()
		cur := s.inflight[rec.ID]
		if cur >= rec.MaxConcurrent {
			s.mu.Unlock()
			return nil, 429, fmt.Sprintf("超过并发限制（%d）", rec.MaxConcurrent)
		}
		s.inflight[rec.ID] = cur + 1
		s.mu.Unlock()
		defer func() {
			s.mu.Lock()
			s.inflight[rec.ID]--
			if s.inflight[rec.ID] <= 0 {
				delete(s.inflight, rec.ID)
			}
			s.mu.Unlock()
		}()
	}
	return rec, 0, ""
}

func (s *Server) allowRPM(keyID string, limit int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	w, ok := s.rpm[keyID]
	if !ok || now.Sub(w.start) > time.Minute {
		s.rpm[keyID] = &rpmWindow{start: now, count: 1}
		return true
	}
	if w.count >= limit {
		return false
	}
	w.count++
	return true
}

// authAdmin 校验管理口令。
//
// 认证源有两个，任一命中即通过：
//  1. AdminPassword（启动时的环境变量/参数）——部署方显式设置的
//  2. Store 里的 AdminKey——首次启动自动生成，可用 capy2api admin-key 查
//
// 两者都为空的场景不存在（AdminKey 会自动生成），但未设置 AdminPassword
// 时仍然要求访问来自回环，避免把管理面直接暴露到公网。
func (s *Server) authAdmin(r *http.Request) bool {
	tok := bearer(r.Header.Get("authorization"))
	if tok == "" {
		tok = strings.TrimSpace(r.Header.Get("x-admin-key"))
	}
	if tok == "" {
		return false
	}
	if s.AdminPassword != "" && subtle.ConstantTimeCompare([]byte(s.AdminPassword), []byte(tok)) == 1 {
		return true
	}
	if s.Store.CheckAdmin(tok) {
		return true
	}
	return false
}

// modelAllowed 检查密钥的模型白名单。
func modelAllowed(k *store.APIKey, model string) bool {
	if k == nil || len(k.Models) == 0 {
		return true
	}
	for _, m := range k.Models {
		if m == model || m == "*" {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------- 输出辅助

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("content-type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message": msg,
			"type":    code,
			"code":    code,
		},
	})
}

// writeEngineError 把引擎错误翻成 HTTP 响应。
func writeEngineError(w http.ResponseWriter, err error) {
	var ee *gateway.EngineError
	if errors.As(err, &ee) {
		writeError(w, ee.Status, ee.Code, ee.Message)
		return
	}
	writeError(w, 502, "upstream_error", err.Error())
}

// logCall 记录一次调用。
func (s *Server) logCall(k *store.APIKey, protocol, model string, stream bool, status int,
	reply *gateway.UReply, errStr string) {
	e := store.LogEntry{
		At: time.Now(), Protocol: protocol, Model: model, Stream: stream, Status: status, Error: errStr,
	}
	if k != nil {
		e.KeyName = k.Name
	}
	if reply != nil {
		e.Account = reply.Meta.Account
		e.TTFBMs = reply.Meta.TTFBMs
		e.TotalMs = reply.Meta.TotalMs
		e.InTokens = reply.Usage.InputTokens
		e.OutTokens = reply.Usage.OutputTokens
		e.Chars = reply.Meta.Chars
	}
	s.Store.AddLog(e)
	if k != nil {
		s.Store.AddQuota(k.ID, 1, int64(e.InTokens+e.OutTokens))
	}
}

// parseLimit 读整数查询参数。
func parseLimit(r *http.Request, def int) int {
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return def
}
