package nginxlog

import (
	"net/netip"
	"testing"
)

const sampleLine = `{"time":"2026-12-08T14:23:05+03:00","remote_addr":"203.0.113.7","x_forwarded_for":"198.51.100.42, 203.0.113.7, 10.0.0.1","request":"GET /index.html?utm=x HTTP/2.0","status":"200","body_bytes_sent":"5124","request_length":"431","request_time":"0.123","upstream_response_time":"0.010, 0.101","upstream_connect_time":"0.002, 0.005","upstream_cache_status":"MISS","http_host":"example.com","http_referer":"https://google.com/","http_user_agent":"Mozilla/5.0 (X11; Linux x86_64)","server_name":"example.com","scheme":"https"}`

func TestParseFull(t *testing.T) {
	row, err := Parse(sampleLine)
	if err != nil {
		t.Fatal(err)
	}
	if row.TS != "2026-12-08 11:23:05.000" {
		t.Errorf("ts = %q (want UTC 2026-12-08 11:23:05.000)", row.TS)
	}
	// XFF: 198.51.100.42 is public (TEST-NET-2 but not in our private filter),
	// must be picked over cdn/private hops.
	if row.ClientIP != "198.51.100.42" {
		t.Errorf("client_ip = %q, want 198.51.100.42", row.ClientIP)
	}
	if row.CDNIP != "203.0.113.7" {
		t.Errorf("cdn_ip = %q", row.CDNIP)
	}
	if row.Method != "GET" || row.Path != "/index.html?utm=x" || row.Protocol != "HTTP/2.0" {
		t.Errorf("request split: %q %q %q", row.Method, row.Path, row.Protocol)
	}
	if row.Status != 200 || row.Bytes != 5124 || row.RequestLength != 431 {
		t.Errorf("status/bytes/len: %d %d %d", row.Status, row.Bytes, row.RequestLength)
	}
	if row.RequestTime != 0.123 {
		t.Errorf("request_time = %v", row.RequestTime)
	}
	if row.UpstreamTime != 0.101 { // max of the upstream chain
		t.Errorf("upstream_time = %v, want 0.101", row.UpstreamTime)
	}
	if row.UpstreamConnect != 0.005 {
		t.Errorf("upstream_connect = %v", row.UpstreamConnect)
	}
	if row.CacheStatus != "MISS" || row.Host != "example.com" || row.Scheme != "https" {
		t.Errorf("misc: %q %q %q", row.CacheStatus, row.Host, row.Scheme)
	}
}

func TestParseNoXFF(t *testing.T) {
	line := `{"time":"2026-12-08T14:23:05Z","remote_addr":"8.8.8.8","x_forwarded_for":"-","request":"POST /api/v1 HTTP/1.1","status":"500","body_bytes_sent":"0","request_length":"100","request_time":"-","upstream_response_time":"-","upstream_connect_time":"-","upstream_cache_status":"-","http_host":"-","http_referer":"-","http_user_agent":"-","server_name":"-","scheme":"http"}`
	row, err := Parse(line)
	if err != nil {
		t.Fatal(err)
	}
	if row.ClientIP != "8.8.8.8" {
		t.Errorf("client_ip = %q, want remote_addr", row.ClientIP)
	}
	if row.TS != "2026-12-08 14:23:05.000" {
		t.Errorf("ts = %q", row.TS)
	}
	if row.Status != 500 || row.UpstreamTime != 0 || row.CacheStatus != "" {
		t.Errorf("dash handling wrong: %+v", row)
	}
}

func TestParsePrivateXFFFallback(t *testing.T) {
	// XFF only has private IPs (internal LB), no public entry: use first entry.
	line := `{"time":"2026-12-08T00:00:00+00:00","remote_addr":"192.168.1.1","x_forwarded_for":"10.0.0.9, 172.16.0.5","request":"GET / HTTP/1.1","status":"200","body_bytes_sent":"1","request_length":"1","request_time":"0","upstream_response_time":"-","upstream_connect_time":"-","upstream_cache_status":"-","http_host":"h","http_referer":"-","http_user_agent":"-","server_name":"-","scheme":"http"}`
	row, err := Parse(line)
	if err != nil {
		t.Fatal(err)
	}
	if row.ClientIP != "10.0.0.9" {
		t.Errorf("client_ip = %q, want first XFF entry", row.ClientIP)
	}
}

func TestSyslogPrefix(t *testing.T) {
	syslog := `<190>Dec  8 14:23:05 web1 nginx: ` + sampleLine
	got := StripSyslogPrefix(syslog)
	if got != sampleLine {
		t.Errorf("prefix not stripped, got %.40q...", got)
	}
	if StripSyslogPrefix(sampleLine) != sampleLine {
		t.Error("plain line must pass through unchanged")
	}
}

func TestBadLines(t *testing.T) {
	if _, err := Parse(""); err == nil {
		t.Error("empty line must error")
	}
	if _, err := Parse("not json at all"); err == nil {
		t.Error("non-JSON must error")
	}
	// truncated request "-": tolerated
	line := `{"time":"-","remote_addr":"-","x_forwarded_for":"-","request":"-","status":"400","body_bytes_sent":"163","request_length":"0","request_time":"0.000","upstream_response_time":"-","upstream_connect_time":"-","upstream_cache_status":"-","http_host":"-","http_referer":"-","http_user_agent":"-","server_name":"-","scheme":"http"}`
	row, err := Parse(line)
	if err != nil {
		t.Fatal(err)
	}
	if row.Method != "" || row.Status != 400 {
		t.Errorf("malformed request handling: %+v", row)
	}
	if row.TS == "" {
		t.Error("unparseable time must fall back to receive time, not empty ts")
	}
}

func TestIsPublic(t *testing.T) {
	for _, tc := range []struct {
		ip   string
		want bool
	}{
		{"8.8.8.8", true},
		{"203.0.113.7", true},   // TEST-NET but treated public (CDN setups use them)
		{"198.51.100.42", true}, // TEST-NET
		{"10.0.0.1", false},
		{"172.16.0.1", false},
		{"192.168.1.1", false},
		{"127.0.0.1", false},
		{"169.254.1.1", false},
		{"100.64.0.1", false}, // CGNAT
		{"198.19.0.1", false}, // benchmarking, second half of the /15
		{"0.1.2.3", false},
		{"224.0.0.1", false}, // multicast
		{"255.255.255.255", false},
		{"::", false},
		{"ff02::1", false}, // IPv6 multicast
		{"2001:4860:4860::8888", true},
		{"fd00::1", false},         // ULA
		{"fe80::1", false},         // link-local
		{"::ffff:8.8.8.8", true},   // v4-mapped resolves like its IPv4 form
		{"::ffff:10.0.0.1", false}, // v4-mapped private stays private
	} {
		if got := IsPublic(netip.MustParseAddr(tc.ip)); got != tc.want {
			t.Errorf("IsPublic(%s) = %v, want %v", tc.ip, got, tc.want)
		}
	}
}

func TestResolveClientIP(t *testing.T) {
	for xff, want := range map[string]string{
		"8.8.8.8:51234":                   "8.8.8.8",
		"[2001:4860:4860::8888]:443":      "2001:4860:4860::8888",
		"[2001:4860:4860::8888], 1.1.1.1": "2001:4860:4860::8888",
		"unknown, 8.8.8.8":                "8.8.8.8",
		"unknown, 10.0.0.9":               "10.0.0.9",
		"::ffff:8.8.8.8":                  "8.8.8.8",
		"2001:4860:4860::8888%<x>":        "2001:4860:4860::8888",
		"<garbage>":                       "9.9.9.9",
		"-":                               "9.9.9.9",
	} {
		if got := resolveClientIP(xff, "9.9.9.9"); got != want {
			t.Errorf("resolveClientIP(%q) = %q, want %q", xff, got, want)
		}
	}
}

func TestParseDurationList(t *testing.T) {
	for s, want := range map[string]float32{
		"0.010, 0.203":         0.203,
		"0.001 : 0.001":        0.001,
		"0.010 : 0.203":        0.203,
		"0.010, 0.020 : 0.203": 0.203,
		"0.300, 0.020 : 0.203": 0.3,
		"- : 0.203":            0.203,
		"0.010, - : -":         0.01,
		"- : -":                0,
		"-":                    0,
		"":                     0,
	} {
		if got := parseDurationList(s); got != want {
			t.Errorf("parseDurationList(%q) = %v, want %v", s, got, want)
		}
	}
}

func TestParseLargeRequestLength(t *testing.T) {
	row, err := Parse(`{"request_length":"5368709120"}`) // 5 GiB, does not fit in 32 bits
	if err != nil {
		t.Fatal(err)
	}
	if row.RequestLength != 5368709120 {
		t.Errorf("request_length = %d, want 5368709120", row.RequestLength)
	}
}
