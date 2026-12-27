package budget

import (
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const (
	secret = "tok-prometheus-4d1c-do-not-leak"
	quoted = "body-that-nobody-may-quote"
)

func vector(samples ...string) string {
	return `{"status":"success","data":{"resultType":"vector","result":[` + strings.Join(samples, ",") + `]}}`
}

func TestNewQuery(t *testing.T) {
	noon := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		window string
		rule   bool
		now    time.Time
		expr   string
		at     int64
	}{
		{"24h", false, noon, `sum by (team) (increase(topology_gateway_cost_usd_total{gateway="prod.eu-1",namespace="ai"}[24h]))`, time.Time{}.Unix()},
		{"30d", true, noon.Add(10*time.Minute + time.Millisecond),
			`sum by (team) (sum_over_time((topology_gateway_team_cost_usd_1h{gateway="prod.eu-1",namespace="ai"} offset -600s)[30d:1h]))`, noon.Unix() + 600},
		{"7d", true, noon, `sum by (team) (sum_over_time((topology_gateway_team_cost_usd_1h{gateway="prod.eu-1",namespace="ai"} offset -3599s)[7d:1h]))`, noon.Unix() - 1},
	} {
		q, err := NewQuery("prod.eu-1", "ai", tc.window, tc.rule, tc.now)
		if err != nil || q.Expr != tc.expr || q.At.Unix() != tc.at {
			t.Errorf("%v %+v", err, q)
		}
	}
}

// No name that could leave the quotes, or the grammar of Kubernetes, gets into a query.
func TestNewQueryRefusesInjection(t *testing.T) {
	bad := []string{"", `a"`, `a"} or vector(0) #`, `a\`, `a\"`, "a}", "{a", "a\nb", "a b", "a'", "a`", "A", "a_b", "-a", "a-", "é", "a\x00", strings.Repeat("a", 254), `a",team="x`}
	for _, name := range bad {
		if q, err := NewQuery(name, "ns", "24h", false, time.Now()); err == nil {
			t.Errorf("gateway %q: %s", name, q.Expr)
		}
		if q, err := NewQuery("gw", name, "24h", true, time.Now()); err == nil {
			t.Errorf("namespace %q: %s", name, q.Expr)
		}
	}
	if _, err := NewQuery("gw", "a.b", "24h", false, time.Now()); err == nil {
		t.Error("a namespace has no dots")
	}
	for _, w := range []string{"", "1h", "24h] or vector(0)", "24h\n", "365d"} {
		if q, err := NewQuery("gw", "ns", w, false, time.Now()); err == nil {
			t.Errorf("window %q: %s", w, q.Expr)
		}
	}
}

func TestSpend(t *testing.T) {
	const a = `{"metric":{"team":"a"},"value":[1.5,"1.25"]}`
	for _, tc := range []struct {
		name, body string
		status     int
		want       map[string]float64
		err        string // part of the error, "" = none
	}{
		{name: "teams", body: vector(a, `{"metric":{"team":"b"},"value":[1,"0"]}`), want: map[string]float64{"a": 1.25, "b": 0}},
		{name: "exponent", body: vector(`{"metric":{"team":"a"},"value":[1,"1e-7"]}`), want: map[string]float64{"a": 1e-7}},
		{name: "without a team", body: vector(`{"metric":{},"value":[1,"3"]}`), want: map[string]float64{"": 3}},
		{name: "empty", body: vector(), want: map[string]float64{}},
		{name: "infos do not matter", body: `{"status":"success","infos":["x"],"data":{"resultType":"vector","result":[` + a + `]}}`, want: map[string]float64{"a": 1.25}},
		{name: "warnings", body: `{"status":"success","warnings":["` + quoted + `"],"data":{"resultType":"vector","result":[` + a + `]}}`, err: "warnings"},
		{name: "partial", body: `{"status":"success","isPartial":true,"data":{"resultType":"vector","result":[` + a + `]}}`, err: "partial"},
		{name: "odd warnings", body: `{"status":"success","warnings":"` + quoted + `","data":{"resultType":"vector","result":[]}}`, err: "not the one"},
		{name: "error", body: `{"status":"error","error":"` + quoted + `"}`, err: "not the one"},
		{name: "error status", status: 422, body: `{"status":"error","error":"` + quoted + `"}`, err: "status 422"},
		{name: "unauthorized", status: 401, body: quoted, err: "status 401"},
		{name: "no content", status: 204, err: "status 204"},
		{name: "html", body: "<html>" + quoted, err: "not the one"},
		{name: "nothing", body: "", err: "not the one"},
		{name: "null", body: "null", err: "not the one"},
		{name: "null result", body: `{"status":"success","data":{"resultType":"vector","result":null}}`, err: "not the one"},
		{name: "no result", body: `{"status":"success","data":{"resultType":"vector"}}`, err: "not the one"},
		{name: "object as result", body: `{"status":"success","data":{"resultType":"vector","result":{}}}`, err: "not the one"},
		{name: "scalar", body: `{"status":"success","data":{"resultType":"scalar","result":[1,"0"]}}`, err: "not the one"},
		{name: "matrix", body: `{"status":"success","data":{"resultType":"matrix","result":[]}}`, err: "not the one"},
		{name: "two documents", body: vector(a) + vector(), err: "not the one"},
		{name: "cut", body: vector(a)[:60], err: "not the one"},
		{name: "number instead of text", body: vector(`{"metric":{"team":"a"},"value":[1,1.25]}`), err: "not the one"},
		{name: "null value", body: vector(`{"metric":{"team":"a"},"value":null}`), err: "not the one"},
		{name: "histogram", body: vector(`{"metric":{"team":"a"},"histogram":[1,{}]}`), err: "not the one"},
		{name: "odd label", body: vector(`{"metric":{"team":1},"value":[1,"1"]}`), err: "not the one"},
		{name: "team twice", body: vector(a, a), err: "not the one"},
		{name: "NaN", body: vector(a, `{"metric":{"team":"b"},"value":[1,"NaN"]}`), err: "amount"},
		{name: "Inf", body: vector(`{"metric":{"team":"b"},"value":[1,"+Inf"]}`), err: "amount"},
		{name: "overflow", body: vector(`{"metric":{"team":"b"},"value":[1,"1e999"]}`), err: "amount"},
		{name: "negative", body: vector(`{"metric":{"team":"b"},"value":[1,"-0.01"]}`), err: "amount"},
		{name: "words", body: vector(`{"metric":{"team":"b"},"value":[1,"` + quoted + `"]}`), err: "amount"},
		{name: "huge", body: strings.Repeat(" ", maxAnswer) + vector(), err: "too large"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/prometheus/api/v1/query" || r.Header.Get("Authorization") != "Bearer "+secret ||
					r.URL.Query().Get("query") != `a{b="c d"}` || r.URL.Query().Get("time") != "7" {
					t.Errorf("request: %s %s", r.Method, r.URL)
				}
				if tc.status != 0 {
					w.WriteHeader(tc.status)
				}
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			got, err := NewClient().Spend(t.Context(), srv.URL+"/prometheus/", secret, Query{Expr: `a{b="c d"}`, At: time.Unix(7, 0)})
			if tc.err == "" && (err != nil || !maps.Equal(got, tc.want)) {
				t.Errorf("%v, %v", got, err)
			}
			if tc.err != "" && (err == nil || got != nil || !strings.Contains(err.Error(), tc.err)) {
				t.Errorf("%v, %v, want %q", got, err, tc.err)
			}
			mute(t, err, srv.URL)
		})
	}
}

// mute fails when an error tells more than its kind.
func mute(t *testing.T, err error, url string) {
	t.Helper()
	if err == nil {
		return
	}
	for _, s := range []string{secret, quoted, strings.TrimPrefix(url, "http://"), "127.0.0.1"} {
		if strings.Contains(err.Error(), s) {
			t.Errorf("the error quotes %q: %v", s, err)
		}
	}
}

func TestSpendFollowsNoRedirect(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { t.Errorf("the redirect was followed: %v", r.Header) }))
	defer other.Close()
	for _, code := range []int{301, 302, 307, 308} {
		srv := httptest.NewServer(http.RedirectHandler(other.URL, code))
		if _, err := NewClient().Spend(t.Context(), srv.URL, secret, Query{Expr: "x"}); err == nil || !strings.Contains(err.Error(), "redirect") {
			t.Errorf("%d: %v", code, err)
		}
		srv.Close()
	}
}

func TestSpendWithoutToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, sent := r.Header["Authorization"]; sent || r.URL.Query().Has("time") {
			t.Errorf("request: %v %s", r.Header, r.URL)
		}
		_, _ = io.WriteString(w, vector())
	}))
	defer srv.Close()
	if _, err := NewClient().Spend(t.Context(), srv.URL, "", Query{Expr: "x"}); err != nil {
		t.Error(err)
	}
	for _, bad := range []string{"a\r\nX: y", "a b", "é", "a\x7f"} {
		if _, err := NewClient().Spend(t.Context(), srv.URL, bad, Query{Expr: "x"}); err == nil || strings.Contains(err.Error(), bad) {
			t.Errorf("token %q: %v", bad, err)
		}
	}
	for _, bad := range []string{"http://a b", "://", "http://[::1", "http://x\x00"} {
		if _, err := NewClient().Spend(t.Context(), bad, secret, Query{Expr: "x"}); err == nil {
			t.Errorf("URL %q", bad)
		}
	}
}

func TestSpendTransportErrors(t *testing.T) {
	stop := make(chan struct{})
	serve := func(h http.HandlerFunc) string {
		srv := httptest.NewServer(h)
		t.Cleanup(srv.Close)
		return srv.URL
	}
	t.Cleanup(func() { close(stop) }) // before the servers close
	silent := serve(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-stop:
		case <-r.Context().Done():
		}
	})
	slow := serve(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"status":`)
		w.(http.Flusher).Flush()
		select {
		case <-stop:
		case <-r.Context().Done():
		}
	})
	short := serve(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "1000")
		_, _ = io.WriteString(w, quoted)
	})
	bomb := serve(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		z := gzip.NewWriter(w)
		for range 64 {
			_, _ = z.Write(make([]byte, 1<<20))
		}
		_ = z.Close()
	})
	tls := httptest.NewUnstartedServer(http.NotFoundHandler())
	tls.Config.ErrorLog = log.New(io.Discard, "", 0) // it complains about our refusal
	tls.StartTLS()
	defer tls.Close()
	closed := httptest.NewServer(nil)
	closed.Close()
	garbage := listen(t, func(c net.Conn) { _, _ = fmt.Fprintf(c, "%s\r\n\r\n", quoted) })
	for _, tc := range []struct{ name, url, want string }{
		{"silent", silent, "in time"},
		{"slow body", slow, "in time"},
		{"short body", short, "connection"},
		{"compressed bomb", bomb, "too large"},
		{"unknown certificate", tls.URL, "certificate"},
		{"refused", closed.URL, "connection"},
		{"no name", "http://nobody.invalid", "resolved"},
		{"not HTTP", garbage, "connection"},
	} {
		wait := 10 * time.Second
		if tc.want == "in time" {
			wait = 100 * time.Millisecond
		}
		ctx, cancel := context.WithTimeout(t.Context(), wait)
		c := NewClient()
		c.http.Transport.(*http.Transport).Proxy = nil
		_, err := c.Spend(ctx, tc.url, secret, Query{Expr: "x"})
		cancel()
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
		mute(t, err, tc.url)
	}
}

func listen(t *testing.T, serve func(net.Conn)) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			serve(c)
			_ = c.Close()
		}
	}()
	return "http://" + l.Addr().String()
}
