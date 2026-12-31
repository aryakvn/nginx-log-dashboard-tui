// collector ingests nginx `json_all` logs and stores them in ClickHouse.
//
// Modes (env COLLECTOR_MODE):
//
//	udp  — listen for nginx syslog-style UDP packets (access_log syslog:server=...)
//	file — tail ro-mounted log files with a rotation-aware polling watcher
//
// The binary is built with zero external dependencies so the Docker image
// builds fully offline.
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"nginxloganalytics/internal/chclient"
	"nginxloganalytics/internal/nginxlog"
)

// Config is read from environment variables (see README).
type Config struct {
	Mode           string        // udp | file
	Listen         string        // UDP listen address
	Files          []string      // log file paths (file mode)
	WatchInterval  time.Duration // file poll interval
	StartFromBegin bool          // first-seen files: start at 0 instead of EOF

	CHURL      string
	CHDatabase string
	CHUser     string
	CHPassword string
	CHTable    string

	BatchSize     int
	FlushInterval time.Duration
	QueueLimit    int // udp mode: max rows queued during an outage

	GeoIPDB     string // optional path to GeoLite2-Country.mmdb
	GeoIPURL    string // downloaded to GeoIPDB on start when that file is missing
	OffsetsFile string // file mode: where to persist read offsets
	StatsEvery  time.Duration
}

func loadConfig() (Config, error) {
	c := Config{
		Mode:           getEnv("COLLECTOR_MODE", "udp"),
		Listen:         getEnv("UDP_LISTEN", ":5140"),
		Files:          splitPaths(getEnv("LOG_FILES", "/var/log/nginx/access.json")),
		WatchInterval:  getDur("WATCH_INTERVAL", time.Second),
		StartFromBegin: getBool("START_FROM_BEGINNING", false),
		CHURL:          getEnv("CLICKHOUSE_URL", "http://clickhouse:8123"),
		CHDatabase:     getEnv("CLICKHOUSE_DATABASE", "nginx"),
		CHUser:         getEnv("CLICKHOUSE_USER", "default"),
		CHPassword:     getEnv("CLICKHOUSE_PASSWORD", ""),
		CHTable:        getEnv("CLICKHOUSE_TABLE", "logs"),
		BatchSize:      getInt("BATCH_SIZE", 1000),
		FlushInterval:  getDur("FLUSH_INTERVAL", 2*time.Second),
		QueueLimit:     getInt("QUEUE_LIMIT", 200000),
		GeoIPDB:        getEnv("GEOIP_DB", ""),
		GeoIPURL:       getEnv("GEOIP_URL", ""),
		OffsetsFile:    getEnv("OFFSETS_FILE", "/data/offsets.json"),
		StatsEvery:     getDur("STATS_INTERVAL", 30*time.Second),
	}
	if c.Mode != "udp" && c.Mode != "file" {
		return c, fmt.Errorf("COLLECTOR_MODE must be udp or file, got %q", c.Mode)
	}
	if c.BatchSize < 1 {
		c.BatchSize = 1
	}
	if c.WatchInterval <= 0 || c.FlushInterval <= 0 {
		return c, fmt.Errorf("WATCH_INTERVAL and FLUSH_INTERVAL must be positive")
	}
	return c, nil
}

// item is one log line on its way through the pipeline. row stays nil for a
// line that is skipped. In file mode path and pos say how far that file is
// done once this item and all before it are stored.
type item struct {
	line []byte
	row  *nginxlog.Row
	path string
	pos  fileOffset
}

func main() {
	log.SetFlags(log.LstdFlags | log.LUTC)
	cfg, err := loadConfig()
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	log.Printf("collector starting: mode=%s batch=%d flush=%s geoip=%q",
		cfg.Mode, cfg.BatchSize, cfg.FlushInterval, cfg.GeoIPDB)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// GeoIP (optional): a failure only leaves country empty. A missing database
	// is downloaded first in file mode; UDP packets would be lost meanwhile.
	geo := newGeoResolver(cfg.GeoIPDB, cfg.GeoIPURL, cfg.Mode == "udp")

	// Pipeline: sources -> rawLines -> parser workers -> rows -> batcher -> ClickHouse
	rawLines := make(chan item, 4096)
	rows := make(chan item, 4096)
	stats := newStats()

	var srcwg sync.WaitGroup
	switch cfg.Mode {
	case "udp":
		srcwg.Add(1)
		go func() {
			defer srcwg.Done()
			udpSource(ctx, cfg.Listen, rawLines)
		}()
	case "file":
		for _, f := range cfg.Files {
			srcwg.Add(1)
			go func(path string) {
				defer srcwg.Done()
				fileSource(ctx, path, cfg, rawLines)
			}(f)
		}
	}

	parsers := 4
	if cfg.Mode == "file" {
		parsers = 1 // file positions must reach the batcher in order
	}
	var parwg sync.WaitGroup
	for i := 0; i < parsers; i++ {
		parwg.Add(1)
		go func() {
			defer parwg.Done()
			parserWorker(rawLines, rows, geo, cfg.Mode == "udp", stats)
		}()
	}

	ch := chclient.New(cfg.CHURL, cfg.CHDatabase, cfg.CHUser, cfg.CHPassword)
	var batchwg sync.WaitGroup
	batchwg.Add(1)
	go func() {
		defer batchwg.Done()
		batcher(ctx, rows, ch, cfg, stats)
	}()

	// Wait for ClickHouse so the first batches do not race the DB start-up.
	go waitAndLog(ch, cfg)

	// Stats ticker.
	go func() {
		if cfg.StatsEvery <= 0 {
			return
		}
		t := time.NewTicker(cfg.StatsEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				log.Print(stats.report())
			}
		}
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	log.Print("shutdown signal received, draining...")
	// Stop sources, then drain the channels stage by stage so no buffered
	// line is lost.
	cancel()
	srcwg.Wait()
	close(rawLines)
	parwg.Wait()
	close(rows)
	batchwg.Wait() // batcher flushes its buffer before returning
	log.Print("collector stopped cleanly. " + stats.report())
}

func waitAndLog(ch *chclient.Client, cfg Config) {
	for i := 0; i < 30; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		err := ch.Ping(ctx)
		cancel()
		if err == nil {
			log.Printf("clickhouse reachable at %s (database %s)", cfg.CHURL, cfg.CHDatabase)
			return
		}
		time.Sleep(2 * time.Second)
	}
	log.Printf("WARNING: clickhouse at %s not reachable yet; batches will retry", cfg.CHURL)
}

// parserWorker runs until raw is closed; out is drained by the batcher until
// it is closed in turn, so the blocking send cannot hang shutdown. live marks
// a real-time source, whose timestamps must be close to now.
func parserWorker(raw <-chan item, out chan<- item, geo *geoResolver, live bool, stats *Stats) {
	for it := range raw {
		if len(it.line) == 0 { // blank line in a file: only its position counts
			out <- it
			continue
		}
		stats.received.Add(1)
		row, err := nginxlog.Parse(nginxlog.StripSyslogPrefix(string(it.line)))
		it.line = nil
		if err != nil {
			stats.parseErrors.Add(1)
			out <- it
			continue
		}
		if live {
			fixLiveTS(row, time.Now())
		}
		row.Country = geo.countryOf(row.ClientIP)
		it.row = row
		out <- it
		stats.parsed.Add(1)
	}
}

// fixLiveTS replaces a timestamp more than a day away from now with now: UDP
// packets arrive as they happen, so such a time is forged or a broken clock.
func fixLiveTS(row *nginxlog.Row, now time.Time) {
	t, err := time.Parse(nginxlog.TSLayout, row.TS)
	if d := now.Sub(t); err != nil || d > 24*time.Hour || d < -24*time.Hour {
		row.TS = now.UTC().Format(nginxlog.TSLayout)
	}
}

// ------------------------------------------------------------------- stats --

type Stats struct {
	received    atomic.Int64
	parsed      atomic.Int64
	parseErrors atomic.Int64
	inserted    atomic.Int64
	flushErrors atomic.Int64
	dropped     atomic.Int64
}

func (s *Stats) report() string {
	return fmt.Sprintf("stats: received=%d parsed=%d parse_errors=%d inserted=%d flush_errors=%d dropped=%d",
		s.received.Load(), s.parsed.Load(), s.parseErrors.Load(),
		s.inserted.Load(), s.flushErrors.Load(), s.dropped.Load())
}

func newStats() *Stats { return &Stats{} }

// ------------------------------------------------------------------- utils --

func getEnv(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func splitPaths(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func getDur(k string, def time.Duration) time.Duration {
	v := os.Getenv(k)
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		log.Fatalf("bad duration for %s: %v", k, err)
	}
	return d
}

func getInt(k string, def int) int {
	v := os.Getenv(k)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		log.Fatalf("bad int for %s: %v", k, err)
	}
	return n
}

func getBool(k string, def bool) bool {
	v := os.Getenv(strings.ToUpper(k))
	if v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		log.Fatalf("bad bool for %s: %v", k, err)
	}
	return b
}
