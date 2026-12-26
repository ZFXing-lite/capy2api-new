package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/ZFXing-lite/capy2api/internal/capy"
	"github.com/ZFXing-lite/capy2api/internal/pool"
)

// Engine 把归一化请求送进账号池，跑一次上游回合，产出归一化回复。
type Engine struct {
	Pool *pool.Pool
	Cfg  EngineConfig

	// convs 是会话键 → 上游线程的映射（会话复用，提高 prompt cache 命中）。
	convs *convCache
}

// EngineConfig 是回合参数。
type EngineConfig struct {
	TurnTimeout  time.Duration
	QueueTimeout time.Duration
	PollInterval time.Duration
	DeleteAfter  bool
	Realtime     bool
	MaxToolSteps int
	// Mode 是上游线程落点：thread / web / device。
	Mode string
	// ReuseConversation 让同一会话键固定复用一条上游线程。
	ReuseConversation bool
	// ConversationTTL 是会话线程存活时间。
	ConversationTTL time.Duration
	// AllowedModels 是全局模型白名单（空=不限）。
	AllowedModels []string
}

// DefaultEngineConfig 返回保守默认值。
func DefaultEngineConfig() EngineConfig {
	return EngineConfig{
		TurnTimeout: 360 * time.Second, QueueTimeout: 30 * time.Second,
		PollInterval: 700 * time.Millisecond, DeleteAfter: true, Realtime: true,
		MaxToolSteps: 12, Mode: "thread", ReuseConversation: true,
		ConversationTTL: 30 * time.Minute,
	}
}

// EngineError 是带 HTTP 语义的执行错误。
type EngineError struct {
	Status  int
	Code    string
	Message string
}

func (e *EngineError) Error() string { return e.Message }

func engineErr(status int, code, msg string) *EngineError {
	return &EngineError{Status: status, Code: code, Message: msg}
}

// conversation 是一条被复用的上游线程。
type conversation struct {
	jamID   string
	account string
	expires time.Time
	mu      sync.Mutex
}

// convCache 保存会话键 → 上游线程的映射。
type convCache struct {
	mu   sync.Mutex
	data map[string]*conversation
}

func newConvCache() *convCache { return &convCache{data: map[string]*conversation{}} }

// Get 取会话；过期或账号不匹配视为新建。
func (c *convCache) Get(key, account string) *conversation {
	if key == "" {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	conv, ok := c.data[key]
	if !ok || time.Now().After(conv.expires) || conv.account != account {
		delete(c.data, key)
		return nil
	}
	return conv
}

// Put 登记会话。
func (c *convCache) Put(key, account, jamID string, ttl time.Duration) {
	if key == "" || jamID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.data[key] = &conversation{jamID: jamID, account: account, expires: time.Now().Add(ttl)}
}

// Drop 丢弃会话。
func (c *convCache) Drop(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.data, key)
}

// NewEngine 构造引擎。
func NewEngine(p *pool.Pool, cfg EngineConfig) *Engine {
	return &Engine{Pool: p, Cfg: cfg, convs: newConvCache()}
}

// Run 执行一次回合。
//
// 失败重试策略：只有「还没向客户端发出任何字节」时才换账号重试一次，
// 已经开流之后再换号会导致重复内容。
func (e *Engine) Run(ctx context.Context, req *URequest, sink StreamSink) (*UReply, error) {
	if e.Pool == nil || e.Pool.Len() == 0 {
		return nil, engineErr(503, "no_account", "账号池为空，请先在面板导入账号")
	}
	if err := e.checkModelAllowed(req.Model); err != nil {
		return nil, err
	}

	attempts := 2
	var lastErr error
	for i := 0; i < attempts; i++ {
		reply, err := e.runOnce(ctx, req, sink)
		if err == nil {
			return reply, nil
		}
		lastErr = err
		if sink != nil && sinkStarted(sink) {
			return nil, err // 已经开流，不能重试
		}
		if !retryable(err) {
			return nil, err
		}
	}
	return nil, lastErr
}

// sinkStarted 判断流是否已经开始（避免重试时重复写帧）。
var startedSinks sync.Map

func markStarted(s StreamSink) { startedSinks.Store(s, true) }

func sinkStarted(s StreamSink) bool {
	_, ok := startedSinks.Load(s)
	return ok
}

// releaseSink 清掉标记，防止泄漏。
func releaseSink(s StreamSink) { startedSinks.Delete(s) }

// retryable 判断错误是否值得换号重试。
func retryable(err error) bool {
	var ee *EngineError
	if errors.As(err, &ee) {
		switch ee.Status {
		case 429, 500, 502, 503, 504:
			return true
		}
		return false
	}
	var pe *ProtocolError
	if errors.As(err, &pe) {
		return false // 协议错误换号也没用
	}
	code := capy.StatusOf(err)
	switch code {
	case 429, 500, 502, 503, 504, 0:
		return true
	}
	return false
}

// checkModelAllowed 校验全局模型白名单。
func (e *Engine) checkModelAllowed(model string) error {
	if len(e.Cfg.AllowedModels) == 0 || model == "" {
		return nil
	}
	for _, m := range e.Cfg.AllowedModels {
		if m == model {
			return nil
		}
	}
	return engineErr(404, "model_not_found", fmt.Sprintf("模型 %q 不在允许列表中", model))
}

// runOnce 在单个账号上跑一次。
func (e *Engine) runOnce(ctx context.Context, req *URequest, sink StreamSink) (*UReply, error) {
	acct, err := e.Pool.PickFor(ctx, req.Model)
	if err != nil {
		switch {
		case errors.Is(err, pool.ErrNoAccount):
			return nil, engineErr(503, "no_account", "账号池为空，请先在面板导入账号")
		case errors.Is(err, pool.ErrAllCooling):
			return nil, engineErr(429, "all_cooling", "所有账号都在冷却或已失效，请稍后重试")
		}
		return nil, engineErr(500, "pool_error", err.Error())
	}
	// 槽位只释放一次：正常路径在拿到结果后释放，异常路径靠这个 defer 兜底。
	released := false
	release := func(e error, d time.Duration) {
		if released {
			return
		}
		released = true
		acct.Release(e, d)
	}
	pickAt := time.Now()
	defer func() { release(err, time.Since(pickAt)) }()

	// 模型解析：客户端给的名字可能不存在，回退到目录里第一个免费模型。
	modelID, model, err := e.resolveModel(ctx, acct, req.Model)
	if err != nil {
		return nil, err
	}

	nonce := capy.ShortID()
	prompt, err := RenderPrompt(req, nonce)
	if err != nil {
		return nil, engineErr(400, "invalid_request", err.Error())
	}

	started := time.Now()
	withTools := len(req.Tools) > 0

	// 流式输出：工具模式下不能把模型原始 JSON 吐给客户端，
	// 必须等完整决策解析通过再发帧；纯文本模式可以边收边发。
	var mu sync.Mutex
	var liveText strings.Builder
	var streamErr error
	var emitted bool

	emit := func(t string) {
		if sink == nil || withTools {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if streamErr != nil {
			return
		}
		if !emitted {
			if err := sink.Start(); err != nil {
				streamErr = err
				return
			}
			markStarted(sink)
			emitted = true
		}
		liveText.WriteString(t)
		if err := sink.Text(t); err != nil {
			streamErr = err
		}
	}
	emitReason := func(t string) {
		if sink == nil || withTools {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if streamErr != nil {
			return
		}
		if !emitted {
			if err := sink.Start(); err != nil {
				streamErr = err
				return
			}
			markStarted(sink)
			emitted = true
		}
		if err := sink.Reasoning(t); err != nil {
			streamErr = err
		}
	}

	turnReq := capy.TurnRequest{
		Mode: e.Cfg.Mode, Org: acct.Org, ProjectID: acct.ProjectID,
		TemplateJam: acct.TemplateJam(""),
		Model:       modelID, Reasoning: capy.ClampReasoning(*model, req.Reasoning),
		Prompt: prompt, Title: "capy2api",
		Timeout: e.Cfg.TurnTimeout, Poll: e.Cfg.PollInterval,
		QueueTimeout: e.Cfg.QueueTimeout, DeleteAfter: e.Cfg.DeleteAfter,
		Realtime: e.Cfg.Realtime, MaxSteps: e.Cfg.MaxToolSteps,
		OnText: emit, OnReason: emitReason,
	}

	// 会话复用：同一 ConversationKey 固定一条上游线程，prompt cache 命中率高。
	if e.Cfg.ReuseConversation && req.ConversationKey != "" {
		if conv := e.convs.Get(req.ConversationKey, acct.ID); conv != nil {
			conv.mu.Lock()
			turnReq.ExistingJam = conv.jamID
			turnReq.KeepThread = true
			turnReq.DeleteAfter = false
			defer conv.mu.Unlock()
		}
	}

	res, turnErr := acct.Session.RunTurn(ctx, turnReq)
	if turnErr != nil {
		e.convs.Drop(req.ConversationKey)
		return nil, mapTurnError(turnErr)
	}
	release(nil, time.Since(started))
	err = nil

	if e.Cfg.ReuseConversation && req.ConversationKey != "" && turnReq.ExistingJam == "" {
		e.convs.Put(req.ConversationKey, acct.ID, res.JamID, e.Cfg.ConversationTTL)
	}

	reply := &UReply{
		Usage: res.Usage,
		Meta: Meta{
			Account: acct.ID, UpstreamJam: res.JamID, ProviderModel: res.ProviderModel,
			TTFBMs: int64(res.TTFB / time.Millisecond), TotalMs: int64(res.Duration / time.Millisecond),
			Steps: res.Steps, ToolsUsed: res.ToolsUsed, ContextTokens: res.ContextTokens,
			Chars: len([]rune(res.Text)), TTFB: res.TTFB, Total: res.Duration,
		},
	}

	// 决策解析
	content, calls, finish, derr := Decide(res.Text, nonce, req)
	if derr != nil {
		return nil, engineErr(422, "invalid_tool_decision", derr.Error())
	}
	reply.Text, reply.ToolCalls, reply.FinishReason = content, calls, finish
	reply.Reasoning = res.Reasoning

	// 工具模式下现在才写流：先整块正文，再逐个工具调用。
	if sink != nil && withTools {
		if err := sink.Start(); err != nil {
			return nil, engineErr(502, "stream_error", err.Error())
		}
		markStarted(sink)
		if reply.Reasoning != "" {
			if err := sink.Reasoning(reply.Reasoning); err != nil {
				return nil, engineErr(502, "stream_error", err.Error())
			}
		}
		if reply.Text != "" {
			if err := sink.Text(reply.Text); err != nil {
				return nil, engineErr(502, "stream_error", err.Error())
			}
		}
		for _, c := range reply.ToolCalls {
			if err := sink.ToolCall(c); err != nil {
				return nil, engineErr(502, "stream_error", err.Error())
			}
		}
	}

	mu.Lock()
	serr := streamErr
	alreadyEmitted := emitted
	mu.Unlock()
	if serr != nil {
		return nil, engineErr(502, "stream_error", serr.Error())
	}

	// 实时通道没给增量时（Realtime 关闭或连接失败），上面一帧都没发。
	// 此时必须在 Finish 前把完整正文补写出去，否则客户端拿到空流。
	if sink != nil && !withTools && !alreadyEmitted {
		if err := sink.Start(); err != nil {
			return nil, engineErr(502, "stream_error", err.Error())
		}
		markStarted(sink)
		if reply.Reasoning != "" {
			if err := sink.Reasoning(reply.Reasoning); err != nil {
				return nil, engineErr(502, "stream_error", err.Error())
			}
		}
		if reply.Text != "" {
			if err := sink.Text(reply.Text); err != nil {
				return nil, engineErr(502, "stream_error", err.Error())
			}
		}
		for _, c := range reply.ToolCalls {
			if err := sink.ToolCall(c); err != nil {
				return nil, engineErr(502, "stream_error", err.Error())
			}
		}
	}
	return reply, nil
}

// resolveModel 决定本轮用哪个模型。
//
// 客户端给的名字优先；不在目录里就回退到第一个免费模型并记录实际使用的模型名。
// 坚决不做「非 ads 模型自动映射成 ads 模型」之外的猜测。
func (e *Engine) resolveModel(ctx context.Context, acct *pool.Account, want string) (string, *capy.Model, error) {
	models, err := acct.Catalog(ctx, false)
	if err != nil {
		return "", nil, engineErr(502, "catalog_unavailable", "拉取模型目录失败: "+err.Error())
	}
	if len(models) == 0 {
		return "", nil, engineErr(503, "no_free_model", "账号当前没有可用的免费模型")
	}
	if want != "" {
		for i := range models {
			if models[i].ID == want && models[i].Free() {
				return models[i].ID, &models[i], nil
			}
		}
	}
	for i := range models {
		if models[i].Free() {
			return models[i].ID, &models[i], nil
		}
	}
	return "", nil, engineErr(503, "no_free_model", "账号当前没有可用的免费模型")
}

// mapTurnError 把上游错误映射成 HTTP 语义。
func mapTurnError(err error) error {
	var pe *ProtocolError
	if errors.As(err, &pe) {
		return engineErr(422, "invalid_tool_decision", pe.Msg)
	}
	code := capy.StatusOf(err)
	tag := capy.TagOf(err)
	msg := err.Error()
	switch {
	case code == 401 || code == 403:
		return engineErr(401, "account_unauthorized", "上游账号凭据失效："+msg)
	case code == 429:
		return engineErr(429, "rate_limited", "上游限流，请稍后重试")
	case code == 404:
		return engineErr(404, "thread_lost", "上游线程已被回收："+msg)
	case strings.Contains(msg, "超时"):
		return engineErr(504, "upstream_timeout", msg)
	case strings.Contains(msg, "排队"):
		return engineErr(503, "upstream_queued", msg)
	case tag != "":
		return engineErr(502, tag, msg)
	}
	return engineErr(502, "upstream_error", msg)
}
