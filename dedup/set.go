// Package dedup provides a memory-bounded "have I seen this" set that forgets
// what it was told long ago.
//
// The set is a ring of Bloom filters. Keys are written into the current one
// and looked up in all of them. When the current filter has taken its share of
// keys, or has been current for long enough, the ring turns: the oldest filter
// is wiped and becomes the current one. That is how keys are forgotten, a
// generation at a time, in memory that never grows.
//
// A Bloom filter never forgets a key it was just given, but it may claim to
// remember one it was not: with every filter full, about one unseen key in
// five hundred is reported as seen. For a crawler that is a fair price. A node
// or a hash wrongly taken for a known one is merely skipped until the ring has
// turned past it, and in exchange a key costs two bytes instead of the hundred
// a map entry takes.
package dedup

import (
	"hash/maphash"
	"math"
	"sync"
	"time"
)

// falsePositives is the rate of the whole ring when every filter is full.
// Each filter is sized for its share of it.
const falsePositives = 0.002

// Set remembers recently added keys. It is safe for concurrent use.
type Set[K comparable] struct {
	mu   sync.Mutex
	ring [][]uint64 // one bit array per generation, all of the same length
	cur  int        // index of the filter being written to
	bits uint64     // length of each array in bits
	k    uint64     // bit positions set per key

	added         int       // keys added to the current filter
	since         time.Time // when the current filter became current
	perGeneration int
	period        time.Duration

	// The seed is random per process, so nobody outside can craft keys that
	// collide in the filters.
	seed maphash.Seed
	now  func() time.Time // the clock; replaced in tests
}

// New returns a Set made of generations filters. The ring turns when
// perGeneration keys have been added to the current filter or period has
// passed since it became current, whichever comes first; a period of zero
// leaves only the first condition.
//
// A key is therefore remembered for at least (generations-1)*period and at
// most generations*period, unless keys arrive fast enough to fill the filters
// sooner: then it is remembered until between (generations-1)*perGeneration
// and generations*perGeneration further keys have been added.
func New[K comparable](generations, perGeneration int, period time.Duration) *Set[K] {
	if generations < 2 || perGeneration < 1 {
		panic("dedup: need at least two generations and room for a key in each")
	}
	// The standard sizing of a Bloom filter for n keys at rate p:
	// bits = -n * ln(p) / ln(2)^2, positions per key = log2(1/p).
	p := falsePositives / float64(generations)
	bits := uint64(math.Ceil(-float64(perGeneration) * math.Log(p) / (math.Ln2 * math.Ln2)))
	words := (bits + 63) / 64

	s := &Set[K]{
		ring:          make([][]uint64, generations),
		bits:          words * 64,
		k:             uint64(math.Round(-math.Log2(p))),
		perGeneration: perGeneration,
		period:        period,
		seed:          maphash.MakeSeed(),
		now:           time.Now,
	}
	for i := range s.ring {
		s.ring[i] = make([]uint64, words)
	}
	s.since = s.now()
	return s
}

// Add inserts k and reports whether it was absent. A false report of "already
// there" is possible, see the package comment; a false "absent" is not.
//
// A key that is reported as present is not written again, so how long a key
// is remembered counts from when it was first added, not from when it was
// last seen. That is what the crawler wants: a node met again and again must
// still become due for another visit.
func (s *Set[K]) Add(k K) bool {
	h1, h2 := s.hash(k)
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.catchUp(now)
	if s.has(h1, h2) {
		return false
	}
	filter := s.ring[s.cur]
	for i := range s.k {
		bit := (h1 + i*h2) % s.bits
		filter[bit/64] |= 1 << (bit % 64)
	}
	s.added++
	if s.added >= s.perGeneration {
		s.turn()
		s.since = now
	}
	return true
}

// Has reports whether k is remembered, with the same caveat as Add.
func (s *Set[K]) Has(k K) bool {
	h1, h2 := s.hash(k)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.catchUp(s.now())
	return s.has(h1, h2)
}

// Reset forgets everything.
func (s *Set[K]) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.wipe(s.now())
}

// Bytes returns the memory the filters occupy. It does not change as keys
// are added.
func (s *Set[K]) Bytes() int {
	return len(s.ring) * len(s.ring[0]) * 8
}

// catchUp turns the ring once for every period that has passed since the
// current filter became current. There is no timer: the turns are made up
// for whenever the set is next used.
func (s *Set[K]) catchUp(now time.Time) {
	if s.period <= 0 {
		return
	}
	elapsed := now.Sub(s.since)
	if elapsed < s.period {
		return
	}
	if elapsed >= time.Duration(len(s.ring))*s.period {
		// Idle for a whole turn of the ring: nothing in it is recent enough.
		s.wipe(now)
		return
	}
	for ; elapsed >= s.period; elapsed -= s.period {
		s.turn()
		s.since = s.since.Add(s.period)
	}
}

// turn makes the oldest filter the current one, forgetting what it held.
func (s *Set[K]) turn() {
	s.cur = (s.cur + 1) % len(s.ring)
	clear(s.ring[s.cur])
	s.added = 0
}

func (s *Set[K]) wipe(now time.Time) {
	for _, filter := range s.ring {
		clear(filter)
	}
	s.added = 0
	s.since = now
}

func (s *Set[K]) has(h1, h2 uint64) bool {
	// Newest first: a key seen again is most often one seen recently.
	for i := range s.ring {
		filter := s.ring[(s.cur-i+len(s.ring))%len(s.ring)]
		if s.test(filter, h1, h2) {
			return true
		}
	}
	return false
}

func (s *Set[K]) test(filter []uint64, h1, h2 uint64) bool {
	for i := range s.k {
		bit := (h1 + i*h2) % s.bits
		if filter[bit/64]&(1<<(bit%64)) == 0 {
			return false
		}
	}
	return true
}

// hash returns the two values the bit positions of k are derived from, as
// h1 + i*h2 (Kirsch and Mitzenmacher). The second is the first put through a
// mixer and made odd, so that the positions spread over the whole array.
func (s *Set[K]) hash(k K) (h1, h2 uint64) {
	h1 = maphash.Comparable(s.seed, k)
	h2 = h1
	h2 ^= h2 >> 33
	h2 *= 0xff51afd7ed558ccd
	h2 ^= h2 >> 33
	h2 *= 0xc4ceb9fe1a85ec53
	h2 ^= h2 >> 33
	return h1, h2 | 1
}
