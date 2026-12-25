package router

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
)

const (
	warmBatch        = 32               // texts per call: the default limit of common embedding servers
	warmBatchTimeout = 30 * time.Second // a cold local model on CPU needs a while
)

// Kinds of centroid.
const (
	kindDomain    = "domain"
	kindSubdomain = "subdomain"
	kindCard      = "card"
)

// centroid is one vector the router needs.
type centroid struct {
	kind, name string
	key        centroidKey
	texts      []string
}

// centroidSet is an immutable view of the vectors available to a Router, parallel to Router.want.
type centroidSet struct {
	vecs  [][]float32
	dims  int  // size a query vector must have
	ready bool // every domain has a centroid of that size
}

// wanted lists the centroids of a configuration: domains first, then subdomains in lexicon slot order, then cards.
func wanted(cfg *config.GatewayConfig, model string) []centroid {
	var out []centroid
	add := func(kind, name string, texts []string) {
		clean := make([]string, 0, len(texts))
		for _, t := range texts {
			if t = normalize(t); t != "" {
				clean = append(clean, t)
			}
		}
		if len(clean) == 0 {
			if kind == kindCard {
				return
			}
			clean = []string{strings.ReplaceAll(name, "-", " ")} // nothing else describes it
		}
		out = append(out, centroid{kind, name, centroidKey{model, hashParts(clean...)}, clean})
	}
	describe := func(description string, examples, keywords []string) []string {
		return append(append([]string{description}, examples...), strings.Join(keywords, ", "))
	}
	for i := range cfg.Domains {
		d := &cfg.Domains[i]
		add(kindDomain, d.Name, describe(d.Description, d.Examples, d.Keywords))
	}
	for i := range cfg.Domains {
		for j := range cfg.Domains[i].Subdomains {
			s := &cfg.Domains[i].Subdomains[j]
			add(kindSubdomain, cfg.Domains[i].Name+"/"+s.Name, describe(s.Description, s.Examples, s.Keywords))
		}
	}
	for i := range cfg.Cards {
		if c := &cfg.Cards[i]; c.Trigger == config.TriggerSemantic || c.Trigger == config.TriggerHybrid {
			add(kindCard, c.Name, c.Examples)
		}
	}
	return out
}

// refresh publishes the centroids the State has now.
func (r *Router) refresh() {
	r.setMu.Lock()
	defer r.setMu.Unlock()
	set := &centroidSet{vecs: make([][]float32, len(r.want)), ready: true}
	for i := range r.want {
		v := r.st.centroid(r.want[i].key)
		set.vecs[i] = v
		if set.dims == 0 {
			set.dims = len(v)
		}
		if r.want[i].kind == kindDomain && (v == nil || len(v) != set.dims) {
			set.ready = false
		}
	}
	set.ready = set.ready && set.dims > 0
	r.set.Store(set)
}

// warmFlight is one computation shared by concurrent Warm calls. It is cancelled when the last caller gives up.
type warmFlight struct {
	done    chan struct{}
	err     error
	waiters int
	cancel  context.CancelFunc
}

// Warm computes the centroids that are missing. Without missing centroids it returns at once and calls nothing, so it can be
// called periodically. Centroids finished before an error are kept: the next call only computes the rest.
func (r *Router) Warm(ctx context.Context) error {
	if r.emb == nil || len(r.want) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	r.warmMu.Lock()
	f := r.warming
	if f == nil {
		wctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		f = &warmFlight{done: make(chan struct{}), cancel: cancel}
		r.warming = f
		go func() {
			defer cancel()
			err := r.warm(wctx)
			r.warmMu.Lock()
			f.err = err
			if r.warming == f {
				r.warming = nil
			}
			r.warmMu.Unlock()
			close(f.done)
		}()
	}
	f.waiters++
	r.warmMu.Unlock()

	select {
	case <-f.done:
		return f.err
	case <-ctx.Done():
		r.warmMu.Lock()
		if f.waiters--; f.waiters == 0 {
			f.cancel()
			if r.warming == f { // a later caller must not join a cancelled computation
				r.warming = nil
			}
		}
		r.warmMu.Unlock()
		return ctx.Err()
	}
}

func (r *Router) warm(ctx context.Context) error {
	defer r.refresh()
	// More than one round is only needed when a model changed its vector size under the same name: the old centroids have to go.
	for range 3 {
		var missing []*centroid
		for i := range r.want {
			if r.st.centroid(r.want[i].key) == nil {
				missing = append(missing, &r.want[i])
			}
		}
		if len(missing) == 0 {
			if !r.st.keepDimensions(r.model, len(r.st.centroid(r.want[0].key))) {
				return nil
			}
			continue
		}
		dims, err := r.compute(ctx, missing)
		changed := dims > 0 && r.st.keepDimensions(r.model, dims)
		if err != nil {
			r.log.Warn("router: centroids not ready", "model", r.model, "error", err.Error())
			return err
		}
		if !changed {
			return nil
		}
	}
	return errors.New("router: the embedding model returns vectors of different sizes")
}

// compute embeds the texts of the centroids in batches and stores every centroid as soon as its last text is known. dims is
// the size of the new vectors, also when some of them were unusable.
func (r *Router) compute(ctx context.Context, missing []*centroid) (dims int, err error) {
	type job struct {
		owner int
		text  string
	}
	var jobs []job
	left := make([]int, len(missing))
	for i, c := range missing {
		left[i] = len(c.texts)
		for _, t := range c.texts {
			jobs = append(jobs, job{i, t})
		}
	}
	sums := make([][]float32, len(missing))
	unusable := 0
	for len(jobs) > 0 {
		batch := jobs[:min(warmBatch, len(jobs))]
		jobs = jobs[len(batch):]
		texts := make([]string, len(batch))
		for i := range batch {
			texts[i] = batch[i].text
		}
		bctx, cancel := context.WithTimeout(ctx, warmBatchTimeout)
		vecs, err := r.emb.Embed(bctx, texts)
		cancel()
		if err != nil {
			return 0, fmt.Errorf("router: embeddings failed: %s", errorClass(err))
		}
		if len(vecs) != len(texts) {
			return 0, errors.New("router: the embedding backend returned the wrong number of vectors")
		}
		for i, v := range vecs {
			o := batch[i].owner
			if u := unit(v); u != nil { // a vector without direction is left out of the mean
				if dims == 0 {
					dims = len(u)
				}
				if len(u) != dims {
					return 0, errors.New("router: the embedding model returns vectors of different sizes")
				}
				if sums[o] == nil {
					sums[o] = make([]float32, dims)
				}
				for k, x := range u {
					sums[o][k] += x
				}
			}
			if left[o]--; left[o] == 0 {
				if c := unit(sums[o]); c != nil {
					r.st.putCentroid(missing[o].key, c)
				} else {
					unusable++
				}
				sums[o] = nil
			}
		}
	}
	if unusable > 0 {
		return dims, fmt.Errorf("router: %d centroids have no usable vector", unusable)
	}
	return dims, nil
}

// errorClass names an embedding error without its text, which may hold a URL or part of the input.
func errorClass(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	}
	return "error"
}
