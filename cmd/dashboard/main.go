// dashboard is a terminal-UI analytics dashboard over the nginx.logs
// ClickHouse table collected by cmd/collector.
//
// Controls:  1-8 tabs · ←/→ period · r refresh · p pause · q quit
package main

import (
	"fmt"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"nginxloganalytics/internal/chclient"
)

// ---------------------------------------------------------------- terminal --

const (
	tiocgets   = 0x5401
	tiocsets   = 0x5402
	tiocgwinsz = 0x5413
)

type termios struct {
	Iflag  uint32
	Oflag  uint32
	Cflag  uint32
	Lflag  uint32
	Line   uint8
	Cc     [32]uint8
	Ispeed uint32
	Ospeed uint32
}

type winsize struct {
	Rows, Cols, Xpixel, Ypixel uint16
}

func ioctl(fd uintptr, req uintptr, arg unsafe.Pointer) error {
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, req, uintptr(arg))
	if errno != 0 {
		return errno
	}
	return nil
}

type tty struct {
	fd       uintptr
	saved    termios
	hasSaved bool
	out      *os.File
}

func openTTY() (*tty, error) {
	t := &tty{fd: os.Stdin.Fd(), out: os.Stdout}
	if err := ioctl(t.fd, tiocgets, unsafe.Pointer(&t.saved)); err != nil {
		return nil, fmt.Errorf("cannot read terminal attributes: %w (need a real TTY — run interactively)", err)
	}
	t.hasSaved = true
	raw := t.saved
	// Disable canonical mode, echo and signals — read keys byte by byte.
	raw.Lflag &^= syscall.ECHO | syscall.ICANON | syscall.ISIG | syscall.IEXTEN
	raw.Iflag &^= syscall.IXON | syscall.ICRNL | syscall.BRKINT | syscall.INPCK | syscall.ISTRIP
	raw.Cc[syscall.VMIN] = 1
	raw.Cc[syscall.VTIME] = 0
	if err := ioctl(t.fd, tiocsets, unsafe.Pointer(&raw)); err != nil {
		return nil, err
	}
	return t, nil
}

func (t *tty) restore() {
	if t.hasSaved {
		_ = ioctl(t.fd, tiocsets, unsafe.Pointer(&t.saved))
	}
}

func (t *tty) size() (int, int) {
	var ws winsize
	if err := ioctl(t.fd, tiocgwinsz, unsafe.Pointer(&ws)); err != nil || ws.Rows == 0 {
		return 80, 24
	}
	return int(ws.Cols), int(ws.Rows)
}

const (
	ansiAltOn     = "\x1b[?1049h\x1b[?25l\x1b[2J\x1b[H"
	ansiAltOff    = "\x1b[2J\x1b[?25h\x1b[?1049l"
	ansiClearHome = "\x1b[2J\x1b[H"
)

// ------------------------------------------------------------------ model --

var periods = []struct {
	Label   string
	Query   string // ClickHouse INTERVAL expression
	Seconds int
}{
	{"1h", "1 HOUR", 3600},
	{"6h", "6 HOUR", 6 * 3600},
	{"12h", "12 HOUR", 12 * 3600},
	{"24h", "1 DAY", 24 * 3600},
	{"7d", "7 DAY", 7 * 86400},
	{"30d", "30 DAY", 30 * 86400},
}

var tabNames = []string{"Overview", "Timeline", "Top IPs", "Countries", "Hours", "Latency", "Status", "Load"}

// app holds the whole dashboard state.
type app struct {
	mu       sync.Mutex
	ch       *chclient.Client
	db       string
	table    string
	tz       string // display timezone for hour-of-day (ClickHouse tz name)
	period   int
	tab      int
	paused   bool
	lastErr  string
	connOK   bool
	updated  time.Time
	refreshN int

	data snapshot
}

func main() {
	cfg := loadDashConfig()
	ch := chclient.New(cfg.URL, cfg.Database, cfg.User, cfg.Password)

	t, err := openTTY()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer t.restore()

	a := &app{ch: ch, db: cfg.Database, table: cfg.Table, tz: cfg.TZ}
	t.out.WriteString(ansiAltOn)
	defer t.out.WriteString(ansiAltOff + "\n")

	// window size / SIGWINCH
	resize := make(chan os.Signal, 1)
	signal.Notify(resize, syscall.SIGWINCH)

	keys := make(chan []byte, 8)
	go func() {
		buf := make([]byte, 32)
		for {
			n, err := os.Stdin.Read(buf)
			if err != nil || n == 0 {
				close(keys)
				return
			}
			b := make([]byte, n)
			copy(b, buf[:n])
			keys <- b
		}
	}()

	// initial fetch
	go a.refresh(cfg)
	tick := time.NewTicker(cfg.Refresh)
	defer tick.Stop()

	forceRefresh := make(chan struct{}, 1)
	forceRefresh <- struct{}{} // first paint after fetch

	for {
		select {
		case <-forceRefresh:
			w, h := t.size()
			t.out.WriteString(ansiClearHome)
			t.out.WriteString(a.render(w, h, cfg))
		case b, ok := <-keys:
			if !ok {
				return
			}
			if quit := a.handleKeys(b, cfg, forceRefresh); quit {
				return
			}
		case <-tick.C:
			if !a.isPaused() {
				go a.refresh(cfg)
			}
			w, h := t.size()
			t.out.WriteString(ansiClearHome)
			t.out.WriteString(a.render(w, h, cfg))
		case <-resize:
			w, h := t.size()
			t.out.WriteString(ansiClearHome)
			t.out.WriteString(a.render(w, h, cfg))
		}
	}
}

// handleKeys processes a keypress; returns true to quit.
func (a *app) handleKeys(b []byte, cfg dashConfig, force chan struct{}) bool {
	s := string(b)
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case s == "q" || s == "Q" || s == "\x03" || s == "\x1b":
		if s == "\x1b" && len(b) > 1 {
			break // escape sequence (arrow keys), not bare ESC
		}
		return true
	case s == "\t" || s == "l":
		a.tab = (a.tab + 1) % len(tabNames)
	case s == "h" || s == "H":
		a.tab = (a.tab + len(tabNames) - 1) % len(tabNames)
	case len(s) == 1 && s[0] >= '1' && s[0] <= '8':
		a.tab = int(s[0] - '1')
		if a.tab >= len(tabNames) {
			a.tab = len(tabNames) - 1
		}
	case strings.Contains(s, "\x1b[C"): // right
		a.period = (a.period + 1) % len(periods)
		go a.refresh(cfg)
	case strings.Contains(s, "\x1b[D"): // left
		a.period = (a.period + len(periods) - 1) % len(periods)
		go a.refresh(cfg)
	case s == "r" || s == "R":
		go a.refresh(cfg)
	case s == "p" || s == "P":
		a.paused = !a.paused
	}
	select {
	case force <- struct{}{}:
	default:
	}
	return false
}

func (a *app) isPaused() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.paused
}

// ----------------------------------------------------------------- config --

type dashConfig struct {
	URL, Database, User, Password, Table, TZ string
	Refresh                                  time.Duration
}

func loadDashConfig() dashConfig {
	return dashConfig{
		URL:      getenv("CLICKHOUSE_URL", "http://clickhouse:8123"),
		Database: getenv("CLICKHOUSE_DATABASE", "nginx"),
		User:     getenv("CLICKHOUSE_USER", "default"),
		Password: getenv("CLICKHOUSE_PASSWORD", ""),
		Table:    getenv("CLICKHOUSE_TABLE", "logs"),
		TZ:       getenv("DASH_TZ", "UTC"),
		Refresh:  getDurEnv("REFRESH_INTERVAL", 5*time.Second),
	}
}

func getenv(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func getDurEnv(k string, def time.Duration) time.Duration {
	v := os.Getenv(k)
	if v == "" {
		return def
	}
	if d, err := time.ParseDuration(v); err == nil && d > 0 {
		return d
	}
	return def
}
