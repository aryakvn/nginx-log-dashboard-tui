package main

import (
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// ---------------------------------------------------------------- helpers --

const (
	cReset   = "\x1b[0m"
	cBold    = "\x1b[1m"
	cReverse = "\x1b[7m"
)

func humanBytes(n uint64) string {
	f := float64(n)
	switch {
	case f >= 1<<50:
		return fmt.Sprintf("%.2f PiB", f/(1<<50))
	case f >= 1<<40:
		return fmt.Sprintf("%.2f TiB", f/(1<<40))
	case f >= 1<<30:
		return fmt.Sprintf("%.2f GiB", f/(1<<30))
	case f >= 1<<20:
		return fmt.Sprintf("%.2f MiB", f/(1<<20))
	case f >= 1<<10:
		return fmt.Sprintf("%.1f KiB", f/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

// bitRate is the average rate of n bytes over a time, in network units.
func bitRate(n uint64, seconds int) string {
	r := float64(n) * 8 / float64(max(seconds, 1))
	switch {
	case r >= 1e9:
		return fmt.Sprintf("%.2f Gbit/s", r/1e9)
	case r >= 1e6:
		return fmt.Sprintf("%.2f Mbit/s", r/1e6)
	}
	return fmt.Sprintf("%.1f kbit/s", r/1e3)
}

// statusName adds the meaning to a status code.
func statusName(code string) string {
	n, _ := strconv.Atoi(code)
	name := http.StatusText(n)
	switch n { // nginx's own codes
	case 444:
		name = "Closed Without Response"
	case 494:
		name = "Request Header Too Large"
	case 495:
		name = "SSL Certificate Error"
	case 496:
		name = "SSL Certificate Required"
	case 497:
		name = "HTTP Sent to HTTPS Port"
	case 499:
		name = "Client Closed Request"
	}
	return strings.TrimSpace(code + " " + name)
}

func comma(n uint64) string {
	s := fmt.Sprintf("%d", n)
	if len(s) <= 3 {
		return s
	}
	var parts []string
	for len(s) > 3 {
		parts = append([]string{s[len(s)-3:]}, parts...)
		s = s[:len(s)-3]
	}
	return s + "," + strings.Join(parts, ",")
}

// secs formats seconds as a human latency string.
func secs(v float64) string {
	switch {
	case v <= 0:
		return "-"
	case v < 0.001:
		return fmt.Sprintf("%.0fµs", v*1e6)
	case v < 1:
		return fmt.Sprintf("%.1fms", v*1000)
	case v < 60:
		return fmt.Sprintf("%.2fs", v)
	case v < 3600:
		return fmt.Sprintf("%.1fm", v/60)
	default:
		return fmt.Sprintf("%.1fh", v/3600)
	}
}

func trunc(s string, n int) string {
	if n <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	if n <= 1 {
		return string(r[:1])
	}
	return string(r[:n-1]) + "…"
}

func pad(s string, n int) string {
	if l := utf8.RuneCountInString(s); l < n {
		return s + strings.Repeat(" ", n-l)
	}
	return s
}

func padLeft(s string, n int) string {
	if l := utf8.RuneCountInString(s); l < n {
		return strings.Repeat(" ", n-l) + s
	}
	return s
}

// esc drops every control character (C0, DEL, C1 incl. U+009B CSI) so data
// can never inject terminal sequences; nginx escape=json \u00XX decodes back
// to raw controls.
func esc(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
}

// truncateANSI cuts s to max printable characters without breaking the
// layout: escape sequences are not counted and open colors are reset so the
// rest of the screen keeps its style.
func truncateANSI(s string, max int) string {
	if max <= 0 {
		return ""
	}
	printable := 0
	var out strings.Builder
	inEsc, styled := false, false
	for _, r := range s {
		if inEsc {
			out.WriteRune(r)
			if r == 'm' {
				inEsc = false
			}
			continue
		}
		if r == 0x1b {
			inEsc, styled = true, true
			out.WriteRune(r)
			continue
		}
		if printable >= max {
			if styled {
				out.WriteString(cReset)
			}
			break
		}
		out.WriteRune(r)
		printable++
	}
	if inEsc {
		out.WriteString("\x1b[0m")
	}
	return out.String()
}

// errColor marks an elevated error rate; a normal one needs no color.
func errColor(pct float64) string {
	switch {
	case pct >= 25:
		return cCrit
	case pct >= 5:
		return cWarn
	}
	return ""
}

func statusColor(code string) string {
	switch {
	case strings.HasPrefix(code, "2"):
		return cAccent
	case strings.HasPrefix(code, "4"):
		return cWarn
	case strings.HasPrefix(code, "5"):
		return cCrit
	}
	return cGray
}

// ---------------------------------------------------------------- render ---

func (a *app) render(w, h int, cfg dashConfig) string {
	a.mu.Lock()
	defer a.mu.Unlock()

	// ---- header: title + time picker ----
	st := "● connected"
	if !a.connOK {
		st = cCrit + "● disconnected" + cReset
	}
	updated := "never"
	if !a.updated.IsZero() {
		updated = a.updated.In(a.location()).Format("15:04:05")
	}
	pausedTag := ""
	if a.paused {
		pausedTag = cWarn + " [PAUSED]" + cReset
	}
	var picker strings.Builder
	pick := func(label string, on bool) {
		style := cGray
		if on {
			style = cReverse + cBold
		}
		picker.WriteString(" " + style + " " + label + " " + cReset)
	}
	picker.WriteString(cGray + " Last" + cReset)
	for i, p := range periods {
		pick(p.Label, i == a.view.period)
	}
	picker.WriteString(cGray + "   Traffic" + cReset)
	for i, t := range traffics {
		pick(t.Label, i == a.view.traffic)
	}
	if a.data.view != a.view { // the page still shows the previous selection
		picker.WriteString(cGray + "  loading…" + cReset)
	}
	head := []string{
		cBold + " nginx-log-analytics " + cReset + cGray + "(" + esc(cfg.Database) + "." + esc(a.table) + ")" + cReset +
			"   " + st + cGray + "  updated " + updated + cReset + pausedTag,
		picker.String(),
	}
	if a.view.path != "" || a.view.status != "" {
		filters := cGray + " Filter" + cReset
		if a.view.status != "" {
			filters += cGray + "  status " + cReset + cBold + a.view.statusLabel() + cReset
		}
		if a.view.path != "" {
			filters += cGray + "  path contains " + cReset + cBold + esc(a.view.path) + cReset
		}
		head = append(head, filters)
	}
	if a.lastErr != "" {
		head = append(head, cCrit+" error: "+cReset+esc(a.lastErr))
	}

	// ---- scrollable page window ----
	page := a.page(w)
	a.viewH = max(h-len(head)-3, 1) // header rule + footer rule + keys
	a.scroll = clampInt(a.scroll, 0, max(len(page)-a.viewH, 0))
	end := min(a.scroll+a.viewH, len(page))
	pos := fmt.Sprintf(" %d-%d of %d ", a.scroll+1, end, len(page))

	keys := cGray + " [↑↓ jk] scroll  [←→ 1-7] range  [f] traffic  [/] path  [s] status  [q] quit  [r] refresh  [p] pause  [PgUp/PgDn] page  [g/G] ends" + cReset
	if a.prompt != "" {
		label, hint := " Path contains: ", ""
		if a.prompt == "s" {
			label, hint = " Status: ", "504, or 5 for all 5xx  "
		}
		draft := []rune(esc(a.draft))
		draft = draft[max(len(draft)-max(w-len(label)-1, 0), 0):] // keep the end in view
		keys = cBold + label + cReset + string(draft) + cReverse + " " + cReset +
			cGray + "  " + hint + "[Enter] apply, empty removes the filter  [Esc] cancel" + cReset
	}

	lines := append(head, cGray+strings.Repeat("─", w)+cReset)
	lines = append(lines, page[a.scroll:end]...)
	for len(lines) < h-2 {
		lines = append(lines, "")
	}
	lines = append(lines,
		cGray+strings.Repeat("─", max(w-len(pos)-2, 0))+pos+"──"+cReset,
		keys)

	var b strings.Builder
	for i, l := range lines {
		l = truncateANSI(l, w)
		b.WriteString(l)
		if visibleLen(l) < w { // after a full line the cursor is still on its last cell
			b.WriteString("\x1b[K")
		}
		if i < len(lines)-1 { // a newline after the bottom row would scroll the screen
			b.WriteString("\r\n")
		}
	}
	return b.String()
}

// location is the display timezone.
func (a *app) location() *time.Location {
	loc, err := time.LoadLocation(a.tz)
	if err != nil {
		return time.UTC
	}
	return loc
}

func clampInt(v, lo, hi int) int {
	return max(lo, min(v, hi))
}

func pctOf(v, total uint64) float64 {
	if total == 0 {
		return 0
	}
	return 100 * float64(v) / float64(total)
}

// visibleLen counts printable runes, skipping ANSI sequences.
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

// ------------------------------------------------------------------ page ---

// page lays out every panel top to bottom: headline numbers, forecast, traffic
// over time, who is visiting, what they request, what is slow, what fails. render
// shows a window of it.
func (a *app) page(w int) []string {
	d, o, prev := a.data, a.data.overview, a.data.prev
	total := o.Requests
	p := periods[d.view.period]
	loc := a.location()
	colW := w
	if w >= 90 {
		colW = (w - 3) / 2
	}
	var out []string
	add := func(lines ...string) { out = append(out, lines...) }
	line := func(format string, args ...any) { add(fmt.Sprintf(format, args...)) }
	pair := func(left, right []string) { add(twoCol(left, right, colW, w)...) }

	// ---- headline numbers ----
	n := len(d.timeline)
	req, errs, bts := make([]uint64, n), make([]uint64, n), make([]uint64, n)
	recv, gateway := make([]uint64, n), make([]uint64, n)
	upP95, connP95 := make([]uint64, n), make([]uint64, n) // microseconds
	labels := make([]string, n)
	marks := make([]string, n)
	unusual := map[int64]string{}
	for _, e := range d.traffic.anomalies {
		unusual[e.T] = markDrop
		if e.spike() {
			unusual[e.T] = markSpike
		}
	}
	trends := make([][]float64, 6)
	for i, b := range d.timeline {
		req[i], errs[i], bts[i], marks[i] = b.Requests, b.Errors, b.Bytes, unusual[b.T]
		recv[i], gateway[i], upP95[i], connP95[i] = b.Received, b.Gateway, uint64(b.UpP95*1e6), uint64(b.ConnP95*1e6)
		for j, v := range []float64{float64(b.Requests), float64(b.Visitors), pctOf(b.Errors, b.Requests), b.P95,
			float64(b.Bytes), pctOf(b.Requests-min(b.Human, b.Requests), b.Requests)} {
			trends[j] = append(trends[j], v)
		}
		switch t := time.Unix(b.T, 0).In(loc); {
		case p.Bucket < 60:
			labels[i] = t.Format("15:04:05")
		case p.Seconds <= day:
			labels[i] = t.Format("15:04")
		default:
			labels[i] = t.Format("Jan 02 15:04")
		}
	}
	add("")
	add(tiles([]tile{
		{"REQUESTS", comma(o.Requests), delta(float64(o.Requests), float64(prev.Requests), false, false), trends[0]},
		{"VISITORS (IPs)", comma(o.Visitors), delta(float64(o.Visitors), float64(prev.Visitors), false, false), trends[1]},
		{"ERROR RATE", fmt.Sprintf("%.1f%%", o.errPct()), pointsDelta(o, prev, o.errPct(), prev.errPct(), true), trends[2]},
		{"P95 LATENCY", secs(o.P95RT), delta(o.P95RT, prev.P95RT, true, false), trends[3]},
		{"BANDWIDTH", humanBytes(o.Bytes), delta(float64(o.Bytes), float64(prev.Bytes), false, false), trends[4]},
		{"AUTOMATED", fmt.Sprintf("%.1f%%", o.autoPct()), pointsDelta(o, prev, o.autoPct(), prev.autoPct(), false), trends[5]},
	}, w)...)
	line(" %sChange is against the previous %s.%s", cGray, p.Label, cReset)
	if total > 0 {
		line(" Newest request %s%s%s ago, 95%% of requests stored within %s%s%s", cBold, secs(max(d.newestAge, 0.001)), cReset,
			cBold, secs(max(d.storeDelay, 0.001)), cReset)
	}

	// ---- forecast ----
	per := fmt.Sprintf("%ds", p.Bucket)
	if p.Bucket%3600 == 0 {
		per = fmt.Sprintf("%dh", p.Bucket/3600)
	} else if p.Bucket%60 == 0 {
		per = fmt.Sprintf("%dm", p.Bucket/60)
	}
	add(section("FORECAST  "+cGray+"next "+per+"  (4xx+5xx errors)", w)...)
	renderForecast(line, d.traffic, loc, w)

	// ---- traffic ----
	add(section(fmt.Sprintf("TRAFFIC  %s(%s, times in %s)", cGray, "last "+p.Label, esc(a.tz)), w)...)
	add(dateHistogram(d.dates, w)...)
	add("")
	nextReq, nextErr, nextBytes, nextRecv := d.traffic.requests, d.traffic.errors, d.traffic.bytes, d.traffic.received
	if d.traffic.active < minActive {
		nextReq, nextErr, nextBytes, nextRecv = -1, -1, -1, -1
	}
	add(vchart("Requests per "+per, req, labels, nil, nextReq, w, 6, cAccent, comma)...)
	add(vchart("Errors per "+per, errs, labels, marks, nextErr, w, 3, cCrit, comma)...)
	add(vchart("Sent per "+per, bts, labels, nil, nextBytes, w, 3, cAccent, humanBytes)...)
	add(vchart("Received per "+per, recv, labels, nil, nextRecv, w, 3, cAccent, humanBytes)...)

	// ---- network ----
	var received uint64
	for _, v := range recv {
		received += v
	}
	add(section("NETWORK  "+cGray+"(response bodies sent, whole requests received)", w)...)
	line(" Sent      %s%s%s average   %s%s%s in the busiest minute", cBold, bitRate(o.Bytes, p.Seconds), cReset, cBold, bitRate(d.peakOut, 60), cReset)
	line(" Received  %s%s%s average   %s%s%s in the busiest minute", cBold, bitRate(received, p.Seconds), cReset, cBold, bitRate(d.peakIn, 60), cReset)
	add("", cBold+"CDN edges"+cReset+cGray+"  (address connected to nginx; without a CDN, the visitor)"+cReset)
	groupTable(line, d.edges, "ADDRESS", total, w)
	add("", cBold+"Client networks"+cReset+cGray+"  (IPv4 /24, IPv6 /48)"+cReset)
	groupTable(line, d.networks, "NETWORK", total, w)
	add("")
	add(rankBars("Clients using most bandwidth", items(d.talkers, "(unknown)"), o.Bytes, w, humanBytes)...)

	// ---- visitors ----
	add(section("SOURCE COUNTRIES  "+cGray+"(GeoIP lookup of the visitor's IP)", w)...)
	renderCountries(line, d, w)
	add(section("DEVICES  "+cGray+"(detected from the user agent)", w)...)
	human := min(o.Human, total)
	pair(rankBars("Device type", items(d.devices, "other"), total, colW, comma),
		rankBars("Bots, scripts & apps  "+cGray+"(share of automated)", items(d.agents, "other"), total-human, colW, comma))
	pair(rankBars("Operating system  "+cGray+"(share of humans)", items(d.oses, "other"), human, colW, comma),
		rankBars("Browser  "+cGray+"(share of humans)", items(d.browsers, "other"), human, colW, comma))

	add(section(fmt.Sprintf("WHEN PEOPLE VISIT  %s(last %d days, %s)", cGray, weekDays(d.view.period), esc(a.tz)), w)...)
	add(weekHeatmap(d.week, w)...)

	add(section("TOP SOURCE IPs  "+cGray+"(the real visitor behind the CDN)", w)...)
	renderIPs(line, d.topIPs, w)

	// ---- content ----
	add(section("CONTENT  "+cGray+"(paths without query strings)", w)...)
	pair(rankBars("Most requested paths", items(d.topPaths, "(none)"), total, colW, comma),
		rankBars("Paths using most bandwidth", items(d.heavyPaths, "(none)"), o.Bytes, colW, humanBytes))
	pair(rankBars("Referring sites  "+cGray+"(own hosts excluded)", items(d.referrers, "(none)"), total, colW, comma),
		rankBars("Cache"+cacheHitRate(d.cacheDist), items(d.cacheDist, "not cached"), total, colW, comma))
	pair(rankBars("Methods", items(d.methods, "(malformed)"), total, colW, comma),
		rankBars("Protocols", items(d.protocols, "(malformed)"), total, colW, comma))
	add("", cBold+"Hosts"+cReset)
	groupTable(line, d.hosts, "HOST", total, w)

	// ---- latency ----
	add(section("LATENCY  "+cGray+"(request_time — nginx total handling time)", w)...)
	renderLatency(line, d)
	add(latencyHeatmap(d, labels, w)...)
	add("", cBold+"Where the time goes"+cReset+cGray+"  (paths by summed request_time)"+cReset)
	pathTable(line, d.costPaths, w, true)

	// ---- upstream ----
	var failed uint64
	for _, v := range gateway {
		failed += v
	}
	add(section("UPSTREAM  "+cGray+"(the servers behind nginx)", w)...)
	line(" Handles %s%.1f%%%s of requests, %s%s%s on average   Gateway errors %s%s%s",
		cBold, pctOf(o.UpstreamReq, total), cReset, cBold, secs(o.AvgUpstream), cReset, cBold, comma(failed), cReset)
	add("")
	add(vchart("Gateway errors per "+per+"  "+cReset+cGray+"(502, 503, 504)", gateway, labels, nil, -1, w, 3, cCrit, comma)...)
	add(vchart("Response time p95 per "+per, upP95, labels, nil, -1, w, 3, cAccent, micros)...)
	add(vchart("Connect time p95 per "+per+"  "+cReset+cGray+"(new connections only)", connP95, labels, nil, -1, w, 3, cAccent, micros)...)

	// ---- errors ----
	add(section("ERRORS  "+cGray+"(status >= 400)", w)...)
	other := total - min(o.Status2xx+o.Status3xx+o.Errors4xx+o.Errors5xx, total)
	classes := []shareItem{{"2xx", o.Status2xx, cAccent}, {"3xx", o.Status3xx, cGray}, {"4xx", o.Errors4xx, cWarn}, {"5xx", o.Errors5xx, cCrit}}
	if other > 0 {
		classes = append(classes, shareItem{"other", other, cGray})
	}
	add(splitBar("Status classes", classes, w)...)
	codes := items(d.statuses, "?")
	for i := range codes {
		codes[i].color = statusColor(codes[i].label)
		codes[i].label = statusName(codes[i].label)
	}
	add("")
	add(rankBars("Status codes", codes, total, colW, comma)...)
	add("", cBold+"Paths with most errors"+cReset)
	pathTable(line, d.errPaths, w, false)
	add("", cBold+"Clients with most errors"+cReset)
	renderIPs(line, d.errIPs, w)
	add("", cBold+"Likely scanners"+cReset+cGray+fmt.Sprintf("  (clients answered mostly 4xx, on %d or more different paths)", scanMinPaths)+cReset)
	renderScanners(line, d.scanners)

	// ---- load ----
	add(section("LOAD", w)...)
	line(" Average %s%.1f%s req/s", cBold, o.AvgRPS, cReset)
	if len(d.busiest) > 0 && o.AvgRPS > 0 {
		line(" Busiest minute is %.1f times the average minute", float64(d.busiest[0].Value)/(o.AvgRPS*60))
	}
	add("")
	add(rankBars("Busiest minutes", items(d.busiest, "?"), total, colW, comma)...)
	return out
}

// pointsDelta compares two percentages, if there was traffic to compare with.
func pointsDelta(o, prev overview, now, before float64, upIsBad bool) string {
	if o.Requests == 0 || prev.Requests == 0 {
		return ""
	}
	return delta(now, before, upIsBad, true)
}

// section is a full-width panel header.
func section(title string, w int) []string {
	return []string{"", cBold + "━━ " + title + " " + cReset + cGray +
		strings.Repeat("━", max(w-visibleLen(title)-4, 0)) + cReset}
}

// twoCol places panels side by side when there is room, else stacks them.
func twoCol(left, right []string, colW, w int) []string {
	out := []string{""}
	if colW == w {
		return append(append(append(out, left...), ""), right...)
	}
	for i := 0; i < max(len(left), len(right)); i++ {
		var l, r string
		if i < len(left) {
			l = left[i]
		}
		if i < len(right) {
			r = right[i]
		}
		l = truncateANSI(l, colW)
		out = append(out, l+strings.Repeat(" ", max(colW-visibleLen(l), 0))+"   "+r)
	}
	return out
}

// ------------------------------------------------------------------ panels --

func forecastText(value float64, fmtV func(uint64) string) string {
	if value > 0 && value < 1 {
		return "<1"
	}
	return fmtV(uint64(math.Round(value)))
}

func renderForecast(line func(string, ...any), t trafficAnalysis, loc *time.Location, w int) {
	if t.active < minActive {
		line(" %sActive buckets  %d of %d needed%s", cGray, t.active, minActive, cReset)
	} else {
		rate := 100 * t.errors / t.requests
		requests := cBold + forecastText(t.requests, comma) + cReset
		errors := fmt.Sprintf("%s%s%s (%.2f%%)", cBold+errColor(rate), forecastText(t.errors, comma), cReset, rate)
		summary := fmt.Sprintf(" Requests %s   Errors %s", requests, errors)
		if visibleLen(summary) > w {
			line(" Requests %s", requests)
			line(" Errors   %s", errors)
		} else {
			line("%s", summary)
		}
	}

	switch {
	case t.checked == 0:
		line(" %sError anomalies · waiting for history%s", cGray, cReset)
	case len(t.anomalies) == 0:
		line(" No error anomalies in %d buckets", t.checked)
	default:
		line(" %sError anomalies%s  %d of %d", cBold, cReset, len(t.anomalies), t.checked)
		for i := len(t.anomalies) - 1; i >= max(0, len(t.anomalies)-3); i-- {
			a := t.anomalies[i]
			when := time.Unix(a.T, 0).In(loc).Format("Jan 02 15:04:05")
			actual := pctOf(a.Errors, a.Requests)
			direction := markSpike + " spike"
			if !a.spike() {
				direction = markDrop + " drop "
			}
			rates := fmt.Sprintf("%.2f%% vs %.2f%% usual", actual, 100*a.baseline)
			counts := fmt.Sprintf("%s/%s errors", comma(a.Errors), comma(a.Requests))
			summary := fmt.Sprintf(" %s  %s  %s", when, direction, counts)
			if visibleLen(summary)+len(rates)+2 > w {
				line("%s", summary)
				line("   %s", rates)
			} else {
				line("%s  %s", summary, rates)
			}
		}
	}
}

func latencyHeatmap(d snapshot, labels []string, w int) []string {
	var rows, right []string
	var vals [][]uint64
	var total uint64
	sums := make([]uint64, len(latBuckets))
	for i, r := range d.latHeat {
		for _, v := range r {
			sums[i] += v
		}
		total += sums[i]
	}
	if total == 0 {
		return noData("Response times over time")
	}
	for i := len(latBuckets) - 1; i >= 0; i-- { // slowest on top
		label := ">" + secs(latBuckets[max(i-1, 0)])
		if i < len(latBuckets)-1 {
			label = "<" + secs(latBuckets[i])
		}
		rows, vals = append(rows, label), append(vals, d.latHeat[i])
		right = append(right, fmt.Sprintf("%.1f%%", pctOf(sums[i], total)))
	}
	if len(labels) != len(vals[0]) { // fetched a bucket apart
		labels = append(labels, make([]string, len(vals[0]))...)
	}
	return heatmap("Response times over time", rows, vals, labels, right, w)
}

func weekHeatmap(week [7][24]uint64, w int) []string {
	var vals [][]uint64
	var right, hours []string
	var total uint64
	for d := range week {
		var sum uint64
		for _, v := range week[d] {
			sum += v
		}
		total += sum
		vals, right = append(vals, week[d][:]), append(right, compact(sum))
	}
	if total == 0 {
		return noData("Requests by weekday and hour")
	}
	for h := 0; h < 24; h++ {
		hours = append(hours, fmt.Sprintf("%02d", h))
	}
	return heatmap("Requests by weekday and hour", []string{"Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"}, vals, hours, right, w)
}

// compact is a short count: 950, 12.3k, 4.5M.
func compact(n uint64) string {
	switch {
	case n >= 1e9:
		return fmt.Sprintf("%.1fG", float64(n)/1e9)
	case n >= 1e6:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 1e4:
		return fmt.Sprintf("%.1fk", float64(n)/1e3)
	}
	return comma(n)
}

func errCell(pct float64) string { return fmt.Sprintf("%s%5.1f%%%s", errColor(pct), pct, cReset) }

func micros(v uint64) string { return secs(float64(v) / 1e6) }

// cacheHitRate is a title suffix: requests answered from the cache, among
// those that went through it.
func cacheHitRate(rows []kvRow) string {
	var hit, all uint64
	for _, r := range rows {
		switch r.Key {
		case "not cached":
			continue
		case "HIT", "STALE", "UPDATING", "REVALIDATED":
			hit += r.Value
		}
		all += r.Value
	}
	if all == 0 {
		return ""
	}
	return fmt.Sprintf("  %s(hit rate %.1f%%)", cGray, pctOf(hit, all))
}

func groupTable(line func(string, ...any), rows []groupRow, name string, total uint64, w int) {
	if len(rows) == 0 {
		line(" %sno data in this period%s", cGray, cReset)
		return
	}
	lw := clampInt(w-76, 17, 39) // 17 fits 80 columns
	line(" %s%-*s %10s %6s %9s %10s %8s %6s %6s%s", cGray, lw, name, "REQUESTS", "SHARE", "VISITORS", "SENT", "P95", "4XX%", "5XX%", cReset)
	for _, e := range rows { // the first row is the largest
		key := esc(e.Key)
		if key == "" {
			key = "(none)"
		}
		line(" %s %10s %5.1f%% %9s %10s %8s %s %s  %s", pad(trunc(key, lw), lw), comma(e.Requests), min(pctOf(e.Requests, total), 100),
			comma(e.Visitors), humanBytes(e.Bytes), secs(e.P95RT), errCell(e.Pct4xx), errCell(e.Pct5xx),
			hbar(e.Requests, rows[0].Requests, max(w-lw-66, 8), cAccent))
	}
}

func renderCountries(line func(string, ...any), d snapshot, w int) {
	if len(d.countries) == 0 {
		line(" %sno data in this period%s", cGray, cReset)
		return
	}
	var maxReq uint64
	for _, e := range d.countries {
		maxReq = max(maxReq, e.Requests)
	}
	total := d.overview.Requests
	line(" %s%-24s %10s %6s %9s %10s %8s %6s%s", cGray, "COUNTRY", "REQUESTS", "SHARE", "VISITORS", "BYTES", "P95", "ERR%", cReset)
	for _, e := range d.countries {
		color := cAccent
		if e.Country == "" {
			color = cGray
		}
		line(" %s %10s %5.1f%% %9s %10s %8s %s  %s", pad(trunc(countryLabel(esc(e.Country)), 24), 24),
			comma(e.Requests), min(pctOf(e.Requests, total), 100), comma(e.Visitors), humanBytes(e.Bytes), secs(e.P95RT), errCell(e.ErrPct),
			hbar(e.Requests, maxReq, max(w-84, 8), color))
	}
	if len(d.countries) == 1 && d.countries[0].Country == "" {
		line(" %sNo country is known: check GEOIP_DB on the collector. Rows stored without a country stay unknown.%s", cGray, cReset)
	}
}

func renderIPs(line func(string, ...any), rows []ipRow, w int) {
	if len(rows) == 0 {
		line(" %sno data in this period%s", cGray, cReset)
		return
	}
	var maxReq uint64
	for _, e := range rows {
		maxReq = max(maxReq, e.Requests)
	}
	line(" %s%-39s %-18s %10s %8s %8s %6s%s", cGray, "IP", "COUNTRY", "REQUESTS", "PATHS", "AVG", "ERR%", cReset)
	for _, e := range rows {
		line(" %s %s %10s %8s %8s %s  %s", pad(esc(trunc(e.IP, 39)), 39), pad(trunc(countryLabel(esc(e.Country)), 18), 18),
			comma(e.Requests), comma(e.Paths), secs(e.AvgRT), errCell(e.ErrPct),
			hbar(e.Requests, maxReq, max(w-99, 8), cAccent))
	}
}

func renderScanners(line func(string, ...any), rows []scanRow) {
	if len(rows) == 0 {
		line(" %snone in this period%s", cGray, cReset)
		return
	}
	line(" %s%-39s %-18s %9s %10s %6s  %s%s", cGray, "IP", "COUNTRY", "4XX PATHS", "4XX REQS", "ERR%", "EXAMPLE", cReset)
	for _, e := range rows {
		line(" %s %s %9s %10s %s  %s", pad(esc(trunc(e.IP, 39)), 39), pad(trunc(countryLabel(esc(e.Country)), 18), 18),
			comma(e.Paths), comma(e.Requests), errCell(e.ErrPct), esc(e.Sample))
	}
}

func renderLatency(line func(string, ...any), d snapshot) {
	l := d.latency
	b := func(v float64) string { return cBold + secs(v) + cReset }
	line(" request   avg %s   p50 %s   p90 %s   p95 %s   p99 %s   max %s", b(l.Avg), b(l.P50), b(l.P90), b(l.P95), b(l.P99), b(l.Max))
	line(" upstream  p50 %s   p90 %s   p99 %s   connect avg %s", b(l.UP50), b(l.UP90), b(l.UP99), b(l.UCAvg))
	line("")
}

// pathTable lists paths; byTime adds each path's share of all handling time.
func pathTable(line func(string, ...any), rows []pathRow, w int, byTime bool) {
	if len(rows) == 0 {
		line(" %sno data in this period%s", cGray, cReset)
		return
	}
	lw := clampInt(w-60, 20, 60)
	head := fmt.Sprintf(" %-*s %10s %8s %8s %6s", lw, "PATH", "REQUESTS", "P95", "MAX", "ERR%")
	var maxT float64
	for _, p := range rows {
		maxT = max(maxT, p.Total)
	}
	if byTime {
		head += "  TOTAL TIME"
	}
	line("%s%s%s", cGray, head, cReset)
	for _, p := range rows {
		bar := ""
		if byTime {
			bar = fmt.Sprintf(" %8s %s", secs(p.Total), hbar(uint64(p.Total*1000), max(uint64(maxT*1000), 1), 12, cAccent))
		}
		line(" %s %10s %8s %8s %s%s", pad(esc(trunc(p.Path, lw)), lw), comma(p.Requests), secs(p.P95RT), secs(p.MaxRT), errCell(p.ErrPct), bar)
	}
}
