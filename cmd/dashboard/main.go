// dashboard is a terminal-UI analytics dashboard over the nginx.logs
// ClickHouse table collected by cmd/collector.
//
// One continuous page of panels. Controls: ↑/↓ j/k wheel scroll · PgUp/PgDn
// space page · g/G top/end · ←/→ 1-7 time range · f traffic · / path · s status ·
// r refresh · p pause · q quit
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
	_ "time/tzdata" // the runtime image has no zoneinfo; validates DASH_TZ
	"unicode/utf8"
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
	fd    uintptr
	saved termios
	out   *os.File
}

func openTTY() (*tty, error) {
	t := &tty{fd: os.Stdin.Fd(), out: os.Stdout}
	if err := ioctl(t.fd, tiocgets, unsafe.Pointer(&t.saved)); err != nil {
		return nil, fmt.Errorf("cannot read terminal attributes: %w (need a real TTY — run interactively)", err)
	}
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
	_ = ioctl(t.fd, tiocsets, unsafe.Pointer(&t.saved))
}

func (t *tty) size() (int, int) {
	var ws winsize
	if err := ioctl(t.fd, tiocgwinsz, unsafe.Pointer(&ws)); err != nil || ws.Rows == 0 {
		return 80, 24
	}
	return int(ws.Cols), int(ws.Rows)
}

const (
	// ?1000h+?1006h: SGR mouse reporting so the wheel scrolls the page
	ansiAltOn  = "\x1b[?1049h\x1b[?25l\x1b[?1000h\x1b[?1006h\x1b[2J\x1b[H"
	ansiAltOff = "\x1b[?1006l\x1b[?1000l\x1b[2J\x1b[?25h\x1b[?1049l"
	// Repaints overwrite the old frame: clearing the screen first flickers.
	// ?2026: the terminal shows the frame at once; ignored where unsupported.
	ansiFrameOn  = "\x1b[?2026h\x1b[H"
	ansiFrameOff = "\x1b[?2026l"
)

// ------------------------------------------------------------------ model --

var periods = []struct {
	Label   string
	Query   string // ClickHouse INTERVAL expression
	Seconds int
	Bucket  int           // timeline bucket seconds (~100-170 bars)
	Row     int           // date histogram row seconds; day means a calendar day
	Every   time.Duration // automatic refresh at most this often; 0: every tick
}{
	{"15m", "15 MINUTE", 900, 10, 60, 0},
	{"1h", "1 HOUR", 3600, 30, 300, 0},
	{"6h", "6 HOUR", 6 * 3600, 180, 1800, 0},
	{"12h", "12 HOUR", 12 * 3600, 300, 3600, 0},
	{"24h", "1 DAY", 24 * 3600, 600, 3600, 0},
	{"7d", "7 DAY", 7 * day, 3600, day, time.Minute},
	{"30d", "30 DAY", 30 * day, 6 * 3600, day, 5 * time.Minute},
}

const defaultPeriod = 1 // 1h

// app holds the whole dashboard state.
type app struct {
	mu      sync.Mutex
	ch      *chclient.Client
	db      string
	table   string
	tz      string             // display timezone (ClickHouse tz name)
	view    view               // selected; a.data.view is what the data shows
	prompt  string             // key that opened the filter prompt, "/" or "s"; "" when closed
	draft   string             // text typed in the prompt
	scroll  int                // first page line shown
	viewH   int                // page lines visible in the last render
	cancel  context.CancelFunc // stops the running fetch; nil when there is none
	started time.Time          // of the latest fetch
	redraw  chan struct{}
	paused  bool
	lastErr string
	connOK  bool
	updated time.Time

	data snapshot
}

func main() {
	cfg := loadDashConfig()
	if _, err := time.LoadLocation(cfg.TZ); err != nil { // would fail every refresh in ClickHouse
		fmt.Fprintln(os.Stderr, "DASH_TZ:", err)
		os.Exit(1)
	}
	ch := chclient.New(cfg.URL, cfg.Database, cfg.User, cfg.Password)

	t, err := openTTY()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer t.restore()

	forceRefresh := make(chan struct{}, 1)
	a := &app{ch: ch, db: cfg.Database, table: cfg.Table, tz: cfg.TZ, view: view{period: defaultPeriod}, redraw: forceRefresh}
	t.out.WriteString(ansiAltOn)
	defer t.out.WriteString(ansiAltOff + "\n")

	// window size / SIGWINCH
	resize := make(chan os.Signal, 1)
	signal.Notify(resize, syscall.SIGWINCH)

	input := make(chan []byte)
	go func() {
		defer close(input)
		for {
			buf := make([]byte, 1024)
			n, err := os.Stdin.Read(buf)
			if err != nil || n == 0 {
				return
			}
			input <- buf[:n]
		}
	}()
	keys := make(chan string, 64)
	go readKeys(input, keys)

	// initial fetch
	go a.refresh(cfg)
	tick := time.NewTicker(cfg.Refresh)
	defer tick.Stop()

	paint := func() {
		w, h := t.size()
		t.out.WriteString(ansiFrameOn + a.render(w, h, cfg) + ansiFrameOff)
	}
	forceRefresh <- struct{}{} // first paint; refresh() repaints again when data lands

	for {
		select {
		case <-forceRefresh:
			paint()
		case k, ok := <-keys:
			if !ok {
				return
			}
			if quit := a.handleKey(k, cfg, forceRefresh); quit {
				return
			}
		case <-tick.C:
			if a.refreshDue() {
				go a.refresh(cfg)
			}
			paint()
		case <-resize:
			paint()
		}
	}
}

// escWait is how long an Esc byte may be the start of a sequence; after that it
// is the Esc key.
const escWait = 50 * time.Millisecond

// readKeys sends the keys in input to keys until input is closed.
func readKeys(input <-chan []byte, keys chan<- string) {
	defer close(keys)
	var rest []byte
	for {
		var timeout <-chan time.Time
		if string(rest) == "\x1b" {
			timeout = time.After(escWait)
		}
		select {
		case b, ok := <-input:
			if !ok {
				return
			}
			var ks []string
			ks, rest = splitKeys(append(rest, b...))
			for _, k := range ks {
				keys <- k
			}
		case <-timeout:
			keys <- "\x1b"
			rest = nil
		}
	}
}

// splitKeys cuts terminal input into single keys: one read can hold several
// (key repeat, fast wheel). An escape sequence cut off by the end of the read
// is returned as rest, to be prepended to the next one.
func splitKeys(b []byte) (keys []string, rest []byte) {
	for len(b) > 0 {
		n := 1
		if b[0] == 0x1b {
			if len(b) == 1 { // the Esc key, or a sequence of which the rest is still to come
				return keys, []byte{0x1b}
			}
			switch b[1] { // anything else is a key pressed after Esc
			case '[': // CSI: parameters, then a final byte in @..~
				for n = 2; n < len(b) && (b[n] < 0x40 || b[n] > 0x7e); n++ {
				}
				n++
			case 'O': // SS3: one more byte
				n = 3
			}
		}
		if n > len(b) {
			return keys, append([]byte(nil), b...)
		}
		keys = append(keys, string(b[:n]))
		b = b[n:]
	}
	return keys, nil
}

// handleKey processes one keypress; returns true to quit.
func (a *app) handleKey(s string, cfg dashConfig, force chan struct{}) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	old := a.view
	switch {
	case a.prompt != "" && s != "\x03" && !strings.HasPrefix(s, "\x1b[<"): // Ctrl-C and the wheel keep working
		if a.editPrompt(s); a.view != old {
			go a.refresh(cfg)
		}
	case s == "q" || s == "Q" || s == "\x03":
		return true
	case strings.HasPrefix(s, "\x1b[<"): // SGR mouse: button 64 wheel up, 65 wheel down
		a.scroll += 3 * (strings.Count(s, "\x1b[<65;") - strings.Count(s, "\x1b[<64;"))
	case s == "/" || s == "s" || s == "S":
		a.prompt, a.draft = strings.ToLower(s), ""
	case s == "j" || s == "\x1b[B" || s == "\x1bOB":
		a.scroll++
	case s == "k" || s == "\x1b[A" || s == "\x1bOA":
		a.scroll--
	case s == " " || s == "\x1b[6~" || s == "\x06":
		a.scroll += max(a.viewH-2, 1)
	case s == "b" || s == "\x1b[5~" || s == "\x02":
		a.scroll -= max(a.viewH-2, 1)
	case s == "g" || s == "\x1b[H" || s == "\x1b[1~":
		a.scroll = 0
	case s == "G" || s == "\x1b[F" || s == "\x1b[4~":
		a.scroll = 1 << 30 // clamped by render
	case len(s) == 1 && s[0] >= '1' && int(s[0]-'1') < len(periods):
		a.view.period = int(s[0] - '1')
		go a.refresh(cfg)
	case strings.Contains(s, "\x1b[C"): // right
		a.view.period = (a.view.period + 1) % len(periods)
		go a.refresh(cfg)
	case strings.Contains(s, "\x1b[D"): // left
		a.view.period = (a.view.period + len(periods) - 1) % len(periods)
		go a.refresh(cfg)
	case s == "f" || s == "F":
		a.view.traffic = (a.view.traffic + 1) % len(traffics)
		go a.refresh(cfg)
	case s == "r" || s == "R":
		go a.refresh(cfg)
	case s == "p" || s == "P":
		a.paused = !a.paused
	}
	if a.view != old && a.cancel != nil {
		a.cancel() // its refresh starts over with the new view
	}
	select {
	case force <- struct{}{}:
	default:
	}
	return false
}

// editPrompt processes a key typed in the filter prompt. Enter applies the
// draft, so an empty one removes the filter.
func (a *app) editPrompt(s string) {
	switch {
	case s == "\r" || s == "\n":
		if a.prompt == "/" {
			a.view.path = a.draft
		} else {
			a.view.status = a.draft
		}
		a.prompt = ""
	case s == "\x1b":
		a.prompt = ""
	case s == "\x7f" || s == "\b":
		_, n := utf8.DecodeLastRuneInString(a.draft)
		a.draft = a.draft[:len(a.draft)-n]
	case len(s) != 1 || s[0] < ' ': // arrows and other control keys
	case a.prompt == "/" || s[0] >= '0' && s[0] <= '9' && len(a.draft) < 3:
		a.draft += s
	}
}

// refreshDue reports whether a tick should refresh. Rounding absorbs the
// ticker's jitter.
func (a *app) refreshDue() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return !a.paused && (!a.connOK || time.Since(a.started).Round(time.Second) >= periods[a.view.period].Every)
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
