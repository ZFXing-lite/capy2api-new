package pool

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/ZFXing-lite/capy2api/internal/capy"
)

func newAcct(id string) *Account {
	return &Account{
		ID: id, Name: id, Org: "org",
		Session:   capy.NewSession(capy.NewTransport("http://127.0.0.1:1", "http://127.0.0.1:1", ""), "c", "", ""),
		CreatedAt: time.Now(),
	}
}

func TestPoolEmpty(t *testing.T) {
	p := New(2)
	if _, err := p.Pick(); !errors.Is(err, ErrNoAccount) {
		t.Fatalf("err=%v", err)
	}
	if _, err := p.Models(context.Background(), false); !errors.Is(err, ErrNoAccount) {
		t.Fatalf("err=%v", err)
	}
}

func TestPoolConcurrencyGate(t *testing.T) {
	p := New(1)
	a := newAcct("a1")
	p.Add(a)

	got, err := p.Pick()
	if err != nil || got.ID != "a1" {
		t.Fatalf("got=%v err=%v", got, err)
	}
	// 并发已满：不该再选中同一个账号
	if _, err := p.Pick(); !errors.Is(err, ErrAllCooling) {
		t.Fatalf("并发满时应拒绝，err=%v", err)
	}
	a.Release(nil, time.Second)
	got2, err := p.Pick()
	if err != nil || got2.ID != "a1" {
		t.Fatalf("释放后应可选: %v", err)
	}
}

func TestPoolRoundRobin(t *testing.T) {
	p := New(4)
	p.Add(newAcct("a1"))
	p.Add(newAcct("a2"))
	p.Add(newAcct("a3"))

	seen := map[string]int{}
	for i := 0; i < 6; i++ {
		a, err := p.Pick()
		if err != nil {
			t.Fatalf("err=%v", err)
		}
		seen[a.ID]++
		a.Release(nil, time.Millisecond)
	}
	if len(seen) != 3 {
		t.Fatalf("轮询没覆盖全部账号: %v", seen)
	}
	for id, n := range seen {
		if n != 2 {
			t.Fatalf("%s 被选中 %d 次，应为 2", id, n)
		}
	}
}

func TestReleaseFailureSemantics(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		wantDis  bool
		wantCool bool
	}{
		{"成功", nil, false, false},
		{"401 停用", &capy.Error{Status: 401}, true, false},
		{"403 停用", &capy.Error{Status: 403}, true, false},
		{"429 冷却", &capy.Error{Status: 429}, false, true},
		{"500 只计数", &capy.Error{Status: 500}, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := newAcct("x")
			a.Acquire()
			a.Release(c.err, time.Second)
			m := a.Stats()
			if m.Disabled != c.wantDis {
				t.Fatalf("disabled=%v want %v", m.Disabled, c.wantDis)
			}
			if (m.CooldownSec > 0) != c.wantCool {
				t.Fatalf("cooldown=%d want %v", m.CooldownSec, c.wantCool)
			}
			if m.Inflight != 0 {
				t.Fatalf("槽位未归还: %d", m.Inflight)
			}
		})
	}
}

func TestDisabledAccountSkipped(t *testing.T) {
	p := New(2)
	a := newAcct("a1")
	p.Add(a)
	a.SetDisabled(true)
	if _, err := p.Pick(); !errors.Is(err, ErrAllCooling) {
		t.Fatalf("停用账号不该被选中: %v", err)
	}
	a.SetDisabled(false)
	if _, err := p.Pick(); err != nil {
		t.Fatalf("重新启用后应可选: %v", err)
	}
}

func TestCooldownExpiry(t *testing.T) {
	a := newAcct("x")
	a.Cooldown(20 * time.Millisecond)
	if a.Available(time.Now(), 2) {
		t.Fatal("冷却中不该可用")
	}
	if m := a.Stats(); m.CooldownSec != 0 {
		// 20ms 会被截断成 0 秒，这里只验证不 panic
		_ = m
	}
	time.Sleep(30 * time.Millisecond)
	if !a.Available(time.Now(), 2) {
		t.Fatal("冷却结束后应可用")
	}
}

func TestSnapshot(t *testing.T) {
	p := New(2)
	p.Add(newAcct("a1"))
	a2 := newAcct("a2")
	a2.SetDisabled(true)
	p.Add(a2)
	s := p.Snapshot()
	if s["total"] != 2 {
		t.Fatalf("total=%v", s["total"])
	}
	if s["disabled"] != 1 {
		t.Fatalf("disabled=%v", s["disabled"])
	}
	if s["healthy"] != 1 {
		t.Fatalf("healthy=%v", s["healthy"])
	}
}

func TestAddReplacesSameID(t *testing.T) {
	p := New(2)
	a1 := newAcct("dup")
	a1.Name = "first"
	p.Add(a1)
	a2 := newAcct("dup")
	a2.Name = "second"
	p.Add(a2)
	if p.Len() != 1 {
		t.Fatalf("同 id 应替换而非追加: %d", p.Len())
	}
	if p.Get("dup").Name != "second" {
		t.Fatal("未替换")
	}
}

func TestRemove(t *testing.T) {
	p := New(2)
	p.Add(newAcct("a1"))
	if !p.Remove("a1") {
		t.Fatal("删除失败")
	}
	if p.Remove("a1") {
		t.Fatal("重复删除应返回 false")
	}
	if p.Len() != 0 {
		t.Fatal("仍残留")
	}
}

func TestConcurrentPickRelease(t *testing.T) {
	p := New(2)
	for i := 0; i < 3; i++ {
		p.Add(newAcct(string(rune('a' + i))))
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	maxInflight := map[string]int{}
	for i := 0; i < 60; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a, err := p.Pick()
			if err != nil {
				return
			}
			mu.Lock()
			if m := a.Stats().Inflight; m > maxInflight[a.ID] {
				maxInflight[a.ID] = m
			}
			mu.Unlock()
			time.Sleep(time.Millisecond)
			a.Release(nil, time.Millisecond)
		}()
	}
	wg.Wait()
	for id, n := range maxInflight {
		if n > 2 {
			t.Fatalf("%s 并发越界: %d > 2", id, n)
		}
	}
	if s := p.Snapshot(); s["inflight"] != 0 {
		t.Fatalf("泄漏槽位: %v", s["inflight"])
	}
}
