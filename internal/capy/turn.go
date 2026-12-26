package capy

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"
)

// TurnRequest 描述一次上游回合。
type TurnRequest struct {
	// Mode：thread（默认，模板线程派生子线程，不需要桌面端）/ web（项目+云机器）/ device（登录设备）。
	Mode        string
	Org         string
	ProjectID   string
	TemplateJam string
	DeviceID    string
	// WorkspaceMode / WorkspaceRoot 只在 device 模式生效。
	WorkspaceMode string
	WorkspaceRoot string

	Model     string
	Reasoning string
	Prompt    string
	Title     string
	Files     []FileRef

	// Timeout 是整回合上限；Poll 是轮询间隔。
	Timeout time.Duration
	Poll    time.Duration
	// QueueTimeout 是首字等待上限，超过判定上游排队。
	QueueTimeout time.Duration
	// DeleteAfter 回合结束后删除线程；KeepThread 优先于它。
	DeleteAfter bool
	KeepThread  bool
	// ExistingJam 非空时直接往该线程发消息（会话复用）。
	ExistingJam string
	// PromptDelivered 表示线程创建时已带上 prompt。
	PromptDelivered bool
	// Realtime 是否订阅增量通道。
	Realtime bool
	// MaxSteps 平台工具轮次上限。
	MaxSteps int

	// OnText 可见正文增量；OnReason 思考增量；OnTool 平台工具开始。
	OnText   func(string)
	OnReason func(string)
	OnTool   func(string)
}

// TurnResult 是一次成功回合的结果。
type TurnResult struct {
	JamID         string         `json:"jam_id"`
	Text          string         `json:"text"`
	Reasoning     string         `json:"reasoning,omitempty"`
	Usage         Usage          `json:"usage"`
	StopReason    string         `json:"stop_reason,omitempty"`
	Steps         int            `json:"steps"`
	ToolsUsed     []string       `json:"tools_used,omitempty"`
	ContextTokens *ContextTokens `json:"context_tokens,omitempty"`
	ProviderModel string         `json:"provider_model,omitempty"`
	TTFB          time.Duration  `json:"-"`
	Duration      time.Duration  `json:"-"`
}

// RunTurn 跑一次完整回合。
//
// 生命周期：建线程（或复用）→ 订阅实时增量 → 轮询事件 → 提取答案 → 清理线程。
// 每个请求独立线程，绝不跨请求复用上游历史，避免串话。
func (s *Session) RunTurn(ctx context.Context, req TurnRequest) (*TurnResult, error) {
	if strings.TrimSpace(req.Prompt) == "" {
		return nil, errors.New("prompt 为空")
	}
	if req.Timeout <= 0 {
		req.Timeout = 240 * time.Second
	}
	if req.Poll < 200*time.Millisecond {
		req.Poll = 700 * time.Millisecond
	}
	if req.QueueTimeout <= 0 {
		req.QueueTimeout = 30 * time.Second
	}
	if req.MaxSteps <= 0 {
		req.MaxSteps = 12
	}
	if req.Title == "" {
		req.Title = "capy2api"
	}

	started := time.Now()
	jamID := "jam_" + NewULID()
	res := &TurnResult{JamID: jamID}

	turnCtx, cancel := context.WithTimeout(ctx, req.Timeout)
	defer cancel()

	var (
		rt          *Realtime
		turnStarted time.Time
		baseline    map[string]bool
	)

	startRealtime := func(id string) {
		if !req.Realtime {
			return
		}
		token, err := s.Token(turnCtx)
		if err != nil {
			return
		}
		rctx, rcancel := context.WithCancel(context.WithoutCancel(turnCtx))
		c, err := DialRealtimeWith(rctx, token, id, s.Transport.Profile)
		if err != nil {
			rcancel()
			return
		}
		c.OnText = req.OnText
		c.OnReason = req.OnReason
		c.OnTool = req.OnTool
		rt = c
		go func() {
			c.Loop(rctx)
			rcancel()
		}()
	}
	defer func() { rt.Close() }()

	if strings.TrimSpace(req.ExistingJam) != "" {
		jamID = strings.TrimSpace(req.ExistingJam)
		res.JamID = jamID
		startRealtime(jamID)
		turnStarted = time.Now()
		// 复用线程时事件是累加的：先记下已提交的 assistant 事件做基线，
		// 否则上游还没收尾时会把上一轮的答案当成本轮结果。
		baseline = map[string]bool{}
		if prev, err := s.AllEvents(turnCtx, req.Org, jamID); err == nil {
			for i := range prev {
				if prev[i].Kind == "assistant" && prev[i].State == "committed" {
					baseline[prev[i].ID] = true
				}
			}
		}
		if !req.PromptDelivered {
			body := map[string]any{"text": req.Prompt, "delivery": "queue"}
			if req.Model != "" {
				body["model"] = ModelSelection{ModelID: req.Model, ReasoningMode: req.Reasoning}
			}
			if len(req.Files) > 0 {
				body["files"] = req.Files
			}
			if err := s.SendMessage(turnCtx, req.Org, jamID, body); err != nil {
				return nil, fmt.Errorf("发送消息失败: %w", err)
			}
		}
	} else {
		mode := lower(req.Mode)
		if mode == "" {
			mode = "thread"
		}
		switch mode {
		case "thread":
			template, err := s.EnsureTemplateJam(turnCtx, req.Org, req.TemplateJam)
			if err != nil {
				return nil, err
			}
			child, err := s.CreateSideThread(turnCtx, req.Org, template)
			if err != nil {
				return nil, fmt.Errorf("派生子线程失败: %w", err)
			}
			jamID, res.JamID = child, child
			startRealtime(child)
			turnStarted = time.Now()
			body := map[string]any{"text": req.Prompt, "delivery": "queue"}
			if req.Model != "" {
				body["model"] = ModelSelection{ModelID: req.Model, ReasoningMode: req.Reasoning}
			}
			if len(req.Files) > 0 {
				body["files"] = req.Files
			}
			if err := s.SendMessage(turnCtx, req.Org, child, body); err != nil {
				s.cleanup(ctx, req, child)
				return nil, fmt.Errorf("发送消息失败: %w", err)
			}
			// 保持 baseline 为 nil：首轮轮询时把「已经在场」的已提交事件记为基线，
			// 之后只认基线之外的新事件。派生子线程理论上事件是空的，
			// 但上游可能异步补写，仍然需要这层保护。

		case "web":
			projectID := strings.TrimSpace(req.ProjectID)
			if projectID == "" {
				return nil, errors.New("web 模式需要 projectId")
			}
			body := CreateJamRequest{
				JamID:     jamID,
				RequestID: NewUUID(),
				Title:     req.Title,
				Message:   req.Prompt,
				Model:     ModelSelection{ModelID: req.Model, ReasoningMode: req.Reasoning},
				Files:     req.Files,
			}
			if _, err := s.CreateJamInProject(turnCtx, req.Org, projectID, body); err != nil {
				return nil, fmt.Errorf("创建云端线程失败: %w", err)
			}
			turnStarted = time.Now()
			startRealtime(jamID)

		default: // device
			ws := Workspace{Kind: req.WorkspaceMode, Root: req.WorkspaceRoot}
			if ws.Kind == "" {
				ws.Kind = "worktree"
			}
			body := CreateJamRequest{
				JamID:     jamID,
				RequestID: NewUUID(),
				Title:     req.Title,
				Message:   req.Prompt,
				Model:     ModelSelection{ModelID: req.Model, ReasoningMode: req.Reasoning},
				Device:    &Device{DeviceID: req.DeviceID, Workspace: ws},
				Files:     req.Files,
			}
			if _, err := s.CreateJam(turnCtx, req.Org, body); err != nil {
				return nil, fmt.Errorf("创建设备线程失败: %w", err)
			}
			turnStarted = time.Now()
			startRealtime(jamID)
		}
	}

	interval := req.Poll
	jamChecks := 0
	var lastEvents []Event
	lastProgress := time.Now()
	lastCount, lastChars := -1, -1

	for {
		select {
		case <-turnCtx.Done():
			s.cleanup(ctx, req, jamID)
			if errors.Is(turnCtx.Err(), context.DeadlineExceeded) {
				return nil, fmt.Errorf("上游回合超时（%s）", req.Timeout)
			}
			return nil, turnCtx.Err()
		case <-time.After(interval):
		}

		events, err := s.AllEvents(turnCtx, req.Org, jamID)
		if err != nil {
			if StatusOf(err) == 404 {
				s.cleanup(ctx, req, jamID)
				return nil, fmt.Errorf("线程已被上游回收: %w", err)
			}
			interval = bumpInterval(interval, req.Poll)
			continue
		}
		// 复用线程时才有基线（上一轮已提交的事件）。
		// 新建线程（含派生子线程）的 prompt 是创建时就带上的，
		// 首轮事件就是本轮答案，绝不能当基线丢掉。
		if len(baseline) > 0 {
			kept := events[:0:0]
			for i := range events {
				if events[i].Kind == "assistant" && baseline[events[i].ID] {
					continue
				}
				kept = append(kept, events[i])
			}
			events = kept
		}

		chars := rt.Chars()
		if len(events) != lastCount || chars != lastChars {
			lastCount, lastChars = len(events), chars
			lastProgress = time.Now()
		} else if time.Since(lastProgress) > 120*time.Second {
			s.cleanup(ctx, req, jamID)
			return nil, errors.New("回合 120 秒没有任何进展，已中止")
		}

		if perr := EventError(events); perr != nil {
			s.cleanup(ctx, req, jamID)
			return nil, perr
		}
		if chars <= 0 && countAssistantSince(events, turnStarted) == 0 && time.Since(turnStarted) > req.QueueTimeout {
			s.cleanup(ctx, req, jamID)
			return nil, fmt.Errorf("上游排队中：%.0f 秒没有开始输出，稍后重试", req.QueueTimeout.Seconds())
		}
		// 纯文本模式拦不住 agent 自己发起的原生工具调用（读文件/执行命令），
		// 它会反复重试，所以要设上限尽早失败。
		if n := countNativeToolUse(events, turnStarted); n > 8 {
			s.cleanup(ctx, req, jamID)
			return nil, fmt.Errorf("文本模式下无法执行本地工具（已拦截 %d 次尝试）", n)
		}
		if n := countToolSteps(events, turnStarted); n > req.MaxSteps {
			s.cleanup(ctx, req, jamID)
			return nil, fmt.Errorf("工具轮次超限（%d > %d），已中止", n, req.MaxSteps)
		}

		if text, usage, stop, steps, ok := ExtractAnswer(events); ok {
			lastEvents = events
			res.Text, res.Usage, res.StopReason, res.Steps = text, usage, stop, steps
			break
		}

		jamChecks++
		if jamChecks%3 == 0 {
			if jam, err := s.GetJam(turnCtx, req.Org, jamID); err == nil {
				switch jam.State() {
				case "error", "cancelled", "failed":
					s.cleanup(ctx, req, jamID)
					return nil, fmt.Errorf("上游回合状态异常: %s", jam.State())
				}
			}
		}
		interval = req.Poll
	}

	res.ContextTokens, res.ProviderModel, _ = LastStepMeta(lastEvents)
	res.ToolsUsed = ToolsUsed(lastEvents)
	res.Reasoning = ExtractReasoning(lastEvents)
	if snap := rt.Snapshot(); snap.Chars > 0 && !snap.FirstAt.IsZero() {
		res.TTFB = snap.FirstAt.Sub(started)
		if snap.Usage.OutputTokens > res.Usage.OutputTokens {
			res.Usage.OutputTokens = snap.Usage.OutputTokens
		}
	} else if res.Usage.OutputTokens > 0 && res.TTFB == 0 {
		// 没有实时通道时用轮询时长近似，不装成精确值。
		res.TTFB = 0
	}
	res.Usage.Normalize()
	res.Duration = time.Since(started)
	s.cleanup(ctx, req, jamID)
	return res, nil
}

// cleanup 收尾：打断 + 删除本次创建的线程。复用线程不动。
func (s *Session) cleanup(ctx context.Context, req TurnRequest, jamID string) {
	if req.KeepThread || !req.DeleteAfter {
		return
	}
	if strings.TrimSpace(req.ExistingJam) != "" {
		return
	}
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
	defer cancel()
	_ = s.Interrupt(c, req.Org, jamID)
	if _, err := s.DeleteJams(c, req.Org, []string{jamID}); err != nil {
		log.Printf("WARN 清理线程 %s 失败: %v", jamID, err)
	}
}

func bumpInterval(cur, base time.Duration) time.Duration {
	next := cur * 2
	if next > 4*time.Second {
		next = 4 * time.Second
	}
	if next < base {
		next = base
	}
	return next
}

// EventError 判断事件流里是否出现了上游错误。
func EventError(events []Event) error {
	for i := range events {
		ev := events[i]
		if ev.Kind != "error" || ev.Payload == nil {
			continue
		}
		return &Error{
			Status:    502,
			Tag:       "capy/UpstreamTurn",
			Message:   strings.TrimSpace(ev.Payload.Code + " " + ev.Payload.Message),
			Retryable: ev.Payload.Retryable,
		}
	}
	return nil
}

// countAssistantSince 统计本轮以来的 assistant 事件数。
func countAssistantSince(events []Event, since time.Time) int {
	n := 0
	for i := range events {
		ev := events[i]
		if ev.Kind != "assistant" {
			continue
		}
		if t, err := time.Parse(time.RFC3339Nano, ev.CreatedAt); err == nil && t.Before(since) {
			continue
		}
		n++
	}
	return n
}

// countNativeToolUse 统计 agent 自发的原生工具调用（文本模式无法满足）。
func countNativeToolUse(events []Event, since time.Time) int {
	n := 0
	for i := range events {
		ev := events[i]
		if ev.Kind != "assistant" || ev.Payload == nil {
			continue
		}
		if t, err := time.Parse(time.RFC3339Nano, ev.CreatedAt); err == nil && t.Before(since) {
			continue
		}
		for _, b := range ev.Payload.Blocks {
			if b.Type != "tool_use" || b.ToolName == "message_user" {
				continue
			}
			switch b.ToolName {
			case "read", "bash", "write", "edit", "glob", "grep":
				n++
			}
		}
	}
	return n
}

// countToolSteps 统计本轮 assistant 步骤数。
func countToolSteps(events []Event, since time.Time) int {
	n := 0
	for i := range events {
		ev := events[i]
		if ev.Kind != "assistant" {
			continue
		}
		if t, err := time.Parse(time.RFC3339Nano, ev.CreatedAt); err == nil && t.Before(since) {
			continue
		}
		n++
	}
	return n
}

// ToolsUsed 统计本轮调用过的平台工具（去重、排除 message_user）。
func ToolsUsed(events []Event) []string {
	seen := map[string]bool{}
	var out []string
	for i := range events {
		ev := events[i]
		if ev.Kind != "assistant" || ev.Payload == nil {
			continue
		}
		for _, b := range ev.Payload.Blocks {
			if b.Type != "tool_use" || b.ToolName == "" || b.ToolName == "message_user" {
				continue
			}
			if !seen[b.ToolName] {
				seen[b.ToolName] = true
				out = append(out, b.ToolName)
			}
		}
	}
	return out
}

// ExtractReasoning 取思考正文（仅供诊断，不进入回答）。
func ExtractReasoning(events []Event) string {
	var sb strings.Builder
	for i := range events {
		ev := events[i]
		if ev.Kind != "assistant" || ev.State != "committed" || ev.Payload == nil {
			continue
		}
		for _, b := range ev.Payload.Blocks {
			if b.Type == "thinking" && strings.TrimSpace(b.Text) != "" {
				sb.WriteString(b.Text)
				sb.WriteString("\n")
			}
		}
	}
	return strings.TrimSpace(sb.String())
}

// LastStepMeta 取最后一步的上下文构成、真实上游模型与路由。
func LastStepMeta(events []Event) (*ContextTokens, string, *RouteRef) {
	var ct *ContextTokens
	var provider string
	var route *RouteRef
	for i := range events {
		ev := events[i]
		if ev.Kind != "assistant" || ev.Payload == nil {
			continue
		}
		if ev.Payload.ContextTokens != nil {
			ct = ev.Payload.ContextTokens
		}
		if ev.Payload.Model != nil && ev.Payload.Model.ProviderModelID != "" {
			provider = ev.Payload.Model.ProviderModelID
		}
		if ev.Payload.Route != nil {
			route = ev.Payload.Route
		}
	}
	return ct, provider, route
}

// ExtractAnswerSince 只认「本轮开始之后」落地的 assistant 事件。
//
// 留 1.5 秒余量吸收本机与上游的时钟偏差。
func ExtractAnswerSince(events []Event, since time.Time) (string, Usage, string, int, bool) {
	if since.IsZero() {
		return ExtractAnswer(events)
	}
	cutoff := since.Add(-1500 * time.Millisecond)
	filtered := make([]Event, 0, len(events))
	for _, ev := range events {
		if ev.Kind != "assistant" {
			continue
		}
		if t, err := time.Parse(time.RFC3339Nano, ev.CreatedAt); err == nil && t.Before(cutoff) {
			continue
		}
		filtered = append(filtered, ev)
	}
	return ExtractAnswer(filtered)
}

// ExtractAnswer 从已提交事件里取出最终回答。
//
// 规则：只看 state=committed 的 assistant 事件；平台把最终答复放在
// message_user 工具调用（state=final）里时优先用它，否则拼接 text 块。
// thinking 块永不进入回答。
//
// usage 的取法有讲究：多步回合里每步都会重发整段上下文，
// 输入 token 累加会把 44k 算成 132k，所以输入取最后一步快照，输出跨步累加。
func ExtractAnswer(events []Event) (string, Usage, string, int, bool) {
	var lastStep Usage
	outSum, reasonSum := 0, 0
	steps := 0
	answer := ""
	texts := make([]string, 0, 4)
	var stop string

	for i := range events {
		ev := events[i]
		if ev.Kind != "assistant" || ev.State != "committed" || ev.Payload == nil {
			continue
		}
		steps++
		if ev.Payload.Usage != nil {
			lastStep = *ev.Payload.Usage
			outSum += ev.Payload.Usage.OutputTokens
			reasonSum += ev.Payload.Usage.ReasoningTokens
		}
		var parts []string
		for _, b := range ev.Payload.Blocks {
			switch b.Type {
			case "text":
				if strings.TrimSpace(b.Text) != "" {
					parts = append(parts, b.Text)
				}
			case "tool_use":
				if b.ToolName == "message_user" && b.Args != nil {
					if b.Args.State == "" || b.Args.State == "final" {
						if strings.TrimSpace(b.Args.Text) != "" {
							answer = b.Args.Text
						}
					}
				}
			}
		}
		if len(parts) > 0 {
			texts = append(texts, strings.Join(parts, ""))
		}
		if ev.Payload.StopReason != "" {
			stop = ev.Payload.StopReason
		}
	}
	if answer == "" && len(texts) > 0 {
		answer = texts[len(texts)-1]
	}
	usage := lastStep
	usage.OutputTokens = outSum
	usage.ReasoningTokens = reasonSum
	usage.Normalize()
	if strings.TrimSpace(answer) == "" {
		return "", usage, stop, steps, false
	}
	return answer, usage, stop, steps, true
}
