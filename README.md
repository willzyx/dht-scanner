# dht-scanner

Crawls the BitTorrent Mainline DHT and keeps, for every torrent it finds, the name and the list of files with their sizes. The torrents go into a SQLite database, stay there for a week, and are shown on a web page that lists the latest finds and adds new ones as they come in. It never downloads a torrent's content, only the few kilobytes of metadata that describe it.

The scanner paces itself. It asks the DHT for new torrents only as fast as it can fetch their metadata, so a slow downloader means a quiet crawler rather than a growing backlog. In the default setup metadata is fetched through Tor, and the whole thing sends about six UDP packets a second.

## How it works

`docker compose up -d` starts two containers:

- **`dht-crawler`**: the scanner, its database and its web page.
- **`dht-tor`**: a Tor client, through which the scanner connects to peers. It opens no port: it listens on a Unix socket in a volume the two containers share, so nothing else on the host or the network can use it.

Both run as an unprivileged user with every capability dropped, on a read-only file system with volumes for what they have to write, and with a ceiling of 256 MB of memory.

A torrent goes through four steps.

1. **Entering the network.** At start the scanner asks four well-known DHT routers for the addresses of some nodes. This happens once.
2. **The crawl.** The scanner takes a node from the *node queue* and asks it for a sample of the info hashes it stores peers for ([BEP 51](https://www.bittorrent.org/beps/bep_0051.html), `sample_infohashes`). The reply carries two things: hashes, which go on the *hash queue* unless the torrent is already in the database, and the addresses of other nodes, which go back on the node queue. From one reply at most a hundred hashes and sixteen nodes are taken, so that no single node decides what the scanner does next. Every query aims at a random point of the DHT's address space, so each step lands in a different part of the network.
3. **Finding peers.** A worker takes a hash from the hash queue and asks the node the hash came from who has that torrent (`get_peers`). That node listed the hash because it stores its peers, so one question to it is enough.
4. **Fetching the metadata.** The worker tries the peers it was given, up to eight, one after another: BitTorrent handshake, extension protocol ([BEP 10](https://www.bittorrent.org/beps/bep_0010.html)), `ut_metadata` ([BEP 9](https://www.bittorrent.org/beps/bep_0009.html)). What arrives is checked against the info hash (SHA-1, or SHA-256 for v2 torrents) before anything is read from it, so a peer cannot make up a file list. The first peer that delivers ends the search, and the torrent is stored: its name, the number and total size of its files, and the first 150 of them.

The scanner also answers the queries other nodes send it and presents itself to every node as a close neighbour. Torrents that are announced to it as a result join the hash queue too. This adds a handful of torrents a minute.

### Pacing

The two queues are thresholds, not capacities: crossing one slows the crawl down, and nothing is thrown away because of it.

| What | Default | Flag |
|---|---|---|
| Hash queue: at this many queued hashes the crawl stops, and resumes as the workers bring the queue back under it | 1024 | `-hash-queue` |
| Node queue: above this many unvisited nodes no more are taken in | 1024 | `-node-queue` |
| Nodes being asked for hashes at once | 16 | `-dht-crawl` |
| Workers: each is either waiting for peers from the DHT or fetching metadata | 100 with a proxy, 1000 without | `-workers` |
| Wait for a DHT node's reply | 5 s | `-dht-timeout` |
| Time for one peer, connecting included | 30 s | `-fetch-timeout` |

Replies that were already on their way when the crawl stopped are still accepted, so the hash queue sits a little above its threshold. A node that is passed over while the node queue is full is not remembered, and is taken in the next time some reply mentions it.

Once the hash queue has filled, the workers set the pace of everything: the crawl sends a query only when they have made room.

### What goes where on the network

- **DHT traffic is UDP and leaves from the host's own address**, port 6881. Tor cannot carry UDP. To a network monitor the host looks like a BitTorrent client, which is worth knowing before running this on a work machine or with a hosting provider that forbids torrents.
- **Connections to peers are TCP and go through Tor.** Peers see the address of a Tor exit. The Tor Project asks people not to run BitTorrent over Tor; the traffic here is metadata only and small, and `-workers` is the knob that keeps it so.
- **Peers on ports below 1024 are not connected to.** A peer's address is whatever a DHT node says it is, BitTorrent clients do not listen down there, and mail and SSH servers do.
- **Nothing is ever sent to a private, reserved or local address.** That covers `10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`, loopback, link-local (the cloud metadata address included), `100.64.0.0/10`, the documentation, benchmarking, multicast and reserved ranges, and every network the host is directly attached to. The check sits at the one place a UDP packet leaves the scanner, and peer addresses pass the same filter before a worker sees them. IPv6 is not used at all.
- **The web page listens on every address of the host**, port 8468, in plain HTTP, so that it can be opened from the local network. On a host with a public address that means from the Internet too: see [The web page](#the-web-page).

## Machine requirements

- Linux with Docker and compose v2. The compose file uses host networking, which a DHT node needs.
- Internet. The UDP port does not have to be reachable from outside: the scanner works behind NAT.
- TCP port 8468 and UDP port 6881 must be free. If 8468 is taken, set `WEB_PORT` in `.env` to another port for the web page. Tor takes no port; to use a Tor the host already runs, delete the `tor` service and point `-proxy` at it, e.g. `socks5://127.0.0.1:9050`.
- Disk for the database: through Tor about 24 thousand torrents a day at 2.6 KB each, so roughly 65 MB a day and under 500 MB for the week that is kept. These are estimates from a sample of 434 torrents, not a measured week.

It is light. A few minutes after the start the scanner uses about 14 MB of RAM and Tor about 65 MB, 1 to 2% of a core each. The images are 27 MB and 53 MB. Nothing in the scanner grows with the time it runs: its queues and its memories of what it has seen have a fixed size. A run of several days has not been measured all the same.

What strangers send is bounded too, see [Limits on what a torrent may be](#limits-on-what-a-torrent-may-be). The scanner's container may use 256 MB (`mem_limit` in [docker-compose.yml](docker-compose.yml)). That is a ceiling and not what it takes: past it Docker restarts the container and leaves the rest of the host alone.

## Setup

```sh
cp .env.example .env
chmod 600 .env
```

Put the password of the web page into `WEB_PASSWORD` in `.env`. Compose refuses to do anything without it, and the scanner refuses to start with an empty one. `WEB_PORT` in the same file moves the page to another port.

## Running

```sh
docker compose up -d --build
docker logs -f dht-crawler
```

Then open <http://127.0.0.1:8468>, or port 8468 of the host from another machine on the local network, and log in. The first torrents come 20 to 40 seconds after the start, once Tor has connected.

The log has a line of statistics every 10 seconds:

```
crawling=on | queues: nodes=1024/1024 hashes=1032/1024 | in flight: crawl=0/16 lookups=0 workers=100/100 | dht: sent=1171 hashes=1829 queued=1723 lookups=691 | torrents: ok=37 failed=127 no_peers=427 | blocked=0 | stored=37
```

- `crawling`: `on`, or `paused` after the button on the web page.
- `queues`: the two queues against their thresholds.
- `in flight`: crawl queries waiting for a reply, peer lookups waiting for a reply, and busy workers.
- `dht`: UDP packets sent, hashes received, hashes that were new and queued, peer lookups made. These and the next two groups count from the start of the process.
- `torrents`: stored; given up on after every peer failed; dropped because the node no longer knew a peer.
- `blocked`: packets not sent because the address was not public.
- `stored`: torrents in the database right now.

In a 34-minute run through Tor the scanner found 579 torrents, about 17 a minute. Of the hashes looked up, 61% had no peers left at the node that listed them, and of the rest about 15% gave up their metadata. Most peers are simply unreachable.

## The web page

One page: the latest torrents, newest on top. It opens with the latest hundred. Each shows when it was found, its name, total size, number of files, info hash and its first five files; a button under it loads the rest of the files that were kept, 150 at most. Every three seconds the page asks for what was found since and puts it on top. A line at the top shows how many torrents are stored and how busy the scanner is. There is no search.

- **Pause crawling / Resume crawling.** The button next to the status line stops the scanner taking new work: it visits no further DHT nodes, and the workers take no further hashes. Work already under way is finished, which for a worker in the middle of a torrent's peers can take a few minutes. Both queues stay as they are, and resuming continues from them. While paused the scanner still answers the queries other DHT nodes send it, and the database and this page work as usual. The switch is kept in the database, so a scanner that was paused comes back paused after a restart.

- **Password.** The page and the API need a session, which the login form opens with `WEB_PASSWORD`. A session lasts seven days and lives in the scanner's memory, so a restart logs everyone out. Five wrong passwords from one address within a minute and that address has to wait.
- **Plain HTTP, open to the local network.** There is no TLS in the scanner, and as set up in [docker-compose.yml](docker-compose.yml) it listens on every address of the host: `http://HOST:8468` works from any machine that can reach it. The password and the session cookie travel in clear text, which is tolerable on a network you trust and nowhere else. If the host has a public address, do not leave it so: change `0.0.0.0` in `-http` to `127.0.0.1` or to the host's address on the local network, or close the port in the firewall, and for access from outside use an SSH tunnel (`ssh -L 8468:127.0.0.1:8468 host`) or a reverse proxy with TLS.
- **Names are untrusted text.** Torrent and file names are written by strangers. The page puts them into the document as text only, and a Content-Security-Policy forbids inline scripts and anything from another origin.

### API

The same session cookie opens the API. Everything is `GET` and returns JSON.

| Path | Returns |
|---|---|
| `/api/torrents` | the latest torrents, newest first; `limit` up to 200, 50 by default |
| `/api/torrents?before=ID` | torrents older than `ID`, newest first |
| `/api/torrents?after=ID` | torrents found after `ID`, oldest first: ask again with the last `id` you got to follow the list |
| `/api/torrents/INFOHASH` | one torrent with all the files kept for it, 150 at most |
| `/api/stats` | the scanner's queues and counters; `crawling` is `false` while paused |

One request changes something: `POST /api/crawling` with the JSON body `{"enabled": false}` pauses the scanner and `{"enabled": true}` resumes it. The body has to be sent as `application/json`.

```json
{"id":37,"infohash":"0123456789abcdef0123456789abcdef01234567","found_at":"2026-11-28T20:28:30Z","name":"Example","total_size":1048586,"file_count":2,"files":[{"path":"docs/readme.txt","size":10},{"path":"setup.exe","size":1048576}]}
```

In a listing `files` holds the first five files, and under the torrent's own path the first 150. `file_count` and `total_size` always cover every file of the torrent, those that were not kept included. `id` grows with every torrent stored and is never reused.

```sh
curl -s -c cookies.txt --data-urlencode "password=$WEB_PASSWORD" http://127.0.0.1:8468/login
curl -s -b cookies.txt 'http://127.0.0.1:8468/api/torrents?limit=5'
curl -s -b cookies.txt -H 'Content-Type: application/json' -d '{"enabled":false}' http://127.0.0.1:8468/api/crawling
```

## Where the data lives

One Docker volume, **`dht-scanner-data`**, holds a SQLite database with two tables. `torrent` has a row per torrent:

| Column | What |
|---|---|
| `id` | grows with every torrent; the order of discovery |
| `infohash` | the torrent's info hash, 20 bytes |
| `found_at` | when the metadata arrived, Unix seconds |
| `data` | the torrent's name, the number and total size of its files and the first 150 of them (path and size), as one protobuf message |

The message is described in [store/torrent.proto](store/torrent.proto); on a sample of 434 torrents it is a quarter smaller than the same data in JSON. The price is that `sqlite3` alone cannot show a torrent's name or files: read them through the API, or decode `data` with the `.proto`.

`setting` holds the scanner's own switches as `key` and `value`. There is one: `crawling.enabled`, `true` or `false`, written by the pause button; while the row is absent the scanner crawls.

- **A torrent is kept for a week** (`-keep`), then deleted. If it is found again later, it is stored as a new find.
- **The peer that served a torrent is not stored**, nor is anything else about who has it.
- **Torrent names can be anything**, the names of illegal content included.

### Limits on what a torrent may be

A torrent's description is written by whoever made the torrent, and the only thing known about it is that it matches its hash. So everything taken from it has a limit, and a row of the database cannot grow past about 160 KB.

| Limit | Value | Past it |
|---|---|---|
| Metadata of one torrent | 1 MB (`-max-meta-size`) | the torrent is not downloaded: the peer says the size first, and the connection is dropped there |
| One message from a peer | 32 KB, twice a piece of metadata | the peer is given up on |
| Values in the metadata (every string, number, list and dictionary) | 250 000, room for about fifty thousand files | the torrent is refused |
| Files kept | the first 150 | the rest are counted and sized, not stored |
| Name and each file path | 1024 bytes | cut |
| A file's size | from 0 up | a negative size counts as 0 |
| Values in one DHT packet or peer message | 4096 | the packet is ignored, the peer is given up on |

The limit on values is what keeps memory in check: decoded, two bytes of metadata can become a map, and without it 10 MB of nothing but empty entries took 1.4 GB to read. With it such input is refused after 33 MB, and only one description is decoded at a time. The worst the downloads themselves can hold is `-workers` times `-max-meta-size`: 100 MB with the proxy defaults, and 1 GB with the 1000 workers of a scanner run without a proxy, so lower `-workers` there or raise `mem_limit`.

A refused torrent is not stored, so it is fetched and refused again when its hash comes round, like any other failure. Torrents stored before the 150-file limit keep all their files until they expire.

A second volume, **`dht-scanner-tor`**, holds Tor's own state: the guards it has chosen and its copy of the network directory, about 8 MB. Nothing in it comes from the scanner, and Tor builds it anew if it is deleted. A third, **`dht-scanner-tor-socket`**, holds nothing but the socket the scanner reaches Tor through.

The file systems of both containers are read-only; they can write only to these volumes, and the scanner only to the first. The password lives in `.env`, and compose passes it to the container as an environment variable, which `docker inspect` can show: access to Docker on the host equals access to the page.

## Settings

The flags go into `command` in [docker-compose.yml](docker-compose.yml). Besides those in the pacing table:

| Flag | Default | Meaning |
|---|---|---|
| `-addr` | `:6881` | UDP address to listen on |
| `-proxy` | none | SOCKS5 proxy for the connections to peers: `socks5://127.0.0.1:9050`, with `user:password@` before the host if it wants them, or `unix:///run/tor/socks` for one that listens on a Unix socket |
| `-db` | `dht-scanner.db` | the database file |
| `-keep` | `168h` | how long a torrent stays in the database; `0` keeps everything |
| `-http` | `127.0.0.1:8468` | address of the web page and the API; empty turns them off. The compose file sets `0.0.0.0:8468` |
| `-rate` | 500 | upper limit on nodes visited per second; in practice `-dht-crawl` and the hash queue bind first |
| `-max-meta-size` | 1048576 | largest metadata accepted, in bytes; a torrent with more is not downloaded |
| `-v` | off | log every failed metadata download with its reason |
| `-allow-private` | off | turns the address filter off; for tests on a closed network only |

Without `-proxy` the scanner connects to peers from the host's own address, with 1000 workers by default.

## What it remembers

| Remembered | Where | So that | For how long |
|---|---|---|---|
| Stored torrents | the database | a torrent is fetched and listed once | a week (`-keep`) |
| Addresses of nodes taken into the node queue | memory, 2 MB | a node is not visited again too soon | 6 to 8 hours |
| Hashes put on the hash queue | memory, 0.2 MB | a hash listed by many nodes is queued once | an hour and a half to two |

- **A restart keeps the torrents.** What is in the database is not fetched again; only the crawl itself starts over.
- **A hash that failed is tried again** once it has dropped out of the third memory, an hour and a half to two after it was first queued. That is right for a peer that was offline, and a waste for a torrent that can never be reached.
- **A node is visited again after 6 to 8 hours.** A node refreshes the sample of hashes it hands out at least every 6 hours, so by then it has something new.
- **The two memories are approximate.** Each is a ring of four Bloom filters: the ring turns every 2 hours for nodes and every 30 minutes for hashes, or sooner if a filter fills up (250 and 25 thousand keys), and each turn wipes the oldest filter. The time counts from when a key was first seen. About one new key in five hundred is mistaken for a known one and skipped until the ring has turned past it; a known key is never mistaken for a new one. In return the memories take 2.2 MB and never grow.

## Maintenance

| What | Command |
|---|---|
| Statistics | `docker logs -f dht-crawler` |
| Memory and CPU | `docker stats dht-crawler dht-tor` |
| Change a setting | edit `command` in `docker-compose.yml`, then `docker compose up -d` |
| Change the password | edit `.env`, then `docker compose up -d` |
| Update the code | `docker compose up -d --build` |
| Update Tor and the base images | `docker compose build --pull --no-cache && docker compose up -d` |
| Pause and resume crawling | the button on the web page, or `POST /api/crawling` |
| Stop | `docker compose down` |
| Delete the collected torrents | `docker compose down && docker volume rm dht-scanner-data` |

Stopping and updating keep the database. Every restart of the scanner ends the open sessions of the web page.

Updating the code does not update Tor. The images are built from `alpine:3`, `golang:1.26` and Google's distroless base, whatever those tags point to on the day, and Docker then keeps the layers it has: an ordinary `--build` installs the same Tor again from its cache. The command in the table fetches the bases afresh and installs the current Tor. Tor is the part that talks to strangers all day, so run it now and then.

Tor's own log repeats a warning that an application "is giving Tor only an IP address". It is harmless here: the scanner connects to peers by address and resolves no names through Tor.

## Development

You need Go 1.26 and `protoc`. Building the image needs neither on the machine: it happens inside Docker.

```sh
go generate ./store     # torrent.proto -> torrent.pb.go; needed once, and after the .proto changes
go test -race ./...     # every test; the DHT nodes, peers, SOCKS proxy, database and web server of the tests run locally
go vet ./...
WEB_PASSWORD=test go run .                                    # without Docker and without a proxy
WEB_PASSWORD=test go run . -proxy socks5://127.0.0.1:9050     # through a Tor that is already running
```

`torrent.pb.go` is generated and not committed; the plugin that writes it is pinned by the `tool` line in `go.mod`. Started this way the scanner keeps its database in `dht-scanner.db` in the current directory. It needs no privileges and should not be run as root: it parses data from strangers.

| Package | What lives there |
|---|---|
| `dht` | the crawler: the UDP socket, the two queues, the crawl loop, peer lookups, the replies to other nodes' queries, the address filter |
| `metadata` | fetching an info dictionary from a peer (BEP 9 and 10), reading the name and the file list out of it, the SOCKS5 client |
| `store` | the SQLite database: the torrents, the protobuf message a torrent is stored as, and the settings |
| `web` | the login, the API, the pause switch and the page with its script and style sheet |
| `bencode` | the encoding both protocols use, with limits against hostile input |
| `dedup` | the "have I seen this" set behind the two memories of the crawler: a ring of Bloom filters that forgets by time and by fill |
| main | the flags, the workers, the weekly clean-up and the statistics |

Two dependencies outside the standard library: `modernc.org/sqlite`, a SQLite that needs no C compiler, and `google.golang.org/protobuf`. Only IPv4 is spoken. v1, v2 and hybrid torrents are all read.
