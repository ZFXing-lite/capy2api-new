package capy

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/ZFXing-lite/capy2api/internal/fingerprint"
)

// DefaultUserAgent 与网页端保持一致，避免被当成脚本流量。
const DefaultUserAgent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) " +
	"AppleWebKit/537.36 (KHTML, like Gecko) Chrome/156.0.0.0 Safari/537.36"

// Error 是上游返回的结构化错误。
//
// Tag 是契约字段（例如 capy/RateLimited），Message 只给人看。
type Error struct {
	Status    int
	Tag       string
	Message   string
	Body      string
	Retryable bool
	// RetryAfter 是 429 建议等待时长。
	RetryAfter time.Duration
}

func (e *Error) Error() string {
	s := fmt.Sprintf("capy HTTP %d", e.Status)
	if e.Tag != "" {
		s += " " + e.Tag
	}
	if e.Message != "" {
		s += ": " + e.Message
	}
	if e.Tag == "" && e.Message == "" && e.Body != "" {
		s += ": " + truncate(e.Body, 200)
	}
	return s
}

// StatusOf 取上游状态码；非 *Error 返回 0。
func StatusOf(err error) int {
	var e *Error
	if errors.As(err, &e) {
		return e.Status
	}
	return 0
}

// TagOf 取契约标签。
func TagOf(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Tag
	}
	return ""
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func lower(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

// Transport 是一个「身份」的 HTTP 配置。
//
// 关键设计：每个账号一份 Transport，而不是全局共享一份。
// 上游按设备/会话维度识别流量，共用一套 UA + 时区 + client-id + 出口，
// 等于把整池账号绑成同一个来源，一次判定失败就整池连坐。
type Transport struct {
	HTTP      *http.Client
	APIBase   string
	ClerkBase string
	JSVersion string
	Features  string
	Surface   string

	// Profile 是该账号的派生指纹（UA/时区/client-id/屏幕等）。
	Profile Profile
	// UserAgent 是 Profile.UserAgent 的便捷访问。
	UserAgent string
	// Timezone 是 Profile.Timezone 的便捷访问。
	Timezone string
	// Proxy 是该账号独占的出口（"http://..." / "socks5://..." / 空）。
	Proxy string
}

// Profile 是 capy.Profile 的别名，避免上层到处 import。
type Profile = fingerprint.Profile

// NewTransport 构造共享传输层（无指纹派生，用于 CLI 一次性探测）。
func NewTransport(apiBase, clerkBase, proxy string) *Transport {
	return NewTransportFor(apiBase, clerkBase, proxy, "", "")
}

// NewTransportForSlot 用指定指纹槽位构造账号传输层。
//
// slot 由服务端分配并持久化，保证任意两账号指纹组合不同；
// slot < 0 时退化为按账号 ID 哈希定位。
func NewTransportForSlot(apiBase, clerkBase, proxy, accountID, proxyOverride string, slot int64) *Transport {
	prof := fingerprint.ForSlot(accountID, slot)
	return buildTransport(apiBase, clerkBase, proxy, proxyOverride, prof)
}

// NewTransportFor 为某个账号构造独立传输层。
//
// accountID 非空时派生该账号专属指纹；为空则用一组中性默认值
// （单账号试跑时不需要指纹隔离）。
// proxy 为空时跟随环境变量；非空则绑定该账号独占出口。
func NewTransportFor(apiBase, clerkBase, proxy, accountID, proxyOverride string) *Transport {
	var prof Profile
	if accountID != "" {
		prof = fingerprint.For(accountID)
	} else {
		prof = fingerprint.For("default-anon")
	}
	return buildTransport(apiBase, clerkBase, proxy, proxyOverride, prof)
}

// buildTransport 用给定画像装配传输层。
func buildTransport(apiBase, clerkBase, proxy, proxyOverride string, prof Profile) *Transport {
	useProxy := strings.TrimSpace(proxyOverride)
	if useProxy == "" {
		useProxy = strings.TrimSpace(proxy)
	}

	t := &Transport{
		APIBase:   strings.TrimRight(apiBase, "/"),
		ClerkBase: strings.TrimRight(clerkBase, "/"),
		JSVersion: "6.43.0",
		Features:  "message-edit,visual,ads-models",
		Surface:   "web",
		Profile:   prof,
		Timezone:  prof.Timezone,
		UserAgent: prof.UserAgent,
		Proxy:     useProxy,
	}
	tr := &http.Transport{
		MaxIdleConns:          128,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	if t.Proxy != "" {
		if u, err := url.Parse(t.Proxy); err == nil {
			tr.Proxy = http.ProxyURL(u)
		}
	} else {
		tr.Proxy = http.ProxyFromEnvironment
	}
	t.HTTP = &http.Client{Transport: tr, Timeout: 90 * time.Second}
	return t
}

// Session 是一条网页会话：持有 __client cookie，换发并缓存短期 JWT。
//
// 重要的上游事实：Clerk 换出来的 JWT 只有 60 秒有效期，
// 所以每个请求前都要检查剩余寿命，不能一次换票长期使用。
type Session struct {
	*Transport

	// Cookie 是 clerk.capy.ai 域下 __client 的值（不含前缀）。
	Cookie string
	// SessionID 是 sess_xxx；空值时自动从 /v1/client 发现活跃会话。
	SessionID string
	// StaticBearer 是临时静态 JWT（只用于排障，不能自行续期）。
	StaticBearer string

	mu       sync.Mutex
	token    string
	exp      time.Time
	discover bool
}

// NewSession 构造网页会话。
func NewSession(t *Transport, cookie, sessionID, bearer string) *Session {
	return &Session{
		Transport:    t,
		Cookie:       normalizeCookie(cookie),
		SessionID:    strings.TrimSpace(sessionID),
		StaticBearer: strings.TrimSpace(bearer),
	}
}

// normalizeCookie 接受 "__client=xxx" 或裸值两种写法。
func normalizeCookie(raw string) string {
	raw = strings.TrimSpace(raw)
	for _, p := range []string{"__client=", "__client ="} {
		raw = strings.TrimSpace(strings.TrimPrefix(raw, p))
	}
	return raw
}

// Token 返回可用的短期 JWT。
func (s *Session) Token(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.StaticBearer != "" && s.Cookie == "" {
		return s.StaticBearer, nil
	}
	if s.token != "" && time.Until(s.exp) > 20*time.Second {
		return s.token, nil
	}
	if s.Cookie == "" {
		return "", &Error{Status: 401, Tag: "capy/NoSession", Message: "账号缺少 __client cookie"}
	}
	if s.SessionID == "" {
		sid, err := s.discoverSession(ctx)
		if err != nil {
			return "", err
		}
		s.SessionID = sid
	}

	u := fmt.Sprintf("%s/v1/client/sessions/%s/tokens?_clerk_js_version=%s",
		s.ClerkBase, url.PathEscape(s.SessionID), url.QueryEscape(s.JSVersion))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("cookie", "__client="+s.Cookie)
	req.Header.Set("accept", "application/json")
	s.applyIdentity(req, "https://capy.ai", "https://capy.ai/")

	resp, err := s.HTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("clerk 换票失败: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode != http.StatusOK {
		return "", &Error{
			Status:  resp.StatusCode,
			Tag:     "capy/SessionExpired",
			Message: "Clerk 会话不可用（cookie 过期或已登出）",
			Body:    string(raw),
		}
	}
	var out struct {
		JWT string `json:"jwt"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.JWT == "" {
		return "", &Error{Status: 502, Tag: "capy/TokenMissing", Message: "Clerk 未返回 jwt", Body: string(raw)}
	}
	s.token = out.JWT
	if exp, ok := jwtExpiry(out.JWT); ok {
		s.exp = exp
	} else {
		s.exp = time.Now().Add(50 * time.Second)
	}
	return s.token, nil
}

// Invalidate 丢弃缓存 JWT，下一次请求重新换票。
func (s *Session) Invalidate() {
	s.mu.Lock()
	s.token = ""
	s.exp = time.Time{}
	s.mu.Unlock()
}

// discoverSession 从 /v1/client 找出活跃的 Clerk 会话。
func (s *Session) discoverSession(ctx context.Context) (string, error) {
	u := fmt.Sprintf("%s/v1/client?_clerk_api_version=2026-08-20&_clerk_js_version=%s",
		s.ClerkBase, url.QueryEscape(s.JSVersion))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("cookie", "__client="+s.Cookie)
	req.Header.Set("accept", "application/json")
	s.applyIdentity(req, "https://capy.ai", "https://capy.ai/")
	resp, err := s.HTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("查询 Clerk 会话失败: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return "", &Error{Status: resp.StatusCode, Tag: "capy/SessionExpired", Message: "查询 Clerk 会话失败", Body: string(raw)}
	}
	var out struct {
		Response struct {
			Sessions []struct {
				ID     string `json:"id"`
				Status string `json:"status"`
			} `json:"sessions"`
		} `json:"response"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", &Error{Status: 502, Message: "解析 Clerk 会话失败", Body: string(raw)}
	}
	for _, sess := range out.Response.Sessions {
		if sess.Status == "active" {
			return sess.ID, nil
		}
	}
	return "", &Error{Status: 401, Tag: "capy/NoActiveSession", Message: "cookie 中没有活跃 Clerk 会话"}
}

// applyIdentity 把该账号的指纹头写进请求。
//
// 这是防关联的核心：每个账号带着自己那套 UA / 语言 / sec-ch-* / client-id，
// 而不是全网关共用一串写死的 UA。
func (s *Session) applyIdentity(req *http.Request, origin, referer string) {
	p := s.Transport.Profile
	req.Header.Set("user-agent", p.UserAgent)
	req.Header.Set("accept-language", p.AcceptLanguage)
	req.Header.Set("sec-ch-ua", p.SecCHUA)
	req.Header.Set("sec-ch-ua-mobile", p.UAMobile)
	req.Header.Set("sec-ch-ua-platform", p.UAPlatform)
	req.Header.Set("sec-ch-ua-full-version-list", p.SecCHUAFullVersionList)
	req.Header.Set("x-capy-client-id", p.ClientID)
	req.Header.Set("x-capy-client-surface", s.Surface)
	req.Header.Set("x-capy-client-features", s.Features)
	req.Header.Set("x-capy-client-timezone", p.Timezone)
	req.Header.Set("x-capy-client-locale", p.Locale)
	req.Header.Set("x-capy-client-screen", p.Screen)
	req.Header.Set("x-capy-client-color-scheme", p.ColorScheme)
	req.Header.Set("x-capy-client-hardware-concurrency", itoa(p.HardwareConcurrency))
	req.Header.Set("x-capy-client-device-memory", itoa(p.DeviceMemory))
	// 浏览器总是发这些，缺了反而显眼。
	req.Header.Set("dnt", "1")
	req.Header.Set("priority", "u=1, i")
	if origin != "" {
		req.Header.Set("origin", origin)
	}
	if referer != "" {
		req.Header.Set("referer", referer)
	}
}

func itoa(n int) string {
	if n <= 0 {
		return "0"
	}
	var b [8]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

// Do 发起一次 /app/* 请求。
//
// 只对 GET 做一次鉴权重试：创建线程与发消息不是幂等的，
// 重放会留下孤儿线程并重复计费。
func (s *Session) Do(ctx context.Context, method, path, org string, body, out any) error {
	return s.do(ctx, method, path, org, body, out, true)
}

func (s *Session) do(ctx context.Context, method, path, org string, body, out any, retryAuth bool) error {
	if !strings.HasPrefix(path, "/app/") {
		return fmt.Errorf("只允许 /app/ 路径，收到 %q", path)
	}
	token, err := s.Token(ctx)
	if err != nil {
		return err
	}
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.APIBase+path, rdr)
	if err != nil {
		return err
	}
	req.Header.Set("authorization", "Bearer "+token)
	req.Header.Set("accept", "application/json")
	s.applyIdentity(req, "https://capy.ai", "https://capy.ai/")
	if org != "" {
		req.Header.Set("x-capy-org", org)
	}
	if body != nil {
		req.Header.Set("content-type", "application/json")
	}

	resp, err := s.HTTP.Do(req)
	if err != nil {
		return &Error{Status: 0, Tag: "capy/Transport", Message: err.Error(), Retryable: true}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))

	if resp.StatusCode == http.StatusUnauthorized && retryAuth && method == http.MethodGet {
		s.Invalidate()
		return s.do(ctx, method, path, org, body, out, false)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return parseError(resp, raw)
	}
	if out == nil || len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return &Error{Status: 502, Tag: "capy/Decode", Message: "解析上游响应失败", Body: truncate(string(raw), 400)}
	}
	return nil
}

// parseError 把上游错误归一成 *Error。
func parseError(resp *http.Response, raw []byte) error {
	e := &Error{Status: resp.StatusCode, Body: truncate(string(raw), 800)}
	var probe struct {
		Tag            string  `json:"_tag"`
		Code           string  `json:"code"`
		Message        string  `json:"message"`
		Error          string  `json:"error"`
		Detail         string  `json:"detail"`
		RetryAfterSecs float64 `json:"retryAfterSeconds"`
	}
	_ = json.Unmarshal(raw, &probe)
	switch {
	case probe.Tag != "":
		e.Tag = probe.Tag
	case probe.Code != "":
		e.Tag = probe.Code
	}
	switch {
	case probe.Message != "":
		e.Message = probe.Message
	case probe.Detail != "":
		e.Message = probe.Detail
	case probe.Error != "":
		e.Message = probe.Error
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		e.Retryable = true
		if probe.RetryAfterSecs > 0 {
			e.RetryAfter = time.Duration(probe.RetryAfterSecs * float64(time.Second))
		} else if h := resp.Header.Get("retry-after"); h != "" {
			if secs, err := time.ParseDuration(h + "s"); err == nil {
				e.RetryAfter = secs
			}
		}
	}
	if resp.StatusCode >= 500 {
		e.Retryable = true
	}
	return e
}

// jwtExpiry 从 JWT 的 exp 声明取过期时间。
func jwtExpiry(tok string) (time.Time, bool) {
	parts := strings.Split(tok, ".")
	if len(parts) < 2 {
		return time.Time{}, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}, false
	}
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil || claims.Exp == 0 {
		return time.Time{}, false
	}
	return time.Unix(claims.Exp, 0), true
}

const ulidAlphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// NewULID 生成 ULID 风格的 id（网页端线程 id 是 jam_<ULID>）。
func NewULID() string {
	var b [10]byte
	_, _ = rand.Read(b[:])
	ts := uint64(time.Now().UnixMilli())
	out := make([]byte, 26)
	for i := 9; i >= 0; i-- {
		out[i] = ulidAlphabet[ts&31]
		ts >>= 5
	}
	hi := uint64(b[0])<<8 | uint64(b[1])
	lo := uint64(b[2])<<8 | uint64(b[3]) | uint64(b[4])<<16 | uint64(b[5])<<24
	for i := 17; i >= 10; i-- {
		out[i] = ulidAlphabet[hi&31]
		hi >>= 5
	}
	mid := uint64(b[6]) | uint64(b[7])<<8 | uint64(b[8])<<16 | uint64(b[9])<<24
	for i := 25; i >= 18; i-- {
		v := mid & 31
		if i >= 22 {
			v = lo & 31
			lo >>= 5
		}
		out[i] = ulidAlphabet[v]
	}
	return string(out)
}

// NewUUID 生成 v4 UUID，用于 requestId 幂等键。
func NewUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := fmt.Sprintf("%x", b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// freePort 仅用于测试辅助。
func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// ShortID 生成 24 位随机 id（工具调用 id 用）。
func ShortID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	const hexd = "0123456789abcdef"
	out := make([]byte, 24)
	for i, v := range b {
		out[i*2] = hexd[v>>4]
		out[i*2+1] = hexd[v&0x0f]
	}
	return string(out)
}
