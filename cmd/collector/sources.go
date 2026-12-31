package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"nginxloganalytics/internal/mmdb"
	"nginxloganalytics/internal/nginxlog"
)

// ------------------------------------------------------------------- UDP ----

// udpSource reads nginx syslog-style packets. One access_log event per packet
// is the normal case, but we still split on newlines to be safe.
func udpSource(ctx context.Context, listen string, out chan<- item) {
	pc, err := net.ListenPacket("udp", listen)
	if err != nil {
		log.Fatalf("udp listen %s: %v", listen, err)
	}
	defer pc.Close()
	log.Printf("udp source listening on %s", listen)

	go func() {
		<-ctx.Done()
		pc.Close()
	}()

	buf := make([]byte, 65535)
	for {
		n, _, err := pc.ReadFrom(buf)
		if err != nil {
			select {
			case <-ctx.Done():
				return
			default:
			}
			log.Printf("udp read error: %v", err)
			continue
		}
		for _, line := range bytes.Split(buf[:n], []byte("\n")) {
			line = bytes.TrimSpace(line)
			if len(line) == 0 {
				continue
			}
			select {
			case out <- item{line: append([]byte(nil), line...)}:
			case <-ctx.Done():
				return
			}
		}
	}
}

// ------------------------------------------------------------------- file ---

// fileOffset is the persisted state of one log file: everything before Offset
// is stored in ClickHouse or was skipped as unparseable.
type fileOffset struct {
	Offset int64  `json:"offset"`
	Inode  uint64 `json:"inode"`

	// Hash of the first HeadLen bytes. It tells a file that was truncated and
	// grew past Offset again from one that was only appended to.
	Head    string `json:"head,omitempty"`
	HeadLen int64  `json:"head_len,omitempty"`
}

const maxHeadLen = 1024

func headHash(f *os.File, n int64) (string, error) {
	b := make([]byte, n)
	if _, err := io.ReadFull(io.NewSectionReader(f, 0, n), b); err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

type offsetsMap map[string]fileOffset

func loadOffsets(path string) offsetsMap {
	m := offsetsMap{}
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, &m)
	}
	return m
}

// offsetsMu serialises the load-modify-write of the shared offsets file
// across fileSource goroutines.
var offsetsMu sync.Mutex

func saveOffsets(pos map[string]fileOffset, offsetsPath string) {
	if len(pos) == 0 {
		return
	}
	offsetsMu.Lock()
	defer offsetsMu.Unlock()
	m := loadOffsets(offsetsPath)
	maps.Copy(m, pos)
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return
	}
	tmp := offsetsPath + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		log.Printf("cannot save offsets: %v", err)
		return
	}
	if err := os.Rename(tmp, offsetsPath); err != nil {
		log.Printf("cannot save offsets: %v", err)
	}
}

// openRotated returns the file in dir that pos belongs to, whatever its name
// is now, or nil. Inodes get reused, so the content must match too.
func openRotated(dir string, pos fileOffset) *os.File {
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		name := filepath.Join(dir, e.Name())
		st, err := os.Stat(name)
		if err != nil || inodeOf(st) != pos.Inode || st.Size() < pos.Offset {
			continue
		}
		f, err := os.Open(name)
		if err != nil {
			continue
		}
		if head, err := headHash(f, pos.HeadLen); err == nil && (pos.HeadLen == 0 || head == pos.Head) {
			return f
		}
		f.Close()
	}
	return nil
}

// fileSource tails one log file, tolerating both rotation styles:
//
//	create/rename (logrotate default): the inode at `path` changes
//	      -> finish the old file through its open handle, then read the new
//	      one from 0. After a restart the old file is looked up by inode in
//	      the same directory.
//	copytruncate: size shrinks below our offset, or the first bytes of the
//	      file changed -> restart from 0
//
// create/rename loses nothing while the collector runs. With copytruncate,
// lines not read before the truncation are lost: the last WATCH_INTERVAL, or
// everything since intake paused during a ClickHouse outage.
//
// The position travels with each line; the batcher saves it once the line is
// stored, so a crash repeats lines rather than losing them.
func fileSource(ctx context.Context, path string, cfg Config, out chan<- item) {
	cur := loadOffsets(cfg.OffsetsFile)[path]
	save := func() { saveOffsets(map[string]fileOffset{path: cur}, cfg.OffsetsFile) }

	var files []*os.File   // files[0] is being read, the rest replaced it at path since
	var newest os.FileInfo // of the last one in files
	defer func() {
		for _, f := range files {
			f.Close()
		}
	}()

	if cur.Inode != 0 {
		if f := openRotated(filepath.Dir(path), cur); f != nil {
			files = append(files, f)
			newest, _ = f.Stat()
		} else {
			log.Printf("WARNING: %s: the file read last is gone, truncated or unreadable, lines not read from it may be lost", path)
		}
	} else if st, err := os.Stat(path); err == nil && !cfg.StartFromBegin {
		// First sight of this file in real-time mode: start at EOF. Saved now,
		// or a crash before the first insert would skip the lines up to then.
		cur = fileOffset{Offset: st.Size(), Inode: inodeOf(st)}
		save()
	}
	log.Printf("file source watching %s (start offset %d)", path, cur.Offset)

	buf := make([]byte, 1<<20)

	// Report an unreadable file once per distinct error, not on every poll.
	lastErr := ""
	readable := func(err error) bool {
		msg := ""
		if err != nil {
			msg = err.Error()
		}
		if msg != lastErr {
			if err != nil {
				log.Printf("WARNING: cannot read log file, no lines are ingested from it: %v", err)
			} else {
				log.Printf("%s: readable again", path)
			}
			lastErr = msg
		}
		return err == nil
	}

	ticker := time.NewTicker(cfg.WatchInterval)
	defer ticker.Stop()

	// follow opens the file at path unless it is the newest one already.
	follow := func() {
		st, err := os.Stat(path)
		if err != nil {
			if len(files) == 0 { // else rotated away and not recreated yet
				readable(err)
			}
			return
		}
		if newest != nil && os.SameFile(newest, st) {
			return
		}
		f, err := os.Open(path)
		if !readable(err) {
			return
		}
		if st, err = f.Stat(); err != nil {
			f.Close()
			return
		}
		if len(files) > 0 {
			log.Printf("%s: rotation detected (inode %d -> %d), finishing the old file first", path, inodeOf(newest), inodeOf(st))
		}
		files, newest = append(files, f), st
	}

	// read sends the lines added to f and reports whether there were any.
	read := func(f *os.File) bool {
		st, err := f.Stat()
		if err != nil {
			return false
		}
		ino := inodeOf(st)
		switch {
		case cur.Inode == 0:
			cur.Inode = ino
			save()
		case ino != cur.Inode:
			cur = fileOffset{Inode: ino}
		case st.Size() < cur.Offset:
			log.Printf("%s: truncation detected (%d -> %d), restarting from offset 0", path, cur.Offset, st.Size())
			cur = fileOffset{Inode: ino}
		}
		if st.Size() == cur.Offset {
			return false
		}

		if cur.HeadLen > 0 {
			head, err := headHash(f, cur.HeadLen)
			if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
				return false
			}
			if head != cur.Head { // also when the file is now shorter than HeadLen
				log.Printf("%s: content replaced, restarting from offset 0", path)
				cur = fileOffset{Inode: ino}
			}
		}
		// Before reading, so that every position sent can be verified later.
		if n := min(st.Size(), maxHeadLen); n > cur.HeadLen {
			if head, err := headHash(f, n); err == nil {
				cur.Head, cur.HeadLen = head, n
			}
		}
		if _, err := f.Seek(cur.Offset, io.SeekStart); err != nil {
			return false
		}

		// Only complete lines advance the offset, so a trailing partial line
		// is simply re-read on the next poll.
		found := false
		var carry []byte // partial line spanning read chunks within this poll
		for {
			n, rerr := f.Read(buf)
			if n > 0 {
				data := buf[:n]
				if len(carry) > 0 {
					data = append(carry, data...)
				}
				for {
					nl := bytes.IndexByte(data, '\n')
					if nl < 0 {
						break
					}
					found = true
					cur.Offset += int64(nl) + 1
					it := item{line: append([]byte(nil), bytes.TrimSpace(data[:nl])...), path: path, pos: cur}
					for sent := false; !sent; {
						select {
						case out <- it:
							sent = true
						case <-ticker.C: // intake paused: do not miss a rotation meanwhile
							follow()
						case <-ctx.Done():
							return true
						}
					}
					data = data[nl+1:]
				}
				carry = append([]byte(nil), data...)
				if len(carry) > 8<<20 {
					log.Printf("%s: unterminated segment >8MB discarded", path)
					cur.Offset += int64(len(carry))
					carry = nil
				}
			}
			if rerr != nil {
				if rerr != io.EOF {
					log.Printf("%s: read error: %v", path, rerr)
				}
				return found
			}
		}
	}

	reopened := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		follow()
		if len(files) == 0 {
			continue
		}
		found := read(files[0])
		if ctx.Err() != nil {
			return
		}
		// nginx writes to the renamed file until USR1 makes its workers reopen:
		// leave it when a newer file has lines and a poll one interval later finds none here.
		if reopened && !found {
			files[0].Close()
			files = files[1:]
		}
		reopened = slices.ContainsFunc(files[1:], func(f *os.File) bool {
			st, err := f.Stat()
			return err == nil && st.Size() > 0
		})
		if reopened {
			ticker.Reset(cfg.WatchInterval)
		}
	}
}

func inodeOf(fi os.FileInfo) uint64 {
	return fi.Sys().(*syscall.Stat_t).Ino
}

// ------------------------------------------------------------- geoip glue ---

// geoResolver resolves country codes offline via a MaxMind .mmdb file.
type geoResolver struct {
	r atomic.Pointer[mmdb.Reader] // nil until a database is loaded
}

// newGeoResolver loads the database at path, downloading it first if it is
// missing: in the background if asked to, rows have no country until then.
func newGeoResolver(path, url string, background bool) *geoResolver {
	g := &geoResolver{}
	if path == "" {
		log.Print("GEOIP_DB not set: country column will be empty")
		return g
	}
	if _, err := os.Stat(path); os.IsNotExist(err) && url != "" {
		download := func() {
			log.Printf("GeoIP database %s missing, downloading %s", path, url)
			if err := downloadMMDB(path, url); err != nil {
				log.Printf("WARNING: GeoIP download failed: %v", err)
			}
			g.load(path)
		}
		if background {
			go download()
		} else {
			download()
		}
		return g
	}
	g.load(path)
	return g
}

func (g *geoResolver) load(path string) {
	r, err := mmdb.Open(path)
	if err != nil {
		log.Printf("WARNING: cannot load GeoIP database %s: %v — country column will be empty", path, err)
		return
	}
	log.Printf("GeoIP database loaded: %s (%s)", path, r.DatabaseType())
	g.r.Store(r)
}

// downloadMMDB fetches url, checks it parses as an .mmdb and atomically
// writes it to path.
func downloadMMDB(path, url string) error {
	client := &http.Client{Timeout: 2 * time.Minute}
	resp, err := client.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	buf, err := io.ReadAll(io.LimitReader(resp.Body, 512<<20))
	if err != nil {
		return err
	}
	if _, err := mmdb.Parse(buf); err != nil {
		return fmt.Errorf("downloaded file is not a valid .mmdb: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, buf, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// countryOf returns the ISO country code of the already-resolved client IP
// (Row.ClientIP), or "" when unknown or not public.
func (g *geoResolver) countryOf(clientIP string) string {
	r := g.r.Load()
	if r == nil {
		return ""
	}
	ip, err := netip.ParseAddr(clientIP)
	if err != nil || !nginxlog.IsPublic(ip) {
		return ""
	}
	cc, _ := r.LookupCountry(ip)
	return cc
}
