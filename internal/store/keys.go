package store

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"sort"
	"strings"
	"time"
)

// 密钥格式：sk-capy-<32 hex 字符>
//
// 磁盘上只存 SHA-256 哈希，前缀明文保留用于面板上辨认。
// 一次性展示：创建时返回明文，之后再也取不回。
const keyPrefix = "sk-capy-"

// ErrKeyNotFound 表示密钥不存在或已删除。
var ErrKeyNotFound = errors.New("密钥不存在")

// HashKey 计算密钥哈希（多一撮盐防止彩虹表）。
func HashKey(plain string) string {
	sum := sha256.Sum256([]byte("capy2api.v1:" + plain))
	return hex.EncodeToString(sum[:])
}

// GenerateKey 生成一个新密钥。
func GenerateKey() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return keyPrefix + hex.EncodeToString(b)
}

// CreateKey 创建并登记一个密钥，返回明文（仅此一次）。
func (s *Store) CreateKey(name string, opts *APIKey) (string, *APIKey, error) {
	plain := GenerateKey()
	k := &APIKey{
		ID:        "key_" + hex.EncodeToString(randBytes(6)),
		Name:      strings.TrimSpace(name),
		KeyHash:   HashKey(plain),
		Prefix:    plain[:len(keyPrefix)+4],
		CreatedAt: time.Now(),
	}
	if k.Name == "" {
		k.Name = k.Prefix
	}
	if opts != nil {
		k.AccountID = opts.AccountID
		k.Models = opts.Models
		k.RPM = opts.RPM
		k.MaxRequests = opts.MaxRequests
		k.MaxTokens = opts.MaxTokens
		k.MaxConcurrent = opts.MaxConcurrent
		k.ExpiresAt = opts.ExpiresAt
	}
	s.mu.Lock()
	s.state.Keys = append(s.state.Keys, k)
	err := s.persistLocked()
	s.mu.Unlock()
	if err != nil {
		return "", nil, err
	}
	return plain, k, nil
}

func randBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

// ListKeys 列出密钥（不含明文）。
func (s *Store) ListKeys() []*APIKey {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*APIKey, 0, len(s.state.Keys))
	for _, k := range s.state.Keys {
		cp := *k
		out = append(out, &cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out
}

// LookupKey 用明文换密钥记录。
func (s *Store) LookupKey(plain string) (*APIKey, bool) {
	plain = strings.TrimSpace(plain)
	if plain == "" {
		return nil, false
	}
	h := HashKey(plain)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range s.state.Keys {
		if subtle.ConstantTimeCompare([]byte(k.KeyHash), []byte(h)) == 1 {
			cp := *k
			return &cp, true
		}
	}
	return nil, false
}

// DeleteKey 删除密钥。
func (s *Store) DeleteKey(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, k := range s.state.Keys {
		if k.ID == id {
			s.state.Keys = append(s.state.Keys[:i], s.state.Keys[i+1:]...)
			delete(s.state.QuotaUsed, id)
			return s.persistLocked()
		}
	}
	return ErrKeyNotFound
}

// SetKeyDisabled 启停密钥。
func (s *Store) SetKeyDisabled(id string, disabled bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range s.state.Keys {
		if k.ID == id {
			k.Disabled = disabled
			return s.persistLocked()
		}
	}
	return ErrKeyNotFound
}

// Quota 返回密钥累计用量。
func (s *Store) Quota(keyID string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state.QuotaUsed[keyID]
}

// AddQuota 累加密钥用量。
func (s *Store) AddQuota(keyID string, requests, tokens int64) {
	if keyID == "" {
		return
	}
	s.mu.Lock()
	if s.state.QuotaUsed == nil {
		s.state.QuotaUsed = map[string]int64{}
	}
	s.state.QuotaUsed[keyID] += requests + tokens
	s.mu.Unlock()
	_ = s.Save()
}

// CheckQuota 校验配额，返回拒绝原因（空串表示通过）。
func (s *Store) CheckQuota(k *APIKey) string {
	if k == nil {
		return "密钥无效"
	}
	if k.Disabled {
		return "密钥已停用"
	}
	if !k.ExpiresAt.IsZero() && time.Now().After(k.ExpiresAt) {
		return "密钥已过期"
	}
	if k.MaxRequests > 0 || k.MaxTokens > 0 {
		used := s.Quota(k.ID)
		limit := k.MaxRequests + k.MaxTokens
		if limit > 0 && used >= limit {
			return "密钥配额已用尽"
		}
	}
	return ""
}

// AddLog 追加调用日志（环形保留最近 N 条）。
func (s *Store) AddLog(e LogEntry) {
	const maxLogs = 500
	if e.At.IsZero() {
		e.At = time.Now()
	}
	s.mu.Lock()
	s.state.Logs = append(s.state.Logs, e)
	if len(s.state.Logs) > maxLogs {
		s.state.Logs = s.state.Logs[len(s.state.Logs)-maxLogs:]
	}
	s.mu.Unlock()
}

// Logs 返回最近日志（新到旧）。
func (s *Store) Logs(limit int) []LogEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(s.state.Logs)
	if limit <= 0 || limit > n {
		limit = n
	}
	out := make([]LogEntry, 0, limit)
	for i := n - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, s.state.Logs[i])
	}
	return out
}

// AdminKey 返回管理口令（首次调用时生成）。
func (s *Store) AdminKey() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state.AdminKey == "" {
		s.state.AdminKey = "adm_" + hex.EncodeToString(randBytes(16))
		_ = s.persistLocked()
	}
	return s.state.AdminKey
}

// CheckAdmin 校验管理口令。
func (s *Store) CheckAdmin(token string) bool {
	token = strings.TrimSpace(token)
	if token == "" {
		return false
	}
	want := s.AdminKey()
	return subtle.ConstantTimeCompare([]byte(want), []byte(token)) == 1
}

// SetAdminKey 重置管理口令。
func (s *Store) SetAdminKey(v string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.AdminKey = strings.TrimSpace(v)
	return s.persistLocked()
}
