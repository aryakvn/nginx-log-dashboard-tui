package main

import (
	"strings"
	"testing"
	"time"
)

// renderTest exercises every tab renderer with empty and populated data at
// several terminal sizes; any panic or multi-byte corruption shows up here.
func TestAllTabsRender(t *testing.T) {	d := snapshot{}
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
	d.timeline = []bucket{{"2026-12-08 10:00", 100, 10, 5}, {"2026-12-08 10:01", 200, 20, 1}}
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
	d.busiest = []kvRow{{"2026-12-08 10:00", 300, 0}, {"2026-12-08 10:01", 200, 0}}

	a := &app{db: "nginx", table: "logs", tz: "UTC", connOK: true, updated: time.Now()}
	cfg := dashConfig{Database: "nginx", Table: "logs"}
	for tab := range tabRenders {
		for _, size := range [][2]int{{80, 24}, {120, 40}, {40, 12}} {
			a.tab = tab
			a.period = 0
			out := a.render(size[0], size[1], cfg)
			if out == "" {
				t.Fatalf("tab %d rendered empty", tab)
			}
			if strings.Contains(out, "NaN") || strings.Contains(out, "undefined") {
				t.Fatalf("tab %d output contains NaN/undefined", tab)
			}
			// every line must not exceed the width (ANSI-stripped)
			for _, l := range strings.Split(out, "\r\n") {
				if visibleLen(l) > size[0] {
					t.Fatalf("tab %d line exceeds width %d: %q", tab, size[0], visibleLen(l))
				}
			}
		}
	}
}

// visibleLen strips ANSI sequences (keeps block chars, which are single-width).
func visibleLen(s string) int {
	n := 0
	inEsc := false
	for _, r := range s {
		if inEsc {
			if r == 'm' {
				inEsc = false
			}
			continue
		}
		if r == 0x1b {
			inEsc = true
			continue
		}
		n++
	}
	return n
}
