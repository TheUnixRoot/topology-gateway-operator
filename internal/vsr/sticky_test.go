package vsr

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestSticky(t *testing.T) {
	now := time.Unix(1000, 0)
	s := NewSticky(2, time.Minute)
	s.now = func() time.Time { return now }
	want := func(key, tier string) {
		t.Helper()
		if got := s.Get(key); got != tier {
			t.Errorf("Get(%q) = %q, want %q", key, got, tier)
		}
	}
	want("a", "")
	s.Put("a", "xl")
	s.Put("a", "s") // never lowers
	want("a", "xl")
	s.Put("a", "xxl")
	want("a", "xxl")
	s.Put("a", "nonsense")
	s.Put("", "xl")
	want("a", "xxl")
	want("", "")

	now = now.Add(59 * time.Second)
	want("a", "xxl")
	s.Put("a", "base") // renews it
	now = now.Add(59 * time.Second)
	want("a", "xxl")
	now = now.Add(time.Second)
	want("a", "")
	s.Put("a", "base") // an expired tier is not inherited
	want("a", "base")

	s.Put("b", "xl")
	want("a", "base") // a is now the most recent
	s.Put("c", "xl")
	want("b", "")
	want("a", "base")
	want("c", "xl")
	if len(s.keys) != 2 || s.lru.Len() != 2 {
		t.Errorf("%d keys, %d entries", len(s.keys), s.lru.Len())
	}
}

func TestStickyDisabled(t *testing.T) {
	for _, s := range []*Sticky{NewSticky(0, time.Minute), NewSticky(10, 0), NewSticky(-1, -1)} {
		if s.Put("a", "xl"); s.Get("a") != "" || len(s.keys) != 0 {
			t.Error("a disabled store must stay empty")
		}
	}
}

func TestStickyConcurrent(t *testing.T) {
	s := NewSticky(50, time.Minute)
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			for i := range 2000 {
				k := fmt.Sprint((i * (g + 1)) % 120)
				s.Put(k, []string{"s", "base", "xl", "xxl"}[i%4])
				s.Get(k)
			}
		})
	}
	wg.Wait()
	if len(s.keys) != s.lru.Len() || s.lru.Len() > 50 {
		t.Errorf("%d keys, %d entries", len(s.keys), s.lru.Len())
	}
}
