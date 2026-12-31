<p align="center">
  <img src="docs/banner.png" alt="nginx-log-analytics" width="420">
</p>

<h1 align="center">nginx-log-analytics</h1>

<p align="center">
  Self-hosted, fully offline nginx access-log analytics — ClickHouse storage and a terminal dashboard.
</p>

<p align="center">
  <img src="https://img.shields.io/badge/go-1.22-00ADD8?logo=go&logoColor=white" alt="Go 1.22">
  <img src="https://img.shields.io/badge/dependencies-0-brightgreen" alt="Zero dependencies">
  <img src="https://img.shields.io/badge/storage-ClickHouse-FFCC01?logo=clickhouse&logoColor=black" alt="ClickHouse">
  <img src="https://img.shields.io/badge/runs-air--gapped-informational" alt="Runs air-gapped">
</p>

---

## Features

- **Two ingestion modes:** UDP syslog straight from nginx (fire-and-forget, zero
  hot-path latency), or a rotation-aware tailer for read-only mounted log files.
- **Terminal dashboard:** one scrollable page with request and error forecasts,
  error-rate anomalies, traffic by date, source countries, devices and bots, latency
  heatmap, top IPs and paths, errors and likely scanners.
- **CDN-aware:** stores the real visitor IP from `X-Forwarded-For` *and* the CDN
  edge address, so countries and top-IP panels reflect real visitors.
- **GeoIP built in:** a dependency-free `.mmdb` reader. The database is downloaded
  automatically on first start, or you can install it by hand when offline.
- **Zero dependencies:** pure Go standard library, so `docker build` downloads no
  modules. Build on one machine and ship the image to air-gapped servers.
- **Robust collector:** batching, retries, a bounded re-queue during ClickHouse
  outages and a clean drain on shutdown. Bad lines are counted and skipped, never fatal.

## Contents

- [Quick start](#quick-start)
- [Configuring nginx](#configuring-nginx)
- [Ingestion modes](#ingestion-modes)
- [GeoIP](#geoip)
- [Dashboard](#dashboard)
- [Configuration](#configuration)
- [Data model & queries](#data-model--queries)
- [Offline deployment](#offline-deployment)
- [Development](#development)
- [Troubleshooting](#troubleshooting)

## Quick start

```bash
cp .env.example .env              # set CLICKHOUSE_PASSWORD at minimum
docker compose --profile udp build
docker compose --profile udp up -d
```

Point nginx at the collector ([Configuring nginx](#configuring-nginx)), then open the dashboard:

```bash
docker compose --profile udp run --rm dashboard
```

> Pick **one** profile, `udp` or `file`, and use it for every command. All image
> services are profiled, so a bare `docker compose build` builds nothing. The
> dashboard needs `run`, not `up`, because it is interactive.

No nginx yet? Generate synthetic traffic:

```bash
docker compose --profile udp exec collector-udp loggen \
    -mode udp -target 127.0.0.1:5140 -syslog -rate 500 -duration 60s
```

## How it works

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

A single image holds three binaries: `collector` (the entrypoint), `dashboard` and
`loggen`. ClickHouse binds `8123` to `127.0.0.1` only, so the database is never
exposed to the network.

## Configuring nginx

Include [`nginx/nginx-log-format.conf`](nginx/nginx-log-format.conf) in your
`http {}` block. It defines one JSON format, `json_all`, with `escape=json`, which
makes it safe against log injection:

| Field | Why it matters |
|---|---|
| `time_iso8601` | request end time (stored as UTC; offsets like `+03:00` are handled) |
| `remote_addr` | the address nginx saw (your **CDN edge** when behind a CDN) |
| `http_x_forwarded_for` | the visitor IP chain injected by the CDN |
| `request` / `status` | method, path, protocol, HTTP status |
| `body_bytes_sent`, `request_length` | traffic volume in both directions |
| `request_time` | total nginx handling time, the latency users feel |
| `upstream_response_time` / `upstream_connect_time` | application and connect latency (multi-hop values like `0.010, 0.101` are handled) |
| `upstream_cache_status` | HIT/MISS/EXPIRED for cache analytics |
| `http_referer`, `http_user_agent`, `http_host`, `scheme`, `server_name` | source and vhost breakdowns |

### Behind a CDN

The collector stores both addresses:

- **`client_ip`**, the real visitor: the first *public* IP in `X-Forwarded-For`,
  falling back to the first valid XFF address, then `remote_addr`. Ports
  (`1.2.3.4:5678`) are stripped and entries that are not addresses are ignored. Private ranges
  (RFC 1918, CGNAT, loopback, link-local, IPv6 ULA) are never taken as the visitor.
- **`cdn_ip`**: always `remote_addr`, i.e. the CDN edge node.

Countries are resolved from `client_ip`, never from the edge. Make sure your CDN
sends `X-Forwarded-For`, and that it overwrites or validates what the client sent:
the leftmost entry is otherwise client-controlled and can be forged. Cloudflare does by default; Fastly, CloudFront and Akamai
support it, so enable it there and verify.

## Ingestion modes

### UDP (recommended)

Each request becomes one UDP datagram, so nginx never blocks on the analytics
stack. Under normal load the loss is below 0.1%; packets can be lost during
extreme bursts or while the collector is down.

```nginx
access_log syslog:server=10.0.0.5:5140,tag=nginx,facility=local0 json_all;
```

Compose publishes UDP `5140` (change it with `UDP_PORT`). Many nginx hosts can
share one collector. No log rotation is involved.

> **Restrict access to this port.** Syslog over UDP has no authentication: anyone
> who can reach it can insert log rows. Bind it to a private address
> (`UDP_PORT=10.0.0.5:5140` in `.env`) or firewall it. Docker's published ports
> bypass `ufw` rules.

Packets are timestamped by nginx; a time more than a day away from the collector's
clock is replaced by the receive time.

### Mounted log files

```nginx
access_log /var/log/nginx/access.json json_all;
```

```bash
# .env
NGINX_LOG_DIR=/var/log/nginx           # host path, mounted read-only
LOG_FILES=/var/log/nginx/access.json   # container path(s), comma-separated
NGINX_LOG_GID=4                        # host group that may read the logs (adm)
```

```bash
docker compose --profile file up -d
```

The watcher polls every `WATCH_INTERVAL`, reads only appended bytes, and persists
offsets to `/data/offsets.json` so it resumes exactly where it stopped. By default
it starts at the end of the file; set `START_FROM_BEGINNING=true` to import history.

**Log rotation:** both styles are supported, and
[`deploy/logrotate-nginx-json`](deploy/logrotate-nginx-json) is a ready-made policy.

- `copytruncate` (recommended): the shrink, or changed first bytes if the file has
  already grown back, is detected and reading restarts at 0.
  No `USR1` needed.
- `create` / rename: the inode change is detected and reading restarts at 0;
  nginx reopens its log on `USR1` in `postrotate`.

Lines written between the last poll and the rotation can be lost. With the default
1 s poll this is negligible; lower `WATCH_INTERVAL` or use UDP if you need zero loss.

## GeoIP

When `/data/GeoLite2-Country.mmdb` is missing, the collector downloads it from
`GEOIP_URL` (default `https://git.io/GeoLite2-Country.mmdb`, a community mirror)
into the `collector-data` volume, once. To refresh, delete the file and restart
the collector.

**Offline servers:** set `GEOIP_URL=` (empty) in `.env`, or point it at a local
mirror. Otherwise the startup download fails, and if outbound traffic is silently
dropped the collector waits up to 2 minutes for it. To install by hand, copy a
`GeoLite2-Country.mmdb` from your MaxMind account (free) into the volume:

```bash
docker cp GeoLite2-Country.mmdb "$(docker compose ps -q collector-udp):/data/"
docker compose restart collector-udp     # file mode: collector-file
```

Check the logs for `GeoIP database loaded: /data/GeoLite2-Country.mmdb (GeoLite2-Country)`.
Without a database everything still works: `country` stays empty and the country
panels show a hint. GeoLite2-City also works. MaxMind's free license asks you to
update the database every 30 days.

## Dashboard

```bash
docker compose --profile udp run --rm dashboard
```

| Panel | What it shows |
|---|---|
| **Headline numbers** | requests, visitors, error rate, p95 latency, bandwidth and automated share, each with its trend and the change against the previous period; age of the newest request and how long logs take to be stored |
| **Forecast** | expected requests, errors and error rate for the next interval, plus the three most recent error-rate anomalies |
| **Requests by date** | horizontal histogram, one row per day (7d, 30d), hour or minutes, split into ok / 4xx / 5xx, with visitors and error % |
| **Traffic over time** | requests, errors, bytes sent and bytes received in fine steps, each ending with a gray bar for the forecast of the next interval; empty buckets stay visible as gaps. The errors chart marks unusual error rates with ▲ (spike) and ▼ (drop) |
| **Network** | average and busiest-minute bit rate in each direction; requests, share, visitors, bytes, p95 latency, 4xx % and 5xx % per CDN edge and per client network (/24, /48); clients using most bandwidth. Rates count response bodies and whole requests, without response headers, TLS or TCP overhead |
| **Source countries** | requests, share, unique visitors, bytes, p95 latency and error % per country (needs [GeoIP](#geoip)) |
| **Devices** | device type, operating system, browser, and the names of bots, scripts and apps |
| **When people visit** | weekday × hour heatmap of the last 7 days (30 for the 30d range) |
| **Top source IPs** | top 15 visitors with country, requests, distinct paths, latency, error % |
| **Content** | most requested paths, paths using most bandwidth, referring sites, cache status and hit rate, methods, protocols, and the health of each host |
| **Latency** | percentiles, response times over time as a heatmap, and the paths that consume most of the total handling time |
| **Upstream** | share and average time of requests passed to a backend; gateway errors (502, 503, 504), response time and connect time over time |
| **Errors** | status classes and codes, top error paths and clients, and likely scanners (mostly 4xx, on many different paths) |
| **Load** | average rate, busiest minutes |

Press `f` to limit the whole page to humans or to automated traffic.

**Device detection** reads the stored `User-Agent` at query time, so it also covers
rows collected before you upgraded. It is a best guess: user agents can be faked,
iPads on iPadOS 13 or later identify as a Mac and count as desktops, and native
apps using a plain HTTP library count as automated.

| Key | Action |
|---|---|
| `↑` `↓` / `j` `k` / mouse wheel | scroll |
| `PgUp` `PgDn` / `space` `b` | page |
| `g` `G` | top / end |
| `←` `→` / `1`–`7` | time range: 15m, 1h (default), 6h, 12h, 24h, 7d, 30d |
| `f` | traffic: all, humans, automated |
| `r` | refresh now |
| `p` | pause auto-refresh |
| `q` | quit |

The page refreshes every `REFRESH_INTERVAL` (default 5 s).

### Forecasts and error anomalies

The forecast covers one traffic chart interval, from 10 seconds on the 15m
range to 6 hours on the 30d range. On the default 1h range it covers 30 seconds.
The dashboard uses the last 20 complete intervals and needs traffic in at
least six. It averages request counts, error counts and bytes in each direction separately, giving each older
interval 80% of the weight of the next one. Gaps after traffic starts count
as zero volume. Errors include all HTTP statuses of 400 or higher.

The dashboard checks each completed interval with traffic against the preceding
20 intervals, again requiring six with traffic. A spike or drop means the error
rate differs from the historical rate by at least three standard deviations
and the error count differs by at least three from the expected count at that
traffic volume. The threshold accounts for both historical variation and
sampling noise. A surge in requests with the usual error rate won't trigger
an alert. The panel shows how many intervals were flagged and compares the
latest unusual rates with their baselines.

Both follow the `f` traffic filter, and anomaly times are in `DASH_TZ`.

## Configuration

All settings are environment variables. Copy [`.env.example`](.env.example) to `.env`.

**Collector**

| Variable | Default | Description |
|---|---|---|
| `COLLECTOR_MODE` | `udp` | `udp` or `file` |
| `UDP_LISTEN` | `:5140` | UDP bind address |
| `LOG_FILES` | `/var/log/nginx/access.json` | comma-separated file paths (file mode) |
| `WATCH_INTERVAL` | `1s` | file poll interval |
| `START_FROM_BEGINNING` | `false` | import existing file content on first sight |
| `OFFSETS_FILE` | `/data/offsets.json` | persisted file offsets |
| `BATCH_SIZE` | `1000` | rows per insert |
| `FLUSH_INTERVAL` | `2s` | max delay before an insert |
| `QUEUE_LIMIT` | `200000` | UDP mode: rows kept during ClickHouse outages (oldest dropped and counted). File mode pauses reading instead |
| `GEOIP_DB` | *(empty; compose: `/data/GeoLite2-Country.mmdb`)* | `.mmdb` path; empty disables country lookup |
| `GEOIP_URL` | *(empty; compose: `https://git.io/GeoLite2-Country.mmdb`)* | downloaded to `GEOIP_DB` on start if that file is missing |
| `STATS_INTERVAL` | `30s` | how often the stats line is logged |

**Dashboard**

| Variable | Default | Description |
|---|---|---|
| `DASH_TZ` | `UTC` | timezone of all times on the dashboard (e.g. `Europe/Berlin`); storage is always UTC. An unknown name stops the dashboard at startup |
| `REFRESH_INTERVAL` | `5s` | auto-refresh interval |

**Shared**

| Variable | Default | Description |
|---|---|---|
| `CLICKHOUSE_URL` | `http://clickhouse:8123` | HTTP endpoint |
| `CLICKHOUSE_DATABASE` | `nginx` | database, created on ClickHouse's first start |
| `CLICKHOUSE_USER` / `CLICKHOUSE_PASSWORD` | `default` / empty | credentials; compose requires a password |
| `CLICKHOUSE_TABLE` | `logs` | table, created on ClickHouse's first start |

## Data model & queries

`nginx.logs` ([schema](clickhouse/init/01-schema.sql)) is a `MergeTree` table
partitioned by day and ordered by `(ts, client_ip)`. Retention is unlimited; the
schema has a commented `TTL` example for capping it. The schema is applied only on
the database's first start, so existing deployments need a manual `ALTER` for
schema changes.

```sql
-- docker compose exec clickhouse clickhouse-client --database nginx

-- errors per hour, last 24h
SELECT toHour(ts), countIf(status >= 500), countIf(status >= 400)
FROM logs WHERE ts >= now() - INTERVAL 1 DAY GROUP BY 1 ORDER BY 1;

-- top user agents (crawler audit)
SELECT substring(user_agent, 1, 60), count() FROM logs
WHERE ts >= now() - INTERVAL 7 DAY GROUP BY 1 ORDER BY 2 DESC LIMIT 10;

-- bytes per CDN edge
SELECT cdn_ip, sum(bytes), avg(request_time) FROM logs
WHERE ts >= now() - INTERVAL 1 DAY GROUP BY 1 ORDER BY 2 DESC;
```

## Offline deployment

`go.mod` has no requirements, so the build stage downloads nothing. Build where
the base images are available and ship the result:

```bash
docker compose --profile udp build
docker save nginx-log-analytics:latest | gzip > nla-image.tar.gz
scp nla-image.tar.gz docker-compose.yml .env offline-server:

# on the offline server (also needs clickhouse/clickhouse-server:24.8-alpine)
docker load < nla-image.tar.gz
docker compose --profile udp up -d
```

Prebuilt binaries for Linux, macOS and the BSDs are attached to each
[GitHub release](../../releases). The dashboard is Linux-only.

## Development

```bash
go test ./...
go build ./cmd/collector ./cmd/dashboard ./cmd/loggen
```

```
cmd/collector/      UDP + file ingestion, batching, retries, offsets
cmd/dashboard/      terminal UI
cmd/loggen/         synthetic traffic generator
internal/nginxlog/  JSON log parser, XFF/CDN client-IP resolution
internal/mmdb/      GeoIP .mmdb reader
internal/chclient/  ClickHouse HTTP client
nginx/              log_format to include in nginx
clickhouse/init/    schema, applied on first DB start
deploy/             logrotate policy for file mode
```

The GeoIP tests need MaxMind's test databases (see the header of
`internal/mmdb/mmdb_test.go`) and skip if they are absent. The dashboard's SQL is
tested against a real ClickHouse with this schema when `CLICKHOUSE_TEST_URL` (and
`CLICKHOUSE_TEST_PASSWORD`) are set.

## Troubleshooting

| Symptom | Cause / fix |
|---|---|
| `clickhouse unreachable`, then retries | ClickHouse is still starting; batches are re-queued and flushed once it answers. If it persists, check `docker compose logs clickhouse` and the credentials in `.env`. |
| No rows after deploy (file mode) | Reading starts at the end of the file. Set `START_FROM_BEGINNING=true` to import history. |
| `cannot read log file ... permission denied` | Set `NGINX_LOG_GID` to the numeric group of the log file (`stat -c %g <file>`) and recreate the collector. |
| Country panels empty | GeoIP download failed or `GEOIP_DB` is unset. Check the collector logs; see [GeoIP](#geoip). |
| Country wrong for some visitors | The CDN isn't sending `X-Forwarded-For` for those requests. |
| Dashboard shows `disconnected` | Run it with `docker compose --profile udp run --rm dashboard` so it reaches `clickhouse:8123` on the compose network. |
| UDP packets lost | Sustained bursts from many producers: increase socket buffers or split listeners. |
| Leftover test rows | `docker compose exec clickhouse clickhouse-client --database nginx --query "TRUNCATE TABLE logs"` |
| File offsets stuck / old file re-read | Delete `/data/offsets.json` in the collector volume and restart. Make sure rotated file names don't match `LOG_FILES`. |
