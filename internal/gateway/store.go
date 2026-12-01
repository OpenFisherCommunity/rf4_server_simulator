// Package gateway 实现接入网关：
//
//	HTTPS :443 登录（<logon> XML + token 签发）
//	TCP :9341 realtime 接入（握手/RC4/ACK/传输保活/重连接管）
//	内部隧道客户端（与 gameserver 交换明文 RPC 信封）
//
// 职责边界（架构决策）：RC4 会话加密在网关；主服只见明文信封。
package gateway

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"rf4server/internal/proto"
)

// TokenInfo 登录签发的会话凭据信息。
type TokenInfo struct {
	Userid   int64  `json:"userid"`
	IssuedAt int64  `json:"issued_at"`
	Region   string `json:"region"`
}

// Handoff 重连接管状态：RC4 双向流 + 出帧 wire_id 计数。
// （服务器推送 call_id 计数在 gameserver 侧，由主服自行按 token 恢复。）
type Handoff struct {
	RC4In      proto.RC4State `json:"rc4_in"`       // C→S 解密流
	RC4Out     proto.RC4State `json:"rc4_out"`      // S→C 加密流
	NextWireID uint64         `json:"next_wire_id"` // 下一发出帧的 wire_id
	SavedAt    int64          `json:"saved_at"`
}

// Store 是会话凭据与重连接管的存储抽象。
// 生产环境使用 SQLiteStore；测试可使用 MemStore。
type Store interface {
	SaveToken(ctx context.Context, token string, info TokenInfo, ttl time.Duration) error
	LookupToken(ctx context.Context, token string) (TokenInfo, bool, error)
	LookupTokenExact(ctx context.Context, token string) (TokenInfo, bool, error)
	SaveHandoff(ctx context.Context, token string, h Handoff, ttl time.Duration) error
	LoadHandoff(ctx context.Context, token string) (*Handoff, error)
	DeleteHandoff(ctx context.Context, token string) error
	// NextUserid 全局自增玩家 id（登录签发用）。
	NextUserid(ctx context.Context) (int64, error)
	// ResolveLoginUserid 按规范化登录名查找或原子分配持久 userid。
	ResolveLoginUserid(ctx context.Context, loginRaw string, baseUID, preferredUID, minFloor int64) (userid int64, created bool, err error)
	// MaxAllocatedUserid 返回已分配玩家 UID 的最大值（无记录时返回 0）。
	MaxAllocatedUserid(ctx context.Context) (int64, error)
}

// NormalizeLoginKey 规范化客户端登录名：去首尾空白并转小写，供持久映射查重与索引。
func NormalizeLoginKey(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}

// ---- MemStore（测试和内存模式）----

// MemStore 进程内存储（非持久；测试与小规模本地开发用）。
type MemStore struct {
	mu        sync.Mutex
	tokens    map[string]tokenEntry
	handoff   map[string]Handoff
	logins    map[string]int64
	loginUIDs map[int64]string
	userid    int64
}

type tokenEntry struct {
	info    TokenInfo
	expires time.Time
}

// NewMemStore 构建内存存储。
func NewMemStore(startUserid int64) *MemStore {
	return &MemStore{
		tokens:    map[string]tokenEntry{},
		handoff:   map[string]Handoff{},
		logins:    map[string]int64{},
		loginUIDs: map[int64]string{},
		userid:    startUserid - 1,
	}
}

func (m *MemStore) SaveToken(_ context.Context, token string, info TokenInfo, ttl time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tokens[token] = tokenEntry{info: info, expires: time.Now().Add(ttl)}
	return nil
}

func (m *MemStore) LookupTokenExact(_ context.Context, token string) (TokenInfo, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e, ok := m.tokens[token]; ok && !time.Now().After(e.expires) {
		return e.info, true, nil
	}
	return TokenInfo{}, false, nil
}

func (m *MemStore) LookupToken(_ context.Context, token string) (TokenInfo, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e, ok := m.tokens[token]; ok && !time.Now().After(e.expires) {
		return e.info, true, nil
	}
	// 前缀兜底（客户端回传 logintoken=token[:64] 的场景）。
	// 入口规则与 SQLiteStore.lookupByPrefix 一致：前缀过短或含 LIKE 通配符都不映射，
	// 保证两种存储对伪造前缀给出同一判定。
	if len(token) < 8 || hasTokenWildcard(token) {
		return TokenInfo{}, false, nil
	}
	for t, e := range m.tokens {
		if len(t) > len(token) && strings.HasPrefix(t, token) && time.Now().Before(e.expires) {
			return e.info, true, nil
		}
	}
	return TokenInfo{}, false, nil
}

func (m *MemStore) SaveHandoff(_ context.Context, token string, h Handoff, _ time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	h.SavedAt = time.Now().Unix()
	m.handoff[token] = h
	return nil
}

func (m *MemStore) LoadHandoff(_ context.Context, token string) (*Handoff, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	h, ok := m.handoff[token]
	if !ok {
		return nil, nil
	}
	return &h, nil
}

func (m *MemStore) DeleteHandoff(_ context.Context, token string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.handoff, token)
	return nil
}

func (m *MemStore) NextUserid(_ context.Context) (int64, error) {
	return atomic.AddInt64(&m.userid, 1), nil
}

func (m *MemStore) ResolveLoginUserid(_ context.Context, loginRaw string, baseUID, preferredUID, minFloor int64) (int64, bool, error) {
	loginRaw = strings.TrimSpace(loginRaw)
	loginKey := NormalizeLoginKey(loginRaw)
	if loginKey == "" {
		return 0, false, errors.New("登录名为空")
	}
	if baseUID <= 0 {
		baseUID = 1000001
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.logins == nil {
		m.logins = map[string]int64{}
	}
	if m.loginUIDs == nil {
		m.loginUIDs = map[int64]string{}
	}
	if uid, ok := m.logins[loginKey]; ok && uid > 0 {
		return uid, false, nil
	}
	var uid int64
	if preferredUID > 0 {
		if _, taken := m.loginUIDs[preferredUID]; !taken {
			uid = preferredUID
		}
	}
	if uid <= 0 {
		maxUID := baseUID
		if minFloor > maxUID {
			maxUID = minFloor
		}
		for _, v := range m.logins {
			if v > maxUID {
				maxUID = v
			}
		}
		uid = maxUID + 1
	}
	m.logins[loginKey] = uid
	m.loginUIDs[uid] = loginKey
	return uid, true, nil
}

func (m *MemStore) MaxAllocatedUserid(_ context.Context) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var maxUID int64
	for _, v := range m.logins {
		if v > maxUID {
			maxUID = v
		}
	}
	return maxUID, nil
}

// ErrNoToken token 不存在/已过期。
var ErrNoToken = errors.New("token 不存在或已过期")
