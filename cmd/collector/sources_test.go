package main

import (
	"context"
	"fmt"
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
