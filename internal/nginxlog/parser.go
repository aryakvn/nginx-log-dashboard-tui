// Package nginxlog parses the `json_all` nginx log format (see
// nginx/nginx-log-format.conf) into rows ready for ClickHouse.
package nginxlog

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
	"time"
)

// Raw is the nginx JSON line as emitted by log_format json_all.
type Raw struct {
	Time                 string `json:"time"`
	RemoteAddr           string `json:"remote_addr"`
	XForwardedFor        string `json:"x_forwarded_for"`
	Request              string `json:"request"`
	Status               string `json:"status"`
	BodyBytesSent        string `json:"body_bytes_sent"`
	RequestLength        string `json:"request_length"`
	RequestTime          string `json:"request_time"`
	UpstreamResponseTime string `json:"upstream_response_time"`
	UpstreamConnectTime  string `json:"upstream_connect_time"`
	UpstreamCacheStatus  string `json:"upstream_cache_status"`
	HTTPHost             string `json:"http_host"`
	HTTPReferer          string `json:"http_referer"`
	HTTPUserAgent        string `json:"http_user_agent"`
	ServerName           string `json:"server_name"`
	Scheme               string `json:"scheme"`
}

// TSLayout is the format of Row.TS (always UTC).
const TSLayout = "2006-01-02 15:04:05.000"

// Row is one ClickHouse row. Field names/tags match the nginx.logs columns.
type Row struct {
	TS              string  `json:"ts"` // UTC, see TSLayout
	ClientIP        string  `json:"client_ip"`
	CDNIP           string  `json:"cdn_ip"`
	Country         string  `json:"country"`
	Method          string  `json:"method"`
	Path            string  `json:"path"`
	Protocol        string  `json:"protocol"`
	Status          uint16  `json:"status"`
	Bytes           uint64  `json:"bytes"`
	RequestLength   uint64  `json:"request_length"`
	RequestTime     float32 `json:"request_time"`     // nginx total handling time
	UpstreamTime    float32 `json:"upstream_time"`    // max upstream_response_time
	UpstreamConnect float32 `json:"upstream_connect"` // max upstream_connect_time
	CacheStatus     string  `json:"cache_status"`
	Referer         string  `json:"referer"`
	UserAgent       string  `json:"user_agent"`
	Host            string  `json:"host"`
	ServerName      string  `json:"server_name"`
	Scheme          string  `json:"scheme"`
}

// StripSyslogPrefix removes the RFC3164/5424 header nginx prepends when
// logging to syslog (UDP mode): "<PRI>Oct 12 10:00:00 host tag: {json}".
// The JSON record starts at the first '{' before any quote-escaped braces...
// since escape=json never emits a raw '{' inside strings, the first '{' in
// the message is the start of the JSON object.
func StripSyslogPrefix(line string) string {
	if strings.HasPrefix(line, "<") {
		if i := strings.IndexByte(line, '{'); i >= 0 {
			return line[i:]
		}
		return ""
	}
	return line
}

// Parse converts one raw line into a Row. The caller fills in Country.
func Parse(line string) (*Row, error) {
	line = strings.TrimSpace(line)
	if line == "" {
		return nil, fmt.Errorf("empty line")
	}
	var raw Raw
	if err := json.Unmarshal([]byte(line), &raw); err != nil {
		return nil, fmt.Errorf("json: %w", err)
	}

	r := &Row{
		CDNIP:         raw.RemoteAddr,
		CacheStatus:   dash(raw.UpstreamCacheStatus),
		Referer:       raw.HTTPReferer,
		UserAgent:     raw.HTTPUserAgent,
		Host:          raw.HTTPHost,
		ServerName:    raw.ServerName,
		Scheme:        dash(raw.Scheme),
		Status:        uint16(parseUint(raw.Status)),
		Bytes:         parseUint(raw.BodyBytesSent),
		RequestLength: parseUint(raw.RequestLength),
	}

	// Timestamps: nginx $time_iso8601 is RFC3339-ish; normalise to UTC.
	// An empty ts would make ClickHouse reject the whole batch, so fall back
	// to receive time.
	t, ok := parseTime(raw.Time)
	if !ok {
		t = time.Now()
	}
	r.TS = t.UTC().Format(TSLayout)

	// Client resolution (CDN-aware):
	//   1. first PUBLIC IP in X-Forwarded-For (the CDN sets it to
	//      "client, proxy1, proxy2" — the leftmost public entry is the visitor)
	//   2. otherwise the first valid XFF address (e.g. an internal LB you trust)
	//   3. otherwise $remote_addr (no CDN in the path)
	r.ClientIP = resolveClientIP(raw.XForwardedFor, raw.RemoteAddr)

	// "GET /path?q=1 HTTP/2.0" -> method / path / protocol
	r.Method, r.Path, r.Protocol = splitRequest(raw.Request)

	r.RequestTime = parseDuration(raw.RequestTime)
	r.UpstreamTime = parseDurationList(raw.UpstreamResponseTime)
	r.UpstreamConnect = parseDurationList(raw.UpstreamConnectTime)
	return r, nil
}

// resolveClientIP implements the XFF precedence described in Parse.
func resolveClientIP(xff, remote string) string {
	if xff != "" && xff != "-" {
		first := ""
		for _, p := range strings.Split(xff, ",") {
			addr, ok := parseXFFAddr(strings.TrimSpace(p))
			if !ok {
				continue
			}
			if IsPublic(addr) {
				return addr.String()
			}
			if first == "" {
				first = addr.String()
			}
		}
		if first != "" {
			return first
		}
	}
	if remote == "" {
		return "-"
	}
	return remote
}

// parseXFFAddr accepts "ip", "[ipv6]" and the "ip:port" form some proxies send.
// The zone is dropped: it is free text in a client-controlled header.
func parseXFFAddr(s string) (netip.Addr, bool) {
	addr, err := netip.ParseAddr(strings.Trim(s, "[]"))
	if err != nil {
		ap, err := netip.ParseAddrPort(s)
		if err != nil {
			return netip.Addr{}, false
		}
		addr = ap.Addr()
	}
	return addr.WithZone("").Unmap(), true
}

// splitRequest splits the $request variable; "-" (no request line) yields
// empty components.
func splitRequest(req string) (method, path, protocol string) {
	if req == "" || req == "-" {
		return "", "", ""
	}
	f := strings.Fields(req)
	switch len(f) {
	case 1:
		return f[0], "", ""
	case 2:
		return f[0], f[1], ""
	default:
		return f[0], strings.Join(f[1:len(f)-1], " "), f[len(f)-1]
	}
}

func parseTime(s string) (time.Time, bool) {
	if s == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05.999",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// parseDurationList handles multi-upstream values like "0.010, 0.203" (the
// time of the slowest hop is what an admin cares about) and "-" (no upstream).
// After an internal redirect nginx separates the upstream groups with " : ".
func parseDurationList(s string) float32 {
	if s == "" || s == "-" {
		return 0
	}
	var max float64
	for _, part := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ':' }) {
		if v, err := strconv.ParseFloat(strings.TrimSpace(part), 64); err == nil && v > max {
			max = v
		}
	}
	return float32(max)
}

func parseDuration(s string) float32 {
	if s == "" || s == "-" {
		return 0
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0
	}
	return float32(v)
}

func parseUint(s string) uint64 {
	if s == "" || s == "-" {
		return 0
	}
	v, _ := strconv.ParseUint(s, 10, 64)
	return v
}

func dash(s string) string {
	if s == "-" {
		return ""
	}
	return s
}
