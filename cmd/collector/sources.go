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
	"net"
	"net/http"
	"net/netip"
	"os"
	"sync"
	"syscall"
	"time"

	"nginxloganalytics/internal/mmdb"
	"nginxloganalytics/internal/nginxlog"
)

// ------------------------------------------------------------------- UDP ----

// udpSource reads nginx syslog-style packets. One access_log event per packet
// is the normal case, but we still split on newlines to be safe.
func udpSource(ctx context.Context, listen string, out chan<- []byte, stats *Stats) {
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
			case out <- append([]byte(nil), line...):
			case <-ctx.Done():
				return
			}
		}
	}
}

// ------------------------------------------------------------------- file ---

// fileOffset is the persisted watcher state for one log file.
type fileOffset struct {
	Offset int64  `json:"offset"`
	Inode  uint64 `json:"inode"`
	Size   int64  `json:"size"`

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

func saveOffset(path string, st fileOffset, offsetsPath string) {
	offsetsMu.Lock()
	defer offsetsMu.Unlock()
	m := loadOffsets(offsetsPath)
	m[path] = st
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

// fileSource tails one log file, tolerating both rotation styles:
//
//	copytruncate: size shrinks below our offset, or the first bytes of the
//	      file changed -> restart from 0
//	create/rename (logrotate default): the inode at `path` changes
//	      -> restart from 0 and keep tailing the new file
//
// In both cases lines written between the last poll and the rotation can be
// missed (a sub-WATCH_INTERVAL window). Poll frequently and/or prefer
// copytruncate; trade-offs are in the README.
func fileSource(ctx context.Context, path string, cfg Config, out chan<- []byte, stats *Stats) {
	saved := loadOffsets(cfg.OffsetsFile)[path]

	var cur fileOffset
	if saved.Offset > 0 || saved.Inode != 0 {
		cur = saved
	} else if cfg.StartFromBegin {
		cur = fileOffset{Offset: 0}
	} else if st, err := os.Stat(path); err == nil {
		// First sight of this file in real-time mode: start at EOF.
		cur = fileOffset{Offset: st.Size(), Inode: inodeOf(st), Size: st.Size()}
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
	saveTicker := time.NewTicker(10 * time.Second)
	defer saveTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			saveOffset(path, cur, cfg.OffsetsFile)
			return
		case <-saveTicker.C:
			saveOffset(path, cur, cfg.OffsetsFile)
		case <-ticker.C:
		}

		st, err := os.Stat(path)
		if err != nil {
			readable(err) // possibly rotated away and not recreated yet
			continue
		}
		ino := inodeOf(st)
		switch {
		case cur.Inode != 0 && ino != cur.Inode:
			log.Printf("%s: rotation detected (inode %d -> %d), restarting from offset 0", path, cur.Inode, ino)
			cur = fileOffset{Offset: 0, Inode: ino, Size: st.Size()}
		case st.Size() < cur.Offset:
			log.Printf("%s: truncation detected (%d -> %d), restarting from offset 0", path, cur.Offset, st.Size())
			cur = fileOffset{Offset: 0, Inode: ino, Size: st.Size()}
		case st.Size() == cur.Offset:
			continue
		}

		f, err := os.Open(path)
		if !readable(err) {
			continue
		}
		if cur.HeadLen > 0 {
			head, err := headHash(f, cur.HeadLen)
			if err != nil { // shrank since the Stat: the next poll sees it
				f.Close()
				continue
			}
			if head != cur.Head {
				log.Printf("%s: content replaced, restarting from offset 0", path)
				cur = fileOffset{Offset: 0, Inode: ino, Size: st.Size()}
			}
		}
		if _, err := f.Seek(cur.Offset, io.SeekStart); err != nil {
			f.Close()
			continue
		}

		// Only complete lines advance the offset, so a trailing partial line
		// is simply re-read on the next poll.
		var processed int64
		var carry []byte // partial line spanning read chunks within this poll
	readLoop:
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
					if line := bytes.TrimSpace(data[:nl]); len(line) > 0 {
						select {
						case out <- append([]byte(nil), line...):
						case <-ctx.Done():
							f.Close()
							cur.Offset += processed
							cur.Inode = ino
							saveOffset(path, cur, cfg.OffsetsFile)
							return
						}
					}
					processed += int64(nl) + 1
					data = data[nl+1:]
				}
				carry = append([]byte(nil), data...)
				if len(carry) > 8<<20 {
					log.Printf("%s: unterminated segment >8MB discarded", path)
					processed += int64(len(carry))
					carry = nil
				}
			}
			if rerr != nil {
				if rerr != io.EOF {
					log.Printf("%s: read error: %v", path, rerr)
				}
				break readLoop
			}
		}

		// No clamp to st.Size(): the file may have grown since the Stat.
		cur.Offset += processed
		if n := min(cur.Offset, maxHeadLen); n > cur.HeadLen {
			if head, err := headHash(f, n); err == nil {
				cur.Head, cur.HeadLen = head, n
			}
		}
		f.Close()
		cur.Inode = ino
		cur.Size = st.Size()
	}
}

func inodeOf(fi os.FileInfo) uint64 {
	return fi.Sys().(*syscall.Stat_t).Ino
}

// ------------------------------------------------------------- geoip glue ---

// geoResolver resolves country codes offline via a MaxMind .mmdb file.
type geoResolver struct {
	r *mmdb.Reader
}

func newGeoResolver(path, url string) *geoResolver {
	if path == "" {
		log.Print("GEOIP_DB not set: country column will be empty")
		return &geoResolver{}
	}
	if _, err := os.Stat(path); os.IsNotExist(err) && url != "" {
		log.Printf("GeoIP database %s missing, downloading %s", path, url)
		if err := downloadMMDB(path, url); err != nil {
			log.Printf("WARNING: GeoIP download failed: %v", err)
		}
	}
	r, err := mmdb.Open(path)
	if err != nil {
		log.Printf("WARNING: cannot load GeoIP database %s: %v — country column will be empty", path, err)
		return &geoResolver{}
	}
	log.Printf("GeoIP database loaded: %s (%s)", path, r.DatabaseType())
	return &geoResolver{r: r}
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
	if g == nil || g.r == nil {
		return ""
	}
	ip, err := netip.ParseAddr(clientIP)
	if err != nil || !nginxlog.IsPublic(ip) {
		return ""
	}
	cc, _ := g.r.LookupCountry(ip)
	return cc
}
