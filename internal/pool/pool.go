package pool

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"

	"github.com/ZFXing-lite/capy2api/internal/capy"
)

// 上游行为的实测约束（来自两套参考实现的共同结论）：
//
//   - 同一账号并发 ≥3 会被上游排队，首字固定卡 ~90 秒
//   - Clerk JWT 只有 60 秒寿命，换票本身有开销，不能每请求都换
//   - 免费模型资格随时可能变化，目录要有短 TTL 缓存但必须可强制刷新
const (
	// DefaultMaxConcurrent 是单账号建议并发；刻意保守。
	DefaultMaxConcurrent = 2
	// catalogTTL 是模型目录缓存时间。
	catalogTTL = 90 * time.Second
)

// ErrNoAccount 表示池里没有可用账号。
var ErrNoAccount = errors.New("账号池为空，请先在面板导入账号")

// ErrAllCooling 表示所有账号都在冷却或已失效。
var ErrAllCooling = errors.New("所有账号均不可用（冷却中或凭据失效）")

// Account 是一个上游账号的运行时状态。
type Account struct {
	ID        string
	Name      string
	Org       string
	ProjectID string
	// Proxy 是该账号独占出口（空则跟随全局）。
	Proxy string
	// Slot 是该账号独占的指纹槽位（-1 表示按 ID 哈希定位）。
	Slot      int64
	Session   *capy.Session
	Public    *capy.PublicClient
	CreatedAt time.Time

	mu       sync.Mutex
	inflight int
	cooldown time.Time
	disabled bool
	lastErr  string
	okCount  int
	failCnt  int
	totalMs  int64

	catalogMu   sync.Mutex
	catalog     []capy.Model
	catalogAt   time.Time
	catalogErr  string
	templateJam string
}

// Metrics 是账号的统计快照。
type Metrics struct {
	Inflight    int    `json:"inflight"`
	OK          int    `json:"ok"`
	Fail        int    `json:"fail"`
	AvgMs       int64  `json:"avg_ms"`
	CooldownSec int    `json:"cooldown_sec"`
	Disabled    bool   `json:"disabled"`
	LastError   string `json:"last_error,omitempty"`
}

// Stats 返回统计快照。
func (a *Account) Stats() Metrics {
	a.mu.Lock()
	defer a.mu.Unlock()
	m := Metrics{
		Inflight: a.inflight, OK: a.okCount, Fail: a.failCnt,
		Disabled: a.disabled, LastError: a.lastErr,
	}
	if a.okCount > 0 {
		m.AvgMs = a.totalMs / int64(a.okCount)
	}
	if d := time.Until(a.cooldown); d > 0 {
		m.CooldownSec = int(d.Seconds())
	}
	return m
}

// Available 判断账号此刻能否接活。
func (a *Account) Available(now time.Time, maxConcurrent int) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.disabled || now.Before(a.cooldown) {
		return false
	}
	return a.inflight < maxConcurrent
}

// Acquire 占一个并发槽。
func (a *Account) Acquire() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.disabled || time.Now().Before(a.cooldown) {
		return false
	}
	a.inflight++
	return true
}

// Release 归还并发槽并记录结果。
//
// 失败语义分三类，处理完全不同：
//   - 凭据失效（401）→ 直接停用，避免反复打上游
//   - 限流（429）→ 冷却，让别的账号先顶上
//   - 其他失败 → 只计数，不惩罚（上游抖动不该连坐整个池）
func (a *Account) Release(err error, elapsed time.Duration) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.inflight > 0 {
		a.inflight--
	}
	if err == nil {
		a.okCount++
		a.totalMs += elapsed.Milliseconds()
		a.cooldown = time.Time{}
		a.lastErr = ""
		return
	}
	a.failCnt++
	a.lastErr = err.Error()
	switch code := capy.StatusOf(err); {
	case code == 401 || code == 403:
		a.disabled = true
	case code == 429:
		a.cooldown = time.Now().Add(30 * time.Second)
	default:
		if a.failCnt > 0 && a.failCnt%5 == 0 {
			a.cooldown = time.Now().Add(10 * time.Second)
		}
	}
}

// Cooldown 手动冷却。
func (a *Account) Cooldown(d time.Duration) {
	a.mu.Lock()
	a.cooldown = time.Now().Add(d)
	a.mu.Unlock()
}

// SetDisabled 启停账号。
func (a *Account) SetDisabled(v bool) {
	a.mu.Lock()
	a.disabled = v
	if !v {
		a.failCnt = 0
		a.cooldown = time.Time{}
	}
	a.mu.Unlock()
}

// Disabled 读取停用状态。
func (a *Account) Disabled() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.disabled
}

// Catalog 返回缓存的模型目录；过期或为空时重新拉取。
func (a *Account) Catalog(ctx context.Context, force bool) ([]capy.Model, error) {
	a.catalogMu.Lock()
	defer a.catalogMu.Unlock()
	if !force && a.catalog != nil && time.Since(a.catalogAt) < catalogTTL {
		return a.catalog, nil
	}
	models, err := a.Session.FreeModels(ctx, a.Org)
	if err != nil {
		a.catalogErr = err.Error()
		if a.catalog != nil {
			return a.catalog, nil // 有旧目录就先顶着，别让一次抖动打崩服务
		}
		return nil, err
	}
	a.catalog = models
	a.catalogAt = time.Now()
	a.catalogErr = ""
	return models, nil
}

// CatalogError 返回最近一次目录拉取错误。
func (a *Account) CatalogError() string {
	a.catalogMu.Lock()
	defer a.catalogMu.Unlock()
	return a.catalogErr
}

// TemplateJam 记录该账号的模板线程 id。
func (a *Account) TemplateJam(id string) string {
	a.catalogMu.Lock()
	defer a.catalogMu.Unlock()
	if id != "" {
		a.templateJam = id
	}
	return a.templateJam
}

// ---------------------------------------------------------------- 池

// Pool 是账号池。
type Pool struct {
	mu            sync.RWMutex
	accounts      []*Account
	maxConcurrent int
	rr            int
}

// New 构造账号池。
func New(maxConcurrent int) *Pool {
	if maxConcurrent <= 0 {
		maxConcurrent = DefaultMaxConcurrent
	}
	return &Pool{maxConcurrent: maxConcurrent}
}

// MaxConcurrent 读取并发上限。
func (p *Pool) MaxConcurrent() int { return p.maxConcurrent }

// Add 加入账号。
func (p *Pool) Add(a *Account) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, x := range p.accounts {
		if x.ID == a.ID {
			p.accounts[i] = a
			return
		}
	}
	p.accounts = append(p.accounts, a)
}

// Remove 移除账号。
func (p *Pool) Remove(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, a := range p.accounts {
		if a.ID == id {
			p.accounts = append(p.accounts[:i], p.accounts[i+1:]...)
			return true
		}
	}
	return false
}

// Get 按 id 取账号。
func (p *Pool) Get(id string) *Account {
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, a := range p.accounts {
		if a.ID == id {
			return a
		}
	}
	return nil
}

// All 返回全部账号（只读快照）。
func (p *Pool) All() []*Account {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]*Account, len(p.accounts))
	copy(out, p.accounts)
	return out
}

// Len 返回账号数。
func (p *Pool) Len() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return len(p.accounts)
}

// Pick 选一个可用账号（轮询 + 跳过冷却/停用/满载）。
func (p *Pool) Pick() (*Account, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.accounts) == 0 {
		return nil, ErrNoAccount
	}
	now := time.Now()
	n := len(p.accounts)
	for i := 0; i < n; i++ {
		idx := (p.rr + i) % n
		a := p.accounts[idx]
		if a.Available(now, p.maxConcurrent) && a.Acquire() {
			p.rr = (idx + 1) % n
			return a, nil
		}
	}
	return nil, ErrAllCooling
}

// PickFor 按模型偏好选账号：优先挑目录里确实有该模型的账号。
func (p *Pool) PickFor(ctx context.Context, wantModel string) (*Account, error) {
	if wantModel == "" {
		return p.Pick()
	}
	p.mu.RLock()
	cands := make([]*Account, len(p.accounts))
	copy(cands, p.accounts)
	p.mu.RUnlock()
	if len(cands) == 0 {
		return nil, ErrNoAccount
	}
	now := time.Now()
	for _, a := range cands {
		if !a.Available(now, p.maxConcurrent) {
			continue
		}
		models, err := a.Catalog(ctx, false)
		if err != nil {
			continue
		}
		for _, m := range models {
			if m.ID == wantModel && m.Free() && a.Acquire() {
				return a, nil
			}
		}
	}
	// 没有账号声明这个模型：退回普通选择，由上层决定是否回退到别的模型。
	return p.Pick()
}

// Models 汇总所有账号的免费模型目录（按 id 去重、按名称排序）。
func (p *Pool) Models(ctx context.Context, force bool) ([]capy.Model, error) {
	accts := p.All()
	if len(accts) == 0 {
		return nil, ErrNoAccount
	}
	seen := map[string]capy.Model{}
	var lastErr error
	for _, a := range accts {
		if a.Disabled() {
			continue
		}
		models, err := a.Catalog(ctx, force)
		if err != nil {
			lastErr = err
			continue
		}
		for _, m := range models {
			if _, ok := seen[m.ID]; !ok && m.Free() {
				seen[m.ID] = m
			}
		}
	}
	if len(seen) == 0 {
		if lastErr != nil {
			return nil, lastErr
		}
		return nil, capy.ErrNoModel
	}
	out := make([]capy.Model, 0, len(seen))
	for _, m := range seen {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// FindModel 在某个账号目录里找模型定义。
func (p *Pool) FindModel(ctx context.Context, want string) (*capy.Model, error) {
	for _, a := range p.All() {
		models, err := a.Catalog(ctx, false)
		if err != nil {
			continue
		}
		for i := range models {
			if models[i].ID == want {
				m := models[i]
				return &m, nil
			}
		}
	}
	return nil, nil
}

// Snapshot 返回池的整体状态。
func (p *Pool) Snapshot() map[string]any {
	accts := p.All()
	healthy, cooling, disabled, inflight := 0, 0, 0, 0
	now := time.Now()
	for _, a := range accts {
		m := a.Stats()
		inflight += m.Inflight
		switch {
		case m.Disabled:
			disabled++
		case m.CooldownSec > 0 || !a.Available(now, p.maxConcurrent):
			cooling++
		default:
			healthy++
		}
	}
	return map[string]any{
		"total": len(accts), "healthy": healthy, "cooling": cooling,
		"disabled": disabled, "inflight": inflight, "max_concurrent": p.maxConcurrent,
	}
}
