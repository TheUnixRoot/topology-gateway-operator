// Command mock-upstream is the model provider of the benchmark: deterministic answers for chat completions, responses, messages,
// embeddings and System 1, with a configurable latency. GET /stats tells how many requests arrived with raw personal data.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/bench/internal/corpus"
	"github.com/TheUnixRoot/topology-gateway-operator/bench/internal/mock"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], os.Stderr)
	stop()
	switch {
	case err == nil, errors.Is(err, flag.ErrHelp):
	default:
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("mock-upstream", flag.ContinueOnError)
	fs.SetOutput(stderr)
	listen := fs.String("listen", "127.0.0.1:18181", "address")
	var o mock.Options
	fs.DurationVar(&o.TTFT, "ttft", 20*time.Millisecond, "time from the arrival of a request to the first token")
	fs.DurationVar(&o.InterToken, "inter-token", 2*time.Millisecond, "time between two tokens")
	fs.IntVar(&o.Tokens, "tokens", 64, "tokens of an answer when the request has no limit")
	fs.BoolVar(&o.Echo, "echo", true, "begin the answer with the last text of the user; needed to check that personal data comes back")
	fs.IntVar(&o.ChunkBytes, "chunk-bytes", 12, "bytes of the echoed text in every event of a stream")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if o.TTFT < 0 || o.InterToken < 0 || o.Tokens < 0 || o.ChunkBytes < 1 {
		return errors.New("negative latency, negative tokens or empty chunks")
	}
	o.Values, o.Art9 = corpus.Watched()
	l, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: mock.New(o), ReadHeaderTimeout: 10 * time.Second}
	fmt.Fprintf(stderr, "mock-upstream listens on %s, ttft %s, inter-token %s\n", l.Addr(), o.TTFT, o.InterToken)
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	if err := srv.Serve(l); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
