// Package metadata downloads a torrent's info dictionary from a peer using the
// extension protocol (BEP 10) and ut_metadata (BEP 9). No torrent content is
// ever requested.
package metadata

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"time"

	"dht-scanner/bencode"
)

const (
	protocol = "BitTorrent protocol"
	pieceLen = 16384 // ut_metadata piece size

	extended        = 20 // BEP 10 message ID
	extHandshake    = 0
	localUtMetadata = 1 // the ID we ask peers to use for ut_metadata

	msgData   = 1
	msgReject = 2

	// Regular messages are skipped unread, so the cap only guards against
	// nonsense lengths. Extended messages are buffered, and the buffer is
	// made on the strength of the length alone, before a byte of the message
	// has come. The largest one there is reason to expect is a metadata piece
	// with its short header; the cap is twice that.
	maxMessageLen  = 8 << 20
	maxExtendedLen = 2 * pieceLen
)

// Fetcher downloads info dictionaries.
type Fetcher struct {
	// Timeout limits everything done with one peer: connecting (through
	// Proxy if set), the handshakes and the download.
	Timeout time.Duration
	// DialTimeout, if positive, is a tighter limit for the TCP connection
	// alone: to the peer, or to the proxy when one is used.
	DialTimeout time.Duration
	MaxSize     int    // largest metadata_size accepted, in bytes
	Proxy       *Proxy // optional SOCKS5 proxy for every connection
}

// Fetch connects to peer and returns the raw info dictionary of infoHash. The
// result is verified against the info hash before being returned.
func (f *Fetcher) Fetch(ctx context.Context, infoHash [20]byte, peer netip.AddrPort) ([]byte, error) {
	deadline := time.Now().Add(f.Timeout)
	connectBy := deadline
	if f.DialTimeout > 0 && f.DialTimeout < f.Timeout {
		connectBy = time.Now().Add(f.DialTimeout)
	}
	network, addr := "tcp4", peer.String()
	if f.Proxy != nil {
		network, addr = "tcp", f.Proxy.Addr
		if f.Proxy.Unix {
			network = "unix"
		}
	}
	d := net.Dialer{Deadline: connectBy}
	conn, err := d.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()

	if err := conn.SetDeadline(deadline); err != nil {
		return nil, err
	}
	if f.Proxy != nil {
		if err := f.Proxy.connect(conn, peer); err != nil {
			return nil, err
		}
	}
	return fetch(conn, infoHash, f.MaxSize)
}

func fetch(rw io.ReadWriter, infoHash [20]byte, maxSize int) ([]byte, error) {
	var hs [68]byte
	hs[0] = byte(len(protocol))
	copy(hs[1:], protocol)
	hs[25] = 0x10 // reserved[5]: extension protocol supported
	copy(hs[28:], infoHash[:])
	if _, err := rand.Read(hs[48:]); err != nil {
		return nil, err
	}
	if _, err := rw.Write(hs[:]); err != nil {
		return nil, err
	}

	r := bufio.NewReaderSize(rw, 32<<10)
	var resp [68]byte
	if _, err := io.ReadFull(r, resp[:]); err != nil {
		return nil, fmt.Errorf("reading handshake: %w", err)
	}
	switch {
	case resp[0] != byte(len(protocol)) || string(resp[1:20]) != protocol:
		return nil, errors.New("not a BitTorrent peer")
	case resp[25]&0x10 == 0:
		return nil, errors.New("peer does not support the extension protocol")
	case !bytes.Equal(resp[28:48], infoHash[:]):
		return nil, errors.New("peer answered for a different info hash")
	}

	hello := bencode.Encode(bencode.Dict{"m": bencode.Dict{"ut_metadata": localUtMetadata}})
	if err := writeExtended(rw, extHandshake, hello); err != nil {
		return nil, err
	}

	var (
		remoteID byte   // peer's ID for ut_metadata, 0 until its handshake arrives
		size     int    // metadata_size announced by the peer
		meta     []byte // pieces received so far, in order
		next     int    // index of the piece we are waiting for
	)
	request := func(piece int) error {
		return writeExtended(rw, remoteID, bencode.Encode(bencode.Dict{"msg_type": 0, "piece": piece}))
	}

	for {
		payload, err := readExtended(r)
		if err != nil {
			return nil, err
		}
		if len(payload) == 0 {
			return nil, errors.New("empty extended message")
		}
		ext, body := payload[0], payload[1:]

		switch {
		case ext == extHandshake && remoteID == 0:
			d, _, err := bencode.DecodeDict(body)
			if err != nil {
				return nil, fmt.Errorf("extension handshake: %w", err)
			}
			id, _ := bencode.Int(bencode.Sub(d, "m"), "ut_metadata")
			if id <= 0 || id > 255 {
				return nil, errors.New("peer does not support ut_metadata")
			}
			sz, _ := bencode.Int(d, "metadata_size")
			if sz <= 0 || sz > int64(maxSize) {
				return nil, fmt.Errorf("metadata size %d outside (0, %d]", sz, maxSize)
			}
			remoteID, size = byte(id), int(sz)
			if err := request(0); err != nil {
				return nil, err
			}

		case ext == localUtMetadata && remoteID != 0:
			d, n, err := bencode.DecodeDict(body)
			if err != nil {
				return nil, fmt.Errorf("ut_metadata message: %w", err)
			}
			switch msgType, _ := bencode.Int(d, "msg_type"); msgType {
			case msgReject:
				return nil, errors.New("peer rejected the metadata request")
			case msgData:
				if piece, ok := bencode.Int(d, "piece"); !ok || piece != int64(next) {
					return nil, fmt.Errorf("got piece %d, want %d", piece, next)
				}
				data := body[n:]
				if want := min(pieceLen, size-len(meta)); len(data) != want {
					return nil, fmt.Errorf("piece %d is %d bytes, want %d", next, len(data), want)
				}
				meta = append(meta, data...)
				if len(meta) == size {
					return meta, verify(meta, infoHash)
				}
				next++
				if err := request(next); err != nil {
					return nil, err
				}
			}
		}
	}
}

// verify checks meta against a v1 (SHA-1) or v2 (truncated SHA-256) info hash.
func verify(meta []byte, infoHash [20]byte) error {
	if sha1.Sum(meta) == infoHash {
		return nil
	}
	if v2 := sha256.Sum256(meta); bytes.Equal(v2[:20], infoHash[:]) {
		return nil
	}
	return errors.New("metadata does not match the info hash")
}

func writeExtended(w io.Writer, extID byte, payload []byte) error {
	msg := make([]byte, 6, 6+len(payload))
	binary.BigEndian.PutUint32(msg, uint32(2+len(payload)))
	msg[4], msg[5] = extended, extID
	_, err := w.Write(append(msg, payload...))
	return err
}

// readExtended returns the payload of the next extended message (extension ID
// byte included), skipping keep-alives and every other message type.
func readExtended(r *bufio.Reader) ([]byte, error) {
	for {
		var hdr [4]byte
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			return nil, err
		}
		length := binary.BigEndian.Uint32(hdr[:])
		if length == 0 {
			continue // keep-alive
		}
		if length > maxMessageLen {
			return nil, fmt.Errorf("message of %d bytes is too large", length)
		}
		id, err := r.ReadByte()
		if err != nil {
			return nil, err
		}
		if id != extended {
			if _, err := r.Discard(int(length - 1)); err != nil {
				return nil, err
			}
			continue
		}
		if length > maxExtendedLen {
			return nil, fmt.Errorf("extended message of %d bytes is too large", length)
		}
		payload := make([]byte, length-1)
		if _, err := io.ReadFull(r, payload); err != nil {
			return nil, err
		}
		return payload, nil
	}
}
