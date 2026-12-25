package router

import (
	"container/list"
	"crypto/sha256"
	"encoding/binary"
	"sync"
	"time"
)

// maxPins bounds the pinned conversations kept in memory, across all tenants.
const maxPins = 16384

// State is what the router remembers across configuration reloads: centroids, the tenant-isolated embedding cache, the
// domain of each conversation and the cache counters. Texts, tenants and conversations are only stored as SHA-256 digests.
// Share one State between the successive Routers of a process. It is safe for concurrent use.
type State struct {
	mu        sync.Mutex
	centroids map[centroidKey]*centroidEntry
	gen       uint64 // one per Router built on this State
	cacheMax  int
	vectors   *lru[digest, []float32]
	pins      *lru[digest, pin]
	hits      int64
	misses    int64
}

type digest [sha256.Size]byte

// centroidKey identifies a centroid by what it is computed from, never by the name of its owner.
type centroidKey struct {
	model string
	texts digest
}

type centroidEntry struct {
	vec []float32
	gen uint64
}

type pin struct {
	domain, subdomain string
	used              time.Time
}

// CacheStats are the counters of the embedding cache plus the number of pinned conversations.
type CacheStats struct{ Hits, Misses, Entries, Pins int64 }

// NewState returns an empty State.
func NewState() *State {
	return &State{centroids: map[centroidKey]*centroidEntry{}, vectors: newLRU[digest, []float32](), pins: newLRU[digest, pin]()}
}

// Stats returns a snapshot of the counters.
func (s *State) Stats() CacheStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return CacheStats{Hits: s.hits, Misses: s.misses, Entries: int64(s.vectors.len()), Pins: int64(s.pins.len())}
}

// hashParts is unambiguous: the length prefixes keep tenant "a|b" with model "c" apart from tenant "a" with model "b|c".
func hashParts(parts ...string) digest {
	h := sha256.New()
	var n [8]byte
	for _, p := range parts {
		binary.BigEndian.PutUint64(n[:], uint64(len(p)))
		h.Write(n[:])
		h.Write([]byte(p))
	}
	var d digest
	h.Sum(d[:0])
	return d
}

// attach adopts the limits of a new Router and drops the centroids that neither it nor its predecessor uses. Keeping one
// generation makes a rollback free.
func (s *State) attach(want []centroid, cacheMax int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gen++
	for i := range want {
		if e := s.centroids[want[i].key]; e != nil {
			e.gen = s.gen
		}
	}
	for k, e := range s.centroids {
		if e.gen+1 < s.gen {
			delete(s.centroids, k)
		}
	}
	s.cacheMax = max(cacheMax, 0)
	s.vectors.trim(s.cacheMax)
}

func (s *State) centroid(k centroidKey) []float32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.centroids[k]; e != nil {
		return e.vec
	}
	return nil
}

func (s *State) putCentroid(k centroidKey, v []float32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.centroids[k] = &centroidEntry{vec: v, gen: s.gen}
}

// keepDimensions drops the centroids of a model that have another size and reports whether there were any.
func (s *State) keepDimensions(model string, dims int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	dropped := false
	for k, e := range s.centroids {
		if k.model == model && len(e.vec) != dims {
			delete(s.centroids, k)
			dropped = true
		}
	}
	return dropped
}

// lookup returns the cached vector and counts the hit or miss. A vector of another size is stale: the model changed.
func (s *State) lookup(k digest, dims int) []float32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v, ok := s.vectors.get(k); ok {
		if len(v) == dims {
			s.hits++
			return v
		}
		s.vectors.remove(k)
	}
	s.misses++
	return nil
}

// peek is lookup without counting.
func (s *State) peek(k digest) []float32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, _ := s.vectors.get(k)
	return v
}

func (s *State) putVector(k digest, v []float32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cacheMax > 0 {
		s.vectors.put(k, v)
		s.vectors.trim(s.cacheMax)
	}
}

func (s *State) pinned(k digest, now time.Time, ttl time.Duration) (pin, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.pins.get(k)
	if ok && now.Sub(p.used) >= ttl {
		s.pins.remove(k)
		return pin{}, false
	}
	return p, ok
}

func (s *State) unpin(k digest) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pins.remove(k)
}

func (s *State) putPin(k digest, p pin, ttl time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pins.put(k, p)
	// Recency order is also expiry order, so the expired pins are at the back.
	for {
		old, ok := s.pins.oldest()
		if !ok || p.used.Sub(old.used) < ttl {
			break
		}
		s.pins.dropOldest()
	}
	s.pins.trim(maxPins)
}

// lru is a plain least-recently-used map. The caller locks.
type lru[K comparable, V any] struct {
	order *list.List // front = most recent; values are *lruEntry
	items map[K]*list.Element
}

type lruEntry[K comparable, V any] struct {
	key   K
	value V
}

func newLRU[K comparable, V any]() *lru[K, V] {
	return &lru[K, V]{order: list.New(), items: map[K]*list.Element{}}
}

func (l *lru[K, V]) len() int { return len(l.items) }

func (l *lru[K, V]) get(k K) (v V, ok bool) {
	e := l.items[k]
	if e == nil {
		return v, false
	}
	l.order.MoveToFront(e)
	return e.Value.(*lruEntry[K, V]).value, true
}

func (l *lru[K, V]) put(k K, v V) {
	if e := l.items[k]; e != nil {
		e.Value.(*lruEntry[K, V]).value = v
		l.order.MoveToFront(e)
		return
	}
	l.items[k] = l.order.PushFront(&lruEntry[K, V]{k, v})
}

func (l *lru[K, V]) remove(k K) {
	if e := l.items[k]; e != nil {
		l.order.Remove(e)
		delete(l.items, k)
	}
}

func (l *lru[K, V]) oldest() (v V, ok bool) {
	if e := l.order.Back(); e != nil {
		return e.Value.(*lruEntry[K, V]).value, true
	}
	return v, false
}

func (l *lru[K, V]) dropOldest() {
	if e := l.order.Back(); e != nil {
		l.remove(e.Value.(*lruEntry[K, V]).key)
	}
}

func (l *lru[K, V]) trim(n int) {
	for len(l.items) > n {
		l.dropOldest()
	}
}
