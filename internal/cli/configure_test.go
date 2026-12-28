package cli

import (
	"encoding/json"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

const gw = "https://127.0.0.1:1/gw" // nobody answers there

// parseSnippet reads the JSON that the agents read: comments and final commas are gone, the rest is up to encoding/json.
func parseSnippet(t *testing.T, src string) map[string]any {
	t.Helper()
	var b strings.Builder
	for i := 0; i < len(src); {
		switch rest := src[i:]; {
		case rest[0] == '"':
			n := 1
			for ; rest[n] != '"'; n++ {
				if rest[n] == '\\' {
					n++
				}
			}
			b.WriteString(rest[:n+1])
			i += n + 1
		case strings.HasPrefix(rest, "//"):
			i += max(1, strings.IndexByte(rest+"\n", '\n'))
		case strings.HasPrefix(rest, "/*"):
			i += strings.Index(rest, "*/") + 2
		default:
			if (rest[0] == '}' || rest[0] == ']') && strings.HasSuffix(strings.TrimSpace(b.String()), ",") {
				s := strings.TrimSpace(b.String())
				b.Reset()
				b.WriteString(s[:len(s)-1])
			}
			b.WriteByte(rest[0])
			i++
		}
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(strings.TrimPrefix(b.String(), string(bom))), &m); err != nil {
		t.Fatalf("%v in:\n%s", err, src)
	}
	return m
}

var profiles = map[string]struct {
	file  string // below the home directory
	parts []string
	notes []string
}{
	"claude-code": {".claude/settings.json", []string{`"apiKeyHelper": "topology token --gateway ` + gw + `"`, `"ANTHROPIC_BASE_URL": "` + gw + `"`, `"CLAUDE_CODE_API_KEY_HELPER_TTL_MS": "50000"`}, []string{"/status"}},
	"codex": {".codex/config.toml", []string{"model_provider = \"topology\"\n", "\n[model_providers.topology]\n", `base_url = "` + gw + `/v1"`, `wire_api = "responses"`,
		"\n[model_providers.topology.auth]\ncommand = \"topology\"\nargs = [\"token\", \"--gateway\", \"" + gw + "\"]\n", "refresh_interval_ms = 50000\n"}, []string{"runs the token command itself"}},
	"opencode": {".config/opencode/opencode.json", []string{`"npm": "@ai-sdk/openai-compatible"`, `"baseURL": "` + gw + `/v1"`, `"apiKey": "{env:TOPOLOGY_TOKEN}"`, `"topology-auto"`},
		[]string{`TOPOLOGY_TOKEN="$(topology token --gateway ` + gw + `)" opencode -m topology/topology-auto`, "cannot run a token command"}},
	"copilot-byok": {"topology/copilot.sh", []string{"unset COPILOT_PROVIDER_API_KEY COPILOT_PROVIDER_BEARER_TOKEN\n", "export COPILOT_PROVIDER_BASE_URL='" + gw + "/v1'\n",
		"export COPILOT_PROVIDER_API_KEY_COMMAND='topology token --gateway " + gw + "'\n", "export COPILOT_MODEL='topology-auto'\n"}, []string{"VS Code"}},
	"cline": {".cline/data/settings/providers.json", []string{`"lastUsedProvider": "openai-compatible"`, `"baseUrl": "` + gw + `/v1"`, `"model": "topology-auto"`, `"version": 1`, `"tokenSource": "manual"`},
		[]string{`OPENAI_API_KEY="$(topology token --gateway ` + gw + `)" cline -P openai-compatible`, "Do not use 'cline --key'"}},
}

func TestProfiles(t *testing.T) {
	if len(profiles) != len(agents) {
		t.Fatal("an agent has no test")
	}
	for agent, want := range profiles {
		t.Run(agent, func(t *testing.T) {
			dir := home(t)
			p := newIDP(t)
			p.login()
			token := strings.TrimSpace(p.run("token").out)
			file := filepath.Join(dir, filepath.FromSlash(want.file))
			posix := func(a *app) { a.goos = "linux" }

			dry := p.command(t.Context(), posix, "configure", agent, "--gateway", gw)
			if dry.code != 0 {
				t.Fatalf("%+v", dry)
			}
			has(t, dry.out, want.parts...)
			has(t, dry.errOut, append(want.notes, "Settings for "+file, "Nothing was changed", "topology login --gateway "+gw)...)
			if _, err := os.Lstat(file); err == nil {
				t.Error("a dry run wrote the file")
			}

			w := p.command(t.Context(), posix, "configure", "--gateway", gw, "--write", agent)
			has(t, w.errOut, "Wrote "+file)
			got, err := os.ReadFile(file)
			if w.code != 0 || w.out != "" || err != nil || strings.Contains(string(got), token) {
				t.Fatalf("%+v %v", w, err)
			}
			has(t, string(got), want.parts...)
			if i, _ := os.Stat(file); runtime.GOOS != "windows" && i.Mode().Perm() != 0o600 {
				t.Errorf("mode %v", i.Mode())
			}

			time.Sleep(2 * time.Millisecond) // of the time stamp of Cline
			again := p.command(t.Context(), posix, "configure", agent, "--gateway", gw, "--write")
			has(t, again.errOut, "already has these settings")
			if now, _ := os.ReadFile(file); string(now) != string(got) {
				t.Errorf("not idempotent:\n%s\n%s", got, now)
			}
			if l, _ := filepath.Glob(filepath.Join(filepath.Dir(file), "*.bak")); len(l) > 0 {
				t.Errorf("a backup of nothing: %v", l)
			}
		})
	}
}

func TestConfigureUsesTheLoginAndAsksTheGateway(t *testing.T) {
	home(t)
	p := newIDP(t)
	p.login()
	r := p.run("configure", "claude-code")
	if has(t, r.out, p.gateway.URL); r.code != 0 || strings.Contains(r.errOut, "warning") || strings.Contains(r.errOut, "Not signed in") {
		t.Errorf("%+v", r)
	}
	p.info["endpoints"] = map[string]string{"chat": "/v1/chat/completions"}
	has(t, p.run("configure", "claude-code").errOut, `the endpoint "messages", which claude-code needs, is off`)
	has(t, p.run("configure", "codex").errOut, `the endpoint "responses"`)
	if r := p.run("configure", "cline"); strings.Contains(r.errOut, "is off") {
		t.Errorf("%+v", r)
	}
	t.Setenv("ANTHROPIC_API_KEY", "x")
	has(t, p.run("configure", "claude-code", "--model", "m1").errOut, "ANTHROPIC_API_KEY is set")
	// A damaged session file does not matter to someone who names the gateway.
	must(t, os.WriteFile(sessionFile(), []byte("{"), 0o600))
	if r := p.run("configure", "codex", "--gateway", p.gateway.URL, "--model", "m1"); r.code != 0 || !strings.Contains(r.out, `model = "m1"`) {
		t.Errorf("%+v", r)
	}
	if r := p.run("configure", "codex"); r.code != exitLogin {
		t.Errorf("%+v", r)
	}
}

// Settings of the user stay byte for byte, and the old file is kept.
func TestConfigureMerges(t *testing.T) {
	for name, tc := range map[string]struct {
		agent, file, old, want string
		says                   string
	}{
		"claude-code": {"claude-code", ".claude/settings.json",
			"{\n    // mine\n    \"model\": \"opus\", /* why */\n    \"env\": {\n        \"FOO\": \"a // b\" // last\n    },\n    \"apiKeyHelper\": \"old.sh\",\n    \"hooks\": {},\n}\n",
			"{\n    // mine\n    \"model\": \"opus\", /* why */\n    \"env\": {\n        \"FOO\": \"a // b\", // last\n        \"ANTHROPIC_BASE_URL\": \"" + gw + "\",\n        \"CLAUDE_CODE_API_KEY_HELPER_TTL_MS\": \"50000\"\n    },\n    \"apiKeyHelper\": \"topology token --gateway " + gw + "\",\n    \"hooks\": {},\n}\n",
			"Replaced the value of apiKeyHelper."},
		"codex": {"codex", ".codex/config.toml",
			"#:schema https://x/y.json\n# mine\nmodel = 'gpt' # keep\nmodel_provider = \"openai\"\n\n[model_providers.other]\nname = \"o\" # o\n\n[model_providers.topology]\nbase_url = 'https://old'\n\n[tui]\nx = [1, # one\n  2]\n",
			"#:schema https://x/y.json\n# mine\nmodel = 'gpt' # keep\nmodel_provider = \"topology\"\n\n[model_providers.other]\nname = \"o\" # o\n\n[model_providers.topology]\nbase_url = \"" + gw + "/v1\"\nname = \"Topology Gateway\"\nwire_api = \"responses\"\n\n[tui]\nx = [1, # one\n  2]\n" +
				"\n[model_providers.topology.auth]\ncommand = \"topology\"\nargs = [\"token\", \"--gateway\", \"" + gw + "\"]\ntimeout_ms = 30000\nrefresh_interval_ms = 50000\n",
			"Replaced the value of model_providers.topology.base_url."},
		"codex, CRLF without a final line end": {"codex", ".codex/config.toml", "\xef\xbb\xbf[tui]\r\nx = 1",
			"\xef\xbb\xbfmodel_provider = \"topology\"\r\n\r\n[tui]\r\nx = 1\r\n\r\n[model_providers.topology]\r\nname = \"Topology Gateway\"\r\nbase_url = \"" + gw + "/v1\"\r\nwire_api = \"responses\"\r\n" +
				"\r\n[model_providers.topology.auth]\r\ncommand = \"topology\"\r\nargs = [\"token\", \"--gateway\", \"" + gw + "\"]\r\ntimeout_ms = 30000\r\nrefresh_interval_ms = 50000\r\n", "Backup: "},
		"opencode": {"opencode", ".config/opencode/opencode.jsonc",
			`{"$schema": "https://mine", "provider": {"topology": {"name": "Work", "models": {"topology-auto": {"name": "Auto"}}}}}`,
			`{"$schema": "https://mine", "provider": {"topology": {"name": "Work", "models": {"topology-auto": {"name": "Auto"}},` + "\n  \"npm\": \"@ai-sdk/openai-compatible\",\n  \"options\": {\n    \"baseURL\": \"" + gw + "/v1\",\n    \"apiKey\": \"{env:TOPOLOGY_TOKEN}\"\n  }\n}}}",
			"Backup: "},
		"cline": {"cline", ".cline/data/settings/providers.json",
			`{"version":1,"lastUsedProvider":"cline","modes":{"plan":"x"},"providers":{"cline":{"settings":{"apiKey":"theirs"}}}}`, "", "Backup: "},
		"copilot": {"copilot-byok", "topology/copilot.sh", "export COPILOT_MODEL=old\n", "", "Backup: "},
	} {
		t.Run(name, func(t *testing.T) {
			dir := home(t)
			p := newIDP(t)
			file := filepath.Join(dir, filepath.FromSlash(tc.file))
			must(t, os.MkdirAll(filepath.Dir(file), 0o700))
			must(t, os.WriteFile(file, []byte(tc.old), 0o640))
			must(t, os.Chmod(file, 0o640))
			now := time.Date(2026, 12, 27, 1, 2, 3, 0, time.UTC)
			clock := func(a *app) { a.goos, a.now = "linux", func() time.Time { return now } }
			r := p.command(t.Context(), clock, "configure", tc.agent, "--gateway", gw, "--write")
			if r.code != 0 {
				t.Fatalf("%+v", r)
			}
			has(t, r.errOut, tc.says)
			got, _ := os.ReadFile(file)
			if tc.want != "" && string(got) != tc.want {
				t.Errorf("got:\n%s\nwant:\n%s", got, tc.want)
			}
			backup := file + ".20261227T010203Z.bak"
			if b, err := os.ReadFile(backup); err != nil || string(b) != tc.old {
				t.Errorf("backup: %q %v", b, err)
			}
			for _, f := range []string{file, backup} {
				if i, err := os.Stat(f); err != nil || (runtime.GOOS != "windows" && i.Mode().Perm() != 0o640) {
					t.Errorf("%s: %v %v", f, i, err)
				}
			}
			if name == "cline" {
				m := parseSnippet(t, string(got))
				if m["lastUsedProvider"] != "cline" || !reflect.DeepEqual(m["modes"], map[string]any{"plan": "x"}) || !strings.Contains(string(got), `{"settings":{"apiKey":"theirs"}}`) ||
					!strings.Contains(string(got), `"updatedAt": "2026-12-27T01:02:03.000Z"`) {
					t.Errorf("%s", got)
				}
			}
			// A second change in the same second does not overwrite the first backup.
			if r := p.command(t.Context(), clock, "configure", tc.agent, "--gateway", gw+"/2", "--write"); tc.agent != "cline" && (r.code != 0 || !strings.Contains(r.errOut, "Z-1.bak")) {
				t.Errorf("%+v", r)
			}
			if b, _ := os.ReadFile(backup); string(b) != tc.old {
				t.Error("the first backup is lost")
			}
		})
	}
}

// What is not understood, or would send a foreign key to the gateway, is left alone.
func TestConfigureRefuses(t *testing.T) {
	const claude, codex, cline = ".claude/settings.json", ".codex/config.toml", ".cline/data/settings/providers.json"
	table := func(s string) string { return "[model_providers.topology]\n" + s + "\n" }
	for _, tc := range []struct{ agent, file, old, want string }{
		{"claude-code", claude, `{"a": 1`, "not valid JSON at line 1"},
		{"claude-code", claude, "{\n\"a\": 1,,}", "not valid JSON at line 2"},
		{"claude-code", claude, `{"a": 1} x`, "not valid JSON"},
		{"claude-code", claude, `{"a": 1 "b": 2}`, "not valid JSON"},
		{"claude-code", claude, `{a: 1}`, "not valid JSON"},
		{"claude-code", claude, `{"a" 1}`, "not valid JSON"},
		{"claude-code", claude, `{"a": tru}`, "not valid JSON"},
		{"claude-code", claude, `{"a": "\x"}`, "not valid JSON"},
		{"claude-code", claude, `{"a": "`, "not valid JSON"},
		{"claude-code", claude, `{"a": 1 /* `, "not valid JSON"},
		{"claude-code", claude, `{"a": /*`, "not valid JSON"},
		{"claude-code", claude, `/*`, "not valid JSON"},
		{"claude-code", claude, `{} /*`, "not valid JSON"},
		{"claude-code", claude, `{"a" /*`, "not valid JSON"},
		{"claude-code", claude, `{ /*`, "not valid JSON"},
		{"claude-code", claude, `[]`, "the document is not an object"},
		{"claude-code", claude, `{"env": 1}`, "env is not an object"},
		{"claude-code", claude, `{"env": {}, "env": {}}`, `the key "env" twice`},
		{"claude-code", claude, `{"apiKeyHelper": {}}`, "apiKeyHelper is not a simple value"},
		{"claude-code", claude, `{"a": ` + strings.Repeat("[", 1000) + strings.Repeat("]", 1000) + "}", "nested too deeply"},
		{"claude-code", claude, `{"env": {"ANTHROPIC_AUTH_TOKEN": "theirs"}}`, "env.ANTHROPIC_AUTH_TOKEN"},
		{"codex", codex, "a = 1 2", "line 1 is not TOML"},
		{"codex", codex, "\na", "line 2 is not TOML"},
		{"codex", codex, "a = ", "is not TOML"},
		{"codex", codex, "= 1", "is not TOML"},
		{"codex", codex, "[a", "is not TOML"},
		{"codex", codex, "[]", "is not TOML"},
		{"codex", codex, "[a] b", "is not TOML"},
		{"codex", codex, "a = \"x\\\ny\"", "line 1 is not TOML"},
		{"codex", codex, "a = \"\"\"x", "is not TOML"},
		{"codex", codex, `"\q" = 1`, "is not TOML"},
		{"codex", codex, `"a = 1`, "is not TOML"},
		{"codex", codex, "a = [1 2]", "is not TOML"},
		{"codex", codex, "a = [1", "is not TOML"},
		{"codex", codex, "a = {b}", "is not TOML"},
		{"codex", codex, "a = {=", "is not TOML"},
		{"codex", codex, "a = " + strings.Repeat("[", 1000), "nested too deeply"},
		{"codex", codex, "model_provider = 1\nmodel_provider = 2", "the key model_provider twice"},
		{"codex", codex, "[model_provider]\nx = 1", "model_provider is not a simple value"},
		{"codex", codex, "model_provider.x = 1", "model_provider is not a simple value"},
		{"codex", codex, table("") + table(""), "[model_providers.topology] twice"},
		{"codex", codex, "[[model_providers]]\n", "[[model_providers]] is a list of tables"},
		{"codex", codex, "model_providers = {topology = {name = 'x'}}", "not written as a table of its own"},
		{"codex", codex, "model_providers.topology.name = 'x'", "not written as a table of its own"},
		{"codex", codex, "[model_providers]\ntopology.name = 'x'", "not written as a table of its own"},
		{"codex", codex, table("auth = {command = 'x'}"), "not written as a table of its own"},
		{"codex", codex, table("env_key = 'X'"), "has env_key"},
		{"codex", codex, table("") + "[model_providers.topology.aws]\nregion = 'x'", "has aws"},
		{"cline", cline, `{"providers":{"openai-compatible":{"settings":{"baseUrl":"https://other"}}}}`, "already uses its OpenAI Compatible provider"},
		{"cline", cline, `{"providers":{"openai-compatible":{"settings":{"apiKey":"theirs"}}}}`, "has a saved key"},
		{"cline", cline, `{"providers":{"openai-compatible":{"settings":{"auth":{"apiKey":"theirs"}}}}}`, "has a saved key"},
	} {
		t.Run(tc.agent+" "+tc.old[:min(len(tc.old), 40)], func(t *testing.T) {
			dir := home(t)
			p := newIDP(t)
			file := filepath.Join(dir, filepath.FromSlash(tc.file))
			must(t, os.MkdirAll(filepath.Dir(file), 0o700))
			must(t, os.WriteFile(file, []byte(tc.old), 0o600))
			r := p.run("configure", tc.agent, "--gateway", gw, "--write")
			if r.code != exitError || strings.Contains(r.errOut, "theirs") {
				t.Errorf("%+v", r)
			}
			has(t, r.errOut, tc.want, file+" was not changed")
			if now, _ := os.ReadFile(file); string(now) != tc.old {
				t.Errorf("changed to %q", now)
			}
			if l, _ := os.ReadDir(filepath.Dir(file)); len(l) != 1 {
				t.Errorf("left files behind: %v", l)
			}
			dry := p.run("configure", tc.agent, "--gateway", gw)
			if has(t, dry.errOut, "--write would refuse"); dry.code != 0 || dry.out == "" {
				t.Errorf("%+v", dry)
			}
		})
	}
}

func TestConfigureAndOddFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("modes and links of POSIX")
	}
	dir := home(t)
	p := newIDP(t)
	file := filepath.Join(dir, ".claude", "settings.json")
	must(t, os.Mkdir(filepath.Dir(file), 0o700))
	write := func(args ...string) result {
		return p.run(append([]string{"configure", "claude-code", "--gateway", gw, "--write"}, args...)...)
	}
	target := filepath.Join(dir, "dotfiles.json")
	must(t, os.WriteFile(target, []byte("{}"), 0o600))
	must(t, os.Symlink(target, file))
	r := write()
	real, err := filepath.EvalSymlinks(target) // the temporary directory of macOS is behind a link too
	must(t, err)
	if has(t, r.errOut, "symbolic link to "+real); r.code != exitError {
		t.Errorf("%+v", r)
	}
	if b, _ := os.ReadFile(target); string(b) != "{}" {
		t.Error("wrote through a symbolic link")
	}
	must(t, os.Remove(file))
	must(t, os.Mkdir(file, 0o700))
	has(t, write().errOut, "not a regular file")
	must(t, os.Remove(file))
	must(t, os.WriteFile(file, nil, 0o600))
	must(t, os.Truncate(file, maxFile+1))
	has(t, write().errOut, "too large")
	must(t, os.WriteFile(file, nil, 0o600)) // an empty file is no settings
	if r := write("--model", "m1"); r.code != 0 {
		t.Errorf("%+v", r)
	}
	b, _ := os.ReadFile(file)
	if m := parseSnippet(t, string(b)); m["model"] != "m1" {
		t.Errorf("%s", b)
	}
	must(t, os.RemoveAll(filepath.Dir(file)))
	must(t, os.WriteFile(filepath.Dir(file), nil, 0o600)) // a file where the directory should be
	if r := write(); r.code != exitError {
		t.Errorf("%+v", r)
	}
}

// The agent saves its settings between our reading and our writing.
func TestConfigureNoticesAnotherWriter(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "settings.json")
	must(t, os.WriteFile(file, []byte("{}"), 0o600))
	var out strings.Builder
	a := newApp(&out, &out, "test")
	err := a.write(&profile{path: file, edit: func(d *document) {
		d.set("x", "x")
		must(t, os.WriteFile(file, []byte(`{"theirs": 1}`), 0o600))
	}})
	if b, _ := os.ReadFile(file); err == nil || string(b) != `{"theirs": 1}` {
		t.Errorf("%v %s", err, b)
	}
}

// The printed commands are for people to paste, and the helper is run by a shell.
func TestShellForms(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip(err)
	}
	name := `it's $(here) & "there"`
	if runtime.GOOS == "windows" {
		name = strings.ReplaceAll(name, `"`, "") // not allowed in a file name
	}
	dir := filepath.Join(t.TempDir(), name)
	must(t, os.Mkdir(dir, 0o700))
	fake := filepath.ToSlash(filepath.Join(dir, "topology")) // as the sh of Git for Windows wants it
	must(t, os.WriteFile(fake, []byte("#!/bin/sh\nprintf '%s' \"$1|$2|$3\"\n"), 0o700))
	a := newApp(os.Stdout, os.Stderr, "test")
	a.goos, a.self = "linux", func() string { return fake }
	odd := gw + "/a'b;c"
	t.Setenv("HOME", dir)
	run := func(script string) string {
		out, err := exec.Command(sh, "-c", script).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s\n%s", err, out, script)
		}
		return string(out)
	}
	want := "token|--gateway|" + odd
	p, err := a.profile("claude-code", setting{gateway: odd})
	must(t, err)
	d := &document{}
	p.edit(d)
	if got := run(d.text("apiKeyHelper")); got != want {
		t.Errorf("helper: %s", got)
	}
	if got := run(a.withToken("X", odd, `sh -c 'printf %s "$X"'`)); got != want {
		t.Errorf("command line: %s", got)
	}
	p, err = a.profile("copilot-byok", setting{gateway: odd, dir: dir})
	must(t, err)
	d = &document{}
	p.edit(d)
	must(t, os.WriteFile(p.path, d.src, 0o600))
	if want := "  . " + a.quote(p.path); p.notes[1] != want {
		t.Errorf("note: %s, want %s", p.notes[1], want)
	}
	got := run("COPILOT_PROVIDER_API_KEY=foreign\nexport COPILOT_PROVIDER_API_KEY\n. " + a.quote(filepath.ToSlash(p.path)) + "\nprintf '%s\\n%s\\n' \"${COPILOT_PROVIDER_API_KEY-gone}\" \"$COPILOT_PROVIDER_BASE_URL\"; eval \"$COPILOT_PROVIDER_API_KEY_COMMAND\"")
	if got != "gone\n"+odd+"/v1\n"+want {
		t.Errorf("script: %s", got)
	}
}

func TestWindowsForms(t *testing.T) {
	home(t)
	p := newIDP(t)
	windows := func(a *app) {
		a.goos, a.self = "windows", func() string { return `C:\Program Files\it's\topology.exe` }
	}
	r := p.command(t.Context(), windows, "configure", "copilot-byok", "--gateway", gw)
	has(t, r.out, "Remove-Item Env:COPILOT_PROVIDER_API_KEY", `$env:COPILOT_PROVIDER_API_KEY_COMMAND = '"C:\Program Files\it''s\topology.exe" token --gateway `+gw+`'`)
	has(t, r.errOut, "copilot.ps1")
	r = p.command(t.Context(), windows, "configure", "opencode", "--gateway", gw)
	has(t, r.errOut, `$env:TOPOLOGY_TOKEN = & "C:\Program Files\it's\topology.exe" token --gateway `+gw+`; opencode`)
	r = p.command(t.Context(), windows, "configure", "codex", "--gateway", gw)
	has(t, r.out, `command = "C:\\Program Files\\it's\\topology.exe"`)
}

// Random documents: after an edit the value is there, everything else is as before, and a second edit changes nothing.
func TestJSONCEditsKeepTheRest(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	pick := func(s ...string) string { return s[rng.IntN(len(s))] }
	gap := func() string {
		return pick("", " ", "\n", "\n\t", "\r\n  ", " // c }\n", "/* , \" */", "\n  // x\n  // y\n")
	}
	var object func(depth int) string
	value := func(depth int) string {
		if depth < 3 && rng.IntN(3) == 0 {
			return object(depth + 1)
		}
		return pick("1", "-2.5e3", "true", "null", `"s"`, `"a\"b // {"`, `"é\u00e9\\"`, "[]", "[1,"+gap()+"{\"x\":[2]}"+gap()+"]", "[1,]")
	}
	object = func(depth int) string {
		var b strings.Builder
		b.WriteString("{" + gap())
		keys := []string{"a", "b", "c", "d/*", "e"}
		rng.Shuffle(len(keys), func(i, j int) { keys[i], keys[j] = keys[j], keys[i] })
		n := rng.IntN(4)
		for i, k := range keys[:n] {
			fmt.Fprintf(&b, "%q%s:%s%s%s", k, gap(), gap(), value(depth), gap())
			if i < n-1 || rng.IntN(3) == 0 {
				b.WriteString("," + gap())
			}
		}
		return b.String() + "}"
	}
	for range 5000 {
		src := pick("", "", string(bom)) + gap() + object(0) + gap()
		path := slices.Clone([]string{pick("a", "b", "z"), pick("a", "c", "y"), "q"}[:1+rng.IntN(3)])
		d := &document{src: []byte(src)}
		d.set("new", path...)
		if d.err != nil {
			if string(d.src) != src {
				t.Fatalf("%v, but changed:\n%s", d.err, src)
			}
			continue
		}
		want := parseSnippet(t, src)
		at := want
		for _, k := range path[:len(path)-1] {
			if at[k] == nil {
				at[k] = map[string]any{}
			}
			at = at[k].(map[string]any)
		}
		at[path[len(path)-1]] = "new"
		if got := parseSnippet(t, string(d.src)); !reflect.DeepEqual(got, want) {
			t.Fatalf("%v\nold:\n%s\nnew:\n%s", path, src, d.src)
		}
		if a, b := strings.Count(src, "// c }"), strings.Count(string(d.src), "// c }"); a != b {
			t.Fatalf("lost a comment\nold:\n%s\nnew:\n%s", src, d.src)
		}
		once := string(d.src)
		if d.set("new", path...); d.err != nil || string(d.src) != once {
			t.Fatalf("not idempotent: %v\n%s", d.err, d.src)
		}
	}
}

// The same for TOML: every line of the user stays, in order.
func TestTOMLEditsKeepTheRest(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	pool := []string{"# c = 1", "", "a = 1", "b = \"x # y\" # z", "c = '''\n[model_providers.topology]\nname = 1\n'''", "d = \"\"\"a\\\"\"\"\"\"", "e = [ # c\n  \"]\", {x = 1, y.z = [2,],},\n]",
		"f = 1979-05-27 07:32:00Z", "g.\"h i\".j = 07:32:00.5", "k = -inf", "'l' = 0x1F", "[t]", "[ u . 'v' ]", "[[w]]", "[model_providers.other]", "m = {}", "[model_providers.topology]", "name = 'x'"}
	for range 5000 {
		nl := []string{"\n", "\r\n"}[rng.IntN(2)]
		var lines []string
		seen := map[string]bool{}
		for range rng.IntN(9) {
			if l := pool[rng.IntN(len(pool))]; !seen[l] {
				seen[l] = l != ""
				lines = append(lines, strings.ReplaceAll(l, "\n", nl))
			}
		}
		src := strings.Join(lines, nl)
		d := &document{src: []byte(src)}
		d.setTOML(nil, "model_provider", "topology")
		d.setTOML([]string{"model_providers", "topology"}, "name", "N")
		d.setTOML([]string{"model_providers", "topology", "auth"}, "args", []string{"a", "b"})
		if d.err != nil {
			t.Fatalf("%v\n%s", d.err, src)
		}
		items, err := parseTOML(d.src)
		must(t, err)
		got := map[string]string{}
		for _, it := range items {
			if it.kind == 'k' && (it.path[0] == "model_provider" || hasPrefix(it.path, []string{"model_providers", "topology"})) {
				got[strings.Join(it.path, ".")] += string(d.src[it.value[0]:it.value[1]])
			}
		}
		for k, v := range map[string]string{"model_provider": `"topology"`, "model_providers.topology.name": `"N"`, "model_providers.topology.auth.args": `["a", "b"]`} {
			if got[k] != v {
				t.Fatalf("%s is %q, keys %v\nold:\n%s\nnew:\n%s", k, got[k], slices.Collect(maps.Keys(got)), src, d.src)
			}
		}
		rest := string(d.src)
		for _, l := range lines {
			if l == "name = 'x'" { // may be the value that was replaced
				continue
			}
			i := strings.Index(rest, l)
			if i < 0 {
				t.Fatalf("lost %q\nold:\n%s\nnew:\n%s", l, src, d.src)
			}
			rest = rest[i+len(l):]
		}
		once := string(d.src)
		if d.setTOML([]string{"model_providers", "topology"}, "name", "N"); d.err != nil || string(d.src) != once {
			t.Fatalf("not idempotent: %v", d.err)
		}
		if strings.Contains(src, "\r\n") && strings.Count(once, "\n") != strings.Count(once, "\r\n") {
			t.Fatalf("mixed line ends: %q", once)
		}
	}
}

func FuzzDocuments(f *testing.F) {
	f.Add("{\"a\": 1, // c\n}")
	f.Add("a = 1\n[model_providers.topology]\n")
	f.Fuzz(func(t *testing.T, src string) {
		j := &document{src: []byte(src)}
		if j.set("v", "x", "y"); j.err == nil && j.text("x", "y") != "v" {
			t.Errorf("JSON: %q became %q", src, j.src)
		}
		m := &document{src: []byte(src)}
		m.setTOML([]string{"x", "y"}, "z", "v")
		if m.err == nil && !m.hasTOML("x", "y", "z") {
			t.Errorf("TOML: %q became %q", src, m.src)
		}
	})
}

// An agent sends these to the URL that configure sets, which would now be the gateway. Of a key that is there twice it takes the last.
func TestConfigureAndForeignCredentials(t *testing.T) {
	const claude, codex, opencode, cline = ".claude/settings.json", ".codex/config.toml", ".config/opencode/opencode.json", ".cline/data/settings/providers.json"
	claudeEnv := func(url string) string {
		return `{"env": {` + url + `"ANTHROPIC_CUSTOM_HEADERS": "x-other-api-key: Bearer theirs"}}`
	}
	codexTable := func(rest string) string { return "[model_providers.topology]\n" + rest + "\n" }
	openTable := func(url string) string {
		return `{"provider": {"topology": {"options": {"baseURL": "` + url + `", "headers": {"x-api-key": "theirs"}}}}}`
	}
	for name, tc := range map[string]struct{ agent, file, old, want string }{ // want: the reason of a refusal
		"headers of another gateway": {"claude-code", claude, claudeEnv(`"ANTHROPIC_BASE_URL": "https://other.example.com", `), "env.ANTHROPIC_CUSTOM_HEADERS"},
		"headers of this gateway":    {"claude-code", claude, claudeEnv(`"ANTHROPIC_BASE_URL": "` + gw + `/", `), ""},
		"headers alone":              {"claude-code", claude, claudeEnv(""), ""},
		"key twice":                  {"claude-code", claude, `{"env": {"ANTHROPIC_API_KEY": "", "ANTHROPIC_API_KEY": "theirs"}}`, `the key "ANTHROPIC_API_KEY" twice`},
		"key that is no string":      {"claude-code", claude, `{"env": {"ANTHROPIC_API_KEY": 12345}}`, "env.ANTHROPIC_API_KEY"},
		"empty key":                  {"claude-code", claude, `{"env": {"ANTHROPIC_API_KEY": ""}}`, ""},
		"codex headers":              {"codex", codex, codexTable("base_url = 'https://other.example.com/v1'\nhttp_headers = {x-api-key = 'theirs'}"), "http_headers"},
		"codex headers in a table":   {"codex", codex, codexTable("base_url = 'https://other.example.com/v1'\n[model_providers.topology.http_headers]\nx-api-key = 'theirs'"), "http_headers"},
		"codex query":                {"codex", codex, codexTable("base_url = 'https://other.example.com/v1'\nquery_params = {key = 'theirs'}"), "query_params"},
		"codex, URL in long quotes":  {"codex", codex, codexTable("base_url = '''https://other.example.com/v1'''\nhttp_headers = {x-api-key = 'theirs'}"), "http_headers"},
		"codex headers of ours":      {"codex", codex, codexTable("base_url = '" + gw + "/v1'\nenv_http_headers = {X-Tenant = 'TENANT'}"), ""},
		"opencode headers":           {"opencode", opencode, openTable("https://other.example.com/v1"), "provider.topology.options.headers"},
		"opencode headers of ours":   {"opencode", opencode, openTable(gw + "/v1"), ""},
		"cline key twice":            {"cline", cline, `{"providers": {"openai-compatible": {"settings": {"apiKey": "", "apiKey": "theirs"}}}}`, `the key "apiKey" twice`},
	} {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(home(t), filepath.FromSlash(tc.file))
			must(t, os.MkdirAll(filepath.Dir(file), 0o700))
			must(t, os.WriteFile(file, []byte(tc.old), 0o600))
			r := newIDP(t).run("configure", tc.agent, "--gateway", gw, "--write")
			if has(t, r.errOut, tc.want); strings.Contains(r.errOut, "theirs") || (tc.want != "") != (r.code == exitError) {
				t.Errorf("%+v", r)
			}
			if now, _ := os.ReadFile(file); (string(now) == tc.old) != (tc.want != "") {
				t.Errorf("now %s", now)
			}
		})
	}
	home(t)
	t.Setenv("ANTHROPIC_CUSTOM_HEADERS", "x-other-api-key: theirs")
	if r := newIDP(t).run("configure", "claude-code", "--gateway", gw); !strings.Contains(r.errOut, "ANTHROPIC_CUSTOM_HEADERS is set") || strings.Contains(r.errOut, "theirs") {
		t.Errorf("%+v", r)
	}
}

// PowerShell takes the quotes of a word processor for quotes, replaces variables inside double ones and splits words at a comma.
func TestPowerShellForms(t *testing.T) {
	home(t)
	p := newIDP(t)
	run := func(self string, args ...string) result {
		return p.command(t.Context(), func(a *app) { a.goos, a.self = "windows", func() string { return self } }, append(args, "--gateway", gw)...)
	}
	const odd = "C:\\O\u2019Brien `$x \u201ca\u201d\\topology.exe"
	r := run(odd, "configure", "opencode", "--model", `m"$y`)
	has(t, r.errOut, "= & \"C:\\O\u2019Brien ```$x `\u201ca`\u201d\\topology.exe\" token --gateway "+gw+"; opencode -m \"topology/m`\"`$y\"")
	has(t, run(`C:\a,b\topology.exe`, "configure", "cline").errOut, `& "C:\a,b\topology.exe" token`)
	r = run(odd, "configure", "copilot-byok")
	has(t, r.out, "$env:COPILOT_PROVIDER_API_KEY_COMMAND = '\"C:\\O\u2019\u2019Brien `$x \u201ca\u201d\\topology.exe\" token --gateway "+gw+"'\n")
	// Windows PowerShell 5 reads a file without the mark as ANSI, where bytes of UTF-8 become such quotes.
	if !strings.HasPrefix(r.out, string(bom)) {
		t.Error("no byte order mark")
	}
	if r := run("topology", "configure", "copilot-byok"); strings.HasPrefix(r.out, string(bom)) {
		t.Error("a byte order mark that nobody needs")
	}
}

// JSON leaves U+007F as it is, and TOML does not allow it.
func TestTOMLStringsHoldNoControlCharacter(t *testing.T) {
	d := &document{}
	d.setTOML(nil, "model", "a\x7fb\x1b\n")
	if d.setTOML(nil, "args", []string{"\x7f"}); d.err != nil || string(d.src) != "model = \"a\\u007fb\\u001b\\n\"\nargs = [\"\\u007f\"]\n" {
		t.Errorf("%v %q", d.err, d.src)
	}
}

// What went wrong on the way is said, even when configure can go on or stops for another reason.
func TestConfigureSaysWhatItMet(t *testing.T) {
	dir := home(t)
	p := newIDP(t)
	p.login()
	must(t, os.WriteFile(sessionFile(), []byte("{"), 0o600))
	if r := p.run("configure", "codex", "--gateway", gw); r.code != 0 || !strings.Contains(r.errOut, "warning: a login is needed (the session file is damaged)") {
		t.Errorf("%+v", r)
	}
	if runtime.GOOS == "windows" {
		return
	}
	file := filepath.Join(dir, ".claude", "settings.json")
	must(t, os.Mkdir(filepath.Dir(file), 0o700))
	must(t, os.Symlink("gone.json", file))
	has(t, p.run("configure", "claude-code", "--gateway", gw, "--write").errOut, "symbolic link to gone.json:")
}
