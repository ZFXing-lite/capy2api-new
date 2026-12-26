package capy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// templateCache 缓存每个组织的模板线程，避免每次请求都列表查询。
type templateCache struct {
	mu   sync.Mutex
	data map[string]templateEntry
}

type templateEntry struct {
	id      string
	expires time.Time
}

var templates = &templateCache{data: map[string]templateEntry{}}

const templateTTL = 10 * time.Minute

// EnsureTemplateJam 保证组织下有一条可用的模板线程。
//
// 为什么要模板线程：网页端可以从任意已有线程派生 side-thread，
// 子线程继承上下文但不需要桌面端在线，也不消耗云机器额度。
// 模板线程本身只用一次轻量对话换来，之后长期复用。
func (s *Session) EnsureTemplateJam(ctx context.Context, org, preferred string) (string, error) {
	preferred = strings.TrimSpace(preferred)
	if preferred != "" {
		return preferred, nil
	}
	templates.mu.Lock()
	if e, ok := templates.data[org]; ok && time.Now().Before(e.expires) {
		templates.mu.Unlock()
		return e.id, nil
	}
	templates.mu.Unlock()

	id, err := s.createTemplate(ctx, org)
	if err != nil {
		return "", err
	}
	templates.mu.Lock()
	templates.data[org] = templateEntry{id: id, expires: time.Now().Add(templateTTL)}
	templates.mu.Unlock()
	return id, nil
}

// ResetTemplate 让下一次请求重新挑选模板线程（模板被删/失效时调用）。
func ResetTemplate(org string) {
	templates.mu.Lock()
	delete(templates.data, org)
	templates.mu.Unlock()
}

// createTemplate 创建一条新的模板线程。
func (s *Session) createTemplate(ctx context.Context, org string) (string, error) {
	jamID := "jam_" + NewULID()
	body := CreateJamRequest{
		JamID:     jamID,
		RequestID: NewUUID(),
		Title:     "capy2api template",
		Message:   "你好，请只回复 ok。",
		Model:     ModelSelection{},
		Device: &Device{
			Workspace: Workspace{Kind: "worktree", Root: "/tmp/capy2api"},
		},
	}
	created, err := s.CreateJam(ctx, org, body)
	if err != nil {
		return "", fmt.Errorf("创建模板线程失败: %w", err)
	}
	if created != nil && created.ID != "" {
		jamID = created.ID
	}
	return jamID, nil
}

// PromptFingerprint 把提示词压成短指纹，用于会话键与缓存诊断。
func PromptFingerprint(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

// ErrNoModel 表示账号当前没有可用的免费模型。
var ErrNoModel = errors.New("账号当前没有可用的免费模型")

// PickModel 从目录里挑一个免费模型；preferred 命中优先，否则取第一个。
func PickModel(models []Model, preferred string) (string, error) {
	preferred = strings.TrimSpace(preferred)
	if preferred != "" {
		for _, m := range models {
			if m.ID == preferred && m.Free() {
				return m.ID, nil
			}
		}
	}
	for _, m := range models {
		if m.Free() {
			return m.ID, nil
		}
	}
	return "", ErrNoModel
}

// ClampReasoning 把客户端的思考档位映射到模型实际支持的档位。
func ClampReasoning(model Model, want string) string {
	want = lower(want)
	if want == "" {
		return model.DefaultEffort
	}
	for _, e := range model.Efforts {
		if lower(e) == want {
			return e
		}
	}
	// OpenAI 的 minimal/max 与上游档位不完全对齐，取最近邻。
	order := []string{"none", "instant", "minimal", "low", "medium", "high", "xhigh", "max"}
	rank := func(v string) int {
		for i, x := range order {
			if x == v {
				return i
			}
		}
		return -1
	}
	wantRank := rank(want)
	if wantRank < 0 {
		return model.DefaultEffort
	}
	best, bestDist := "", 1<<30
	for _, e := range model.Efforts {
		r := rank(lower(e))
		if r < 0 {
			continue
		}
		d := r - wantRank
		if d < 0 {
			d = -d
		}
		if d < bestDist {
			best, bestDist = e, d
		}
	}
	if best == "" {
		return model.DefaultEffort
	}
	return best
}
