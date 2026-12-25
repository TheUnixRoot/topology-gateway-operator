// Command operator runs the control plane of the topology gateway.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"

	"github.com/go-logr/logr"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	ctrlwebhook "sigs.k8s.io/controller-runtime/pkg/webhook"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/controller"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/webhook"
)

// version is set by the linker.
var version = "dev"

type settings struct {
	metricsAddr, probeAddr string
	leaderElect            bool
	leaderNamespace        string
	webhooks               bool
	certDir                string
	namespaces             []string
	gatewayImage           string
	logLevel               slog.Level
	printVersion           bool
}

func parse(args []string, out io.Writer) (settings, error) {
	var s settings
	var namespaces string
	fs := flag.NewFlagSet("operator", flag.ContinueOnError)
	fs.SetOutput(out)
	fs.StringVar(&s.metricsAddr, "metrics-bind-address", ":8080", `address of the Prometheus endpoint, "0" disables it`)
	fs.StringVar(&s.probeAddr, "health-probe-bind-address", ":8081", "address of /healthz and /readyz")
	fs.BoolVar(&s.leaderElect, "leader-elect", false, "elect a leader, needed to run more than one replica")
	fs.StringVar(&s.leaderNamespace, "leader-election-namespace", "", "namespace of the lease, empty means the one the pod runs in")
	fs.BoolVar(&s.webhooks, "enable-webhooks", false, "serve the defaulting and validating webhooks, needs a certificate")
	fs.StringVar(&s.certDir, "webhook-cert-dir", "/tmp/k8s-webhook-server/serving-certs", "directory with tls.crt and tls.key")
	fs.StringVar(&namespaces, "watch-namespace", "", "comma-separated namespaces to watch, empty means all")
	fs.StringVar(&s.gatewayImage, "default-gateway-image", "", "image of the gateways that keep the default repository and tag")
	fs.TextVar(&s.logLevel, "log-level", slog.LevelInfo, "debug, info, warn or error")
	fs.BoolVar(&s.printVersion, "version", false, "print the version and exit")
	if err := fs.Parse(args); err != nil {
		return s, err
	}
	if fs.NArg() > 0 {
		return s, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	for _, n := range strings.Split(namespaces, ",") {
		if n = strings.TrimSpace(n); n != "" {
			s.namespaces = append(s.namespaces, n)
		}
	}
	return s, nil
}

func managerOptions(s settings) ctrl.Options {
	o := ctrl.Options{
		Scheme:                  controller.NewScheme(),
		Cache:                   controller.CacheOptions(s.namespaces),
		Client:                  controller.ClientOptions(),
		Metrics:                 metricsserver.Options{BindAddress: s.metricsAddr},
		HealthProbeBindAddress:  s.probeAddr,
		LeaderElection:          s.leaderElect,
		LeaderElectionID:        "topology-gateway-operator.topology.theunixroot.dev",
		LeaderElectionNamespace: s.leaderNamespace,
		// The process ends right after the manager stops, so the next leader does not have to wait for the lease to expire.
		LeaderElectionReleaseOnCancel: true,
	}
	if s.webhooks {
		o.WebhookServer = ctrlwebhook.NewServer(ctrlwebhook.Options{CertDir: s.certDir,
			TLSOpts: []func(*tls.Config){func(c *tls.Config) { c.MinVersion, c.NextProtos = tls.VersionTLS12, []string{"http/1.1"} }}})
	}
	return o
}

func run(ctx context.Context, s settings) error {
	cfg, err := ctrl.GetConfig()
	if err != nil {
		return err
	}
	mgr, err := ctrl.NewManager(cfg, managerOptions(s))
	if err != nil {
		return err
	}
	if err := controller.Setup(mgr, controller.Options{DefaultGatewayImage: s.gatewayImage}); err != nil {
		return err
	}
	ready := healthz.Ping
	if s.webhooks {
		if err := webhook.Setup(mgr); err != nil {
			return err
		}
		ready = mgr.GetWebhookServer().StartedChecker()
	}
	if err := errors.Join(mgr.AddHealthzCheck("ping", healthz.Ping), mgr.AddReadyzCheck("ready", ready)); err != nil {
		return err
	}
	ctrl.Log.Info("starting", "version", version, "webhooks", s.webhooks, "namespaces", s.namespaces)
	return mgr.Start(ctx)
}

func main() {
	s, err := parse(os.Args[1:], os.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if s.printVersion {
		fmt.Println(version)
		return
	}
	log := logr.FromSlogHandler(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: s.logLevel}))
	ctrl.SetLogger(log)
	klog.SetLogger(log)
	if err := run(ctrl.SetupSignalHandler(), s); err != nil {
		log.Error(err, "the operator stopped")
		os.Exit(1)
	}
}
