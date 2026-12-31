package chclient

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

type request struct {
	params url.Values
	body   string
}

// fakeServer answers the n-th request (from 0) with reply(n) and records it.
func fakeServer(t *testing.T, reply func(n int) (int, string)) (*Client, *[]request) {
	var got []request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = append(got, request{r.URL.Query(), string(body)})
		status, text := reply(len(got) - 1)
		w.WriteHeader(status)
		io.WriteString(w, text)
	}))
	t.Cleanup(srv.Close)
	return New(srv.URL, "nginx", "", ""), &got
}

func TestInsertRetryRepeatsTokenAndRows(t *testing.T) {
	c, got := fakeServer(t, func(n int) (int, string) {
		if n == 0 {
			return 500, "Code: 252. too many parts"
		}
		return 200, ""
	})
	if err := c.InsertJSONEachRow(context.Background(), "my-logs", [][]byte{[]byte(`{"a":1}`), []byte(`{"a":2}`)}, "tok&1", 1); err != nil {
		t.Fatal(err)
	}
	if len(*got) != 2 {
		t.Fatalf("%d requests, want 2", len(*got))
	}
	for i, r := range *got {
		if r.params.Get("insert_deduplication_token") != "tok&1" || r.params.Has("readonly") {
			t.Errorf("request %d: params %v", i, r.params)
		}
		if want := "INSERT INTO `nginx`.`my-logs` FORMAT JSONEachRow\n{\"a\":1}\n{\"a\":2}\n"; r.body != want {
			t.Errorf("request %d: body %q, want %q", i, r.body, want)
		}
	}
}

func TestErrorStatus(t *testing.T) {
	c, _ := fakeServer(t, func(int) (int, string) { return 404, "Code: 60. no such table\n" })
	_, selectErr := c.QueryRows(context.Background(), "SELECT 1")
	insertErr := c.InsertJSONEachRow(context.Background(), "logs", [][]byte{[]byte("{}")}, "t", 0)
	for _, err := range []error{selectErr, insertErr, c.Ping(context.Background())} {
		if err == nil || !strings.Contains(err.Error(), "HTTP 404: Code: 60. no such table") {
			t.Errorf("error = %v", err)
		}
	}
}

func TestQueryRows(t *testing.T) {
	c, got := fakeServer(t, func(int) (int, string) {
		return 200, `{"big":"18446744073709551615","small":7,"f":0.25,"none":null,"s":"a\"b"}` + "\n" + `{"big":"1"}` + "\n"
	})
	rows, err := c.QueryRows(context.Background(), "SELECT 1")
	if err != nil || len(rows) != 2 {
		t.Fatalf("%v, %v", rows, err)
	}
	for k, want := range map[string]string{"big": "18446744073709551615", "small": "7", "f": "0.25", "none": "", "s": `a"b`} {
		if rows[0][k] != want {
			t.Errorf("%s = %q, want %q", k, rows[0][k], want)
		}
	}
	p := (*got)[0].params
	if p.Get("readonly") != "2" || p.Get("cancel_http_readonly_queries_on_client_close") != "1" {
		t.Errorf("params %v", p)
	}
}

func TestQuoteIdent(t *testing.T) {
	for in, want := range map[string]string{"logs": "`logs`", "my-logs": "`my-logs`", "a`b": "`a\\`b`", `a\b`: "`a\\\\b`", "a\\`b": "`a\\\\\\`b`"} {
		if got := QuoteIdent(in); got != want {
			t.Errorf("QuoteIdent(%q) = %s, want %s", in, got, want)
		}
	}
}
