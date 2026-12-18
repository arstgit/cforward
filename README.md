# cforward

Cloudflare preferred-IP smart TCP forwarder (Go).

Listens on a local port and forwards TCP traffic to a **Cloudflare preferred IP**
discovered by [CloudflareSpeedTest (cfst)](https://github.com/XIU2/CloudflareSpeedTest).
While forwarding, every IP's latency / speed / success rate / retry rate is monitored
in real time and scored; when the upstream path breaks, the **client connection is kept
and traffic resumes automatically through the next-highest-scoring IP** — transparent to
the client.

中文文档见 [README.zh-CN.md](README.zh-CN.md)。

## Features

- 🎯 **Preferred-IP pool**: cfst results enter the pool (Top 20 by default) with an initial
  score derived from measured latency and download speed
- 📊 **Live scoring**: real forwarding traffic feeds back into the score (EMA-smoothed);
  latency 40% + speed 30% + success rate 20% + retry rate 10%
- ⚡ **Instant failover**: kernel-level dead-path detection via TCP_USER_TIMEOUT (idle
  connections on a live path are never killed); RST/timeout → switch IP and resume at once
- 🔁 **Event-driven refill**: no timers — cfst re-runs when the pool runs low or the best
  score drops too far; cooldown prevents flapping
- 💾 **Persistent state**: `pool.json` keeps scores and stats across restarts
- 🧹 **Auto cleanup**: cumulative failures, stale unseen IPs, and pool overflow are handled
- ⚙️ **Two-way config**: JSON config file + CLI flags (flags win)

## How it works

```
client ──> cforward (:1234) ──> best-scoring CF IP:443 ──> Cloudflare ──> origin
                │
                └─ path broken? → immediately re-dial the next-best IP and resume
                                   (the client connection stays open)
```

## Requirements

- Linux (uses `TCP_USER_TIMEOUT`; Go 1.24+ to build)
- [cfst](https://github.com/XIU2/CloudflareSpeedTest/releases) binary and its `ip.txt`
  placed under `./cfst/` (gitignored)

## Quick start

```sh
# Prepare cfst
mkdir -p cfst && cp /path/to/cfst cfst/ && cp /path/to/ip.txt cfst/

# Build and run
go build -o cforward .
./cforward
```

The first cfst round runs automatically at startup (~1–2 min); client connections are
rejected until the pool is seeded. The pool is persisted in `pool.json`, so a restart
resumes forwarding without waiting for a fresh cfst round.

### Configuration

Every setting is available as a **CLI flag** and in the **JSON config file** (`-config`).
Precedence: CLI flags > config file > defaults.

```sh
./cforward -config config.json
./cforward -config config.json -pool-min 50 -debug   # mix and match
```

See [`config.example.json`](config.example.json) for the file format. Unset fields
fall back to defaults.

### Flags

| Flag | Default | Description |
|---|---|---|
| `-config` | | path to JSON config file (CLI flags take precedence) |
| `-listen` | `:1234` | listen address |
| `-cfst-dir` | `./cfst` | cfst working directory (contains ip.txt) |
| `-cfst-path` | `<cfst-dir>/cfst` | cfst executable path |
| `-target-port` | `443` | upstream port on the CF IP |
| `-pool-file` | `pool.json` | pool persistence file |
| `-pool-min` | `100` | refill pool when IP count drops below this |
| `-pool-max` | `200` | pool size cap; evict lowest score beyond this |
| `-cooldown` | `5m` | min interval before the next refill after a completed round |
| `-fail-evict` | `5` | evict an IP after this many cumulative failures |
| `-dial-timeout` | `3s` | dial timeout |
| `-no-data-timeout` | `10s` | dead-path detection window (TCP_USER_TIMEOUT) |
| `-cfst-url` | `https://speed.cloudflare.com/__down?bytes=3000000` | cfst download speed test URL |
| `-cfst-threads` | `100` | cfst latency test threads (`-n`) |
| `-cfst-tests` | `2` | cfst tests per IP (`-t`) |
| `-cfst-dl-count` | `10` | cfst download test count (`-dn`) |
| `-cfst-dl-time` | `10` | cfst per-IP download test time limit in seconds (`-dt`) |
| `-cfst-top` | `20` | cfst results added to the pool (`-p`) |
| `-cfst-dd` | `true` | skip the cfst download speed test (default); set `-cfst-dd=false` to enable download tests |
| `-min-active-bytes` | `8192` | a burst of this much payload counts as a full success |
| `-min-active-span` | `2s` | or data must keep flowing for at least this long (changing traffic) |
| `-dead-skip` | `60s` | skip IPs with repeated failures for this long |
| `-dead-after` | `2` | consecutive failures before an IP is dead-skipped (stability-first) |
| `-max-per-ip` | `12` | soft cap on concurrent segments per TRIAL IP (verified IPs are uncapped; 0 = unlimited) |
| `-max-per-client` | `32` | hard cap on concurrent segments per client (stops connection storms; 0 = unlimited) |
| `-stall-timeout` | `30s` | upstream silent for this long while the client spoke → cut the half-dead connection (0 = off) |
| `-stall-window` | `5m` | only check for stalls while a segment is younger than this |
| `-admin-addr` | `127.0.0.1:18080` | HTTP admin endpoint (JSON status); empty disables |
| `-status-interval` | `60s` | status block interval |
| `-version` | | print version and exit |
| `-debug` | `false` | enable debug logging |

## Core mechanics

### Forwarding and failover

- Each client connection is handled independently; dials walk the pool in score order,
  falling back immediately on failure (failed IPs are skipped for the rest of that
  connection)
- The upstream socket uses **TCP keepalive + TCP_USER_TIMEOUT**: when the path really dies
  (data/keepalive probes get no ACK), the kernel surfaces read/write errors within about
  `-no-data-timeout`; idle connections on a live path are never falsely killed
- Upstream breaks (RST/timeout) → keep the client connection, re-dial the next-best IP and
  resume relaying (bytes read but not yet delivered at the moment of the break are lost —
  application-level retransmission covers this)
- Upstream clean close (FIN) → treated as session end; the client reconnects on its own

### Scoring

Score = `0.4 × latency + 0.3 × speed + 0.2 × success + 0.1 × retry`, each normalized to 0–100:

- latency score = `100 × (1 − latency_ms/1000)`, latency = dial duration
- speed score = `100 × (1 − e^(−speed_MBps/20))`
- success rate = segments with ACTIVE traffic ÷ total dial attempts
- retry rate = attributed retries ÷ (retries + successful connections)

**Only real traffic is the gold standard.** Segments are tiered by payload:
a burst of `-min-active-bytes` (default 8KB) or a slow-but-sustained session (>=6KB with
a flow span of `-min-active-span`) counts fully and verifies the IP; a small-but-real
payload (>=2KB, more than a bare handshake) earns half credit so the IP keeps its score
and is protected from pool overflow; a lone 200 or unfinished handshake stays neutral
(`tiny`). Any segment that ends without such traffic and is
not a client-side fault — TCP-only silence, a lone small response ("just a 200"), a TLS
handshake with no data, a silent close, a rejected connection — is a failure AND marks
the IP dead for `-dead-skip`, so the very next connection moves on; retry storms never
pile onto a dead IP. Only client-side faults are neutral. Failures drive ConsecFail (score
×0.1 after 3) and CumFail (`-fail-evict` evicts); a fresh cfst round revives dead-flagged
IPs. Selection is a **two-pool model** — most scanned IPs are unusable, and the few that
work are discovered only by real traffic, so good IPs are precious:

- **Verified pool**: IPs that have served real traffic (`Verified` is permanent, no
  time window) — every connection goes here first, load-balanced among themselves.
  Verified IPs are shielded permanently: serving real traffic resets their failure
  counters, they are **never evicted by failures** (a network outage — e.g. moving
  to an intranet with no internet — demotes them by score but keeps them for when
  connectivity returns), and pool-overflow/stale eviction always drops unverified
  entries first. Only unverified trials are evicted by `-fail-evict`. The single
exception: a verified IP is **deep-cleaned** only when it is conclusively dead —
200+ consecutive failures AND absent from the last 10 cfst rounds AND no payload
served for 72h. Every cfst round **force-rescans all verified IPs** (they are
appended to the scan list), so "10 rounds unseen" genuinely means "failed 10
measurements" rather than "the random sampler happened to miss it". A network
outage can never trigger the cleanup: failed cfst rounds don't advance the round
counter, and any success resets the streak.
- **Trial pool**: everything else, used only when no verified IP works; a trial IP
  that serves real traffic is promoted and locked in. Trial IPs respect
  `-max-per-ip` so one bad IP cannot absorb the whole pool.
A client that connects but never sends a byte (`idle`) is neutral — switching cannot
help a silent client. **Half-dead paths are cut**: while a segment is younger than
`-stall-window`, if the client has spoken but the upstream produced no new bytes for
`-stall-timeout`, the connection is closed so the client notices and reconnects onto
a healthy IP instead of waiting forever. Stall verdicts are tiered: a silent upstream
(`no_response`) or a mid-session stall after real traffic (`stall`) count as failures,
but a stall cut before any real traffic flowed (e.g. an unfinished TLS handshake) is
treated as neutral (`tiny`) — client behavior, not evidence against the IP. Stability-first: an IP is only dead-skipped after
`-dead-after` consecutive failed segments, so a single transient stall on a flaky
long-distance path never burns the IP or churns the pool.

Initial scores come from cfst's latency/download speed (U and R start at 1.0); live stats
update via EMA (α=0.3, fed only by active segments) and fully take over after 5 samples.

### Traffic: latency-only by default

Download speed tests are **off by default** (`-cfst-dd=true`): each cfst round costs only a
few KB instead of `-cfst-dl-count × url size` (~30 MB). Results are sorted by latency and
live throughput (measured from real forwarded traffic, EMA α=0.3) fills the speed score
after a few connections — initial ranking stays latency-monotonic either way. The only
trade-off: "connects but cannot download" IPs are no longer filtered in one shot; live
scoring and eviction clean them up within a few connections. For interactive use
(web browsing) latency-first ranking is usually preferable.

For heavy-download workloads the download test can be re-enabled with
`-cfst-dd=false`; to keep its traffic in check, lower `-cfst-dl-count` and shrink the
payload via `-cfst-url` (e.g. `bytes=300000`) — a round then costs ~1 MB.

### Refill (event-driven, no timers)

A cfst round triggers when: starting up / pool size < `-pool-min` / best score < 50.
After a completed round, refills wait at least `-cooldown`; never while a round is running.

## Logging

Key events go through slog; a status block is printed every `-status-interval`.
Every relay segment is logged at info level on start and end, with dial latency,
duration, up/down bytes, throughput, switch and retry counts:

```
time=... level=INFO msg="forward start" client=127.0.0.1:54420 ip=172.64.53.76 lat_ms=93 target_port=443
time=... level=INFO msg="forward end" client=127.0.0.1:54420 ip=172.64.53.76 ok=true lat_ms=93 dur=367ms up_bytes=1753 down_bytes=207472 speed_mbps=0.57 switches=0 retries=0
```

The status block also lists every active forward with live throughput:

```
── cforward status ──────────────────────────────
  pool: 59 IPs (min 100 / max 200)    active conns: 9
  #    IP                     score    lat    speed
  1    162.159.39.83          68.6    92ms   1.6MB/s
  2    172.64.53.254          68.5    93ms   1.6MB/s
  active forwards: 2
  #    client                   upstream          age    speed        up       down     dial
  1    127.0.0.1:54420          172.64.53.76      12s    1.20M     1.7M     12.0M     93ms
```

## Admin endpoint

`GET /status` on the admin address (loopback by default) returns a JSON snapshot:
version, uptime, pool (size/top/proven/dead-skipped), active forwards with live byte
counts, and cfst scheduler state:

```sh
curl -s 127.0.0.1:18080/status | jq .pool.top[0]
```

## Android app

An Android shell app (foreground service + status UI) lives in
[`android/`](android/) — the same Go core, cross-compiled and bundled. See
[`android/README.md`](android/README.md) for build and setup.

## Development

```sh
go test -race ./...   # failover, dial fallback, cfst output parsing, scoring, eviction
```

## Credits

- [XIU2/CloudflareSpeedTest](https://github.com/XIU2/CloudflareSpeedTest) — the
  preferred-IP scanner that powers this project. cforward runs it to discover the best
  Cloudflare IPs, and the Android app bundles its official releases (binary + `ip.txt`,
  plus the GPL-3.0 license text) so no extra setup is needed. The project is licensed
  under the GNU GPL v3.0 (third-party notice: see [NOTICE](NOTICE)); thanks to XIU2
  and all contributors.

## License

[MIT](LICENSE)
