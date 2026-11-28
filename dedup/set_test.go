package dedup

import (
	"net/netip"
	"testing"
	"time"
)

func addr(i int) netip.AddrPort {
	ip := netip.AddrFrom4([4]byte{byte(i >> 24), byte(i >> 16), byte(i >> 8), byte(i)})
	return netip.AddrPortFrom(ip, uint16(i%60000+1))
}

func hash(i int) [20]byte {
	var h [20]byte
	for j := range 8 {
		h[j] = byte(i >> (8 * j))
	}
	return h
}

// clock is a hand-wound clock for a Set.
type clock struct{ t time.Time }

func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }

// newSet returns a Set of hashes that reads the returned clock.
func newSet(generations, perGeneration int, period time.Duration) (*Set[[20]byte], *clock) {
	c := &clock{t: time.Unix(1_000_000, 0)}
	s := New[[20]byte](generations, perGeneration, period)
	s.now = func() time.Time { return c.t }
	s.since = c.t
	return s, c
}

// forever is a period no test outlives: the ring turns on fill alone.
const forever = 1000 * time.Hour

// fill adds keys numbered from *next upwards until n of them were accepted,
// and returns the accepted ones. Now and then the filters take a new key for
// a known one; such a key is refused and does not count, which is why tests
// that depend on the ring turning count accepted keys and not attempts.
func fill(s *Set[[20]byte], next *int, n int) []int {
	accepted := make([]int, 0, n)
	for len(accepted) < n {
		if s.Add(hash(*next)) {
			accepted = append(accepted, *next)
		}
		*next++
	}
	return accepted
}

func TestAddReportsNewKeysOnce(t *testing.T) {
	s, _ := newSet(4, 1000, forever)
	if s.Has(hash(1)) {
		t.Error("an empty set claims to have a key")
	}
	if !s.Add(hash(1)) {
		t.Error("the first Add of a key reported it as present")
	}
	if s.Add(hash(1)) {
		t.Error("the second Add of a key reported it as absent")
	}
	if !s.Has(hash(1)) {
		t.Error("Has is false for an added key")
	}
}

// With the ring turning on fill, the last (generations-1)*perGeneration keys
// that were accepted are always remembered: a Bloom filter has no false
// negatives, and a turn wipes only the oldest generation.
func TestNoKeyInsideTheWindowIsForgotten(t *testing.T) {
	const generations, per = 4, 2000
	const window = (generations - 1) * per
	s, _ := newSet(generations, per, forever)

	var accepted []int
	next := 0
	check := func() {
		t.Helper()
		for back := 0; back < window && back < len(accepted); back++ {
			if key := accepted[len(accepted)-1-back]; !s.Has(hash(key)) {
				t.Fatalf("after %d accepted keys, the one %d back is forgotten", len(accepted), back)
			}
		}
	}
	for range 10 {
		// Right after a turn, one key into the new generation, and at the
		// last key before the next turn.
		accepted = append(accepted, fill(s, &next, 1)...)
		check()
		accepted = append(accepted, fill(s, &next, per-2)...)
		check()
		accepted = append(accepted, fill(s, &next, 1)...)
		check()
	}
}

func TestTurningOnFillForgetsOldKeys(t *testing.T) {
	const generations, per = 4, 2000
	s, _ := newSet(generations, per, forever)
	next := 0
	first := fill(s, &next, per)
	fill(s, &next, generations*per)
	// The ring has gone all the way round and wiped the first generation.
	// Only false positives can make its keys look present.
	remembered := 0
	for _, key := range first {
		if s.Has(hash(key)) {
			remembered++
		}
	}
	if remembered > per/100 {
		t.Errorf("%d of %d keys from a full turn ago still look present", remembered, per)
	}
}

// With the ring turning on time, a key lives between (generations-1) and
// generations periods, depending on when in a period it was added.
func TestTurningOnTimeForgetsOldKeys(t *testing.T) {
	const generations = 4
	const period = time.Hour
	s, c := newSet(generations, 100_000, period)

	s.Add(hash(1)) // at the very start of a period
	c.advance(59 * time.Minute)
	s.Add(hash(2)) // at the very end of the same period

	// Three periods after the second key: both must still be there.
	c.advance(2*time.Hour + 59*time.Minute)
	if !s.Has(hash(1)) || !s.Has(hash(2)) {
		t.Fatalf("keys forgotten %v after the first was added, before the ring came round", 3*time.Hour+58*time.Minute)
	}
	// Past four periods since the first: the ring has come round to their
	// generation, and both are gone.
	c.advance(3 * time.Minute)
	if s.Has(hash(1)) || s.Has(hash(2)) {
		t.Error("keys survived a whole turn of the ring")
	}

	// A key is not carried over by being looked up or refused: only Add
	// into the current generation renews it.
	s.Add(hash(3))
	c.advance(period)
	if s.Add(hash(3)) {
		t.Error("a key one period old was reported as absent")
	}
	c.advance(3 * period)
	if s.Has(hash(3)) {
		t.Error("a key that was only looked up outlived its generation")
	}
}

func TestLongIdleForgetsEverything(t *testing.T) {
	s, c := newSet(4, 100_000, time.Hour)
	for i := range 1000 {
		s.Add(hash(i))
	}
	c.advance(100 * time.Hour)
	for i := range 1000 {
		if s.Has(hash(i)) {
			t.Fatalf("key %d survived an idle time of many turns", i)
		}
	}
	// And the set works on from there.
	if !s.Add(hash(1)) || !s.Has(hash(1)) {
		t.Error("the set does not take keys after a long idle time")
	}
	c.advance(3 * time.Hour)
	if !s.Has(hash(1)) {
		t.Error("the periods did not restart from the first use after idling")
	}
}

// Whichever comes first turns the ring: fill within a period, or a period
// without fill.
func TestFillAndTimeCombine(t *testing.T) {
	const per = 1000
	s, c := newSet(4, per, time.Hour)

	// Three generations filled within minutes; the first is still held.
	next := 0
	first := fill(s, &next, per)
	second := fill(s, &next, per)
	fill(s, &next, per)
	c.advance(time.Minute)
	if !s.Has(hash(first[0])) {
		t.Fatal("a key within the window was forgotten")
	}
	// One period later the ring turns on time and comes round to it.
	c.advance(time.Hour)
	if s.Has(hash(first[0])) {
		t.Error("the oldest generation outlived a turn made on time")
	}
	if !s.Has(hash(second[0])) {
		t.Error("the turn on time wiped more than the oldest generation")
	}
}

func TestZeroPeriodTurnsOnFillOnly(t *testing.T) {
	s, c := newSet(4, 1000, 0)
	s.Add(hash(1))
	c.advance(10_000 * time.Hour)
	if !s.Has(hash(1)) {
		t.Error("a set without a period forgot a key with time")
	}
}

func TestFalsePositiveRate(t *testing.T) {
	const generations, per = 4, 25_000
	s, _ := newSet(generations, per, forever)
	// Every generation full to the brim, which is the worst case.
	for i := range generations*per - 1 {
		s.Add(hash(i))
	}
	const probes = 400_000
	wrong := 0
	for i := range probes {
		if s.Has(hash(10_000_000 + i)) {
			wrong++
		}
	}
	rate := float64(wrong) / probes
	t.Logf("false positives with every generation full: %.3f%%", rate*100)
	if rate > 2*falsePositives {
		t.Errorf("false positive rate %.3f%%, want about %.1f%%", rate*100, falsePositives*100)
	}
	if wrong == 0 {
		t.Error("no false positives at all: the filters are larger than intended")
	}
}

func TestReset(t *testing.T) {
	s, _ := newSet(4, 100, forever)
	for i := range 350 {
		s.Add(hash(i))
	}
	s.Reset()
	for i := range 350 {
		if s.Has(hash(i)) {
			t.Fatalf("key %d survived Reset", i)
		}
	}
	if !s.Add(hash(1)) {
		t.Error("Add after Reset reported the key as present")
	}
}

func TestNewRejectsNonsense(t *testing.T) {
	for _, args := range [][2]int{{1, 100}, {0, 100}, {4, 0}} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("New(%d, %d) did not panic", args[0], args[1])
				}
			}()
			New[int](args[0], args[1], time.Hour)
		}()
	}
}

// The sizes the crawler uses must stay small: this is why the set is a ring
// of Bloom filters and not a map.
func TestFootprint(t *testing.T) {
	nodes := New[netip.AddrPort](4, 250_000, 2*time.Hour)
	hashes := New[[20]byte](4, 25_000, 30*time.Minute)
	t.Logf("node set: %.2f MB, hash set: %.2f MB, %d bit positions per key",
		float64(nodes.Bytes())/1e6, float64(hashes.Bytes())/1e6, nodes.k)
	if nodes.Bytes() > 2_500_000 {
		t.Errorf("the node set takes %d bytes, want under 2.5 MB", nodes.Bytes())
	}
	if hashes.Bytes() > 300_000 {
		t.Errorf("the hash set takes %d bytes, want under 300 KB", hashes.Bytes())
	}
	// It works with the key type the crawler uses for nodes too.
	if !nodes.Add(addr(1)) || nodes.Add(addr(1)) || !nodes.Has(addr(1)) || nodes.Has(addr(2)) {
		t.Error("the node set does not tell addresses apart")
	}
}
