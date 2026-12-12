# nginx-log-analytics

Self-hosted, **fully offline** nginx access-log analytics:

- a **collector** that receives nginx `access_log` events — either over **UDP**
  (syslog-style packets) or by tailing **read-only mounted log files** with a
  rotation-aware watcher — and stores them in **ClickHouse**;
- a terminal-UI **dashboard** (TUI) with views, top sources, countries,
  hour-of-day heatmaps, latency percentiles, load, errors and more;
- an **offline GeoIP** resolver (MaxMind GeoLite2 `.mmdb`, parsed by a
  dependency-free reader) so `client_ip → country` works with **no internet
  access at runtime**;
- a **loggen** traffic generator so you can validate the whole pipeline
  without nginx.

Everything is written in Go using **only the standard library** (the ClickHouse
client talks to the built-in HTTP interface on port 8123). That means
`docker build` downloads **no Go modules** — perfect for building locally and
deploying to an air-gapped server.

```
              ┌───────────────┐  UDP :5140 (syslog)   ┌──────────────────┐
   nginx ─────┤  access_log   ├──────────────────────►│                  │
   (+CDN)     │  json_all     │  or ro-mounted file   │    collector     │
              └───────────────┘ ─────────────────────►│  (parse + GeoIP) │
                                                      └────────┬─────────┘
                                                               │ batches (HTTP 8123)
                                                               ▼
                                                      ┌──────────────────┐
                                     TUI dashboard ──►│    ClickHouse    │
                                     (same image)     │    nginx.logs    │
                                                      └──────────────────┘
```

## Repository layout

```
.
├── docker-compose.yml          # clickhouse + collector(udp|file) + dashboard
├── Dockerfile                  # multi-stage, zero module downloads
├── .env.example                # configuration template
├── nginx/nginx-log-format.conf # the "all-rounder" nginx log_format (ready to include)
├── clickhouse/init/01-schema.sql  # applied on first start of the DB container
├── deploy/logrotate-nginx-json    # ready logrotate policy (file mode)
├── cmd/
│   ├── collector/              # UDP + file ingestion, batching, retries, offsets
│   ├── dashboard/              # terminal UI
│   └── loggen/                 # test traffic generator
└── internal/
    ├── nginxlog/               # JSON log parser, XFF/CDN client-IP resolution
    ├── mmdb/                   # offline GeoIP (.mmdb) reader, pure stdlib
    └── chclient/               # ClickHouse HTTP client (JSONEachRow batches)
```

---

## 1. Quickstart

```bash
# 1. build the images (offline-safe; needs only the two base images)
docker compose build

# 2. configure
cp .env.example .env
vi .env            # set CLICKHOUSE_PASSWORD at minimum

# 3. choose ONE ingestion mode and start
docker compose --profile udp  up -d     # UDP mode
#   or
docker compose --profile file up -d     # file-watcher mode

# 4. point nginx at it (see section 3), then open the dashboard:
docker compose --profile udp run --rm dashboard
```

Dashboard keys: `↑/↓` `j/k` or mouse wheel scroll · `PgUp/PgDn` `space/b` page ·
`g/G` top/end · `←/→` or `1-7` time range (15m…30d) · `r` refresh now · `p`
pause auto-refresh · `q` quit.

> `run`, not `up -d`: the dashboard is interactive and needs a real terminal.
> The `dashboard` service uses the `interactive` profile, so `up` ignores it.

## 2. The nginx "all-rounder" log format

Include [`nginx/nginx-log-format.conf`](nginx/nginx-log-format.conf) in your
`http {}` block. It defines a single JSON format (`json_all`) with everything
the analytics need:

| field | why it matters |
|---|---|
| `time_iso8601` | request end time (stored UTC) |
| `remote_addr` | the address nginx saw — **your CDN edge** when behind a CDN |
| `http_x_forwarded_for` | the visitor IP chain injected by the CDN |
| `request` / `status` | method, path, protocol, HTTP status |
| `body_bytes_sent`, `request_length` | traffic volume in both directions |
| `request_time` | total nginx handling time — the latency users feel |
| `upstream_response_time` / `upstream_connect_time` | application latency + connect latency (`0.010, 0.101` multi-hop values are handled) |
| `upstream_cache_status` | HIT/MISS/EXPIRED for cache analytics |
| `http_referer`, `http_user_agent`, `http_host`, `scheme`, `server_name` | source and vhost breakdowns |

### Behind a CDN — the important part

The collector stores **both** addresses:

- `client_ip` — the *real visitor*: the first **public** IP found in
  `X-Forwarded-For` (the CDN writes `client, edge, edge…`), falling back to the
  first XFF entry, then to `remote_addr`. Private ranges (RFC1918, CGNAT,
  loopback, link-local, IPv6 ULA) are never mistaken for the visitor.
- `cdn_ip` — `remote_addr`, i.e. the CDN edge node.

The country is resolved from `client_ip`, never from the CDN edge.

**Make sure your CDN actually sets `X-Forwarded-For`** (Cloudflare: "Managed
Transforms → Add visitor location headers" is *not* needed, XFF is on by
default; Fastly/CloudFront/Akamai all support it — enable and verify).

## 3. Ingestion modes

### Mode A — UDP (recommended)

nginx never blocks on the analytics stack: a `syslog:` access_log sends one
UDP datagram per request (fire-and-forget). Loss is possible under extreme
burst or if the collector is down, but at normal rates it is <0.1% and
processing latency on the hot path is zero.

```nginx
# in http {} — point to the host running the collector container
access_log syslog:server=10.0.0.5:5140,tag=nginx,facility=local0 json_all;
```

The compose service publishes UDP `5140` (change with `UDP_PORT` in `.env`).
One nginx server can ship to one collector; multiple nginx hosts can share the
same collector.

### Mode B — read-only mounted log files

```nginx
access_log /var/log/nginx/access.json json_all;
```

```bash
# .env
NGINX_LOG_DIR=/var/log/nginx      # host path
LOG_FILES=/var/log/nginx/access.json   # container path, comma-separated
```

The watcher polls every `WATCH_INTERVAL` (default 1 s), reads only appended
bytes, and persists its read offsets (`/data/offsets.json` inside the
`collector-data` volume) so it resumes exactly where it stopped after a
restart or redeploy.

## 4. Log rotation (file mode)

The collector supports both rotation styles — see
[`deploy/logrotate-nginx-json`](deploy/logrotate-nginx-json) for a ready
policy:

- **`copytruncate`** (recommended): the watcher sees the file shrink and
  restarts from offset 0. No USR1 dance.
- **`create` / rename** (logrotate default): the watcher detects the inode
  change at the same path and restarts from 0; nginx reopens via `USR1` in the
  postrotate script.

Both styles have an inherent sub-poll window (lines written between the last
poll and the truncation). With the default 1 s polling this is negligible;
lower `WATCH_INTERVAL` or use UDP mode if you need zero loss.

Collector-side behaviour, configurable via env:

| var | default | meaning |
|---|---|---|
| `WATCH_INTERVAL` | `1s` | poll frequency |
| `START_FROM_BEGINNING` | `false` | ingest existing file content on first start; default starts at EOF (real-time) |
| `OFFSETS_FILE` | `/data/offsets.json` | persisted offsets (survives restarts) |

UDP mode has no rotation concerns at all.

## 5. Offline GeoIP (country of the visitor)

The collector parses **GeoLite2-Country.mmdb** itself (pure Go, no SDK).

**Auto-download:** if `/data/GeoLite2-Country.mmdb` is missing when the
collector starts, it downloads `GEOIP_URL` (compose default
`https://git.io/GeoLite2-Country.mmdb`) into the volume once. If the download
fails (e.g. offline) it logs a warning and runs without GeoIP. Set `GEOIP_URL=`
(empty) in `.env` to disable. To refresh, delete the file and restart the
collector.

**Offline / manual install:**

1. Download GeoLite2-Country.mmdb **once** (any machine with internet, from
   your MaxMind account — free — or a vendor mirror) and copy it to the
   server, e.g. `/opt/nginx-log-analytics/GeoLite2-Country.mmdb`.
2. Put it into the collector data volume (name must be exactly
   `GeoLite2-Country.mmdb`):

   ```bash
   # easiest: copy into a running collector container
   docker compose exec collector-udp true 2>/dev/null || true
   docker cp GeoLite2-Country.mmdb "$(docker compose ps -q collector-udp):/data/"

   # or find the volume on disk (usually
   # /var/lib/docker/volumes/nginx-log-analytics_collector-data/_data/)
   cp GeoLite2-Country.mmdb /var/lib/docker/volumes/nginx-log-analytics_collector-data/_data/
   docker compose restart collector-udp   # file mode: restart collector-file
   ```

3. Verify in the logs: `GeoIP database loaded: /data/GeoLite2-Country.mmdb (GeoLite2-Country)`.

Without a database the collector still runs — the `country` column stays
empty and the dashboard's Countries panels show a hint instead. GeoLite2-City
also works (same lookup path). Refresh the file monthly (MaxMind requires
updates every 30 days for their free license).

## 6. The dashboard

One continuous, scrollable page of panels (Kibana-style), top to bottom:

| Panel | What it shows |
|---|---|
| **Metrics** | requests, unique visitors, countries, volume, avg rps, peak minute, 4xx/5xx and error %, latency avg/p95/p99, upstream share |
| **Traffic over time** | histograms of requests, errors (4xx+5xx) and bandwidth over the whole period (UTC); empty buckets stay visible as gaps |
| **Breakdown** | donut pie charts: status classes, countries, methods, cache status |
| **Latency** | p50/p90/p95/p99/max of `request_time` and `upstream_time`, avg upstream connect, response-time histogram, slowest paths |
| **Hour of day** | requests per hour-of-day histogram — find your high-visitor hours |
| **Top source IPs** | top 15 `client_ip` with country, requests, distinct paths, avg latency, error %, load bars |
| **Top countries** | requests, unique visitors, bytes, avg latency, error % |
| **Paths & status codes** | top paths and status-code distribution as bar charts |
| **Errors** | top error paths, top error source IPs (brute-force scanners show up here immediately) |
| **Load** | avg rate, peak minute, load factor (peak vs average), busiest minutes, breakdown by method / scheme / host |

Time range (quick select in the header): `15m`, `1h` (default), `6h`, `12h`,
`24h`, `7d`, `30d` — switch with `←/→` or `1-7`.
Auto-refresh every `REFRESH_INTERVAL` (default 5 s); `p` pauses for stable
screenshots.

`DASH_TZ` (`.env`, default `UTC`) controls the timezone used for the
hour-of-day panel — set it to your visitors' timezone (e.g. `Europe/Berlin`).
All other times are UTC.

## 7. Data model

Table `nginx.logs` (see [`clickhouse/init/01-schema.sql`](clickhouse/init/01-schema.sql)),
a `MergeTree` partitioned by day, ordered by `(ts, client_ip)`. Retention is
**forever** by default (your choice); a commented `TTL` example in the schema
shows how to cap it later (`ALTER TABLE nginx.logs MODIFY TTL ...`).

Useful ad-hoc queries:

```bash
docker compose exec clickhouse clickhouse-client --database nginx

-- error spike last 24h by hour
SELECT toHour(ts), countIf(status >= 500), countIf(status >= 400)
FROM logs WHERE ts >= now() - INTERVAL 1 DAY GROUP BY 1 ORDER BY 1;

-- top UAs (crawler audit)
SELECT substring(user_agent, 1, 60), count() FROM logs
WHERE ts >= now() - INTERVAL 7 DAY GROUP BY 1 ORDER BY 2 DESC LIMIT 10;

-- bytes per CDN edge
SELECT cdn_ip, sum(bytes), avg(request_time) FROM logs
WHERE ts >= now() - INTERVAL 1 DAY GROUP BY 1 ORDER BY 2 DESC;
```

## 8. Configuration reference

All collector settings are environment variables (see `.env.example`):

| var | default | description |
|---|---|---|
| `COLLECTOR_MODE` | `udp` | `udp` or `file` |
| `UDP_LISTEN` | `:5140` | UDP bind address (udp mode) |
| `LOG_FILES` | `/var/log/nginx/access.json` | comma-separated file paths (file mode) |
| `WATCH_INTERVAL` | `1s` | file poll interval |
| `START_FROM_BEGINNING` | `false` | ingest pre-existing content on first sight |
| `OFFSETS_FILE` | `/data/offsets.json` | watcher state |
| `CLICKHOUSE_URL` | `http://clickhouse:8123` | HTTP endpoint |
| `CLICKHOUSE_DATABASE` | `nginx` | database |
| `CLICKHOUSE_USER` / `CLICKHOUSE_PASSWORD` | `default` / empty | credentials |
| `CLICKHOUSE_TABLE` | `logs` | table |
| `BATCH_SIZE` | `1000` | rows per insert |
| `FLUSH_INTERVAL` | `2s` | max delay before an insert |
| `QUEUE_LIMIT` | `200000` | re-queue cap during ClickHouse outages (oldest dropped + counted) |
| `GEOIP_DB` | *(empty)* | path to `.mmdb`; empty disables country lookup |
| `GEOIP_URL` | *(empty; compose: `https://git.io/GeoLite2-Country.mmdb`)* | downloaded to `GEOIP_DB` on start if that file is missing |
| `STATS_INTERVAL` | `30s` | stderr stats line cadence |

Dashboard: `CLICKHOUSE_URL`, `CLICKHOUSE_DATABASE`, `CLICKHOUSE_USER`,
`CLICKHOUSE_PASSWORD`, `CLICKHOUSE_TABLE`, `DASH_TZ`, `REFRESH_INTERVAL`.

ClickHouse itself binds `8123` to `127.0.0.1` in compose — the database is
never exposed to the network; collector and dashboard talk over the internal
compose network.

## 9. Building & deploying offline

```bash
docker compose build      # golang:1.22-alpine + alpine:3.20, no Go modules
docker save nginx-log-analytics:latest | gzip > nla-image.tar.gz
scp nla-image.tar.gz docker-compose.yml Dockerfile .env offline-server:
# on the offline server
docker load < nla-image.tar.gz
docker compose --profile udp up -d
```

`go.mod` has **zero requirements** — the build stage performs no downloads.
On the offline server, pre-pull or mirror the two base images
(`golang:1.22-alpine`, `alpine:3.20`, `clickhouse/clickhouse-server:24.8-alpine`)
or build once and ship the saved image as above.

Run the self-tests anywhere you have Go (the GeoIP unit tests need the official
MaxMind test databases — see `internal/mmdb/mmdb_test.go` header for the
download; they skip cleanly if absent):

```bash
go test ./...
```

## 10. Validating without nginx (loggen)

```bash
# UDP: 500 fake requests/s with syslog headers, exactly like nginx
docker compose --profile udp exec collector-udp loggen \
    -mode udp -target 127.0.0.1:5140 -syslog -rate 500 -duration 60s

# File mode: generate into a file the watcher tails
loggen -mode file -file /var/log/nginx/access.json -rate 500
```

## 11. Troubleshooting

| symptom | likely cause / fix |
|---|---|
| collector log `clickhouse unreachable` then retries | ClickHouse still starting; inserts are re-queued and flushed once it answers. Persistent error: check `docker compose logs clickhouse` and credentials in `.env`. |
| rows missing after deploy (file mode) | default is real-time start (EOF). Set `START_FROM_BEGINNING=true` for the first deploy if you want history. |
| Countries panels empty | `GEOIP_DB` not set or file not in `/data/` of the collector container — section 5. |
| `country` filled but wrong for some visitors | CDN not setting XFF for those requests; verify the edge config. |
| dashboard `disconnected` | it runs on the compose network; run it via `docker compose run --rm dashboard` so it reaches `http://clickhouse:8123`. |
| UDP packets lost | datagram size limit: access_log lines >~64 KB are impossible (nginx truncates request lines anyway); multiple fast producers → increase socket buffers or split listeners. |
| duplicated rows after tests | `docker compose exec clickhouse clickhouse-client --database nginx --query "TRUNCATE TABLE logs"` wipes the table. |
| offsets stuck / re-read old file | delete `/data/offsets.json` in the collector volume and restart; ensure rotated filenames do **not** match `LOG_FILES`. |

## 12. Notes & guarantees

- The collector batches (`BATCH_SIZE`, `FLUSH_INTERVAL`), retries transient
  insert failures, and re-queues failed batches bounded by `QUEUE_LIMIT`
  (oldest-first drop with counters in the stderr stats) — it will not OOM
  during a ClickHouse outage, and it drains and flushes on SIGTERM.
- Parser is strict: unparseable lines are counted (`parse_errors` in the
  stats line) and skipped, never crash ingestion.
- `escape=json` in the nginx format guarantees log-injection-safe JSON; the
  dashboard additionally strips ANSI escapes from all data-driven output.
- All timestamps normalise to UTC; `$time_iso8601` offsets (e.g. `+03:00`)
  are handled.
