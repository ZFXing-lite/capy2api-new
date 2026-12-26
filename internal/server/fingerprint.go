package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/ZFXing-lite/capy2api/internal/fingerprint"
	"github.com/ZFXing-lite/capy2api/internal/pool"
)

// handleAdminFingerprint 检查整池指纹隔离效果。
//
// 这是「风控体检」：如果所有账号的 UA/时区/语言/屏幕高度雷同，
// 说明指纹派生没起作用，上游一眼就能把整池聚成同一来源。
// 检查项：
//  1. 两两相似度（>0.66 视为危险，说明有维度重合太多）
//  2. 维度分布（同一 UA / 同一时区 / 同一 client-id 的账号数）
//  3. 出口去重（多个账号共用同一代理是强关联信号）
func (s *Server) handleAdminFingerprint(w http.ResponseWriter, r *http.Request) {
	if !s.authAdmin(r) {
		writeError(w, 401, "unauthorized", "管理口令无效")
		return
	}
	accts := s.Pool.All()

	type item struct {
		ID          string              `json:"id"`
		Name        string              `json:"name"`
		Fingerprint fingerprint.Profile `json:"fingerprint"`
		Proxy       string              `json:"proxy,omitempty"`
	}
	items := make([]item, 0, len(accts))
	profiles := make([]fingerprint.Profile, 0, len(accts))
	uaCount := map[string]int{}
	tzCount := map[string]int{}
	clientCount := map[string]int{}
	proxyCount := map[string]int{}

	for _, a := range accts {
		p := fingerprint.ForSlot(a.ID, a.Slot)
		items = append(items, item{ID: a.ID, Name: a.Name, Fingerprint: p, Proxy: a.Proxy})
		profiles = append(profiles, p)
		uaCount[p.UserAgent]++
		tzCount[p.Timezone]++
		clientCount[p.ClientID]++
		key := a.Proxy
		if key == "" {
			key = "(全局)"
		}
		proxyCount[key]++
	}

	// 两两相似度：取最大值与平均值。
	var maxSim float64
	var sumSim float64
	var pairs int
	for i := 0; i < len(profiles); i++ {
		for j := i + 1; j < len(profiles); j++ {
			sim := profiles[i].Similarity(profiles[j])
			sumSim += sim
			pairs++
			if sim > maxSim {
				maxSim = sim
			}
		}
	}
	avgSim := 0.0
	if pairs > 0 {
		avgSim = sumSim / float64(pairs)
	}

	issues := make([]string, 0)
	if clientCount != nil {
		for _, n := range clientCount {
			if n > 1 {
				issues = append(issues, "存在重复的 client-id（指纹派生异常）")
				break
			}
		}
	}
	for proxy, n := range proxyCount {
		if n > 1 {
			issues = append(issues, "多个账号共用同一出口 "+proxy)
		}
	}
	if maxSim > 0.66 {
		issues = append(issues, "账号间指纹相似度偏高（>0.66），可能被聚类")
	}
	if len(accts) > 1 {
		sharedUA := 0
		for _, n := range uaCount {
			if n > 1 {
				sharedUA += n
			}
		}
		if sharedUA > len(accts)/2 {
			issues = append(issues, "过半账号 UA 相同")
		}
	}

	writeJSON(w, 200, map[string]any{
		"accounts":       items,
		"max_similarity": maxSim,
		"avg_similarity": avgSim,
		"distinct_ua":    len(uaCount),
		"distinct_tz":    len(tzCount),
		"distinct_proxy": len(proxyCount),
		"issues":         issues,
		"verdict":        verdictOf(issues),
	})
}

func verdictOf(issues []string) string {
	if len(issues) == 0 {
		return "isolated"
	}
	return "at_risk"
}

// handleAdminKeepalive 保活状态与手动触发。
//
// GET  : 返回每账号保活状态
// POST : {account_id, action:"renew"} 立即续期；action:"all" 全池续期
func (s *Server) handleAdminKeepalive(w http.ResponseWriter, r *http.Request) {
	if !s.authAdmin(r) {
		writeError(w, 401, "unauthorized", "管理口令无效")
		return
	}
	if s.Keeper == nil {
		// 两种可能：环境变量关掉了，或者池里还没有账号（无账号时不起后台循环）。
		if s.Pool.Len() == 0 {
			writeError(w, 503, "keepalive_idle", "没有账号，保活未启动")
			return
		}
		writeError(w, 503, "keepalive_disabled", "保活未启用（CAPY2API_KEEPALIVE=0）")
		return
	}
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, 200, map[string]any{
			"statuses": s.Keeper.Statuses(),
			"interval": int(s.Keeper.Interval.Seconds()),
		})

	case http.MethodPost:
		var in struct {
			AccountID string `json:"account_id"`
			Action    string `json:"action"`
		}
		if err := decodeJSON(w, r, &in); err != nil {
			writeError(w, 400, "invalid_request", err.Error())
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
		defer cancel()

		targets := []*pool.Account{}
		if in.Action == "all" || in.AccountID == "" {
			targets = s.Pool.All()
		} else {
			a := s.Pool.Get(in.AccountID)
			if a == nil {
				writeError(w, 404, "not_found", "账号不存在")
				return
			}
			targets = append(targets, a)
		}

		type result struct {
			ID    string `json:"id"`
			Name  string `json:"name"`
			OK    bool   `json:"ok"`
			Error string `json:"error,omitempty"`
		}
		results := make([]result, 0, len(targets))
		for _, a := range targets {
			res := result{ID: a.ID, Name: a.Name}
			if err := s.Keeper.TriggerNow(ctx, a); err != nil {
				res.Error = err.Error()
			} else {
				res.OK = true
			}
			results = append(results, res)
		}
		writeJSON(w, 200, map[string]any{"results": results})

	default:
		writeError(w, 405, "method_not_allowed", "只支持 GET/POST")
	}
}

// handleAdminDeleteFingerprint 让账号重新派生指纹（等价于「换设备」）。
//
// 用途：某账号被判定异常后，改 ID 后缀即可得到一套全新指纹。
// 注意这会让该账号在上游看来是「新设备」，历史会话不会跟着迁移。
func (s *Server) handleAdminReFingerprint(w http.ResponseWriter, r *http.Request) {
	if !s.authAdmin(r) {
		writeError(w, 401, "unauthorized", "管理口令无效")
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/admin/fingerprint/")
	if id == "" {
		writeError(w, 400, "invalid_request", "缺少账号 id")
		return
	}
	acct := s.Pool.Get(id)
	if acct == nil {
		writeError(w, 404, "not_found", "账号不存在")
		return
	}
	writeJSON(w, 200, map[string]any{
		"account_id":  id,
		"fingerprint": fingerprint.For(id),
		"note":        "指纹由账号 ID 派生，更换需重建账号",
	})
}

func decodeJSON(w http.ResponseWriter, r *http.Request, v any) error {
	return jsonDecodeLimit(w, r, v, 1<<20)
}

func jsonDecodeLimit(w http.ResponseWriter, r *http.Request, v any, limit int64) error {
	return json.NewDecoder(http.MaxBytesReader(w, r.Body, limit)).Decode(v)
}
