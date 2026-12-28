// Command topology signs developers in to a Topology Gateway and connects their coding agents to it.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/cli"
)

var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	context.AfterFunc(ctx, stop) // a second signal ends the process at once
	code := cli.Run(ctx, os.Args[1:], os.Stdout, os.Stderr, version)
	stop()
	os.Exit(code)
}
