package main

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"nginxloganalytics/internal/chclient"
)

func TestForecastFromTimeline(t *testing.T) {
	// Seven steady intervals, a partial current bucket and a clock-skewed
	// row. Only the steady intervals should count.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for i := 1; i <= 9; i++ {
			requests, errors := 100, 2
			if i >= 8 {
				requests, errors = 900, 900
			}
			fmt.Fprintf(w, `{"b":"%d","requests":"%d","errors":"%d"}`+"\n", testStart+i*30, requests, errors)
		}
	}))
	defer server.Close()
	a := app{ch: chclient.New(server.URL, "nginx", "", ""), db: "nginx", table: "logs"}
	a.data.view.period = defaultPeriod
	f := &fetcher{ctx: context.Background(), a: &a, s: &a.data, now: (testStart + 8*30 + 10) * 1000}
	if err := f.timeline(); err != nil {
		t.Fatal(err)
	}
	got := a.data.traffic
	if got.active != 7 || got.checked != 1 || len(got.anomalies) != 0 ||
		math.Abs(got.requests-100) > 1e-9 || math.Abs(got.errors-2) > 1e-9 {
		t.Fatalf("unexpected analysis: %+v", got)
	}
	page := strings.Join(a.page(80), "\n")
	for _, want := range []string{"FORECAST", "next 30s", "2.00%", "No error anomalies"} {
		if !strings.Contains(page, want) {
			t.Errorf("missing %q in forecast", want)
		}
	}
}

// testStart is 2026-12-08 10:00:00 UTC.
const testStart = 1796724000

// sampleTimeline has one bucket per minute and includes both partial edges.
func sampleTimeline(n int, requests, errors uint64) []bucket {
	buckets := make([]bucket, n+2)
	for i := range buckets {
		buckets[i] = bucket{T: testStart + int64(i)*60, Requests: requests, Errors: errors}
	}
	return buckets
}

func TestForecastHistory(t *testing.T) {
	series := sampleTimeline(minActive+1, 100, 5)
	now := series[len(series)-1].T
	last := &series[len(series)-2]
	last.Requests, last.Errors = 200, 10
	got := analyzeTraffic(series, now)
	// The latest bucket gets more weight than the arithmetic mean would give it.
	if got.requests <= 115 || got.requests >= 200 || math.Abs(got.errors/got.requests-0.05) > 1e-9 {
		t.Fatalf("unexpected rising forecast: %+v", got)
	}
	last.Requests, last.Errors = 0, 0
	got = analyzeTraffic(series, now)
	if got.requests <= 0 || got.requests >= 100 || got.checked != 0 {
		t.Fatalf("gap should lower volume and have no error rate: %+v", got)
	}
	series[1].Requests, series[1].Errors = 0, 0
	got = analyzeTraffic(series, now)
	if got.requests != 0 || got.errors != 0 || got.active != minActive-1 {
		t.Fatalf("insufficient history: %+v", got)
	}
}

func TestErrorAnomalies(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		usual, requests, errors uint64
		alert                   bool
	}{
		{"spike", 1, 100, 20, true},
		{"drop", 30, 100, 2, true},
		{"previously clean", 0, 100, 8, true},
		{"single failure", 0, 1, 1, false},
		{"traffic surge", 2, 10000, 200, false},
		{"sampling noise", 10, 100, 15, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			series := sampleTimeline(minActive+1, 100, tc.usual)
			last := &series[len(series)-2]
			last.Requests, last.Errors = tc.requests, tc.errors
			got := analyzeTraffic(series, series[len(series)-1].T)
			if got.checked != 1 || (len(got.anomalies) == 1) != tc.alert {
				t.Fatalf("unexpected analysis: %+v", got)
			}
			if tc.alert {
				alert := got.anomalies[0]
				if alert.bucket != *last || alert.baseline != float64(tc.usual)/100 {
					t.Fatalf("unexpected anomaly: %+v", alert)
				}
			}
		})
	}
}

func TestForecastPanel(t *testing.T) {
	series := sampleTimeline(30, 100, 0)
	series[7].Errors = 80
	series[30].Errors = 10
	a := app{tz: "UTC", view: view{period: defaultPeriod}, data: snapshot{
		view: view{period: defaultPeriod}, traffic: analyzeTraffic(series, series[31].T),
	}}
	page := strings.Join(a.page(80), "\n")
	// The first spike is still visible, but has aged out of the baseline.
	newest := strings.Index(page, "10:30:00")
	if newest < 0 || newest >= strings.Index(page, "10:07:00") ||
		!strings.Contains(page, "10.00% vs 0.00% usual") || !strings.Contains(page, "spike") {
		t.Fatal("expected most recent spike first with an error-free baseline")
	}
	a.tz = "Asia/Tehran" // UTC+03:30
	a.view.period = 0    // selected, but not fetched yet
	page = strings.Join(a.page(80), "\n")
	if !strings.Contains(page, "14:00:00") {
		t.Error("anomaly time not in DASH_TZ")
	}
	if !strings.Contains(page, "next 30s") {
		t.Error("forecast must keep the interval of the data shown")
	}
}
