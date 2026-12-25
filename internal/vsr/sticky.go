package vsr

import (
	"container/list"
	"sync"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
)

// Sticky remembers the highest tier of each agentic session, so that a short follow-up does not drop a task half way. It is an
// LRU with expiry, safe for concurrent use. A size or a TTL of zero disables it.
type Sticky struct {
	mu   sync.Mutex
	max  int
	ttl  time.Duration
	now  func() time.Time
	lru  *list.List // of *stickyEntry, newest first
	keys map[string]*list.Element
}

type stickyEntry struct {
	key     string
	rank    int
	expires time.Time
}

// NewSticky returns a store of at most max sessions, forgotten ttl after their last Put.
func NewSticky(max int, ttl time.Duration) *Sticky {
	return &Sticky{max: max, ttl: ttl, now: time.Now, lru: list.New(), keys: map[string]*list.Element{}}
}

// Get returns the tier of a session, or "".
func (s *Sticky) Get(key string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.live(key); e != nil {
		return config.Tiers[e.rank]
	}
	return ""
}

// Put records the tier of a turn. A lower tier than the recorded one only renews it.
func (s *Sticky) Put(key, tier string) {
	rank := config.TierRank(tier)
	if key == "" || rank < 0 || s.max <= 0 || s.ttl <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	expires := s.now().Add(s.ttl)
	if e := s.live(key); e != nil {
		e.rank, e.expires = max(e.rank, rank), expires
		return
	}
	s.keys[key] = s.lru.PushFront(&stickyEntry{key: key, rank: rank, expires: expires})
	if s.lru.Len() > s.max {
		s.remove(s.lru.Back())
	}
}

// live returns the entry of a key and marks it as recently used. An expired one is removed.
func (s *Sticky) live(key string) *stickyEntry {
	el, ok := s.keys[key]
	if !ok {
		return nil
	}
	e := el.Value.(*stickyEntry)
	if !s.now().Before(e.expires) {
		s.remove(el)
		return nil
	}
	s.lru.MoveToFront(el)
	return e
}

func (s *Sticky) remove(el *list.Element) {
	delete(s.keys, s.lru.Remove(el).(*stickyEntry).key)
}
