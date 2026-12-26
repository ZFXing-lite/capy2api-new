package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/ZFXing-lite/capy2api/internal/capy"
	"github.com/ZFXing-lite/capy2api/internal/fingerprint"
	"github.com/ZFXing-lite/capy2api/internal/keepalive"
	"github.com/ZFXing-lite/capy2api/internal/pool"
	"github.com/ZFXing-lite/capy2api/internal/store"
)

// ---------------------------------------------------------------- 账号

// accountView 是账号的面板视图（不含凭据）。
type accountView struct {
	ID         string       `json:"id"`
	Name       string       `json:"name"`
	Org        string       `json:"org"`
	ProjectID  string       `json:"project_id,omitempty"`
	Disabled   bool         `json:"disabled"`
	CreatedAt  time.Time    `json:"created_at"`
	Note       string       `json:"note,omitempty"`
	HasCookie  bool         `json:"has_cookie"`
	Stats      pool.Metrics `json:"stats"`
	Models     []string     `json:"models,omitempty"`
	CatalogErr string       `json:"catalog_error,omitempty"`
	// 指纹与出口：面板上要能看出「这个账号在网关上长什么样」。
	Fingerprint fingerprint.Profile `json:"fingerprint"`
	Proxy       string              `json:"proxy,omitempty"`
	// Keepalive 是保活状态。
	Keepalive *keepalive.Status `json:"keepalive,omitempty"`
	// Slot 是独占指纹槽位。
	Slot int64 `json:"slot"`
}

func (s *Server) accountViews(ctx context.Context) []accountView {
	out := make([]accountView, 0)
	for _, a := range s.Pool.All() {
		v := accountView{
			ID: a.ID, Name: a.Name, Org: a.Org, ProjectID: a.ProjectID,
			Stats: a.Stats(), CreatedAt: a.CreatedAt, CatalogErr: a.CatalogError(),
			Fingerprint: fingerprint.ForSlot(a.ID, a.Slot),
			Proxy:       a.Proxy,
			Slot:        a.Slot,
		}
		if s.Keeper != nil {
			for _, st := range s.Keeper.Statuses() {
				if st.AccountID == a.ID {
					cp := st
					v.Keepalive = &cp
					break
				}
			}
		}
		cookie, _, _, _ := s.Store.AccountSecret(a.ID)
		v.HasCookie = cookie != ""
		if models, err := a.Catalog(ctx, false); err == nil {
			for _, m := range models {
				v.Models = append(v.Models, m.ID)
			}
		}
		out = append(out, v)
	}
	return out
}

func (s *Server) handleAdminAccounts(w http.ResponseWriter, r *http.Request) {
	if !s.authAdmin(r) {
		writeError(w, 401, "unauthorized", "管理口令无效")
		return
	}
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, 200, map[string]any{
			"accounts": s.accountViews(r.Context()),
			"pool":     s.Pool.Snapshot(),
		})

	case http.MethodPost:
		var in struct {
			Name      string `json:"name"`
			Cookie    string `json:"cookie"`
			APIKey    string `json:"api_key"`
			Org       string `json:"org"`
			SessionID string `json:"session_id"`
			ProjectID string `json:"project_id"`
			Note      string `json:"note"`
			Proxy     string `json:"proxy"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
			writeError(w, 400, "invalid_request", "请求体不是合法 JSON")
			return
		}
		if strings.TrimSpace(in.Cookie) == "" && strings.TrimSpace(in.APIKey) == "" {
			writeError(w, 400, "invalid_request", "需要 cookie（网页会话）或 api_key（官方 API）之一")
			return
		}
		if err := s.importAccount(r.Context(), importInput{
			Name: in.Name, Cookie: in.Cookie, APIKey: in.APIKey, Org: in.Org,
			SessionID: in.SessionID, ProjectID: in.ProjectID, Note: in.Note,
			Proxy: in.Proxy,
		}); err != nil {
			writeError(w, 400, "import_failed", err.Error())
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "accounts": s.accountViews(r.Context())})

	default:
		writeError(w, 405, "method_not_allowed", "只支持 GET/POST")
	}
}

// importInput 是导入账号的入参。
type importInput struct {
	Name, Cookie, APIKey, Org, SessionID, ProjectID, Note, Proxy string
}

// importAccount 校验凭据、解析组织、注册进池并落盘。
//
// 同步校验（不是回调落盘）：先用该账号派生的指纹真实调一次上游，
// 拿得到组织列表才写状态文件。这样不会出现「导入了但其实是坏号」
// 的脏数据——坏号留在池里比拒绝导入危险得多。
func (s *Server) importAccount(ctx context.Context, in importInput) error {
	name, cookie, apiKey := in.Name, in.Cookie, in.APIKey
	org, sessionID, projectID, note := in.Org, in.SessionID, in.ProjectID, in.Note
	id := "acct_" + strings.ToLower(capy.NewULID()[16:26])

	// 分配独占指纹槽位：由服务端保证唯一，而不是让账号各自哈希
	// （哈希会让账号规模到 200 左右就必然出现指纹完全相同的两对）。
	slot := s.Store.AllocFingerprintSlot()
	tr := capy.NewTransportForSlot(s.apiBase(), s.clerkBase(), s.Proxy, id, in.Proxy, slot)
	sess := capy.NewSession(tr, cookie, sessionID, "")
	// 先验证：拿不到组织就说明凭据无效，不要写脏数据。
	orgs, err := sess.Organizations(ctx)
	if err != nil {
		return fmt.Errorf("凭据校验失败: %w", err)
	}
	if len(orgs) == 0 {
		return fmt.Errorf("该账号没有任何组织")
	}
	target := strings.TrimSpace(org)
	if target == "" {
		target = orgs[0].ID
	} else {
		found := false
		for _, o := range orgs {
			if o.ID == target || o.Name == target {
				target = o.ID
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("指定组织 %q 不在账号的组织列表里", org)
		}
	}
	if strings.TrimSpace(name) == "" {
		name = "acct-" + strings.ToLower(capy.NewULID()[20:26])
	}

	rec := &store.Account{
		ID: id, Name: name, Org: target, SessionID: strings.TrimSpace(sessionID),
		Cookie: cookie, ClerkKey: apiKey, ProjectID: projectID, Note: note,
		CreatedAt: time.Now(), Proxy: in.Proxy,
		FingerprintSeed: tr.Profile.Seed, FingerprintSlot: slot,
	}
	if err := s.Store.PutAccount(rec); err != nil {
		return err
	}

	acct := &pool.Account{
		ID: id, Name: name, Org: target, ProjectID: projectID,
		// Slot 与 Proxy 必须同步到内存对象：面板体检、指纹派生、
		// 出口绑定都直接读 pool.Account，漏了就会出现
		// 「磁盘上槽位是 1，面板显示 0」这种不一致。
		Proxy: in.Proxy, Slot: slot,
		Session:   capy.NewSession(capy.NewTransportForSlot(s.apiBase(), s.clerkBase(), s.Proxy, id, in.Proxy, slot), cookie, sessionID, ""),
		CreatedAt: time.Now(),
	}
	if strings.TrimSpace(apiKey) != "" {
		acct.Public = capy.NewPublicClient("", apiKey)
	}
	s.Pool.Add(acct)

	// 预热目录：失败不阻塞导入（凭据可能刚生效）。
	_, _ = acct.Catalog(ctx, true)
	return nil
}

func (s *Server) handleAdminAccountItem(w http.ResponseWriter, r *http.Request) {
	if !s.authAdmin(r) {
		writeError(w, 401, "unauthorized", "管理口令无效")
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/admin/accounts/")
	if id == "" {
		writeError(w, 400, "invalid_request", "缺少账号 id")
		return
	}
	switch r.Method {
	case http.MethodDelete:
		s.Pool.Remove(id)
		_ = s.Store.DeleteAccount(id)
		writeJSON(w, 200, map[string]any{"ok": true})

	case http.MethodPost:
		// 支持 {action: enable|disable|cooldown|refresh}
		var in struct {
			Action string `json:"action"`
		}
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&in)
		acct := s.Pool.Get(id)
		if acct == nil {
			writeError(w, 404, "not_found", "账号不存在")
			return
		}
		switch in.Action {
		case "enable":
			acct.SetDisabled(false)
		case "disable":
			acct.SetDisabled(true)
		case "cooldown":
			acct.Cooldown(60 * time.Second)
		case "refresh":
			if _, err := acct.Catalog(r.Context(), true); err != nil {
				writeError(w, 502, "refresh_failed", err.Error())
				return
			}
		default:
			writeError(w, 400, "invalid_request", "action 只支持 enable/disable/cooldown/refresh")
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true})

	default:
		writeError(w, 405, "method_not_allowed", "只支持 POST/DELETE")
	}
}

// ---------------------------------------------------------------- 密钥

func (s *Server) handleAdminKeys(w http.ResponseWriter, r *http.Request) {
	if !s.authAdmin(r) {
		writeError(w, 401, "unauthorized", "管理口令无效")
		return
	}
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, 200, map[string]any{"keys": s.Store.ListKeys()})

	case http.MethodPost:
		var in struct {
			Name          string   `json:"name"`
			AccountID     string   `json:"account_id"`
			Models        []string `json:"models"`
			RPM           int      `json:"rpm"`
			MaxRequests   int64    `json:"max_requests"`
			MaxTokens     int64    `json:"max_tokens"`
			MaxConcurrent int      `json:"max_concurrent"`
			ExpiresInDays int      `json:"expires_in_days"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
			writeError(w, 400, "invalid_request", "请求体不是合法 JSON")
			return
		}
		opts := &store.APIKey{
			AccountID: in.AccountID, Models: in.Models, RPM: in.RPM,
			MaxRequests: in.MaxRequests, MaxTokens: in.MaxTokens,
			MaxConcurrent: in.MaxConcurrent,
		}
		if in.ExpiresInDays > 0 {
			opts.ExpiresAt = time.Now().AddDate(0, 0, in.ExpiresInDays)
		}
		plain, rec, err := s.Store.CreateKey(in.Name, opts)
		if err != nil {
			writeError(w, 500, "create_failed", err.Error())
			return
		}
		writeJSON(w, 200, map[string]any{
			"key": plain, "id": rec.ID, "name": rec.Name,
			"warning": "这是唯一一次显示明文，请立即保存",
		})

	default:
		writeError(w, 405, "method_not_allowed", "只支持 GET/POST")
	}
}

func (s *Server) handleAdminKeyItem(w http.ResponseWriter, r *http.Request) {
	if !s.authAdmin(r) {
		writeError(w, 401, "unauthorized", "管理口令无效")
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/admin/keys/")
	if id == "" {
		writeError(w, 400, "invalid_request", "缺少密钥 id")
		return
	}
	switch r.Method {
	case http.MethodDelete:
		if err := s.Store.DeleteKey(id); err != nil {
			writeError(w, 404, "not_found", err.Error())
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true})
	case http.MethodPost:
		var in struct {
			Disabled bool `json:"disabled"`
		}
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&in)
		if err := s.Store.SetKeyDisabled(id, in.Disabled); err != nil {
			writeError(w, 404, "not_found", err.Error())
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true})
	default:
		writeError(w, 405, "method_not_allowed", "只支持 POST/DELETE")
	}
}

// ---------------------------------------------------------------- 日志 / 设置

func (s *Server) handleAdminLogs(w http.ResponseWriter, r *http.Request) {
	if !s.authAdmin(r) {
		writeError(w, 401, "unauthorized", "管理口令无效")
		return
	}
	writeJSON(w, 200, map[string]any{"logs": s.Store.Logs(parseLimit(r, 100))})
}

func (s *Server) handleAdminSettings(w http.ResponseWriter, r *http.Request) {
	if !s.authAdmin(r) {
		writeError(w, 401, "unauthorized", "管理口令无效")
		return
	}
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, 200, map[string]any{
			"version": Version,
			"engine": map[string]any{
				"mode":              s.Engine.Cfg.Mode,
				"turn_timeout_sec":  int(s.Engine.Cfg.TurnTimeout.Seconds()),
				"queue_timeout_sec": int(s.Engine.Cfg.QueueTimeout.Seconds()),
				"poll_interval_ms":  int(s.Engine.Cfg.PollInterval.Milliseconds()),
				"realtime":          s.Engine.Cfg.Realtime,
				"delete_after":      s.Engine.Cfg.DeleteAfter,
				"reuse":             s.Engine.Cfg.ReuseConversation,
				"max_tool_steps":    s.Engine.Cfg.MaxToolSteps,
				"allowed_models":    s.Engine.Cfg.AllowedModels,
			},
			"pool":    s.Pool.Snapshot(),
			"keyless": s.AllowLoopbackKeyless,
		})
	case http.MethodPost:
		var in struct {
			Mode         *string `json:"mode"`
			TurnTimeout  *int    `json:"turn_timeout_sec"`
			QueueTimeout *int    `json:"queue_timeout_sec"`
			Realtime     *bool   `json:"realtime"`
			DeleteAfter  *bool   `json:"delete_after"`
			Reuse        *bool   `json:"reuse"`
			MaxToolSteps *int    `json:"max_tool_steps"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
			writeError(w, 400, "invalid_request", "请求体不是合法 JSON")
			return
		}
		cfg := s.Engine.Cfg
		if in.Mode != nil {
			switch *in.Mode {
			case "thread", "web", "device":
				cfg.Mode = *in.Mode
			default:
				writeError(w, 400, "invalid_request", "mode 只支持 thread/web/device")
				return
			}
		}
		if in.TurnTimeout != nil && *in.TurnTimeout > 0 {
			cfg.TurnTimeout = time.Duration(*in.TurnTimeout) * time.Second
		}
		if in.QueueTimeout != nil && *in.QueueTimeout > 0 {
			cfg.QueueTimeout = time.Duration(*in.QueueTimeout) * time.Second
		}
		if in.Realtime != nil {
			cfg.Realtime = *in.Realtime
		}
		if in.DeleteAfter != nil {
			cfg.DeleteAfter = *in.DeleteAfter
		}
		if in.Reuse != nil {
			cfg.ReuseConversation = *in.Reuse
		}
		if in.MaxToolSteps != nil && *in.MaxToolSteps > 0 {
			cfg.MaxToolSteps = *in.MaxToolSteps
		}
		s.Engine.Cfg = cfg
		writeJSON(w, 200, map[string]any{"ok": true, "engine": cfg})
	default:
		writeError(w, 405, "method_not_allowed", "只支持 GET/POST")
	}
}

// handleAdminTest 测试上游连通性与模型可用性。
func (s *Server) handleAdminTest(w http.ResponseWriter, r *http.Request) {
	if !s.authAdmin(r) {
		writeError(w, 401, "unauthorized", "管理口令无效")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()

	type result struct {
		ID     string   `json:"id"`
		Name   string   `json:"name"`
		OK     bool     `json:"ok"`
		Error  string   `json:"error,omitempty"`
		Models []string `json:"models,omitempty"`
		Ms     int64    `json:"ms"`
	}
	out := make([]result, 0)
	for _, a := range s.Pool.All() {
		start := time.Now()
		res := result{ID: a.ID, Name: a.Name}
		models, err := a.Catalog(ctx, true)
		res.Ms = time.Since(start).Milliseconds()
		if err != nil {
			res.Error = err.Error()
		} else {
			res.OK = true
			for _, m := range models {
				res.Models = append(res.Models, m.ID)
			}
		}
		out = append(out, res)
	}
	writeJSON(w, 200, map[string]any{"results": out})
}

// handleAdminCleanup 清理全部上游线程（账号侧残留）。
func (s *Server) handleAdminCleanup(w http.ResponseWriter, r *http.Request) {
	if !s.authAdmin(r) {
		writeError(w, 401, "unauthorized", "管理口令无效")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	removed := 0
	var errs []string
	for _, a := range s.Pool.All() {
		threads, err := a.Session.ListJams(ctx, a.Org, 100)
		if err != nil {
			errs = append(errs, a.Name+": "+err.Error())
			continue
		}
		var ids []string
		for _, t := range threads {
			if strings.HasPrefix(t.Title, "capy2api") || t.Origin == "api" {
				ids = append(ids, t.ID)
			}
		}
		if len(ids) == 0 {
			continue
		}
		if _, err := a.Session.DeleteJams(ctx, a.Org, ids); err != nil {
			errs = append(errs, a.Name+": "+err.Error())
			continue
		}
		removed += len(ids)
		capy.ResetTemplate(a.Org)
	}
	writeJSON(w, 200, map[string]any{"removed": removed, "errors": errs})
}
