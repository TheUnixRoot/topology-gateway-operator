package batch

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

// Drain implements `gateway batch-drain`. It returns 0 when the store accepted the request, also outside the window or when
// single tasks failed, 1 when the store could not be used and 2 for wrong arguments.
func Drain(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("batch-drain", flag.ContinueOnError)
	fs.SetOutput(stderr)
	base := fs.String("url", "", "base URL of the batch store (required)")
	keyFile := fs.String("key-file", "", "file with the API key; the first line that is not blank is used")
	force := fs.Bool("force", false, "run now, also outside the off-peak window")
	wait := fs.Bool("wait", false, "return when the drain has finished")
	timeout := fs.Duration("timeout", 0, "limit of the whole call (default 30s, or 12h with --wait)")
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		return 0
	} else if err != nil {
		return 2
	}
	usage := func(msg string) int {
		fmt.Fprintln(stderr, "batch-drain:", msg)
		return 2
	}
	if fs.NArg() > 0 {
		return usage("unexpected arguments")
	}
	if u, err := url.Parse(*base); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" {
		return usage("--url must be an http(s) URL without credentials or query")
	}
	if *timeout < 0 {
		return usage("--timeout must not be negative")
	}
	if *timeout == 0 {
		*timeout = 30 * time.Second
		if *wait {
			*timeout = 12 * time.Hour
		}
	}
	var key string
	if *keyFile != "" {
		raw, err := os.ReadFile(*keyFile)
		if err != nil {
			fmt.Fprintln(stderr, "batch-drain: cannot read the key file:", err)
			return 1
		}
		for line := range strings.Lines(string(raw)) {
			if key = strings.TrimSpace(line); key != "" {
				break
			}
		}
		if key == "" {
			fmt.Fprintln(stderr, "batch-drain: the key file is empty")
			return 1
		}
	}
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	res, err := NewClient(*base, key, nil).Drain(ctx, *force, *wait)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			fmt.Fprintln(stderr, "batch-drain: no answer within", timeout.String()+"; a drain that has started goes on in the background")
			return 1
		}
		fmt.Fprintln(stderr, "batch-drain:", err)
		return 1
	}
	fmt.Fprintln(stdout, string(oai.Encode(res)))
	return 0
}
