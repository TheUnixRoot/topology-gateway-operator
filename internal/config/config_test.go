package config

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"sigs.k8s.io/yaml"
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

// Everything a string of the API server can hold reaches the data plane unchanged, and the bytes of ordinary documents stay the
// ones of yaml.Marshal: another hash would reload every gateway on an upgrade.
func TestMarshalKeepsEveryCharacter(t *testing.T) {
	c := sample()
	c.Cards[0].Content = "say <b> & \"más\"\n\ttabs, 日本 😀, \u2028 \u00a0 \ufeff: # - {x}\n"
	raw, err := Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if plain, err := yaml.Marshal(c); err != nil || !bytes.Equal(raw, plain) {
		t.Errorf("the bytes of an ordinary document changed: %v\n%s\n---\n%s", err, raw, plain)
	}
	var all strings.Builder
	for r := rune(1); r < 0x10000; r++ {
		if utf8.ValidRune(r) {
			all.WriteRune(r)
		}
	}
	for _, s := range []string{"say \u0093hello\u0094", "\u0085", `a literal \u0093 and \\` + "\u007f", all.String()} {
		c.Cards[0].Content, c.Routing.SystemIdentityPrompt = s, s
		raw, err := Marshal(c)
		if err != nil {
			t.Errorf("%.20q: %v", s, err)
			continue
		}
		back, err := Parse(raw)
		if err != nil {
			t.Errorf("%.20q: %v", s, err)
		} else if back.Cards[0].Content != s || back.Routing.SystemIdentityPrompt != s {
			t.Errorf("%.20q was changed", s)
		}
	}
}

func TestValidArt9Term(t *testing.T) {
	for term, want := range map[string]bool{"a": true, "1.ª fase": true, "a b c d e f g h": true, "a b c d e f g h i": false, "": false, "--": false,
		"ªº": false, strings.Repeat("ñ", 128): true, strings.Repeat("ñ", 129): false} {
		c := sample()
		c.Policy.Art9.ExtraRules = []Art9Rule{{Category: "HEALTH", Term: term, Weight: 1}}
		if _, err := Marshal(c); ValidArt9Term(term) != want || (err == nil) != want {
			t.Errorf("%q: %v, %v", term, ValidArt9Term(term), err)
		}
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
	f, dir, staging := filepath.Join(t.TempDir(), "gateway.yaml"), t.TempDir(), filepath.Join(t.TempDir(), "new")
	publish := func(path, content string) { // atomic, like the kubelet
		if err := errors.Join(os.WriteFile(staging, []byte(content), 0o600), os.Rename(staging, path)); err != nil {
			t.Error(err)
		}
	}
	publish(f, "a")
	ctx, cancel := context.WithCancel(context.Background())
	calls, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		Watch(ctx, f, dir, 2*time.Millisecond, func() { calls <- struct{}{} })
	}()
	// The first call covers what changed before the watcher looked for the first time.
	for _, step := range []string{"start", "rotated secret", "new configuration"} {
		select {
		case <-calls:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s was not noticed", step)
		}
		select {
		case <-calls:
			t.Fatalf("a second call for %s", step)
		case <-time.After(20 * time.Millisecond):
		}
		switch step {
		case "start":
			publish(filepath.Join(dir, "token"), "b")
		case "rotated secret":
			publish(f, "c")
		}
	}
	cancel()
	<-done
}

func TestForeignPassthrough(t *testing.T) {
	b := func(name, url, auth string, prio int) Backend {
		return Backend{Name: name, BaseURL: url, Auth: auth, Priority: prio, Capabilities: []string{CapChat, CapEmbeddings}}
	}
	embeddings := b("e", "https://e.example/v1", AuthPassthrough, 0)
	embeddings.Capabilities = []string{CapEmbeddings}
	for name, c := range map[string]struct {
		backends []Backend
		want     string
	}{
		"none": {nil, ""},
		"only passthrough counts": {[]Backend{b("s", "https://s.example/v1", AuthSecret, 1), b("n", "https://n.example/v1", AuthNone, 1),
			b("a", "https://a.example/v1", AuthPassthrough, 2)}, ""},
		"embeddings alone never carry it": {[]Backend{embeddings, b("a", "https://a.example/v1", AuthPassthrough, 1)}, ""},
		"same origin":                     {[]Backend{b("a", "https://a.example/v1", AuthPassthrough, 1), b("b", "https://A.example:443/v2/", AuthPassthrough, 2)}, ""},
		"other host, scheme and port": {[]Backend{b("a", "https://a.example/v1", AuthPassthrough, 1), b("b", "https://b.example/v1", AuthPassthrough, 2),
			b("c", "http://a.example/v1", AuthPassthrough, 3), b("d", "https://a.example:8443/v1", AuthPassthrough, 4)}, "b c d"},
		"the priority decides, not the position": {[]Backend{b("a", "https://a.example", AuthPassthrough, 9), b("b", "https://b.example", AuthPassthrough, 1)}, "a"},
		"the name breaks the tie":                {[]Backend{b("z", "https://z.example", AuthPassthrough, 1), b("b", "https://b.example", AuthPassthrough, 1)}, "z"},
	} {
		if got := strings.Join((&GatewayConfig{Backends: c.backends}).ForeignPassthrough(), " "); got != c.want {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}
}
