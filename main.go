// Command dht-scanner crawls the BitTorrent Mainline DHT, stores the name and
// the file list of every torrent it discovers in a SQLite database and shows
// the latest finds on a web page.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"dht-scanner/dht"
	"dht-scanner/metadata"
	"dht-scanner/store"
	"dht-scanner/web"
)

// passwordEnv names the environment variable holding the web page's password.
const passwordEnv = "WEB_PASSWORD"

// crawlingKey is the setting that says whether the scanner takes new work.
// It is kept in the database so that a pause outlives a restart; while it is
// absent the scanner crawls.
const crawlingKey = "crawling.enabled"

// status is a snapshot of the scanner's queues and counters. It is what the
// log line prints and what the web page's status line is made from.
type status struct {
	Crawling bool  `json:"crawling"` // false while paused
	Stored   int64 `json:"stored"`   // torrents in the database

	NodeQueue      int `json:"node_queue"`
	NodeQueueLimit int `json:"node_queue_limit"`
	HashQueue      int `json:"hash_queue"`
	HashQueueLimit int `json:"hash_queue_limit"`

	CrawlQueries int   `json:"crawl_queries"` // crawl queries waiting for a reply
	CrawlLimit   int   `json:"crawl_limit"`
	Lookups      int   `json:"lookups"` // peer lookups waiting for a reply
	WorkersBusy  int64 `json:"workers_busy"`
	Workers      int   `json:"workers"`

	// Counted from the start of the process.
	PacketsSent    uint64 `json:"packets_sent"`
	HashesSeen     uint64 `json:"hashes_seen"`
	HashesQueued   uint64 `json:"hashes_queued"`
	LookupsMade    uint64 `json:"lookups_made"`
	TorrentsOK     uint64 `json:"torrents_ok"`
	TorrentsFailed uint64 `json:"torrents_failed"`
	NoPeers        uint64 `json:"no_peers"`
	Blocked        uint64 `json:"blocked"`

	StartedAt string `json:"started_at"`
}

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
		proxyURL     = flag.String("proxy", "", "SOCKS5 proxy for metadata downloads, e.g. socks5://127.0.0.1:9050 for Tor, or unix:///run/tor/socks for one on a Unix socket")
		maxMetaSize  = flag.Int("max-meta-size", 1<<20, "largest torrent metadata accepted, in bytes; a torrent with more is not downloaded")
		dbPath       = flag.String("db", "dht-scanner.db", "SQLite database file the torrents are stored in")
		keep         = flag.Duration("keep", 7*24*time.Hour, "how long a torrent is kept in the database; 0 keeps everything")
		httpAddr     = flag.String("http", "127.0.0.1:8468", "TCP address of the web page and API; empty turns them off. The password comes from "+passwordEnv)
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

	db, err := store.Open(*dbPath)
	if err != nil {
		return err
	}
	defer db.Close()

	var (
		busy    atomic.Int64 // workers not idle
		fetched atomic.Uint64
		failed  atomic.Uint64
		noPeers atomic.Uint64
		started = time.Now().UTC()
	)
	crawler, err := dht.New(dht.Config{
		Addr:         *addr,
		Rate:         *rate,
		NodeQueue:    *nodeQueue,
		HashQueue:    *hashQueue,
		MaxCrawl:     *dhtCrawl,
		ReplyTimeout: *dhtTimeout,
		AllowPrivate: *allowPrivate,
		// Queueing a torrent that is already stored would only waste a
		// worker's time.
		Want: func(ih [20]byte) bool { return !db.Has(ih) },
	})
	if err != nil {
		return err
	}

	// The pause is read from the database before anything starts, so a
	// scanner that was paused comes back paused.
	if v, ok, err := db.Setting(ctx, crawlingKey); err != nil {
		return err
	} else if ok {
		enabled, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("setting %s in %s is %q, want true or false", crawlingKey, *dbPath, v)
		}
		crawler.SetPaused(!enabled)
	}
	// setCrawling is what the web page's button calls. The database is
	// written first: if that fails nothing changes, and what the page shows
	// stays true after a restart.
	var crawlingMu sync.Mutex
	setCrawling := func(enabled bool) error {
		crawlingMu.Lock()
		defer crawlingMu.Unlock()
		if err := db.SetSetting(crawlingKey, strconv.FormatBool(enabled)); err != nil {
			return err
		}
		crawler.SetPaused(!enabled)
		if enabled {
			log.Print("crawling resumed")
		} else {
			log.Print("crawling paused: no new work is taken, work under way is finished")
		}
		return nil
	}

	snapshot := func() status {
		s := &crawler.Stats
		crawling, lookups := crawler.Pending()
		// A count that fails leaves Stored at zero; the log says why.
		stored, err := db.Count(ctx)
		if err != nil && ctx.Err() == nil {
			log.Printf("counting stored torrents: %v", err)
		}
		return status{
			Crawling:       !crawler.Paused(),
			Stored:         stored,
			NodeQueue:      crawler.NodeQueueLen(),
			NodeQueueLimit: *nodeQueue,
			HashQueue:      crawler.HashQueueLen(),
			HashQueueLimit: *hashQueue,
			CrawlQueries:   crawling,
			CrawlLimit:     *dhtCrawl,
			Lookups:        lookups,
			WorkersBusy:    busy.Load(),
			Workers:        *workers,
			PacketsSent:    s.PacketsOut.Load(),
			HashesSeen:     s.Samples.Load(),
			HashesQueued:   s.Queued.Load(),
			LookupsMade:    s.Lookups.Load(),
			TorrentsOK:     fetched.Load(),
			TorrentsFailed: failed.Load(),
			NoPeers:        noPeers.Load(),
			Blocked:        s.Blocked.Load(),
			StartedAt:      started.Format(time.RFC3339),
		}
	}

	var server *web.Server
	if *httpAddr != "" {
		server, err = web.New(web.Config{
			Addr:        *httpAddr,
			Password:    os.Getenv(passwordEnv),
			Store:       db,
			Status:      func() any { return snapshot() },
			SetCrawling: setCrawling,
		})
		if err != nil {
			return err
		}
	}

	id := crawler.ID()
	log.Printf("listening on udp %s, node id %x", crawler.LocalAddr(), id[:])
	if proxy != nil {
		log.Printf("metadata downloads go through %s; DHT traffic is UDP and is not proxied", proxy.Addr)
	}
	log.Printf("torrents are stored in %s", *dbPath)
	if crawler.Paused() {
		log.Print("crawling is paused; resume it on the web page")
	}

	fetcher := &metadata.Fetcher{
		Timeout: *fetchTimeout,
		// An unreachable peer (or a proxy that is down) should fail fast. With
		// a proxy this covers only the connection to the proxy itself.
		DialTimeout: 3 * time.Second,
		MaxSize:     *maxMetaSize,
		Proxy:       proxy,
	}

	// fail stops everything when a part the scanner cannot do without ends
	// with an error. The first error is the one reported.
	var (
		failOnce sync.Once
		failure  error
	)
	fail := func(err error) {
		failOnce.Do(func() { failure = err })
		stop()
	}

	var wg sync.WaitGroup
	if server != nil {
		wg.Go(func() {
			log.Printf("web page on http://%s", *httpAddr)
			if err := server.Run(ctx); err != nil {
				fail(err)
			}
		})
	}

	// Each worker takes a hash from the queue, asks the DHT who has the
	// torrent and downloads its metadata from one of those peers. The workers
	// are the only consumers of the hash queue, so their pace is what pauses
	// and resumes the DHT crawl.
	//
	// The peer that served a torrent is not kept anywhere: its address is
	// personal data and nothing here needs it.
	for range *workers {
		wg.Go(func() {
			for {
				// Next hands out nothing while the scanner is paused.
				cand, ok := crawler.Next(ctx)
				if !ok {
					return
				}
				if db.Has(cand.InfoHash) {
					continue
				}
				busy.Add(1)
				info, err := fetchInfo(ctx, crawler, fetcher, cand, *verbose)
				busy.Add(-1)
				switch {
				case errors.Is(err, errNoPeers):
					noPeers.Add(1)
					continue
				case err != nil:
					failed.Add(1)
					continue
				}
				fresh, err := db.Add(cand.InfoHash, time.Now(), info)
				if err != nil {
					// The download is lost, the torrent is not: it is not in
					// the database, so it will be fetched again.
					failed.Add(1)
					log.Printf("storing torrent %x: %v", cand.InfoHash[:], err)
					continue
				}
				if fresh {
					fetched.Add(1)
				}
			}
		})
	}

	// Housekeeping: the statistics line, and the removal of torrents older
	// than -keep.
	wg.Go(func() {
		purge := func() {
			if *keep <= 0 {
				return
			}
			n, err := db.Purge(time.Now().Add(-*keep))
			switch {
			case err != nil:
				log.Printf("removing old torrents: %v", err)
			case n > 0:
				log.Printf("removed %d torrents older than %v", n, *keep)
			}
		}
		purge()
		report := time.NewTicker(10 * time.Second)
		defer report.Stop()
		expire := time.NewTicker(10 * time.Minute)
		defer expire.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-expire.C:
				purge()
			case <-report.C:
				s := snapshot()
				state := "on"
				if !s.Crawling {
					state = "paused"
				}
				log.Printf("crawling=%s | queues: nodes=%d/%d hashes=%d/%d | in flight: crawl=%d/%d lookups=%d workers=%d/%d | dht: sent=%d hashes=%d queued=%d lookups=%d | torrents: ok=%d failed=%d no_peers=%d | blocked=%d | stored=%d",
					state, s.NodeQueue, s.NodeQueueLimit, s.HashQueue, s.HashQueueLimit,
					s.CrawlQueries, s.CrawlLimit, s.Lookups, s.WorkersBusy, s.Workers,
					s.PacketsSent, s.HashesSeen, s.HashesQueued, s.LookupsMade,
					s.TorrentsOK, s.TorrentsFailed, s.NoPeers, s.Blocked, s.Stored)
			}
		}
	})

	if err := crawler.Run(ctx); err != nil {
		fail(err)
	}
	stop() // the crawler is done: everything else must stop too
	wg.Wait()
	return failure
}

var errNoPeers = errors.New("no peers known for this torrent")

// fetchInfo looks up the candidate's peers and tries them in turn until one
// delivers a usable info dictionary.
func fetchInfo(ctx context.Context, crawler *dht.Crawler, f *metadata.Fetcher, cand dht.Candidate, verbose bool) (*metadata.Info, error) {
	peers, err := crawler.Peers(ctx, cand)
	if err != nil {
		return nil, err
	}
	if len(peers) == 0 {
		return nil, errNoPeers
	}
	for _, peer := range peers {
		var raw []byte
		if raw, err = f.Fetch(ctx, cand.InfoHash, peer); err == nil {
			var info *metadata.Info
			if info, err = metadata.ParseInfo(raw); err == nil {
				return info, nil
			}
		}
		if ctx.Err() != nil {
			break
		}
		if verbose {
			log.Printf("metadata %x from %s: %v", cand.InfoHash[:], peer, err)
		}
	}
	return nil, err
}
