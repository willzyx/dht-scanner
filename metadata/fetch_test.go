package metadata

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/netip"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"dht-scanner/bencode"
)

// peerUtMetadata is the extension ID the fake peer asks the fetcher to use.
const peerUtMetadata = 3

type fakePeer struct {
	meta   []byte // info dictionary served
	reject bool   // answer every piece request with a reject
	noExt  bool   // handshake without the extension bit
}

// serve handles one connection the way a real peer would.
func (p fakePeer) serve(conn net.Conn) {
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	r := bufio.NewReader(conn)

	var hs [68]byte
	if _, err := io.ReadFull(r, hs[:]); err != nil {
		return
	}
	// Echo the handshake: same info hash, our own peer ID.
	if p.noExt {
		hs[25] = 0
	}
	copy(hs[48:], "-FAKE0-0123456789012")
	conn.Write(hs[:])

	// A bitfield and a keep-alive first: the fetcher must skip both.
	conn.Write([]byte{0, 0, 0, 3, 5, 0xff, 0xff})
	conn.Write([]byte{0, 0, 0, 0})
	writeExtended(conn, extHandshake, bencode.Encode(bencode.Dict{
		"m":             bencode.Dict{"ut_metadata": peerUtMetadata},
		"metadata_size": len(p.meta),
	}))

	for {
		payload, err := readExtended(r)
		if err != nil {
			return
		}
		if payload[0] != peerUtMetadata {
			continue // the fetcher's own extension handshake
		}
		req, _, err := bencode.DecodeDict(payload[1:])
		if err != nil {
			return
		}
		piece, _ := bencode.Int(req, "piece")
		if p.reject {
			writeExtended(conn, localUtMetadata, bencode.Encode(bencode.Dict{"msg_type": msgReject, "piece": piece}))
			continue
		}
		start := int(piece) * pieceLen
		end := min(start+pieceLen, len(p.meta))
		hdr := bencode.Encode(bencode.Dict{"msg_type": msgData, "piece": piece, "total_size": len(p.meta)})
		writeExtended(conn, localUtMetadata, append(hdr, p.meta[start:end]...))
	}
}

// start listens on loopback and returns the peer's address.
func (p fakePeer) start(t *testing.T) netip.AddrPort {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go p.serve(conn)
		}
	}()
	return ln.Addr().(*net.TCPAddr).AddrPort()
}

// testInfo is a multi-file info dictionary spanning three metadata pieces.
func testInfo() []byte {
	return bencode.Encode(bencode.Dict{
		"name":         "Wallet Setup",
		"piece length": 16384,
		"pieces":       strings.Repeat("\x01", 40000),
		"files": []any{
			bencode.Dict{"length": 10, "path": []any{"docs", "readme.txt"}},
			bencode.Dict{"length": 20, "path": []any{"setup.exe"}},
		},
	})
}

func newFetcher(maxSize int) *Fetcher {
	return &Fetcher{DialTimeout: 2 * time.Second, Timeout: 5 * time.Second, MaxSize: maxSize}
}

func TestFetchMultiPiece(t *testing.T) {
	meta := testInfo()
	if len(meta) <= 2*pieceLen {
		t.Fatalf("test metadata is only %d bytes, want more than two pieces", len(meta))
	}
	addr := fakePeer{meta: meta}.start(t)

	got, err := newFetcher(1<<20).Fetch(context.Background(), sha1.Sum(meta), addr)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, meta) {
		t.Fatalf("fetched %d bytes that differ from the %d served", len(got), len(meta))
	}

	info, err := ParseInfo(got)
	if err != nil {
		t.Fatal(err)
	}
	want := &Info{
		Name:      "Wallet Setup",
		Files:     []File{{"docs/readme.txt", 10}, {"setup.exe", 20}},
		FileCount: 2,
		TotalSize: 30,
	}
	if !reflect.DeepEqual(info, want) {
		t.Errorf("got %+v, want %+v", info, want)
	}
}

func TestFetchAcceptsV2InfoHash(t *testing.T) {
	meta := testInfo()
	full := sha256.Sum256(meta)
	var infoHash [20]byte
	copy(infoHash[:], full[:20])

	addr := fakePeer{meta: meta}.start(t)
	if _, err := newFetcher(1<<20).Fetch(context.Background(), infoHash, addr); err != nil {
		t.Fatal(err)
	}
}

func TestFetchErrors(t *testing.T) {
	meta := testInfo()
	good := sha1.Sum(meta)

	cases := []struct {
		name     string
		peer     fakePeer
		infoHash [20]byte
		maxSize  int
		wantErr  string
	}{
		{"hash mismatch", fakePeer{meta: meta}, [20]byte{1, 2, 3}, 1 << 20, "does not match the info hash"},
		{"reject", fakePeer{meta: meta, reject: true}, good, 1 << 20, "rejected"},
		{"too large", fakePeer{meta: meta}, good, 1000, "metadata size"},
		{"no extension support", fakePeer{meta: meta, noExt: true}, good, 1 << 20, "extension protocol"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			addr := tc.peer.start(t)
			_, err := newFetcher(tc.maxSize).Fetch(context.Background(), tc.infoHash, addr)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("err = %v, want one containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestFetchRejectsShortPiece(t *testing.T) {
	meta := testInfo()
	client, server := net.Pipe()
	defer client.Close()
	go func() {
		defer server.Close()
		r := bufio.NewReader(server)
		var hs [68]byte
		io.ReadFull(r, hs[:])
		server.Write(hs[:])
		go io.Copy(io.Discard, r) // net.Pipe is unbuffered: keep the fetcher's writes flowing
		writeExtended(server, extHandshake, bencode.Encode(bencode.Dict{
			"m": bencode.Dict{"ut_metadata": peerUtMetadata}, "metadata_size": len(meta),
		}))
		hdr := bencode.Encode(bencode.Dict{"msg_type": msgData, "piece": 0})
		writeExtended(server, localUtMetadata, append(hdr, meta[:100]...))
	}()

	_, err := fetch(client, sha1.Sum(meta), 1<<20)
	if err == nil || !strings.Contains(err.Error(), "100 bytes") {
		t.Errorf("err = %v, want a piece-size error", err)
	}
}

func TestFetchHonoursContext(t *testing.T) {
	// A peer that accepts the connection and then says nothing.
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		io.Copy(io.Discard, conn)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = newFetcher(1<<20).Fetch(ctx, [20]byte{}, ln.Addr().(*net.TCPAddr).AddrPort())
	if err == nil {
		t.Fatal("Fetch succeeded against a silent peer")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("Fetch took %v after the context expired", elapsed)
	}
}

func TestReadExtendedRejectsHugeMessage(t *testing.T) {
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], maxMessageLen+1)
	_, err := readExtended(bufio.NewReader(bytes.NewReader(hdr[:])))
	if err == nil || !strings.Contains(err.Error(), "too large") {
		t.Errorf("err = %v, want a size error", err)
	}

	// An extended message is held in memory, so its limit is much lower, and
	// it is applied before the message is read.
	msg := binary.BigEndian.AppendUint32(nil, maxExtendedLen+1)
	msg = append(msg, extended)
	_, err = readExtended(bufio.NewReader(bytes.NewReader(msg)))
	if err == nil || !strings.Contains(err.Error(), "too large") {
		t.Errorf("extended message: err = %v, want a size error", err)
	}
}

func TestParseInfoSingleFile(t *testing.T) {
	// A non-Latin name, written with escapes to keep the source ASCII.
	const utf8Name = "\u0444\u0438\u043B\u044C\u043C.mkv"
	raw := bencode.Encode(bencode.Dict{"name": "movie.mkv", "length": 700, "name.utf-8": utf8Name})
	info, err := ParseInfo(raw)
	if err != nil {
		t.Fatal(err)
	}
	want := &Info{Name: utf8Name, Files: []File{{utf8Name, 700}}, FileCount: 1, TotalSize: 700}
	if !reflect.DeepEqual(info, want) {
		t.Errorf("got %+v, want %+v", info, want)
	}
}

func TestParseInfoV2FileTree(t *testing.T) {
	raw := bencode.Encode(bencode.Dict{
		"name": "bundle",
		"file tree": bencode.Dict{
			"dir": bencode.Dict{
				"b.bin": bencode.Dict{"": bencode.Dict{"length": 5}},
				"a.bin": bencode.Dict{"": bencode.Dict{"length": 7}},
			},
			"top.txt": bencode.Dict{"": bencode.Dict{"length": 1}},
		},
	})
	info, err := ParseInfo(raw)
	if err != nil {
		t.Fatal(err)
	}
	want := []File{{"dir/a.bin", 7}, {"dir/b.bin", 5}, {"top.txt", 1}}
	if !reflect.DeepEqual(info.Files, want) || info.TotalSize != 13 {
		t.Errorf("got %+v total %d, want %+v total 13", info.Files, info.TotalSize, want)
	}
}

func TestParseInfoSanitisesInvalidUTF8(t *testing.T) {
	raw := bencode.Encode(bencode.Dict{"name": "bad\xff\xfename", "length": 1})
	info, err := ParseInfo(raw)
	if err != nil {
		t.Fatal(err)
	}
	if want := "bad\uFFFDname"; info.Name != want {
		t.Errorf("name = %q, want %q", info.Name, want)
	}
}

func TestParseInfoKeepsTheFirstFilesAndCountsThemAll(t *testing.T) {
	const n = 1000
	files := make([]any, n)
	tree := bencode.Dict{}
	for i := range n {
		name := fmt.Sprintf("%04d.bin", i)
		files[i] = bencode.Dict{"length": i, "path": []any{"dir", name}}
		tree[name] = bencode.Dict{"": bencode.Dict{"length": i}}
	}
	for layout, raw := range map[string][]byte{
		"v1": bencode.Encode(bencode.Dict{"name": "many", "files": files}),
		"v2": bencode.Encode(bencode.Dict{"name": "many", "file tree": bencode.Dict{"dir": tree}}),
	} {
		info, err := ParseInfo(raw)
		if err != nil {
			t.Fatalf("%s: %v", layout, err)
		}
		if info.FileCount != n || info.TotalSize != n*(n-1)/2 {
			t.Errorf("%s: %d files of %d bytes, want %d of %d", layout, info.FileCount, info.TotalSize, n, n*(n-1)/2)
		}
		if len(info.Files) != MaxFiles {
			t.Fatalf("%s: %d files kept, want %d", layout, len(info.Files), MaxFiles)
		}
		if first, last := info.Files[0], info.Files[MaxFiles-1]; first != (File{"dir/0000.bin", 0}) || last != (File{"dir/0149.bin", 149}) {
			t.Errorf("%s: kept %+v to %+v, want the first %d files", layout, first, last, MaxFiles)
		}
	}
}

func TestParseInfoCutsLongNames(t *testing.T) {
	// Two bytes a letter, and the limit falls in the middle of one.
	long := "x" + strings.Repeat("\u0444", MaxNameLen)
	raw := bencode.Encode(bencode.Dict{
		"name":  long,
		"files": []any{bencode.Dict{"length": 1, "path": []any{long, long}}},
	})
	info, err := ParseInfo(raw)
	if err != nil {
		t.Fatal(err)
	}
	want := long[:MaxNameLen-1]
	if info.Name != want {
		t.Errorf("name is %d bytes, want the first %d", len(info.Name), len(want))
	}
	if got := info.Files[0].Path; got != want {
		t.Errorf("path is %d bytes, want the first %d", len(got), len(want))
	}
}

func TestParseInfoBoundsSizes(t *testing.T) {
	file := func(size int64) any { return bencode.Dict{"length": size, "path": []any{"f"}} }

	info, err := ParseInfo(bencode.Encode(bencode.Dict{"name": "n", "files": []any{file(-5), file(7)}}))
	if err != nil {
		t.Fatal(err)
	}
	if info.Files[0].Size != 0 || info.TotalSize != 7 {
		t.Errorf("a negative size: file %d, total %d; want 0 and 7", info.Files[0].Size, info.TotalSize)
	}

	info, err = ParseInfo(bencode.Encode(bencode.Dict{"name": "n", "files": []any{file(math.MaxInt64), file(math.MaxInt64)}}))
	if err != nil {
		t.Fatal(err)
	}
	if info.TotalSize != math.MaxInt64 {
		t.Errorf("total of two huge files = %d, want it to stop at the largest int64", info.TotalSize)
	}
}

// A dictionary made of nothing but empty entries is the cheapest way to make
// the decoder allocate: two bytes of input for a map. It has to be refused
// rather than counted.
func TestParseInfoRefusesTooManyValues(t *testing.T) {
	raw := []byte("d5:filesl" + strings.Repeat("de", maxInfoValues) + "e4:name1:xe")
	if _, err := ParseInfo(raw); !errors.Is(err, bencode.ErrTooManyValues) {
		t.Errorf("err = %v, want ErrTooManyValues", err)
	}
}

func TestParseInfoRejectsGarbage(t *testing.T) {
	for _, raw := range []string{"", "li1ee", "d4:name3:fooe"} {
		if _, err := ParseInfo([]byte(raw)); err == nil {
			t.Errorf("ParseInfo(%q) succeeded, want error", raw)
		}
	}
}

// fakeSOCKS is a minimal SOCKS5 proxy. It records the credentials it was given
// and, unless refuse is set, relays to the requested target.
type fakeSOCKS struct {
	refuse   bool
	wantAuth bool
	gotUser  chan string
}

func (p *fakeSOCKS) start(t *testing.T) string {
	t.Helper()
	return p.listen(t, "tcp4", "127.0.0.1:0")
}

// listen starts the proxy on the given address and returns where it listens.
func (p *fakeSOCKS) listen(t *testing.T, network, addr string) string {
	t.Helper()
	ln, err := net.Listen(network, addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go p.serve(conn)
		}
	}()
	return ln.Addr().String()
}

func (p *fakeSOCKS) serve(conn net.Conn) {
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))

	var hdr [2]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return
	}
	methods := make([]byte, hdr[1])
	io.ReadFull(conn, methods)
	if p.wantAuth {
		if !bytes.Contains(methods, []byte{socksUserPass}) {
			conn.Write([]byte{socksVersion, 0xff})
			return
		}
		conn.Write([]byte{socksVersion, socksUserPass})
		var ulen [2]byte
		io.ReadFull(conn, ulen[:])
		user := make([]byte, ulen[1])
		io.ReadFull(conn, user)
		var plen [1]byte
		io.ReadFull(conn, plen[:])
		io.ReadFull(conn, make([]byte, plen[0]))
		p.gotUser <- string(user)
		conn.Write([]byte{1, 0})
	} else {
		conn.Write([]byte{socksVersion, socksNoAuth})
	}

	var req [10]byte // version, command, reserved, address type, IPv4, port
	if _, err := io.ReadFull(conn, req[:]); err != nil {
		return
	}
	if p.refuse {
		conn.Write([]byte{socksVersion, 5, 0, socksAddrIPv4, 0, 0, 0, 0, 0, 0})
		return
	}
	target := netip.AddrPortFrom(netip.AddrFrom4([4]byte(req[4:8])), binary.BigEndian.Uint16(req[8:10]))
	up, err := net.Dial("tcp4", target.String())
	if err != nil {
		conn.Write([]byte{socksVersion, 4, 0, socksAddrIPv4, 0, 0, 0, 0, 0, 0})
		return
	}
	defer up.Close()
	// A domain-type bound address exercises the variable-length reply.
	conn.Write(append([]byte{socksVersion, 0, 0, socksAddrDomain, 4}, "host\x00\x00"...))
	go io.Copy(up, conn)
	io.Copy(conn, up)
}

func TestFetchThroughProxy(t *testing.T) {
	meta := testInfo()
	peer := fakePeer{meta: meta}.start(t)
	proxy := &fakeSOCKS{}

	f := newFetcher(1 << 20)
	f.Proxy = &Proxy{Addr: proxy.start(t)}
	got, err := f.Fetch(context.Background(), sha1.Sum(meta), peer)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, meta) {
		t.Error("metadata fetched through the proxy differs from what the peer served")
	}
}

func TestFetchThroughProxyOnUnixSocket(t *testing.T) {
	meta := testInfo()
	peer := fakePeer{meta: meta}.start(t)
	socket := (&fakeSOCKS{}).listen(t, "unix", filepath.Join(t.TempDir(), "socks"))

	f := newFetcher(1 << 20)
	var err error
	if f.Proxy, err = ParseProxy("unix://" + socket); err != nil {
		t.Fatal(err)
	}
	got, err := f.Fetch(context.Background(), sha1.Sum(meta), peer)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, meta) {
		t.Error("metadata fetched through the proxy differs from what the peer served")
	}
}

func TestFetchThroughProxyWithAuth(t *testing.T) {
	meta := testInfo()
	peer := fakePeer{meta: meta}.start(t)
	proxy := &fakeSOCKS{wantAuth: true, gotUser: make(chan string, 1)}

	p, err := ParseProxy("socks5://alice:secret@" + proxy.start(t))
	if err != nil {
		t.Fatal(err)
	}
	f := newFetcher(1 << 20)
	f.Proxy = p
	if _, err := f.Fetch(context.Background(), sha1.Sum(meta), peer); err != nil {
		t.Fatal(err)
	}
	if user := <-proxy.gotUser; user != "alice" {
		t.Errorf("proxy saw user %q, want alice", user)
	}
}

func TestFetchReportsProxyRefusal(t *testing.T) {
	proxy := &fakeSOCKS{refuse: true}
	f := newFetcher(1 << 20)
	f.Proxy = &Proxy{Addr: proxy.start(t)}
	_, err := f.Fetch(context.Background(), [20]byte{}, netip.MustParseAddrPort("192.0.2.1:6881"))
	if err == nil || !strings.Contains(err.Error(), "socks5: connection refused") {
		t.Errorf("err = %v, want the proxy's refusal", err)
	}
}

func TestParseProxy(t *testing.T) {
	p, err := ParseProxy("socks5://127.0.0.1:9050")
	if err != nil || p.Addr != "127.0.0.1:9050" || p.User != "" {
		t.Errorf("got %+v, %v", p, err)
	}
	p, err = ParseProxy("socks5h://u:pw@tor:9050")
	if err != nil || p.Addr != "tor:9050" || p.User != "u" || p.Pass != "pw" {
		t.Errorf("got %+v, %v", p, err)
	}
	p, err = ParseProxy("unix:///run/tor/socks")
	if err != nil || p.Addr != "/run/tor/socks" || !p.Unix {
		t.Errorf("got %+v, %v", p, err)
	}
	for _, bad := range []string{
		"http://127.0.0.1:8080", "127.0.0.1:9050", "socks5://127.0.0.1", "socks5://:9050",
		"unix://run/tor/socks", "unix:", "unix:relative/path",
	} {
		if _, err := ParseProxy(bad); err == nil {
			t.Errorf("ParseProxy(%q) succeeded, want error", bad)
		}
	}
}
