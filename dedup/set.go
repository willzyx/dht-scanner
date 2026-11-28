// Package dedup provides a memory-bounded "have I seen this" set.
package dedup

import "sync"

// Set remembers recently added keys. It keeps two generations of at most max
// keys each: when the current one fills up it replaces the previous one, so
// memory stays bounded and the oldest keys are eventually forgotten.
type Set[K comparable] struct {
	mu        sync.Mutex
	cur, prev map[K]struct{}
	max       int
}

// New returns a Set holding between max and 2*max keys once warmed up.
func New[K comparable](max int) *Set[K] {
	return &Set[K]{cur: make(map[K]struct{}), max: max}
}

// Add inserts k and reports whether it was absent.
func (s *Set[K]) Add(k K) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.has(k) {
		return false
	}
	s.cur[k] = struct{}{}
	if len(s.cur) >= s.max {
		s.prev = s.cur
		s.cur = make(map[K]struct{})
	}
	return true
}

// Has reports whether k is remembered.
func (s *Set[K]) Has(k K) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.has(k)
}

// Reset forgets everything.
func (s *Set[K]) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cur = make(map[K]struct{})
	s.prev = nil
}

func (s *Set[K]) has(k K) bool {
	if _, ok := s.cur[k]; ok {
		return true
	}
	_, ok := s.prev[k]
	return ok
}
