package upstream

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

const embedBatch = 64

// Embedder calls /embeddings of one backend, without failover: vectors of different models cannot be compared.
type Embedder struct {
	c *Client
	b *config.Backend
}

// Embedder of a backend of this snapshot. A passthrough backend is called without a credential.
func (c *Client) Embedder(b *config.Backend) *Embedder { return &Embedder{c, b} }

// Model that produces the vectors.
func (e *Embedder) Model() string { return e.b.Model(config.CapEmbeddings) }

// Local reports whether the backend is inside the trust boundary.
func (e *Embedder) Local() bool { return e.b.Local }

// Embed returns one vector per text, in the same order. All have the same size and only finite numbers.
func (e *Embedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	// A passthrough backend gets no credential here, so it does not matter whether it may have that of a client.
	if e.c.breakers[e.b.Name] == nil || (e.b.Auth != config.AuthPassthrough && !e.c.credentialReady(e.b)) {
		return nil, &oai.Error{Status: 503, Type: "service_unavailable", Code: "no_backend_available", Message: "the embedding backend is not usable"}
	}
	out := make([][]float32, 0, len(texts))
	for len(texts) > 0 {
		n := min(len(texts), embedBatch)
		vecs, err := e.batch(ctx, texts[:n])
		if err != nil {
			return nil, err
		}
		if len(out) > 0 && len(vecs[0]) != len(out[0]) {
			return nil, errEmbedding()
		}
		out = append(out, vecs...)
		texts = texts[n:]
	}
	return out, nil
}

func (e *Embedder) batch(ctx context.Context, texts []string) ([][]float32, error) {
	if ctx.Err() != nil {
		return nil, errCanceled(ctx)
	}
	x, err := e.c.prepare(Call{
		Requirement: Requirement{Capability: config.CapEmbeddings},
		Build: func(*config.Backend, string) (map[string]any, error) {
			return map[string]any{"input": texts, "encoding_format": "float"}, nil
		},
	}, e.b, nil)
	if err != nil {
		return nil, err
	}
	rep, at := e.c.exchange(ctx, x)
	switch {
	case at.Outcome == OutcomeCanceled:
		return nil, errCanceled(ctx)
	case rep == nil:
		return nil, e.c.exhausted(config.CapEmbeddings, []*config.Backend{e.b}, []Attempt{at})
	case rep.status == http.StatusBadRequest || rep.status == http.StatusRequestEntityTooLarge || rep.status == http.StatusUnprocessableEntity:
		// Says that this text was refused, so the router does not stop calling the backend for everybody else.
		return nil, &oai.Error{Status: rep.status, Type: "invalid_request_error", Code: "upstream_rejected", Message: "the embedding backend rejected the text"}
	case rep.status/100 != 2:
		return nil, &oai.Error{Status: http.StatusBadGateway, Type: "upstream_error", Code: "upstream_failed", Message: "the embedding backend rejected the request"}
	}
	return parseEmbeddings(rep.body, len(texts))
}

func errEmbedding() *oai.Error {
	return &oai.Error{Status: 502, Type: "upstream_error", Code: "upstream_failed", Message: "the embedding backend sent an invalid response"}
}

func parseEmbeddings(raw []byte, n int) ([][]float32, error) {
	var r struct {
		Data []struct {
			Index     *int            `json:"index"`
			Embedding json.RawMessage `json:"embedding"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &r) != nil || len(r.Data) != n {
		return nil, errEmbedding()
	}
	out := make([][]float32, n)
	dims := 0
	for _, d := range r.Data {
		if d.Index == nil || *d.Index < 0 || *d.Index >= n || out[*d.Index] != nil {
			return nil, errEmbedding()
		}
		var v []float32
		// A number out of range is a decoding error, but null would silently become 0.
		if bytes.Contains(d.Embedding, []byte("null")) || json.Unmarshal(d.Embedding, &v) != nil || len(v) == 0 || (dims != 0 && len(v) != dims) {
			return nil, errEmbedding()
		}
		dims = len(v)
		out[*d.Index] = v
	}
	return out, nil
}
