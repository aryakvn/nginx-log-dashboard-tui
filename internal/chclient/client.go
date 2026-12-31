// Package chclient is a minimal ClickHouse client over the built-in HTTP
// interface (port 8123). It uses only the standard library so the whole
// project builds offline with `go build` and zero module downloads.
package chclient

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Client talks to a ClickHouse server's HTTP endpoint.
type Client struct {
	baseURL  string // e.g. http://clickhouse:8123
	database string
	user     string
	password string
	hc       *http.Client
}

// New creates a client. baseURL example: "http://clickhouse:8123".
func New(baseURL, database, user, password string) *Client {
	return &Client{
		baseURL:  strings.TrimRight(baseURL, "/"),
		database: database,
		user:     user,
		password: password,
		hc:       &http.Client{Timeout: 60 * time.Second},
	}
}

// Ping verifies connectivity (GET /ping returns "Ok.\n").
func (c *Client) Ping(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/ping", nil)
	if err != nil {
		return err
	}
	c.setAuth(req)
	resp, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("clickhouse ping: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

// QueryRows runs a SELECT and returns one map per row (values as strings —
// ClickHouse JSON renders numbers/strings alike; enough for a dashboard).
// ctx alone limits its time.
func (c *Client) QueryRows(ctx context.Context, query string) ([]map[string]string, error) {
	// The server stops a query whose client is gone only when both are set.
	const params = "&readonly=2&cancel_http_readonly_queries_on_client_close=1"
	body, err := c.query(ctx, http.DefaultClient, query+"\n FORMAT JSONEachRow", params, nil)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	var rows []map[string]string
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 1024*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal([]byte(line), &raw); err != nil {
			return nil, fmt.Errorf("decoding row: %w", err)
		}
		m := make(map[string]string, len(raw))
		for k, v := range raw {
			var s string
			// only 64-bit ints arrive quoted; floats and small ints are bare numbers
			if json.Unmarshal(v, &s) != nil {
				s = string(v)
			}
			m[k] = s
		}
		rows = append(rows, m)
	}
	return rows, sc.Err()
}

// InsertJSONEachRow inserts pre-marshalled JSON rows (one per line).
// It retries transient failures a few times; the collector handles bigger
// backpressure (keeping and re-queuing the batch). token identifies the batch:
// repeating an insert with the same token stores its rows only once.
func (c *Client) InsertJSONEachRow(ctx context.Context, table string, rows [][]byte, token string, retries int) error {
	if len(rows) == 0 {
		return nil
	}
	var payload bytes.Buffer
	for _, r := range rows {
		payload.Write(r)
		payload.WriteByte('\n')
	}
	insert := fmt.Sprintf(
		"INSERT INTO %s.%s FORMAT JSONEachRow",
		QuoteIdent(c.database), QuoteIdent(table),
	)
	// The table is partitioned by day: without lifting the 100-partition cap,
	// a batch of old log lines would be rejected on every retry.
	params := "&max_partitions_per_insert_block=0&insert_deduplication_token=" + url.QueryEscape(token)
	var lastErr error
	for attempt := 0; attempt <= retries; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(attempt) * 500 * time.Millisecond):
			}
		}
		body, err := c.query(ctx, c.hc, insert, params, payload.Bytes())
		if err != nil {
			lastErr = err
			continue
		}
		body.Close()
		return nil
	}
	return fmt.Errorf("insert after %d attempts: %w", retries+1, lastErr)
}

// query POSTs a statement; params is appended to the URL ("&name=value...").
func (c *Client) query(ctx context.Context, hc *http.Client, query, params string, body []byte) (io.ReadCloser, error) {
	u := c.baseURL + "/?database=" + url.QueryEscape(c.database) +
		"&default_format=JSONEachRow" +
		"&input_format_skip_unknown_fields=1" +
		"&date_time_input_format=best_effort" +
		"&wait_end_of_query=1" + params
	// The statement travels in the body; for inserts the JSONEachRow rows
	// are appended after the "INSERT ... FORMAT JSONEachRow" line.
	payload := []byte(query)
	if body != nil {
		payload = append(payload, '\n')
		payload = append(payload, body...)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	c.setAuth(req)
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		return nil, fmt.Errorf("clickhouse: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return resp.Body, nil
}

func (c *Client) setAuth(req *http.Request) {
	if c.user != "" {
		req.SetBasicAuth(c.user, c.password)
	}
}

var identEscapes = strings.NewReplacer(`\`, `\\`, "`", "\\`")

// QuoteIdent quotes a database, table or column name for use in SQL.
func QuoteIdent(s string) string { return "`" + identEscapes.Replace(s) + "`" }
