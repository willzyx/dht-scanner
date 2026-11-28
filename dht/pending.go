package dht

import (
	"net/netip"
	"sync"
	"time"
)

type queryKind uint8

const (
	kindSample queryKind = iota // sample_infohashes
	kindLookup                  // get_peers for a queued info hash
	numKinds
)

// query is a request we sent and are still waiting on.
type query struct {
	kind  queryKind
	addr  netip.AddrPort
	reply chan<- []netip.AddrPort // kindLookup only: receives the peers found
	sent  time.Time
}

// pendingQueries maps transaction IDs to outstanding queries and counts them
// per kind, which is what lets the crawler cap its concurrency.
type pendingQueries struct {
	mu     sync.Mutex
	m      map[uint32]query
	next   uint32
	counts [numKinds]int
}

func (p *pendingQueries) add(q query) uint32 {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.m == nil {
		p.m = make(map[uint32]query)
	}
	q.sent = time.Now()
	p.next++
	p.m[p.next] = q
	p.counts[q.kind]++
	return p.next
}

// take removes and returns the query registered under tid.
func (p *pendingQueries) take(tid uint32) (query, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	q, ok := p.m[tid]
	if ok {
		delete(p.m, tid)
		p.counts[q.kind]--
	}
	return q, ok
}

// expire gives up on sample queries sent before cutoff. Lookups are left
// alone: the goroutine waiting on one removes it when its own timer fires.
func (p *pendingQueries) expire(cutoff time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for tid, q := range p.m {
		if q.kind == kindSample && q.sent.Before(cutoff) {
			delete(p.m, tid)
			p.counts[q.kind]--
		}
	}
}

// count returns the number of outstanding queries of each kind.
func (p *pendingQueries) count() (samples, lookups int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.counts[kindSample], p.counts[kindLookup]
}
