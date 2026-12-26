package store

import (
	"github.com/ZFXing-lite/capy2api/internal/fingerprint"
)

// AllocFingerprintSlot 分配一个未被占用的指纹槽位。
//
// 为什么必须由服务端分配而不是各账号自己哈希：
// 哈希定位等价于随机撒点，按生日问题 n 个账号在 S 个槽位里
// 出现碰撞的概率约为 n²/2S。指纹空间只有两万多个组合，
// 200 个账号就必然撞上一对「完全相同」——上游可以直接把
// 这两个账号判成同一台设备。
//
// 分配策略：取当前未占用的最小槽位，稳定、可预测、不浪费空间。
// 空间用尽时回绕（此时说明账号规模已超出独立指纹能覆盖的范围，
// 面板的隔离体检会给出高危告警）。
func (s *Store) AllocFingerprintSlot() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()

	used := make(map[int64]bool, len(s.state.Accounts))
	for _, a := range s.state.Accounts {
		used[a.FingerprintSlot] = true
	}
	total := int64(fingerprint.SpaceSize())
	for i := int64(0); i < total; i++ {
		if !used[i] {
			return i
		}
	}
	// 空间耗尽：线性探测回绕，返回第一个仍在使用中的槽位���
	// 上层应据此告警，但服务不能因此不可用。
	return int64(len(s.state.Accounts)) % total
}

// UsedSlots 返回已占用的槽位数量（面板体检用）。
func (s *Store) UsedSlots() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := map[int64]bool{}
	for _, a := range s.state.Accounts {
		seen[a.FingerprintSlot] = true
	}
	return len(seen)
}
