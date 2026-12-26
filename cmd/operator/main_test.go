package main

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/controller"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/webhook"
)

func TestParse(t *testing.T) {
	s, err := parse(nil, io.Discard)
	if err != nil || s.metricsAddr != ":8080" || s.probeAddr != ":8081" || s.leaderElect || s.webhooks || s.namespaces != nil || s.gatewayImage != "" {
		t.Errorf("defaults: %+v %v", s, err)
	}
	s, err = parse([]string{"--metrics-bind-address=0", "--health-probe-bind-address=:9", "--leader-elect", "--enable-webhooks", "--watch-namespace= a,,b ",
		"--default-gateway-image=r/x:1", "--webhook-cert-dir=/certs", "--log-level=debug"}, io.Discard)
	if err != nil || s.metricsAddr != "0" || s.probeAddr != ":9" || !s.leaderElect || !s.webhooks || !slices.Equal(s.namespaces, []string{"a", "b"}) ||
		s.gatewayImage != "r/x:1" || s.certDir != "/certs" || s.logLevel != slog.LevelDebug {
		t.Errorf("flags: %+v %v", s, err)
	}
	for _, args := range [][]string{{"--nope"}, {"extra"}, {"--log-level=loud"}} {
		if _, err := parse(args, io.Discard); err == nil {
			t.Errorf("%v is accepted", args)
		}
	}
}

// Everything can be wired together with the options of the command line, webhooks included.
func TestManager(t *testing.T) {
	o := managerOptions(settings{metricsAddr: "0", probeAddr: "0", webhooks: true, certDir: t.TempDir(), namespaces: []string{"a", "b"}})
	if len(o.Cache.DefaultNamespaces) != 2 || o.WebhookServer == nil {
		t.Errorf("options: %+v", o)
	}
	// No API server: only the wiring is under test, see internal/controller for the rest.
	m := meta.NewDefaultRESTMapper(nil)
	for gvk := range o.Scheme.AllKnownTypes() {
		m.Add(gvk, meta.RESTScopeNamespace)
	}
	o.MapperProvider = func(*rest.Config, *http.Client) (meta.RESTMapper, error) { return m, nil }
	o.Controller.SkipNameValidation = new(true) // the names are global, and -count=2 registers them twice
	mgr, err := ctrl.NewManager(&rest.Config{Host: "http://127.0.0.1:1"}, o)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(controller.Setup(mgr, controller.Options{}), webhook.Setup(mgr)); err != nil {
		t.Error(err)
	}
	if o := managerOptions(settings{}); o.WebhookServer != nil || o.LeaderElection || len(o.Cache.DefaultNamespaces) != 0 {
		t.Errorf("options: %+v", o)
	}
}
