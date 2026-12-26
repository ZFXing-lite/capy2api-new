// Package capy 是 capy.ai 上游的客户端。
//
// 它同时实现两条通道：
//
//   - web 通道：复刻 capy.ai 网页端 /app/* 私有协议，Clerk cookie 换短期 JWT，
//     自己跑 agent 回合。免费广告模型走这条。
//   - public 通道：官方 api.capy.ai/api/v1 公开 API，capy_ 开头的组织级密钥，
//     SSE 流式、原始工具事件。付费/额度模型走这条。
//
// 两条通道对外都收敛成同一种 Turn / Event 语义，上层网关不需要关心差异。
package capy

import "encoding/json"

// Usage 是一次模型回合的用量。
//
// 上游命名在两个地方不一致：REST 已提交事件用驼峰（inputTokens），
// 实时事件与官方 API 混用驼峰和下划线。这里给每个字段挂两组 tag 做不到，
// 所以统一用驼峰 tag（REST 是主来源），下划线形式由 UnmarshalJSON 兜住。
type Usage struct {
	InputTokens      int `json:"inputTokens"`
	OutputTokens     int `json:"outputTokens"`
	CacheReadTokens  int `json:"cacheReadTokens"`
	CacheWriteTokens int `json:"cacheWriteTokens"`
	ReasoningTokens  int `json:"reasoningTokens"`
	TotalTokens      int `json:"totalTokens"`
}

// UnmarshalJSON 兼容驼峰与下划线两套字段名。
//
// 不做这件事的后果是静默归零：上游返回 {"inputTokens":120} 而结构体只认
// input_tokens 时，usage 全部为 0，客户端看到「用了 0 token」。
func (u *Usage) UnmarshalJSON(raw []byte) error {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return err
	}
	get := func(keys ...string) int {
		for _, k := range keys {
			if v, ok := m[k]; ok {
				var f float64
				if err := json.Unmarshal(v, &f); err == nil {
					return int(f)
				}
			}
		}
		return 0
	}
	u.InputTokens = get("inputTokens", "input_tokens", "promptTokens", "prompt_tokens")
	u.OutputTokens = get("outputTokens", "output_tokens", "completionTokens", "completion_tokens")
	u.CacheReadTokens = get("cacheReadTokens", "cache_read_tokens", "cacheReadInputTokens", "cache_read_input_tokens")
	u.CacheWriteTokens = get("cacheWriteTokens", "cache_write_tokens", "cacheWriteInputTokens", "cache_write_input_tokens")
	u.ReasoningTokens = get("reasoningTokens", "reasoning_tokens")
	u.TotalTokens = get("totalTokens", "total_tokens")
	return nil
}

// Add 累加多步用量。
func (u *Usage) Add(o Usage) {
	u.InputTokens += o.InputTokens
	u.OutputTokens += o.OutputTokens
	u.CacheReadTokens += o.CacheReadTokens
	u.CacheWriteTokens += o.CacheWriteTokens
	u.ReasoningTokens += o.ReasoningTokens
	u.TotalTokens += o.TotalTokens
}

// Normalize 补齐派生字段。
func (u *Usage) Normalize() {
	if u.TotalTokens == 0 {
		u.TotalTokens = u.InputTokens + u.OutputTokens
	}
}

// ContextTokens 是上游对上下文构成的拆解，用于解释输入 token 从哪来。
type ContextTokens struct {
	System       int `json:"system,omitempty"`
	Tools        int `json:"tools,omitempty"`
	Rules        int `json:"rules,omitempty"`
	Skills       int `json:"skills,omitempty"`
	MCP          int `json:"mcp,omitempty"`
	Environment  int `json:"environment,omitempty"`
	Conversation int `json:"conversation,omitempty"`
}

// Model 是 /app/models 返回的模型条目（只保留判定与展示需要的字段）。
type Model struct {
	ID            string             `json:"id"`
	Name          string             `json:"name"`
	Provider      string             `json:"provider"`
	Auth          string             `json:"auth"`
	BYOK          bool               `json:"byok"`
	Ads           *bool              `json:"ads"`
	Pricing       map[string]float64 `json:"pricing"`
	Route         *Route             `json:"route"`
	Limits        *Limits            `json:"limits"`
	Efforts       []string           `json:"efforts"`
	DefaultEffort string             `json:"defaultEffort"`
	Unavailable   any                `json:"unavailable"`
}

// Route 描述模型当前账号的路由资格。
type Route struct {
	Kind    string `json:"kind"`
	Ref     string `json:"ref"`
	Label   string `json:"label"`
	Locked  bool   `json:"locked"`
	Skipped any    `json:"skipped"`
}

// Limits 是上下文与输出上限。
type Limits struct {
	Context int `json:"context"`
	Output  int `json:"output"`
}

// Free 判断该模型是否可以零费用跑。
//
// 判定条件（缺一即拒）：广告标记为真、走 Capy 官方通道、非 BYOK、
// 未标记不可用、路由未被锁且未跳过、且计费三项全为 0。
// 这里刻意从严：宁可少列，也不让一个付费模型溜进来产生账单。
func (m Model) Free() bool {
	if m.Ads == nil || !*m.Ads {
		return false
	}
	if m.Auth != "capy" || m.BYOK {
		return false
	}
	if m.Unavailable != nil {
		return false
	}
	if m.Route == nil || m.Route.Kind != "capy" || m.Route.Locked || m.Route.Skipped != nil {
		return false
	}
	for _, k := range []string{"input", "output", "cacheRead"} {
		v, ok := m.Pricing[k]
		if !ok || v != 0 {
			return false
		}
	}
	return true
}

// ReasoningEfforts 返回该模型接受的思考档位，按从弱到强排序。
func (m Model) ReasoningEfforts() []string {
	return m.Efforts
}

// Block 是 assistant 事件里的一块内容。
type Block struct {
	ID       string    `json:"id,omitempty"`
	Type     string    `json:"type"`
	Text     string    `json:"text,omitempty"`
	ToolName string    `json:"toolName,omitempty"`
	Args     *ToolArgs `json:"args,omitempty"`
}

// ToolArgs 是平台内置工具（如 message_user）的入参。
type ToolArgs struct {
	State string `json:"state,omitempty"`
	Text  string `json:"text,omitempty"`
}

// Event 是 REST /events 的条目。
type Event struct {
	ID        string        `json:"id"`
	JamID     string        `json:"jamId,omitempty"`
	Kind      string        `json:"kind"`
	State     string        `json:"state,omitempty"`
	Payload   *EventPayload `json:"payload,omitempty"`
	CreatedAt string        `json:"createdAt,omitempty"`
}

// EventPayload 是事件体中网关关心的部分。
type EventPayload struct {
	Blocks        []Block        `json:"blocks,omitempty"`
	Usage         *Usage         `json:"usage,omitempty"`
	StopReason    string         `json:"stopReason,omitempty"`
	Model         *ModelRef      `json:"model,omitempty"`
	Route         *RouteRef      `json:"route,omitempty"`
	ContextTokens *ContextTokens `json:"contextTokens,omitempty"`
	StartedAt     string         `json:"startedAt,omitempty"`
	Text          string         `json:"text,omitempty"`
	Code          string         `json:"code,omitempty"`
	Message       string         `json:"message,omitempty"`
	Retryable     bool           `json:"retryable,omitempty"`
}

// ModelRef 是事件里记录的实际模型。
type ModelRef struct {
	ModelID         string `json:"modelId,omitempty"`
	ProviderModelID string `json:"providerModelId,omitempty"`
	ReasoningMode   string `json:"reasoningMode,omitempty"`
}

// RouteRef 是实际承接推理的路由。
type RouteRef struct {
	Source     string `json:"source,omitempty"`
	ProviderID string `json:"providerId,omitempty"`
}

// Thread 是线程（jam）概要。两种通道的字段并集。
type Thread struct {
	ID          string  `json:"id"`
	Title       string  `json:"title,omitempty"`
	RunStatus   string  `json:"runStatus,omitempty"`
	Status      string  `json:"status,omitempty"`
	ProjectID   *string `json:"projectId,omitempty"`
	LastModelID string  `json:"lastModelId,omitempty"`
	ParentID    string  `json:"parentJamId,omitempty"`
	Archived    bool    `json:"archived,omitempty"`
	Preview     string  `json:"preview,omitempty"`
	Origin      string  `json:"origin,omitempty"`
	ThreadNo    int     `json:"threadNumber,omitempty"`

	Usage *ThreadUsage `json:"usage,omitempty"`
}

// State 返回统一的线程状态（官方 API 用 status，网页端用 runStatus）。
func (t *Thread) State() string {
	if t.Status != "" {
		return lower(t.Status)
	}
	return lower(t.RunStatus)
}

// ThreadUsage 是官方 API 的额度消耗投影。
type ThreadUsage struct {
	LLMCredits   float64 `json:"llmCredits"`
	ImageCredits float64 `json:"imageCredits"`
	VMCredits    float64 `json:"vmCredits"`
	TotalCredits float64 `json:"totalCredits"`
}

// Organization 是账号所属组织。
type Organization struct {
	ID               string `json:"id"`
	Name             string `json:"name,omitempty"`
	DefaultProjectID string `json:"defaultProjectId,omitempty"`
}

// Project 是工作项目。
type Project struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

// FileRef 是上传后的附件引用。
type FileRef struct {
	FileID    string `json:"fileId,omitempty"`
	Name      string `json:"name,omitempty"`
	MediaType string `json:"mediaType,omitempty"`
	SizeBytes int64  `json:"sizeBytes,omitempty"`
	URL       string `json:"-"`
	// UploadURL 是 POST /files 返回的一次性上传地址（仅上传期使用）。
	UploadURL string `json:"-"`
}
