package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"nginxloganalytics/internal/chclient"
)

// ------------------------------------------------------------ data shapes --

type overview struct {
	Requests    uint64
	Visitors    uint64
	Countries   uint64
	Bytes       uint64
	AvgRPS      float64
	P95RT       float64 // request_time seconds
	Errors5xx   uint64
	Errors4xx   uint64
	Status2xx   uint64
	Status3xx   uint64
	Human       uint64 // requests whose user agent looks like a person's browser
	UpstreamReq uint64 // rows served via upstream (upstream_time > 0)
	AvgUpstream float64
}

func (o overview) errPct() float64  { return pctOf(o.Errors4xx+o.Errors5xx, o.Requests) }
func (o overview) autoPct() float64 { return pctOf(o.Requests-min(o.Human, o.Requests), o.Requests) }

type bucket struct {
	T        int64 // unix seconds
	Requests uint64
	Visitors uint64
	Errors   uint64
	Bytes    uint64 // sent
	Received uint64 // request bytes
	Gateway  uint64 // 502, 503 and 504 responses
	Human    uint64
	P95      float64
	UpP95    float64 // upstream response time
	ConnP95  float64 // upstream connect time
}

// groupRow is the traffic of one host, CDN edge or client network.
type groupRow struct {
	Key                       string
	Requests, Visitors, Bytes uint64
	P95RT, Pct4xx, Pct5xx     float64
}

// dateRow is one row of the requests-by-date histogram.
type dateRow struct {
	Label                              string
	Requests, Visitors, Err4xx, Err5xx uint64
	Partial                            bool // the period starts or ends inside this row
}

type ipRow struct {
	IP       string
	Country  string
	Requests uint64
	Paths    uint64
	AvgRT    float64
	ErrPct   float64
}

type countryRow struct {
	Country  string
	Requests uint64
	Visitors uint64
	Bytes    uint64
	P95RT    float64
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
	Total    float64 // summed request_time
	P95RT    float64
	MaxRT    float64
	ErrPct   float64
}

type scanRow struct {
	IP, Country, Sample string
	Requests, Paths     uint64 // 4xx requests, distinct 4xx paths
	ErrPct              float64
}

type kvRow struct {
	Key   string
	Value uint64
}

// view is what the user selected; every panel is fetched for the same one.
type view struct {
	period  int
	traffic int    // index into traffics
	path    string // text the path must contain, in any case; "" is no filter
	status  string // leading digits of the status: "504", or "5" for all 5xx
}

// cond is the SQL condition of the path and status filters.
func (v view) cond() string {
	var sql string
	if v.path != "" {
		sql += " AND positionCaseInsensitive(" + pathSQL + ", '" + sqlString.Replace(v.path) + "') > 0"
	}
	if n, err := strconv.Atoi(v.status); err == nil {
		lo, hi := n, n+1
		for range 3 - len(v.status) {
			lo, hi = lo*10, hi*10
		}
		sql += fmt.Sprintf(" AND status BETWEEN %d AND %d", lo, hi-1)
	}
	return sql
}

// statusLabel is the status filter as shown: "504", "5xx".
func (v view) statusLabel() string {
	return v.status + strings.Repeat("x", max(3-len(v.status), 0))
}

// Cond is a condition on user_agent; "" is no filter.
var traffics = []struct{ Label, Cond string }{
	{"all", ""},
	{"humans", humanSQL},
	{"automated", "NOT (" + humanSQL + ")"},
}

// snapshot holds the latest fetched data for all panels.
type snapshot struct {
	view       view
	overview   overview
	prev       overview // the same-length window just before
	timeline   []bucket
	traffic    trafficAnalysis // forecast and error anomalies, from timeline
	dates      []dateRow
	latHeat    [len(latBuckets)][]uint64 // [latency bucket][timeline bucket]
	week       [7][24]uint64             // [Monday..Sunday][hour]
	weekAt     time.Time                 // when week was fetched
	topIPs     []ipRow
	countries  []countryRow
	latency    latencyStats
	costPaths  []pathRow
	errPaths   []pathRow
	errIPs     []ipRow
	scanners   []scanRow
	devices    []kvRow
	oses       []kvRow
	browsers   []kvRow
	agents     []kvRow
	cacheDist  []kvRow
	methods    []kvRow
	statuses   []kvRow
	hosts      []groupRow
	edges      []groupRow // by cdn_ip
	networks   []groupRow // by client /24 or /48
	talkers    []kvRow    // clients, Value is bytes sent
	protocols  []kvRow
	peakOut    uint64  // bytes sent in the minute with most
	peakIn     uint64  // bytes received in the minute with most
	newestAge  float64 // seconds since the newest request
	storeDelay float64 // p95 seconds between a request and its insert
	referrers  []kvRow
	topPaths   []kvRow
	heavyPaths []kvRow // Value is bytes
	busiest    []kvRow // busiest minutes
}

// ---------------------------------------------------------------- fetching --

// weekReuse is how long the weekday heatmap is kept: it scans days of data
// where a short range needs minutes.
const weekReuse = 5 * time.Minute

func (a *app) refresh(cfg dashConfig) {
	a.mu.Lock()
	if a.cancel != nil { // the running fetch re-runs itself if the view changed
		a.mu.Unlock()
		return
	}
	v := a.view
	limit := 30 * time.Second
	if periods[v.period].Every > 0 {
		limit = 5 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	a.cancel, a.started = cancel, time.Now()
	s := &snapshot{view: v}
	sameFilters := a.data.view
	sameFilters.period = v.period
	if old := &a.data; sameFilters == v && weekDays(old.view.period) == weekDays(v.period) && time.Since(old.weekAt) < weekReuse {
		s.week, s.weekAt = old.week, old.weekAt
	}
	a.mu.Unlock()

	err := a.ch.Ping(ctx)
	connOK := err == nil
	if err != nil {
		err = fmt.Errorf("clickhouse unreachable: %w", err)
	} else if err = a.fetchAll(ctx, s); errors.Is(err, context.DeadlineExceeded) {
		err = fmt.Errorf("the %s range took longer than %s", periods[v.period].Label, limit)
	}

	a.mu.Lock()
	stale := a.view != v || ctx.Err() == context.Canceled // canceled: changed, maybe back again
	if !stale {
		a.connOK = connOK
		if err != nil {
			a.lastErr = err.Error()
		} else {
			a.data = *s
			a.updated = time.Now()
			a.lastErr = ""
		}
	}
	a.cancel = nil
	a.mu.Unlock()
	if stale {
		go a.refresh(cfg)
	}
	select {
	case a.redraw <- struct{}{}:
	default:
	}
}

// fetchAll runs every panel's query, four at a time. Each fetcher writes its
// own snapshot fields only.
func (a *app) fetchAll(ctx context.Context, s *snapshot) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	loc, err := time.LoadLocation(a.tz)
	if err != nil {
		return err
	}
	f := &fetcher{ctx: ctx, a: a, s: s, loc: loc}
	if err := f.query("SELECT toUnixTimestamp64Milli(now64(3)) AS ms", func(r row) { f.now = r.i("ms") }); err != nil {
		return err
	}
	if err := f.loadFilter(); err != nil {
		return err
	}
	jobs := []func() error{
		f.overview, f.previous, f.previousHuman, f.timeline, f.timelineHuman, f.clients, f.dates, f.latHeat, f.countries, f.latency, f.costPaths, f.errPaths, f.scanners, f.peaks, f.delivery,
		func() error { return f.ips(&s.topIPs, false, 15) },
		func() error { return f.ips(&s.errIPs, true, 12) },
		func() error {
			return f.kv(&s.cacheDist, "if(cache_status = '', 'not cached', cache_status)", "count()", "", 8)
		},
		func() error { return f.kv(&s.methods, "method", "count()", "", 8) },
		func() error { return f.kv(&s.statuses, "toString(status)", "count()", "", 10) },
		func() error { return f.groups(&s.hosts, "host", 10) },
		func() error { return f.groups(&s.edges, "cdn_ip", 10) },
		func() error { return f.groups(&s.networks, networkSQL, 10) },
		func() error { return f.kv(&s.talkers, "client_ip", "sum(bytes)", "", 10) },
		func() error { return f.kv(&s.protocols, protocolSQL, "count()", "", 8) },
		func() error {
			return f.kv(&s.referrers, "domainWithoutWWW(referer)", "count()",
				" AND k != '' AND k != domainWithoutWWW(concat('http://', host))", 10)
		},
		func() error { return f.kv(&s.topPaths, pathSQL, "count()", "", 10) },
		func() error { return f.kv(&s.heavyPaths, pathSQL, "sum(bytes)", "", 10) },
		func() error {
			return f.kv(&s.busiest, fmt.Sprintf("formatDateTime(ts, '%%Y-%%m-%%d %%H:%%i', '%s')", f.tz()), "count()", "", 8)
		},
	}
	if s.weekAt.IsZero() {
		jobs = append(jobs, f.week)
	}
	errs := make(chan error, len(jobs))
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for _, job := range jobs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if err := job(); err != nil {
				errs <- err
				cancel() // the first error is the one reported; stop the rest
			}
		}()
	}
	wg.Wait()
	close(errs)
	s.overview.Human, s.prev.Human = f.human, f.prevHuman
	for i, b := range s.timeline {
		s.timeline[i].Human = f.humanAt[b.T]
	}
	return <-errs
}

// row reads typed values from a result row; missing and null are zero.
type row map[string]string

func (r row) u(k string) uint64 { v, _ := strconv.ParseUint(r[k], 10, 64); return v }
func (r row) i(k string) int64  { v, _ := strconv.ParseInt(r[k], 10, 64); return v }
func (r row) f(k string) float64 {
	v, _ := strconv.ParseFloat(r[k], 64)
	return v
}

type fetcher struct {
	ctx context.Context
	a   *app
	s   *snapshot
	loc *time.Location

	now    int64  // server time in ms, one for all queries so that the panels add up
	filter string // SQL condition of all filters, see loadFilter

	// requests by humans, merged into the snapshot when all queries are done
	human, prevHuman uint64
	humanAt          map[int64]uint64 // by timeline bucket
}

// sqlString escapes a value for use inside a single-quoted SQL literal.
var sqlString = strings.NewReplacer(`\`, `\\`, `'`, `\'`)

// pathSQL groups paths without their query string.
const pathSQL = "cutQueryString(path)"

func (f *fetcher) tz() string { return sqlString.Replace(f.a.tz) }

// from selects the rows of the current view. The upper bound keeps rows with a
// wrong future timestamp from stretching the time axes; 5 minutes tolerates
// ordinary clock skew.
func (f *fetcher) from(interval string) string {
	return " FROM " + chclient.QuoteIdent(f.a.db) + "." + chclient.QuoteIdent(f.a.table) + " WHERE ts >= " + f.nowSQL() + " - INTERVAL " + interval +
		" AND ts <= " + f.nowSQL() + " + INTERVAL 5 MINUTE" + f.filter
}

func (f *fetcher) nowSQL() string { return fmt.Sprintf("fromUnixTimestamp64Milli(%d, 'UTC')", f.now) }

// maxFilterAgents keeps the inlined filter well below ClickHouse's default
// max_query_size of 256 KiB (a hash takes up to 21 bytes).
const maxFilterAgents = 5000

// loadFilter sets the path and status conditions, which also narrow its own
// query, and turns the traffic filter into a list of user-agent hashes, so the
// agents are classified once per refresh and not again in every query. With
// very many distinct agents each query falls back to a subquery.
func (f *fetcher) loadFilter() error {
	f.filter = f.s.view.cond()
	cond := traffics[f.s.view.traffic].Cond
	if cond == "" {
		return nil
	}
	// wide enough for the previous period and, when it is fetched, the weekday heatmap
	secs := 2 * periods[f.s.view.period].Seconds
	if f.s.weekAt.IsZero() {
		secs = max(secs, weekDays(f.s.view.period)*day)
	}
	agents := " FROM (SELECT user_agent" + f.from(strconv.Itoa(secs)+" SECOND") + " GROUP BY user_agent) WHERE " + cond
	hashes := []string{"0"} // an empty list is a syntax error
	err := f.query("SELECT toString(cityHash64(user_agent)) AS h"+agents+" LIMIT "+strconv.Itoa(maxFilterAgents+1), func(r row) {
		hashes = append(hashes, r["h"])
	})
	if len(hashes) <= maxFilterAgents+1 {
		f.filter += " AND cityHash64(user_agent) IN (" + strings.Join(hashes, ",") + ")"
	} else {
		f.filter += " AND user_agent IN (SELECT user_agent" + agents + ")"
	}
	return err
}

func (f *fetcher) period() string { return f.from(periods[f.s.view.period].Query) }

func (f *fetcher) query(sql string, each func(row)) error {
	rows, err := f.a.ch.QueryRows(f.ctx, sql)
	for _, r := range rows {
		each(row(r))
	}
	return err
}

// kv fetches the largest groups of one dimension; cond may refer to it as k.
func (f *fetcher) kv(dst *[]kvRow, key, value, cond string, limit int) error {
	sql := "SELECT " + key + " AS k, " + value + " AS c" + f.period() + cond +
		" GROUP BY k ORDER BY c DESC, k LIMIT " + strconv.Itoa(limit)
	return f.query(sql, func(r row) { *dst = append(*dst, kvRow{r["k"], r.u("c")}) })
}

// networkSQL is the client's /24 (IPv4) or /48 (IPv6): the size a block rule or
// one customer usually covers.
const networkSQL = `multiIf(
	isIPv4String(client_ip), concat(toString(tupleElement(IPv4CIDRToRange(toIPv4OrDefault(client_ip), 24), 1)), '/24'),
	isIPv6String(client_ip), concat(toString(tupleElement(IPv6CIDRToRange(toIPv6OrDefault(client_ip), 48), 1)), '/48'),
	client_ip)`

const protocolSQL = "trimBoth(concat(protocol, ' ', scheme))"

func (f *fetcher) groups(dst *[]groupRow, key string, limit int) error {
	return f.query("SELECT "+key+` AS k, count() AS requests, uniq(client_ip) AS visitors, sum(bytes) AS total_bytes,
		quantile(0.95)(request_time) AS p95, 100.0 * countIf(status >= 400 AND status < 500) / count() AS p4xx,
		100.0 * countIf(status >= 500) / count() AS p5xx`+
		f.period()+" GROUP BY k ORDER BY requests DESC, k LIMIT "+strconv.Itoa(limit), func(r row) {
		*dst = append(*dst, groupRow{Key: r["k"], Requests: r.u("requests"), Visitors: r.u("visitors"), Bytes: r.u("total_bytes"),
			P95RT: r.f("p95"), Pct4xx: r.f("p4xx"), Pct5xx: r.f("p5xx")})
	})
}

func (f *fetcher) peaks() error {
	return f.query("SELECT max(o) AS peak_out, max(i) AS peak_in FROM (SELECT sum(bytes) AS o, sum(request_length) AS i"+
		f.period()+" GROUP BY toStartOfMinute(ts))", func(r row) {
		f.s.peakOut, f.s.peakIn = r.u("peak_out"), r.u("peak_in")
	})
}

// delivery tells whether logs still arrive, and how long they take.
func (f *fetcher) delivery() error {
	return f.query("SELECT toUnixTimestamp64Milli(max(ts)) AS newest,"+
		" quantile(0.95)(toUnixTimestamp64Milli(inserted_at) - toUnixTimestamp64Milli(ts)) AS delay"+f.period(), func(r row) {
		f.s.newestAge = float64(max(f.now-r.i("newest"), 0)) / 1000
		f.s.storeDelay = max(r.f("delay"), 0) / 1000
	})
}

var overviewSQL = `SELECT
	count() AS requests, uniq(client_ip) AS visitors,
	uniqIf(country, country != '') AS countries, sum(bytes) AS total_bytes,
	quantile(0.95)(request_time) AS p95_rt,
	countIf(status >= 500) AS e5xx, countIf(status >= 400 AND status < 500) AS e4xx,
	countIf(status >= 200 AND status < 300) AS s2xx, countIf(status >= 300 AND status < 400) AS s3xx,
	countIf(upstream_time > 0) AS upreq, avgIf(upstream_time, upstream_time > 0) AS avg_up`

func (f *fetcher) toOverview(dst *overview) func(row) {
	return func(r row) {
		*dst = overview{
			Requests: r.u("requests"), Visitors: r.u("visitors"), Countries: r.u("countries"), Bytes: r.u("total_bytes"),
			P95RT: r.f("p95_rt"), Errors5xx: r.u("e5xx"), Errors4xx: r.u("e4xx"), Status2xx: r.u("s2xx"), Status3xx: r.u("s3xx"),
			UpstreamReq: r.u("upreq"), AvgUpstream: r.f("avg_up"),
		}
		dst.AvgRPS = float64(dst.Requests) / float64(periods[f.s.view.period].Seconds)
	}
}

func (f *fetcher) overview() error {
	return f.query(overviewSQL+f.period(), f.toOverview(&f.s.overview))
}

// previous is the baseline for the "vs previous period" deltas.
func (f *fetcher) previous() error {
	return f.query(overviewSQL+f.previousPeriod(), f.toOverview(&f.s.prev))
}

func (f *fetcher) previousPeriod() string {
	p := periods[f.s.view.period]
	return f.from(strconv.Itoa(2*p.Seconds)+" SECOND") + " AND ts < " + f.nowSQL() + " - INTERVAL " + p.Query
}

func (f *fetcher) previousHuman() error {
	return f.query("SELECT sumIf(c, "+humanSQL+") AS human FROM (SELECT user_agent, count() AS c"+
		f.previousPeriod()+" GROUP BY user_agent)", func(r row) { f.prevHuman = r.u("human") })
}

func (f *fetcher) timelineHuman() error {
	f.humanAt = map[int64]uint64{}
	return f.query("SELECT b, sumIf(c, "+humanSQL+") AS human FROM (SELECT "+f.timelineKey()+" AS b, user_agent, count() AS c"+
		f.period()+" GROUP BY b, user_agent) GROUP BY b", func(r row) { f.humanAt[r.i("b")] = r.u("human") })
}

// clients classifies the user agents: device types, OS and browser of humans,
// names of automated clients.
func (f *fetcher) clients() error {
	device, os, browser, agent := map[string]uint64{}, map[string]uint64{}, map[string]uint64{}, map[string]uint64{}
	err := f.query("SELECT "+deviceSQL+" AS device, "+humanSQL+" AS human, if(human, "+osSQL+", '') AS os, if(human, "+browserSQL+
		", '') AS browser, if(human, '', "+agentSQL+") AS agent, sum(c) AS requests FROM (SELECT user_agent, count() AS c"+
		f.period()+" GROUP BY user_agent) GROUP BY device, human, os, browser, agent ORDER BY requests DESC LIMIT 10000", func(r row) {
		n := r.u("requests")
		device[r["device"]] += n
		if r["human"] == "1" {
			f.human += n
			os[r["os"]] += n
			browser[r["browser"]] += n
		} else {
			agent[r["agent"]] += n
		}
	})
	f.s.devices, f.s.oses, f.s.browsers, f.s.agents = topKV(device, 8), topKV(os, 8), topKV(browser, 8), topKV(agent, 8)
	return err
}

func topKV(m map[string]uint64, n int) []kvRow {
	var out []kvRow
	for k, v := range m {
		out = append(out, kvRow{k, v})
	}
	slices.SortFunc(out, func(a, b kvRow) int {
		return cmp.Or(cmp.Compare(b.Value, a.Value), cmp.Compare(a.Key, b.Key))
	})
	return out[:min(n, len(out))]
}

// timelineKey is the start (unix time) of a row's timeline bucket.
func (f *fetcher) timelineKey() string {
	b := periods[f.s.view.period].Bucket
	return fmt.Sprintf("intDiv(toUnixTimestamp(ts), %d) * %d", b, b)
}

// timeline: per-bucket traffic over the whole period, empty buckets as zeros.
func (f *fetcher) timeline() error {
	p := periods[f.s.view.period]
	var got []bucket
	err := f.query("SELECT "+f.timelineKey()+` AS b,
		count() AS requests, uniq(client_ip) AS visitors, countIf(status >= 400) AS errors,
		sum(bytes) AS total_bytes, sum(request_length) AS received, countIf(status IN (502, 503, 504)) AS gateway,
		quantile(0.95)(request_time) AS p95, quantileIf(0.95)(upstream_time, upstream_time > 0) AS up95,
		quantileIf(0.95)(upstream_connect, upstream_connect > 0) AS conn95`+
		f.period()+" GROUP BY b ORDER BY b", func(r row) {
		got = append(got, bucket{T: r.i("b"), Requests: r.u("requests"), Visitors: r.u("visitors"),
			Errors: r.u("errors"), Bytes: r.u("total_bytes"), Received: r.u("received"), Gateway: r.u("gateway"),
			P95: r.f("p95"), UpP95: r.f("up95"), ConnP95: r.f("conn95")})
	})
	if len(got) > 0 {
		now, step := f.now/1000, int64(p.Bucket)
		f.s.timeline = fillBuckets(got, now, step, p.Seconds/p.Bucket)
		f.s.traffic = analyzeTraffic(f.s.timeline, now/step*step)
	}
	return err
}

// fillBuckets returns n+1 consecutive buckets ending at the "now" bucket,
// zero where ClickHouse returned no row, so outages show as gaps instead of
// vanishing from the x axis.
func fillBuckets(got []bucket, now, step int64, n int) []bucket {
	end := now / step * step
	byTime := make(map[int64]bucket, len(got))
	for _, b := range got {
		byTime[b.T] = b
		end = max(end, b.T) // rows slightly ahead of the server clock still show
	}
	out := make([]bucket, 0, n+1)
	for t := end - int64(n)*step; t <= end; t += step {
		b := byTime[t]
		b.T = t
		out = append(out, b)
	}
	return out
}

const day = 86400

// dates: one row per calendar day, hour, ... in the display timezone.
func (f *fetcher) dates() error {
	p := periods[f.s.view.period]
	key := fmt.Sprintf("toString(toDate(ts, '%s'))", f.tz())
	if p.Row < day {
		_, off := time.Now().In(f.loc).Zone() // rows start on local hours, also at UTC+03:30
		key = fmt.Sprintf("toString(intDiv(toUnixTimestamp(ts) + %d, %d) * %d - %d)", off, p.Row, p.Row, off)
	}
	got := map[string]dateRow{}
	now := f.now / 1000
	err := f.query("SELECT "+key+` AS b, toUnixTimestamp(max(ts)) AS last,
		count() AS requests, uniq(client_ip) AS visitors,
		countIf(status >= 400 AND status < 500) AS e4xx, countIf(status >= 500) AS e5xx`+
		f.period()+" GROUP BY b", func(r row) {
		now = max(now, r.i("last")) // rows slightly ahead of the server clock
		got[r["b"]] = dateRow{Requests: r.u("requests"), Visitors: r.u("visitors"), Err4xx: r.u("e4xx"), Err5xx: r.u("e5xx")}
	})
	if len(got) > 0 {
		f.s.dates = dateRows(got, time.Unix(now, 0).In(f.loc), p.Seconds, p.Row)
	}
	return err
}

// dateRows lists every row between now-seconds and now, oldest first, filling
// the ones without traffic. got is keyed by local date for day rows, else by
// the unix time a row starts at.
func dateRows(got map[string]dateRow, now time.Time, seconds, step int) []dateRow {
	first := now.Add(-time.Duration(seconds) * time.Second)
	var out []dateRow
	add := func(key, label string) {
		r := got[key]
		r.Label = label
		out = append(out, r)
	}
	if step >= day {
		y, m, d := first.Date()
		last := now.Format(time.DateOnly)
		for i, key := 0, ""; key < last; i++ { // noon: some DST days have no midnight
			t := time.Date(y, m, d+i, 12, 0, 0, 0, now.Location())
			key = t.Format(time.DateOnly)
			add(key, t.Format("Mon Jan 02"))
		}
	} else {
		label := "15:04"
		if seconds > 6*3600 {
			label = "Mon 15:04"
		}
		_, off := now.Zone()
		start := (first.Unix()+int64(off))/int64(step)*int64(step) - int64(off)
		for t := start; t <= now.Unix(); t += int64(step) {
			add(strconv.FormatInt(t, 10), time.Unix(t, 0).In(now.Location()).Format(label))
		}
	}
	out[0].Partial, out[len(out)-1].Partial = true, true
	return out
}

// latBuckets are the upper bounds (seconds) of the request_time heatmap;
// the last bucket is open-ended.
var latBuckets = [...]float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 0}

func (f *fetcher) latHeat() error {
	p := periods[f.s.view.period]
	var cond strings.Builder
	for i, ub := range latBuckets[:len(latBuckets)-1] {
		fmt.Fprintf(&cond, "request_time < %g, %d, ", ub, i)
	}
	var got [len(latBuckets)][]bucket
	now := f.now / 1000
	total := 0
	err := f.query(fmt.Sprintf("SELECT %s AS b, multiIf(%s%d) AS l, count() AS c",
		f.timelineKey(), cond.String(), len(latBuckets)-1)+f.period()+" GROUP BY b, l", func(r row) {
		now, total = max(now, r.i("b")), total+1
		if l := r.u("l"); l < uint64(len(got)) {
			got[l] = append(got[l], bucket{T: r.i("b"), Requests: r.u("c")})
		}
	})
	for l := range got {
		if total == 0 {
			break
		}
		for _, b := range fillBuckets(got[l], now, int64(p.Bucket), p.Seconds/p.Bucket) {
			f.s.latHeat[l] = append(f.s.latHeat[l], b.Requests)
		}
	}
	return err
}

// weekDays is the range of the weekday x hour heatmap: whole weeks, so that
// every weekday counts equally often.
func weekDays(period int) int { return max(1, periods[period].Seconds/(7*day)) * 7 }

func (f *fetcher) week() error {
	f.s.weekAt = time.Now()
	return f.query(fmt.Sprintf("SELECT toDayOfWeek(ts, 0, '%s') AS d, toHour(ts, '%s') AS h, count() AS c", f.tz(), f.tz())+
		f.from(strconv.Itoa(weekDays(f.s.view.period))+" DAY")+" GROUP BY d, h", func(r row) {
		if d, h := r.u("d"), r.u("h"); d >= 1 && d <= 7 && h < 24 {
			f.s.week[d-1][h] = r.u("c")
		}
	})
}

const errPctSQL = "round(100.0 * countIf(status >= 400) / count(), 1) AS err_pct"

// ips ranks clients by requests, or by failed requests only.
func (f *fetcher) ips(dst *[]ipRow, errorsOnly bool, limit int) error {
	cond := "1"
	if errorsOnly {
		cond = "status >= 400"
	}
	return f.query(fmt.Sprintf(`SELECT client_ip, any(country) AS cc, countIf(%[1]s) AS requests,
		uniqIf(path, %[1]s) AS paths, avgIf(request_time, %[1]s) AS avg_rt, %[2]s`, cond, errPctSQL)+
		f.period()+fmt.Sprintf(" GROUP BY client_ip HAVING requests > 0 ORDER BY requests DESC, client_ip LIMIT %d", limit), func(r row) {
		*dst = append(*dst, ipRow{IP: r["client_ip"], Country: r["cc"], Requests: r.u("requests"), Paths: r.u("paths"),
			AvgRT: r.f("avg_rt"), ErrPct: r.f("err_pct")})
	})
}

func (f *fetcher) countries() error {
	return f.query(`SELECT country, count() AS requests, uniq(client_ip) AS visitors, sum(bytes) AS total_bytes,
		quantile(0.95)(request_time) AS p95, `+errPctSQL+f.period()+
		" GROUP BY country ORDER BY requests DESC, country LIMIT 15", func(r row) {
		f.s.countries = append(f.s.countries, countryRow{Country: r["country"], Requests: r.u("requests"), Visitors: r.u("visitors"),
			Bytes: r.u("total_bytes"), P95RT: r.f("p95"), ErrPct: r.f("err_pct")})
	})
}

func (f *fetcher) latency() error {
	return f.query(`SELECT avg(request_time) AS avg_rt, max(request_time) AS max_rt,
		quantile(0.50)(request_time) AS p50, quantile(0.90)(request_time) AS p90,
		quantile(0.95)(request_time) AS p95, quantile(0.99)(request_time) AS p99,
		quantileIf(0.50)(upstream_time, upstream_time > 0) AS up50,
		quantileIf(0.90)(upstream_time, upstream_time > 0) AS up90,
		quantileIf(0.99)(upstream_time, upstream_time > 0) AS up99,
		avgIf(upstream_connect, upstream_connect > 0) AS uc_avg`+f.period(), func(r row) {
		f.s.latency = latencyStats{
			P50: r.f("p50"), P90: r.f("p90"), P95: r.f("p95"), P99: r.f("p99"), Avg: r.f("avg_rt"), Max: r.f("max_rt"),
			UP50: r.f("up50"), UP90: r.f("up90"), UP99: r.f("up99"), UCAvg: r.f("uc_avg"),
		}
	})
}

// costPaths ranks paths by summed request_time: where a speed-up pays off,
// unlike the average, which one slow request can top.
func (f *fetcher) costPaths() error { return f.paths(&f.s.costPaths, "1", "total") }

func (f *fetcher) errPaths() error { return f.paths(&f.s.errPaths, "status >= 400", "requests") }

func (f *fetcher) paths(dst *[]pathRow, cond, order string) error {
	return f.query(fmt.Sprintf(`SELECT %s AS p, countIf(%[2]s) AS requests, sumIf(request_time, %[2]s) AS total,
		quantileIf(0.95)(request_time, %[2]s) AS p95, maxIf(request_time, %[2]s) AS max_rt, %[3]s`, pathSQL, cond, errPctSQL)+
		f.period()+" GROUP BY p HAVING requests > 0 ORDER BY "+order+" DESC, p LIMIT 12", func(r row) {
		*dst = append(*dst, pathRow{Path: r["p"], Requests: r.u("requests"), Total: r.f("total"), P95RT: r.f("p95"),
			MaxRT: r.f("max_rt"), ErrPct: r.f("err_pct")})
	})
}

// scanMinPaths distinct failing paths from a client that gets mostly 4xx look
// like probing rather than a broken link.
const scanMinPaths = 5

func (f *fetcher) scanners() error {
	return f.query(fmt.Sprintf(`SELECT client_ip, any(country) AS cc,
		countIf(status >= 400 AND status < 500) AS requests, uniqIf(%s, status >= 400 AND status < 500) AS paths,
		anyIf(path, status >= 400 AND status < 500) AS sample, %s`, pathSQL, errPctSQL)+
		f.period()+fmt.Sprintf(" GROUP BY client_ip HAVING paths >= %d AND requests * 2 >= count() ORDER BY paths DESC, requests DESC LIMIT 10", scanMinPaths), func(r row) {
		f.s.scanners = append(f.s.scanners, scanRow{IP: r["client_ip"], Country: r["cc"], Sample: r["sample"],
			Requests: r.u("requests"), Paths: r.u("paths"), ErrPct: r.f("err_pct")})
	})
}
