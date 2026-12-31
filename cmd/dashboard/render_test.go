package main

import (
	"strings"
	"testing"
	"time"
)

// TestPageRender renders the scrollable page with empty and populated data at
// several terminal sizes and scroll offsets; any panic or overflow shows up here.
func TestPageRender(t *testing.T) {
	d := snapshot{period: defaultPeriod}
	d.overview.Requests = 1234
	d.overview.Visitors = 99
	d.overview.Countries = 5
	d.overview.Bytes = 123456789
	d.overview.AvgRPS = 3.2
	d.overview.PeakMinute = 500
	d.overview.PeakMinuteAt = "2026-12-08 10:00:00"
	d.overview.Status2xx = 1000
	d.overview.Status3xx = 100
	d.overview.Errors4xx = 80
	d.overview.Errors5xx = 54
	d.overview.UpstreamReq = 600
	d.overview.AvgUpstream = 0.2
	d.overview.AvgRT, d.overview.P95RT, d.overview.P99RT = 0.1, 0.5, 0.9
	d.timeline = sampleTimeline(10, 100, 2)
	d.timeline[10].Errors = 60
	d.traffic = analyzeTraffic(d.timeline, d.timeline[11].Time)
	for i := range d.hours {
		d.hours[i] = hourRow{Hour: i, Requests: uint64(100 + i), Visitors: 5, AvgRT: 0.1, ErrPct: 1}
	}
	for i := 0; i < 20; i++ {
		d.topIPs = append(d.topIPs, ipRow{IP: "8.8.8.8", Country: "US", Requests: uint64(100 - i), Visitors: 10, Bytes: 1000, AvgRT: 0.05, ErrPct: 2})
		d.countries = append(d.countries, countryRow{Country: "US", Requests: uint64(200 - i), Visitors: 30, Bytes: 5000, AvgRT: 0.05, ErrPct: 3})
		d.slowPaths = append(d.slowPaths, pathRow{Path: "/slow/path", Requests: 10, AvgRT: 1.5, MaxRT: 3, ErrPct: 0, Bytes: 100})
		d.errPaths = append(d.errPaths, pathRow{Path: "/missing", Requests: 9, AvgRT: 0.01, MaxRT: 0.2, ErrPct: 100, Bytes: 10})
		d.errIPs = append(d.errIPs, ipRow{IP: "6.6.6.6", Country: "", Requests: 9, Visitors: 9, Bytes: 10, AvgRT: 0.01, ErrPct: 100})
	}
	d.latency = latencyStats{P50: 0.1, P90: 0.2, P95: 0.3, P99: 0.4, Avg: 0.1, Max: 2, UP50: 0.05, UP90: 0.1, UP99: 0.2, UCAvg: 0.01}
	d.cacheDist = []kvRow{{"HIT", 500, 0}, {"MISS", 100, 0}, {"direct", 30, 0}}
	d.statuses = []kvRow{{"200", 900, 0}, {"404", 60, 0}, {"500", 30, 0}}
	d.methods = []kvRow{{"GET", 1000, 0}, {"POST", 100, 0}}
	d.schemes = []kvRow{{"https", 1100, 0}}
	d.hosts = []kvRow{{"example.com", 1100, 0}}
	d.topPaths = []kvRow{{"/index.html", 800, 0}, {"/api/v1/items", 300, 0}}
	d.latHist = [len(latBuckets)]uint64{500, 300, 200, 100, 50, 20, 5, 1}
	d.busiest = []kvRow{{"2026-12-08 10:00", 300, 0}, {"2026-12-08 10:01", 200, 0}}

	cfg := dashConfig{Database: "nginx", Table: "logs"}
	for _, data := range []snapshot{{}, d} {
		for _, size := range [][2]int{{80, 24}, {120, 40}, {40, 12}, {200, 60}} {
			for _, scroll := range []int{0, 15, 1 << 30} {
				a := &app{db: "nginx", table: "logs", tz: "UTC", connOK: true, updated: time.Now(), period: defaultPeriod, data: data, scroll: scroll}
				out := a.render(size[0], size[1], cfg)
				if strings.Contains(out, "NaN") || strings.Contains(out, "undefined") {
					t.Fatalf("output contains NaN/undefined")
				}
				lines := strings.Split(out, "\r\n")
				// exactly one screen; a longer page scrolls instead of overflowing
				if len(lines) != size[1] {
					t.Fatalf("size %v scroll %d: %d lines, want %d", size, scroll, len(lines), size[1])
				}
				for _, l := range lines {
					if visibleLen(l) > size[0] {
						t.Fatalf("size %v: line exceeds width: %q", size, visibleLen(l))
					}
				}
				if a.scroll < 0 || a.scroll > len(a.page(size[0])) {
					t.Fatalf("scroll %d not clamped: %d", scroll, a.scroll)
				}
			}
		}
	}
}

func TestFillBuckets(t *testing.T) {
	got := []bucket{{Time: "2026-12-08 10:00:00.000", Requests: 5}, {Time: "2026-12-08 10:02:00.000", Requests: 7}}
	out := fillBuckets(got, "2026-12-08 10:04:00.000", 60, 5)
	want := []uint64{0, 5, 0, 7, 0, 0} // 09:59 … 10:04
	if len(out) != len(want) {
		t.Fatalf("got %d buckets, want %d: %+v", len(out), len(want), out)
	}
	for i, b := range out {
		if b.Requests != want[i] {
			t.Fatalf("bucket %d (%s) = %d, want %d", i, b.Time, b.Requests, want[i])
		}
	}
	if out[0].Time != "2026-12-08 09:59:00" || out[5].Time != "2026-12-08 10:04:00" {
		t.Fatalf("bad range %s … %s", out[0].Time, out[5].Time)
	}
}

func TestPieSlices(t *testing.T) {
	// one item at 100%: every ring pixel is slice 0, no "other"
	out := pie("P", []shareItem{{"a", 10, cRed}}, 10, 60)
	if strings.Contains(strings.Join(out, ""), "other") || !strings.Contains(out[1], cRed) {
		t.Fatalf("unexpected pie: %q", out)
	}
	// items short of total get an "other" slice
	out = pie("P", []shareItem{{"a", 3, cRed}, {"b", 3, cGreen}}, 10, 60)
	if !strings.Contains(strings.Join(out, ""), "other") {
		t.Fatalf("missing other slice: %q", out)
	}
	if bgOf(cRed) != "\x1b[41m" || bgOf(cGray) != "\x1b[100m" {
		t.Fatalf("bgOf: %q %q", bgOf(cRed), bgOf(cGray))
	}
}
