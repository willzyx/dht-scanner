package dht

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"dht-scanner/bencode"
)

func TestParseCompactNodes(t *testing.T) {
	id1, id2 := strings.Repeat("a", 20), strings.Repeat("b", 20)
	in := id1 + "\x01\x02\x03\x04\x1a\xe1" + id2 + "\x05\x06\x07\x08\x00\x50" + "partial"

	nodes := parseCompactNodes(in, 16)
	if len(nodes) != 2 {
		t.Fatalf("got %d nodes, want 2", len(nodes))
	}
	if got, want := nodes[0].Addr.String(), "1.2.3.4:6881"; got != want {
		t.Errorf("node 0 addr = %s, want %s", got, want)
	}
	if got, want := nodes[1].Addr.String(), "5.6.7.8:80"; got != want {
		t.Errorf("node 1 addr = %s, want %s", got, want)
	}
	if string(nodes[1].ID[:]) != id2 {
		t.Errorf("node 1 id = %q, want %q", nodes[1].ID[:], id2)
	}
	if got := parseCompactNodes(in, 1); len(got) != 1 {
		t.Errorf("max=1 returned %d nodes", len(got))
	}
}

func TestTickQuotaAddsUpToTheRate(t *testing.T) {
	for _, rate := range []int{1, 7, 99, 100, 150, 250, 500, 1234} {
		var credit, sent int
		for range 3 * ticksPerSecond {
			n := tickQuota(rate, &credit)
			if n > rate/ticksPerSecond+1 {
				t.Fatalf("rate %d: %d nodes in one tick", rate, n)
			}
			sent += n
		}
		if sent != 3*rate {
			t.Errorf("rate %d: %d nodes in three seconds, want %d", rate, sent, 3*rate)
		}
	}
}

func TestNeighborID(t *testing.T) {
	var target, own ID
	copy(target[:], strings.Repeat("t", 20))
	copy(own[:], strings.Repeat("o", 20))
	got := neighborID(target, own)
	if want := strings.Repeat("t", 15) + strings.Repeat("o", 5); string(got[:]) != want {
		t.Errorf("got %q, want %q", got[:], want)
	}
}

func TestUsableRejectsNonPublicAddresses(t *testing.T) {
	c := &Crawler{local: []netip.Prefix{netip.MustParsePrefix("203.0.114.0/24")}}
	cases := map[string]bool{
		"8.8.8.8:6881":         true,
		"8.8.8.8:0":            false, // no port
		"0.0.0.0:6881":         false,
		"0.1.2.3:6881":         false,
		"10.0.0.1:6881":        false,
		"100.64.0.1:6881":      false, // carrier-grade NAT, VPN meshes
		"100.127.255.254:6881": false,
		"100.128.0.1:6881":     true, // just past the shared range
		"127.0.0.1:6881":       false,
		"127.200.0.1:6881":     false,
		"169.254.169.254:80":   false, // cloud metadata
		"172.16.0.1:6881":      false,
		"172.31.255.254:6881":  false,
		"172.32.0.1:6881":      true, // just past the private range
		"192.0.0.1:6881":       false,
		"192.0.2.1:6881":       false,
		"192.88.99.1:6881":     false,
		"192.168.1.1:6881":     false,
		"198.18.0.1:6881":      false,
		"198.19.255.254:6881":  false,
		"198.51.100.1:6881":    false,
		"203.0.113.1:6881":     false,
		"224.0.0.1:6881":       false,
		"239.255.255.250:1900": false,
		"240.0.0.1:6881":       false,
		"255.255.255.255:6881": false,
		"203.0.114.7:6881":     false, // a network this host is attached to
		"203.0.115.7:6881":     true,
		"[2001:db8::1]:6881":   false,
		"[::1]:6881":           false,
	}
	for addr, want := range cases {
		if got := c.usable(netip.MustParseAddrPort(addr)); got != want {
			t.Errorf("usable(%s) = %v, want %v", addr, got, want)
		}
	}
}

func TestLocalNetworksAreSaneIPv4Prefixes(t *testing.T) {
	for _, p := range localNetworks() {
		if !p.Addr().Is4() || p.Bits() < 8 {
			t.Errorf("localNetworks returned %v, want IPv4 prefixes of /8 or longer", p)
		}
	}
}

// Whatever address reaches send, a packet to a non-public one never leaves.
func TestSendRefusesNonPublicAddresses(t *testing.T) {
	c, err := New(Config{Addr: "127.0.0.1:0", Rate: 100, Bootstrap: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.conn.Close()

	target, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()

	c.send([]byte("probe"), target.LocalAddr().(*net.UDPAddr).AddrPort())
	expectSilence(t, target, 200*time.Millisecond)
	if blocked, sent := c.Stats.Blocked.Load(), c.Stats.PacketsOut.Load(); blocked != 1 || sent != 0 {
		t.Errorf("blocked = %d, sent = %d; want 1 and 0", blocked, sent)
	}
}

// A bootstrap name that resolves to a non-public address is not contacted.
func TestBootstrapSkipsNonPublicAddresses(t *testing.T) {
	target, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()

	c, err := New(Config{Addr: "127.0.0.1:0", Rate: 100, Bootstrap: []string{target.LocalAddr().String()}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.conn.Close()

	c.bootstrap(context.Background())
	expectSilence(t, target, 200*time.Millisecond)
	if got := c.Stats.Blocked.Load(); got != 1 {
		t.Errorf("Blocked = %d, want 1", got)
	}
}

func startCrawler(t *testing.T, cfg Config) *Crawler {
	t.Helper()
	cfg.Addr, cfg.Bootstrap, cfg.AllowPrivate = "127.0.0.1:0", []string{}, true
	if cfg.Rate == 0 {
		cfg.Rate = 1000
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run: %v", err)
		}
	})
	return c
}

func dial(t *testing.T, c *Crawler) *net.UDPConn {
	t.Helper()
	conn, err := net.DialUDP("udp4", nil, c.LocalAddr())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func write(t *testing.T, conn *net.UDPConn, msg bencode.Dict) {
	t.Helper()
	if _, err := conn.Write(bencode.Encode(msg)); err != nil {
		t.Fatal(err)
	}
}

func readMsg(t *testing.T, conn *net.UDPConn) bencode.Dict {
	t.Helper()
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 2048)
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatalf("no packet: %v", err)
	}
	d, _, err := bencode.DecodeDict(buf[:n])
	if err != nil {
		t.Fatalf("bad packet %q: %v", buf[:n], err)
	}
	return d
}

// roundTrip sends a KRPC message and returns the next packet received.
func roundTrip(t *testing.T, conn *net.UDPConn, msg bencode.Dict) bencode.Dict {
	t.Helper()
	write(t, conn, msg)
	return readMsg(t, conn)
}

// awaitQuery reads until a query named name arrives and returns it.
func awaitQuery(t *testing.T, conn *net.UDPConn, name string) bencode.Dict {
	t.Helper()
	for {
		m := readMsg(t, conn)
		if q, _ := bencode.Str(m, "q"); q == name {
			return m
		}
	}
}

// expectSilence fails if any packet arrives on conn within d.
func expectSilence(t *testing.T, conn *net.UDPConn, d time.Duration) {
	t.Helper()
	conn.SetReadDeadline(time.Now().Add(d))
	buf := make([]byte, 2048)
	if n, err := conn.Read(buf); err == nil {
		t.Fatalf("unexpected packet: %q", buf[:n])
	}
}

func expectCandidate(t *testing.T, c *Crawler) Candidate {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cand, ok := c.Next(ctx)
	if !ok {
		t.Fatal("no candidate queued")
	}
	return cand
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !cond(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// introduce pings the crawler from conn, which makes it learn about the node
// behind conn, and returns the sample query the crawler then sends it.
func introduce(t *testing.T, conn *net.UDPConn, id string) (tid string) {
	t.Helper()
	write(t, conn, bencode.Dict{"t": "p", "y": "q", "q": "ping", "a": bencode.Dict{"id": id}})
	q := awaitQuery(t, conn, "sample_infohashes")
	tid, _ = bencode.Str(q, "t")
	return tid
}

// silentNodes opens n UDP sockets that never answer. It returns them in
// compact node format and a channel signalled for every packet they receive.
func silentNodes(t *testing.T, n int, idByte byte) (compact string, received chan struct{}) {
	t.Helper()
	received = make(chan struct{}, 256)
	for i := range n {
		node, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { node.Close() })
		go func() {
			buf := make([]byte, 2048)
			for {
				if _, err := node.Read(buf); err != nil {
					return
				}
				received <- struct{}{}
			}
		}()
		port := node.LocalAddr().(*net.UDPAddr).Port
		id := strings.Repeat(string([]byte{idByte}), 19) + string([]byte{byte(i)})
		compact += id + "\x7f\x00\x00\x01" + string([]byte{byte(port >> 8), byte(port)})
	}
	return compact, received
}

func hashes(names ...byte) string {
	var s string
	for _, b := range names {
		s += strings.Repeat(string([]byte{b}), 20)
	}
	return s
}

func TestGetPeersThenAnnounce(t *testing.T) {
	c := startCrawler(t, Config{})
	conn := dial(t, c)
	clientPort := conn.LocalAddr().(*net.UDPAddr).Port

	sender := strings.Repeat("s", 20)
	infoHash := strings.Repeat("h", 20)

	r := roundTrip(t, conn, bencode.Dict{
		"t": "t1", "y": "q", "q": "get_peers",
		"a": bencode.Dict{"id": sender, "info_hash": infoHash},
	})
	if tid, _ := bencode.Str(r, "t"); tid != "t1" {
		t.Errorf("transaction id = %q, want t1", tid)
	}
	body := bencode.Sub(r, "r")
	token, ok := bencode.Str(body, "token")
	if !ok || token == "" {
		t.Fatalf("get_peers reply has no token: %v", r)
	}
	if id, _ := bencode.Str(body, "id"); !strings.HasPrefix(id, infoHash[:15]) {
		t.Errorf("reply id %q is not a neighbour of the info hash", id)
	}
	if got := c.Stats.GetPeers.Load(); got != 1 {
		t.Errorf("GetPeers = %d, want 1", got)
	}

	// Explicit port.
	write(t, conn, bencode.Dict{
		"t": "t2", "y": "q", "q": "announce_peer",
		"a": bencode.Dict{"id": sender, "info_hash": infoHash, "port": 7000, "token": token},
	})
	cand := expectCandidate(t, c)
	if string(cand.InfoHash[:]) != infoHash {
		t.Errorf("info hash = %q, want %q", cand.InfoHash[:], infoHash)
	}
	if len(cand.Known) != 1 || cand.Known[0].String() != "127.0.0.1:7000" {
		t.Errorf("known peers = %v, want [127.0.0.1:7000]", cand.Known)
	}
	// Peers that are already known need no lookup.
	peers, err := c.Peers(context.Background(), cand)
	if err != nil || len(peers) != 1 || c.Stats.Lookups.Load() != 0 {
		t.Errorf("Peers = %v, %v with %d lookups; want the known peer and no lookup", peers, err, c.Stats.Lookups.Load())
	}

	// implied_port overrides the port argument with the UDP source port.
	other := strings.Repeat("i", 20)
	write(t, conn, bencode.Dict{
		"t": "t3", "y": "q", "q": "announce_peer",
		"a": bencode.Dict{"id": sender, "info_hash": other, "port": 7000, "implied_port": 1, "token": token},
	})
	if cand := expectCandidate(t, c); len(cand.Known) != 1 || int(cand.Known[0].Port()) != clientPort {
		t.Errorf("known peers = %v, want one with port %d", cand.Known, clientPort)
	}

	// A peer on a port where no BitTorrent client listens is not queued.
	write(t, conn, bencode.Dict{
		"t": "t5", "y": "q", "q": "announce_peer",
		"a": bencode.Dict{"id": sender, "info_hash": strings.Repeat("p", 20), "port": 25, "token": token},
	})

	// The same torrent announced again is not queued twice.
	write(t, conn, bencode.Dict{
		"t": "t4", "y": "q", "q": "announce_peer",
		"a": bencode.Dict{"id": sender, "info_hash": other, "port": 7001, "token": token},
	})
	waitFor(t, "the repeated announce", func() bool { return c.Stats.Announces.Load() == 3 })
	if got := c.HashQueueLen(); got != 0 {
		t.Errorf("hash queue holds %d candidates after a repeated announce, want 0", got)
	}
}

func TestAnnounceWithBadTokenIsIgnored(t *testing.T) {
	c := startCrawler(t, Config{})
	conn := dial(t, c)

	write(t, conn, bencode.Dict{
		"t": "t1", "y": "q", "q": "announce_peer",
		"a": bencode.Dict{
			"id": strings.Repeat("s", 20), "info_hash": strings.Repeat("h", 20),
			"port": 7000, "token": "forged",
		},
	})
	waitFor(t, "the forged announce to be counted", func() bool { return c.Stats.BadTokens.Load() == 1 })
	if got := c.HashQueueLen(); got != 0 {
		t.Errorf("forged announce was queued")
	}
}

func TestUnknownQueryGetsError(t *testing.T) {
	c := startCrawler(t, Config{})
	conn := dial(t, c)
	write(t, conn, bencode.Dict{
		"t": "t1", "y": "q", "q": "vote", "a": bencode.Dict{"id": strings.Repeat("s", 20)},
	})
	for {
		r := readMsg(t, conn)
		if tid, _ := bencode.Str(r, "t"); tid != "t1" {
			continue // the crawler's own query to us
		}
		if y, _ := bencode.Str(r, "y"); y != "e" {
			t.Errorf("reply type = %q, want e: %v", y, r)
		}
		return
	}
}

// A reply listing a node must make the crawler query that node, posing as its
// neighbour.
func TestDiscoveredNodeIsQueried(t *testing.T) {
	c := startCrawler(t, Config{})
	conn := dial(t, c)

	other, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	otherPort := other.LocalAddr().(*net.UDPAddr).Port
	otherID := strings.Repeat("n", 20)

	compact := otherID + "\x7f\x00\x00\x01" + string([]byte{byte(otherPort >> 8), byte(otherPort)})
	write(t, conn, bencode.Dict{
		"t": "aa", "y": "r",
		"r": bencode.Dict{"id": strings.Repeat("s", 20), "nodes": compact},
	})

	q := readMsg(t, other)
	if name, _ := bencode.Str(q, "q"); name != "sample_infohashes" {
		t.Fatalf("got query %q, want sample_infohashes: %v", name, q)
	}
	if id, _ := bencode.Str(bencode.Sub(q, "a"), "id"); !strings.HasPrefix(id, otherID[:15]) {
		t.Errorf("query id %q is not a neighbour of the target node", id)
	}
	if got := c.Stats.Nodes.Load(); got != 1 {
		t.Errorf("Nodes = %d, want 1", got)
	}
}

// Sampled hashes go on the hash queue, and Peers asks the node they came from.
func TestSampledHashIsQueuedAndLookedUp(t *testing.T) {
	known, fresh := strings.Repeat("k", 20), strings.Repeat("f", 20)
	c := startCrawler(t, Config{
		Want: func(ih [20]byte) bool { return string(ih[:]) != known },
	})
	conn := dial(t, c)
	remote := strings.Repeat("r", 20)

	tid := introduce(t, conn, remote)
	// Samples nobody asked for match no pending query and are ignored.
	write(t, conn, bencode.Dict{
		"t": "zzzz", "y": "r", "r": bencode.Dict{"id": remote, "samples": hashes('u')},
	})
	// The fresh hash is listed twice; it must be queued once.
	write(t, conn, bencode.Dict{
		"t": tid, "y": "r",
		"r": bencode.Dict{"id": remote, "samples": known + fresh + fresh, "interval": 60, "num": 3},
	})

	cand := expectCandidate(t, c)
	if string(cand.InfoHash[:]) != fresh {
		t.Fatalf("queued %q, want the fresh hash", cand.InfoHash[:])
	}
	if cand.Source.Addr.String() != conn.LocalAddr().String() || string(cand.Source.ID[:]) != remote {
		t.Errorf("source = %+v, want the node that sent the sample", cand.Source)
	}
	if got := c.Stats.Queued.Load(); got != 1 {
		t.Errorf("Queued = %d, want 1", got)
	}

	type result struct {
		peers []netip.AddrPort
		err   error
	}
	done := make(chan result, 1)
	go func() {
		peers, err := c.Peers(context.Background(), cand)
		done <- result{peers, err}
	}()

	q := awaitQuery(t, conn, "get_peers")
	args := bencode.Sub(q, "a")
	if ih, _ := bencode.Str(args, "info_hash"); ih != fresh {
		t.Errorf("looked up %q, want the fresh hash", ih)
	}
	if id, _ := bencode.Str(args, "id"); !strings.HasPrefix(id, remote[:15]) {
		t.Errorf("query id %q is not a neighbour of the source node", id)
	}
	lookupTID, _ := bencode.Str(q, "t")

	// The answer mixes a usable peer, a peer with port 0, one on the SSH port
	// and a malformed entry.
	write(t, conn, bencode.Dict{
		"t": lookupTID, "y": "r",
		"r": bencode.Dict{"id": remote, "token": "x", "values": []any{
			"\x7f\x00\x00\x01\x1a\xe1", "\x7f\x00\x00\x01\x00\x00", "\x7f\x00\x00\x01\x00\x16", "short",
		}},
	})
	res := <-done
	if res.err != nil || len(res.peers) != 1 || res.peers[0].String() != "127.0.0.1:6881" {
		t.Errorf("Peers = %v, %v; want [127.0.0.1:6881]", res.peers, res.err)
	}
	if crawl, lookups := c.Pending(); crawl+lookups != 0 {
		t.Errorf("Pending = %d+%d after every query was answered, want 0", crawl, lookups)
	}
	if got := c.Stats.LookupsWithPeers.Load(); got != 1 {
		t.Errorf("LookupsWithPeers = %d, want 1", got)
	}
}

// One reply cannot fill the hash queue: only its first hashes are taken.
func TestSamplesPerReplyAreLimited(t *testing.T) {
	c := startCrawler(t, Config{})
	conn := dial(t, c)
	remote := strings.Repeat("r", 20)

	var samples strings.Builder
	for i := range maxSamplesPerReply + 50 {
		fmt.Fprintf(&samples, "%020d", i)
	}
	tid := introduce(t, conn, remote)
	write(t, conn, bencode.Dict{"t": tid, "y": "r", "r": bencode.Dict{"id": remote, "samples": samples.String()}})
	// The pong shows that the reply before it has been dealt with.
	roundTrip(t, conn, bencode.Dict{"t": "p2", "y": "q", "q": "ping", "a": bencode.Dict{"id": remote}})

	if got := c.HashQueueLen(); got != maxSamplesPerReply {
		t.Errorf("hash queue holds %d candidates, want %d", got, maxSamplesPerReply)
	}
	if got := c.Stats.Samples.Load(); got != maxSamplesPerReply {
		t.Errorf("Samples = %d, want %d", got, maxSamplesPerReply)
	}
	if cand := expectCandidate(t, c); string(cand.InfoHash[:]) != fmt.Sprintf("%020d", 0) {
		t.Errorf("first candidate is %q, want the first hash of the reply", cand.InfoHash[:])
	}
}

// A node that does not answer costs one ReplyTimeout and yields no peers.
func TestPeersGivesUpOnSilentNode(t *testing.T) {
	c := startCrawler(t, Config{ReplyTimeout: 200 * time.Millisecond})
	compact, received := silentNodes(t, 1, 'x')
	source := parseCompactNodes(compact, 1)[0]

	start := time.Now()
	peers, err := c.Peers(context.Background(), Candidate{InfoHash: [20]byte{1}, Source: source})
	if err != nil || len(peers) != 0 {
		t.Errorf("Peers = %v, %v; want no peers and no error", peers, err)
	}
	if elapsed := time.Since(start); elapsed < 150*time.Millisecond || elapsed > time.Second {
		t.Errorf("Peers returned after %v, want about 200ms", elapsed)
	}
	if len(received) != 1 {
		t.Errorf("node received %d packets, want 1", len(received))
	}
	if crawl, lookups := c.Pending(); crawl+lookups != 0 {
		t.Errorf("Pending = %d+%d after the lookup timed out, want 0", crawl, lookups)
	}
}

// The hash queue is a threshold: reaching it pauses the crawl, nothing that
// arrives meanwhile is discarded, and draining it resumes the crawl.
func TestCrawlPausesWhileHashQueueIsFull(t *testing.T) {
	c := startCrawler(t, Config{HashQueue: 4})
	a, b := dial(t, c), dial(t, c)

	tid := introduce(t, a, strings.Repeat("a", 20))
	write(t, a, bencode.Dict{
		"t": tid, "y": "r",
		"r": bencode.Dict{"id": strings.Repeat("a", 20), "samples": hashes('1', '2', '3', '4', '5', '6')},
	})
	waitFor(t, "all six hashes to be queued", func() bool { return c.HashQueueLen() == 6 })

	// Queue at 6 of 4: a newly learnt node is not visited.
	write(t, b, bencode.Dict{"t": "p", "y": "q", "q": "ping", "a": bencode.Dict{"id": strings.Repeat("b", 20)}})
	readMsg(t, b) // the ping reply: answering queries is never paused
	expectSilence(t, b, 300*time.Millisecond)

	// Down to 4: still at the threshold.
	expectCandidate(t, c)
	expectCandidate(t, c)
	expectSilence(t, b, 300*time.Millisecond)

	// Down to 3: the crawl resumes.
	expectCandidate(t, c)
	awaitQuery(t, b, "sample_infohashes")
}

// The node queue is a threshold too: above it no nodes are taken in, and those
// passed over are not forgotten for good.
func TestNodeIntakePausesWhileNodeQueueIsFull(t *testing.T) {
	c := startCrawler(t, Config{NodeQueue: 2, HashQueue: 1})
	conn := dial(t, c)
	remote := strings.Repeat("r", 20)

	// Fill the hash queue so that nodes stay queued instead of being visited.
	tid := introduce(t, conn, remote)
	write(t, conn, bencode.Dict{"t": tid, "y": "r", "r": bencode.Dict{"id": remote, "samples": hashes('1')}})
	waitFor(t, "the hash to be queued", func() bool { return c.HashQueueLen() == 1 })

	first, firstSeen := silentNodes(t, 5, 'x')
	second, secondSeen := silentNodes(t, 5, 'y')
	advertise := func(compact string) {
		write(t, conn, bencode.Dict{"t": "aa", "y": "r", "r": bencode.Dict{"id": remote, "nodes": compact}})
	}

	// Under the threshold a whole reply is taken, even if it overshoots.
	advertise(first)
	waitFor(t, "the first five nodes to be queued", func() bool { return c.NodeQueueLen() == 5 })

	// Over the threshold nothing is taken.
	advertise(second)
	roundTrip(t, conn, bencode.Dict{"t": "p", "y": "q", "q": "ping", "a": bencode.Dict{"id": remote}})
	if got := c.NodeQueueLen(); got != 5 {
		t.Errorf("node queue = %d after advertising nodes over the threshold, want 5", got)
	}

	// Once the crawl resumes and the queue drains, the nodes passed over
	// earlier are accepted when advertised again.
	expectCandidate(t, c)
	waitFor(t, "the queued nodes to be visited", func() bool { return len(firstSeen) == 5 })
	advertise(second)
	waitFor(t, "the second five nodes to be visited", func() bool { return len(secondSeen) == 5 })
}

// No more than MaxCrawl sample queries may wait for a reply at once; the rest
// go out as earlier ones time out.
func TestPendingLimit(t *testing.T) {
	c := startCrawler(t, Config{MaxCrawl: 2, ReplyTimeout: 500 * time.Millisecond})
	conn := dial(t, c)

	const silent = 5
	compact, received := silentNodes(t, silent, 'x')
	write(t, conn, bencode.Dict{"t": "aa", "y": "r", "r": bencode.Dict{"id": strings.Repeat("s", 20), "nodes": compact}})

	// Before anything can time out, only two queries are in flight.
	time.Sleep(200 * time.Millisecond)
	if got := len(received); got != 2 {
		t.Errorf("%d queries sent at once, want 2", got)
	}
	if crawl, lookups := c.Pending(); crawl != 2 || lookups != 0 {
		t.Errorf("Pending = %d crawl and %d lookups, want 2 and 0", crawl, lookups)
	}
	// As slots free up, every node is eventually queried.
	waitFor(t, "all nodes to be queried", func() bool { return len(received) == silent })
}

// Pausing stops the taking of new work from both queues and nothing else:
// queries from other nodes are still answered, and resuming picks up the very
// node and the very hash that were waiting.
func TestPauseHoldsBothQueuesAndResumeContinues(t *testing.T) {
	c := startCrawler(t, Config{})
	a, b := dial(t, c), dial(t, c)

	// Put one hash on the hash queue.
	tid := introduce(t, a, strings.Repeat("a", 20))
	write(t, a, bencode.Dict{
		"t": tid, "y": "r",
		"r": bencode.Dict{"id": strings.Repeat("a", 20), "samples": hashes('1')},
	})
	waitFor(t, "the hash to be queued", func() bool { return c.HashQueueLen() == 1 })

	c.SetPaused(true)
	if !c.Paused() {
		t.Fatal("Paused is false after SetPaused(true)")
	}

	// The hash queue is not served.
	short, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if cand, ok := c.Next(short); ok {
		t.Fatalf("Next handed out %x while paused", cand.InfoHash)
	}
	if got := c.HashQueueLen(); got != 1 {
		t.Errorf("hash queue = %d after a refused Next, want 1", got)
	}

	// A newly learnt node is answered and queued, but not visited.
	write(t, b, bencode.Dict{"t": "p", "y": "q", "q": "ping", "a": bencode.Dict{"id": strings.Repeat("b", 20)}})
	if r := readMsg(t, b); r["y"] != "r" {
		t.Fatalf("no reply to a ping while paused: %v", r)
	}
	expectSilence(t, b, 300*time.Millisecond)
	if got := c.NodeQueueLen(); got != 1 {
		t.Errorf("node queue = %d while paused, want the one node waiting", got)
	}

	c.SetPaused(false)
	awaitQuery(t, b, "sample_infohashes")
	if cand := expectCandidate(t, c); cand.InfoHash != [20]byte(([]byte)(hashes('1'))) {
		t.Errorf("after resuming Next returned %x, want the hash that was waiting", cand.InfoHash)
	}
}

// A caller already waiting in Next when the pause comes must not be handed a
// hash that arrives during the pause; it gets it after the resume.
func TestPauseReachesCallersWaitingInNext(t *testing.T) {
	c := startCrawler(t, Config{})
	conn := dial(t, c)

	got := make(chan Candidate, 1)
	go func() {
		if cand, ok := c.Next(context.Background()); ok {
			got <- cand
		}
	}()
	time.Sleep(100 * time.Millisecond) // let it block on the empty queue
	c.SetPaused(true)

	// A hash arrives during the pause, by way of an announce.
	sender, infoHash := strings.Repeat("s", 20), strings.Repeat("h", 20)
	r := roundTrip(t, conn, bencode.Dict{
		"t": "t1", "y": "q", "q": "get_peers", "a": bencode.Dict{"id": sender, "info_hash": infoHash},
	})
	token, _ := bencode.Str(bencode.Sub(r, "r"), "token")
	write(t, conn, bencode.Dict{
		"t": "t2", "y": "q", "q": "announce_peer",
		"a": bencode.Dict{"id": sender, "info_hash": infoHash, "port": 7000, "token": token},
	})
	waitFor(t, "the announced hash to be queued", func() bool { return c.HashQueueLen() == 1 })

	select {
	case cand := <-got:
		t.Fatalf("a waiting caller was handed %x during the pause", cand.InfoHash)
	case <-time.After(300 * time.Millisecond):
	}

	c.SetPaused(false)
	select {
	case cand := <-got:
		if string(cand.InfoHash[:]) != infoHash {
			t.Errorf("got %x, want the announced hash", cand.InfoHash)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the waiting caller got nothing after the resume")
	}
}

// A crawler that starts paused sends nothing at all, not even to its
// bootstrap nodes, and enters the network once it is resumed.
func TestStartingPaused(t *testing.T) {
	router, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer router.Close()

	c, err := New(Config{Addr: "127.0.0.1:0", Rate: 1000, AllowPrivate: true, Bootstrap: []string{router.LocalAddr().String()}})
	if err != nil {
		t.Fatal(err)
	}
	c.SetPaused(true)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	defer func() { cancel(); <-done }()

	expectSilence(t, router, 400*time.Millisecond)
	if got := c.Stats.PacketsOut.Load(); got != 0 {
		t.Errorf("a paused crawler sent %d packets", got)
	}

	c.SetPaused(false)
	router.SetReadDeadline(time.Now().Add(bootstrapEvery + 3*time.Second))
	buf := make([]byte, 2048)
	n, err := router.Read(buf)
	if err != nil {
		t.Fatalf("no bootstrap query after resuming: %v", err)
	}
	if q, _, _ := bencode.DecodeDict(buf[:n]); q["q"] != "find_node" {
		t.Errorf("first packet after resuming = %v, want find_node", q)
	}
}
