package metadata

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
)

// Proxy is a SOCKS5 proxy (RFC 1928) that metadata connections go through,
// for example a local Tor client.
type Proxy struct {
	Addr string // host:port
	User string // optional username/password authentication (RFC 1929)
	Pass string
}

// ParseProxy parses a URL of the form socks5://[user:pass@]host:port.
func ParseProxy(s string) (*Proxy, error) {
	u, err := url.Parse(s)
	if err != nil {
		return nil, fmt.Errorf("proxy: %w", err)
	}
	if u.Scheme != "socks5" && u.Scheme != "socks5h" {
		return nil, fmt.Errorf("proxy: unsupported scheme %q, want socks5://host:port", u.Scheme)
	}
	if u.Hostname() == "" || u.Port() == "" {
		return nil, fmt.Errorf("proxy: %q needs both host and port", s)
	}
	p := &Proxy{Addr: net.JoinHostPort(u.Hostname(), u.Port())}
	if u.User != nil {
		p.User = u.User.Username()
		p.Pass, _ = u.User.Password()
		if len(p.User) > 255 || len(p.Pass) > 255 {
			return nil, errors.New("proxy: username and password are limited to 255 bytes")
		}
	}
	return p, nil
}

const (
	socksVersion    = 5
	socksNoAuth     = 0
	socksUserPass   = 2
	socksCmdConnect = 1
	socksAddrIPv4   = 1
	socksAddrDomain = 3
	socksAddrIPv6   = 4
)

var socksErrors = map[byte]string{
	1: "general failure",
	2: "connection not allowed by ruleset",
	3: "network unreachable",
	4: "host unreachable",
	5: "connection refused",
	6: "TTL expired",
	7: "command not supported",
	8: "address type not supported",
}

// connect asks the proxy on the other end of conn to open a TCP connection to
// target. On success conn carries the peer's byte stream. Every read is exact,
// so nothing the peer sends afterwards is consumed here.
func (p *Proxy) connect(conn io.ReadWriter, target netip.AddrPort) error {
	hello := []byte{socksVersion, 1, socksNoAuth}
	if p.User != "" {
		hello = []byte{socksVersion, 2, socksNoAuth, socksUserPass}
	}
	if _, err := conn.Write(hello); err != nil {
		return err
	}
	var choice [2]byte
	if _, err := io.ReadFull(conn, choice[:]); err != nil {
		return fmt.Errorf("socks5: reading greeting: %w", err)
	}
	if choice[0] != socksVersion {
		return errors.New("socks5: proxy is not a SOCKS5 server")
	}
	switch {
	case choice[1] == socksNoAuth:
	case choice[1] == socksUserPass && p.User != "":
		auth := []byte{1, byte(len(p.User))}
		auth = append(auth, p.User...)
		auth = append(auth, byte(len(p.Pass)))
		auth = append(auth, p.Pass...)
		if _, err := conn.Write(auth); err != nil {
			return err
		}
		var status [2]byte
		if _, err := io.ReadFull(conn, status[:]); err != nil {
			return fmt.Errorf("socks5: reading auth reply: %w", err)
		}
		if status[1] != 0 {
			return errors.New("socks5: proxy rejected the credentials")
		}
	default:
		return errors.New("socks5: proxy accepts none of our authentication methods")
	}

	ip := target.Addr().As4()
	req := []byte{socksVersion, socksCmdConnect, 0, socksAddrIPv4, ip[0], ip[1], ip[2], ip[3],
		byte(target.Port() >> 8), byte(target.Port())}
	if _, err := conn.Write(req); err != nil {
		return err
	}
	var hdr [4]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return fmt.Errorf("socks5: reading connect reply: %w", err)
	}
	if hdr[1] != 0 {
		if msg, ok := socksErrors[hdr[1]]; ok {
			return fmt.Errorf("socks5: %s", msg)
		}
		return fmt.Errorf("socks5: error %d", hdr[1])
	}

	// The reply ends with the proxy's bound address and port, which we skip.
	var skip int
	switch hdr[3] {
	case socksAddrIPv4:
		skip = 4 + 2
	case socksAddrIPv6:
		skip = 16 + 2
	case socksAddrDomain:
		var n [1]byte
		if _, err := io.ReadFull(conn, n[:]); err != nil {
			return err
		}
		skip = int(n[0]) + 2
	default:
		return fmt.Errorf("socks5: unknown address type %d in reply", hdr[3])
	}
	if _, err := io.ReadFull(conn, make([]byte, skip)); err != nil {
		return fmt.Errorf("socks5: reading connect reply: %w", err)
	}
	return nil
}
