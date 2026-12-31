package main

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ---------------------------------------------------------------- helpers --

const (
	cReset   = "\x1b[0m"
	cBold    = "\x1b[1m"
	cDim     = "\x1b[2m"
	cRed     = "\x1b[31m"
	cGreen   = "\x1b[32m"
	cYellow  = "\x1b[33m"
	cBlue    = "\x1b[34m"
	cMagenta = "\x1b[35m"
	cCyan    = "\x1b[36m"
	cReverse = "\x1b[7m"
	cGray    = "\x1b[90m"
	cWhite   = "\x1b[97m"
)

var blockChars = []rune{' ', '▁', '▂', '▃', '▄', '▅', '▆', '▇', '█'}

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
	default:
		return fmt.Sprintf("%.2fs", v)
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
	inEsc := false
	for _, r := range s {
		if inEsc {
			out.WriteRune(r)
			if r == 'm' {
				inEsc = false
			}
			continue
		}
		if r == 0x1b {
			inEsc = true
			out.WriteRune(r)
			continue
		}
		if printable >= max {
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

// hbar returns a ratio bar of width w with block characters.
func hbar(ratio float64, w int, color string) string {
	if w <= 0 {
		return ""
	}
	if ratio < 0 {
		ratio = 0
	}
	if ratio > 1 {
		ratio = 1
	}
	full := int(ratio * float64(w) * 8)
	bars := make([]rune, w)
	for i := 0; i < w; i++ {
		seg := full - i*8
		switch {
		case seg <= 0:
			bars[i] = ' '
		case seg >= 8:
			bars[i] = '█'
		default:
			bars[i] = blockChars[seg]
		}
	}
	if color == "" {
		return string(bars)
	}
	return color + string(bars) + cReset
}

func errColor(pct float64) string {
	switch {
	case pct >= 25:
		return cRed
	case pct >= 5:
		return cYellow
	default:
		return cGreen
	}
}

// statusColor: 2xx green, 3xx cyan, 4xx yellow, 5xx red.
func statusColor(code string) string {
	switch {
	case strings.HasPrefix(code, "2"):
		return cGreen
	case strings.HasPrefix(code, "3"):
		return cCyan
	case strings.HasPrefix(code, "4"):
		return cYellow
	case strings.HasPrefix(code, "5"):
		return cRed
	}
	return cWhite
}

func countryLabel(cc string) string {
	if cc == "" {
		return "·?·"
	}
	return cc
}

// ---------------------------------------------------------------- render ---

func (a *app) render(w, h int, cfg dashConfig) string {
	a.mu.Lock()
	defer a.mu.Unlock()

	// ---- header: title + time picker ----
	st := cGreen + "● connected" + cReset
	if !a.connOK {
		st = cRed + "● disconnected" + cReset
	}
	pausedTag := ""
	if a.paused {
		pausedTag = cYellow + " [PAUSED]" + cReset
	}
	var picker strings.Builder
	for i, p := range periods {
		if i == a.period {
			picker.WriteString(" " + cReverse + cBold + " " + p.Label + " " + cReset)
		} else {
			picker.WriteString(" " + cGray + " " + p.Label + " " + cReset)
		}
	}
	head := []string{
		cBold + " nginx-log-analytics " + cReset + cGray + "(" + esc(cfg.Database) + "." + esc(a.table) + ")" + cReset +
			"   " + st + cGray + "  updated " + a.updated.Format("15:04:05") + cReset + pausedTag,
		cGray + " Last" + cReset + picker.String(),
	}
	if a.lastErr != "" {
		head = append(head, cRed+" error: "+cReset+esc(a.lastErr))
	}

	// ---- scrollable page window ----
	page := a.page(w)
	a.viewH = maxInt(h-len(head)-3, 1) // header rule + footer rule + keys
	a.scroll = clampInt(a.scroll, 0, maxInt(len(page)-a.viewH, 0))
	end := minInt(a.scroll+a.viewH, len(page))
	pos := fmt.Sprintf(" %d-%d of %d ", a.scroll+1, end, len(page))

	lines := append(head, cGray+strings.Repeat("─", w)+cReset)
	lines = append(lines, page[a.scroll:end]...)
	for len(lines) < h-2 {
		lines = append(lines, "")
	}
	lines = append(lines,
		cGray+strings.Repeat("─", maxInt(w-len(pos)-2, 0))+pos+"──"+cReset,
		cGray+" [↑↓ jk wheel] scroll  [PgUp/PgDn space b] page  [g/G] top/end  [←/→ 1-7] time range  [r] refresh  [p] pause  [q] quit"+cReset)

	var b strings.Builder
	for i, l := range lines {
		b.WriteString(truncateANSI(l, w))
		b.WriteString("\x1b[K")
		if i < len(lines)-1 { // a newline after the bottom row would scroll the screen
			b.WriteString("\r\n")
		}
	}
	return b.String()
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func clampInt(v, lo, hi int) int {
	return maxInt(lo, minInt(v, hi))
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

// page lays out every panel top to bottom, Kibana-dashboard style; render
// shows a window of it.
func (a *app) page(w int) []string {
	d, o := a.data, a.data.overview
	total := o.Requests
	colW := w
	if w >= 90 {
		colW = (w - 3) / 2
	}
	var out []string
	add := func(lines ...string) { out = append(out, lines...) }
	line := func(format string, args ...any) { add(fmt.Sprintf(format, args...)) }

	// ---- metrics ----
	line(" Requests %s   Visitors %s   Countries %s   Volume %s   Avg %s rps   Peak %s req/min",
		cWhite+comma(o.Requests)+cReset, cWhite+comma(o.Visitors)+cReset,
		cWhite+comma(o.Countries)+cReset, cWhite+humanBytes(o.Bytes)+cReset,
		cWhite+fmt.Sprintf("%.1f", o.AvgRPS)+cReset, cWhite+comma(o.PeakMinute)+cReset)
	line(" Errors 4xx %s  5xx %s (%s)   Latency avg %s  p95 %s  p99 %s   Upstream avg %s on %.1f%% of traffic",
		cYellow+comma(o.Errors4xx)+cReset, cRed+comma(o.Errors5xx)+cReset,
		errColor(pctOf(o.Errors4xx+o.Errors5xx, total))+fmt.Sprintf("%.1f%%", pctOf(o.Errors4xx+o.Errors5xx, total))+cReset,
		cWhite+secs(o.AvgRT)+cReset, cWhite+secs(o.P95RT)+cReset, cWhite+secs(o.P99RT)+cReset,
		cWhite+secs(o.AvgUpstream)+cReset, pctOf(o.UpstreamReq, total))

	p := periods[a.period]
	bucketLabel := fmt.Sprintf("%ds", p.Bucket)
	switch {
	case p.Bucket%3600 == 0:
		bucketLabel = fmt.Sprintf("%dh", p.Bucket/3600)
	case p.Bucket%60 == 0:
		bucketLabel = fmt.Sprintf("%dm", p.Bucket/60)
	}
	add(section("FORECAST  "+cGray+"next "+bucketLabel+"  (4xx+5xx errors)", w)...)
	if d.period == a.period {
		renderForecast(line, d.traffic, w)
	} else {
		line(" %sWaiting for %s data%s", cGray, p.Label, cReset)
	}

	// ---- histograms over time ----
	add(section(fmt.Sprintf("TRAFFIC OVER TIME  %s(UTC, per %s bucket)", cGray, bucketLabel), w)...)
	req := make([]uint64, len(d.timeline))
	errs := make([]uint64, len(d.timeline))
	bts := make([]uint64, len(d.timeline))
	labels := make([]string, len(d.timeline))
	for i, bk := range d.timeline {
		req[i], errs[i], bts[i] = bk.Requests, bk.Errors, bk.Bytes
		if t := bk.Time; len(t) >= 19 {
			switch {
			case p.Bucket < 60:
				labels[i] = t[11:19]
			case p.Seconds <= 86400:
				labels[i] = t[11:16]
			default:
				labels[i] = t[5:16]
			}
		}
	}
	add(vchart("Requests", req, labels, w, 8, cCyan, comma)...)
	add(vchart("Errors (4xx+5xx)", errs, labels, w, 3, cRed, comma)...)
	add(vchart("Bandwidth", bts, labels, w, 3, cYellow, humanBytes)...)

	// ---- pies ----
	add(section("BREAKDOWN", w)...)
	status := []shareItem{{"2xx", o.Status2xx, cGreen}, {"3xx", o.Status3xx, cCyan}, {"4xx", o.Errors4xx, cYellow}, {"5xx", o.Errors5xx, cRed}}
	var ctry, methods, cache []shareItem
	for i, e := range d.countries {
		ctry = append(ctry, shareItem{countryLabel(esc(e.Country)), e.Requests, palette[i%len(palette)]})
	}
	for i, kv := range d.methods {
		methods = append(methods, shareItem{esc(kv.Key), kv.Value, palette[i%len(palette)]})
	}
	for i, kv := range d.cacheDist {
		cache = append(cache, shareItem{esc(kv.Key), kv.Value, palette[i%len(palette)]})
	}
	add(twoCol(pie("STATUS CLASSES", status, total, colW), pie("COUNTRIES", ctry, total, colW), colW, w)...)
	add(twoCol(pie("METHODS", methods, total, colW), pie("CACHE STATUS", cache, total, colW), colW, w)...)

	// ---- latency ----
	add(section("LATENCY  "+cGray+"(request_time — nginx total handling time)", w)...)
	renderLatency(line, d)
	latLabels := make([]string, len(d.latHist))
	for i := range latLabels {
		latLabels[i] = latLabel(i)
	}
	add(vchart("Response time histogram", d.latHist[:], latLabels, w, 6, cGreen, comma)...)
	add("", cBold+"Slowest paths (avg request_time)"+cReset)
	pathTable(line, d.slowPaths, cWhite)

	// ---- hour of day ----
	add(section(fmt.Sprintf("VISITS BY HOUR OF DAY  %s(timezone: %s)", cGray, esc(a.tz)), w)...)
	hours := make([]uint64, 24)
	hourLabels := make([]string, 24)
	for i, hh := range d.hours {
		hours[i], hourLabels[i] = hh.Requests, fmt.Sprintf("%02d", i)
	}
	add(vchart("Requests by hour", hours, hourLabels, w, 6, cCyan, comma)...)

	// ---- tables ----
	add(section("TOP SOURCE IPs  "+cGray+"(client_ip — the real visitor behind the CDN)", w)...)
	renderTopIPs(line, d, w)
	add(section("TOP COUNTRIES  "+cGray+"(offline GeoLite2 lookup of client_ip)", w)...)
	renderCountries(line, d, w)

	add(section("PATHS & STATUS CODES", w)...)
	var paths, codes []shareItem
	for _, kv := range d.topPaths {
		paths = append(paths, shareItem{esc(kv.Key), kv.Value, cCyan})
	}
	for _, kv := range d.statuses {
		codes = append(codes, shareItem{esc(kv.Key), kv.Value, statusColor(kv.Key)})
	}
	add(twoCol(shareBars("Top paths", paths, total, colW, 10), shareBars("Status codes", codes, total, colW, 15), colW, w)...)

	add(section("ERRORS  "+cGray+"(status >= 400)", w)...)
	renderErrors(line, d)
	add(section("LOAD", w)...)
	renderLoad(line, d, w, a)
	return out
}

// section is a full-width panel header.
func section(title string, w int) []string {
	return []string{"", cBold + "━━ " + title + " " + cReset + cGray +
		strings.Repeat("━", maxInt(w-visibleLen(title)-4, 0)) + cReset}
}

func forecastCount(value float64) string {
	if value > 0 && value < 1 {
		return "<1"
	}
	return comma(uint64(math.Round(value)))
}

func renderForecast(line func(string, ...any), t trafficAnalysis, w int) {
	if t.active < minActive {
		line(" %sActive buckets  %d of %d needed%s", cGray, t.active, minActive, cReset)
	} else {
		rate := 100 * t.errors / t.requests
		requests := cCyan + forecastCount(t.requests) + cReset
		errors := fmt.Sprintf("%s%s%s (%.2f%%)", errColor(rate), forecastCount(t.errors), cReset, rate)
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
		line(" %sNo error anomalies%s in %d buckets", cGreen, cReset, t.checked)
	default:
		line(" %sError anomalies%s  %d of %d · UTC", cBold, cReset, len(t.anomalies), t.checked)
		for i := len(t.anomalies) - 1; i >= max(0, len(t.anomalies)-3); i-- {
			a := t.anomalies[i]
			when := esc(a.Time)
			if len(when) == 19 {
				when = when[5:]
			}
			actual := pctOf(a.Errors, a.Requests)
			direction := cRed + "spike" + cReset
			if actual < 100*a.baseline {
				direction = cCyan + "drop " + cReset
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

func latLabel(i int) string {
	if i == len(latBuckets)-1 {
		return ">" + secs(latBuckets[i-1])
	}
	return "<" + secs(latBuckets[i])
}

// vchart is a titled vertical bar chart (histogram) w columns wide; labels[i]
// names vals[i] on the x axis. Few values become spaced bars; dense series
// are resampled to exactly the plot width, each column the mean of its values.
func vchart(title string, vals []uint64, labels []string, w, height int, color string, fmtV func(uint64) string) []string {
	const lw = 10
	out := []string{cBold + title + cReset}
	if len(vals) == 0 {
		return append(out, " "+cGray+"no data in this period"+cReset)
	}
	plotW := maxInt(w-lw-1, 10)
	cw, ncols := maxInt(plotW/len(vals), 1), plotW // cells per bar, columns
	if cw >= 3 {
		ncols = len(vals)
	} else {
		cw = 1
	}
	cols := make([]uint64, ncols)
	starts := make([]int, ncols) // first value index of each column
	var maxV uint64
	for c := range cols {
		lo := c * len(vals) / ncols
		hi := maxInt((c+1)*len(vals)/ncols, lo+1)
		var sum uint64
		for _, v := range vals[lo:hi] {
			sum += v
		}
		cols[c], starts[c] = sum/uint64(hi-lo), lo
		maxV = max(maxV, cols[c])
	}
	barW := cw
	if cw >= 3 {
		barW = cw - 1 // gap between wide bars
	}
	for row := height; row >= 1; row-- {
		var sb strings.Builder
		for _, c := range cols {
			level := 0.0
			if maxV > 0 {
				level = float64(c)/float64(maxV)*float64(height) - float64(row-1)
			}
			ch := string(blockChars[int(min(max(level, 0), 1)*8)])
			sb.WriteString(strings.Repeat(ch, barW) + strings.Repeat(" ", cw-barW))
		}
		y := ""
		switch row {
		case height:
			y = fmtV(maxV)
		case 1:
			y = "0"
		}
		out = append(out, cGray+padLeft(y, lw)+"│"+cReset+color+sb.String()+cReset)
	}
	// x axis: each label under the first column of its value, skipped where it would overlap
	axis := []rune(strings.Repeat(" ", ncols*cw))
	next := 0
	for c, i := range starts {
		l := labels[i]
		at, n := c*cw, utf8.RuneCountInString(l)
		if (c > 0 && starts[c-1] == i) || at < next || at+n > len(axis) {
			continue
		}
		copy(axis[at:], []rune(l))
		next = at + n + 2
	}
	return append(out, cGray+padLeft("", lw)+"└"+strings.Repeat("─", ncols*cw)+cReset,
		cGray+padLeft("", lw+1)+string(axis)+cReset)
}

type shareItem struct {
	label string
	v     uint64
	color string
}

var palette = []string{cCyan, cYellow, cGreen, cMagenta, cBlue, cRed}

// pie is a titled donut chart with a legend: the top 6 items are slices, the
// rest of total is "other". Half-block cells give two square pixels each.
func pie(title string, items []shareItem, total uint64, colW int) []string {
	const r = 7 // radius in pixels == height in rows
	out := []string{cBold + title + cReset}
	items = items[:minInt(len(items), r-1)]
	var shown uint64
	for _, it := range items {
		shown += it.v
	}
	total = max(total, shown) // panels are queried moments apart
	if total == 0 {
		return append(out, " "+cGray+"no data"+cReset)
	}
	if shown < total {
		items = append(items[:len(items):len(items)], shareItem{"other", total - shown, cGray})
	}
	ends := make([]float64, len(items)) // slice i ends at this fraction of the turn
	var acc uint64
	for i, it := range items {
		acc += it.v
		ends[i] = float64(acc) / float64(total)
	}
	slice := func(x, y int) int { // slice index, -1 outside the donut ring
		dx, dy := float64(x)+0.5-r, float64(y)+0.5-r
		if d := dx*dx + dy*dy; d > r*r || d < r*r/5 {
			return -1
		}
		f := math.Atan2(dx, -dy) / (2 * math.Pi) // clockwise from 12 o'clock
		if f < 0 {
			f++
		}
		for i, e := range ends {
			if f < e {
				return i
			}
		}
		return len(ends) - 1
	}
	lw := clampInt(colW-2*r-21, 4, 20)
	for row := 0; row < r; row++ {
		var sb strings.Builder
		for x := 0; x < 2*r; x++ {
			sb.WriteString(halfBlock(items, slice(x, 2*row), slice(x, 2*row+1)))
		}
		if row < len(items) {
			it := items[row]
			fmt.Fprintf(&sb, "  %s█%s %s %9s %5.1f%%", it.color, cReset, pad(trunc(it.label, lw), lw), comma(it.v), pctOf(it.v, total))
		}
		out = append(out, sb.String())
	}
	return out
}

// halfBlock draws one cell holding a top and bottom pixel (slice index or -1).
func halfBlock(items []shareItem, top, bot int) string {
	switch {
	case top < 0 && bot < 0:
		return " "
	case top == bot:
		return items[top].color + "█" + cReset
	case bot < 0:
		return items[top].color + "▀" + cReset
	case top < 0:
		return items[bot].color + "▄" + cReset
	}
	return items[top].color + bgOf(items[bot].color) + "▀" + cReset
}

// bgOf turns an SGR foreground color (30-37, 90-97) into its background twin.
func bgOf(fg string) string {
	n, _ := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(fg, "\x1b["), "m"))
	return fmt.Sprintf("\x1b[%dm", n+10)
}

// shareBars is a titled horizontal bar chart: count, % of total, bar scaled to the largest item.
func shareBars(title string, items []shareItem, total uint64, colW, n int) []string {
	out := []string{cBold + title + cReset}
	if len(items) == 0 {
		return append(out, " "+cGray+"no data"+cReset)
	}
	var maxV uint64
	for _, it := range items {
		maxV = max(maxV, it.v)
	}
	lw := clampInt(colW-29, 6, 24)
	barW := maxInt(colW-lw-19, 0)
	for i, it := range items {
		if i >= n {
			break
		}
		out = append(out, fmt.Sprintf(" %s %9s %5.1f%% %s", pad(trunc(it.label, lw), lw), comma(it.v),
			pctOf(it.v, total), hbar(pctOf(it.v, maxV)/100, barW, it.color)))
	}
	return out
}

// twoCol places panels side by side when there is room, else stacks them.
func twoCol(left, right []string, colW, w int) []string {
	out := []string{""}
	if colW == w {
		if right != nil {
			left = append(append(left, ""), right...)
		}
		return append(out, left...)
	}
	for i := 0; i < maxInt(len(left), len(right)); i++ {
		var l, r string
		if i < len(left) {
			l = left[i]
		}
		if i < len(right) {
			r = right[i]
		}
		l = truncateANSI(l, colW)
		out = append(out, l+strings.Repeat(" ", maxInt(colW-visibleLen(l), 0))+"   "+r)
	}
	return out
}

// ------------------------------------------------------------ table panels --

func renderTopIPs(line func(string, ...any), d snapshot, w int) {
	if len(d.topIPs) == 0 {
		line(" %sno data%s", cGray, cReset)
		return
	}
	var maxReq uint64
	for _, e := range d.topIPs {
		maxReq = max(maxReq, e.Requests)
	}
	line("  #  %-39s %-4s %10s %10s %8s %6s  %s", "IP", "CTRY", "REQUESTS", "PATHS", "AVG", "ERR%", "LOAD")
	for i, e := range d.topIPs {
		line(" %-3d%-40s %-4s %10s %10s %8s %s%5.1f%%%s  %s",
			i+1, esc(trunc(e.IP, 39)), countryLabel(esc(e.Country)),
			comma(e.Requests), comma(e.Visitors), secs(e.AvgRT), errColor(e.ErrPct), e.ErrPct, cReset,
			hbar(pctOf(e.Requests, maxReq)/100, maxInt(w-90, 8), cCyan))
	}
}

func renderCountries(line func(string, ...any), d snapshot, w int) {
	if len(d.countries) == 0 {
		line(" %sno data — is GEOIP_DB configured on the collector?%s", cGray, cReset)
		return
	}
	var maxReq uint64
	for _, e := range d.countries {
		maxReq = max(maxReq, e.Requests)
	}
	line("  #  %-5s %12s %10s %12s %8s %6s  %s", "CTRY", "REQUESTS", "VISITORS", "BYTES", "AVG", "ERR%", "LOAD")
	for i, e := range d.countries {
		line(" %-3d%-5s %s%12s%s %10s %12s %8s %s%5.1f%%%s  %s",
			i+1, countryLabel(esc(e.Country)),
			cCyan, comma(e.Requests), cReset,
			comma(e.Visitors), humanBytes(e.Bytes), secs(e.AvgRT), errColor(e.ErrPct), e.ErrPct, cReset,
			hbar(pctOf(e.Requests, maxReq)/100, maxInt(w-80, 8), cCyan))
	}
}

func renderLatency(line func(string, ...any), d snapshot) {
	l := d.latency
	line(" request  avg %s   p50 %s   p90 %s   p95 %s   p99 %s   max %s",
		cWhite+secs(l.Avg)+cReset, cWhite+secs(l.P50)+cReset, cWhite+secs(l.P90)+cReset,
		cWhite+secs(l.P95)+cReset, cWhite+secs(l.P99)+cReset, cRed+secs(l.Max)+cReset)
	line(" upstream p50 %s   p90 %s   p99 %s   avg connect %s",
		cWhite+secs(l.UP50)+cReset, cWhite+secs(l.UP90)+cReset, cWhite+secs(l.UP99)+cReset, cWhite+secs(l.UCAvg)+cReset)
	line("")
}

func pathTable(line func(string, ...any), rows []pathRow, color string) {
	if len(rows) == 0 {
		line(" %sno data%s", cGray, cReset)
		return
	}
	line("  %-58s %10s %8s %8s %6s", "PATH", "REQUESTS", "AVG", "MAX", "ERR%")
	for _, p := range rows {
		line("  %-58s %s%10s%s %8s %8s %5.1f%%",
			esc(trunc(p.Path, 58)), color, comma(p.Requests), cReset, secs(p.AvgRT), secs(p.MaxRT), p.ErrPct)
	}
}

func renderErrors(line func(string, ...any), d snapshot) {
	line("%sTop error paths%s", cBold, cReset)
	pathTable(line, d.errPaths, cYellow)
	line("")
	line("%sTop error source IPs%s", cBold, cReset)
	if len(d.errIPs) == 0 {
		line(" %sno data%s", cGray, cReset)
		return
	}
	line("  %-39s %-4s %10s %10s %8s %6s", "IP", "CTRY", "REQUESTS", "PATHS", "AVG", "ERR%")
	for _, e := range d.errIPs {
		line("  %-39s %-4s %s%10s%s %10s %8s %5.1f%%",
			esc(trunc(e.IP, 39)), countryLabel(esc(e.Country)), cYellow, comma(e.Requests), cReset,
			comma(e.Visitors), secs(e.AvgRT), e.ErrPct)
	}
}

func renderLoad(line func(string, ...any), d snapshot, w int, a *app) {
	o := d.overview
	line(" Average rate %s req/s over %s   Peak minute %s req/min at %s",
		cWhite+fmt.Sprintf("%.1f", o.AvgRPS)+cReset, cBold+periods[a.period].Label+cReset,
		cWhite+comma(o.PeakMinute)+cReset, esc(o.PeakMinuteAt))
	if o.PeakMinute > 0 {
		line(" Load factor (peak minute vs average minute): %.2fx", float64(o.PeakMinute)/(o.AvgRPS*60+0.0001))
	}
	line("")
	line("%sBusiest minutes%s", cBold, cReset)
	var maxM uint64
	for _, kv := range d.busiest {
		maxM = max(maxM, kv.Value)
	}
	for _, kv := range d.busiest {
		line(" %s %s%10s%s  %s", esc(kv.Key), cWhite, comma(kv.Value), cReset,
			hbar(pctOf(kv.Value, maxM)/100, minInt(w-40, 55), cYellow))
	}
	line("")
	line("%sBy method / scheme / host%s", cBold, cReset)
	n := maxInt(len(d.methods), maxInt(len(d.schemes), len(d.hosts)))
	for i := 0; i < n; i++ {
		m, sc, ho := "", "", ""
		if i < len(d.methods) {
			m = fmt.Sprintf("%-6s %10s", esc(d.methods[i].Key), comma(d.methods[i].Value))
		}
		if i < len(d.schemes) {
			sc = fmt.Sprintf("%-5s %10s", esc(d.schemes[i].Key), comma(d.schemes[i].Value))
		}
		if i < len(d.hosts) {
			ho = fmt.Sprintf("%-30s %10s", esc(trunc(d.hosts[i].Key, 30)), comma(d.hosts[i].Value))
		}
		line(" %s   %s   %s", pad(m, 20), pad(sc, 18), ho)
	}
}
