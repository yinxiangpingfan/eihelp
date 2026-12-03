// Package session 管理对话会话:进程内存储、token 估算与历史裁剪。
//
// 本章不持久化,服务重启即清空;Store 有上限,超限或空闲过久时淘汰最旧的会话。
package session

import (
	"crypto/rand"
	"encoding/hex"
	"sync"
	"time"

	"github.com/cloudwego/eino/schema"
)

// Session 是一个会话的消息历史(不含 System Prompt,那由 prompt 层每轮现拼)。
type Session struct {
	ID string

	mu         sync.Mutex
	msgs       []*schema.Message
	lastActive time.Time
}

// Messages 返回历史消息的切片副本(消息本身仍是共享指针,调用方只读)。
func (s *Session) Messages() []*schema.Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*schema.Message, len(s.msgs))
	copy(out, s.msgs)
	return out
}

func (s *Session) append(now time.Time, msgs []*schema.Message) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.msgs = append(s.msgs, msgs...)
	s.lastActive = now
}

func (s *Session) idleFor(now time.Time) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return now.Sub(s.lastActive)
}

func (s *Session) touch(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastActive = now
}

// Store 是会话的进程内存储。零值不可用,用 NewStore。
type Store struct {
	mu       sync.RWMutex
	sessions map[string]*Session
	max      int
	ttl      time.Duration
	now      func() time.Time
}

type Option func(*Store)

// WithNow 注入时钟,测试淘汰逻辑用。
func WithNow(f func() time.Time) Option {
	return func(s *Store) { s.now = f }
}

// NewStore 创建一个最多 maxSessions 个会话、空闲超过 ttl 即淘汰的存储。
func NewStore(maxSessions int, ttl time.Duration, opts ...Option) *Store {
	s := &Store{
		sessions: make(map[string]*Session),
		max:      maxSessions,
		ttl:      ttl,
		now:      time.Now,
	}
	for _, o := range opts {
		o(s)
	}
	return s
}

// NewID 生成 32 位十六进制的会话 id。
func NewID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Get 按 id 查会话;不触发淘汰。
func (s *Store) Get(id string) (*Session, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	sess, ok := s.sessions[id]
	return sess, ok
}

// GetOrCreate 返回 id 对应的会话,id 为空时新建并生成 id。每次调用顺手清理空闲过久的会话;
// 新建时若已到上限,淘汰最久没活动的那个。
func (s *Store) GetOrCreate(id string) *Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.evictIdleLocked(now)
	if id != "" {
		if sess, ok := s.sessions[id]; ok {
			sess.touch(now)
			return sess
		}
	}
	if len(s.sessions) >= s.max {
		s.evictOldestLocked(now)
	}
	sess := &Session{ID: id, lastActive: now}
	if sess.ID == "" {
		sess.ID = NewID()
	}
	s.sessions[sess.ID] = sess
	return sess
}

// Append 往会话追加消息并刷新活动时间;id 不存在时什么也不做(不会悄悄建会话)。
func (s *Store) Append(id string, msgs ...*schema.Message) {
	s.mu.RLock()
	sess, ok := s.sessions[id]
	s.mu.RUnlock()
	if !ok {
		return
	}
	sess.append(s.now(), msgs)
}

// Len 返回当前会话数。
func (s *Store) Len() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.sessions)
}

func (s *Store) evictIdleLocked(now time.Time) {
	for id, sess := range s.sessions {
		if sess.idleFor(now) >= s.ttl {
			delete(s.sessions, id)
		}
	}
}

// evictOldestLocked 淘汰空闲最久的会话(持锁状态下调用)。
func (s *Store) evictOldestLocked(now time.Time) {
	var oldest *Session
	var oldestIdle time.Duration
	for _, sess := range s.sessions {
		idle := sess.idleFor(now)
		if oldest == nil || idle > oldestIdle {
			oldest, oldestIdle = sess, idle
		}
	}
	if oldest != nil {
		delete(s.sessions, oldest.ID)
	}
}
