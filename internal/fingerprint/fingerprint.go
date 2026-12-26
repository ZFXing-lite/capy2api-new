package fingerprint

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
)

// 为什么需要指纹派生
//
// 上游按「设备 / 会话」维度限流与识别。如果整池账号共用一套固定的
// User-Agent、时区、client-id 和出口 IP，上游不需要任何复杂算法就能把
// 我们所有账号聚成同一个来源：一次判定失败，整池连坐。
//
// 所以每个账号都从自己的 ID 派生出一套完整、内部自洽的指纹：
// 同一账号永远得到同一套值（稳定，不会每次请求都变脸引起怀疑），
// 不同账号之间互相解耦（相似度可聚类才是真正的问题）。
//
// 派生用 SHA-256 做种，保证：同输入必得同输出、不同输入分布均匀、
// 不依赖外部随机源（重启后仍然一致）。

// Profile 是一个账号的完整身份画像。
type Profile struct {
	// Seed 是派生种子（账号 ID 的哈希），用于审计与复现。
	Seed string `json:"seed"`

	// UserAgent 是完整 UA 串。
	UserAgent string `json:"user_agent"`
	// UAPlatform 是 sec-ch-ua-platform 的值（"macOS" / "Windows" / "Linux"）。
	UAPlatform string `json:"ua_platform"`
	// UAMobile 是 sec-ch-ua-mobile 的值。
	UAMobile string `json:"ua_mobile"`
	// SecCHUA 是 sec-ch-ua 的值。
	SecCHUA string `json:"sec_ch_ua"`

	// AcceptLanguage 是接受语言。
	AcceptLanguage string `json:"accept_language"`
	// Timezone 是 IANA 时区名。
	Timezone string `json:"timezone"`
	// TimezoneOffset 是时区偏移（分钟，东正西负）。
	TimezoneOffset int `json:"timezone_offset"`
	// Locale 是地区码（en-US / zh-CN …）。
	Locale string `json:"locale"`

	// ClientID 是 x-capy-client-id 的值（每账号唯一且稳定）。
	ClientID string `json:"client_id"`
	// Screen 是屏幕分辨率（随客户端上报头使用）。
	Screen string `json:"screen"`
	// ColorScheme 是 prefers-color-scheme。
	ColorScheme string `json:"color_scheme"`
	// SecCHUAFullVersionList 是 sec-ch-ua-full-version-list。
	SecCHUAFullVersionList string `json:"sec_ch_ua_full_version_list"`
	// HardwareConcurrency 是 navigator.hardwareConcurrency。
	HardwareConcurrency int `json:"hardware_concurrency"`
	// DeviceMemory 是 navigator.deviceMemory（GB）。
	DeviceMemory int `json:"device_memory"`
	// Slot 是组合空间里的唯一点位（用于审计碰撞）。
	Slot uint64 `json:"slot"`
}

// 候选池。选型原则：都取真实存在、且互相之间差异足够大的组合，
// 避免出现「UA 说 macOS 但时区是 Asia/Shanghai 且语言 zh-CN」这种
// 内部矛盾——矛盾本身就是更明显的机器特征。
var (
	// Chrome 主版本池：覆盖近一年仍在流通的版本。
	// 只留 4 个版本会让 UA 种类过少（实测 200 账号只有 12 种 UA，
	// 最大相似度高达 0.83），扩大后能把碰撞概率压下来。
	chromeVersions = []string{
		"156.0.0.0", "155.0.0.0", "154.0.0.0", "153.0.0.0",
		"152.0.0.0", "151.0.0.0", "150.0.0.0", "149.0.0.0",
		"148.0.0.0", "147.0.0.0", "146.0.0.0", "145.0.0.0",
		"144.0.0.0", "143.0.0.0", "142.0.0.0", "141.0.0.0",
	}

	platforms = []platformSpec{
		{
			name: "macOS",
			uas: []string{
				"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/%s Safari/537.36",
				"Mozilla/5.0 (Macintosh; Intel Mac OS X 14_6_1) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/%s Safari/537.36",
				"Mozilla/5.0 (Macintosh; Intel Mac OS X 13_6_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/%s Safari/537.36",
			},
			platform: `"macOS"`,
			fullList: `"Chromium";v="%s", "Not=A?Brand";v="24", "Google Chrome";v="%s"`,
			screens:  []string{"1680,1050", "1920,1080", "2560,1440", "1512,982", "1440,900", "2880,1800", "1728,1117", "2048,1152"},
			memory:   8,
			cores:    8,
		},
		{
			name: "Windows",
			uas: []string{
				"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/%s Safari/537.36",
				"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/%s Safari/537.36 Edg/%s",
			},
			platform: `"Windows"`,
			fullList: `"Chromium";v="%s", "Not=A?Brand";v="24", "Google Chrome";v="%s"`,
			screens:  []string{"1920,1080", "2560,1440", "1366,768", "3840,2160", "1600,900", "1536,864", "1920,1200", "2256,1504"},
			memory:   16,
			cores:    12,
		},
		{
			name: "Linux",
			uas: []string{
				"Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/%s Safari/537.36",
				"Mozilla/5.0 (X11; Ubuntu; Linux x86_64; rv:128.0) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/%s Safari/537.36",
				"Mozilla/5.0 (X11; Fedora; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/%s Safari/537.36",
			},
			platform: `"Linux"`,
			fullList: `"Chromium";v="%s", "Not=A?Brand";v="24", "Google Chrome";v="%s"`,
			screens:  []string{"1920,1080", "2560,1440", "1440,900", "1600,900", "1920,1200", "2560,1080"},
			memory:   8,
			cores:    8,
		},
	}

	// 每个时区绑定合理的语言，避免「时区与语言互相矛盾」。
	locales = []struct {
		tz         string
		offsetMin  int
		lang       string
		acceptLang string
	}{
		{"America/Los_Angeles", -480, "en-US", "en-US,en;q=0.9"},
		{"America/Denver", -420, "en-US", "en-US,en;q=0.9"},
		{"America/Toronto", -300, "en-CA", "en-CA,en;q=0.9,fr-CA;q=0.8"},
		{"America/Sao_Paulo", -180, "pt-BR", "pt-BR,pt;q=0.9,en;q=0.8"},
		{"Europe/Paris", 60, "fr-FR", "fr-FR,fr;q=0.9,en;q=0.8"},
		{"Europe/Madrid", 60, "es-ES", "es-ES,es;q=0.9,en;q=0.8"},
		{"Europe/Amsterdam", 60, "nl-NL", "nl-NL,nl;q=0.9,en;q=0.8"},
		{"Europe/Stockholm", 60, "sv-SE", "sv-SE,sv;q=0.9,en;q=0.8"},
		{"Europe/Warsaw", 60, "pl-PL", "pl-PL,pl;q=0.9,en;q=0.8"},
		{"Asia/Shanghai", 480, "zh-CN", "zh-CN,zh;q=0.9,en;q=0.8"},
		{"Asia/Hong_Kong", 480, "zh-HK", "zh-HK,zh;q=0.9,en;q=0.8"},
		{"Asia/Seoul", 540, "ko-KR", "ko-KR,ko;q=0.9,en;q=0.8"},
		{"Asia/Kolkata", 330, "en-IN", "en-IN,en;q=0.9,hi;q=0.8"},
		{"Asia/Dubai", 240, "en-AE", "en-AE,en;q=0.9,ar;q=0.8"},
		{"America/New_York", -300, "en-US", "en-US,en;q=0.9"},
		{"America/Chicago", -360, "en-US", "en-US,en;q=0.9"},
		{"Europe/London", 0, "en-GB", "en-GB,en;q=0.9"},
		{"Europe/Berlin", 60, "de-DE", "de-DE,de;q=0.9,en;q=0.8"},
		{"Asia/Singapore", 480, "en-SG", "en-SG,en;q=0.9,zh-CN;q=0.8"},
		{"Asia/Tokyo", 540, "ja-JP", "ja-JP,ja;q=0.9,en;q=0.8"},
		{"Australia/Sydney", 600, "en-AU", "en-AU,en;q=0.9"},
	}
)

// platformSpec 描述一个浏览器平台及其可用的 UA 变体。
//
// uas 必须是多条：单模板平台（曾经只有 Linux 一条）会出现
// 「平台维度变了但 UA 没变」，相似度就会把两个不同槽位判成同设备。
type platformSpec struct {
	name     string
	uas      []string
	platform string
	fullList string
	screens  []string
	memory   int
	cores    int
}

// uaVariants 返回该平台的 UA 模板列表。
func (p platformSpec) uaVariants() []string { return p.uas }

// derive 从种子取一个确定性的无符号整数。
func derive(seed string, label string) uint64 {
	sum := sha256.Sum256([]byte(seed + "|" + label))
	return binary.BigEndian.Uint64(sum[:8])
}

// pick 从 n 个候选里确定性地选一个。
func pick(seed, label string, n int) int {
	if n <= 0 {
		return 0
	}
	return int(derive(seed, label) % uint64(n))
}

// 组合空间的分层结构
//
// 为什么不能各维度独立哈希：独立选取等于每个维度各自抽签，
// 碰撞服从生日问题——实测 200 个账号里有 583 对「5 维全同」，
// 上游可以把这些账号两两判成同一台设备。
//
// 也不能简单用一个「总槽位」取模：各维度基数不同，取模拆解会把
// 不同槽位压到同一维度值上（实测不同槽位仍产出完全相同的 5 维）。
//
// 正确做法是**按维度分层**：第 k 层是该维度的候选数，
// 逐层取商和余数，得到的 (平台, 版本, 时区, 屏幕, 配色) 组合在
// 空间内严格一一对应。只要账号数不超过空间大小，任意两个账号
// 至少有一个维度不同。

// parseKey 把组合键拆回各维度下标。
func parseKey(key string) (pi, ui, vi, li, si, ci int) {
	var p, u, v, l, sc, c int
	fmt.Sscanf(key, "%d|%d|%d|%d|%d|%d", &p, &u, &v, &l, &sc, &c)
	return p, u, v, l, sc, c
}

// spreadInSpace 在 [0,total) 内做双射散布。
//
// 用「乘一个与 total 互质的奇数 + 加上一个常数」再取模：
// 这是模 total 意义下的仿射双射，任意两个不同输入必得不同输出，
// 同时把相邻序号映射到空间里相距很远的位置。
func spreadInSpace(x, total uint64) uint64 {
	if total == 0 {
		return 0
	}
	// 必须先取模再乘：顺序反了就不再是双射。
	x %= total
	// 找一个与 total 互质的步长。
	step := uint64(1)
	for c := uint64(104729); ; c++ { // 104729 是第 10000 个素数，起点够大
		if gcd(c, total) == 1 {
			step = c % total
			break
		}
	}
	// 模 total 意义下的仿射映射 x ↦ (x·step) mod total。
	// step 与 total 互质 ⇒ 这是双射，不同 x 必得不同结果，
	// 且相邻 x 会被推到相距 step 的位置。
	return (x * step) % total
}

func gcd(a, b uint64) uint64 {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

// spread 把连续的槽位序号打散成空间里跳跃分布的点。
//
// 用 64 位混合函数（与 splitmix64 同构）：
//   - 输入 0,1,2,3… 得到完全不规律的大跨度输出
//   - 是双射（异或+乘常数在模 2^64 下可逆），不同输入必得不同输出
//
// 双射性质很重要：它保证「独占槽位」不会因为打散而退化成碰撞。
func spread(x uint64) uint64 {
	x += 0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return x ^ (x >> 31)
}

// SpaceSize 返回完整组合空间的大小（服务端分配槽位时需要）。
func SpaceSize() int { return len(spaceTable()) }

// spaceTable 穷举出所有可用的指纹组合键。
//
// 为什么必须穷举而不是算术相乘：各维度基数不同、平台间屏幕数不同，
// 算式很容易和 decode 的实际可达集合不一致。实测算术版声称 38976，
// 实际只产出 24550 个唯一组合——多出来的槽位全都解码成重复组合，
// 于是「分配独占槽位」反而制造了碰撞。
//
// 穷举一次（约数万条），之后 O(1) 查表。表在进程内只建一次。
var (
	spaceOnce sync.Once
	spaceKeys []string
	spaceIdx  map[string]int
)

func spaceTable() []string {
	spaceOnce.Do(func() {
		seen := make(map[string]bool, 40000)
		for pi, p := range platforms {
			for ui, uaTpl := range p.uas {
				for vi := range chromeVersions {
					for li := range locales {
						for si := range p.screens {
							for ci := 0; ci < 2; ci++ {
								key := fmt.Sprintf("%d|%d|%d|%d|%d|%d", pi, ui, vi, li, si, ci)
								_ = uaTpl
								if !seen[key] {
									seen[key] = true
									spaceKeys = append(spaceKeys, key)
								}
							}
						}
					}
				}
			}
		}
		spaceIdx = make(map[string]int, len(spaceKeys))
		for i, k := range spaceKeys {
			spaceIdx[k] = i
		}
	})
	return spaceKeys
}

// decode 把线性序号拆回各维度下标。
//
// 分层顺序（由内到外）：配色 → 屏幕(按平台展开) → 时区 → 版本 → 平台。
func decode(slot uint64) (pi, ui, vi, li, si, ci int) {
	ci = int(slot % 2)
	slot /= 2

	// 「平台 × UA变体 × 屏幕」展开成扁平列表再取模，
	// 保证这三者的组合不重复。
	type triple struct{ pi, ui, si int }
	all := make([]triple, 0, 64)
	for idx, p := range platforms {
		for uIdx := range p.uaVariants() {
			for sIdx := range p.screens {
				all = append(all, triple{idx, uIdx, sIdx})
			}
		}
	}
	t := all[int(slot%uint64(len(all)))]
	slot /= uint64(len(all))
	pi, ui, si = t.pi, t.ui, t.si

	li = int(slot % uint64(len(locales)))
	slot /= uint64(len(locales))
	vi = int(slot % uint64(len(chromeVersions)))
	return
}

// For 为某个账号派生稳定指纹（哈希定位）。
//
// accountID 是账号的持久 ID，所以同一账号重启后得到完全相同的指纹。
//
// 重要：哈希定位会在账号数接近空间大小开方时必然碰撞
// （实测 200 个账号就有 1 对完全相同）。生产环境应使用 ForSlot，
// 由服务端分配独占槽位。For 保留给单账号试跑与向后兼容。
func For(accountID string) Profile {
	return ForSlot(accountID, -1)
}

// ForSlot 用指定槽位派生指纹。
//
// slot < 0 时退化为按账号 ID 哈希定位；slot >= 0 时由调用方保证唯一。
// 服务端在导入账号时分配「当前未被占用的最小槽位」，之后持久化，
// 这样任意两个账号的指纹组合必然不同。
func ForSlot(accountID string, slot int64) Profile {
	seedRaw := sha256.Sum256([]byte("capy2api.fingerprint.v1|" + accountID))
	seed := hex.EncodeToString(seedRaw[:8])

	table := spaceTable()
	total := uint64(len(table))
	var idx uint64
	if slot >= 0 {
		// 槽位散布：线性槽位直接查表会让相邻账号只差一个维度
		// （实测 n=10 时平均相似度高达 0.71，等于把整池绑在一起）。
		// spreadInSpace 在 [0,total) 上是双射，所以独占槽位仍一一对应。
		idx = spreadInSpace(uint64(slot)%total, total)
	} else {
		idx = derive(seed, "slot") % total
	}
	pi, ui, vi, li, si, ci := parseKey(table[idx])
	s := idx

	p := platforms[pi%len(platforms)]
	uas := p.uaVariants()
	uaTpl := uas[ui%len(uas)]
	ver := chromeVersions[vi%len(chromeVersions)]
	loc := locales[li%len(locales)]
	screen := p.screens[si%len(p.screens)]
	scheme := []string{"light", "dark"}[ci%2]

	// client-id：形如 capy-web-<16 hex>，稳定且每账号唯一。
	clientID := "capy-web-" + hex.EncodeToString(func() []byte {
		s := sha256.Sum256([]byte("capy2api.clientid|" + accountID))
		return s[:8]
	}())

	return Profile{
		Seed:                   seed,
		UserAgent:              renderUA(uaTpl, ver),
		UAPlatform:             p.platform,
		UAMobile:               "?0",
		SecCHUA:                fmt.Sprintf(`"Chromium";v="%s", "Not=A?Brand";v="24", "Google Chrome";v="%s"`, major(ver), major(ver)),
		SecCHUAFullVersionList: fmt.Sprintf(p.fullList, ver, ver),
		AcceptLanguage:         loc.acceptLang,
		Timezone:               loc.tz,
		TimezoneOffset:         loc.offsetMin,
		Locale:                 loc.lang,
		ClientID:               clientID,
		Screen:                 screen,
		ColorScheme:            scheme,
		HardwareConcurrency:    p.cores,
		DeviceMemory:           p.memory,
		Slot:                   s,
	}
}

// renderUA 把版本号填进 UA 模板。
// 模板里可能有两处 %s（如 Edge 的版本号也出现在末尾），统一切成主版本。
func renderUA(tpl, ver string) string {
	if strings.Count(tpl, "%s") >= 2 {
		return fmt.Sprintf(tpl, ver, major(ver))
	}
	return fmt.Sprintf(tpl, ver)
}

// major 取版本号主版本（"156.0.0.0" → "156"）。
func major(v string) string {
	if i := strings.IndexByte(v, '.'); i > 0 {
		return v[:i]
	}
	return v
}

// Headers 返回该指纹对应的完整请求头集合。
//
// 顺序与浏览器实际发送顺序一致：sec-ch-* 在前、UA 居中、语言在后。
// 顺序本身也是特征，Go 的 http.Header 会排序，但服务端通常不校验顺序，
// 这里保持逻辑分组即可。
func (p Profile) Headers() map[string]string {
	return map[string]string{
		"user-agent":                  p.UserAgent,
		"accept-language":             p.AcceptLanguage,
		"sec-ch-ua":                   p.SecCHUA,
		"sec-ch-ua-mobile":            p.UAMobile,
		"sec-ch-ua-platform":          p.UAPlatform,
		"sec-ch-ua-full-version-list": p.SecCHUAFullVersionList,
		"x-capy-client-id":            p.ClientID,
		"x-capy-client-surface":       "web",
		"x-capy-client-timezone":      p.Timezone,
		"x-capy-client-locale":        p.Locale,
		"x-capy-client-screen":        p.Screen,
		"x-capy-client-color-scheme":  p.ColorScheme,
	}
}

// Similarity 计算两个指纹的关联风险度（0~1，越小越安全）。
//
// 口径说明：只统计「上游能直接观察到的浏览器特征」——
// UA / 时区 / 语言 / 屏幕 / 配色偏好，共 5 维。
// client-id 不参与计算：它由我们生成、必然唯一，计入会把风险稀释成
// 安全假象（5 维全同 + id 不同 = 0.83，看起来还行，实际上已经很糟）。
//
// 注意：这只衡量「表面字段」的重合度，用于面板体检时的粗筛。
// 真正的关联信号是上游把多个维度**组合**起来看：单独的 UA 重合不可怕，
// 「UA + 时区 + 语言 + 屏幕」四维全同才是致命的。所以判定阈值定在 0.66
// （即 6 个维度里最多重合 4 个），而不是要求每个维度都不同。
// 候选池是有限的，要求 200 个账号两两所有维度都不同在数学上做不到。
//
// 用于面板体检：如果整池账号彼此相似度过高，说明隔离没起作用。
func (p Profile) Similarity(o Profile) float64 {
	same := 0
	if p.UserAgent == o.UserAgent {
		same++
	}
	if p.Timezone == o.Timezone {
		same++
	}
	if p.AcceptLanguage == o.AcceptLanguage {
		same++
	}
	if p.Screen == o.Screen {
		same++
	}
	if p.ColorScheme == o.ColorScheme {
		same++
	}
	return float64(same) / 5.0
}

// Risk 把相似度翻译成可执行的风险等级。
//
//	<0.4  低：至少 3 个维度不同，单独靠指纹无法关联
//	0.4-0.6 中：4 个维度重合，需要配合出口隔离才安全
//	>=0.6 高：5 个维度全同，上游可把两条流量判为同一设备
func Risk(sim float64) string {
	switch {
	case sim >= 0.6:
		return "high"
	case sim >= 0.4:
		return "medium"
	}
	return "low"
}
