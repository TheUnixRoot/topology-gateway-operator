package cli

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const (
	defaultModel = "topology-auto" // a virtual model of the gateway: it chooses
	// The agents ask for a new token before the last one ends: 'topology token' prints one that lasts for freshFor at least.
	refreshMillis = 50_000
)

var agents = []string{"claude-code", "codex", "opencode", "copilot-byok", "cline"}

// profile is how one agent is connected. docs/cli.md names the versions these formats were checked with.
type profile struct {
	path  string
	needs string // endpoint of the gateway
	edit  func(*document)
	notes []string
}

// setting is what the profiles are made of.
type setting struct {
	gateway, model string
	dir            string // our own configuration directory
}

func (a *app) configure(ctx context.Context, args []string) error {
	fs := a.flags("configure")
	fs.Usage = func() {
		fmt.Fprintf(a.stderr, "Usage: topology configure <%s> [flags]\n", strings.Join(agents, "|"))
		fs.PrintDefaults()
	}
	gateway := fs.String("gateway", "", "URL of the gateway")
	model := fs.String("model", "", "model to ask for (default "+defaultModel+"; Claude Code and Codex keep their own)")
	write := fs.Bool("write", false, "change the file, after a backup. Without it the settings are only printed")
	agent, err := parseAgent(fs, args)
	if err != nil {
		return err
	}
	st, err := a.store()
	if err != nil {
		return err
	}
	all, err := loadForUse(st)
	if err != nil {
		if *gateway == "" {
			return err
		}
		a.say("warning: %v", err)
	}
	if all == nil {
		all = &sessions{}
	}
	name, err := all.pick(*gateway)
	if err != nil {
		return err
	}
	p, err := a.profile(agent, setting{gateway: name, model: *model, dir: st.dir})
	if err != nil {
		return err
	}
	if info, err := a.gatewayInfo(ctx, name); err != nil {
		a.say("warning: %s could not be asked for its endpoints: %v", name, err)
	} else if len(info.Endpoints) > 0 && info.Endpoints[p.needs] == "" {
		a.say("warning: the endpoint %q, which %s needs, is off at this gateway", p.needs, agent)
	}
	if all.Gateways[name] == nil {
		a.say("Not signed in yet: run 'topology login --gateway %s'.", name)
	}
	if *write {
		err = a.write(p)
	} else {
		err = a.dryRun(p)
	}
	if err != nil {
		return err
	}
	for _, n := range p.notes {
		a.say("%s", n)
	}
	return nil
}

// parseAgent takes the name of the agent before or behind the flags.
func parseAgent(fs *flag.FlagSet, args []string) (string, error) {
	var agent string
	for len(args) > 0 {
		if err := fs.Parse(args); err != nil {
			if !errors.Is(err, flag.ErrHelp) {
				err = errFlags
			}
			return "", err
		}
		if args = fs.Args(); len(args) == 0 {
			break
		}
		if agent != "" {
			return "", usageError(fs, fmt.Sprintf("unexpected argument %q", args[0]))
		}
		agent, args = args[0], args[1:]
	}
	if !slices.Contains(agents, agent) {
		return "", usageError(fs, "name one agent: "+strings.Join(agents, ", "))
	}
	return agent, nil
}

// dryRun prints the settings to stdout and everything else to stderr.
func (a *app) dryRun(p *profile) error {
	snippet := &document{}
	if p.edit(snippet); snippet.err != nil {
		return snippet.err
	}
	a.say("Settings for %s. Nothing was changed; --write merges them into the file.", p.path)
	if _, _, _, err := a.plan(p); err != nil {
		a.say("warning: --write would refuse: %v", err)
	}
	_, err := a.stdout.Write(snippet.src)
	return err
}

// plan reads the file and edits it in memory. old is nil when there is no file yet.
func (a *app) plan(p *profile) (old []byte, d *document, mode fs.FileMode, err error) {
	mode = 0o600
	info, err := os.Lstat(p.path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		err = nil
	case err != nil:
		return
	case info.Mode()&fs.ModeSymlink != 0:
		target, err := filepath.EvalSymlinks(p.path)
		if err != nil { // it leads nowhere
			target, _ = os.Readlink(p.path)
		}
		return nil, nil, 0, fmt.Errorf("%s is a symbolic link to %s: add the settings there yourself", p.path, target)
	case !info.Mode().IsRegular():
		return nil, nil, 0, fmt.Errorf("%s is not a regular file", p.path)
	default:
		mode = info.Mode().Perm()
		if old, err = readFile(p.path); err != nil {
			return
		}
	}
	d = &document{src: bytes.Clone(old)}
	if p.edit(d); d.err != nil {
		err = fmt.Errorf("%s was not changed: %w", p.path, d.err)
	}
	return
}

func (a *app) write(p *profile) error {
	old, d, mode, err := a.plan(p)
	if err != nil {
		return err
	}
	if old != nil && bytes.Equal(old, d.src) {
		a.say("%s already has these settings.", p.path)
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(p.path), 0o700); err != nil {
		return err
	}
	if old != nil {
		backup, err := a.backup(p.path, old, mode)
		if err != nil {
			return fmt.Errorf("no backup, so nothing was changed: %w", err)
		}
		a.say("Backup: %s", backup)
	}
	// The agent may be running and save its settings at this moment.
	if now, err := readFile(p.path); (err == nil) != (old != nil) || !bytes.Equal(now, old) {
		return fmt.Errorf("%s was changed by another program meanwhile: try again", p.path)
	}
	if err := writeAtomic(p.path, d.src, mode); err != nil {
		return err
	}
	for _, r := range d.replaced {
		a.say("Replaced the value of %s.", r)
	}
	a.say("Wrote %s", p.path)
	return nil
}

func (a *app) backup(path string, data []byte, mode fs.FileMode) (string, error) {
	base := path + "." + a.now().UTC().Format("20060102T150405Z")
	for i := 0; ; i++ {
		name := base + ".bak"
		if i > 0 {
			name = fmt.Sprintf("%s-%d.bak", base, i)
		}
		f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, fs.ErrExist) && i < 100 {
			continue
		}
		if err != nil {
			return "", err
		}
		_, err = f.Write(data)
		if err == nil {
			err = f.Sync()
		}
		if err := cmp.Or(err, f.Close()); err != nil {
			return "", err
		}
		return name, os.Chmod(name, mode)
	}
}

// foreign tells whether an agent now sends its requests to another service than the gateway.
func (s setting) foreign(baseURL string) bool {
	if baseURL == "" {
		return false
	}
	old, err := gatewayURL(baseURL, true)
	return err != nil || old != s.gateway
}

const foreignHeaders = "%s is set, and the base URL is that of another service: the agent would send it to the gateway. Remove it first"

func (a *app) profile(agent string, s setting) (*profile, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	dir := func(env string, fallback ...string) string {
		return cmp.Or(os.Getenv(env), filepath.Join(append([]string{home}, fallback...)...))
	}
	helper := a.shell(a.self()) + " token --gateway " + a.shell(s.gateway)
	model := cmp.Or(s.model, defaultModel)
	switch agent {
	case "claude-code":
		for _, k := range []string{"ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY"} {
			if os.Getenv(k) != "" {
				a.say("warning: %s is set in this environment. Claude Code prefers it to the helper and sends it to the gateway: unset it.", k)
			}
		}
		if os.Getenv("ANTHROPIC_CUSTOM_HEADERS") != "" {
			a.say("warning: ANTHROPIC_CUSTOM_HEADERS is set in this environment. Claude Code sends it to the gateway: unset it if it holds a key of another service.")
		}
		return &profile{path: filepath.Join(dir("CLAUDE_CONFIG_DIR", ".claude"), "settings.json"), needs: "messages",
			edit: func(d *document) {
				for _, k := range []string{"ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY"} {
					if d.has("env", k) {
						d.fail("it sets env.%s, which Claude Code would send to the gateway in place of your token. Remove it first", k)
					}
				}
				if d.has("env", "ANTHROPIC_CUSTOM_HEADERS") && s.foreign(d.text("env", "ANTHROPIC_BASE_URL")) {
					d.fail(foreignHeaders, "env.ANTHROPIC_CUSTOM_HEADERS")
				}
				if s.model != "" {
					d.set(s.model, "model")
				}
				d.set(helper, "apiKeyHelper")
				d.set(s.gateway, "env", "ANTHROPIC_BASE_URL")
				d.set(fmt.Sprint(refreshMillis), "env", "CLAUDE_CODE_API_KEY_HELPER_TTL_MS")
			}, notes: []string{"Start 'claude' again and look at /status: it names the base URL and the apiKeyHelper."}}, nil
	case "codex":
		return &profile{path: filepath.Join(dir("CODEX_HOME", ".codex"), "config.toml"), needs: "responses", edit: func(d *document) {
			table := []string{"model_providers", "topology"}
			auth := append(slices.Clone(table), "auth")
			for _, k := range []string{"env_key", "experimental_bearer_token", "requires_openai_auth", "aws", "gateway_oauth"} {
				if d.hasTOML(append(slices.Clone(table), k)...) {
					d.fail("[model_providers.topology] has %s, which Codex does not accept together with a token command. Remove it first", k)
				}
			}
			for _, k := range []string{"http_headers", "env_http_headers", "query_params"} {
				if d.hasTOML(append(slices.Clone(table), k)...) && s.foreign(d.textTOML(append(slices.Clone(table), "base_url")...)) {
					d.fail(foreignHeaders, "model_providers.topology."+k)
				}
			}
			d.setTOML(nil, "model_provider", "topology")
			if s.model != "" {
				d.setTOML(nil, "model", s.model)
			}
			d.setTOML(table, "name", "Topology Gateway")
			d.setTOML(table, "base_url", s.gateway+"/v1")
			d.setTOML(table, "wire_api", "responses")
			d.setTOML(auth, "command", a.self())
			d.setTOML(auth, "args", []string{"token", "--gateway", s.gateway})
			d.setTOML(auth, "timeout_ms", 30_000)
			d.setTOML(auth, "refresh_interval_ms", refreshMillis)
		}, notes: []string{"Codex runs the token command itself. A profile or a project that sets model_provider still wins."}}, nil
	case "opencode":
		base := filepath.Join(dir("XDG_CONFIG_HOME", ".config"), "opencode")
		path := filepath.Join(base, "opencode.jsonc") // read last, so it wins when both exist
		if _, err := os.Lstat(path); err != nil {
			path = filepath.Join(base, "opencode.json")
		}
		return &profile{path: path, needs: "chat", edit: func(d *document) {
			in := func(k ...string) []string { return append([]string{"provider", "topology"}, k...) }
			if d.has(in("options", "headers")...) && s.foreign(d.text(in("options", "baseURL")...)) {
				d.fail(foreignHeaders, "provider.topology.options.headers")
			}
			d.init("https://opencode.ai/config.json", "$schema")
			d.set("@ai-sdk/openai-compatible", in("npm")...)
			d.init("Topology Gateway", in("name")...)
			d.set(s.gateway+"/v1", in("options", "baseURL")...)
			d.set("{env:TOPOLOGY_TOKEN}", in("options", "apiKey")...)
			d.init(model, in("models", model, "name")...)
		}, notes: []string{"OpenCode cannot run a token command, so it gets the token when it starts. When that one expires, start it again:",
			a.withToken("TOPOLOGY_TOKEN", s.gateway, "opencode -m "+a.paste("topology/"+model))}}, nil
	case "copilot-byok":
		vars := [][2]string{{"COPILOT_PROVIDER_TYPE", "openai"}, {"COPILOT_PROVIDER_BASE_URL", s.gateway + "/v1"}, {"COPILOT_PROVIDER_WIRE_API", "completions"},
			{"COPILOT_PROVIDER_API_KEY_COMMAND", helper}, {"COPILOT_MODEL", model}}
		name, load := "copilot.sh", "  . "
		if a.goos == "windows" {
			name, load = "copilot.ps1", "  . "
		}
		path := filepath.Join(s.dir, name)
		return &profile{path: path, needs: "chat", edit: func(d *document) { d.src = []byte(a.copilotScript(vars)) }, notes: []string{"Copilot CLI only reads environment variables. Load the file in your shell profile, once it is written:", load + a.quote(path),
			"VS Code keeps the key of its Custom Endpoint in its own store and cannot run a command: see docs/cli.md."}}, nil
	default: // cline
		data := cmp.Or(os.Getenv("CLINE_DATA_DIR"), filepath.Join(dir("CLINE_DIR", ".cline"), "data"))
		path := cmp.Or(os.Getenv("CLINE_PROVIDER_SETTINGS_PATH"), filepath.Join(data, "settings", "providers.json"))
		return &profile{path: path, needs: "chat", edit: func(d *document) { a.cline(d, s.gateway+"/v1", model) },
			notes: []string{"Cline cannot run a token command, so its CLI gets the token when it starts. When that one expires, start it again:",
				a.withToken("OPENAI_API_KEY", s.gateway, "cline -P openai-compatible"),
				"Do not use 'cline --key' or 'cline auth': they save the token in the file of Cline, where it soon expires."}}, nil
	}
}

// cline edits the provider for OpenAI-compatible endpoints. There is only one, so one that is in use stays as it is.
func (a *app) cline(d *document, baseURL, model string) {
	in := func(k ...string) []string { return append([]string{"providers", "openai-compatible"}, k...) }
	if old := d.text(in("settings", "baseUrl")...); old != "" && old != baseURL {
		d.fail("Cline already uses its OpenAI Compatible provider for another service. Remove that first")
	}
	if d.has(in("settings", "apiKey")...) || d.has(in("settings", "auth", "apiKey")...) {
		d.fail("Cline has a saved key for its OpenAI Compatible provider, which it would send to the gateway in place of your token. Remove it first")
	}
	before := bytes.Clone(d.src)
	d.init(1, "version")
	d.init("openai-compatible", "lastUsedProvider")
	d.init(map[string]any{}, "modes")
	d.set("openai-compatible", in("settings", "provider")...)
	d.set(baseURL, in("settings", "baseUrl")...)
	d.set(model, in("settings", "model")...)
	if bytes.Equal(before, d.src) {
		return // a new time would be a change
	}
	replaced := d.replaced
	d.init("manual", in("tokenSource")...)
	d.set(a.now().UTC().Format("2006-01-02T15:04:05.000Z"), in("updatedAt")...)
	d.replaced = replaced
}

func (a *app) copilotScript(vars [][2]string) string {
	var b strings.Builder
	b.WriteString("# Written by 'topology configure copilot-byok'. It holds no secrets.\n")
	if a.goos == "windows" {
		b.WriteString("Remove-Item Env:COPILOT_PROVIDER_API_KEY, Env:COPILOT_PROVIDER_BEARER_TOKEN -ErrorAction SilentlyContinue\n")
	} else {
		b.WriteString("unset COPILOT_PROVIDER_API_KEY COPILOT_PROVIDER_BEARER_TOKEN\n") // they would win over the command
	}
	for _, v := range vars {
		if a.goos == "windows" {
			fmt.Fprintf(&b, "$env:%s = %s\n", v[0], a.quote(v[1]))
		} else {
			fmt.Fprintf(&b, "export %s=%s\n", v[0], a.quote(v[1]))
		}
	}
	if s := b.String(); a.goos == "windows" && strings.ContainsFunc(s, func(r rune) bool { return r >= 0x80 }) {
		return string(bom) + s // or Windows PowerShell 5 reads the bytes in the code page of the system, where some are quotes
	}
	return b.String()
}

// withToken is a command line that starts a program with a token in a variable.
func (a *app) withToken(variable, gateway, command string) string {
	token := a.paste(a.self()) + " token --gateway " + a.paste(gateway)
	if a.goos == "windows" {
		return fmt.Sprintf("  $env:%s = & %s; %s", variable, token, command)
	}
	return fmt.Sprintf("  %s=\"$(%s)\" %s", variable, token, command)
}

// shell quotes a word of a helper command where the shell needs it: sh, or cmd.exe on Windows.
func (a *app) shell(s string) string {
	safe := "@%+=:,./-_"
	if a.goos == "windows" {
		safe = `:./-_\`
	}
	if !strings.ContainsFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune(safe, r))
	}) {
		return s
	}
	if a.goos == "windows" {
		return `"` + s + `"` // a path cannot contain the quote, and gatewayURL lets none through
	}
	return a.quote(s)
}

// paste is shell for a command that people paste, which on Windows is PowerShell: it replaces variables inside double quotes.
func (a *app) paste(s string) string {
	word := a.shell(s)
	if a.goos == "windows" && word != s {
		return `"` + strings.NewReplacer("`", "``", "$", "`$", `"`, "`\"", "\u201c", "`\u201c", "\u201d", "`\u201d", "\u201e", "`\u201e").Replace(s) + `"`
	}
	return word
}

// quote makes a literal string of sh or PowerShell, for which the curly quotes are quotes too.
func (a *app) quote(s string) string {
	if a.goos == "windows" {
		return "'" + strings.NewReplacer("'", "''", "\u2018", "\u2018\u2018", "\u2019", "\u2019\u2019", "\u201a", "\u201a\u201a", "\u201b", "\u201b\u201b").Replace(s) + "'"
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
