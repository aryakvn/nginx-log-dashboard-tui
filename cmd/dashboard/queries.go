package main

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"
)

// ------------------------------------------------------------ data shapes --

type overview struct {
	Requests     uint64
	Visitors     uint64
	Countries    uint64
	Bytes        uint64
	AvgRPS       float64
	AvgRT        float64 // request_time seconds
	P95RT        float64
	P99RT        float64
	Errors5xx    uint64
	Errors4xx    uint64
	Status2xx    uint64
	Status3xx    uint64
	UpstreamReq  uint64 // rows served via upstream (upstream_time > 0)
	AvgUpstream  float64
	PeakMinute   uint64
	PeakMinuteAt string
}

type bucket struct {
	Time     string
	Requests uint64
	Visitors uint64
	Errors   uint64
}

type ipRow struct {
	IP       string
	Country  string
	Requests uint64
	Visitors uint64
	Bytes    uint64
	AvgRT    float64
	ErrPct   float64
}

type countryRow struct {
	Country  string
	Requests uint64
	Visitors uint64
	Bytes    uint64
	AvgRT    float64
	ErrPct   float64
}

type hourRow struct {
	Hour     int
	Requests uint64
	Visitors uint64
	AvgRT    float64
	ErrPct   float64
}

type latencyStats struct {
	P50, P90, P95, P99 float64
	Avg, Max           float64
	UP50, UP90, UP99   float64
	UCAvg              float64
}

type pathRow struct {
	Path     string
	Requests uint64
	AvgRT    float64
	MaxRT    float64
	ErrPct   float64
	Bytes    uint64
}

type kvRow struct {
	Key   string
	Value uint64
	Extra float64
}

// snapshot holds the latest fetched data for all tabs.
type snapshot struct {
	overview  overview
	timeline  []bucket
	topIPs    []ipRow
	countries []countryRow
	hours     [24]hourRow
	latency   latencyStats
	slowPaths []pathRow
	cacheDist []kvRow
	methods   []kvRow
	statuses  []kvRow
	errPaths  []pathRow
	errIPs    []ipRow
	busiest   []kvRow // busiest minutes
	schemes   []kvRow
	hosts     []kvRow
}

// ---------------------------------------------------------------- fetching --

func (a *app) refresh(cfg dashConfig) {
	a.mu.Lock()
	period := a.period
	tab := a.tab
	a.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	s := snapshot{}
	err := func() error {
		if e := a.ch.Ping(ctx); e != nil {
			a.mu.Lock()
			a.connOK = false
			a.lastErr = "clickhouse unreachable: " + e.Error()
			a.mu.Unlock()
			return e
		}
		a.mu.Lock()
		a.connOK = true
		a.mu.Unlock()

		if e := fetchOverview(ctx, a, period, &s); e != nil {
			return e
		}
		// Cheap tabs are fetched always so Overview can stay complete;
		// heavy tab-specific queries run only for the active tab.
		if e := fetchTimeline(ctx, a, period, &s); e != nil {
			return e
		}
		switch tab {
		case 2:
			if e := fetchTopIPs(ctx, a, period, &s); e != nil {
				return e
			}
		case 3:
			if e := fetchCountries(ctx, a, period, &s); e != nil {
				return e
			}
		case 4:
			if e := fetchHours(ctx, a, period, &s); e != nil {
				return e
			}
		case 5:
			if e := fetchLatency(ctx, a, period, &s); e != nil {
				return e
			}
			if e := fetchSlowPaths(ctx, a, period, &s); e != nil {
				return e
			}
			if e := fetchCacheDist(ctx, a, period, &s); e != nil {
				return e
			}
		case 6:
			if e := fetchStatuses(ctx, a, period, &s); e != nil {
				return e
			}
			if e := fetchErrPaths(ctx, a, period, &s); e != nil {
				return e
			}
			if e := fetchErrIPs(ctx, a, period, &s); e != nil {
				return e
			}
		case 7:
			if e := fetchBusiest(ctx, a, period, &s); e != nil {
				return e
			}
			if e := fetchMethodsSchemesHosts(ctx, a, period, &s); e != nil {
				return e
			}
		}
		return nil
	}()

	a.mu.Lock()
	if err != nil {
		a.lastErr = err.Error()
		log.Printf("refresh: %v", err)
	} else {
		a.data = s
		a.updated = time.Now()
		a.lastErr = ""
	}
	a.refreshN++
	a.mu.Unlock()
}

// helpers to unpack map[string]string rows

func u64(rows []map[string]string, key string) uint64 {
	if len(rows) == 0 {
		return 0
	}
	v, _ := strconv.ParseUint(rows[0][key], 10, 64)
	return v
}

func f64(rows []map[string]string, key string) float64 {
	if len(rows) == 0 {
		return 0
	}
	v, _ := strconv.ParseFloat(rows[0][key], 64)
	return v
}

func (a *app) q(ctx context.Context, query string) ([]map[string]string, error) {
	return a.ch.QueryRows(ctx, query)
}

const wherePeriod = "WHERE ts >= now64(3) - INTERVAL %s"

// fetchOverview: totals for the selected period.
func fetchOverview(ctx context.Context, a *app, period int, s *snapshot) error {
	rows, err := a.q(ctx, fmt.Sprintf(`SELECT
		count() AS requests,
		uniqExact(client_ip) AS visitors,
		uniqExact(country) AS countries,
		sum(bytes) AS bytes,
		avg(request_time) AS avg_rt,
		quantile(0.95)(request_time) AS p95_rt,
		quantile(0.99)(request_time) AS p99_rt,
		countIf(status >= 500) AS e5xx,
		countIf(status >= 400 AND status < 500) AS e4xx,
		countIf(status >= 200 AND status < 300) AS s2xx,
		countIf(status >= 300 AND status < 400) AS s3xx,
		countIf(upstream_time > 0) AS upreq,
		avgIf(upstream_time, upstream_time > 0) AS avg_up
	FROM %s.%s `+wherePeriod, a.db, a.table, periods[period].Query))
	if err != nil {
		return err
	}
	s.overview.Requests = u64(rows, "requests")
	s.overview.Visitors = u64(rows, "visitors")
	s.overview.Countries = u64(rows, "countries")
	s.overview.Bytes = u64(rows, "bytes")
	s.overview.AvgRT = f64(rows, "avg_rt")
	s.overview.P95RT = f64(rows, "p95_rt")
	s.overview.P99RT = f64(rows, "p99_rt")
	s.overview.Errors5xx = u64(rows, "e5xx")
	s.overview.Errors4xx = u64(rows, "e4xx")
	s.overview.Status2xx = u64(rows, "s2xx")
	s.overview.Status3xx = u64(rows, "s3xx")
	s.overview.UpstreamReq = u64(rows, "upreq")
	s.overview.AvgUpstream = f64(rows, "avg_up")
	if s.overview.Requests > 0 {
		s.overview.AvgRPS = float64(s.overview.Requests) / float64(periods[period].Seconds)
	}

	// peak minute (load metric)
	peak, err := a.q(ctx, fmt.Sprintf(`SELECT toString(toStartOfMinute(ts)) AS m, count() AS c
		FROM %s.%s `+wherePeriod+`
		GROUP BY m ORDER BY c DESC LIMIT 1`, a.db, a.table, periods[period].Query))
	if err != nil {
		return err
	}
	if len(peak) > 0 {
		s.overview.PeakMinute = u64(peak, "c")
		s.overview.PeakMinuteAt = peak[0]["m"]
	}
	return nil
}

// fetchTimeline: requests per bucket for the period (bucket sized for ~60 bars).
func fetchTimeline(ctx context.Context, a *app, period int, s *snapshot) error {
	bsec := periods[period].Seconds / 60
	if bsec < 60 {
		bsec = 60
	}
	rows, err := a.q(ctx, fmt.Sprintf(`SELECT
		toString(toStartOfInterval(ts, INTERVAL %d SECOND)) AS b,
		count() AS requests,
		uniqExact(client_ip) AS visitors,
		countIf(status >= 400) AS errors
	FROM %s.%s `+wherePeriod+`
	GROUP BY b ORDER BY b`, bsec, a.db, a.table, periods[period].Query))
	if err != nil {
		return err
	}
	for _, r := range rows {
		req, _ := strconv.ParseUint(r["requests"], 10, 64)
		vis, _ := strconv.ParseUint(r["visitors"], 10, 64)
		errs, _ := strconv.ParseUint(r["errors"], 10, 64)
		s.timeline = append(s.timeline, bucket{Time: r["b"], Requests: req, Visitors: vis, Errors: errs})
	}
	return nil
}

func fetchTopIPs(ctx context.Context, a *app, period int, s *snapshot) error {
	rows, err := a.q(ctx, fmt.Sprintf(`SELECT
		client_ip, any(country) AS country, count() AS requests,
		uniqExact(path) AS visitors, sum(bytes) AS bytes,
		avg(request_time) AS avg_rt,
		round(100.0 * countIf(status >= 400) / count(), 1) AS err_pct
	FROM %s.%s `+wherePeriod+`
	GROUP BY client_ip ORDER BY requests DESC LIMIT 15`, a.db, a.table, periods[period].Query))
	if err != nil {
		return err
	}
	for _, r := range rows {
		s.topIPs = append(s.topIPs, rowToIP(r))
	}
	return nil
}

func rowToIP(r map[string]string) ipRow {
	req, _ := strconv.ParseUint(r["requests"], 10, 64)
	vis, _ := strconv.ParseUint(r["visitors"], 10, 64)
	bts, _ := strconv.ParseUint(r["bytes"], 10, 64)
	rt, _ := strconv.ParseFloat(r["avg_rt"], 64)
	ep, _ := strconv.ParseFloat(r["err_pct"], 64)
	return ipRow{IP: r["client_ip"], Country: r["country"], Requests: req, Visitors: vis, Bytes: bts, AvgRT: rt, ErrPct: ep}
}

func fetchCountries(ctx context.Context, a *app, period int, s *snapshot) error {
	rows, err := a.q(ctx, fmt.Sprintf(`SELECT
		country, count() AS requests, uniqExact(client_ip) AS visitors,
		sum(bytes) AS bytes, avg(request_time) AS avg_rt,
		round(100.0 * countIf(status >= 400) / count(), 1) AS err_pct
	FROM %s.%s `+wherePeriod+`
	GROUP BY country ORDER BY requests DESC LIMIT 20`, a.db, a.table, periods[period].Query))
	if err != nil {
		return err
	}
	for _, r := range rows {
		req, _ := strconv.ParseUint(r["requests"], 10, 64)
		vis, _ := strconv.ParseUint(r["visitors"], 10, 64)
		bts, _ := strconv.ParseUint(r["bytes"], 10, 64)
		rt, _ := strconv.ParseFloat(r["avg_rt"], 64)
		ep, _ := strconv.ParseFloat(r["err_pct"], 64)
		s.countries = append(s.countries, countryRow{Country: r["country"], Requests: req, Visitors: vis, Bytes: bts, AvgRT: rt, ErrPct: ep})
	}
	return nil
}

// sqlString escapes a value for use inside a single-quoted SQL literal.
var sqlString = strings.NewReplacer(`\`, `\\`, `'`, `\'`)

func fetchHours(ctx context.Context, a *app, period int, s *snapshot) error {
	rows, err := a.q(ctx, fmt.Sprintf(`SELECT
		toHour(ts, '%s') AS h, count() AS requests,
		uniqExact(client_ip) AS visitors, avg(request_time) AS avg_rt,
		round(100.0 * countIf(status >= 400) / count(), 1) AS err_pct
	FROM %s.%s `+wherePeriod+`
	GROUP BY h ORDER BY h`, sqlString.Replace(a.tz), a.db, a.table, periods[period].Query))
	if err != nil {
		return err
	}
	for _, r := range rows {
		h, _ := strconv.Atoi(r["h"])
		if h < 0 || h > 23 {
			continue
		}
		req, _ := strconv.ParseUint(r["requests"], 10, 64)
		vis, _ := strconv.ParseUint(r["visitors"], 10, 64)
		rt, _ := strconv.ParseFloat(r["avg_rt"], 64)
		ep, _ := strconv.ParseFloat(r["err_pct"], 64)
		s.hours[h] = hourRow{Hour: h, Requests: req, Visitors: vis, AvgRT: rt, ErrPct: ep}
	}
	return nil
}

func fetchLatency(ctx context.Context, a *app, period int, s *snapshot) error {
	rows, err := a.q(ctx, fmt.Sprintf(`SELECT
		quantile(0.50)(request_time) AS p50, quantile(0.90)(request_time) AS p90,
		quantile(0.95)(request_time) AS p95, quantile(0.99)(request_time) AS p99,
		max(request_time) AS max_rt,
		quantile(0.50)(upstream_time) AS up50, quantile(0.90)(upstream_time) AS up90,
		quantile(0.99)(upstream_time) AS up99,
		avgIf(upstream_connect, upstream_connect > 0) AS uc_avg
	FROM %s.%s `+wherePeriod, a.db, a.table, periods[period].Query))
	if err != nil {
		return err
	}
	s.latency = latencyStats{
		P50: f64(rows, "p50"), P90: f64(rows, "p90"),
		P95: f64(rows, "p95"), P99: f64(rows, "p99"),
		Max:  f64(rows, "max_rt"),
		UP50: f64(rows, "up50"), UP90: f64(rows, "up90"), UP99: f64(rows, "up99"),
		UCAvg: f64(rows, "uc_avg"),
	}
	s.latency.Avg = s.overview.AvgRT
	return nil
}

func fetchSlowPaths(ctx context.Context, a *app, period int, s *snapshot) error {
	rows, err := a.q(ctx, fmt.Sprintf(`SELECT
		path, count() AS requests, avg(request_time) AS avg_rt,
		max(request_time) AS max_rt,
		round(100.0 * countIf(status >= 400) / count(), 1) AS err_pct,
		sum(bytes) AS bytes
	FROM %s.%s `+wherePeriod+`
	GROUP BY path ORDER BY avg_rt DESC LIMIT 12`, a.db, a.table, periods[period].Query))
	if err != nil {
		return err
	}
	for _, r := range rows {
		req, _ := strconv.ParseUint(r["requests"], 10, 64)
		bts, _ := strconv.ParseUint(r["bytes"], 10, 64)
		av, _ := strconv.ParseFloat(r["avg_rt"], 64)
		mx, _ := strconv.ParseFloat(r["max_rt"], 64)
		ep, _ := strconv.ParseFloat(r["err_pct"], 64)
		s.slowPaths = append(s.slowPaths, pathRow{Path: r["path"], Requests: req, AvgRT: av, MaxRT: mx, ErrPct: ep, Bytes: bts})
	}
	return nil
}

func fetchCacheDist(ctx context.Context, a *app, period int, s *snapshot) error {
	rows, err := a.q(ctx, fmt.Sprintf(`SELECT
		if(cache_status = '', 'direct', cache_status) AS k, count() AS c
	FROM %s.%s `+wherePeriod+`
	GROUP BY k ORDER BY c DESC LIMIT 10`, a.db, a.table, periods[period].Query))
	if err != nil {
		return err
	}
	for _, r := range rows {
		c, _ := strconv.ParseUint(r["c"], 10, 64)
		s.cacheDist = append(s.cacheDist, kvRow{Key: r["k"], Value: c})
	}
	return nil
}

func fetchStatuses(ctx context.Context, a *app, period int, s *snapshot) error {
	rows, err := a.q(ctx, fmt.Sprintf(`SELECT toString(status) AS k, count() AS c
	FROM %s.%s `+wherePeriod+`
	GROUP BY k ORDER BY c DESC LIMIT 15`, a.db, a.table, periods[period].Query))
	if err != nil {
		return err
	}
	for _, r := range rows {
		c, _ := strconv.ParseUint(r["c"], 10, 64)
		s.statuses = append(s.statuses, kvRow{Key: r["k"], Value: c})
	}
	return nil
}

func fetchErrPaths(ctx context.Context, a *app, period int, s *snapshot) error {
	rows, err := a.q(ctx, fmt.Sprintf(`SELECT
		path, count() AS requests, avg(request_time) AS avg_rt,
		max(request_time) AS max_rt,
		round(100.0 * countIf(status >= 400) / count(), 1) AS err_pct,
		sum(bytes) AS bytes
	FROM %s.%s `+wherePeriod+` AND status >= 400
	GROUP BY path ORDER BY requests DESC LIMIT 12`, a.db, a.table, periods[period].Query))
	if err != nil {
		return err
	}
	for _, r := range rows {
		req, _ := strconv.ParseUint(r["requests"], 10, 64)
		bts, _ := strconv.ParseUint(r["bytes"], 10, 64)
		av, _ := strconv.ParseFloat(r["avg_rt"], 64)
		mx, _ := strconv.ParseFloat(r["max_rt"], 64)
		ep, _ := strconv.ParseFloat(r["err_pct"], 64)
		s.errPaths = append(s.errPaths, pathRow{Path: r["path"], Requests: req, AvgRT: av, MaxRT: mx, ErrPct: ep, Bytes: bts})
	}
	return nil
}

func fetchErrIPs(ctx context.Context, a *app, period int, s *snapshot) error {
	rows, err := a.q(ctx, fmt.Sprintf(`SELECT
		client_ip, any(country) AS country, count() AS requests,
		uniqExact(path) AS visitors, sum(bytes) AS bytes,
		avg(request_time) AS avg_rt,
		round(100.0 * countIf(status >= 400) / count(), 1) AS err_pct
	FROM %s.%s `+wherePeriod+` AND status >= 400
	GROUP BY client_ip ORDER BY requests DESC LIMIT 12`, a.db, a.table, periods[period].Query))
	if err != nil {
		return err
	}
	for _, r := range rows {
		s.errIPs = append(s.errIPs, rowToIP(r))
	}
	return nil
}

func fetchBusiest(ctx context.Context, a *app, period int, s *snapshot) error {
	rows, err := a.q(ctx, fmt.Sprintf(`SELECT toString(toStartOfMinute(ts)) AS k, count() AS c
	FROM %s.%s `+wherePeriod+`
	GROUP BY k ORDER BY c DESC LIMIT 10`, a.db, a.table, periods[period].Query))
	if err != nil {
		return err
	}
	for _, r := range rows {
		c, _ := strconv.ParseUint(r["c"], 10, 64)
		s.busiest = append(s.busiest, kvRow{Key: r["k"], Value: c})
	}
	return nil
}

func fetchMethodsSchemesHosts(ctx context.Context, a *app, period int, s *snapshot) error {
	rows, err := a.q(ctx, fmt.Sprintf(`SELECT method AS k, count() AS c
		FROM %s.%s `+wherePeriod+` GROUP BY k ORDER BY c DESC LIMIT 8`, a.db, a.table, periods[period].Query))
	if err != nil {
		return err
	}
	for _, r := range rows {
		c, _ := strconv.ParseUint(r["c"], 10, 64)
		s.methods = append(s.methods, kvRow{Key: r["k"], Value: c})
	}
	rows, err = a.q(ctx, fmt.Sprintf(`SELECT scheme AS k, count() AS c
		FROM %s.%s `+wherePeriod+` GROUP BY k ORDER BY c DESC LIMIT 5`, a.db, a.table, periods[period].Query))
	if err != nil {
		return err
	}
	for _, r := range rows {
		c, _ := strconv.ParseUint(r["c"], 10, 64)
		s.schemes = append(s.schemes, kvRow{Key: r["k"], Value: c})
	}
	rows, err = a.q(ctx, fmt.Sprintf(`SELECT host AS k, count() AS c
		FROM %s.%s `+wherePeriod+` GROUP BY k ORDER BY c DESC LIMIT 8`, a.db, a.table, periods[period].Query))
	if err != nil {
		return err
	}
	for _, r := range rows {
		c, _ := strconv.ParseUint(r["c"], 10, 64)
		s.hosts = append(s.hosts, kvRow{Key: r["k"], Value: c})
	}
	return nil
}
