package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"nginxloganalytics/internal/chclient"
)

// fullSnapshot has data in every panel.
func fullSnapshot() snapshot {
	d := snapshot{view: view{period: defaultPeriod}}
	d.overview = overview{Requests: 1234, Visitors: 99, Countries: 5, Bytes: 123456789, AvgRPS: 3.2, P95RT: 0.5,
		Errors5xx: 54, Errors4xx: 80, Status2xx: 1000, Status3xx: 100, Human: 900, UpstreamReq: 600, AvgUpstream: 0.2}
	d.prev = overview{Requests: 1000, Visitors: 120, Bytes: 1, P95RT: 0.1, Errors5xx: 1, Human: 1000}
	for i := 0; i < 121; i++ {
		d.timeline = append(d.timeline, bucket{T: 1765188000 + int64(i)*30, Requests: uint64(i), Visitors: 5, Errors: uint64(i / 10), Bytes: 4096, Received: 900, Gateway: uint64(i % 3),
			Human: 3, P95: 0.2, UpP95: 0.1, ConnP95: 0.002})
		for l := range d.latHeat {
			d.latHeat[l] = append(d.latHeat[l], uint64(i*l))
		}
	}
	d.timeline[115].Errors = 100
	d.traffic = analyzeTraffic(d.timeline, d.timeline[120].T)
	for i := range d.week {
		for h := range d.week[i] {
			d.week[i][h] = uint64(i * h * 1000)
		}
	}
	for i := 0; i < 15; i++ {
		d.dates = append(d.dates, dateRow{Label: "Mon Dec 08", Requests: 1234567, Visitors: 1234, Err4xx: 1000, Err5xx: 10, Partial: i == 0})
		d.topIPs = append(d.topIPs, ipRow{IP: "2001:4860:4860:1111:2222:3333:4444:8888", Country: "US", Requests: uint64(100 - i), Paths: 10, AvgRT: 0.05, ErrPct: 2})
		d.countries = append(d.countries, countryRow{Country: "GS", Requests: uint64(200 - i), Visitors: 30, Bytes: 5000, P95RT: 0.05, ErrPct: 3})
		d.costPaths = append(d.costPaths, pathRow{Path: "/slow/" + strings.Repeat("long", 40), Requests: 10, Total: 150, P95RT: 1.5, MaxRT: 3})
	}
	d.errPaths, d.errIPs = d.costPaths, d.topIPs
	d.scanners = []scanRow{{IP: "6.6.6.6", Sample: "/.env", Requests: 90, Paths: 80, ErrPct: 100}}
	d.latency = latencyStats{P50: 0.1, P90: 0.2, P95: 0.3, P99: 0.4, Avg: 0.1, Max: 2, UP50: 0.05, UP90: 0.1, UP99: 0.2, UCAvg: 0.01}
	kv := []kvRow{{"a rather long label that must be cut somewhere", 900}, {"", 30}, {"x", 1}}
	d.devices, d.oses, d.browsers, d.agents, d.cacheDist, d.methods = kv, kv, kv, kv, kv, kv
	d.talkers, d.protocols, d.referrers, d.topPaths, d.heavyPaths, d.busiest = kv, kv, kv, kv, kv, kv
	groups := []groupRow{{"2001:4860:4860:1111:2222:3333:4444:8888", 123456789, 1234567, 1 << 40, 12.5, 100, 99.9}, {Key: "", Requests: 1}}
	d.hosts, d.edges, d.networks = groups, groups, groups
	d.peakOut, d.peakIn, d.newestAge, d.storeDelay = 1<<30, 1<<20, 3.2, 1.5
	d.statuses = []kvRow{{"200", 900}, {"404", 60}, {"500", 30}, {"0", 1}}
	return d
}

// TestPageRender renders the scrollable page with empty and populated data at
// several terminal sizes and scroll offsets; any panic or overflow shows up here.
func TestPageRender(t *testing.T) {
	cfg := dashConfig{Database: "nginx", Table: "logs"}
	for _, data := range []snapshot{{}, fullSnapshot()} {
		for _, size := range [][2]int{{80, 24}, {120, 40}, {40, 12}, {200, 60}} {
			for _, scroll := range []int{0, 15, 60, 1 << 30} {
				a := &app{db: "nginx", table: "logs", tz: "UTC", connOK: true, updated: time.Now(), view: data.view, data: data, scroll: scroll}
				out := a.render(size[0], size[1], cfg)
				if strings.Contains(out, "NaN") || strings.Contains(out, "%!") {
					t.Fatalf("bad number or format in output")
				}
				lines := strings.Split(out, "\r\n")
				// exactly one screen; a longer page scrolls instead of overflowing
				if len(lines) != size[1] {
					t.Fatalf("size %v scroll %d: %d lines, want %d", size, scroll, len(lines), size[1])
				}
				for _, l := range lines {
					if visibleLen(l) > size[0] {
						t.Fatalf("size %v: line exceeds width: %q", size, l)
					}
					// frames overwrite each other: a short line must erase the old rest,
					// a full one would erase its own last character
					if strings.HasSuffix(l, "\x1b[K") != (visibleLen(l) < size[0]) {
						t.Fatalf("size %v: wrong erase at the end of line: %q", size, l)
					}
				}
				if a.scroll < 0 || a.scroll > len(a.page(size[0])) {
					t.Fatalf("scroll %d not clamped: %d", scroll, a.scroll)
				}
			}
		}
	}
	// render cuts long lines, so check that charts and tables fit on their own
	a := &app{tz: "UTC", data: fullSnapshot()}
	for _, l := range a.page(120) {
		if visibleLen(l) > 120 {
			t.Errorf("%d columns at width 120: %s", visibleLen(l), l)
		}
	}
}

func TestFillBuckets(t *testing.T) {
	out := fillBuckets([]bucket{{T: 6000, Requests: 5}, {T: 6120, Requests: 7}}, 6250, 60, 5)
	want := []uint64{0, 5, 0, 7, 0, 0} // 5940 ... 6240
	if len(out) != len(want) || out[0].T != 5940 || out[5].T != 6240 {
		t.Fatalf("bad range: %+v", out)
	}
	for i, b := range out {
		if b.Requests != want[i] {
			t.Fatalf("bucket %d = %d, want %d", i, b.Requests, want[i])
		}
	}
}

func TestDateRows(t *testing.T) {
	tehran, err := time.LoadLocation("Asia/Tehran") // UTC+03:30
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 8, 1, 10, 0, 0, tehran)

	days := dateRows(map[string]dateRow{"2026-12-08": {Requests: 3}, "2026-12-01": {Requests: 9}}, now, 7*day, day)
	if len(days) != 8 || days[0].Requests != 9 || days[0].Label != "Tue Dec 01" || days[7].Requests != 3 || days[7].Label != "Tue Dec 08" {
		t.Fatalf("days: %+v", days)
	}
	if !days[0].Partial || days[3].Partial || !days[7].Partial {
		t.Fatalf("partial flags: %+v", days)
	}

	hour := time.Date(2026, 12, 8, 1, 0, 0, 0, tehran).Unix()
	hours := dateRows(map[string]dateRow{strconv.FormatInt(hour, 10): {Requests: 4}}, now, 12*3600, 3600)
	if len(hours) != 13 || hours[12].Requests != 4 || hours[12].Label != "Tue 01:00" || hours[0].Label != "Mon 13:00" {
		t.Fatalf("hours: %+v", hours)
	}
}

func TestStackBar(t *testing.T) {
	plain := func(s string) string {
		for _, c := range []string{cAccent, cWarn, cCrit, cReset, bgOf(cAccent), bgOf(cWarn), bgOf(cCrit)} {
			s = strings.ReplaceAll(s, c, "")
		}
		return s
	}
	for _, tc := range []struct {
		segs []segment
		maxV uint64
		want string
	}{
		{[]segment{{50, cAccent}}, 100, "██  "},
		{[]segment{{25, cAccent}, {75, cCrit}}, 100, "████"},
		{[]segment{{1, cAccent}}, 1000000, "▏   "}, // never invisible
		{[]segment{{0, cAccent}}, 100, "    "},
		{[]segment{{5, cAccent}}, 0, "    "},
		{[]segment{{45, cAccent}, {55, cCrit}}, 100, "█▊██"}, // boundary inside a cell
	} {
		if got := plain(stackBar(tc.segs, tc.maxV, 4)); got != tc.want {
			t.Errorf("stackBar(%v, %d) = %q, want %q", tc.segs, tc.maxV, got, tc.want)
		}
	}
	if got := stackBar([]segment{{45, cAccent}, {55, cCrit}}, 100, 4); !strings.Contains(got, cAccent+bgOf(cCrit)+"▊") {
		t.Errorf("mixed cell must carry both colors: %q", got)
	}
}

func TestVchartShowsSmallValues(t *testing.T) {
	out := vchart("T", []uint64{1, 0, 100000}, []string{"a", "b", "c"}, nil, -1, 40, 2, cAccent, comma)
	if bottom := out[2]; strings.Count(bottom, "▁") == 0 || !strings.Contains(bottom, "█") {
		t.Fatalf("bottom row: %q", bottom)
	}
}

func TestVchartMarksAndForecast(t *testing.T) {
	plain := strings.NewReplacer(cBold, "", cReset, "", cGray, "", cCrit, "")
	for _, n := range []int{4, 20, 500} { // wide bars, stretched, resampled
		vals, labels, marks := make([]uint64, n), make([]string, n), make([]string, n)
		vals[n/2], marks[n/2] = 10, markSpike
		for _, next := range []float64{20, 0.4, 0, -1} {
			out := vchart("T", vals, labels, marks, next, 50, 2, cCrit, comma)
			for i := range out {
				out[i] = plain.Replace(out[i])
			}
			mark, bottom, axis := []rune(out[1]), []rune(out[3]), out[5]
			at := slices.Index(mark, '▲')
			if at < 0 || bottom[at] == ' ' || strings.Count(out[1], "▲") != 1 {
				t.Errorf("n=%d next=%v: mark not above its bar:\n%s", n, next, strings.Join(out, "\n"))
			}
			if got := string(bottom[len(bottom)-nextW:]); (next > 0) != (strings.TrimSpace(got) != "") {
				t.Errorf("n=%d next=%v: forecast bar %q", n, next, got)
			}
			if strings.HasSuffix(axis, "next") != (next >= 0) {
				t.Errorf("n=%d next=%v: axis %q", n, next, axis)
			}
			for _, l := range out[1:] {
				if visibleLen(l) > 50 {
					t.Errorf("n=%d: %d columns wide", n, visibleLen(l))
				}
			}
		}
	}
}

func TestDelta(t *testing.T) {
	for _, tc := range []struct {
		now, prev       float64
		upIsBad, points bool
		want            string
	}{
		{150, 100, false, false, cGray + "▲50.0%" + cReset},
		{150, 100, true, false, cCrit + "▲50.0%" + cReset},
		{50, 100, true, false, cGray + "▼50.0%" + cReset},
		{5, 0, false, false, ""}, // nothing to compare with
		{7.5, 5, true, true, cCrit + "▲2.5pt" + cReset},
	} {
		if got := delta(tc.now, tc.prev, tc.upIsBad, tc.points); got != tc.want {
			t.Errorf("delta(%v, %v) = %q, want %q", tc.now, tc.prev, got, tc.want)
		}
	}
}

func TestNetworkLabels(t *testing.T) {
	for _, tc := range [][2]string{
		{bitRate(125_000_000, 1), "1.00 Gbit/s"},
		{bitRate(125_000, 1), "1.00 Mbit/s"},
		{bitRate(7500, 60), "1.0 kbit/s"},
		{statusName("404"), "404 Not Found"},
		{statusName("499"), "499 Client Closed Request"},
		{statusName("599"), "599"},
		{cacheHitRate([]kvRow{{"not cached", 1000}, {"HIT", 70}, {"STALE", 5}, {"MISS", 25}}), "  " + cGray + "(hit rate 75.0%)"},
		{cacheHitRate([]kvRow{{"not cached", 1000}}), ""}, // no cache configured
	} {
		if tc[0] != tc[1] {
			t.Errorf("got %q, want %q", tc[0], tc[1])
		}
	}
}

func TestCountryLabel(t *testing.T) {
	for cc, want := range map[string]string{"DE": "DE Germany", "IR": "IR Iran", "XK": "XK Kosovo", "": "unknown", "ZZ": "ZZ"} {
		if got := countryLabel(cc); got != want {
			t.Errorf("countryLabel(%q) = %q, want %q", cc, got, want)
		}
	}
}

func TestTrafficKeyCyclesFilter(t *testing.T) {
	a := &app{cancel: func() {}}
	for _, want := range []int{1, 2, 0} {
		if a.handleKey("f", dashConfig{}, make(chan struct{}, 1)); a.view.traffic != want {
			t.Fatalf("traffic = %d, want %d", a.view.traffic, want)
		}
	}
}

func TestFilterPrompt(t *testing.T) {
	a := &app{cancel: func() {}, tz: "UTC"}
	for _, tc := range []struct {
		keys         string // one byte each
		path, status string
	}{
		{"/Apq\x7fi/é\x7f\r", "Api/", ""}, // letters are text, not commands
		{"s504\r", "Api/", "504"},
		{"s404\x1b", "Api/", "504"}, // cancelled
		{"s5xx\r", "Api/", "5"},
		{"s50412\r", "Api/", "504"},
		{"/\x7f\r", "", "504"}, // empty removes
		{"s\r", "", ""},
	} {
		for i := range len(tc.keys) {
			if a.handleKey(tc.keys[i:i+1], dashConfig{}, make(chan struct{}, 1)) {
				t.Fatalf("%q quit", tc.keys)
			}
		}
		if a.view != (view{path: tc.path, status: tc.status}) || a.prompt != "" {
			t.Errorf("%q: view %+v, prompt %q", tc.keys, a.view, a.prompt)
		}
	}
	a.handleKey("/", dashConfig{}, make(chan struct{}, 1))
	a.draft, a.view.path, a.view.status = strings.Repeat("x", 300)+"end", "a\x1b[2Jb", "5"
	lines := strings.Split(a.render(40, 12, dashConfig{}), "\r\n")
	if out := strings.Join(lines, "\n"); len(lines) != 12 || !strings.Contains(lines[11], "xend") ||
		!strings.Contains(out, "5xx") || !strings.Contains(out, "a[2Jb") {
		t.Errorf("screen: %q", lines)
	}
	if !a.handleKey("\x03", dashConfig{}, make(chan struct{}, 1)) {
		t.Error("Ctrl-C must quit from the prompt")
	}
}

func TestReadKeysSendsLoneEsc(t *testing.T) {
	input, keys := make(chan []byte), make(chan string, 8)
	go readKeys(input, keys)
	input <- []byte("\x1b")
	if k := <-keys; k != "\x1b" {
		t.Errorf("got %q", k)
	}
	input <- []byte("\x1b[")
	input <- []byte("B")
	if k := <-keys; k != "\x1b[B" {
		t.Errorf("got %q", k)
	}
	close(input)
	if _, ok := <-keys; ok {
		t.Error("keys not closed")
	}
}

func TestTruncateANSIClosesColor(t *testing.T) {
	if got := truncateANSI(cCrit+"abcdef"+cReset, 3); got != cCrit+"abc"+cReset {
		t.Fatalf("got %q", got)
	}
	if got := truncateANSI("abcdef", 3); got != "abc" {
		t.Fatalf("got %q", got)
	}
}

func TestSplitKeys(t *testing.T) {
	for _, tc := range []struct {
		in   string
		keys []string
		rest string
	}{
		{"jj", []string{"j", "j"}, ""},
		{"\x1b[B\x1b[6~\x1bOAq", []string{"\x1b[B", "\x1b[6~", "\x1bOA", "q"}, ""},
		{"\x1b[<65;10;20M\x1b[<65;1", []string{"\x1b[<65;10;20M"}, "\x1b[<65;1"},
		{"j\x1b", []string{"j"}, "\x1b"},               // Esc, or a sequence cut after its first byte
		{"\x1bq", []string{"\x1b", "q"}, ""},           // Esc, then q
		{"\x1b\x1b[B", []string{"\x1b", "\x1b[B"}, ""}, // Esc, then an arrow
	} {
		keys, rest := splitKeys([]byte(tc.in))
		if !slices.Equal(keys, tc.keys) || string(rest) != tc.rest {
			t.Errorf("splitKeys(%q) = %q, %q", tc.in, keys, rest)
		}
	}
	if (&app{}).handleKey("\x1b", dashConfig{}, make(chan struct{}, 1)) {
		t.Error("Esc must not quit")
	}
}

func TestWeekDays(t *testing.T) {
	for i, p := range periods {
		want := 7
		if p.Label == "30d" {
			want = 28
		}
		if got := weekDays(i); got != want {
			t.Errorf("weekDays(%s) = %d, want %d", p.Label, got, want)
		}
	}
}

func TestRefreshDue(t *testing.T) {
	for _, tc := range []struct {
		period int
		ago    time.Duration
		connOK bool
		paused bool
		want   bool
	}{
		{defaultPeriod, 0, true, false, true},
		{5, 55 * time.Second, true, false, false},
		{5, time.Minute - time.Millisecond, true, false, true}, // a tick can come slightly early
		{6, 4 * time.Minute, true, false, false},
		{6, 5 * time.Minute, true, false, true},
		{6, time.Second, false, false, true}, // reconnect soon
		{6, time.Hour, true, true, false},
	} {
		a := &app{view: view{period: tc.period}, started: time.Now().Add(-tc.ago), connOK: tc.connOK, paused: tc.paused}
		if got := a.refreshDue(); got != tc.want {
			t.Errorf("%+v: got %v", tc, got)
		}
	}
}

// Changing the view stops the running queries and fetches again, without an error.
func TestViewChangeCancelsFetch(t *testing.T) {
	var hang atomic.Bool
	hang.Store(true)
	started := make(chan struct{}, 100)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		if r.URL.Path != "/ping" && hang.Load() {
			started <- struct{}{}
			<-r.Context().Done()
		}
	}))
	defer srv.Close()
	redraw := make(chan struct{}, 1)
	a := &app{ch: chclient.New(srv.URL, "nginx", "", ""), db: "nginx", table: "logs", tz: "UTC", redraw: redraw}
	go a.refresh(dashConfig{})
	<-started
	hang.Store(false)
	a.handleKey("2", dashConfig{}, make(chan struct{}, 1))
	for deadline := time.After(10 * time.Second); ; {
		select {
		case <-redraw:
		case <-deadline:
			t.Fatal("no data for the new view")
		}
		a.mu.Lock()
		lastErr, done := a.lastErr, a.data.view.period == 1
		a.mu.Unlock()
		if lastErr != "" {
			t.Fatalf("error shown: %s", lastErr)
		}
		if done {
			return
		}
	}
}

// The heatmap's week is scanned once and kept, but not for another filter; the
// filter covers the week only when the heatmap is fetched with it.
func TestWeekIsReused(t *testing.T) {
	var weeks, wideFilters atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "toDayOfWeek") {
			weeks.Add(1)
			io.WriteString(w, `{"d":1,"h":2,"c":"5"}`)
		}
		if strings.Contains(string(body), " - INTERVAL 604800 SECOND") {
			wideFilters.Add(1)
		}
	}))
	defer srv.Close()
	a := &app{ch: chclient.New(srv.URL, "nginx", "", ""), db: "nginx", table: "logs", tz: "UTC", redraw: make(chan struct{}, 1)}
	for i, tc := range []struct {
		view           view
		weeks, filters int32
	}{
		{view{period: 0, traffic: 0}, 1, 0},
		{view{period: 0, traffic: 0}, 1, 0},
		{view{period: 1, traffic: 0}, 1, 0}, // same days, same filter
		{view{period: 1, traffic: 1}, 2, 1},
		{view{period: 1, traffic: 1}, 2, 1},
		{view{period: 6, traffic: 1}, 3, 1}, // 28 days; its filter covers 60
		{view{period: 6, traffic: 1, status: "5"}, 4, 1},
		{view{period: 6, traffic: 1, status: "5", path: "a"}, 5, 1},
	} {
		a.view = tc.view
		a.refresh(dashConfig{})
		if weeks.Load() != tc.weeks || wideFilters.Load() != tc.filters || a.data.week[0][2] != 5 || a.lastErr != "" {
			t.Errorf("step %d: %d week queries, %d wide filters, week %v, error %q", i, weeks.Load(), wideFilters.Load(), a.data.week[0], a.lastErr)
		}
	}
}

// Every panel must ignore rows with a wrong future timestamp.
func TestQueriesBoundTheFuture(t *testing.T) {
	var n atomic.Int32 // queries run concurrently
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ping" {
			return
		}
		body, _ := io.ReadAll(r.Body)
		n.Add(1)
		if strings.Contains(string(body), "my-logs") && !strings.Contains(string(body), "FROM `nginx`.`my-logs` WHERE") {
			t.Errorf("table name not quoted: %s", body)
		}
		if strings.Contains(string(body), "my-logs") && !strings.Contains(string(body), "+ INTERVAL 5 MINUTE") {
			t.Errorf("query without upper bound: %s", body)
		}
	}))
	defer srv.Close()
	a := &app{ch: chclient.New(srv.URL, "nginx", "", ""), db: "nginx", table: "my-logs", tz: "UTC", redraw: make(chan struct{}, 1)}
	a.refresh(dashConfig{})
	if a.lastErr != "" || n.Load() < 15 {
		t.Fatalf("refresh: %d queries, error %q", n.Load(), a.lastErr)
	}
}

func TestCountryHintWithoutGeoIP(t *testing.T) {
	a := &app{tz: "UTC", data: snapshot{countries: []countryRow{{Country: "", Requests: 5}}}}
	if !strings.Contains(strings.Join(a.page(100), "\n"), "GEOIP_DB") {
		t.Fatal("no GeoIP hint when every country is unknown")
	}
}

// testClickHouse returns a client for CLICKHOUSE_TEST_URL (with the schema
// loaded in database nginx) or skips.
func testClickHouse(t *testing.T) *chclient.Client {
	url := os.Getenv("CLICKHOUSE_TEST_URL")
	if url == "" {
		t.Skip("CLICKHOUSE_TEST_URL not set")
	}
	return chclient.New(url, "nginx", "default", os.Getenv("CLICKHOUSE_TEST_PASSWORD"))
}

func TestAllPanelsOnClickHouse(t *testing.T) {
	ch := testClickHouse(t)
	for i, tz := range []string{"UTC", "Asia/Tehran", "America/New_York"} {
		for p := range periods {
			tr := (i + p) % len(traffics) // every pair of zone, range and filter, not every triple
			t.Run(strings.ReplaceAll(tz, "/", "-")+" "+periods[p].Label+" "+traffics[tr].Label, func(t *testing.T) {
				t.Parallel()
				a := &app{ch: ch, db: "nginx", table: "logs", tz: tz}
				s := &snapshot{view: view{period: p, traffic: tr}}
				if i == 2 {
					s.view.path, s.view.status = "/", "2"
				}
				start := time.Now()
				if err := a.fetchAll(context.Background(), s); err != nil {
					t.Fatal(err)
				}
				var dates, devices uint64
				for _, r := range s.dates {
					dates += r.Requests
				}
				for _, r := range s.devices {
					devices += r.Value
				}
				t.Logf("%d requests, %d human, %s", s.overview.Requests, s.overview.Human, time.Since(start).Round(time.Millisecond))
				// Every request lands in one date row and one device class (new
				// rows may arrive between queries).
				for name, sum := range map[string]uint64{"date rows": dates, "devices": devices} {
					if diff := int64(sum) - int64(s.overview.Requests); max(diff, -diff) > 50+int64(sum/500) {
						t.Errorf("%s hold %d of %d requests", name, sum, s.overview.Requests)
					}
				}
				if s.overview.Requests > 0 && (len(s.hosts) == 0 || len(s.edges) == 0 || len(s.networks) == 0 ||
					len(s.protocols) == 0 || len(s.talkers) == 0 || s.peakOut == 0 || s.peakIn == 0 || s.storeDelay == 0) {
					t.Errorf("empty network panel: %+v", s)
				}
				if s.view.status == "2" && s.overview.Status2xx != s.overview.Requests {
					t.Errorf("status filter: %d of %d requests are 2xx", s.overview.Status2xx, s.overview.Requests)
				}
				if (tr == 1 && s.overview.autoPct() > 1) || (tr == 2 && s.overview.Human > 0) {
					t.Errorf("filter %s: %d of %d requests are human", traffics[tr].Label, s.overview.Human, s.overview.Requests)
				}
			})
		}
	}
}

func TestFiltersOnClickHouse(t *testing.T) {
	ch := testClickHouse(t)
	for _, tc := range []struct {
		path, status string
		want         string
	}{
		{"", "", "1"},
		{"api/V1", "504", "1"}, // the row is /API/v1/it's_100%?q=secret 504
		{"", "5", "1"},
		{"", "50", "1"},
		{"", "4", "0"},
		{"", "500", "0"},
		{"it's_", "", "1"},
		{"100%", "", "1"},
		{"v1_it", "", "0"}, // no wildcards
		{`\`, "", "0"},
		{"secret", "", "0"}, // query string
	} {
		rows, err := ch.QueryRows(context.Background(), `SELECT count() AS c FROM (SELECT '/API/v1/it\'s_100%?q=secret' AS path, 504 AS status) WHERE 1`+
			view{path: tc.path, status: tc.status}.cond())
		if err != nil || len(rows) != 1 || rows[0]["c"] != tc.want {
			t.Errorf("%+v: %v, %v", tc, rows, err)
		}
	}
}

func TestNetworksOnClickHouse(t *testing.T) {
	ch := testClickHouse(t)
	for ip, want := range map[string]string{"8.8.4.200": "8.8.4.0/24", "2001:4860:4860::8888": "2001:4860:4860::/48", "-": "-"} {
		rows, err := ch.QueryRows(context.Background(), "SELECT "+networkSQL+" AS k FROM (SELECT '"+ip+"' AS client_ip)")
		if err != nil || len(rows) != 1 || rows[0]["k"] != want {
			t.Errorf("%s: %v, %v, want %s", ip, rows, err, want)
		}
	}
}

func TestUserAgentsOnClickHouse(t *testing.T) {
	ch := testClickHouse(t)
	for _, tc := range []struct{ ua, device, os, browser, agent string }{
		{"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36", devDesktop, "Windows", "Chrome", ""},
		{"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36 Edg/120.0.0.0", devDesktop, "Windows", "Edge", ""},
		{"Mozilla/5.0 (compatible; MSIE 9.0; Windows NT 6.1; Trident/5.0; Tablet PC 2.0)", devDesktop, "Windows", "Internet Explorer", ""},
		{"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.1 Safari/605.1.15", devDesktop, "macOS", "Safari", ""},
		{"Mozilla/5.0 (X11; Linux x86_64; rv:121.0) Gecko/20100101 Firefox/121.0", devDesktop, "Linux", "Firefox", ""},
		{"Mozilla/5.0 (X11; CrOS x86_64 14541.0.0) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36", devDesktop, "ChromeOS", "Chrome", ""},
		{"Mozilla/5.0 (iPhone; CPU iPhone OS 17_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.1 Mobile/15E148 Safari/604.1", devMobile, "iOS / iPadOS", "Safari", ""},
		{"Mozilla/5.0 (iPhone; CPU iPhone OS 17_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) CriOS/120.0.6099.50 Mobile/15E148 Safari/604.1", devMobile, "iOS / iPadOS", "Chrome", ""},
		{"Mozilla/5.0 (Linux; Android 10; K) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Mobile Safari/537.36", devMobile, "Android", "Chrome", ""},
		{"Mozilla/5.0 (Linux; Android 13; SAMSUNG SM-S918B) AppleWebKit/537.36 (KHTML, like Gecko) SamsungBrowser/23.0 Chrome/115.0.0.0 Mobile Safari/537.36", devMobile, "Android", "Samsung Internet", ""},
		{"Mozilla/5.0 (Linux; Android 9; CUBOT_X19) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/99.0 Mobile Safari/537.36", devMobile, "Android", "Chrome", ""},
		{"Mozilla/5.0 (iPad; CPU OS 12_5 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/12.1 Mobile/15E148 Safari/604.1", devTablet, "iOS / iPadOS", "Safari", ""},
		{"Mozilla/5.0 (Linux; Android 12; Lenovo TB-X606F) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36", devTablet, "Android", "Chrome", ""},
		{"Mozilla/5.0 (SMART-TV; LINUX; Tizen 6.0) AppleWebKit/537.36 (KHTML, like Gecko) 76.0.3809.146/6.0 TV Safari/537.36", devTV, "Linux", "Safari", ""},
		{"Mozilla/5.0 (compatible; Googlebot/2.1; +http://www.google.com/bot.html)", devBot, "", "", "Googlebot"},
		{"Mozilla/5.0 (Linux; Android 6.0.1; Nexus 5X Build/MMB29P) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0 Mobile Safari/537.36 (compatible; Googlebot/2.1; +http://www.google.com/bot.html)", devBot, "", "", "Googlebot"},
		{"Mozilla/5.0 AppleWebKit/537.36 (KHTML, like Gecko; compatible; GPTBot/1.2; +https://openai.com/gptbot)", devBot, "", "", "GPTBot"},
		{"facebookexternalhit/1.1 (+http://www.facebook.com/externalhit_uatext.php)", devBot, "", "", "facebookexternalhit"},
		{"Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) HeadlessChrome/120.0.0.0 Safari/537.36", devBot, "", "", "HeadlessChrome"},
		{"curl/8.4.0", devApp, "", "", "curl"},
		{"python-requests/2.31.0", devApp, "", "", "python-requests"},
		{"Dalvik/2.1.0 (Linux; U; Android 13; SM-G991B Build/TP1A)", devApp, "", "", "Dalvik"},
		{"Mozilla/5.0 zgrab/0.x", devBot, "", "", "zgrab"},
		{"-", devNone, "", "", "(no user agent)"},
		{"", devNone, "", "", "(no user agent)"},
		{"Mozilla/5.0", "Other", "", "", "Other"},
	} {
		rows, err := ch.QueryRows(context.Background(), "SELECT "+deviceSQL+" AS d, "+osSQL+" AS o, "+browserSQL+" AS b, "+agentSQL+
			" AS a, "+humanSQL+" AS h FROM (SELECT '"+sqlString.Replace(tc.ua)+"' AS user_agent)")
		if err != nil || len(rows) != 1 {
			t.Fatalf("%q: %v", tc.ua, err)
		}
		r := rows[0]
		if r["d"] != tc.device {
			t.Errorf("%q: device %q, want %q", tc.ua, r["d"], tc.device)
		}
		if human := tc.agent == ""; human != (r["h"] == "1") {
			t.Errorf("%q: human = %s", tc.ua, r["h"])
		} else if human && (r["o"] != tc.os || r["b"] != tc.browser) {
			t.Errorf("%q: %q / %q, want %q / %q", tc.ua, r["o"], r["b"], tc.os, tc.browser)
		} else if !human && r["a"] != tc.agent {
			t.Errorf("%q: agent %q, want %q", tc.ua, r["a"], tc.agent)
		}
	}
}
