# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Hard constraint: stdlib only, offline build

`go.mod` has **zero requirements** and must stay that way — the Docker build runs on air-gapped servers and downloads no modules. Do not add dependencies; the ClickHouse client (`internal/chclient`, HTTP on :8123), the GeoIP `.mmdb` reader (`internal/mmdb`) and the dashboard's raw-termios TUI (`cmd/dashboard/main.go`) are all hand-written for this reason. Go 1.22.

## Commands

```bash
go test ./...                                   # all tests
go test ./internal/nginxlog -run TestName -v    # single test
go build ./cmd/collector ./cmd/dashboard ./cmd/loggen

docker compose build
docker compose --profile udp up -d              # or --profile file (pick ONE ingestion mode)
docker compose --profile udp run --rm dashboard # interactive TUI; needs `run`, not `up`

# synthetic traffic without nginx
docker compose --profile udp exec collector-udp loggen -mode udp -target 127.0.0.1:5140 -syslog -rate 500 -duration 60s
```

`internal/mmdb` tests need the MaxMind test databases in `internal/mmdb/testdata/` (see the test file header); they skip if absent.

## Architecture

One image holds three binaries (`collector` is the entrypoint; `dashboard` and `loggen` are invoked by name).

**Collector pipeline** (`cmd/collector/main.go`):
source(s) → `rawLines` chan → 4 `parserWorker`s → `rows` chan → `batcher` → ClickHouse `InsertJSONEachRow`.
- Sources (`sources.go`): `udpSource` (syslog datagrams) or one `fileSource` per path in `LOG_FILES` (polling tailer; detects truncation/inode change for rotation; persists offsets to `OFFSETS_FILE`).
- `batcher.go`: flushes on `BATCH_SIZE`/`FLUSH_INTERVAL`, retries, re-queues failed batches capped by `QUEUE_LIMIT` (drops oldest). On SIGTERM the shutdown order is cancel → sources → parsers → batcher final flush.
- Parse errors are counted in `Stats` and skipped, never fatal. GeoIP load failure only logs a warning.

**Client IP** — `nginxlog.resolveClientIP` picks `client_ip` (first public XFF entry, else first XFF entry, else remote_addr); `parserWorker` then looks up `country` from that `client_ip` via `geoResolver.countryOf` (empty when not `nginxlog.IsPublic`). `cdn_ip` is always `remote_addr`. Shutdown drains by closing `rawLines` then `rows`, so parsers/batcher must not exit on ctx.

**Contract chain** — a new log field must be added in all of: `nginx/nginx-log-format.conf` (`json_all`, `escape=json`) → `nginxlog.Raw`/`Row` (`internal/nginxlog/parser.go`) → `clickhouse/init/01-schema.sql` (applied only on first DB start; existing deployments need a manual `ALTER`) → dashboard queries if displayed. Timestamps are normalised to UTC.

**Dashboard** (`cmd/dashboard`): `queries.go` runs every panel's SQL on each refresh into a `snapshot` via `chclient.QueryRows` (rows as `map[string]string`, read with `u64`/`f64`; one refresh in flight at a time, results for a superseded time range are discarded); `render.go` lays all panels out as one long page (`app.page`) and `render` shows a scroll window of it with fixed header/footer. Charts: `vchart` (histograms), `pie` (half-block donut), `shareBars`/`hbar` (bar charts); `twoCol` pairs panels when width ≥ 90. `render_test.go` renders the page at several sizes/scroll offsets and checks line widths and screen height. All data-driven output must stay ANSI-escape-stripped. `DASH_TZ` affects only the hour-of-day panel; the timeline is UTC.

Configuration is env-only (`.env.example`, README §8).
