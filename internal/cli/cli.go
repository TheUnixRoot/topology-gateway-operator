// Package cli is the developer command line of the gateway: it signs in at the identity provider of a gateway, keeps the session
// and hands out valid tokens to coding agents. It never sends a token to anything but the token endpoint of the provider.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const usage = `Usage: topology <command> [flags]

Commands:
  login       sign in at the identity provider of a gateway
  token       print a valid token, for the helper commands of coding agents
  configure   connect claude-code, codex, opencode, copilot-byok or cline
  whoami      show the user, the groups and the endpoints of the gateway
  logout      forget the session of a gateway
  version     print the version

'topology <command> --help' lists the flags. The gateway comes from --gateway, from TOPOLOGY_GATEWAY or from the last login.
`

// Exit codes.
const (
	exitError = 1
	exitUsage = 2
	exitLogin = 3 // only a new login helps
)

var (
	errFlags = errors.New("invalid flags")
	errLogin = errors.New("a login is needed")
)

// app holds what a command uses from its surroundings. Tests replace some of it.
type app struct {
	stdout, stderr io.Writer
	version        string
	http           *http.Client
	now            func() time.Time
	sleep          func(context.Context, time.Duration) error
	browse         func(url string) error
	self           func() string // how other programs start this one
	goos           string
}

// Run executes one command and returns its exit code.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer, version string) int {
	return newApp(stdout, stderr, version).run(ctx, args)
}

func newApp(stdout, stderr io.Writer, version string) *app {
	return &app{stdout: stdout, stderr: stderr, version: version, http: newClient(), now: time.Now, sleep: sleep, browse: openBrowser, self: self, goos: runtime.GOOS}
}

func (a *app) run(ctx context.Context, args []string) int {
	if len(args) == 0 {
		fmt.Fprint(a.stderr, usage)
		return exitUsage
	}
	var err error
	switch args[0] {
	case "login":
		err = a.login(ctx, args[1:])
	case "token":
		err = a.token(ctx, args[1:])
	case "configure":
		err = a.configure(ctx, args[1:])
	case "whoami":
		err = a.whoami(ctx, args[1:])
	case "logout":
		err = a.logout(ctx, args[1:])
	case "version", "--version":
		fmt.Fprintln(a.stdout, a.version)
	case "help", "-h", "--help":
		fmt.Fprint(a.stdout, usage)
	default:
		fmt.Fprintf(a.stderr, "unknown command %q\n\n%s", args[0], usage)
		return exitUsage
	}
	switch {
	case err == nil, errors.Is(err, flag.ErrHelp):
		return 0
	case errors.Is(err, errFlags):
		return exitUsage
	}
	a.say("error: %s", err)
	if errors.Is(err, errLogin) {
		return exitLogin
	}
	return exitError
}

// say writes for people. stdout is only for results that programs read. Texts and errors may repeat what a server or a file says, so
// they become one line without control characters; the line ends of a message are in its format.
func (a *app) say(format string, args ...any) {
	for i, x := range args {
		switch x := x.(type) {
		case string:
			args[i] = oneLine(x)
		case error:
			args[i] = clean(x.Error(), 4000)
		}
	}
	fmt.Fprintf(a.stderr, format+"\n", args...)
}

func oneLine(s string) string {
	return strings.Map(func(r rune) rune {
		if printable(r) {
			return r
		}
		return ' '
	}, s)
}

func (a *app) flags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet("topology "+name, flag.ContinueOnError)
	fs.SetOutput(a.stderr)
	return fs
}

func parse(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return errFlags
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(fs.Output(), "unexpected argument %q\n", fs.Arg(0))
		return errFlags
	}
	return nil
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

func openBrowser(url string) error {
	var c *exec.Cmd
	switch runtime.GOOS {
	case "windows": // no cmd.exe: it would interpret the & of the query
		c = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		c = exec.Command("open", url)
	default:
		c = exec.Command("xdg-open", url)
	}
	if err := c.Start(); err != nil {
		return err
	}
	go func() { _ = c.Wait() }()
	return nil
}

// self returns "topology" when the shell finds this very program under that name, which survives updates, else its path.
func self() string {
	exe, err := os.Executable()
	if err != nil {
		return "topology"
	}
	if found, err := exec.LookPath("topology"); err == nil {
		a, errA := os.Stat(found)
		b, errB := os.Stat(exe)
		if errA == nil && errB == nil && os.SameFile(a, b) {
			return "topology"
		}
	}
	if p, err := filepath.EvalSymlinks(exe); err == nil {
		exe = p
	}
	return exe
}

// clean makes text of a server fit for a terminal: one line, no control or formatting characters, bounded.
func clean(s string, limit int) string {
	var b strings.Builder
	for _, r := range oneLine(s) {
		if b.Len() >= limit {
			b.WriteString("...")
			break
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}
