package fingerprint

import (
	"strings"
	"testing"
)

func TestDeterministic(t *testing.T) {
	// 同一账号必须永远得到同一套指纹，否则每次请求都「换脸」，
	// 比固定指纹更容易被判定异常。
	a := For("acct_abc123")
	b := For("acct_abc123")
	if a != b {
		t.Fatal("同一账号两次派生结果不一致")
	}
}

func TestDistinct(t *testing.T) {
	// 不同账号必须解耦。这里只要求「不完全相同」且 client-id 唯一，
	// 因为候选池有限，某些维度重合是正常且可接受的。
	a := For("acct_aaa")
	b := For("acct_bbb")
	if a == b {
		t.Fatal("不同账号派生出了完全相同的指纹")
	}
	if a.ClientID == b.ClientID {
		t.Fatal("client-id 冲突")
	}
}

func TestClientIDUniqueAcrossMany(t *testing.T) {
	seen := map[string]string{}
	for i := 0; i < 500; i++ {
		id := "acct_" + strings.Repeat("x", i%7) + string(rune('a'+i%26)) + itoa(i)
		p := For(id)
		if prev, ok := seen[p.ClientID]; ok && prev != id {
			t.Fatalf("client-id 碰撞: %s 与 %s 都是 %s", prev, id, p.ClientID)
		}
		seen[p.ClientID] = id
	}
}

func TestInternalConsistency(t *testing.T) {
	// 每个画像内部必须自洽：UA 里的操作系统要和 sec-ch-ua-platform 一致。
	cases := map[string]string{
		"Macintosh": `"macOS"`,
		"Windows":   `"Windows"`,
		"X11":       `"Linux"`,
	}
	for i := 0; i < 200; i++ {
		p := For("acct_" + itoa(i))
		ok := false
		for uaKey, plat := range cases {
			if strings.Contains(p.UserAgent, uaKey) && p.UAPlatform == plat {
				ok = true
			}
		}
		if !ok {
			t.Fatalf("UA 与 platform 矛盾: ua=%q platform=%q", p.UserAgent, p.UAPlatform)
		}
	}
}

func TestTimezoneLocaleConsistency(t *testing.T) {
	// 时区要与语言匹配，避免「UTC-8 却说 zh-CN」这种机器特征。
	for i := 0; i < 200; i++ {
		p := For("acct_" + itoa(i))
		switch p.Timezone {
		case "zh_CN":
			t.Fatal("不应出现未定义的时区")
		case "Asia/Tokyo":
			if !strings.HasPrefix(p.AcceptLanguage, "ja") {
				t.Fatalf("东京时区但语言是 %q", p.AcceptLanguage)
			}
		case "Europe/Berlin":
			if !strings.HasPrefix(p.AcceptLanguage, "de") {
				t.Fatalf("柏林时区但语言是 %q", p.AcceptLanguage)
			}
		}
		if p.Timezone == "" || p.Locale == "" || p.AcceptLanguage == "" {
			t.Fatal("字段为空")
		}
	}
}

func TestHeadersCompleteness(t *testing.T) {
	p := For("acct_test")
	h := p.Headers()
	// 合法 Chrome 客户端会发这些；缺了反而显眼。
	required := []string{
		"user-agent", "accept-language", "sec-ch-ua", "sec-ch-ua-mobile",
		"sec-ch-ua-platform", "x-capy-client-id", "x-capy-client-timezone",
	}
	for _, k := range required {
		if v, ok := h[k]; !ok || v == "" {
			t.Fatalf("缺少请求头 %q", k)
		}
	}
	// 不能出现空的占位值
	for k, v := range h {
		if strings.TrimSpace(v) == "" {
			t.Fatalf("请求头 %q 为空值", k)
		}
	}
}

func TestUserAgentLooksReal(t *testing.T) {
	for i := 0; i < 50; i++ {
		p := For("acct_" + itoa(i))
		if !strings.HasPrefix(p.UserAgent, "Mozilla/5.0 (") {
			t.Fatalf("UA 不像真浏览器: %q", p.UserAgent)
		}
		if !strings.Contains(p.UserAgent, "Chrome/") {
			t.Fatalf("UA 缺少 Chrome 版本: %q", p.UserAgent)
		}
		if strings.Contains(p.UserAgent, "HeadlessChrome") {
			t.Fatalf("UA 暴露了自动化特征: %q", p.UserAgent)
		}
	}
}

func TestSimilarity(t *testing.T) {
	a := For("acct_a")
	if s := a.Similarity(a); s != 1.0 {
		t.Fatalf("自身相似度应为 1，实际 %v", s)
	}
	// 任意两个不同账号的相似度不应是 1
	b := For("acct_b")
	if s := b.Similarity(a); s >= 1.0 {
		t.Fatalf("不同账号相似度为 %v", s)
	}
}

func TestDistribution(t *testing.T) {
	// 候选池要足够分散：200 个账号里不应出现某一维度占绝对多数。
	ua := map[string]int{}
	tz := map[string]int{}
	for i := 0; i < 200; i++ {
		p := For("acct_dist_" + itoa(i))
		ua[p.UserAgent]++
		tz[p.Timezone]++
	}
	if len(ua) < 3 {
		t.Fatalf("UA 种类过少: %d", len(ua))
	}
	if len(tz) < 4 {
		t.Fatalf("时区种类过少: %d", len(tz))
	}
	for k, n := range tz {
		if n > 120 {
			t.Fatalf("时区 %s 占比过高: %d/200", k, n)
		}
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

// TestSlotBijection 锁定「独占槽位 → 唯一指纹」这条不变量。
//
// 这是防关联的地基：如果两个槽位产出相同指纹，服务端分配得再小心
// 也没用，上游照样把两个账号判成同一台设备。
// 历史教训：算术估算的空间大小（38976）与 decode 的实际可达集合
// （24550）不一致，且散布函数不是双射，两者叠加制造了上万次碰撞。
func TestSlotBijection(t *testing.T) {
	total := SpaceSize()
	if total <= 0 {
		t.Fatal("空间容量为 0")
	}
	seen := make(map[string]int, total)
	for i := 0; i < total; i++ {
		p := ForSlot("probe", int64(i))
		key := p.UserAgent + "|" + p.Timezone + "|" + p.AcceptLanguage + "|" + p.Screen + "|" + p.ColorScheme
		if prev, ok := seen[key]; ok {
			t.Fatalf("槽位 %d 与 %d 产出相同指纹组合", prev, i)
		}
		seen[key] = i
	}
	if len(seen) != total {
		t.Fatalf("唯一组合 %d != 空间容量 %d", len(seen), total)
	}
}

// TestNoFullCollisionAcrossManyAccounts 验证真实规模下无碰撞。
func TestNoFullCollisionAcrossManyAccounts(t *testing.T) {
	const n = 500
	profs := make([]Profile, 0, n)
	for i := 0; i < n; i++ {
		profs = append(profs, ForSlot("acct_test", int64(i)))
	}
	for i := 0; i < n; i++ {
		for j := i + 1; j < n; j++ {
			if profs[i].Similarity(profs[j]) >= 1.0 {
				t.Fatalf("槽位 %d 与 %d 指纹完全相同", i, j)
			}
		}
	}
}

// TestSlotSpread 验证相邻槽位不在同一片区域。
//
// 线性分配会让相邻账号只差一个维度（实测 n=10 平均相似度 0.71），
// 必须打散。
func TestSlotSpread(t *testing.T) {
	const n = 50
	profs := make([]Profile, 0, n)
	for i := 0; i < n; i++ {
		profs = append(profs, ForSlot("acct", int64(i)))
	}
	var sum float64
	var pairs int
	for i := 0; i < n; i++ {
		for j := i + 1; j < n; j++ {
			sum += profs[i].Similarity(profs[j])
			pairs++
		}
	}
	avg := sum / float64(pairs)
	if avg > 0.35 {
		t.Fatalf("平均相似度 %.3f 过高，槽位散布失效", avg)
	}
}

// TestRiskLevels 验证风险分级阈值。
func TestRiskLevels(t *testing.T) {
	cases := map[float64]string{
		0.0: "low", 0.2: "low", 0.39: "low",
		0.4: "medium", 0.59: "medium",
		// 0.6 = 5 维里重合 3 维，已经足够让上游把两条流量并到一起，
		// 所以阈值定为「>=0.6 即高危」。
		0.6: "high", 1.0: "high",
	}
	for sim, want := range cases {
		if got := Risk(sim); got != want {
			t.Fatalf("Risk(%.2f)=%q want %q", sim, got, want)
		}
	}
}
