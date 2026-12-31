package main

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// collect reads n lines from out or fails after a timeout.
func collect(t *testing.T, out <-chan []byte, n int) []string {
	t.Helper()
	var got []string
	for len(got) < n {
		select {
		case l := <-out:
			got = append(got, string(l))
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
	out := make(chan []byte, 1024)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { fileSource(ctx, path, cfg, out, newStats()); close(done) }()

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
	if got := collect(t, out, 2); got[0] != "partial-done" || got[1] != "next" {
		t.Fatalf("after append got %q", got)
	}

	cancel()
	<-done
	select {
	case l := <-out:
		t.Fatalf("unexpected extra line %q", l)
	default:
	}
	saved := loadOffsets(cfg.OffsetsFile)[path]
	if st, _ := os.Stat(path); saved.Offset != st.Size() {
		t.Fatalf("saved offset %d, want file size %d", saved.Offset, st.Size())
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

// runFileSource tails path for a moment, like a collector that is then stopped.
func runFileSource(path string, cfg Config) int {
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	out := make(chan []byte, 1000)
	fileSource(ctx, path, cfg, out, newStats())
	return len(out)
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
	if n := runFileSource(path, cfg); n != 10 {
		t.Fatalf("first run read %d lines, want 10", n)
	}
	write(strings.Repeat("old\n", 15)) // plain append: only the new lines
	if n := runFileSource(path, cfg); n != 5 {
		t.Fatalf("after append read %d lines, want 5", n)
	}
	write(strings.Repeat("new\n", 30))
	if n := runFileSource(path, cfg); n != 30 {
		t.Fatalf("after rotation read %d lines, want 30", n)
	}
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
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)
	runFileSource(path, Config{WatchInterval: 10 * time.Millisecond, StartFromBegin: true, OffsetsFile: filepath.Join(dir, "offsets.json")})
	if n := strings.Count(buf.String(), "permission denied"); n != 1 {
		t.Fatalf("want exactly one warning, got %d:\n%s", n, buf.String())
	}
}
