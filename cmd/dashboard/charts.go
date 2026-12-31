package main

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Colors are xterm-256 indexes, whose RGB values are fixed (the 16 basic ones
// change with the terminal theme). They were checked for color blindness and
// for contrast on dark and light backgrounds. Text keeps the default ink.
// Each color has one meaning, always repeated by a label:
const (
	cAccent = "\x1b[38;5;33m"  // blue: amounts, successful requests
	cGray   = "\x1b[38;5;244m" // chrome, secondary text, neutral
	cWarn   = "\x1b[38;5;214m" // yellow: 4xx, elevated
	cCrit   = "\x1b[38;5;160m" // red: 5xx, bad
)

// bgOf turns a color above into the same background color.
func bgOf(fg string) string { return strings.Replace(fg, "[38;", "[48;", 1) }

var (
	lowerBlocks = []rune(" ▁▂▃▄▅▆▇█")
	leftBlocks  = []rune(" ▏▎▍▌▋▊▉█")
	shades      = []rune(" ░▒▓█") // blends into any background, so no light/dark ramps
)

type segment struct {
	v     uint64
	color string
}

// stackBar draws segments end to end, full scale = maxV, w cells wide, with a
// resolution of 1/8 cell. The result is padded to w.
func stackBar(segs []segment, maxV uint64, w int) string {
	if w <= 0 {
		return ""
	}
	if maxV == 0 {
		return strings.Repeat(" ", w)
	}
	ends := make([]int, len(segs)) // in eighths of a cell
	var acc uint64
	for i, s := range segs {
		acc += s.v
		ends[i] = min(int(math.Round(float64(acc)/float64(maxV)*float64(w*8))), w*8)
	}
	if acc > 0 && len(ends) > 0 && ends[len(ends)-1] == 0 {
		ends[len(ends)-1] = 1 // something is never drawn as nothing
	}
	at := func(pos int) int { // segment covering an eighth, len(segs) past the end
		for i, e := range ends {
			if pos < e {
				return i
			}
		}
		return len(segs)
	}
	var b strings.Builder
	style := ""
	for c := 0; c < w; c++ {
		i := at(c * 8)
		if i == len(segs) {
			b.WriteString(cReset + strings.Repeat(" ", w-c))
			return b.String()
		}
		next, n := at(c*8+7), min(ends[i]-c*8, 8)
		st := cReset + segs[i].color
		if n < 8 && next < len(segs) {
			st += bgOf(segs[next].color)
		}
		if st != style {
			b.WriteString(st)
			style = st
		}
		b.WriteRune(leftBlocks[n])
	}
	return b.String() + cReset
}

func hbar(v, maxV uint64, w int, color string) string {
	return stackBar([]segment{{v, color}}, maxV, w)
}

// columns maps n values onto a plot w cells wide: cw cells per column, and the
// value range [lo, hi) behind each column. Few values become wide bars, dense
// series are resampled to exactly the plot width.
func columns(n, w int) (cw int, spans [][2]int) {
	cw, cols := max(w/n, 1), w
	if cw >= 3 {
		cols = n
	} else {
		cw = 1
	}
	for c := 0; c < cols; c++ {
		lo := c * n / cols
		spans = append(spans, [2]int{lo, max((c+1)*n/cols, lo+1)})
	}
	return cw, spans
}

// mean rounds up, so that a few errors in a dense series do not vanish.
func mean(vals []uint64) uint64 {
	var sum uint64
	for _, v := range vals {
		sum += v
	}
	n := uint64(len(vals))
	return (sum + n - 1) / n
}

const axisW = 10 // width of the y-axis labels

// xAxis is the baseline plus labels, each under the first column of its value
// and skipped where it would overlap.
func xAxis(cw int, spans [][2]int, labels []string) []string {
	axis := []rune(strings.Repeat(" ", len(spans)*cw))
	next := 0
	for c, s := range spans {
		l := labels[s[0]]
		at, n := c*cw, utf8.RuneCountInString(l)
		if (c > 0 && spans[c-1][0] == s[0]) || at < next || at+n > len(axis) {
			continue
		}
		copy(axis[at:], []rune(l))
		next = at + n + 1
		if cw < 3 {
			next++
		}
	}
	return []string{cGray + padLeft("", axisW) + "└" + strings.Repeat("─", len(axis)) + cReset,
		cGray + padLeft("", axisW+1) + string(axis) + cReset}
}

func noData(title string) []string {
	return []string{cBold + title + cReset, " " + cGray + "no data in this period" + cReset}
}

// Marks for unusual error rates, in the errors chart and the forecast panel.
const (
	markSpike = cCrit + "▲" + cReset
	markDrop  = cGray + "▼" + cReset
)

const (
	nextGap = 2 // cells between a chart and its forecast
	nextW   = 4 // width of the forecast bar and its "next" label
)

// vchart is a titled column chart over time, w wide; labels[i] names vals[i]
// and marks[i], if any, is drawn above it. Dense series show the mean per
// column. The space at the end is for next, the forecast of the interval after
// the last one; it stays empty when next is negative (unknown).
func vchart(title string, vals []uint64, labels, marks []string, next float64, w, height int, color string, fmtV func(uint64) string) []string {
	if len(vals) == 0 {
		return noData(title)
	}
	cw, spans := columns(len(vals), max(w-axisW-1-nextGap-nextW, 10))
	cols := make([]uint64, len(spans))
	var maxV uint64
	for c, s := range spans {
		cols[c] = mean(vals[s[0]:s[1]])
		maxV = max(maxV, cols[c])
	}
	maxV = max(maxV, uint64(math.Ceil(max(next, 0))))
	barW := cw
	if cw >= 3 {
		barW = cw - 1 // gap between wide bars
	}
	head := cBold + title + cReset
	if next >= 0 {
		head += cGray + "   █ next: " + forecastText(next, fmtV) + cReset
	}
	out := []string{head}
	if strings.Join(marks, "") != "" {
		out[0] += "   " + markSpike + " unusual spike  " + markDrop + " unusual drop"
		out = append(out, padLeft("", axisW+1)+markRow(cw, spans, marks))
	}
	block := func(v float64, r int) string { // the part of a bar in row r
		level := 0.0
		if maxV > 0 {
			level = v/float64(maxV)*float64(height) - float64(r-1)
		}
		i := int(min(max(level, 0), 1) * 8)
		if r == 1 && v > 0 {
			i = max(i, 1) // little is not nothing
		}
		return string(lowerBlocks[i])
	}
	for r := height; r >= 1; r-- {
		var sb strings.Builder
		for _, v := range cols {
			sb.WriteString(strings.Repeat(block(float64(v), r), barW) + strings.Repeat(" ", cw-barW))
		}
		y := ""
		switch r {
		case height:
			y = fmtV(maxV)
		case 1:
			y = "0"
		}
		out = append(out, cGray+padLeft(y, axisW)+"│"+cReset+color+sb.String()+
			cGray+strings.Repeat(" ", nextGap)+strings.Repeat(block(next, r), nextW)+cReset)
	}
	axis := xAxis(cw, spans, labels)
	if next >= 0 {
		gap := cGray + strings.Repeat(" ", nextGap)
		axis[0] += gap + strings.Repeat("─", nextW) + cReset
		axis[1] += gap + "next" + cReset
	}
	return append(out, axis...)
}

// markRow puts each mark above the first column of its value.
func markRow(cw int, spans [][2]int, marks []string) string {
	var sb strings.Builder
	for c, s := range spans {
		mark := " "
		if c == 0 || spans[c-1][0] != s[0] {
			for _, m := range marks[s[0]:s[1]] {
				if m != "" && mark != markSpike { // a spike wins over a drop
					mark = m
				}
			}
		}
		sb.WriteString(mark + strings.Repeat(" ", cw-1))
	}
	return sb.String()
}

// heatmap shades vals[row][col] by amount (square-root scale, so quiet cells
// stay visible next to busy ones). right is a value printed after each row.
func heatmap(title string, rows []string, vals [][]uint64, labels, right []string, w int) []string {
	if len(vals) == 0 || len(vals[0]) == 0 {
		return noData(title)
	}
	cw, spans := columns(len(vals[0]), max(w-axisW-1-9, 10))
	cells := make([][]uint64, len(vals))
	var maxV uint64
	for r := range vals {
		for _, s := range spans {
			var sum uint64 // peak, not mean: a rare slow request must not round to nothing
			for _, v := range vals[r][s[0]:s[1]] {
				sum = max(sum, v)
			}
			cells[r] = append(cells[r], sum)
			maxV = max(maxV, sum)
		}
	}
	barW := cw
	if cw >= 3 {
		barW = cw - 1
	}
	out := []string{cBold + title + cReset + cGray + "   fewer " + cAccent + string(shades[1:]) + cGray + " more" + cReset}
	for r := range cells {
		var sb strings.Builder
		for _, v := range cells[r] {
			i := 0
			if v > 0 {
				i = 1 + int(math.Sqrt(float64(v)/float64(maxV))*3.999)
			}
			sb.WriteString(strings.Repeat(string(shades[i]), barW) + strings.Repeat(" ", cw-barW))
		}
		out = append(out, cGray+padLeft(rows[r], axisW)+"│"+cReset+cAccent+sb.String()+cReset+" "+padLeft(right[r], 8))
	}
	return append(out, xAxis(cw, spans, labels)...)
}

// spark is a one-line trend, w cells wide, scaled from zero to its maximum.
func spark(vals []float64, w int) string {
	if len(vals) == 0 || w <= 0 {
		return ""
	}
	cols := make([]float64, w)
	maxV := 0.0
	for c := range cols {
		lo := c * len(vals) / w
		hi := max((c+1)*len(vals)/w, lo+1)
		for _, v := range vals[lo:hi] {
			cols[c] += v / float64(hi-lo)
		}
		maxV = max(maxV, cols[c])
	}
	var b strings.Builder
	for _, v := range cols {
		i := 0
		if v > 0 {
			i = 1 + int(v/maxV*6.999)
		}
		b.WriteRune(lowerBlocks[i])
	}
	return cAccent + b.String() + cReset
}

// tile is one headline number with its change and trend.
type tile struct {
	label, value, delta string
	trend               []float64
}

// tiles lays tiles out in a grid that uses the full width.
func tiles(ts []tile, w int) []string {
	n := 2
	switch {
	case w >= 20*len(ts):
		n = len(ts)
	case w >= 60:
		n = 3
	}
	tw := w / n
	cell := func(s string) string {
		s = truncateANSI(s, tw-2)
		return " " + s + strings.Repeat(" ", max(tw-1-visibleLen(s), 0))
	}
	var out []string
	for i := 0; i < len(ts); i += n {
		var l1, l2, l3 string
		for _, t := range ts[i:min(i+n, len(ts))] {
			l1 += cell(cGray + t.label + cReset)
			l2 += cell(cBold + t.value + cReset + " " + t.delta)
			l3 += cell(spark(t.trend, tw-2))
		}
		if i > 0 {
			out = append(out, "")
		}
		out = append(out, l1, l2, l3)
	}
	return out
}

// delta describes a change against the previous period. upIsBad colors a rise
// red; otherwise the change is neutral. points compares two percentages.
func delta(now, prev float64, upIsBad, points bool) string {
	d, unit := now-prev, "pt"
	if !points {
		if prev == 0 {
			return ""
		}
		d, unit = 100*(now-prev)/prev, "%"
	}
	if math.Abs(d) < 0.05 {
		return cGray + "=" + cReset
	}
	arrow, color := "▲", cGray
	if d < 0 {
		arrow = "▼"
	} else if upIsBad {
		color = cCrit
	}
	s := strconv.FormatFloat(math.Abs(d), 'f', 1, 64)
	if math.Abs(d) >= 1000 {
		s = ">999"
	} else if math.Abs(d) >= 100 {
		s = strconv.FormatFloat(math.Abs(d), 'f', 0, 64)
	}
	return color + arrow + s + unit + cReset
}

type shareItem struct {
	label string
	v     uint64
	color string
}

func items(rows []kvRow, blank string) []shareItem {
	var out []shareItem
	for _, r := range rows {
		k := esc(r.Key)
		if k == "" || k == "-" {
			k = blank
		}
		out = append(out, shareItem{k, r.Value, cAccent})
	}
	return out
}

// rankBars is a titled ranking: amount, share of total, bar scaled to the largest item.
func rankBars(title string, items []shareItem, total uint64, colW int, fmtV func(uint64) string) []string {
	if len(items) == 0 {
		return noData(title)
	}
	out := []string{cBold + title + cReset}
	var maxV uint64
	for _, it := range items {
		maxV = max(maxV, it.v)
	}
	barW := clampInt(colW/3, 4, 40)
	lw := max(colW-barW-21, 6)
	for _, it := range items {
		out = append(out, fmt.Sprintf(" %s %10s %5.1f%% %s", pad(trunc(it.label, lw), lw), fmtV(it.v),
			min(pctOf(it.v, total), 100), hbar(it.v, maxV, barW, it.color)))
	}
	return out
}

// splitBar shows how one whole splits: a full-width bar and a legend.
func splitBar(title string, items []shareItem, w int) []string {
	var total uint64
	var segs []segment
	for _, it := range items {
		total += it.v
		segs = append(segs, segment{it.v, it.color})
	}
	if total == 0 {
		return noData(title)
	}
	legend := ""
	for _, it := range items {
		legend += fmt.Sprintf(" %s█%s %s %s (%.1f%%)  ", it.color, cReset, it.label, comma(it.v), pctOf(it.v, total))
	}
	return []string{cBold + title + cReset, " " + stackBar(segs, total, w-2), legend}
}

// dateHistogram is the horizontal requests-by-date histogram: one row per
// day/hour/..., the bar split into successful, 4xx and 5xx requests.
func dateHistogram(rows []dateRow, w int) []string {
	const title = "Requests by date"
	if len(rows) == 0 {
		return noData(title)
	}
	peak := 0
	for i, r := range rows {
		if r.Requests > rows[peak].Requests {
			peak = i
		}
	}
	barW := max(w-59, 8)
	out := []string{
		cBold + title + cReset + "   " + cAccent + "█" + cReset + " ok  " + cWarn + "█" + cReset + " 4xx  " + cCrit + "█" + cReset + " 5xx",
		cGray + fmt.Sprintf(" %-10s %s %11s %10s %6s", "", strings.Repeat(" ", barW), "REQUESTS", "VISITORS", "ERR%") + cReset}
	for i, r := range rows {
		ok := r.Requests - min(r.Err4xx+r.Err5xx, r.Requests)
		note := ""
		if i == peak && r.Requests > 0 {
			note = " ◀ peak"
		}
		if r.Partial { // the period starts or ends inside this row
			note += cGray + " (partial)" + cReset
		}
		out = append(out, fmt.Sprintf(" %-10s %s %11s %10s %5.1f%%%s", r.Label,
			stackBar([]segment{{ok, cAccent}, {r.Err4xx, cWarn}, {r.Err5xx, cCrit}}, rows[peak].Requests, barW),
			comma(r.Requests), comma(r.Visitors), pctOf(r.Err4xx+r.Err5xx, r.Requests), note))
	}
	return out
}
