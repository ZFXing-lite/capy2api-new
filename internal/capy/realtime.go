package capy

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/binary"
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
)

// RealtimeURL 是 Capy 的实时事件网关（网页端也在用同一条通道）。
const RealtimeURL = "wss://realtime-production.cloud.capy.ai/realtime"

// Realtime 订阅单条线程的增量事件。
//
// REST /events 只在 assistant committed 时给完整结果，拿不到首字时间与生成速度；
// 这条通道给的是 llm-event 增量：reasoning-delta / text-delta / tool-input-delta / step-finish。
// 它是「预览」，最终正文仍以 REST 已提交事件为准。
type Realtime struct {
	conn   net.Conn
	br     *bufio.Reader
	wmu    sync.Mutex
	closed bool

	mu       sync.Mutex
	firstAt  time.Time
	lastAt   time.Time
	chars    int
	text     strings.Builder
	toolArgs map[string]*strings.Builder
	usage    Usage
	sawStep  bool

	OnText   func(string) // 可见正文增量
	OnReason func(string) // 思考增量
	OnStep   func()       // 新步骤开始
	OnTool   func(string) // 平台工具开始（非 message_user）

	// 当前这条流有没有收到上游的 error 帧。
	muErr error
}

// DialRealtime 连接实时网关并完成 auth + subscribe（使用默认指纹）。
func DialRealtime(ctx context.Context, token, jamID string) (*Realtime, error) {
	return DialRealtimeWith(ctx, token, jamID, Profile{})
}

// DialRealtimeWith 用指定账号的指纹握手。
//
// WebSocket 的握手头同样是风控输入：Origin、UA、语言、client-id
// 必须跟该账号的 HTTP 请求一致，否则同一账号在两条通道上「长得不一样」。
func DialRealtimeWith(ctx context.Context, token, jamID string, prof Profile) (*Realtime, error) {
	u, err := url.Parse(RealtimeURL)
	if err != nil {
		return nil, err
	}
	host := u.Host
	port := "443"
	if h, p, err := net.SplitHostPort(host); err == nil {
		host, port = h, p
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	raw, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(host, port))
	if err != nil {
		return nil, fmt.Errorf("实时通道连接失败: %w", err)
	}
	tlsConn, err := tlsClient(raw, host)
	if err != nil {
		raw.Close()
		return nil, fmt.Errorf("实时通道 TLS 失败: %w", err)
	}

	key := make([]byte, 16)
	_, _ = rand.Read(key)

	ua := prof.UserAgent
	if ua == "" {
		ua = DefaultUserAgent
	}
	var extra strings.Builder
	addHdr := func(k, v string) {
		if v != "" {
			extra.WriteString(k + ": " + v + "\r\n")
		}
	}
	addHdr("Accept-Language", prof.AcceptLanguage)
	addHdr("Sec-CH-UA", prof.SecCHUA)
	addHdr("Sec-CH-UA-Mobile", prof.UAMobile)
	addHdr("Sec-CH-UA-Platform", prof.UAPlatform)
	addHdr("X-Capy-Client-Id", prof.ClientID)
	addHdr("X-Capy-Client-Surface", "web")
	addHdr("X-Capy-Client-Timezone", prof.Timezone)
	addHdr("X-Capy-Client-Locale", prof.Locale)

	req := "GET " + u.RequestURI() + " HTTP/1.1\r\n" +
		"Host: " + host + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: " + b64(key) + "\r\n" +
		"Sec-WebSocket-Version: 13\r\n" +
		"Origin: https://capy.ai\r\n" +
		"Pragma: no-cache\r\n" +
		"Cache-Control: no-cache\r\n" +
		"User-Agent: " + ua + "\r\n" +
		extra.String() + "\r\n"
	if _, err := tlsConn.Write([]byte(req)); err != nil {
		tlsConn.Close()
		return nil, err
	}
	br := bufio.NewReaderSize(tlsConn, 64<<10)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		tlsConn.Close()
		return nil, fmt.Errorf("实时通道握手失败: %w", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		tlsConn.Close()
		return nil, &Error{Status: resp.StatusCode, Tag: "capy/RealtimeHandshake", Message: "实时通道未升级"}
	}

	rt := &Realtime{conn: tlsConn, br: br, toolArgs: map[string]*strings.Builder{}}
	if err := rt.writeJSON(map[string]any{"type": "auth", "token": token}); err != nil {
		rt.Close()
		return nil, err
	}
	if err := rt.writeJSON(map[string]any{"type": "subscribe", "scopes": []string{"jam:" + jamID}}); err != nil {
		rt.Close()
		return nil, err
	}
	return rt, nil
}

// Close 关闭连接（幂等）。
func (r *Realtime) Close() {
	if r == nil {
		return
	}
	r.wmu.Lock()
	if r.closed {
		r.wmu.Unlock()
		return
	}
	r.closed = true
	r.wmu.Unlock()
	_ = r.conn.Close()
}

// Snapshot 是实时通道的观测结果。
type Snapshot struct {
	FirstAt time.Time
	LastAt  time.Time
	Chars   int
	Text    string
	Usage   Usage
	Err     error
}

// Snapshot 读取累计状态。
func (r *Realtime) Snapshot() Snapshot {
	if r == nil {
		return Snapshot{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return Snapshot{FirstAt: r.firstAt, LastAt: r.lastAt, Chars: r.chars, Text: r.text.String(), Usage: r.usage}
}

// Chars 返回当前已收到的可见字符数（用于排队判定）。
func (r *Realtime) Chars() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.chars
}

// Loop 阻塞读事件直到连接关闭或 ctx 结束。
func (r *Realtime) Loop(ctx context.Context) {
	if r == nil {
		return
	}
	go func() {
		<-ctx.Done()
		r.Close()
	}()
	for {
		_ = r.conn.SetReadDeadline(time.Now().Add(45 * time.Second))
		payload, err := r.readFrame()
		if err != nil {
			return
		}
		if payload == nil {
			continue
		}
		r.handle(string(payload), time.Now())
	}
}

// handle 解析一帧实时事件。
func (r *Realtime) handle(raw string, at time.Time) {
	var frame map[string]any
	if json.Unmarshal([]byte(raw), &frame) != nil {
		return
	}
	typ, _ := frame["type"].(string)
	if typ == "error" {
		code, _ := frame["code"].(string)
		msg, _ := frame["message"].(string)
		r.muErr = &Error{Status: 502, Tag: "capy/RealtimeError", Message: code + " " + msg}
		return
	}
	if typ != "delta" {
		return
	}
	delta, _ := frame["delta"].(map[string]any)
	if delta == nil {
		return
	}
	if dt, _ := delta["type"].(string); dt != "llm-event" {
		return
	}
	event, _ := delta["event"].(map[string]any)
	if event == nil {
		return
	}
	kind, _ := event["type"].(string)
	id, _ := event["id"].(string)

	switch kind {
	case "reasoning-delta":
		if text, _ := event["text"].(string); text != "" {
			r.mark(at)
			if r.OnReason != nil {
				r.OnReason(text)
			}
		}

	case "step-start":
		if r.OnStep != nil {
			r.OnStep()
		}
		r.mu.Lock()
		r.sawStep = false
		r.mu.Unlock()
		r.mark(at)

	case "text-delta":
		text, _ := event["text"].(string)
		if text == "" {
			return
		}
		r.mark(at)
		r.mu.Lock()
		r.text.WriteString(text)
		r.chars += len([]rune(text))
		r.mu.Unlock()
		if r.OnText != nil {
			r.OnText(text)
		}

	case "tool-input-start":
		r.mu.Lock()
		r.toolArgs[id] = &strings.Builder{}
		r.mu.Unlock()

	case "tool-input-delta":
		text, _ := event["text"].(string)
		if text == "" {
			return
		}
		r.mu.Lock()
		b := r.toolArgs[id]
		if b == nil {
			b = &strings.Builder{}
			r.toolArgs[id] = b
		}
		b.WriteString(text)
		// message_user 的最终答复是作为 JSON 的 text 字段逐片吐出来的，
		// 从这里扒出已到达的部分，才能算出真实首字。
		visible, _ := jsonStringFieldPrefix(b.String(), "text")
		var delta string
		if n := len([]rune(visible)); n > r.chars {
			delta = string([]rune(visible)[r.chars:])
			r.text.WriteString(delta)
			r.chars = n
		}
		r.mu.Unlock()
		if delta != "" {
			r.mark(at)
			if r.OnText != nil {
				r.OnText(delta)
			}
		}

	case "tool-call":
		r.mark(at)
		if name, _ := event["name"].(string); name != "" && name != "message_user" && r.OnTool != nil {
			r.OnTool(name)
		}
		if input, ok := event["input"].(map[string]any); ok {
			if text, ok := input["text"].(string); ok && text != "" {
				r.mu.Lock()
				var delta string
				if n := len([]rune(text)); n > r.chars {
					delta = string([]rune(text)[r.chars:])
					r.text.WriteString(delta)
					r.chars = n
				}
				r.mu.Unlock()
				if delta != "" && r.OnText != nil {
					r.OnText(delta)
				}
			}
		}

	case "step-finish", "finish":
		// step-finish 与 finish 携带同一份 usage：只计一次，否则输入 token 翻倍。
		if u, ok := event["usage"].(map[string]any); ok {
			r.mu.Lock()
			if kind == "step-finish" {
				r.sawStep = true
				r.usage.Add(fromUsageMap(u))
			} else if !r.sawStep {
				r.usage.Add(fromUsageMap(u))
			}
			r.mu.Unlock()
		}
		r.mark(at)
	}
}

func (r *Realtime) mark(at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.firstAt.IsZero() {
		r.firstAt = at
	}
	r.lastAt = at
}

// ------------------------------------------------------------- websocket 帧

func (r *Realtime) writeJSON(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return r.writeFrame(1, raw)
}

func (r *Realtime) writeFrame(opcode byte, payload []byte) error {
	r.wmu.Lock()
	defer r.wmu.Unlock()
	if r.closed {
		return errors.New("连接已关闭")
	}
	_ = r.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))

	head := make([]byte, 0, 14)
	head = append(head, 0x80|opcode)
	n := len(payload)
	switch {
	case n < 126:
		head = append(head, 0x80|byte(n))
	case n <= 0xFFFF:
		head = append(head, 0x80|126, byte(n>>8), byte(n))
	default:
		head = append(head, 0x80|127)
		var l [8]byte
		binary.BigEndian.PutUint64(l[:], uint64(n))
		head = append(head, l[:]...)
	}
	// 客户端帧必须加掩码。
	mask := make([]byte, 4)
	_, _ = rand.Read(mask)
	head = append(head, mask...)
	body := make([]byte, n)
	for i := 0; i < n; i++ {
		body[i] = payload[i] ^ mask[i%4]
	}
	if _, err := r.conn.Write(head); err != nil {
		return err
	}
	_, err := r.conn.Write(body)
	return err
}

// readFrame 读一帧，返回应用层负载（已解掩码、已拼接分片）。
func (r *Realtime) readFrame() ([]byte, error) {
	var buf []byte
	for {
		h, err := r.br.ReadByte()
		if err != nil {
			return nil, err
		}
		fin := h&0x80 != 0
		opcode := h & 0x0f
		var l uint64
		b1, err := r.br.ReadByte()
		if err != nil {
			return nil, err
		}
		masked := b1&0x80 != 0
		l = uint64(b1 & 0x7f)
		switch l {
		case 126:
			var ext [2]byte
			if _, err := io.ReadFull(r.br, ext[:]); err != nil {
				return nil, err
			}
			l = uint64(binary.BigEndian.Uint16(ext[:]))
		case 127:
			var ext [8]byte
			if _, err := io.ReadFull(r.br, ext[:]); err != nil {
				return nil, err
			}
			l = binary.BigEndian.Uint64(ext[:])
		}
		if l > 32<<20 {
			return nil, errors.New("帧过大")
		}
		var mask [4]byte
		if masked {
			if _, err := io.ReadFull(r.br, mask[:]); err != nil {
				return nil, err
			}
		}
		payload := make([]byte, l)
		if _, err := io.ReadFull(r.br, payload); err != nil {
			return nil, err
		}
		if masked {
			for i := range payload {
				payload[i] ^= mask[i%4]
			}
		}
		switch opcode {
		case 0x8: // close
			return nil, io.EOF
		case 0x9: // ping → 直接 pong
			_ = r.writeFrame(0xA, payload)
			continue
		case 0xA: // pong
			continue
		}
		buf = append(buf, payload...)
		if fin {
			return buf, nil
		}
		if len(buf) > 32<<20 {
			return nil, errors.New("消息过大")
		}
	}
}

// fromUsageMap 兼容实时事件与 REST 事件的字段命名差异。
func fromUsageMap(m map[string]any) Usage {
	num := func(keys ...string) int {
		for _, k := range keys {
			if v, ok := m[k].(float64); ok {
				return int(v)
			}
		}
		return 0
	}
	return Usage{
		InputTokens:      num("inputTokens", "input_tokens", "promptTokens", "prompt_tokens"),
		OutputTokens:     num("outputTokens", "output_tokens", "completionTokens", "completion_tokens"),
		CacheReadTokens:  num("cacheReadTokens", "cacheReadInputTokens", "cache_read_tokens", "cacheReadInputTokens"),
		CacheWriteTokens: num("cacheWriteTokens", "cacheWriteInputTokens", "cache_write_tokens"),
		ReasoningTokens:  num("reasoningTokens", "reasoning_tokens"),
		TotalTokens:      num("totalTokens", "total_tokens"),
	}
}

// jsonStringFieldPrefix 从一个可能没写完的 JSON 对象里取出根级字符串字段的当前值。
//
// 用途：message_user 的 tool-input-delta 把答复作为 {"text":"..."} 一片片吐出，
// 需要解码已到达部分才能算首字延迟。
func jsonStringFieldPrefix(buf, field string) (string, bool) {
	pos := 0
	skip := func() {
		for pos < len(buf) && (buf[pos] == ' ' || buf[pos] == '\n' || buf[pos] == '\r' || buf[pos] == '\t') {
			pos++
		}
	}
	skip()
	if pos >= len(buf) || buf[pos] != '{' {
		return "", false
	}
	pos++
	key := `"` + field + `"`
	for pos < len(buf) {
		skip()
		if pos >= len(buf) || buf[pos] == '}' {
			return "", false
		}
		if buf[pos] == ',' {
			pos++
			continue
		}
		if buf[pos] == '"' {
			// 读 key
			end := pos + 1
			for end < len(buf) && buf[end] != '"' {
				if buf[end] == '\\' {
					end++
				}
				end++
			}
			if end >= len(buf) {
				return "", false
			}
			k := buf[pos : end+1]
			pos = end + 1
			skip()
			if pos >= len(buf) || buf[pos] != ':' {
				return "", false
			}
			pos++
			skip()
			if k == key {
				if pos >= len(buf) || buf[pos] != '"' {
					return "", false
				}
				pos++
				var sb strings.Builder
				for pos < len(buf) {
					c := buf[pos]
					if c == '\\' {
						if pos+1 >= len(buf) {
							break
						}
						e := buf[pos+1]
						switch e {
						case 'n':
							sb.WriteByte('\n')
						case 't':
							sb.WriteByte('\t')
						case 'r':
							sb.WriteByte('\r')
						case '"':
							sb.WriteByte('"')
						case '\\':
							sb.WriteByte('\\')
						case '/':
							sb.WriteByte('/')
						case 'u':
							if pos+5 < len(buf) {
								var r rune
								if _, err := fmt.Sscanf(buf[pos+2:pos+6], "%04x", &r); err == nil {
									sb.WriteRune(r)
									pos += 6
									continue
								}
							}
						default:
							sb.WriteByte(e)
						}
						pos += 2
						continue
					}
					if c == '"' {
						return sb.String(), true
					}
					sb.WriteByte(c)
					pos++
				}
				// 字符串还没结束：返回已到达部分。
				return sb.String(), true
			}
			// 跳过非目标字段的值
			if pos < len(buf) && buf[pos] == '"' {
				pos++
				for pos < len(buf) && buf[pos] != '"' {
					if buf[pos] == '\\' {
						pos++
					}
					pos++
				}
				pos++
			} else {
				for pos < len(buf) && buf[pos] != ',' && buf[pos] != '}' {
					pos++
				}
			}
			continue
		}
		pos++
	}
	return "", false
}
