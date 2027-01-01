# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Hard constraint: stdlib only, offline build

`go.mod` has **zero requirements** and must stay that way — the Docker build runs on air-gapped servers and downloads no modules. Do not add dependencies; the ClickHouse client (`internal/chclient`, HTTP on :8123), the GeoIP `.mmdb` reader (`internal/mmdb`) and the dashboard's raw-termios TUI (`cmd/dashboard/main.go`) are all hand-written for this reason. Go 1.27.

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

CI (`.github/workflows/ci.yml`) runs `go vet`, a gofmt check and all tests against a ClickHouse started from the compose file; `release.yml` calls it before building.

## Architecture

One image holds three binaries (`collector` is the entrypoint; `dashboard` and `loggen` are invoked by name).

**Collector pipeline** (`cmd/collector/main.go`):
source(s) → `rawLines` chan → 4 `parserWorker`s (1 in file mode, to keep positions in order) → `rows` chan → `batcher` → ClickHouse `InsertJSONEachRow`.
- Sources (`sources.go`): `udpSource` (syslog datagrams) or one `fileSource` per path in `LOG_FILES` (polling tailer; on an inode change it finishes the old file through its open handle first, on truncation or changed first bytes it restarts at 0). A line carries its file position; the batcher saves it to `OFFSETS_FILE` only after ClickHouse confirmed the rows, so a crash repeats about one batch but loses nothing.
- `batcher.go`: seals rows into batches on `BATCH_SIZE`/`FLUSH_INTERVAL` and inserts one at a time in the background. A batch keeps its rows and `insert_deduplication_token` across retries (that is what prevents duplicates). Backlog: udp drops oldest beyond `QUEUE_LIMIT`, file mode pauses intake. On SIGTERM the shutdown order is cancel → sources → parsers → batcher final flush (up to 30 s; compose's `stop_grace_period` is 40 s).
- Parse errors are counted in `Stats` and skipped, never fatal. GeoIP load failure only logs a warning. A missing database is downloaded in the background in udp mode, before reading starts in file mode.

**Client IP** — `nginxlog.resolveClientIP` picks `client_ip` (first public XFF entry, else first valid XFF address, else remote_addr); `parserWorker` then looks up `country` from that `client_ip` via `geoResolver.countryOf` (empty when not `nginxlog.IsPublic`). `cdn_ip` is always `remote_addr`. Shutdown drains by closing `rawLines` then `rows`, so parsers/batcher must not exit on ctx.

**Contract chain** — a new log field must be added in all of: `nginx/nginx-log-format.conf` (`json_all`, `escape=json`) → `nginxlog.Raw`/`Row` (`internal/nginxlog/parser.go`) → `clickhouse/init/01-schema.sql` (applied only on first DB start, `02-custom-names.sh` clones it for a non-default database/table; existing deployments need a manual `ALTER`, listed in README "Upgrading") → dashboard queries if displayed. Timestamps are normalised to UTC.

**Dashboard** (`cmd/dashboard`): `queries.go` fetches every panel into a `snapshot` for one `view` (time range + traffic, path and status filters), four queries at a time; one refresh in flight at a time, a fetch for a superseded view is cancelled. The 7d and 30d ranges auto-refresh at most every 1 and 5 minutes (`periods[].Every`). The weekday heatmap is reused for `weekReuse`. Distinct counts use the approximate `uniq`. Each `fetcher` method writes only its own snapshot fields. Every query goes through `fetcher.from`, which adds the time bounds and filters (`view.cond`, `loadFilter`); do not alias a column as `path` or `status`, the filters would pick it up. `useragent.go` classifies devices as SQL over `user_agent`; it is expensive per row, so always `GROUP BY user_agent` first. `charts.go` has the chart primitives and the palette (one meaning per color, checked for color blindness; reuse it); `render.go` lays all panels out as one long page (`app.page`) and `render` shows a scroll window of it with fixed header/footer; `twoCol` pairs panels when width ≥ 90. `forecast.go` derives the next-interval forecast and error-rate anomalies from the timeline buckets, without a query of its own. `iso3166.tab` (country names) is embedded from tzdata. `render_test.go` checks line widths and screen height at several sizes; its `*OnClickHouse` tests run every query when `CLICKHOUSE_TEST_URL` is set, so run them after changing SQL. All data-driven output must stay ANSI-escape-stripped (`esc`). `DASH_TZ` applies to every time shown.

Configuration is env-only (`.env.example`, README §8).
