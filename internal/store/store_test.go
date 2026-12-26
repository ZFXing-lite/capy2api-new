package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOpenCreatesState(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir, "")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, fileState)); err != nil {
		t.Fatalf("state.json 未创建: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, fileKey)); err != nil {
		t.Fatalf("state.key 未创建: %v", err)
	}
	// 权限必须是 0600：状态文件含加密凭据与密钥哈希。
	for _, name := range []string{fileState, fileKey} {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("%s 权限 %o, want 600", name, perm)
		}
	}
	if st.Accounts() == nil {
		t.Fatal("accounts 应为空切片而非 nil")
	}
}

func TestAccountEncryptionAtRest(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	secret := "__client=super-secret-cookie-value"
	if err := st.PutAccount(&Account{ID: "a1", Name: "n", Org: "o", Cookie: secret}); err != nil {
		t.Fatalf("PutAccount: %v", err)
	}

	raw, err := os.ReadFile(filepath.Join(dir, fileState))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "super-secret-cookie-value") {
		t.Fatal("cookie 以明文落盘了")
	}
	if !strings.Contains(string(raw), encPrefix) {
		t.Fatal("没有加密标记")
	}

	cookie, _, _, _ := st.AccountSecret("a1")
	if cookie != secret {
		t.Fatalf("解密后不一致: %q", cookie)
	}
}

func TestDecryptWithWrongKeyFails(t *testing.T) {
	dir := t.TempDir()
	st, _ := Open(dir, "")
	_ = st.PutAccount(&Account{ID: "a1", Cookie: "v"})

	// 换一把密钥重开：解密必须失败而不是返回垃圾。
	other := t.TempDir()
	st2, _ := Open(other, "someotherpassword")
	_ = os.WriteFile(filepath.Join(other, fileState), mustRead(t, filepath.Join(dir, fileState)), 0o600)
	st3, err := Open(other, "someotherpassword")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	_ = st2
	cookie, _, _, _ := st3.AccountSecret("a1")
	if cookie != "" {
		t.Fatalf("密钥不匹配时应返回空，实际 %q", cookie)
	}
}

func TestEnvKeyOverridesKeyfile(t *testing.T) {
	dir := t.TempDir()
	// 32 字节 hex
	hexKey := strings.Repeat("ab", 32)
	st, err := Open(dir, hexKey)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := st.PutAccount(&Account{ID: "a1", Cookie: "secret"}); err != nil {
		t.Fatal(err)
	}
	// 用同一把环境密钥重开，应能解密
	st2, err := Open(dir, hexKey)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if cookie, _, _, _ := st2.AccountSecret("a1"); cookie != "secret" {
		t.Fatalf("cookie=%q", cookie)
	}
}

func TestKeyLifecycle(t *testing.T) {
	st, _ := Open(t.TempDir(), "")

	plain, rec, err := st.CreateKey("test", nil)
	if err != nil {
		t.Fatalf("CreateKey: %v", err)
	}
	if !strings.HasPrefix(plain, keyPrefix) {
		t.Fatalf("前缀错误: %q", plain)
	}
	if len(plain) != len(keyPrefix)+32 {
		t.Fatalf("长度=%d", len(plain))
	}
	if rec.KeyHash == plain || strings.Contains(rec.KeyHash, plain) {
		t.Fatal("磁盘上不该存明文")
	}

	// 查询
	got, ok := st.LookupKey(plain)
	if !ok || got.ID != rec.ID {
		t.Fatalf("查询失败: %v %v", got, ok)
	}
	if _, ok := st.LookupKey("sk-capy-wrong"); ok {
		t.Fatal("错误密钥不该命中")
	}
	if _, ok := st.LookupKey(""); ok {
		t.Fatal("空密钥不该命中")
	}

	// 停用后配额检查应拒绝
	_ = st.SetKeyDisabled(rec.ID, true)
	rec2, _ := st.LookupKey(plain)
	if reason := st.CheckQuota(rec2); reason == "" {
		t.Fatal("停用密钥应被拒绝")
	}

	// 删除
	if err := st.DeleteKey(rec.ID); err != nil {
		t.Fatalf("DeleteKey: %v", err)
	}
	if _, ok := st.LookupKey(plain); ok {
		t.Fatal("删除后不该命中")
	}
	if err := st.DeleteKey("nope"); err != ErrKeyNotFound {
		t.Fatalf("err=%v", err)
	}
}

func TestKeyQuotaAndExpiry(t *testing.T) {
	st, _ := Open(t.TempDir(), "")

	plain, rec, _ := st.CreateKey("limited", &APIKey{MaxRequests: 2})
	k, _ := st.LookupKey(plain)
	if reason := st.CheckQuota(k); reason != "" {
		t.Fatalf("初始应通过: %s", reason)
	}
	st.AddQuota(rec.ID, 3, 0) // 超限
	k2, _ := st.LookupKey(plain)
	if reason := st.CheckQuota(k2); reason == "" {
		t.Fatal("超配额应被拒绝")
	}

	// 过期
	st2, _ := Open(t.TempDir(), "")
	_, rec3, _ := st2.CreateKey("expired", &APIKey{ExpiresAt: timeInPast()})
	_ = rec3
	keys := st2.ListKeys()
	if len(keys) != 1 {
		t.Fatalf("keys=%d", len(keys))
	}
}

func TestAdminKey(t *testing.T) {
	dir := t.TempDir()
	st, _ := Open(dir, "")
	k1 := st.AdminKey()
	if !strings.HasPrefix(k1, "adm_") {
		t.Fatalf("格式=%q", k1)
	}
	if st.AdminKey() != k1 {
		t.Fatal("口令应稳定不变")
	}
	if !st.CheckAdmin(k1) {
		t.Fatal("正确口令未通过")
	}
	if st.CheckAdmin("wrong") || st.CheckAdmin("") {
		t.Fatal("错误口令不该通过")
	}
	// 重启后口令不变
	st2, _ := Open(dir, "")
	if st2.AdminKey() != k1 {
		t.Fatal("重启后口令变了")
	}
}

func TestLogsRing(t *testing.T) {
	st, _ := Open(t.TempDir(), "")
	for i := 0; i < 600; i++ {
		st.AddLog(LogEntry{Status: 200, Model: "m"})
	}
	logs := st.Logs(1000)
	if len(logs) != 500 {
		t.Fatalf("环形上限失效: %d", len(logs))
	}
	if got := st.Logs(5); len(got) != 5 {
		t.Fatalf("limit 未生效: %d", len(got))
	}
}

func TestAtomicWriteLeavesNoTemp(t *testing.T) {
	dir := t.TempDir()
	st, _ := Open(dir, "")
	_ = st.PutAccount(&Account{ID: "a1", Cookie: "c"})
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".state.tmp") {
			t.Fatalf("残留临时文件: %s", e.Name())
		}
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func timeInPast() time.Time { return time.Now().Add(-time.Hour) }
