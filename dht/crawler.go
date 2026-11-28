// Package dht implements a passive BitTorrent Mainline DHT crawler (BEP 5).
//
// The crawler keeps no routing table. It walks the network asking every node
// for a sample of the info hashes it stores (BEP 51) and puts the new ones on
// a queue. The consumer of that queue asks the node a hash came from for the
// torrent's peers. The crawler also introduces itself as a close neighbour of
// every node it meets and queues the torrents from the announce_peer queries
// that other nodes send it as a result.
//
// The crawl is paced by its two queues: it stops visiting nodes while the hash
// queue is over its threshold and stops taking in nodes while the node queue
// is over its own.
package dht

import (
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/binary"
	"fmt"
	"log"
	"net"
	"net/netip"
	"strconv"
	"sync/atomic"
	"time"

	"dht-scanner/bencode"
	"dht-scanner/dedup"
)

// DefaultBootstrap lists the well-known entry points into the Mainline DHT.
var DefaultBootstrap = []string{
	"router.bittorrent.com:6881",
	"dht.transmissionbt.com:6881",
	"router.utorrent.com:6881",
	"dht.libtorrent.org:25401",
}

const (
	// The crawler's two memories are rings of filters, see dedup.Set. Each
	// forgets a quarter of what it holds whenever its current filter fills
	// up or its period ends, whichever comes first.
	memoryGenerations = 4
	// Visited nodes are forgotten after 6 to 8 hours: a node's sample of
	// hashes is refreshed at least every 6 hours (BEP 51), so by then it is
	// worth another visit.
	seenPerGeneration = 250_000
	seenPeriod        = 2 * time.Hour
	// Queued hashes are forgotten after an hour and a half to two. That is
	// when a hash whose download failed gets another try.
	queuedPerGeneration = 25_000
	queuedPeriod        = 30 * time.Minute
	// maxPeersPerLookup bounds the peers kept from one get_peers reply.
	maxPeersPerLookup = 8
	// minPeerPort is the lowest port a peer is connected to. BitTorrent
	// clients do not listen on the ports below it, mail and SSH servers do,
	// and the address of a peer is whatever a stranger says it is.
	minPeerPort = 1024
	// maxSamplesPerReply bounds the hashes taken from one sample reply. Nodes
	// send about twenty, and seventy is all that fits in a packet that is not
	// fragmented. Without a bound a single 64 KB reply would fill the whole
	// hash queue with hashes of its sender's choosing.
	maxSamplesPerReply = 100
	// Honest replies carry 8 nodes. Capping what we accept limits how many
	// packets a single (possibly spoofed) reply can make us send.
	maxNodesPerReply = 16
	bootstrapEvery   = 5 * time.Second

	defaultNodeQueue    = 1024
	defaultHashQueue    = 1024
	defaultMaxCrawl     = 16
	defaultReplyTimeout = 5 * time.Second
	// hashCeiling times the hash queue threshold is where the queue stops
	// growing. Normal operation overshoots the threshold only by the replies
	// already in flight; the ceiling exists so that a flood of announces
	// cannot exhaust memory.
	hashCeiling = 4
)

// Candidate is a torrent waiting in the hash queue for its metadata to be
// downloaded.
type Candidate struct {
	InfoHash [20]byte
	// Source is the node that listed the hash; Peers asks it who has the
	// torrent.
	Source Node
	// Known holds peers that are already known, which is the case for
	// torrents learnt from an announce_peer query.
	Known []netip.AddrPort
}

// Config configures a Crawler.
//
// The two queue sizes are thresholds, not capacities: they tell the crawler
// when to slow down, and nothing is discarded because one was crossed.
type Config struct {
	// Addr is the UDP listen address, e.g. ":6881".
	Addr string
	// Rate is the highest number of nodes visited per second.
	Rate int
	// NodeQueue is the number of known but unvisited nodes above which the
	// crawler stops taking in new ones. Zero means 1024.
	NodeQueue int
	// HashQueue is the number of queued candidates at which the crawler stops
	// visiting nodes; it resumes once the consumer has brought the queue back
	// under it. Zero means 1024.
	HashQueue int
	// MaxCrawl caps the nodes being visited at once, that is the sample
	// queries awaiting a reply. Zero means 16.
	MaxCrawl int
	// ReplyTimeout is how long a query waits for its reply before the node is
	// given up on and the slot is freed. Zero means five seconds.
	ReplyTimeout time.Duration
	// Want, if set, decides whether a discovered info hash should be queued.
	// Returning false for torrents that are already known keeps them out. It
	// runs on the read loop and must not block.
	Want func(infoHash [20]byte) bool
	// Bootstrap overrides DefaultBootstrap when non-nil.
	Bootstrap []string
	// AllowPrivate accepts private and loopback addresses. For tests and labs.
	AllowPrivate bool
}

// Stats are monotonically increasing counters.
type Stats struct {
	PacketsIn        atomic.Uint64
	PacketsOut       atomic.Uint64
	Nodes            atomic.Uint64 // nodes added to the node queue
	GetPeers         atomic.Uint64 // get_peers queries received
	Announces        atomic.Uint64 // valid announce_peer queries received
	BadTokens        atomic.Uint64
	Samples          atomic.Uint64 // info hashes taken from BEP 51 samples
	Queued           atomic.Uint64 // of those and of announces, new and queued
	Overflow         atomic.Uint64 // candidates refused at the hash ceiling
	Blocked          atomic.Uint64 // packets not sent to a non-public address
	Lookups          atomic.Uint64 // get_peers queries sent by Peers
	LookupsWithPeers atomic.Uint64 // of those, answered with at least one peer
}

// Crawler is a DHT crawler. Create one with New and start it with Run.
type Crawler struct {
	Stats Stats

	cfg     Config
	conn    *net.UDPConn
	id      ID
	secret  [16]byte
	nodes   chan Node      // node queue
	hashes  chan Candidate // hash queue
	seen    *dedup.Set[netip.AddrPort]
	queued  *dedup.Set[ID] // hashes recently put on the hash queue
	pending pendingQueries
	pause   *pause
	sent    atomic.Uint64  // nodes taken from the node queue
	local   []netip.Prefix // networks this host is attached to
}

// New binds the UDP socket. The crawler does nothing until Run is called.
func New(cfg Config) (*Crawler, error) {
	if cfg.Rate <= 0 {
		return nil, fmt.Errorf("dht: rate must be positive, got %d", cfg.Rate)
	}
	if cfg.Bootstrap == nil {
		cfg.Bootstrap = DefaultBootstrap
	}
	if cfg.NodeQueue == 0 {
		cfg.NodeQueue = defaultNodeQueue
	}
	if cfg.HashQueue == 0 {
		cfg.HashQueue = defaultHashQueue
	}
	if cfg.MaxCrawl == 0 {
		cfg.MaxCrawl = defaultMaxCrawl
	}
	if cfg.NodeQueue < 1 || cfg.HashQueue < 1 || cfg.MaxCrawl < 1 {
		return nil, fmt.Errorf("dht: node queue, hash queue and max crawl must be positive, got %d, %d and %d",
			cfg.NodeQueue, cfg.HashQueue, cfg.MaxCrawl)
	}
	if cfg.ReplyTimeout == 0 {
		cfg.ReplyTimeout = defaultReplyTimeout
	}
	laddr, err := net.ResolveUDPAddr("udp4", cfg.Addr)
	if err != nil {
		return nil, err
	}
	conn, err := net.ListenUDP("udp4", laddr)
	if err != nil {
		return nil, err
	}
	// Bursts of replies overflow the default buffer; a failure here only costs
	// some dropped packets, so it is not fatal.
	_ = conn.SetReadBuffer(4 << 20)

	c := &Crawler{
		cfg:  cfg,
		conn: conn,
		// Nodes are taken in a reply at a time and only while the queue is
		// under its threshold, so this capacity is never exceeded.
		nodes:  make(chan Node, cfg.NodeQueue+maxNodesPerReply),
		hashes: make(chan Candidate, cfg.HashQueue*hashCeiling),
		seen:   dedup.New[netip.AddrPort](memoryGenerations, seenPerGeneration, seenPeriod),
		queued: dedup.New[ID](memoryGenerations, queuedPerGeneration, queuedPeriod),
		pause:  newPause(),
		local:  localNetworks(),
	}
	if _, err := rand.Read(c.id[:]); err != nil {
		conn.Close()
		return nil, err
	}
	if _, err := rand.Read(c.secret[:]); err != nil {
		conn.Close()
		return nil, err
	}
	return c, nil
}

// LocalAddr returns the bound UDP address.
func (c *Crawler) LocalAddr() *net.UDPAddr { return c.conn.LocalAddr().(*net.UDPAddr) }

// ID returns the crawler's own node ID.
func (c *Crawler) ID() ID { return c.id }

// Next takes the next candidate off the hash queue, waiting for one if the
// queue is empty. The crawl stops visiting nodes while the queue holds
// HashQueue candidates or more, so the callers of Next set the pace of the
// whole crawler. While the crawler is paused Next hands out nothing; it
// returns false only when ctx is done.
func (c *Crawler) Next(ctx context.Context) (Candidate, bool) {
	for {
		paused, running, stopped := c.pause.state()
		if paused {
			select {
			case <-ctx.Done():
				return Candidate{}, false
			case <-running:
			}
			continue
		}
		select {
		case <-ctx.Done():
			return Candidate{}, false
		case <-stopped:
			// Paused while waiting: go back to waiting for the resume.
		case cand := <-c.hashes:
			return cand, true
		}
	}
}

// SetPaused stops or resumes the taking of new work. While paused the crawler
// visits no further nodes and Next hands out no candidates; what is already
// under way is finished, both queues are kept as they are, and queries from
// other nodes are still answered. Resuming continues where it stopped.
func (c *Crawler) SetPaused(paused bool) { c.pause.set(paused) }

// Paused reports whether the crawler is paused.
func (c *Crawler) Paused() bool { return c.pause.isPaused() }

// NodeQueueLen returns the number of nodes waiting to be visited.
func (c *Crawler) NodeQueueLen() int { return len(c.nodes) }

// HashQueueLen returns the number of candidates waiting for the consumer.
func (c *Crawler) HashQueueLen() int { return len(c.hashes) }

// Pending returns the number of queries currently awaiting a reply: those
// visiting nodes and the peer lookups.
func (c *Crawler) Pending() (crawl, lookups int) {
	return c.pending.count()
}

// Peers returns peers that have the candidate's torrent, asking the node that
// listed it. An empty result means the node did not answer in time or no
// longer knows any peers. Lookups are not limited here: each caller waits for
// one reply at most, so the number of callers is the limit.
func (c *Crawler) Peers(ctx context.Context, cand Candidate) ([]netip.AddrPort, error) {
	if len(cand.Known) > 0 {
		return cand.Known, nil
	}
	reply := make(chan []netip.AddrPort, 1)
	tid := c.pending.add(query{kind: kindLookup, addr: cand.Source.Addr, reply: reply})
	c.send(getPeersQuery(tid, neighborID(cand.Source.ID, c.id), cand.InfoHash), cand.Source.Addr)
	c.Stats.Lookups.Add(1)

	timer := time.NewTimer(c.cfg.ReplyTimeout)
	defer timer.Stop()
	select {
	case peers := <-reply:
		if len(peers) > 0 {
			c.Stats.LookupsWithPeers.Add(1)
		}
		return peers, nil
	case <-timer.C:
		c.pending.take(tid)
		return nil, nil
	case <-ctx.Done():
		c.pending.take(tid)
		return nil, ctx.Err()
	}
}

// sampleBudget returns how many more nodes may be visited right now: none
// while the crawler is paused or the hash queue is at its threshold, otherwise
// whatever is left of MaxCrawl.
func (c *Crawler) sampleBudget() int {
	if c.Paused() || len(c.hashes) >= c.cfg.HashQueue {
		return 0
	}
	samples, _ := c.pending.count()
	return c.cfg.MaxCrawl - samples
}

// Run crawls until ctx is cancelled, then closes the socket and returns nil.
func (c *Crawler) Run(ctx context.Context) error {
	stop := context.AfterFunc(ctx, func() { c.conn.Close() })
	defer stop()
	defer c.conn.Close()

	go c.sendLoop(ctx)
	go c.bootstrapLoop(ctx)

	buf := make([]byte, 65536)
	for {
		n, from, err := c.conn.ReadFromUDPAddrPort(buf)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		c.Stats.PacketsIn.Add(1)
		c.handle(buf[:n], netip.AddrPortFrom(from.Addr().Unmap(), from.Port()))
	}
}

// sendLoop visits queued nodes, as fast as the configured rate allows and only
// while sampleBudget permits.
func (c *Crawler) sendLoop(ctx context.Context) {
	tick := time.NewTicker(time.Second / ticksPerSecond)
	defer tick.Stop()
	var credit int
	// Checking ten times per timeout keeps a slot from outliving it by much.
	expire := time.NewTicker(min(max(c.cfg.ReplyTimeout/10, 50*time.Millisecond), time.Second))
	defer expire.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-expire.C:
			c.pending.expire(time.Now().Add(-c.cfg.ReplyTimeout))
			continue
		case <-tick.C:
		}
	drain:
		for range min(tickQuota(c.cfg.Rate, &credit), c.sampleBudget()) {
			select {
			case n := <-c.nodes:
				c.sent.Add(1)
				tid := c.pending.add(query{kind: kindSample, addr: n.Addr})
				c.send(sampleQuery(tid, neighborID(n.ID, c.id), randomID()), n.Addr)
			default:
				break drain
			}
		}
	}
}

// ticksPerSecond is how often sendLoop wakes up to visit nodes.
const ticksPerSecond = 100

// tickQuota returns how many nodes one tick may visit at the given rate per
// second. A rate is seldom a multiple of the ticks in a second; what does not
// divide is kept in credit for the ticks to come, so that over a second the
// quotas add up to the rate exactly.
func tickQuota(rate int, credit *int) int {
	*credit += rate
	n := *credit / ticksPerSecond
	*credit %= ticksPerSecond
	return n
}

// bootstrapLoop seeds the crawl and re-seeds it whenever it runs dry. A
// crawler that starts paused is seeded by the first check after it resumes.
func (c *Crawler) bootstrapLoop(ctx context.Context) {
	if c.sampleBudget() > 0 {
		c.bootstrap(ctx)
	}
	tick := time.NewTicker(bootstrapEvery)
	defer tick.Stop()
	var lastSent uint64
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		sent := c.sent.Load()
		if sent == lastSent && len(c.nodes) == 0 && c.sampleBudget() > 0 {
			// Nothing left to query: every node we hear about is already in
			// the seen set. Forget them so the crawl can start over.
			c.seen.Reset()
			c.bootstrap(ctx)
		}
		lastSent = sent
	}
}

func (c *Crawler) bootstrap(ctx context.Context) {
	for _, hostport := range c.cfg.Bootstrap {
		host, portStr, err := net.SplitHostPort(hostport)
		if err != nil {
			log.Printf("dht: bad bootstrap address %q: %v", hostport, err)
			continue
		}
		port, err := strconv.ParseUint(portStr, 10, 16)
		if err != nil {
			log.Printf("dht: bad bootstrap address %q: %v", hostport, err)
			continue
		}
		lctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		ips, err := net.DefaultResolver.LookupNetIP(lctx, "ip4", host)
		cancel()
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("dht: resolving bootstrap node %s: %v", host, err)
			}
			continue
		}
		for _, ip := range ips {
			c.send(findNodeQuery(c.id, randomID()), netip.AddrPortFrom(ip.Unmap(), uint16(port)))
		}
	}
}

// send is the only place a UDP packet leaves the crawler, which makes its
// address check the last line of defence: whatever a remote node or a DNS
// answer claimed, nothing goes to a private, reserved or local address.
func (c *Crawler) send(pkt []byte, to netip.AddrPort) {
	if !c.usable(to) {
		c.Stats.Blocked.Add(1)
		return
	}
	if _, err := c.conn.WriteToUDPAddrPort(pkt, to); err == nil {
		c.Stats.PacketsOut.Add(1)
	}
}

// usable reports whether addr may be contacted: a public IPv4 address outside
// the networks this host is attached to, with a real port.
func (c *Crawler) usable(addr netip.AddrPort) bool {
	ip := addr.Addr()
	if addr.Port() == 0 || !ip.Is4() {
		return false
	}
	if c.cfg.AllowPrivate {
		return true
	}
	return isPublic(ip, c.local)
}

func (c *Crawler) handle(pkt []byte, from netip.AddrPort) {
	if !c.usable(from) {
		return
	}
	msg, _, err := bencode.DecodeDict(pkt)
	if err != nil {
		return
	}
	switch y, _ := bencode.Str(msg, "y"); y {
	case "r":
		c.handleReply(msg, from)
	case "q":
		c.handleQuery(msg, from)
	}
}

func (c *Crawler) handleReply(msg bencode.Dict, from netip.AddrPort) {
	r := bencode.Sub(msg, "r")
	nodes, _ := bencode.Str(r, "nodes")
	c.addNodes(parseCompactNodes(nodes, maxNodesPerReply))

	// Samples and peers are accepted only as the answer to a query of ours,
	// from the node we sent it to.
	tid, _ := bencode.Str(msg, "t")
	if len(tid) != 4 {
		return
	}
	q, ok := c.pending.take(binary.BigEndian.Uint32([]byte(tid)))
	if !ok || q.addr != from {
		return
	}
	switch q.kind {
	case kindSample:
		samples, _ := bencode.Str(r, "samples")
		if remote, ok := idArg(r, "id"); ok {
			c.handleSamples(samples, Node{ID: remote, Addr: from})
		}
	case kindLookup:
		q.reply <- c.parsePeers(r) // buffered: Peers may have given up already
	}
}

// handleSamples queues the hashes of a BEP 51 sample, the first
// maxSamplesPerReply of them. The node that sent them took them from its own
// announce store, so it is remembered as the place to ask for peers; no
// iterative lookup is needed.
func (c *Crawler) handleSamples(samples string, source Node) {
	n := min(len(samples)/len(ID{}), maxSamplesPerReply)
	c.Stats.Samples.Add(uint64(n))
	for i := range n {
		var ih ID
		copy(ih[:], samples[i*len(ih):])
		c.enqueue(Candidate{InfoHash: ih, Source: source})
	}
}

// enqueue puts a candidate on the hash queue unless it is unwanted or was
// queued recently.
func (c *Crawler) enqueue(cand Candidate) {
	if c.cfg.Want != nil && !c.cfg.Want(cand.InfoHash) {
		return
	}
	if !c.queued.Add(cand.InfoHash) {
		return
	}
	select {
	case c.hashes <- cand:
		c.Stats.Queued.Add(1)
	default:
		c.Stats.Overflow.Add(1)
	}
}

func (c *Crawler) parsePeers(r bencode.Dict) []netip.AddrPort {
	values, _ := r["values"].([]any)
	var peers []netip.AddrPort
	for _, v := range values {
		s, _ := v.(string)
		if peer, ok := parseCompactPeer(s); ok && peer.Port() >= minPeerPort && c.usable(peer) {
			peers = append(peers, peer)
			if len(peers) == maxPeersPerLookup {
				break
			}
		}
	}
	return peers
}

// addNodes puts unseen nodes on the node queue. While the queue is over its
// threshold nothing is taken in; such nodes are not marked as seen either, so
// they are picked up when they are heard of again.
func (c *Crawler) addNodes(nodes []Node) {
	if len(c.nodes) >= c.cfg.NodeQueue {
		return
	}
	for _, n := range nodes {
		if !c.usable(n.Addr) || !c.seen.Add(n.Addr) {
			continue
		}
		c.Stats.Nodes.Add(1)
		c.nodes <- n // never blocks, see the capacity chosen in New
	}
}

func (c *Crawler) handleQuery(msg bencode.Dict, from netip.AddrPort) {
	tid, ok := bencode.Str(msg, "t")
	if !ok || len(tid) > 32 {
		return
	}
	args := bencode.Sub(msg, "a")
	sender, ok := idArg(args, "id")
	if !ok {
		return
	}
	// A node that queries us is alive and reachable: worth visiting.
	c.addNodes([]Node{{ID: sender, Addr: from}})

	near := neighborID(sender, c.id)
	switch q, _ := bencode.Str(msg, "q"); q {
	case "ping":
		c.send(reply(tid, bencode.Dict{"id": near[:]}), from)

	case "find_node":
		c.send(reply(tid, bencode.Dict{"id": near[:], "nodes": ""}), from)

	case "get_peers":
		ih, ok := idArg(args, "info_hash")
		if !ok {
			return
		}
		c.Stats.GetPeers.Add(1)
		// Claim to be close to the info hash so the peer announces to us.
		id := neighborID(ih, c.id)
		c.send(reply(tid, bencode.Dict{
			"id":    id[:],
			"token": c.token(from.Addr()),
			"nodes": "",
		}), from)

	case "announce_peer":
		ih, ok := idArg(args, "info_hash")
		if !ok {
			return
		}
		// The token proves the sender received our get_peers reply at this
		// IP, so a spoofed announce cannot point us at a third party.
		if tok, _ := bencode.Str(args, "token"); tok != c.token(from.Addr()) {
			c.Stats.BadTokens.Add(1)
			return
		}
		c.send(reply(tid, bencode.Dict{"id": near[:]}), from)

		port := int64(from.Port())
		if implied, _ := bencode.Int(args, "implied_port"); implied == 0 {
			port, _ = bencode.Int(args, "port")
		}
		if port < minPeerPort || port > 65535 {
			return
		}
		c.Stats.Announces.Add(1)
		c.enqueue(Candidate{InfoHash: ih, Known: []netip.AddrPort{netip.AddrPortFrom(from.Addr(), uint16(port))}})

	default:
		c.send(errorReply(tid, 204, "Method Unknown"), from)
	}
}

// token derives the announce token handed out to ip in get_peers replies.
func (c *Crawler) token(ip netip.Addr) string {
	h := sha1.New()
	h.Write(c.secret[:])
	h.Write(ip.AsSlice())
	return string(h.Sum(nil)[:4])
}

func idArg(args bencode.Dict, key string) (ID, bool) {
	var id ID
	s, ok := bencode.Str(args, key)
	if !ok || len(s) != len(id) {
		return id, false
	}
	copy(id[:], s)
	return id, true
}
