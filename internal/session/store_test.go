package session

import (
	"math/rand"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"
)

func TestNewIDIsHexAndUnique(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 100; i++ {
		id := NewID()
		if len(id) != 32 {
			t.Fatalf("id %q should be 32 hex chars", id)
		}
		for _, r := range id {
			if !strings.ContainsRune("0123456789abcdef", r) {
				t.Fatalf("id %q must be lowercase hex", id)
			}
		}
		if seen[id] {
			t.Fatalf("duplicate id %q", id)
		}
		seen[id] = true
	}
}

func TestStore_GetOrCreateGeneratesIDWhenEmpty(t *testing.T) {
	s := NewStore(10, time.Hour)
	a := s.GetOrCreate("")
	b := s.GetOrCreate("")
	if a.ID == "" || b.ID == "" || a.ID == b.ID {
		t.Fatalf("expected two distinct generated ids, got %q %q", a.ID, b.ID)
	}
	if got, ok := s.Get(a.ID); !ok || got != a {
		t.Fatalf("Get should return the same session: ok=%v", ok)
	}
	if s.Len() != 2 {
		t.Fatalf("Len = %d, want 2", s.Len())
	}
}

func TestStore_SameIDReturnsSameSession(t *testing.T) {
	s := NewStore(10, time.Hour)
	a := s.GetOrCreate("sess-1")
	b := s.GetOrCreate("sess-1")
	if a != b {
		t.Fatal("same id must map to the same session")
	}
	if s.Len() != 1 {
		t.Fatalf("Len = %d, want 1", s.Len())
	}
}

func TestStore_AppendAndMessages(t *testing.T) {
	s := NewStore(10, time.Hour)
	sess := s.GetOrCreate("sess-1")
	s.Append("sess-1", schema.UserMessage("你好"), schema.AssistantMessage("在的", nil))
	s.Append("sess-1", schema.UserMessage("退货怎么弄"))
	msgs := sess.Messages()
	if len(msgs) != 3 || msgs[0].Content != "你好" || msgs[2].Content != "退货怎么弄" {
		t.Fatalf("messages = %+v", msgs)
	}
	// Messages 返回的是切片副本:调用方往上 append 不会污染存储
	msgs = append(msgs, schema.UserMessage("多的"))
	if len(sess.Messages()) != 3 {
		t.Fatalf("caller append leaked into the store: %d", len(sess.Messages()))
	}
}

func TestStore_AppendsWithUnknownIDIsNoop(t *testing.T) {
	s := NewStore(10, time.Hour)
	s.Append("ghost", schema.UserMessage("x"))
	if s.Len() != 0 {
		t.Fatalf("append to unknown session must not create it, Len=%d", s.Len())
	}
}

func TestStore_EvictsIdleSessionsByTTL(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s := NewStore(10, time.Hour, WithNow(func() time.Time { return now }))
	s.GetOrCreate("old")
	now = now.Add(2 * time.Hour)
	s.GetOrCreate("new") // 触发懒清理
	if _, ok := s.Get("old"); ok {
		t.Fatal("session idle beyond ttl should be evicted")
	}
	if _, ok := s.Get("new"); !ok {
		t.Fatal("fresh session must survive")
	}
}

func TestStore_EvictsOldestWhenOverCap(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s := NewStore(2, time.Hour, WithNow(func() time.Time { return now }))
	s.GetOrCreate("a")
	now = now.Add(time.Minute)
	s.GetOrCreate("b")
	now = now.Add(time.Minute)
	s.GetOrCreate("c")
	if s.Len() != 2 {
		t.Fatalf("Len = %d, want 2", s.Len())
	}
	if _, ok := s.Get("a"); ok {
		t.Fatal("oldest session should be evicted when cap is exceeded")
	}
	for _, id := range []string{"b", "c"} {
		if _, ok := s.Get(id); !ok {
			t.Fatalf("session %s should survive", id)
		}
	}
}

func TestStore_AppendRefreshesActivity(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s := NewStore(10, time.Hour, WithNow(func() time.Time { return now }))
	s.GetOrCreate("a")
	now = now.Add(50 * time.Minute)
	s.Append("a", schema.UserMessage("还在"))
	now = now.Add(50 * time.Minute) // 距创建 100 分钟,距最后活动 50 分钟
	s.GetOrCreate("b")
	if _, ok := s.Get("a"); !ok {
		t.Fatal("activity on append should keep the session alive")
	}
}

func TestStore_ConcurrentAppendAndRead(t *testing.T) {
	s := NewStore(100, time.Hour)
	for _, id := range []string{"s1", "s2", "s3"} {
		s.GetOrCreate(id) // 先建好,否则第一轮 Append 会因为会话不存在而被忽略
	}
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			r := rand.New(rand.NewSource(int64(g)))
			for i := 0; i < 200; i++ {
				id := []string{"s1", "s2", "s3"}[r.Intn(3)]
				s.Append(id, schema.UserMessage("m"))
				_ = s.GetOrCreate(id).Messages()
				_ = s.Len()
			}
		}(g)
	}
	wg.Wait()
	total := 0
	for _, id := range []string{"s1", "s2", "s3"} {
		total += len(s.GetOrCreate(id).Messages())
	}
	if total != 8*200 {
		t.Fatalf("lost appends under concurrency: total=%d", total)
	}
}
