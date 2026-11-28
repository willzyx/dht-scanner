# dht-scanner

Crawls the BitTorrent Mainline DHT and prints, for every torrent it finds, the name and the list of files with their sizes: one JSON line per torrent on stdout. It never downloads a torrent's content, only the few kilobytes of metadata that describe it. Nothing is written to disk and there is no database; what happens to the stream is up to whoever reads it.

The scanner paces itself. It asks the DHT for new torrents only as fast as it can fetch their metadata, so a slow downloader means a quiet crawler rather than a growing backlog. In the default setup metadata is fetched through Tor, and the whole thing sends about six UDP packets a second.

## How it works

`docker compose up -d` starts two containers:

- **`dht-crawler`**: the scanner.
- **`dht-tor`**: a Tor client. Its SOCKS port is published on `127.0.0.1:9050` of the host, and the scanner connects to peers through it.

A torrent goes through four steps.

1. **Entering the network.** At start the scanner asks four well-known DHT routers for the addresses of some nodes. This happens once.
2. **The crawl.** The scanner takes a node from the *node queue* and asks it for a sample of the info hashes it stores peers for ([BEP 51](https://www.bittorrent.org/beps/bep_0051.html), `sample_infohashes`). The reply carries two things: hashes, which go on the *hash queue*, and the addresses of other nodes, which go back on the node queue. Every query aims at a random point of the DHT's address space, so each step lands in a different part of the network.
3. **Finding peers.** A worker takes a hash from the hash queue and asks the node the hash came from who has that torrent (`get_peers`). That node listed the hash because it stores its peers, so one question to it is enough.
4. **Fetching the metadata.** The worker tries the peers it was given, up to eight, one after another: BitTorrent handshake, extension protocol ([BEP 10](https://www.bittorrent.org/beps/bep_0010.html)), `ut_metadata` ([BEP 9](https://www.bittorrent.org/beps/bep_0009.html)). What arrives is checked against the info hash (SHA-1, or SHA-256 for v2 torrents) before anything is read from it, so a peer cannot make up a file list. The first peer that delivers ends the search, and the torrent is printed.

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
- **Nothing is ever sent to a private, reserved or local address.** That covers `10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`, loopback, link-local (the cloud metadata address included), `100.64.0.0/10`, the documentation, benchmarking, multicast and reserved ranges, and every network the host is directly attached to. The check sits at the one place a UDP packet leaves the scanner, and peer addresses pass the same filter before a worker sees them. IPv6 is not used at all.

## Machine requirements

- Linux with Docker and compose v2. The compose file uses host networking, which a DHT node needs.
- Internet. The UDP port does not have to be reachable from outside: the scanner works behind NAT.
- Port 9050 on localhost must be free. If the host already runs Tor there, either change the port mapping of `dht-tor`, or delete that service and leave `-proxy` pointing at the Tor you have.

It is light. After 34 minutes of running through Tor the scanner used 10 MB of RAM and Tor 60 MB, about 1% of a core each. The images are 10 MB and 53 MB. The scanner's memory grows with what it remembers (see below) up to a bound that should be a few hundred megabytes; that bound is an estimate, a run of several days has not been measured.

## Running

```sh
docker compose up -d --build
docker logs -f dht-crawler 2>/dev/null     # the torrents, one JSON line each
docker logs -f dht-crawler >/dev/null      # a line of statistics every 10 seconds
```

Torrents are written to stdout and everything else to stderr, which is why the two can be told apart. The first torrents come 20 to 40 seconds after the start, once Tor has connected.

A statistics line looks like this:

```
queues: nodes=1030/1024 hashes=1096/1024 | in flight: crawl=0/16 lookups=0 workers=100/100 | dht: sent=12739 hashes=11396 queued=10944 lookups=9848 | torrents: ok=579 failed=3207 no_peers=5962 | blocked=0
```

- `queues`: the two queues against their thresholds.
- `in flight`: crawl queries waiting for a reply, peer lookups waiting for a reply, and busy workers.
- `dht`: UDP packets sent, hashes received, hashes that were new and queued, peer lookups made. These and the rest count from the start.
- `torrents`: printed; given up on after every peer failed; dropped because the node no longer knew a peer.
- `blocked`: packets not sent because the address was not public.

That line is from a 34-minute run through Tor: 579 torrents, about 17 a minute. Of the hashes looked up, 61% had no peers left at the node that listed them, and of the rest about 15% gave up their metadata. Most peers are simply unreachable.

## Output

```json
{"type":"torrent","ts":"2026-11-28T19:45:19Z","infohash":"0123456789abcdef0123456789abcdef01234567","name":"Example","total_size":1048586,"files":[{"path":"docs/readme.txt","size":10},{"path":"setup.exe","size":1048576}],"peer":"203.0.113.7:51413"}
```

| Field | Meaning |
|---|---|
| `ts` | when the metadata arrived, UTC |
| `infohash` | the torrent's info hash, hex |
| `name` | the torrent's name |
| `total_size` | the sum of the file sizes, in bytes |
| `files` | every file: its path inside the torrent and its size |
| `peer` | the peer that served the metadata |

A torrent is printed once. `-log-nodes` adds a `node` line for every DHT node taken into the node queue, and `-log-seen` a `seen` line for every new info hash another node asks the scanner about.

To list the torrents that contain an executable:

```sh
jq -r 'select([.files[].path | test("\\.(exe|msi|apk)$"; "i")] | any) | .name' out.jsonl
```

Three things to keep in mind about this data:

- **Names are untrusted text.** In the JSON they are escaped, but `jq -r` prints them raw, terminal control characters included, and a spreadsheet may read one as a formula.
- **`peer` is somebody's IP address**, which is personal data in many jurisdictions.
- **Torrent names can be anything**, the names of illegal content included.

The torrents live in Docker's log of the container, which is capped at 250 MB; older lines are then dropped. `docker compose down` deletes the container and its log with it, so save the output first:

```sh
docker logs dht-crawler 2>/dev/null > out.jsonl
```

## Settings

The flags go into `command` in [docker-compose.yml](docker-compose.yml). Besides those in the pacing table:

| Flag | Default | Meaning |
|---|---|---|
| `-addr` | `:6881` | UDP address to listen on |
| `-proxy` | none | SOCKS5 proxy for the connections to peers, e.g. `socks5://127.0.0.1:9050`; `socks5://user:password@host:port` is accepted too |
| `-rate` | 500 | upper limit on nodes visited per second; in practice `-dht-crawl` and the hash queue bind first |
| `-max-meta-size` | 10485760 | largest metadata accepted, in bytes |
| `-v` | off | log every failed metadata download with its reason |
| `-log-nodes`, `-log-seen` | off | the extra output lines described above |
| `-allow-private` | off | turns the address filter off; for tests on a closed network only |

Without `-proxy` the scanner connects to peers from the host's own address, with 1000 workers by default.

## What it remembers

Three things keep the scanner from going in circles. All three are in memory only.

| Remembered | So that | How many |
|---|---|---|
| Addresses of nodes taken into the node queue | a node is not visited again | 0.5 to 1 million |
| Hashes put on the hash queue | a hash listed by many nodes is queued once | 50 to 100 thousand |
| Info hashes of printed torrents | a torrent is printed once | 2 to 4 million |

Each memory forgets its older half when it fills up. Two consequences:

- **A restart forgets everything.** The crawl starts over, and torrents printed before the restart are printed again.
- **A hash that failed is tried again** once it has dropped out of the second memory, which through Tor takes an hour or two. That is right for a peer that was offline, and a waste for a torrent that can never be reached.

## Maintenance

| What | Command |
|---|---|
| Torrents | `docker logs -f dht-crawler 2>/dev/null` |
| Statistics | `docker logs -f dht-crawler >/dev/null` |
| Memory and CPU | `docker stats dht-crawler dht-tor` |
| Change a setting | edit `command` in `docker-compose.yml`, then `docker compose up -d` |
| Update the code | `docker compose up -d --build` |
| Stop | save the output, then `docker compose down` |

Recreating the container, which the last three do, discards its log.

Tor's own log repeats a warning that an application "is giving Tor only an IP address". It is harmless here: the scanner connects to peers by address and resolves no names through Tor.

## Development

You need Go 1.26. There are no dependencies outside the standard library. Building the image needs no Go on the machine: it happens inside Docker.

```sh
go test -race ./...     # every test; the DHT nodes, peers and SOCKS proxy of the tests run on loopback
go vet ./...
go run . > out.jsonl    # without Docker and without a proxy; statistics go to the terminal
go run . -proxy socks5://127.0.0.1:9050 > out.jsonl
```

The scanner needs no privileges and should not be run as root: it parses data from strangers.

| Package | What lives there |
|---|---|
| `dht` | the crawler: the UDP socket, the two queues, the crawl loop, peer lookups, the replies to other nodes' queries, the address filter |
| `metadata` | fetching an info dictionary from a peer (BEP 9 and 10), reading the name and the file list out of it, the SOCKS5 client |
| `bencode` | the encoding both protocols use, with limits against hostile input |
| `dedup` | the bounded "have I seen this" set behind the three memories |
| main | the flags, the workers, the JSON Lines output and the statistics |

Only IPv4 is spoken. v1, v2 and hybrid torrents are all read.
