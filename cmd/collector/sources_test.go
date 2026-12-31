package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// collect reads n lines from out or fails after a timeout.
func collect(t *testing.T, out <-chan item, n int) []string {
	t.Helper()
	var got []string
	for len(got) < n {
		select {
		case l := <-out:
			got = append(got, string(l.line))
		case <-time.After(5 * time.Second):
			t.Fatalf("timeout: got %d of %d lines", len(got), n)
		}
	}
	return got
}

func TestFileSourceLinesAcrossReadsAndPolls(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "access.json")

	// > 1 MB (the read buffer) so lines straddle chunk boundaries.
	var want []string
	var sb strings.Builder
	for i := 0; sb.Len() < 3<<20; i++ {
		l := fmt.Sprintf("line-%06d-%s", i, strings.Repeat("x", 97))
		want = append(want, l)
		sb.WriteString(l + "\n")
	}
	sb.WriteString("partial-") // unterminated: must not be emitted yet
	if err := os.WriteFile(path, []byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := Config{WatchInterval: 10 * time.Millisecond, StartFromBegin: true, OffsetsFile: filepath.Join(dir, "offsets.json")}
	out := make(chan item, 1024)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { fileSource(ctx, path, cfg, out); close(done) }()

	got := collect(t, out, len(want))
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("line %d = %.30q, want %.30q", i, got[i], want[i])
		}
	}

	// Let a few polls pass over the idle partial line, then finish it.
	time.Sleep(50 * time.Millisecond)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("done\nnext\n")
	f.Close()
	if got := collect(t, out, 1); got[0] != "partial-done" {
		t.Fatalf("after append got %q", got)
	}
	last := <-out
	if string(last.line) != "next" {
		t.Fatalf("after append got %q", last.line)
	}

	cancel()
	<-done
	select {
	case l := <-out:
		t.Fatalf("unexpected extra line %q", l.line)
	default:
	}
	if st, _ := os.Stat(path); last.pos.Offset != st.Size() {
		t.Fatalf("last position %d, want file size %d", last.pos.Offset, st.Size())
	}
}

func TestDownloadMMDBRejectsBadBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "<html>not a database</html>")
	}))
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "GeoLite2-Country.mmdb")
	if err := downloadMMDB(path, srv.URL); err == nil {
		t.Fatal("expected error for non-mmdb body")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("file should not exist, stat err=%v", err)
	}
}

// readRest runs the source like a collector that stores every line and is then
// stopped. It expects n lines, the last of which ends the file.
func readRest(t *testing.T, path string, cfg Config, n int) {
	t.Helper()
	out, stop := startFileSource(path, cfg)
	defer stop()
	collect(t, out, n-1)
	last := <-out
	if st, _ := os.Stat(path); last.pos.Offset != st.Size() {
		t.Fatalf("line %d ends at %d, want file size %d", n, last.pos.Offset, st.Size())
	}
	saveOffsets(map[string]fileOffset{path: last.pos}, cfg.OffsetsFile)
}

// copytruncate while the collector is down, and the file outgrew the old offset.
func TestFileSourceTruncatedAndRegrown(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "access.json")
	cfg := Config{WatchInterval: 10 * time.Millisecond, StartFromBegin: true, OffsetsFile: filepath.Join(dir, "offsets.json")}
	write := func(s string) {
		if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(strings.Repeat("old\n", 10))
	readRest(t, path, cfg, 10)
	write(strings.Repeat("old\n", 15)) // plain append: only the new lines
	readRest(t, path, cfg, 5)
	write(strings.Repeat("new\n", 30))
	readRest(t, path, cfg, 30)
}

func TestFileSourceReportsUnreadableFile(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "access.json")
	if err := os.WriteFile(path, []byte("x\n"), 0); err != nil {
		t.Fatal(err)
	}
	denied := logSignal{"permission denied", make(chan struct{}, 100)}
	log.SetOutput(denied)
	defer log.SetOutput(os.Stderr)
	_, stop := startFileSource(path, Config{WatchInterval: 5 * time.Millisecond, StartFromBegin: true, OffsetsFile: filepath.Join(dir, "offsets.json")})
	waitFor(t, "the warning", denied.seen)
	time.Sleep(50 * time.Millisecond) // a few more polls
	stop()
	if denied.seen() {
		t.Fatal("want exactly one warning")
	}
}

// startFileSource returns the lines read from path and a function that stops
// the source without saving anything, like a crash.
func startFileSource(path string, cfg Config) (<-chan item, func()) {
	ctx, cancel := context.WithCancel(context.Background())
	out, done := make(chan item), make(chan struct{})
	go func() { fileSource(ctx, path, cfg, out); close(done) }()
	return out, func() { cancel(); <-done }
}

func appendLines(t *testing.T, path, prefix string, n int) (lines []string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for i := 0; i < n; i++ {
		lines = append(lines, fmt.Sprintf("%s-%d", prefix, i))
		fmt.Fprintln(f, lines[i])
	}
	return lines
}

func rename(t *testing.T, from, to string) {
	t.Helper()
	if err := os.Rename(from, to); err != nil {
		t.Fatal(err)
	}
}

// logSignal makes a channel receive for every log line that contains s.
type logSignal struct {
	s  string
	ch chan struct{}
}

func (l logSignal) Write(b []byte) (int, error) {
	if strings.Contains(string(b), l.s) {
		l.ch <- struct{}{}
	}
	return len(b), nil
}

func (l logSignal) seen() bool {
	select {
	case <-l.ch:
		return true
	default:
		return false
	}
}

func TestFileSourceRotationsWhilePaused(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "access.json")
	rotated := logSignal{"rotation detected", make(chan struct{}, 10)}
	log.SetOutput(rotated)
	defer log.SetOutput(os.Stderr)

	want := appendLines(t, path, "a", 100)
	cfg := Config{WatchInterval: 5 * time.Millisecond, StartFromBegin: true, OffsetsFile: filepath.Join(dir, "offsets.json")}
	out, stop := startFileSource(path, cfg)
	defer stop()
	got := collect(t, out, 1) // the source now blocks on line 2: intake is paused

	rename(t, path, path+".1")
	appendLines(t, path, "b", 0)
	waitFor(t, "the rotation to be noticed", rotated.seen)
	want = append(want, appendLines(t, path+".1", "a-before-usr1", 100)...)
	want = append(want, appendLines(t, path, "b", 100)...)
	rename(t, path+".1", path+".2")
	rename(t, path, path+".1")
	want = append(want, appendLines(t, path, "c", 100)...)
	waitFor(t, "the rotation to be noticed", rotated.seen)
	if err := os.Remove(path + ".2"); err != nil { // compressed or expired
		t.Fatal(err)
	}

	got = append(got, collect(t, out, len(want)-1)...)
	if !slices.Equal(got, want) {
		t.Fatalf("got %q\nwant %q", got, want)
	}
}

// nginx keeps using the renamed file for as long as USR1 has not arrived.
func TestFileSourceFollowsRenamedFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "access.json")
	appendLines(t, path, "a", 1)
	cfg := Config{WatchInterval: 5 * time.Millisecond, StartFromBegin: true, OffsetsFile: filepath.Join(dir, "offsets.json")}
	out, stop := startFileSource(path, cfg)
	defer stop()
	collect(t, out, 1)

	rename(t, path, path+".1")
	appendLines(t, path, "b", 0)
	for _, name := range []string{path + ".1", path + ".1", path + ".1", path} {
		want := appendLines(t, name, filepath.Base(name), 1)
		if got := collect(t, out, 1); !slices.Equal(got, want) {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
}

func TestFileSourceRotatedWhileStopped(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "access.json")
	cfg := Config{WatchInterval: 5 * time.Millisecond, StartFromBegin: true, OffsetsFile: filepath.Join(dir, "offsets.json")}
	want := appendLines(t, path, "a", 10)
	out, stop := startFileSource(path, cfg)
	collect(t, out, 3)
	it := <-out
	stop()
	saveOffsets(map[string]fileOffset{path: it.pos}, cfg.OffsetsFile) // 4 lines stored

	rename(t, path, path+"-20261231")
	want = append(want[4:], appendLines(t, path, "b", 10)...)
	out, stop = startFileSource(path, cfg)
	defer stop()
	if got := collect(t, out, len(want)); !slices.Equal(got, want) {
		t.Fatalf("got %q\nwant %q", got, want)
	}
}

func TestFileSourceSavesStartAtEOF(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "access.json")
	cfg := Config{WatchInterval: time.Hour, OffsetsFile: filepath.Join(dir, "offsets.json")}
	appendLines(t, path, "old", 10)
	_, stop := startFileSource(path, cfg)
	defer stop()
	st, _ := os.Stat(path)
	waitFor(t, "start position", func() bool { return loadOffsets(cfg.OffsetsFile)[path].Offset == st.Size() })
}

// runMain runs the whole collector; the returned function sends SIGTERM.
func runMain(t *testing.T, env map[string]string) (stop func()) {
	for k, v := range env {
		t.Setenv(k, v)
	}
	// Without a handler of our own, a signal sent before main has installed
	// its handler would kill the test.
	delivered := make(chan os.Signal, 1)
	signal.Notify(delivered, syscall.SIGTERM)
	done := make(chan struct{})
	go func() { main(); close(done) }()
	return func() {
		waitFor(t, "main to stop", func() bool {
			_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
			<-delivered // a signal still on its way would stop the next main
			select {
			case <-done:
				return true
			default:
				return false
			}
		})
	}
}

const jsonLine = `{"time":"2026-12-08T10:00:00+00:00","remote_addr":"8.8.8.8","status":"200"}`

func TestStopDuringOutageKeepsLines(t *testing.T) {
	f := newFakeCH(t)
	f.down = true
	dir := t.TempDir()
	path := filepath.Join(dir, "access.json")
	write := func(n int) {
		if err := os.WriteFile(path, []byte(strings.Repeat(jsonLine+"\n", n)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(5000)
	env := map[string]string{
		"COLLECTOR_MODE": "file", "LOG_FILES": path, "START_FROM_BEGINNING": "true", "WATCH_INTERVAL": "10ms",
		"OFFSETS_FILE": filepath.Join(dir, "offsets.json"), "CLICKHOUSE_URL": f.URL, "FLUSH_INTERVAL": "10ms",
	}
	stop := runMain(t, env)
	waitFor(t, "an insert attempt", func() (tried bool) { f.set(func() { tried = f.attempts > 0 }); return })
	stop()
	if f.total() != 0 {
		t.Fatalf("%d rows stored during the outage", f.total())
	}

	rename(t, path, path+".1")
	write(100)
	f.set(func() { f.down = false })
	stop = runMain(t, env)
	waitFor(t, "all rows", func() bool { return f.total() >= 5100 })
	stop()
	if f.total() != 5100 {
		t.Fatalf("stored %d rows, want 5100", f.total())
	}
}

func TestUDPReceivesDuringGeoIPDownload(t *testing.T) {
	db, err := os.ReadFile("../../internal/mmdb/testdata/GeoLite2-Country-Test.mmdb")
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
		w.Write(db)
	}))
	defer srv.Close()
	unhang := sync.OnceFunc(func() { close(release) })
	defer unhang()

	pc, err := net.ListenPacket("udp", "127.0.0.1:0") // finds a free port
	if err != nil {
		t.Fatal(err)
	}
	addr := pc.LocalAddr().String()
	pc.Close()
	f := newFakeCH(t)
	stop := runMain(t, map[string]string{
		"COLLECTOR_MODE": "udp", "UDP_LISTEN": addr, "CLICKHOUSE_URL": f.URL, "FLUSH_INTERVAL": "10ms",
		"GEOIP_DB": filepath.Join(t.TempDir(), "main.mmdb"), "GEOIP_URL": srv.URL,
	})
	conn, err := net.Dial("udp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	waitFor(t, "a row while the download hangs", func() bool {
		conn.Write([]byte(jsonLine))
		return f.total() > 0
	})
	stop()

	geo := newGeoResolver(filepath.Join(t.TempDir(), "geo.mmdb"), srv.URL, true)
	if cc := geo.countryOf("89.160.20.128"); cc != "" {
		t.Fatalf("country %q before the download finished", cc)
	}
	unhang()
	waitFor(t, "the downloaded database", func() bool { return geo.countryOf("89.160.20.128") == "SE" })
}
