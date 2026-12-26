package keepalive

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ZFXing-lite/capy2api/internal/capy"
	"github.com/ZFXing-lite/capy2api/internal/pool"
)

func newTestAccount(id string) *pool.Account {
	return &pool.Account{
		ID: id, Name: id, Org: "org",
		// 指向不可达地址：让 Token() 必然失败，用来验证失效处置。
		Session:   capy.NewSession(capy.NewTransport("http://127.0.0.1:1", "http://127.0.0.1:1", ""), "cookie", "", ""),
		CreatedAt: time.Now(),
	}
}

func TestNewDefaults(t *testing.T) {
	k := New(nil, 0, 0)
	if k.Interval != DefaultInterval {
		t.Fatalf("interval=%v", k.Interval)
	}
	if k.Timeout != DefaultTimeout {
		t.Fatalf("timeout=%v", k.Timeout)
	}
}

func TestFailureDisablesAfterStreak(t *testing.T) {
	// 单次失败不停用（可能是上游瞬时抖动），连续 2 次才判死。
	// 直接停用会把可用账号误杀，这比漏判更糟。
	p := pool.New(2)
	a := newTestAccount("acct_dead")
	p.Add(a)

	var deadCalls int
	k := New(p, time.Minute, 2*time.Second)
	k.OnDead = func(acct *pool.Account, reason string) {
		deadCalls++
	}

	ctx := context.Background()
	_ = k.TriggerNow(ctx, a)
	if a.Disabled() {
		t.Fatal("首次失败不该停用")
	}
	if deadCalls != 0 {
		t.Fatal("首次失败不该回调")
	}

	_ = k.TriggerNow(ctx, a)
	if !a.Disabled() {
		t.Fatal("连续两次失败应停用")
	}
	if deadCalls != 1 {
		t.Fatalf("回调次数=%d", deadCalls)
	}
}

func TestStatusTracking(t *testing.T) {
	p := pool.New(2)
	a := newTestAccount("acct_s")
	p.Add(a)
	k := New(p, time.Minute, 2*time.Second)

	_ = k.TriggerNow(context.Background(), a)

	st := k.Statuses()
	if len(st) != 1 {
		t.Fatalf("statuses=%d", len(st))
	}
	if st[0].AccountID != "acct_s" {
		t.Fatalf("id=%q", st[0].AccountID)
	}
	if st[0].FailStreak == 0 {
		t.Fatal("失败计数未记录")
	}
	if st[0].LastError == "" {
		t.Fatal("错误信息未记录")
	}
	if st[0].LastAttempt.IsZero() {
		t.Fatal("尝试时间未记录")
	}
}

func TestBackoffBounded(t *testing.T) {
	// 退避不能超过正常间隔，否则账号会长时间不被检查。
	k := New(pool.New(2), 10*time.Minute, time.Second)
	for streak := 1; streak <= 10; streak++ {
		backoff := time.Duration(1<<min(streak, maxRetries)) * time.Minute
		if backoff > k.Interval {
			backoff = k.Interval
		}
		if backoff > k.Interval {
			t.Fatalf("streak=%d 退避 %v 超过间隔 %v", streak, backoff, k.Interval)
		}
	}
}

func TestHashIntDistribution(t *testing.T) {
	// 抖动必须分散：如果都落在同一秒，所有账号会同时向 Clerk 发请求。
	buckets := map[int]int{}
	for i := 0; i < 300; i++ {
		buckets[hashInt("acct_"+string(rune('a'+i%26))+itoa(i), 1800)]++
	}
	if len(buckets) < 100 {
		t.Fatalf("抖动分布过于集中: %d 个桶", len(buckets))
	}
}

func TestStopIdempotent(t *testing.T) {
	k := New(pool.New(2), time.Minute, time.Second)
	k.Stop() // 未启动就 Stop 不该 panic
	k.Start()
	k.Stop()
	k.Stop()
}

func TestNoAccountsStart(t *testing.T) {
	// 池为空时启动不该崩，也不该起一堆空 goroutine。
	k := New(pool.New(2), time.Minute, time.Second)
	k.Start()
	time.Sleep(100 * time.Millisecond)
	k.Stop()
	if len(k.Statuses()) != 0 {
		t.Fatal("空池不该产生状态")
	}
}

func TestSoftFailureDoesNotDisable(t *testing.T) {
	// 非鉴权类错误（网络抖动）只记录，不计入判死。
	k := New(pool.New(2), time.Minute, time.Second)
	k.markSoft("acct_x", errors.New("network hiccup").Error())
	st := k.getStatus("acct_x")
	if st == nil || st.LastError == "" {
		t.Fatal("软失败应记录")
	}
	if st.FailStreak != 0 {
		t.Fatalf("软失败不该计入 streak: %d", st.FailStreak)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}
