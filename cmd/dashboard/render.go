package main

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ---------------------------------------------------------------- helpers --

const (
	cReset  = "\x1b[0m"
	cBold   = "\x1b[1m"
	cDim    = "\x1b[2m"
	cRed    = "\x1b[31m"
	cGreen  = "\x1b[32m"
	cYellow = "\x1b[33m"
	cCyan   = "\x1b[36m"
	cGray   = "\x1b[90m"
	cWhite  = "\x1b[97m"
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

	var b strings.Builder
	line := func(format string, args ...any) {
		s := fmt.Sprintf(format, args...)
		b.WriteString(truncateANSI(s, w))
		b.WriteString("\x1b[K\r\n")
	}

	// ---- header ----
	st := cGreen + "● connected" + cReset
	if !a.connOK {
		st = cRed + "● disconnected" + cReset
	}
	pausedTag := ""
	if a.paused {
		pausedTag = cYellow + " [PAUSED]" + cReset
	}
	title := cBold + " nginx-log-analytics " + cReset + cGray + "(" + esc(cfg.Database) + "." + esc(a.table) + ") " + cReset
	right := fmt.Sprintf("%s period: %s%s%s  refresh: %s%s  %s",
		cGray,
		cBold, periods[a.period].Label, cReset,
		a.updated.Format("15:04:05"),
		pausedTag,
		st,
	)
	line("%s%s", title, right)
	line("%s", strings.Repeat("─", maxInt(w, 4)))

	if a.lastErr != "" {
		line("%s %s %s", cRed+"error:", cReset, esc(trunc(a.lastErr, w-10)))
	}

	avail := h - 4 // header(2) + footer(2)
	bodyFn := tabRenders[a.tab]
	bodyFn(&b, line, a.data, w, avail, a)

	// ---- footer ----
	line("%s", strings.Repeat("─", maxInt(w, 4)))
	line("%s%s", cGray,
		" [1-8] tabs  [←/→] period  [r] refresh  [p] pause  [q] quit ")
	return b.String()
}

func cResetW(b bool) string {
	if b {
		return cReset
	}
	return ""
}

type tabRender func(b *strings.Builder, line func(string, ...any), d snapshot, w, h int, a *app)

var tabRenders = [...]tabRender{renderOverview, renderTimeline, renderTopIPs, renderCountries, renderHours, renderLatency, renderStatus, renderLoad}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// ------------------------------------------------------------ tab: overview --

func renderOverview(b *strings.Builder, line func(string, ...any), d snapshot, w, h int, a *app) {
	o := d.overview
	line("%sPERIOD TOTALS%s", cBold, cReset)
	total := o.Requests
	// status mix bar
	line(" Requests %s   Visitors %s   Countries %s   Volume %s",
		cWhite+comma(o.Requests)+cReset, cWhite+comma(o.Visitors)+cReset,
		cWhite+comma(o.Countries)+cReset, cWhite+humanBytes(o.Bytes)+cReset)
	line(" Avg rate %s rps   Peak minute %s req @ %s   Errors %s4xx%s %s / %s5xx%s %s",
		cWhite+fmt.Sprintf("%.1f", o.AvgRPS)+cReset,
		cWhite+comma(o.PeakMinute)+cReset, o.PeakMinuteAt,
		cYellow, cReset, cWhite+comma(o.Errors4xx)+cReset,
		cRed, cReset, cWhite+comma(o.Errors5xx)+cReset)
	line(" Status mix: %s2xx %s (%.1f%%)%s  %s3xx %s (%.1f%%)%s  %s4xx %s (%.1f%%)%s  %s5xx %s (%.1f%%)%s",
		cGreen, comma(o.Status2xx), pctOf(o.Status2xx, total), cReset,
		cCyan, comma(o.Status3xx), pctOf(o.Status3xx, total), cReset,
		cYellow, comma(o.Errors4xx), pctOf(o.Errors4xx, total), cReset,
		cRed, comma(o.Errors5xx), pctOf(o.Errors5xx, total), cReset)
	line("")

	line("%sLATENCY & UPSTREAM%s", cBold, cReset)
	line(" Request time: avg %s  p95 %s  p99 %s      %s",
		cWhite+secs(o.AvgRT)+cReset, cWhite+secs(o.P95RT)+cReset, cWhite+secs(o.P99RT)+cReset, cGray+"(nginx handling time)"+cReset)
	line(" Upstream: avg %s over %s requests (%.1f%% of traffic)",
		cWhite+secs(o.AvgUpstream)+cReset, cWhite+comma(o.UpstreamReq)+cReset, pctOf(o.UpstreamReq, total))
	line("")

	// top 5 IPs and top 5 countries side by side
	line("%sTOP SOURCES (IP)%s          %sTOP COUNTRIES%s", cBold, cReset, cBold, cReset)
	for i := 0; i < 5; i++ {
		var l, r string
		if i < len(d.topIPs) {
			e := d.topIPs[i]
			l = fmt.Sprintf(" %-2d %-15s %s %s req", i+1, trunc(esc(e.IP), 15), countryLabel(e.Country), comma(e.Requests))
		}
		if i < len(d.countries) {
			e := d.countries[i]
			r = fmt.Sprintf("%-3s %s req", countryLabel(e.Country), comma(e.Requests))
		}
		line("%s   %s", pad(l, w/2), r)
	}
	renderHints(d, line, w)
}

func pctOf(v, total uint64) float64 {
	if total == 0 {
		return 0
	}
	return 100 * float64(v) / float64(total)
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func renderHints(d snapshot, line func(string, ...any), w int) {
	// busiest hour of day
	best := -1
	for i, hh := range d.hours {
		if best < 0 || hh.Requests > d.hours[best].Requests {
			best = i
		}
	}
	if best >= 0 && d.hours[best].Requests > 0 {
		line(" Busiest hour (dashboard tz): %s%02d:00–%02d:59%s with %s req", cWhite, best, best, cReset, comma(d.hours[best].Requests))
	}
}

// ----------------------------------------------------------- tab: timeline --

func renderTimeline(b *strings.Builder, line func(string, ...any), d snapshot, w, h int, a *app) {
	if len(d.timeline) == 0 {
		line(" %sno data in this period%s", cGray, cReset)
		return
	}
	chartH := h - 8
	if chartH < 3 {
		chartH = 3
	}
	var maxV uint64
	for _, bk := range d.timeline {
		if bk.Requests > maxV {
			maxV = bk.Requests
		}
	}
	labelW := 9
	plotW := w - labelW - 10
	if plotW < 10 {
		plotW = 10
	}
	// aggregate buckets if they don't fit
	step := 1
	if len(d.timeline) > plotW {
		step = (len(d.timeline) + plotW - 1) / plotW
	}
	var cols []bucket
	for i := 0; i < len(d.timeline); i += step {
		var agg bucket
		for j := i; j < i+step && j < len(d.timeline); j++ {
			agg.Requests += d.timeline[j].Requests
			agg.Errors += d.timeline[j].Errors
			agg.Visitors += d.timeline[j].Visitors
		}
		if agg.Time == "" {
			agg.Time = d.timeline[i].Time
		}
		cols = append(cols, agg)
		if agg.Requests > maxV {
			maxV = agg.Requests
		}
	}

	line("%sREQUESTS OVER TIME%s  %s%s%s  (%s bucket)%s", cBold, cReset, cGray, periods[a.period].Label, cReset, cGray, cReset)
	for row := chartH; row >= 1; row-- {
		frac := float64(row) / float64(chartH)
		var plot strings.Builder
		for _, c := range cols {
			f := 0.0
			if maxV > 0 {
				f = float64(c.Requests) / float64(maxV)
			}
			level := f / frac // 1.0 == full block at this row
			switch {
			case level >= 1:
				plot.WriteString("█")
			case level > 7.0/8.0:
				plot.WriteString("▇")
			case level > 6.0/8.0:
				plot.WriteString("▆")
			case level > 5.0/8.0:
				plot.WriteString("▅")
			case level > 4.0/8.0:
				plot.WriteString("▄")
			case level > 3.0/8.0:
				plot.WriteString("▃")
			case level > 2.0/8.0:
				plot.WriteString("▂")
			case level > 1.0/8.0:
				plot.WriteString("▁")
			default:
				plot.WriteString(" ")
			}
		}
		yLabel := ""
		switch row {
		case chartH:
			yLabel = comma(maxV)
		case 1:
			yLabel = "0"
		}
		line("%s│%s", cGray+padLeft(yLabel, labelW-1)+cReset, cCyan+plot.String()+cReset)
	}
	// x labels
	var xl strings.Builder
	labelEvery := maxInt(1, len(cols)/6)
	for i, c := range cols {
		if i%labelEvery == 0 {
			xl.WriteString(c.Time[5:16])
		} else {
			xl.WriteString(strings.Repeat(" ", 11))
		}
	}
	line("%s└%s %s", cGray, strings.Repeat("─", len(cols)), cGray+xl.String()+cReset)
	var totReq, totErr uint64
	for _, c := range cols {
		totReq += c.Requests
		totErr += c.Errors
	}
	line(" Total %s req  errors %s (%.1f%%)  visitors peak bucket %s",
		cWhite+comma(totReq)+cReset, cRed+comma(totErr)+cReset, pctOf(totErr, totReq), cWhite+comma(maxVis(d.timeline))+cReset)
}

func maxVis(tl []bucket) uint64 {
	var m uint64
	for _, bk := range tl {
		if bk.Visitors > m {
			m = bk.Visitors
		}
	}
	return m
}

// ------------------------------------------------------------- tab: top IPs --

func renderTopIPs(b *strings.Builder, line func(string, ...any), d snapshot, w, h int, a *app) {
	line("%sTOP SOURCE IPs%s  %s(client_ip — the real visitor behind the CDN)%s", cBold, cReset, cGray, cReset)
	if len(d.topIPs) == 0 {
		line(" %sno data%s", cGray, cReset)
		return
	}
	var maxReq uint64
	for _, e := range d.topIPs {
		if e.Requests > maxReq {
			maxReq = e.Requests
		}
	}
	line("  #  %-39s %-4s %10s %10s %8s %6s  %s", "IP", "CTRY", "REQUESTS", "PATHS", "AVG", "ERR%", "LOAD")
	for i, e := range d.topIPs {
		barW := w - 100
		if barW < 8 {
			barW = 8
		}
		ratio := 0.0
		if maxReq > 0 {
			ratio = float64(e.Requests) / float64(maxReq)
		}
		line(" %-3d%-40s %-4s %s%10s%s %10s %8s %5.1f%%  %s",
			i+1, esc(trunc(e.IP, 39)), countryLabel(e.Country),
			statusColor(""), comma(e.Requests), cReset,
			comma(e.Visitors), secs(e.AvgRT), e.ErrPct,
			hbar(ratio, barW, cCyan))
	}
}

// --------------------------------------------------------- tab: countries --

func renderCountries(b *strings.Builder, line func(string, ...any), d snapshot, w, h int, a *app) {
	line("%sTOP SOURCE COUNTRIES%s  %s(offline GeoLite2 lookup of client_ip)%s", cBold, cReset, cGray, cReset)
	if len(d.countries) == 0 {
		line(" %sno data — is GEOIP_DB configured on the collector?%s", cGray, cReset)
		return
	}
	var maxReq uint64
	for _, e := range d.countries {
		if e.Requests > maxReq {
			maxReq = e.Requests
		}
	}
	line("  #  %-5s %12s %10s %12s %8s %6s  %s", "CTRY", "REQUESTS", "VISITORS", "BYTES", "AVG", "ERR%", "LOAD")
	for i, e := range d.countries {
		barW := w - 80
		if barW < 8 {
			barW = 8
		}
		ratio := 0.0
		if maxReq > 0 {
			ratio = float64(e.Requests) / float64(maxReq)
		}
		line(" %-3d%-5s %s%12s%s %10s %12s %8s %5.1f%%  %s",
			i+1, countryLabel(esc(e.Country)),
			cCyan, comma(e.Requests), cReset,
			comma(e.Visitors), humanBytes(e.Bytes), secs(e.AvgRT), e.ErrPct,
			hbar(ratio, barW, cCyan))
	}
}

// -------------------------------------------------------------- tab: hours --

func renderHours(b *strings.Builder, line func(string, ...any), d snapshot, w, h int, a *app) {
	line("%sVISITS BY HOUR OF DAY%s  %s(timezone: %s)%s", cBold, cReset, cGray, esc(a.tz), cReset)
	var maxReq, maxVisv uint64
	for _, hh := range d.hours {
		if hh.Requests > maxReq {
			maxReq = hh.Requests
		}
		if hh.Visitors > maxVisv {
			maxVisv = hh.Visitors
		}
	}
	chartH := h - 12
	if chartH < 4 {
		chartH = 4
	}
	for row := chartH; row >= 1; row-- {
		var bars strings.Builder
		for _, hh := range d.hours {
			f := 0.0
			if maxReq > 0 {
				f = float64(hh.Requests) / float64(maxReq)
			}
			level := f / (float64(row) / float64(chartH))
			switch {
			case level >= 1:
				bars.WriteString("██")
			case level > 0.5:
				bars.WriteString("▓ ")
			case level > 0.125:
				bars.WriteString("░ ")
			default:
				bars.WriteString("  ")
			}
		}
		yLabel := ""
		switch row {
		case chartH:
			yLabel = comma(maxReq)
		case 1:
			yLabel = "0"
		}
		line("%s│%s", cGray+padLeft(yLabel, 9)+cReset, cCyan+bars.String()+cReset)
	}
	var x string
	for i := 0; i < 24; i++ {
		x += fmt.Sprintf("%-2d", i)
	}
	line("%s└─ hour %s%s", cGray, cGray+x+cReset, "")
	line(" Hour  %8s  %8s  %8s  %6s   %s", "REQUESTS", "VISITORS", "AVG TIME", "ERR%", "HEAT")
	for i := 0; i < 24; i++ {
		hh := d.hours[i]
		if hh.Requests == 0 {
			continue
		}
		heat := hbar(pctOf(hh.Requests, maxReq), 10, cYellow)
		line(" %02d:00 %s%8s%s  %8s  %8s  %5.1f%%   %s",
			i, cWhite, comma(hh.Requests), cReset, comma(hh.Visitors), secs(hh.AvgRT), hh.ErrPct, heat)
	}
}

// ----------------------------------------------------------- tab: latency --

func renderLatency(b *strings.Builder, line func(string, ...any), d snapshot, w, h int, a *app) {
	l := d.latency
	line("%sLATENCY (request_time — nginx total handling time)%s", cBold, cReset)
	line(" avg %s   p50 %s   p90 %s   p95 %s   p99 %s   max %s",
		cWhite+secs(l.Avg)+cReset, cWhite+secs(l.P50)+cReset, cWhite+secs(l.P90)+cReset,
		cWhite+secs(l.P95)+cReset, cWhite+secs(l.P99)+cReset, cRed+secs(l.Max)+cReset)
	line("")
	line("%sUPSTREAM LATENCY (application behind nginx)%s", cBold, cReset)
	line(" p50 %s   p90 %s   p99 %s   avg upstream connect %s",
		cWhite+secs(l.UP50)+cReset, cWhite+secs(l.UP90)+cReset, cWhite+secs(l.UP99)+cReset, cWhite+secs(l.UCAvg)+cReset)
	line("")
	line("%sSLOWEST PATHS (avg request_time)%s", cBold, cReset)
	line("  %-58s %10s %8s %8s %6s", "PATH", "REQUESTS", "AVG", "MAX", "ERR%")
	for i, p := range d.slowPaths {
		if i >= h-10 {
			break
		}
		line("  %-58s %s%10s%s %8s %8s %5.1f%%",
			esc(trunc(p.Path, 58)), cWhite, comma(p.Requests), cReset, secs(p.AvgRT), secs(p.MaxRT), p.ErrPct)
	}
	line("")
	line("%sCACHE STATUS (upstream_cache_status)%s", cBold, cReset)
	var maxC uint64
	for _, kv := range d.cacheDist {
		if kv.Value > maxC {
			maxC = kv.Value
		}
	}
	for _, kv := range d.cacheDist {
		col := cCyan
		switch kv.Key {
		case "MISS", "EXPIRED":
			col = cYellow
		case "direct":
			col = cGray
		}
		line(" %-10s %s%10s%s  %s", esc(kv.Key), cWhite, comma(kv.Value), cReset,
			hbar(pctOf(kv.Value, maxC), minInt(w-40, 50), col))
	}
}

// ------------------------------------------------------------ tab: status --

func renderStatus(b *strings.Builder, line func(string, ...any), d snapshot, w, h int, a *app) {
	line("%sSTATUS CODES%s", cBold, cReset)
	var maxS uint64
	for _, kv := range d.statuses {
		if kv.Value > maxS {
			maxS = kv.Value
		}
	}
	for _, kv := range d.statuses {
		line(" %s %s%10s%s  %s", statusColor(esc(kv.Key))+pad(esc(kv.Key), 4)+cReset,
			cWhite, comma(kv.Value), cReset,
			hbar(pctOf(kv.Value, maxS), minInt(w-30, 60), statusColor(esc(kv.Key))))
	}
	line("")
	line("%sTOP ERROR PATHS (status >= 400)%s", cBold, cReset)
	line("  %-58s %10s %8s %8s %6s", "PATH", "REQUESTS", "AVG", "MAX", "ERR%")
	for i, p := range d.errPaths {
		if i >= (h-8)/2 {
			break
		}
		line("  %-58s %s%10s%s %8s %8s %5.1f%%",
			esc(trunc(p.Path, 58)), cYellow, comma(p.Requests), cReset, secs(p.AvgRT), secs(p.MaxRT), p.ErrPct)
	}
	line("")
	line("%sTOP ERROR SOURCE IPs%s", cBold, cReset)
	line("  %-39s %-4s %10s %10s %8s %6s", "IP", "CTRY", "REQUESTS", "PATHS", "AVG", "ERR%")
	for i, e := range d.errIPs {
		if i >= (h-8)/2 {
			break
		}
		line("  %-39s %-4s %s%10s%s %10s %8s %5.1f%%",
			esc(trunc(e.IP, 39)), countryLabel(e.Country), cYellow, comma(e.Requests), cReset,
			comma(e.Visitors), secs(e.AvgRT), e.ErrPct)
	}
}

// -------------------------------------------------------------- tab: load --

func renderLoad(b *strings.Builder, line func(string, ...any), d snapshot, w, h int, a *app) {
	o := d.overview
	line("%sLOAD%s", cBold, cReset)
	line(" Average rate %s req/s over %s   Peak minute %s req/min at %s",
		cWhite+fmt.Sprintf("%.1f", o.AvgRPS)+cReset, cBold+periods[a.period].Label+cReset,
		cWhite+comma(o.PeakMinute)+cReset, o.PeakMinuteAt)
	if o.PeakMinute > 0 {
		line(" Load factor (peak minute vs average minute): %.2fx", float64(o.PeakMinute)/(o.AvgRPS*60+0.0001))
	}
	line("")

	line("%sBUSIEST MINUTES%s", cBold, cReset)
	var maxM uint64
	for _, kv := range d.busiest {
		if kv.Value > maxM {
			maxM = kv.Value
		}
	}
	for _, kv := range d.busiest {
		line(" %s %s%10s%s  %s", esc(kv.Key), cWhite, comma(kv.Value), cReset,
			hbar(pctOf(kv.Value, maxM), minInt(w-40, 55), cYellow))
	}
	line("")
	line("%sBY METHOD / SCHEME / HOST%s", cBold, cReset)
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
