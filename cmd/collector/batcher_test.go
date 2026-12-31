package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"nginxloganalytics/internal/chclient"
	"nginxloganalytics/internal/nginxlog"
)

// fakeCH is a ClickHouse stand-in that stores each insert token's rows once.
type fakeCH struct {
	*httptest.Server
	mu       sync.Mutex
	down     bool
	loseAcks int // store this many inserts but answer with an error
	stored   map[string]int
	attempts int
}

func newFakeCH(t *testing.T) *fakeCH {
	f := &fakeCH{stored: map[string]int{}}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ping" {
			return
		}
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.attempts++
		if f.down {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		f.stored[r.URL.Query().Get("insert_deduplication_token")] = strings.Count(string(body), "\n") - 1
		if f.loseAcks > 0 {
			f.loseAcks--
			http.Error(w, "timeout", http.StatusGatewayTimeout)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeCH) set(fn func()) { f.mu.Lock(); defer f.mu.Unlock(); fn() }

func (f *fakeCH) total() (n int) {
	f.set(func() {
		for _, c := range f.stored {
			n += c
		}
	})
	return n
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("timeout waiting for %s", what)
		}
	}
}

// startBatcher returns the rows channel and a function that shuts down like main.
func startBatcher(f *fakeCH, cfg Config, stats *Stats) (chan item, func()) {
	rows := make(chan item)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		batcher(ctx, rows, chclient.New(f.URL, "nginx", "", ""), cfg, stats)
		close(done)
	}()
	return rows, func() { cancel(); close(rows); <-done }
}

// push sends up to n rows and returns how many were accepted before the timeout.
func push(rows chan<- item, n int, timeout time.Duration) int {
	end := time.After(timeout)
	for i := 0; i < n; i++ {
		select {
		case rows <- item{row: &nginxlog.Row{TS: "2026-12-08 10:00:00.000"}}:
		case <-end:
			return i
		}
	}
	return n
}

func TestBatcherUDPQueuesDuringOutage(t *testing.T) {
	t.Parallel()
	f, stats := newFakeCH(t), newStats()
	f.down = true
	rows, stop := startBatcher(f, Config{Mode: "udp", BatchSize: 10, FlushInterval: 20 * time.Millisecond, QueueLimit: 100}, stats)
	if n := push(rows, 500, 5*time.Second); n != 500 {
		t.Fatalf("intake blocked after %d rows", n)
	}
	f.set(func() { f.down = false })
	stop()
	got, dropped := f.total(), int(stats.dropped.Load())
	if got != 100 || dropped != 400 {
		t.Fatalf("stored %d dropped %d, want 100 and 400", got, dropped)
	}
	if int(stats.inserted.Load()) != got {
		t.Fatalf("inserted counter %d, stored %d", stats.inserted.Load(), got)
	}
}

func TestBatcherFilePausesDuringOutage(t *testing.T) {
	t.Parallel()
	f, stats := newFakeCH(t), newStats()
	f.down = true
	rows, stop := startBatcher(f, Config{Mode: "file", BatchSize: 10, FlushInterval: 20 * time.Millisecond, QueueLimit: 10}, stats)
	n := push(rows, 500, 300*time.Millisecond)
	if n >= 500 {
		t.Fatal("intake did not pause")
	}
	f.set(func() { f.down = false })
	n += push(rows, 500-n, 10*time.Second)
	stop()
	if n != 500 || f.total() != 500 || stats.dropped.Load() != 0 {
		t.Fatalf("accepted %d stored %d dropped %d, want 500, 500, 0", n, f.total(), stats.dropped.Load())
	}
}

// A paused intake must resume on shutdown, or the parsers could never drain.
func TestBatcherFileShutdownWhilePaused(t *testing.T) {
	t.Parallel()
	f, stats := newFakeCH(t), newStats()
	f.down = true
	rows := make(chan item)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		batcher(ctx, rows, chclient.New(f.URL, "nginx", "", ""), Config{Mode: "file", BatchSize: 10, FlushInterval: 20 * time.Millisecond}, stats)
		close(done)
	}()
	n := push(rows, 500, 200*time.Millisecond)
	f.set(func() { f.down = false })
	cancel()
	n += push(rows, 50, 5*time.Second)
	close(rows)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("batcher did not stop")
	}
	if f.total() != n {
		t.Fatalf("stored %d of %d rows", f.total(), n)
	}
}

func TestBatcherRetryKeepsToken(t *testing.T) {
	t.Parallel()
	f, stats := newFakeCH(t), newStats()
	f.loseAcks = 7 // exhausts one InsertJSONEachRow call (6 attempts), so the batch is re-queued
	rows, stop := startBatcher(f, Config{Mode: "udp", BatchSize: 10, FlushInterval: 20 * time.Millisecond, QueueLimit: 1000}, stats)
	push(rows, 25, time.Second)
	for end := time.Now().Add(20 * time.Second); stats.inserted.Load() < 20 && time.Now().Before(end); {
		time.Sleep(20 * time.Millisecond)
	}
	stop()
	if f.total() != 25 || stats.inserted.Load() != 25 || stats.flushErrors.Load() == 0 {
		t.Fatalf("stored %d inserted %d flush_errors %d, want 25, 25, >0", f.total(), stats.inserted.Load(), stats.flushErrors.Load())
	}
}

// Positions are saved only when all rows before them are stored; skipped lines
// count as done.
func TestBatcherSavesPositionAfterInsert(t *testing.T) {
	t.Parallel()
	f, stats := newFakeCH(t), newStats()
	f.down = true
	cfg := Config{Mode: "file", BatchSize: 2, FlushInterval: 10 * time.Millisecond, OffsetsFile: filepath.Join(t.TempDir(), "offsets.json")}
	saved := func() int64 { return loadOffsets(cfg.OffsetsFile)["a"].Offset }
	rows, stop := startBatcher(f, cfg, stats)
	defer func() { stop() }()

	rows <- item{path: "a", pos: fileOffset{Offset: 5}} // skipped, nothing pending before it
	waitFor(t, "position of a skipped line", func() bool { return saved() == 5 })

	rows <- item{path: "a", pos: fileOffset{Offset: 10}, row: &nginxlog.Row{}}
	rows <- item{path: "a", pos: fileOffset{Offset: 15}}
	waitFor(t, "failed insert", func() (tried bool) { f.set(func() { tried = f.attempts > 1 }); return })
	if saved() != 5 {
		t.Fatalf("saved %d before the row was stored", saved())
	}
	f.set(func() { f.down = false })
	waitFor(t, "position after the insert", func() bool { return saved() == 15 })
}

func TestFixLiveTS(t *testing.T) {
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	for in, want := range map[string]string{
		"2026-12-08 09:59:00.000": "2026-12-08 09:59:00.000",
		"2027-12-08 10:00:00.000": "2026-12-08 10:00:00.000",
		"0001-01-01 00:00:00.000": "2026-12-08 10:00:00.000",
	} {
		row := &nginxlog.Row{TS: in}
		if fixLiveTS(row, now); row.TS != want {
			t.Errorf("fixLiveTS(%s) = %s, want %s", in, row.TS, want)
		}
	}
}
