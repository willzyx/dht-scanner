package dht

import (
	"encoding/binary"
	"math/rand/v2"
	"net/netip"

	"dht-scanner/bencode"
)

// ID is a 160-bit DHT node ID or info hash.
type ID [20]byte

// Node is a DHT node as advertised in a find_node/get_peers reply.
type Node struct {
	ID   ID
	Addr netip.AddrPort
}

// compactNodeLen is the size of one IPv4 "compact node info" entry (BEP 5):
// 20-byte ID, 4-byte IP, 2-byte big-endian port.
const compactNodeLen = 26

// parseCompactNodes decodes at most max entries; a trailing partial entry is
// ignored.
func parseCompactNodes(s string, max int) []Node {
	n := min(len(s)/compactNodeLen, max)
	nodes := make([]Node, 0, n)
	for i := range n {
		e := s[i*compactNodeLen : (i+1)*compactNodeLen]
		var node Node
		copy(node.ID[:], e[:20])
		ip := netip.AddrFrom4([4]byte{e[20], e[21], e[22], e[23]})
		node.Addr = netip.AddrPortFrom(ip, binary.BigEndian.Uint16([]byte(e[24:26])))
		nodes = append(nodes, node)
	}
	return nodes
}

// neighborID returns an ID sharing its first 15 bytes with target. Presenting
// it makes us look like a close neighbour, so the remote node keeps us in its
// routing table and other nodes are sent our way.
func neighborID(target, own ID) ID {
	var id ID
	copy(id[:15], target[:15])
	copy(id[15:], own[15:])
	return id
}

func randomID() ID {
	var id ID
	binary.LittleEndian.PutUint64(id[0:], rand.Uint64())
	binary.LittleEndian.PutUint64(id[8:], rand.Uint64())
	binary.LittleEndian.PutUint32(id[16:], rand.Uint32())
	return id
}

// queryTID is the transaction ID of bootstrap queries, the only ones whose
// replies are not matched to a request.
const queryTID = "aa"

func findNodeQuery(id, target ID) []byte {
	return bencode.Encode(bencode.Dict{
		"t": queryTID,
		"y": "q",
		"q": "find_node",
		"a": bencode.Dict{"id": id[:], "target": target[:]},
	})
}

// sampleQuery builds a BEP 51 sample_infohashes query. Nodes that implement
// it return info hashes from their announce store together with the nodes
// closest to target; most others treat it as a plain find_node.
func sampleQuery(tid uint32, id, target ID) []byte {
	return bencode.Encode(bencode.Dict{
		"t": binary.BigEndian.AppendUint32(nil, tid),
		"y": "q",
		"q": "sample_infohashes",
		"a": bencode.Dict{"id": id[:], "target": target[:]},
	})
}

func getPeersQuery(tid uint32, id, infoHash ID) []byte {
	return bencode.Encode(bencode.Dict{
		"t": binary.BigEndian.AppendUint32(nil, tid),
		"y": "q",
		"q": "get_peers",
		"a": bencode.Dict{"id": id[:], "info_hash": infoHash[:]},
	})
}

// compactPeerLen is the size of one IPv4 "compact peer info" entry: 4-byte IP
// and 2-byte big-endian port.
const compactPeerLen = 6

func parseCompactPeer(s string) (netip.AddrPort, bool) {
	if len(s) != compactPeerLen {
		return netip.AddrPort{}, false
	}
	ip := netip.AddrFrom4([4]byte{s[0], s[1], s[2], s[3]})
	return netip.AddrPortFrom(ip, binary.BigEndian.Uint16([]byte(s[4:6]))), true
}

func reply(tid string, r bencode.Dict) []byte {
	return bencode.Encode(bencode.Dict{"t": tid, "y": "r", "r": r})
}

func errorReply(tid string, code int, msg string) []byte {
	return bencode.Encode(bencode.Dict{"t": tid, "y": "e", "e": []any{code, msg}})
}
