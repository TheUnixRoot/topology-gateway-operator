package upstream

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
)

func embedBackend(url, auth string) config.Backend {
	return backend("e", url, 0, func(b *config.Backend) {
		b.Capabilities, b.Models.Embeddings, b.Auth, b.Local = []string{config.CapEmbeddings}, "embed-1", auth, true
	})
}

func TestEmbed(t *testing.T) {
	var sizes []int
	var a *upstreamServer
	a = serve(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _, body := a.last()
		in := body["input"].([]any)
		sizes = append(sizes, len(in))
		var l []string
		for i := len(in) - 1; i >= 0; i-- { // the order of the list does not matter, the index does
			l = append(l, fmt.Sprintf(`{"index":%d,"embedding":[%s,0.5]}`, i, strings.TrimPrefix(in[i].(string), "t")))
		}
		answer(200, `{"data":[`+strings.Join(l, ",")+`]}`)(w, nil)
	})
	c := client(t, PoolOptions{}, embedBackend(a.URL, config.AuthSecret))
	e := c.Embedder(&c.cfg.Backends[0])
	texts := make([]string, 150)
	for i := range texts {
		texts[i] = fmt.Sprintf("t%d", i)
	}
	vecs, err := e.Embed(context.Background(), texts)
	if err != nil || len(vecs) != 150 || fmt.Sprint(sizes) != "[64 64 22]" {
		t.Fatal(err, len(vecs), sizes)
	}
	for i, v := range vecs {
		if len(v) != 2 || v[0] != float32(i) || v[1] != 0.5 {
			t.Fatalf("%d: %v", i, v)
		}
	}
	h, path, body := a.last()
	if path != "/v1/embeddings" || body["model"] != "embed-1" || body["encoding_format"] != "float" || len(body) != 3 || h.Get("Authorization") != "Bearer "+secret {
		t.Error(path, h, body["model"])
	}
	if e.Model() != "embed-1" || !e.Local() {
		t.Error("model or local")
	}
	if v, err := e.Embed(context.Background(), nil); err != nil || len(v) != 0 || len(sizes) != 3 {
		t.Error("no texts must mean no call")
	}
	c = client(t, PoolOptions{}, embedBackend(a.URL, config.AuthPassthrough))
	if _, err := c.Embedder(&c.cfg.Backends[0]).Embed(context.Background(), []string{"t1"}); err != nil {
		t.Fatal(err)
	}
	if h, _, _ := a.last(); h.Get("Authorization") != "" {
		t.Error("credential sent to a passthrough backend")
	}
}

func TestEmbedInvalidResponses(t *testing.T) {
	for _, body := range []string{
		`{"data":[]}`,
		`{"data":[{"index":0,"embedding":[1]}]}`,
		`{"data":[{"index":0,"embedding":[1]},{"index":0,"embedding":[1]}]}`,
		`{"data":[{"index":0,"embedding":[1]},{"index":2,"embedding":[1]}]}`,
		`{"data":[{"index":0,"embedding":[1]},{"index":-1,"embedding":[1]}]}`,
		`{"data":[{"index":0,"embedding":[1]},{"embedding":[1]}]}`,
		`{"data":[{"index":0,"embedding":[1]},{"index":1,"embedding":[]}]}`,
		`{"data":[{"index":0,"embedding":[1]},{"index":1}]}`,
		`{"data":[{"index":0,"embedding":[1]},{"index":1,"embedding":[1,2]}]}`,
		`{"data":[{"index":0,"embedding":[1]},{"index":1,"embedding":[1e39]}]}`,
		`{"data":[{"index":0,"embedding":[1]},{"index":1,"embedding":[null]}]}`,
		`{"data":[{"index":0,"embedding":[1]},{"index":1,"embedding":[NaN]}]}`,
		`{"data":[{"index":0,"embedding":"AACAPw=="},{"index":1,"embedding":"AACAPw=="}]}`,
	} {
		c := client(t, PoolOptions{}, embedBackend(serve(t, answer(200, body)).URL, config.AuthNone))
		if v, err := c.Embedder(&c.cfg.Backends[0]).Embed(context.Background(), []string{"a", "b"}); err == nil {
			t.Errorf("%s: accepted as %v", body, v)
		} else {
			wantErr(t, err, 502, "upstream_failed")
		}
	}
}

func TestEmbedBreaker(t *testing.T) {
	a := serve(t, answer(500, `{}`))
	c := client(t, PoolOptions{}, embedBackend(a.URL, config.AuthNone))
	e := c.Embedder(&c.cfg.Backends[0])
	for range 3 {
		_, err := e.Embed(context.Background(), []string{"private prompt"})
		wantErr(t, err, 502, "upstream_failed")
	}
	_, err := e.Embed(context.Background(), []string{"x"})
	wantErr(t, err, 503, "backends_unavailable")
	if a.hits.Load() != 3 {
		t.Error("the open breaker let a call through")
	}
	a = serve(t, hang)
	c = client(t, PoolOptions{Timeout: short(50 * time.Millisecond)}, embedBackend(a.URL, config.AuthNone))
	_, err = c.Embedder(&c.cfg.Backends[0]).Embed(context.Background(), []string{"x"})
	wantErr(t, err, 504, "upstream_timeout")
	a = serve(t, answer(400, `{"error":{"message":"private prompt"}}`))
	c = client(t, PoolOptions{}, embedBackend(a.URL, config.AuthNone))
	_, err = c.Embedder(&c.cfg.Backends[0]).Embed(context.Background(), []string{"x"})
	wantErr(t, err, 400, "upstream_rejected")
}

func TestEmbeddingsHaveTheirOwnBreaker(t *testing.T) {
	embedStatus, chatStatus := 500, 200
	a := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/embeddings" {
			answer(embedStatus, `{"data":[{"index":0,"embedding":[1]}]}`)(w, r)
			return
		}
		answer(chatStatus, okBody)(w, r)
	})
	both := func(b *config.Backend) { b.Capabilities = append(b.Capabilities, config.CapEmbeddings) }
	var trans []string
	p := testPool(t, PoolOptions{OnBreaker: func(b, from, to string) { trans = append(trans, b+" "+from+">"+to) }})
	c := p.Snapshot(loaded(nil, backend("a", a.URL, 0, both)))
	embed := func() error {
		_, err := c.Embedder(&c.cfg.Backends[0]).Embed(context.Background(), []string{"x"})
		return err
	}
	for range 3 {
		wantErr(t, embed(), 502, "upstream_failed")
	}
	if e := wantErr(t, embed(), 503, "backends_unavailable"); e.Extra["retry_after"].(int) < 2 {
		t.Errorf("retry_after %v is not that of the open circuit", e.Extra)
	}
	must(t, c, chat())
	if s := breakerOf(c, "a"); s.Breaker != StateClosed || s.ConsecutiveFailures != 0 || s.Requests != 4 || s.Failures != 3 || len(trans) != 0 {
		t.Errorf("%+v %v", s, trans)
	}
	c = p.Snapshot(loaded(nil, backend("a", a.URL, 0, both)))
	wantErr(t, embed(), 503, "backends_unavailable") // the circuit survives a reload

	// And the other way round.
	embedStatus, chatStatus = 200, 500
	c = testPool(t, PoolOptions{}).Snapshot(loaded(nil, backend("a", a.URL, 0, both)))
	for range 3 {
		_, _ = c.Do(context.Background(), chat())
	}
	if err := embed(); err != nil || breakerOf(c, "a").Breaker != StateOpen {
		t.Error(err, breakerOf(c, "a"))
	}
}
