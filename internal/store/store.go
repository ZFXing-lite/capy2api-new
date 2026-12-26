package store

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// 落盘策略：
//
//   - 所有状态放在一个目录下，每个文件独立原子写（临时文件 + rename）
//   - 账号 Cookie / 上游密钥用 AES-256-GCM 加密后才落盘，密钥来自环境变量
//     或首次启动时自动生成并写到 0600 的 keyfile
//   - 单进程串行写（一个 mutex），不做跨进程锁：明确不支持多实例共享状态文件
const (
	fileState = "state.json"
	fileKey   = "state.key"
	// 敏感字段在磁盘上以此前缀标记，读到无前缀的值视为明文并自动迁移。
	encPrefix = "enc:v1:"
)

// Store 是全部持久状态的根。
type Store struct {
	dir string
	key []byte

	mu    sync.Mutex
	state *State
}

// State 是 state.json 的顶层结构。
type State struct {
	Version    int               `json:"version"`
	CreatedAt  time.Time         `json:"created_at"`
	AdminKey   string            `json:"admin_key,omitempty"`
	Accounts   []*Account        `json:"accounts"`
	Keys       []*APIKey         `json:"keys"`
	Logs       []LogEntry        `json:"logs,omitempty"`
	QuotaUsed  map[string]int64  `json:"quota_used,omitempty"`
	ThreadMaps map[string]string `json:"thread_maps,omitempty"`
}

// Account 是账号的持久形态。
type Account struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Org       string    `json:"org"`
	SessionID string    `json:"session_id,omitempty"`
	Cookie    string    `json:"cookie,omitempty"`    // 加密存储
	ClerkKey  string    `json:"clerk_key,omitempty"` // 官方 API key，加密存储
	ProjectID string    `json:"project_id,omitempty"`
	UsePublic bool      `json:"use_public,omitempty"`
	Disabled  bool      `json:"disabled,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	Note      string    `json:"note,omitempty"`
	// Proxy 是该账号独占的出口；空则跟随全局配置。
	// 多账号共用同一出口等于把整池绑成一个来源。
	Proxy string `json:"proxy,omitempty"`
	// FingerprintSeed 是派生指纹的种子，落盘以便审计与复现。
	FingerprintSeed string `json:"fingerprint_seed,omitempty"`
	// FingerprintSlot 是该账号独占的指纹槽位。
	// 由服务端在导入时分配，保证任意两账号的指纹组合不同。
	FingerprintSlot int64 `json:"fingerprint_slot"`
}

// APIKey 是下发给客户端的中转密钥。
type APIKey struct {
	ID            string    `json:"id"`
	Name          string    `json:"name"`
	KeyHash       string    `json:"key_hash"`
	Prefix        string    `json:"prefix"`
	CreatedAt     time.Time `json:"created_at"`
	Disabled      bool      `json:"disabled,omitempty"`
	AccountID     string    `json:"account_id,omitempty"`   // 绑定的账号（空=池内任意）
	Models        []string  `json:"models,omitempty"`       // 模型白名单（空=全部）
	RPM           int       `json:"rpm,omitempty"`          // 每分钟请求上限
	MaxRequests   int64     `json:"max_requests,omitempty"` // 累计请求上限
	MaxTokens     int64     `json:"max_tokens,omitempty"`   // 累计 token 上限
	MaxConcurrent int       `json:"max_concurrent,omitempty"`
	ExpiresAt     time.Time `json:"expires_at,omitempty"`
}

// LogEntry 是一条调用日志。
type LogEntry struct {
	At        time.Time `json:"at"`
	KeyName   string    `json:"key_name"`
	Account   string    `json:"account"`
	Protocol  string    `json:"protocol"`
	Model     string    `json:"model"`
	Stream    bool      `json:"stream"`
	Status    int       `json:"status"`
	TTFBMs    int64     `json:"ttfb_ms"`
	TotalMs   int64     `json:"total_ms"`
	InTokens  int       `json:"in_tokens"`
	OutTokens int       `json:"out_tokens"`
	Chars     int       `json:"chars"`
	Error     string    `json:"error,omitempty"`
}

// Open 打开（或初始化）状态目录。
//
// 加密密钥优先级：环境变量 CAPY2API_STATE_KEY（32 字节 hex/base64）
// → 目录下 state.key 文件 → 首次启动随机生成。
func Open(dir string, envKey string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("创建状态目录失败: %w", err)
	}
	key, err := loadKey(dir, envKey)
	if err != nil {
		return nil, err
	}
	s := &Store{dir: dir, key: key}
	if err := s.load(); err != nil {
		return nil, err
	}
	return s, nil
}

func loadKey(dir, envKey string) ([]byte, error) {
	raw := strings.TrimSpace(envKey)
	if raw != "" {
		if b, err := hex.DecodeString(raw); err == nil && len(b) == 32 {
			return b, nil
		}
		if b, err := base64.StdEncoding.DecodeString(raw); err == nil && len(b) == 32 {
			return b, nil
		}
		// 任意长度口令 → 派生 32 字节
		sum := sha256.Sum256([]byte(raw))
		return sum[:], nil
	}
	path := filepath.Join(dir, fileKey)
	if b, err := os.ReadFile(path); err == nil {
		if k, err := hex.DecodeString(strings.TrimSpace(string(b))); err == nil && len(k) == 32 {
			return k, nil
		}
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, []byte(hex.EncodeToString(key)), 0o600); err != nil {
		return nil, fmt.Errorf("写入密钥文件失败: %w", err)
	}
	return key, nil
}

func (s *Store) load() error {
	path := filepath.Join(s.dir, fileState)
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		s.state = &State{
			Version: 1, CreatedAt: time.Now(),
			Accounts: []*Account{}, Keys: []*APIKey{},
			QuotaUsed: map[string]int64{}, ThreadMaps: map[string]string{},
		}
		return s.persistLocked()
	}
	if err != nil {
		return fmt.Errorf("读取状态文件失败: %w", err)
	}
	var st State
	if err := json.Unmarshal(raw, &st); err != nil {
		return fmt.Errorf("状态文件损坏: %w", err)
	}
	if st.Accounts == nil {
		st.Accounts = []*Account{}
	}
	if st.Keys == nil {
		st.Keys = []*APIKey{}
	}
	if st.QuotaUsed == nil {
		st.QuotaUsed = map[string]int64{}
	}
	if st.ThreadMaps == nil {
		st.ThreadMaps = map[string]string{}
	}
	s.state = &st
	return nil
}

// persistLocked 原子写状态文件（调用方需持锁）。
func (s *Store) persistLocked() error {
	// 规范化：空切片序列化成 []，不是 null。
	// 消费方（含本进程重启）直接读时不需要再做 nil 判断。
	if s.state.Accounts == nil {
		s.state.Accounts = []*Account{}
	}
	if s.state.Keys == nil {
		s.state.Keys = []*APIKey{}
	}
	if s.state.QuotaUsed == nil {
		s.state.QuotaUsed = map[string]int64{}
	}
	raw, err := json.MarshalIndent(s.state, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(s.dir, ".state.tmp")
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(s.dir, fileState))
}

// Save 持久化（外部调用先持锁）。
func (s *Store) Save() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.persistLocked()
}

// ------------------------------------------------------------ 加解密

func (s *Store) encrypt(plain string) (string, error) {
	if plain == "" {
		return "", nil
	}
	block, err := aes.NewCipher(s.key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	sealed := gcm.Seal(nonce, nonce, []byte(plain), nil)
	return encPrefix + base64.StdEncoding.EncodeToString(sealed), nil
}

func (s *Store) decrypt(stored string) (string, error) {
	if stored == "" {
		return "", nil
	}
	if !strings.HasPrefix(stored, encPrefix) {
		return stored, nil // 旧版明文，原样返回
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(stored, encPrefix))
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(s.key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	if len(raw) < gcm.NonceSize() {
		return "", errors.New("密文长度不足")
	}
	plain, err := gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], nil)
	if err != nil {
		return "", errors.New("解密失败（state.key 与 state.json 不匹配？）")
	}
	return string(plain), nil
}

// Seal 加密任意敏感串（供上层写入时使用）。
func (s *Store) Seal(v string) string {
	out, err := s.encrypt(v)
	if err != nil {
		return ""
	}
	return out
}

// Open2 解密（对称于 Seal）。
func (s *Store) Reveal(v string) string {
	out, err := s.decrypt(v)
	if err != nil {
		return ""
	}
	return out
}

// ------------------------------------------------------------ 账号

// Accounts 返回账号持久列表。
func (s *Store) Accounts() []*Account {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*Account, len(s.state.Accounts))
	copy(out, s.state.Accounts)
	return out
}

// PutAccount 新增或更新账号（明文入参，落盘自动加密）。
func (s *Store) PutAccount(a *Account) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a.ID == "" {
		return errors.New("账号缺少 id")
	}
	if a.CreatedAt.IsZero() {
		a.CreatedAt = time.Now()
	}
	a.Cookie = s.Seal(a.Cookie)
	a.ClerkKey = s.Seal(a.ClerkKey)
	for i, x := range s.state.Accounts {
		if x.ID == a.ID {
			s.state.Accounts[i] = a
			return s.persistLocked()
		}
	}
	s.state.Accounts = append(s.state.Accounts, a)
	return s.persistLocked()
}

// DeleteAccount 删除账号。
func (s *Store) DeleteAccount(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, a := range s.state.Accounts {
		if a.ID == id {
			s.state.Accounts = append(s.state.Accounts[:i], s.state.Accounts[i+1:]...)
			return s.persistLocked()
		}
	}
	return nil
}

// AccountSecret 取出账号的解密凭据。
func (s *Store) AccountSecret(id string) (cookie, apiKey, org, sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.state.Accounts {
		if a.ID == id {
			return s.Reveal(a.Cookie), s.Reveal(a.ClerkKey), a.Org, a.SessionID
		}
	}
	return "", "", "", ""
}
