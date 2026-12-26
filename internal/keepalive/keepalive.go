package keepalive

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/ZFXing-lite/capy2api/internal/capy"
	"github.com/ZFXing-lite/capy2api/internal/pool"
)

// 为什么需要保活
//
// Clerk 的 __client cookie 不是永久凭据：会话会因空闲过期、被撤销、
// 或安全策略重置而失效。网关如果不主动续期，账号会在某个不确定的时刻
// 静默死掉——表现为「昨天还能用，今天全部 401」，而且只有等第一个
// 请求失败之后才会发现。
//
// 保活的三个动作：
//
//  1. 滑动续期：定期用 cookie 向 Clerk 换 JWT。换票本身就是一次
//     会话活跃证明，能显著延长 cookie 寿命。
//  2. 用量同步：换票成功后顺手拉一次模型目录，确认账号仍有免费模型
//     资格（资格被收回是另一种「死了但没报错」）。
//  3. 失效处置：401/403 立即停用并落日志，不空转、不把坏号留在池里
//     继续接活导致用户侧报错。
//
// 调度是每账号独立的：不同账号的过期时间不同，合并成一次批量任务
// 会让「最不着急的那个」决定所有人的节奏。

// 默认节奏。刻意比会话寿命短很多：Clerk 的 JWT 只有 60 秒，
// cookie 的空闲过期通常在小时级，半小时一次的活跃证明足够。
const (
	DefaultInterval = 30 * time.Minute
	DefaultTimeout  = 60 * time.Second
	// 失败后的重试节奏（指数退避，上限 4 次）。
	maxRetries = 4
)

// Status 是单账号的保活状态。
type Status struct {
	AccountID   string    `json:"account_id"`
	Name        string    `json:"name"`
	LastOK      time.Time `json:"last_ok,omitempty"`
	LastAttempt time.Time `json:"last_attempt,omitempty"`
	LastError   string    `json:"last_error,omitempty"`
	FailStreak  int       `json:"fail_streak"`
	NextRun     time.Time `json:"next_run,omitempty"`
	Runs        int       `json:"runs"`
	// Models 是最近一次同步到的免费模型数量。
	Models int `json:"models"`
}

// Keeper 是保活调度器。
type Keeper struct {
	pool     *pool.Pool
	Interval time.Duration
	Timeout  time.Duration

	// OnDead 在账号凭据失效时回调（用于停用 + 落盘 + 告警）。
	OnDead func(acct *pool.Account, reason string)

	mu      sync.Mutex
	status  map[string]*Status
	started bool
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	// workers 记录已在跑的账号循环（实例级，避免多实例互相干扰）。
	workers sync.Map
}

// New 构造保活器。
func New(p *pool.Pool, interval, timeout time.Duration) *Keeper {
	if interval <= 0 {
		interval = DefaultInterval
	}
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	return &Keeper{pool: p, Interval: interval, Timeout: timeout, status: map[string]*Status{}}
}

// Start 启动后台调度。
//
// 每个账号一个独立 goroutine + 独立 ticker：账号增删只影响自己，
// 不会因为某个账号卡住而拖慢整池。
func (k *Keeper) Start() {
	k.mu.Lock()
	if k.started {
		k.mu.Unlock()
		return
	}
	k.started = true
	ctx, cancel := context.WithCancel(context.Background())
	k.cancel = cancel
	k.mu.Unlock()

	k.wg.Add(1)
	go k.supervise(ctx)
	log.Printf("保活已启动：间隔 %s", k.Interval)
}

// Stop 停止调度并等待退出。
func (k *Keeper) Stop() {
	k.mu.Lock()
	cancel := k.cancel
	k.started = false
	k.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	k.wg.Wait()
}

// supervise 发现新账号并按账号起后台循环。
func (k *Keeper) supervise(ctx context.Context) {
	defer k.wg.Done()
	// 发现节奏：5 秒扫一次。
	//
	// 不能等 30 秒：账号通常是运行期导入的，导入后用户会立刻打开面板
	// 看保活状态，等半分钟才出现会被当成没生效。
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()

	k.syncWorkers(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			k.syncWorkers(ctx)
		}
	}
}

func (k *Keeper) syncWorkers(ctx context.Context) {
	for _, a := range k.pool.All() {
		if _, running := k.workers.LoadOrStore(a.ID, true); running {
			continue
		}
		acct := a
		k.wg.Add(1)
		go func() {
			defer k.wg.Done()
			defer k.workers.Delete(acct.ID)
			k.loop(ctx, acct)
		}()
	}
}

// loop 是单账号的保活循环。
func (k *Keeper) loop(ctx context.Context, acct *pool.Account) {
	// 首轮立即执行：新导入的账号必须马上验一次活性，
	// 否则用户在面板上看到的是一片空白，会以为保活没生效。
	//
	// 打散只作用于「之后的周期」，避免所有账号在同一秒向 Clerk 发请求。
	spread := int(k.Interval / time.Second)
	if spread > 60 {
		spread = 60
	}
	offset := time.Duration(hashInt(acct.ID, spread+1)) * time.Second
	timer := time.NewTimer(0)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}

		// 已停用的账号不再保活：重复判死只会刷日志、白白消耗上游请求。
		if acct.Disabled() {
			k.setNext(acct.ID, time.Time{})
			return
		}

		next := k.runOnce(ctx, acct)

		// 失败时退避，成功时回到正常节奏。
		st := k.getStatus(acct.ID)
		if st != nil && st.FailStreak > 0 {
			backoff := time.Duration(1<<min(st.FailStreak, maxRetries)) * time.Minute
			if backoff > k.Interval {
				backoff = k.Interval
			}
			next = time.Now().Add(backoff)
		} else {
			// 成功时把周期抖动叠加上去，避免整池同拍。
			next = next.Add(offset)
		}
		k.setNext(acct.ID, next)

		timer.Reset(time.Until(next))
	}
}

// runOnce 对单账号执行一次保活，返回下次运行时间。
func (k *Keeper) runOnce(ctx context.Context, acct *pool.Account) time.Time {
	ctx, cancel := context.WithTimeout(ctx, k.Timeout)
	defer cancel()

	k.markAttempt(acct.ID, acct.Name)
	started := time.Now()

	// 第一步：强制换一次 JWT。这一步既是续期也是活性证明。
	acct.Session.Invalidate()
	if _, err := acct.Session.Token(ctx); err != nil {
		k.recordFailure(acct, err)
		return time.Now().Add(k.Interval)
	}

	// 第二步：同步模型目录，确认免费资格仍在。
	models, err := acct.Catalog(ctx, true)
	if err != nil {
		// 目录拉取失败不一定是凭据问题（可能是上游抖动），
		// 所以只在状态码明确指向鉴权时才判死。
		if code := capy.StatusOf(err); code == 401 || code == 403 {
			k.recordFailure(acct, err)
			return time.Now().Add(k.Interval)
		}
		k.markSoft(acct.ID, err.Error())
		return time.Now().Add(k.Interval)
	}

	k.markOK(acct.ID, len(models), time.Since(started))
	return time.Now().Add(k.Interval)
}

// recordFailure 处理凭据失效：停用账号并回调。
func (k *Keeper) recordFailure(acct *pool.Account, err error) {
	k.mu.Lock()
	st := k.status[acct.ID]
	if st == nil {
		st = &Status{AccountID: acct.ID, Name: acct.Name}
		k.status[acct.ID] = st
	}
	st.FailStreak++
	st.LastError = err.Error()
	st.LastAttempt = time.Now()
	streak := st.FailStreak
	k.mu.Unlock()

	// 连续失败 2 次才判死：单次 401 可能是上游瞬时错误，
	// 直接停用会让可用账号被误杀。
	if streak < 2 {
		log.Printf("保活：%s 第 %d 次失败（观察中）: %v", acct.Name, streak, err)
		return
	}

	acct.SetDisabled(true)
	log.Printf("保活：%s 凭据失效，已自动停用: %v", acct.Name, err)
	if k.OnDead != nil {
		k.OnDead(acct, err.Error())
	}
}

// ---------------------------------------------------------------- 状态

func (k *Keeper) getStatus(id string) *Status {
	k.mu.Lock()
	defer k.mu.Unlock()
	if st, ok := k.status[id]; ok {
		cp := *st
		return &cp
	}
	return nil
}

func (k *Keeper) markAttempt(id, name string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	st := k.status[id]
	if st == nil {
		st = &Status{AccountID: id, Name: name}
		k.status[id] = st
	}
	st.LastAttempt = time.Now()
	st.Runs++
}

func (k *Keeper) markOK(id string, models int, took time.Duration) {
	k.mu.Lock()
	defer k.mu.Unlock()
	st := k.status[id]
	if st == nil {
		st = &Status{AccountID: id}
		k.status[id] = st
	}
	st.LastOK = time.Now()
	st.LastError = ""
	st.FailStreak = 0
	st.Models = models
}

func (k *Keeper) markSoft(id, msg string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	st := k.status[id]
	if st == nil {
		st = &Status{AccountID: id}
		k.status[id] = st
	}
	st.LastError = msg
}

func (k *Keeper) setNext(id string, t time.Time) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if st, ok := k.status[id]; ok {
		st.NextRun = t
	}
}

// Statuses 返回全部账号的保活状态。
func (k *Keeper) Statuses() []Status {
	k.mu.Lock()
	defer k.mu.Unlock()
	out := make([]Status, 0, len(k.status))
	for _, st := range k.status {
		out = append(out, *st)
	}
	return out
}

// TriggerNow 立即对某账号执行一次保活（面板「立即续期」用）。
func (k *Keeper) TriggerNow(ctx context.Context, acct *pool.Account) error {
	ctx, cancel := context.WithTimeout(ctx, k.Timeout)
	defer cancel()
	k.markAttempt(acct.ID, acct.Name)
	acct.Session.Invalidate()
	if _, err := acct.Session.Token(ctx); err != nil {
		k.recordFailure(acct, err)
		return err
	}
	models, err := acct.Catalog(ctx, true)
	if err != nil {
		k.markSoft(acct.ID, err.Error())
		return err
	}
	k.markOK(acct.ID, len(models), 0)
	return nil
}

// ---------------------------------------------------------------- 工具

func hashInt(s string, mod int) int {
	if mod <= 0 {
		return 0
	}
	var h uint64 = 1469598103934665603
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= 1099511628211
	}
	return int(h % uint64(mod))
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

var _ = fmt.Sprintf
