package config

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func sample() *GatewayConfig {
	c := Default()
	c.Backends = []Backend{
		{Name: "z", BaseURL: "https://api.example.com/v1/", Auth: AuthSecret, Priority: 2, Capabilities: []string{CapChat, CapEmbeddings}, Models: Models{Chat: "m"}},
		{Name: "a", BaseURL: "http://vllm:8000/v1", Priority: 1, Local: true, Capabilities: []string{CapChat, CapBatch, CapDecision, CapDiffusion}},
	}
	c.LoRAs = []LoRA{{Name: "l", Backend: "a", AdapterName: "x"}}
	c.Domains = []Domain{{Name: "infra", Keywords: []string{"k8s"}, LoRA: "l", Subdomains: []Subdomain{{Name: "gpu"}}}}
	c.Cards = []Card{{Name: "b", Domains: []string{"*"}, Priority: 1, Content: "x"}, {Name: "a", Domains: []string{"*"}, Priority: 1, Content: "y"}}
	return &c
}

func TestRoundTripIsCanonical(t *testing.T) {
	raw, err := Marshal(sample())
	if err != nil {
		t.Fatal(err)
	}
	c, err := Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	again, err := Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(raw, again) || Hash(raw) != Hash(again) {
		t.Fatalf("not canonical:\n%s\n---\n%s", raw, again)
	}
	if c.Backends[0].Name != "a" || c.Cards[0].Name != "a" || c.Backends[1].BaseURL != "https://api.example.com/v1" {
		t.Fatalf("not ordered or trimmed: %+v", c)
	}
	if b := c.Backend("a"); b.Decision.Endpoint != "/systemone" || b.Batch.WindowUTC != "00:30-08:30" || b.Diffusion.MaxSteps != 28 {
		t.Fatalf("defaults missing: %+v", b)
	}
	if e := c.EmbeddingBackend(); e == nil || e.Name != "z" {
		t.Fatalf("embedding backend: %+v", e)
	}
}

func TestParseIsStrictAndSafe(t *testing.T) {
	if _, err := Parse([]byte("version: v1alpha1\npolicy:\n  pii:\n    redcat: false\n")); err == nil {
		t.Fatal("a typo must not pass")
	}
	c, err := Parse([]byte("version: v1alpha1\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !c.Policy.PII.Redact || !c.Policy.Art9.Block || c.Policy.FailMode != "closed" {
		t.Fatalf("missing fields must keep the safe defaults: %+v", c.Policy)
	}
	for name, doc := range map[string]string{
		"empty": " ", "scheme": "backends: [{name: a, baseURL: 'ftp://x', capabilities: [chat]}]",
		"userinfo": "backends: [{name: a, baseURL: 'http://u:p@x', capabilities: [chat]}]",
		"no caps":  "backends: [{name: a, baseURL: 'http://x'}]", "dup": "backends: [{name: a, baseURL: 'http://x', capabilities: [chat]}, {name: a, baseURL: 'http://x', capabilities: [chat]}]",
		"traversal": "backends: [{name: a, baseURL: 'http://x', auth: secret, tokenFile: '../x', capabilities: [chat]}]",
		"score":     "cards: [{name: a, domains: ['*'], minScore: 2}]", "lora": "domains: [{name: d, lora: nope}]", "window": "backends: [{name: a, baseURL: 'http://x', capabilities: [batch], batch: {windowUTC: '25:00-08:00'}}]",
	} {
		if _, err := Parse([]byte(doc)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestLoadSecrets(t *testing.T) {
	dir := t.TempDir()
	c := sample()
	c.Auth.Required, c.Admin.AuthRequired = true, true
	raw, err := Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "gateway.yaml")
	sec := filepath.Join(dir, "s")
	_ = os.Mkdir(sec, 0o700)
	for n, v := range map[string]string{"z": " tok\n", GatewayKeysFile: "k1\n\nk2\n"} {
		if err := os.WriteFile(filepath.Join(sec, n), []byte(v), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := Load(path, sec)
	if err != nil {
		t.Fatal(err)
	}
	if l.Tokens["z"] != "tok" || len(l.GatewayKeys) != 2 || l.AdminKey != "" || strings.Join(l.Missing, ",") != AdminKeyFile {
		t.Fatalf("%+v", l)
	}
	if _, err := Load(path+"x", sec); err == nil {
		t.Fatal("missing file accepted")
	}
}

func TestWindow(t *testing.T) {
	at := func(h, m int) time.Time { return time.Date(2026, 1, 2, h, m, 0, 0, time.UTC) }
	for _, c := range []struct {
		w    string
		t    time.Time
		want bool
	}{
		{"00:30-08:30", at(0, 29), false}, {"00:30-08:30", at(0, 30), true}, {"00:30-08:30", at(8, 30), false},
		{"22:00-06:00", at(23, 0), true}, {"22:00-06:00", at(5, 59), true}, {"22:00-06:00", at(12, 0), false}, {"00:00-00:00", at(12, 0), true},
	} {
		w, err := ParseWindow(c.w)
		if err != nil || w.Contains(c.t) != c.want {
			t.Errorf("%s at %s: %v %v", c.w, c.t, w.Contains(c.t), err)
		}
	}
	for _, s := range []string{"", "1:00-02:00", "24:00-01:00", "00:60-01:00", "00:00", "+1:00-02:00"} {
		if _, err := ParseWindow(s); err == nil {
			t.Errorf("%q accepted", s)
		}
	}
}

func TestWatch(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "gateway.yaml")
	_ = os.WriteFile(f, []byte("a"), 0o600)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var n atomic.Int32
	go Watch(ctx, f, dir, 5*time.Millisecond, func() { n.Add(1) })
	time.Sleep(30 * time.Millisecond)
	if n.Load() != 0 {
		t.Fatal("reported a change that did not happen")
	}
	_ = os.WriteFile(filepath.Join(dir, "token"), []byte("b"), 0o600)
	for i := 0; i < 400 && n.Load() == 0; i++ {
		time.Sleep(5 * time.Millisecond)
	}
	if n.Load() == 0 {
		t.Fatal("a rotated secret was not noticed")
	}
}
