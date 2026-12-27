// Command bench measures what a gateway adds to the calls of a model provider: an open-loop generator with a constant arrival rate,
// run against the provider directly and against the gateway. See bench/README.md for the method and its limits.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/bench/internal/corpus"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	if err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

// headers is a repeatable flag. A value can be a credential, so it is never shown again, not even when it is wrong: the flag package
// repeats the values that Set refuses, hence the separate error.
type headers struct {
	h   http.Header
	err error
}

func (h *headers) String() string { return "" }

func (h *headers) Set(s string) error {
	k, v, ok := strings.Cut(s, ":")
	if k, v = strings.TrimSpace(k), strings.TrimSpace(v); !ok || k == "" || strings.ContainsAny(k, " \t") || !printable(k) || !printable(v) {
		h.err = errors.New("--header: want 'Name: value'")
		return nil
	}
	h.h.Set(k, v)
	return nil
}

// printable refuses what net/http would refuse for every single request.
func printable(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool { return r < ' ' || r > '~' })
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("bench", flag.ContinueOnError)
	fs.SetOutput(stderr)
	b := &bench{log: func(format string, a ...any) { fmt.Fprintf(stderr, format+"\n", a...) }}
	extra := &headers{h: http.Header{}}
	fs.StringVar(&b.scenario, "scenario", passthrough, passthrough+", "+hotPath+" or "+finops)
	fs.StringVar(&b.api, "api", apiChat, "API of the load scenarios: chat, responses or messages")
	mode := fs.String("mode", "both", "answers of the load scenarios: json, sse or both")
	target := fs.String("target", "http://127.0.0.1:18182", "base URL of the gateway, without /v1")
	baseline := fs.String("baseline", "http://127.0.0.1:18181", "base URL of the mock upstream, without /v1")
	fs.Float64Var(&b.plan.RPS, "rps", 100, "arrival rate, constant")
	fs.DurationVar(&b.plan.Duration, "duration", 10*time.Second, "measured time of every run; the corpus ends with its last turn")
	fs.DurationVar(&b.plan.Warmup, "warmup", 2*time.Second, "time at the same rate before the measurement")
	fs.IntVar(&b.plan.Concurrency, "concurrency", 256, "most requests in flight; what is due beyond it is dropped and counted")
	fs.IntVar(&b.rounds, "rounds", 2, "direct and target runs, in the order direct, target, target, direct")
	fs.StringVar(&b.model, "model", "topology-auto", "model named in the requests")
	fs.IntVar(&b.maxTokens, "max-tokens", 128, "length of the answers of the load scenarios")
	timeout := fs.Duration("timeout", 10*time.Second, "for a request, from the moment it was due")
	fs.Var(extra, "header", "header for the target as 'Name: value', repeatable")
	keyEnv := fs.String("api-key-env", "", "environment variable with a bearer key for the target")
	fs.IntVar(&b.pid, "target-pid", 0, "process of the target, for its CPU and memory; its children count too")
	container := fs.String("target-container", "", "Docker container of the target on this machine, instead of --target-pid")
	prices := fs.String("config", "", "gateway.yaml with the prices of the backends, for the savings")
	name := fs.String("name", "topology-gateway", "name of the target in the reports")
	jsonOut := fs.String("json", "", "write the full result to this file, - for stdout")
	csvOut := fs.String("csv", "", "write one line per run to this file, - for stdout")
	mdOut := fs.String("markdown", "-", "write the tables to this file, - for stdout")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if extra.err != nil {
		return extra.err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	switch *mode {
	case "json":
		b.streams = []bool{false}
	case "sse":
		b.streams = []bool{true}
	case "both":
		b.streams = []bool{false, true}
	default:
		return errors.New("--mode must be json, sse or both")
	}
	if paths[b.api] == "" {
		return errors.New("--api must be chat, responses or messages")
	}
	if err := b.plan.Validate(); err != nil {
		return err
	}
	if b.rounds < 1 || b.rounds > 100 || b.maxTokens < 1 || *timeout <= 0 {
		return errors.New("--rounds, --max-tokens and --timeout must be positive")
	}
	for f, u := range map[string]string{"target": *target, "baseline": *baseline} {
		if p, err := url.Parse(u); err != nil || (p.Scheme != "http" && p.Scheme != "https") || p.Host == "" || p.User != nil {
			return fmt.Errorf("--%s must be an http(s) URL without credentials", f)
		}
	}
	if *keyEnv != "" {
		key := strings.TrimSpace(os.Getenv(*keyEnv))
		if key == "" || !printable(key) {
			return fmt.Errorf("the variable %s of --api-key-env has no usable key", *keyEnv)
		}
		extra.h.Set("Authorization", "Bearer "+key)
	}
	if *container != "" {
		out, err := exec.CommandContext(ctx, "docker", "inspect", "--type", "container", "--format", "{{.State.Pid}}", "--", *container).Output()
		if err != nil {
			return fmt.Errorf("cannot find the process of the container: %w", err)
		}
		if b.pid, err = strconv.Atoi(strings.TrimSpace(string(out))); err != nil || b.pid == 0 {
			return errors.New("the container is not running")
		}
	}
	if *prices != "" {
		raw, err := os.ReadFile(*prices)
		if err != nil {
			return err
		}
		if b.prices, err = config.Parse(raw); err != nil {
			return err
		}
	}
	b.baseline = newClient(*baseline, nil, b.plan.Concurrency, *timeout)
	b.target = newClient(*target, extra.h, b.plan.Concurrency, *timeout)

	r := &Report{Name: *name, Scenario: b.scenario, Date: time.Now().UTC().Format(time.RFC3339), RPS: b.plan.RPS, Warmup: b.plan.Warmup.Seconds(),
		Duration: b.plan.Duration.Seconds(), Rounds: b.rounds, Concurrency: b.plan.Concurrency}
	good := 0
	switch b.scenario {
	case passthrough, hotPath:
		prompts := corpus.Passthrough()
		if b.scenario == hotPath {
			prompts = corpus.HotPath()
		}
		for _, stream := range b.streams {
			row, err := b.load(ctx, prompts, stream)
			if err != nil {
				return err
			}
			r.Rows = append(r.Rows, row)
			good += row.Target.Latency.N
		}
	case finops:
		c, err := b.corpus(ctx)
		if err != nil {
			return err
		}
		r.Corpus = c
		good = c.Target.Latency.N
	default:
		return fmt.Errorf("unknown scenario %q", b.scenario)
	}
	for _, o := range []struct {
		path  string
		write func(io.Writer) error
	}{{*jsonOut, func(w io.Writer) error {
		e := json.NewEncoder(w)
		e.SetIndent("", "  ")
		return e.Encode(r)
	}}, {*csvOut, r.csv}, {*mdOut, r.markdown}} {
		if err := output(o.path, stdout, o.write); err != nil {
			return err
		}
	}
	if good == 0 { // after the report, which says why
		return errors.New("the target gave no good answer")
	}
	return nil
}

func output(path string, stdout io.Writer, write func(io.Writer) error) error {
	switch path {
	case "":
		return nil
	case "-":
		return write(stdout)
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	if err := write(f); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
