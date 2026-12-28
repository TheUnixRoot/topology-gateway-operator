// Command gateway is the data plane of the Topology Gateway: the LLM gateway itself and the light off-peak batch store.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/batch"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/gateway"
)

var version = "dev"

const usage = `Usage: gateway <command> [flags]

Commands:
  serve         run the data plane and the headless admin API
  batch-store   run the off-peak task store
  batch-drain   ask a batch store to run its pending tasks, then exit
  healthcheck   probe a health endpoint, for container health checks
  version       print the version
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	var err error
	switch args[0] {
	case "serve":
		err = serve(ctx, args[1:], stderr)
	case "batch-store":
		err = batchStore(ctx, args[1:], stderr)
	case "batch-drain":
		return batch.Drain(ctx, args[1:], stdout, stderr)
	case "healthcheck":
		err = healthcheck(ctx, args[1:], stderr)
	case "version", "--version":
		fmt.Fprintln(stdout, version)
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
	default:
		fmt.Fprintf(stderr, "unknown command %q\n\n%s", args[0], usage)
		return 2
	}
	switch {
	case err == nil, errors.Is(err, flag.ErrHelp):
		return 0
	case errors.Is(err, errFlags):
		return 2
	}
	fmt.Fprintln(stderr, "error:", err)
	return 1
}

var errFlags = errors.New("invalid flags")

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

type common struct {
	config, secrets, logLevel string
	watch                     time.Duration
}

func (c *common) register(fs *flag.FlagSet) {
	fs.StringVar(&c.config, "config", "/etc/topology/gateway.yaml", "path of the gateway configuration")
	fs.StringVar(&c.secrets, "secrets-dir", "/etc/topology/secrets", "directory with one credential file per backend")
	fs.StringVar(&c.logLevel, "log-level", "info", "debug, info, warn or error")
	fs.DurationVar(&c.watch, "watch-interval", 2*time.Second, "how often the configuration files are checked for changes, 0 disables it")
}

func (c *common) logger(w io.Writer) (*slog.Logger, error) {
	var l slog.Level
	if err := l.UnmarshalText([]byte(c.logLevel)); err != nil {
		return nil, fmt.Errorf("--log-level: %w", err)
	}
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: l})), nil
}

// reloadOnHangup makes SIGHUP reload the configuration.
func reloadOnHangup(ctx context.Context, s *gateway.Server) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGHUP)
	go func() {
		defer signal.Stop(ch)
		for {
			select {
			case <-ctx.Done():
				return
			case <-ch:
				_, _ = s.Reload() // the outcome is logged and shown by the admin API
			}
		}
	}()
}

func serve(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var c common
	c.register(fs)
	listen := fs.String("listen", ":8080", "address of the data plane")
	admin := fs.String("admin-listen", ":9090", "address of the admin API")
	origins := fs.String("admin-cors-origins", os.Getenv("ADMIN_CORS_ORIGINS"), "comma-separated origins allowed on the admin API, besides the configured ones")
	drainDelay := fs.Duration("drain-delay", 5*time.Second, "how long to keep accepting requests after a termination signal")
	drainTimeout := fs.Duration("drain-timeout", 45*time.Second, "how long to wait for the requests in flight")
	if err := parse(fs, args); err != nil {
		return err
	}
	log, err := c.logger(stderr)
	if err != nil {
		return err
	}
	o := gateway.Options{ConfigPath: c.config, SecretsDir: c.secrets, AdminKey: strings.TrimSpace(os.Getenv("ADMIN_API_KEY")), Version: version, Logger: log}
	for _, x := range strings.Split(*origins, ",") {
		if x = strings.TrimSpace(x); x != "" {
			o.CORSOrigins = append(o.CORSOrigins, x)
		}
	}
	s, err := gateway.New(o)
	if err != nil {
		return err
	}
	reloadOnHangup(ctx, s)
	dl, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	al, err := net.Listen("tcp", *admin)
	if err != nil {
		_ = dl.Close()
		return err
	}
	log.Info("gateway listening", "version", version, "data", dl.Addr().String(), "admin", al.Addr().String())
	return s.Serve(ctx, dl, al, c.watch, *drainDelay, *drainTimeout)
}

func batchStore(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("batch-store", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var c common
	c.register(fs)
	listen := fs.String("listen", ":8080", "address of the internal API")
	metrics := fs.String("metrics-listen", ":9090", "address of /metrics, with what the tasks cost")
	db := fs.String("db", "/data/tasks.db", "path of the SQLite database")
	if err := parse(fs, args); err != nil {
		return err
	}
	log, err := c.logger(stderr)
	if err != nil {
		return err
	}
	s, err := gateway.New(gateway.Options{ConfigPath: c.config, SecretsDir: c.secrets, Version: version, Logger: log})
	if err != nil {
		return err
	}
	reloadOnHangup(ctx, s)
	store, err := batch.Open(*db, time.Now)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	ml, err := net.Listen("tcp", *metrics)
	if err != nil {
		return err
	}
	ms := &http.Server{Handler: s.StoreMetricsHandler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second}
	defer func() { _ = ms.Close() }() // last: the tasks that end during the shutdown cost money too
	srv := batch.NewServer(batch.ServerOptions{Store: store, Executor: gateway.NewExecutor(s), Keys: s.StoreKeys, Logger: log, Now: time.Now})
	bg, stop := context.WithCancel(context.Background())
	defer stop()
	go s.Background(bg, c.watch)
	hs := &http.Server{Addr: *listen, Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second}
	errc := make(chan error, 2)
	go func() { errc <- hs.ListenAndServe() }()
	go func() { errc <- ms.Serve(ml) }()
	log.Info("batch store listening", "version", version, "address", *listen, "metrics", ml.Addr().String())
	select {
	case err = <-errc:
	case <-ctx.Done():
	}
	srv.Close() // puts the running tasks back in the queue
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = hs.Shutdown(sctx)
	return err
}

func healthcheck(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("healthcheck", flag.ContinueOnError)
	fs.SetOutput(stderr)
	url := fs.String("url", "http://127.0.0.1:9090/readyz", "health endpoint")
	timeout := fs.Duration("timeout", 3*time.Second, "request timeout")
	if err := parse(fs, args); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, *url, nil)
	if err != nil {
		return err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("unhealthy: %s", res.Status)
	}
	return nil
}
