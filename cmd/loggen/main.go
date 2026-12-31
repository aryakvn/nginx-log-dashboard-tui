// loggen generates nginx `json_all` log lines for testing the collector
// without a real nginx. Useful for demos and load tests:
//
//	loggen -mode udp -target 127.0.0.1:5140 -rate 500 -duration 60s
//	loggen -mode file -file /tmp/access.json -rate 500
package main

import (
	"flag"
	"fmt"
	"math/rand"
	"net"
	"os"
	"time"
)

var (
	mode     = flag.String("mode", "udp", "udp | file")
	target   = flag.String("target", "127.0.0.1:5140", "udp host:port")
	file     = flag.String("file", "/tmp/access.json", "output file (file mode)")
	rate     = flag.Int("rate", 200, "lines per second")
	duration = flag.Duration("duration", 60*time.Second, "how long to run (0 = forever)")
	syslog   = flag.Bool("syslog", false, "prepend syslog header (nginx UDP style)")
)

var paths = []string{"/", "/index.html", "/api/v1/users", "/api/v1/orders", "/static/app.js", "/static/app.css", "/images/logo.png", "/blog/post/nginx-udp-logging", "/login", "/wp-login.php", "/admin", "/.env", "/favicon.ico"}
var uas = []string{
	"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 Chrome/120.0 Safari/537.36",
	"Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) Safari/604.1",
	"Mozilla/5.0 (X11; Linux x86_64) Firefox/121.0",
	"Googlebot/2.1 (+http://www.google.com/bot.html)",
	"curl/8.4.0",
	"Mozilla/5.0 (Linux; Android 10; K) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Mobile Safari/537.36",
	"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.1 Safari/605.1.15",
	"Mozilla/5.0 (iPad; CPU OS 12_5 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/12.1 Mobile/15E148 Safari/604.1",
	"Mozilla/5.0 AppleWebKit/537.36 (KHTML, like Gecko; compatible; GPTBot/1.2; +https://openai.com/gptbot)",
}
var methods = []string{"GET", "GET", "GET", "GET", "POST", "HEAD"}
var statuses = []string{"200", "200", "200", "200", "200", "304", "301", "404", "500", "502", "403"}
var referrers = []string{"https://www.google.com/", "https://news.ycombinator.com/", "-", "https://example.com/blog"}

// public-ish test IPs to keep the "public" client logic exercised
var clientIPs = []string{
	"8.8.8.8", "1.1.1.1", "89.160.20.128", "81.2.69.160", "216.160.83.56",
	"103.21.244.10", "185.199.108.153", "140.82.121.4", "104.16.132.229",
	"151.101.1.69", "203.0.113.99", "198.51.100.23",
}
var cdnIPs = []string{"172.64.155.10", "104.16.0.1", "162.158.79.5", "5.101.222.9"}

func main() {
	flag.Parse()

	var w *os.File
	var conn net.Conn
	switch *mode {
	case "udp":
		var err error
		conn, err = net.Dial("udp", *target)
		if err != nil {
			fmt.Fprintln(os.Stderr, "udp dial:", err)
			os.Exit(1)
		}
		defer conn.Close()
	case "file":
		var err error
		w, err = os.OpenFile(*file, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			fmt.Fprintln(os.Stderr, "open file:", err)
			os.Exit(1)
		}
		defer w.Close()
	default:
		fmt.Fprintln(os.Stderr, "mode must be udp or file")
		os.Exit(1)
	}

	emit := func(line string) {
		if conn != nil {
			out := line
			if *syslog {
				out = fmt.Sprintf("<190>%s web1 nginx: %s", time.Now().Format("Jan  2 15:04:05"), line)
			}
			conn.Write([]byte(out + "\n")) //nolint:errcheck
		} else {
			fmt.Fprintln(w, line)
		}
	}

	tick := time.NewTicker(time.Second / time.Duration(max(*rate, 1)))
	defer tick.Stop()
	start := time.Now()
	sent := 0
	for *duration == 0 || time.Since(start) < *duration {
		select {
		case <-tick.C:
			emit(genLine())
			sent++
		}
	}
	fmt.Fprintf(os.Stderr, "sent %d lines in %s\n", sent, time.Since(start).Round(time.Second))
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func genLine() string {
	status := statuses[rand.Intn(len(statuses))] //nolint:gosec
	rt := rand.Float64() * 0.8                   //nolint:gosec
	ut := 0.0
	ct := 0.0
	if rand.Intn(10) < 7 { //nolint:gosec
		ut = rt * 0.8
		ct = rand.Float64() * 0.05 //nolint:gosec
	}
	bytesSent := rand.Intn(50000) //nolint:gosec
	reqLen := rand.Intn(2000) + 100
	method := methods[rand.Intn(len(methods))] //nolint:gosec
	path := paths[rand.Intn(len(paths))]       //nolint:gosec
	proto := "HTTP/2.0"
	if rand.Intn(4) == 0 { //nolint:gosec
		proto = "HTTP/1.1"
	}
	client := clientIPs[rand.Intn(len(clientIPs))] //nolint:gosec
	cdn := cdnIPs[rand.Intn(len(cdnIPs))]          //nolint:gosec
	return fmt.Sprintf(
		`{"time":"%s","remote_addr":"%s","x_forwarded_for":"%s, %s","request":"%s %s %s","status":"%s","body_bytes_sent":"%d","request_length":"%d","request_time":"%.3f","upstream_response_time":"%.3f","upstream_connect_time":"%.3f","upstream_cache_status":"%s","http_host":"example.com","http_referer":"%s","http_user_agent":"%s","server_name":"example.com","scheme":"https"}`,
		time.Now().Format("2006-01-02T15:04:05Z07:00"),
		cdn, client, cdn,
		method, path, proto,
		status, bytesSent, reqLen, rt, ut, ct,
		[]string{"HIT", "MISS", "-", "-"}[rand.Intn(4)], //nolint:gosec
		referrers[rand.Intn(len(referrers))],            //nolint:gosec
		uas[rand.Intn(len(uas))],                        //nolint:gosec
	)
}
