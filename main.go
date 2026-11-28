// Command dht-scanner crawls the BitTorrent Mainline DHT and prints the file
// list of every torrent it discovers as JSON Lines on stdout.
package main

import (
	"context"
	"encoding/hex"
	"errors"
	"flag"
	"log"
	"net/netip"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"dht-scanner/dedup"
	"dht-scanner/dht"
	"dht-scanner/metadata"
)

type torrentEvent struct {
	Type      string          `json:"type"`
	TS        string          `json:"ts"`
	InfoHash  string          `json:"infohash"`
	Name      string          `json:"name"`
	TotalSize int64           `json:"total_size"`
	Files     []metadata.File `json:"files"`
	Peer      string          `json:"peer"`
}

type nodeEvent struct {
	Type string `json:"type"`
	TS   string `json:"ts"`
	ID   string `json:"id"`
	Addr string `json:"addr"`
}

type seenEvent struct {
	Type     string `json:"type"`
	TS       string `json:"ts"`
	InfoHash string `json:"infohash"`
	From     string `json:"from"`
}

func now() string { return time.Now().UTC().Format(time.RFC3339) }

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	var (
		addr         = flag.String("addr", ":6881", "UDP address to listen on")
		rate         = flag.Int("rate", 500, "DHT nodes visited per second")
		workers      = flag.Int("workers", 0, "concurrent metadata downloads (default 1000, or 100 with -proxy)")
		nodeQueue    = flag.Int("node-queue", 1024, "unvisited DHT nodes above which no new ones are taken in")
		hashQueue    = flag.Int("hash-queue", 1024, "queued info hashes at which the DHT crawl pauses until the workers catch up")
		dhtCrawl     = flag.Int("dht-crawl", 16, "DHT nodes visited at once (crawl queries waiting for a reply)")
		dhtTimeout   = flag.Duration("dht-timeout", 5*time.Second, "how long to wait for a DHT node's reply")
		fetchTimeout = flag.Duration("fetch-timeout", 30*time.Second, "time limit for downloading metadata from one peer, connecting included")
		proxyURL     = flag.String("proxy", "", "SOCKS5 proxy for metadata downloads, e.g. socks5://127.0.0.1:9050 for Tor")
		maxMetaSize  = flag.Int("max-meta-size", 10<<20, "largest torrent metadata accepted, in bytes")
		logNodes     = flag.Bool("log-nodes", false, `also emit a "node" event for every new DHT node`)
		logSeen      = flag.Bool("log-seen", false, `also emit a "seen" event for every new info hash in get_peers`)
		allowPrivate = flag.Bool("allow-private", false, "talk to private and loopback addresses (lab use)")
		verbose      = flag.Bool("v", false, "log every failed metadata download to stderr")
	)
	flag.Parse()

	// A proxy such as Tor cannot carry as many streams, so it gets fewer
	// workers.
	var proxy *metadata.Proxy
	defaultWorkers := 1000
	if *proxyURL != "" {
		var err error
		if proxy, err = metadata.ParseProxy(*proxyURL); err != nil {
			return err
		}
		defaultWorkers = 100
	}
	if *workers <= 0 {
		*workers = defaultWorkers
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	out := newOutput(os.Stdout, func(err error) {
		log.Printf("writing to stdout: %v", err)
		stop()
	})
	defer out.Flush()

	cfg := dht.Config{
		Addr:         *addr,
		Rate:         *rate,
		NodeQueue:    *nodeQueue,
		HashQueue:    *hashQueue,
		MaxCrawl:     *dhtCrawl,
		ReplyTimeout: *dhtTimeout,
		AllowPrivate: *allowPrivate,
	}
	if *logNodes {
		cfg.OnNode = func(n dht.Node) {
			out.Emit(nodeEvent{"node", now(), hex.EncodeToString(n.ID[:]), n.Addr.String()})
		}
	}
	if *logSeen {
		seen := dedup.New[[20]byte](1_000_000)
		cfg.OnGetPeers = func(ih [20]byte, from netip.AddrPort) {
			if seen.Add(ih) {
				out.Emit(seenEvent{"seen", now(), hex.EncodeToString(ih[:]), from.String()})
			}
		}
	}
	var (
		done    = dedup.New[[20]byte](2_000_000) // torrents already reported
		busy    atomic.Int64                     // workers not idle
		fetched atomic.Uint64
		failed  atomic.Uint64
		noPeers atomic.Uint64
	)
	// Queueing a torrent we already have would only waste a worker's time.
	cfg.Want = func(ih [20]byte) bool { return !done.Has(ih) }
	crawler, err := dht.New(cfg)
	if err != nil {
		return err
	}
	id := crawler.ID()
	log.Printf("listening on udp %s, node id %x", crawler.LocalAddr(), id[:])
	if proxy != nil {
		log.Printf("metadata downloads go through %s; DHT traffic is UDP and is not proxied", proxy.Addr)
	}

	fetcher := &metadata.Fetcher{
		Timeout: *fetchTimeout,
		// An unreachable peer (or a proxy that is down) should fail fast. With
		// a proxy this covers only the connection to the proxy itself.
		DialTimeout: 3 * time.Second,
		MaxSize:     *maxMetaSize,
		Proxy:       proxy,
	}

	// Each worker takes a hash from the queue, asks the DHT who has the
	// torrent and downloads its metadata from one of those peers. The workers
	// are the only consumers of the hash queue, so their pace is what pauses
	// and resumes the DHT crawl.
	var wg sync.WaitGroup
	for range *workers {
		wg.Go(func() {
			for {
				var cand dht.Candidate
				select {
				case <-ctx.Done():
					return
				case cand = <-crawler.Candidates():
				}
				if done.Has(cand.InfoHash) {
					continue
				}
				busy.Add(1)
				info, peer, err := fetchInfo(ctx, crawler, fetcher, cand, *verbose)
				busy.Add(-1)
				switch {
				case errors.Is(err, errNoPeers):
					noPeers.Add(1)
					continue
				case err != nil:
					failed.Add(1)
					continue
				}
				if !done.Add(cand.InfoHash) {
					continue
				}
				fetched.Add(1)
				out.EmitNow(torrentEvent{
					Type:      "torrent",
					TS:        now(),
					InfoHash:  hex.EncodeToString(cand.InfoHash[:]),
					Name:      info.Name,
					TotalSize: info.TotalSize,
					Files:     info.Files,
					Peer:      peer.String(),
				})
			}
		})
	}

	wg.Go(func() {
		flush := time.NewTicker(500 * time.Millisecond)
		defer flush.Stop()
		report := time.NewTicker(10 * time.Second)
		defer report.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-flush.C:
				out.Flush()
			case <-report.C:
				s := &crawler.Stats
				crawling, lookups := crawler.Pending()
				log.Printf("queues: nodes=%d/%d hashes=%d/%d | in flight: crawl=%d/%d lookups=%d workers=%d/%d | dht: sent=%d hashes=%d queued=%d lookups=%d | torrents: ok=%d failed=%d no_peers=%d | blocked=%d",
					crawler.NodeQueueLen(), *nodeQueue, crawler.HashQueueLen(), *hashQueue,
					crawling, *dhtCrawl, lookups, busy.Load(), *workers,
					s.PacketsOut.Load(), s.Samples.Load(), s.Queued.Load(), s.Lookups.Load(),
					fetched.Load(), failed.Load(), noPeers.Load(), s.Blocked.Load())
			}
		}
	})

	err = crawler.Run(ctx)
	stop() // a crawler failure must also stop the workers
	wg.Wait()
	return err
}

var errNoPeers = errors.New("no peers known for this torrent")

// fetchInfo looks up the candidate's peers and tries them in turn. It returns
// the first usable info dictionary together with the peer that served it.
func fetchInfo(ctx context.Context, crawler *dht.Crawler, f *metadata.Fetcher, cand dht.Candidate, verbose bool) (*metadata.Info, netip.AddrPort, error) {
	peers, err := crawler.Peers(ctx, cand)
	if err != nil {
		return nil, netip.AddrPort{}, err
	}
	if len(peers) == 0 {
		return nil, netip.AddrPort{}, errNoPeers
	}
	for _, peer := range peers {
		var raw []byte
		if raw, err = f.Fetch(ctx, cand.InfoHash, peer); err == nil {
			var info *metadata.Info
			if info, err = metadata.ParseInfo(raw); err == nil {
				return info, peer, nil
			}
		}
		if ctx.Err() != nil {
			break
		}
		if verbose {
			log.Printf("metadata %x from %s: %v", cand.InfoHash[:], peer, err)
		}
	}
	return nil, netip.AddrPort{}, err
}
