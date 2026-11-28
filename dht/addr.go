package dht

import (
	"net"
	"net/netip"
)

// reserved lists the IPv4 ranges that are never public unicast addresses
// (RFC 6890): private, shared, loopback, link-local, documentation,
// benchmarking, multicast and reserved space.
var reserved = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),       // "this network"
	netip.MustParsePrefix("10.0.0.0/8"),      // private
	netip.MustParsePrefix("100.64.0.0/10"),   // carrier-grade NAT, also VPN meshes
	netip.MustParsePrefix("127.0.0.0/8"),     // loopback
	netip.MustParsePrefix("169.254.0.0/16"),  // link-local, cloud metadata
	netip.MustParsePrefix("172.16.0.0/12"),   // private
	netip.MustParsePrefix("192.0.0.0/24"),    // IETF protocol assignments
	netip.MustParsePrefix("192.0.2.0/24"),    // documentation
	netip.MustParsePrefix("192.88.99.0/24"),  // 6to4 relay anycast
	netip.MustParsePrefix("192.168.0.0/16"),  // private
	netip.MustParsePrefix("198.18.0.0/15"),   // benchmarking
	netip.MustParsePrefix("198.51.100.0/24"), // documentation
	netip.MustParsePrefix("203.0.113.0/24"),  // documentation
	netip.MustParsePrefix("224.0.0.0/4"),     // multicast
	netip.MustParsePrefix("240.0.0.0/4"),     // reserved, includes broadcast
}

// isPublic reports whether ip is an IPv4 address on the public Internet and
// outside every network in local.
func isPublic(ip netip.Addr, local []netip.Prefix) bool {
	if !ip.Is4() {
		return false
	}
	for _, p := range reserved {
		if p.Contains(ip) {
			return false
		}
	}
	for _, p := range local {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

// localNetworks returns the IPv4 networks this host is directly attached to.
// They are off limits even when they use public address space: the crawler
// has no business talking to its own neighbours or to itself.
func localNetworks() []netip.Prefix {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	var local []netip.Prefix
	for _, a := range addrs {
		ipnet, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		ip, ok := netip.AddrFromSlice(ipnet.IP)
		if !ok || !ip.Unmap().Is4() {
			continue
		}
		ones, _ := ipnet.Mask.Size()
		// A mask this short would be a default route rather than a network
		// the host sits on; honouring it would block the whole Internet.
		if ones < 8 {
			continue
		}
		local = append(local, netip.PrefixFrom(ip.Unmap(), ones).Masked())
	}
	return local
}
