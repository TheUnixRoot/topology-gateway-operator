package controller

import (
	"fmt"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/TheUnixRoot/topology-gateway-operator/api/v1alpha1"
)

// The costs of the stored tasks are only in the metrics of the batch store. Prometheus must find them like those of the gateway.
func TestPrometheusFindsTheBatchStore(t *testing.T) {
	w := newWorld(t)
	w.quickstart(func(g *v1alpha1.TopologyGateway) {
		g.Spec.Endpoints.Batch = v1alpha1.BatchEndpoints{Enabled: true, Offpeak: v1alpha1.OffpeakBatch{Enabled: true}}
		g.Spec.NetworkPolicy.Enabled = true
	})
	w.available("gw-batch-store")
	w.status("gw", v1alpha1.ConditionBatchStoreReady, true, "Available")
	gw := defaulted(w.gateway("gw"))

	pods := w.deployment("gw-batch-store").Spec.Template
	if p := pods.Spec.Containers[0].Ports; len(p) != 2 || p[1].Name != "metrics" || p[1].ContainerPort != 9090 {
		t.Errorf("ports: %+v", p)
	}
	for k, v := range map[string]string{"scrape": "true", "port": "9090", "path": "/metrics"} {
		if pods.Annotations["prometheus.io/"+k] != v {
			t.Errorf("annotations: %v", pods.Annotations)
		}
	}

	// Anybody reaches the metrics, as on the pods of the gateway, and still nobody but its clients the store.
	var l networkingv1.NetworkPolicyList
	if err := k8s.List(w.ctx, &l); err != nil {
		t.Fatal(err)
	}
	open := map[string]bool{}
	for _, np := range l.Items {
		s, err := metav1.LabelSelectorAsSelector(&np.Spec.PodSelector)
		if err != nil {
			t.Fatal(err)
		}
		if np.Namespace != w.ns || !s.Matches(labels.Set(pods.Labels)) {
			continue
		}
		for _, r := range np.Spec.Ingress {
			for _, p := range r.Ports {
				open[p.Port.String()] = open[p.Port.String()] || len(r.From) == 0
			}
		}
	}
	if fmt.Sprint(open) != "map[8080:false 9090:true]" {
		t.Errorf("ports open to everybody: %v", open)
	}

	// Each Service has the port of exactly one endpoint of the ServiceMonitor.
	sm := newServiceMonitor("gw")
	mutateServiceMonitor(gw)(sm)
	match, _, _ := unstructured.NestedStringMap(sm.Object, "spec", "selector", "matchLabels")
	endpoints, _, _ := unstructured.NestedSlice(sm.Object, "spec", "endpoints")
	for name, port := range map[string]string{"gw": "admin", "gw-batch-store": "metrics"} {
		svc := &corev1.Service{}
		w.mustGet(name, svc)
		if !labels.SelectorFromSet(match).Matches(labels.Set(svc.Labels)) {
			t.Errorf("the ServiceMonitor selects %v, the Service %s has %v", match, name, svc.Labels)
		}
		var found []string
		for _, e := range endpoints {
			for _, p := range svc.Spec.Ports {
				if p.Name == e.(map[string]any)["port"] && p.TargetPort == intstr.FromString(p.Name) {
					found = append(found, p.Name)
				}
			}
		}
		if len(found) != 1 || found[0] != port {
			t.Errorf("Service %s: endpoints %v, want %s", name, found, port)
		}
	}

	update(w, "gw", &v1alpha1.TopologyGateway{}, func(g *v1alpha1.TopologyGateway) {
		g.Spec.NetworkPolicy.Enabled, g.Spec.Metrics.Enabled = false, ptr(false)
	})
	w.gone("gw-batch-store-metrics", &networkingv1.NetworkPolicy{})
	w.eventually("the annotations are gone", func() error {
		if a := w.deployment("gw-batch-store").Spec.Template.Annotations; a["prometheus.io/scrape"] != "" {
			return fmt.Errorf("%v", a)
		}
		return nil
	})
	update(w, "gw", &v1alpha1.TopologyGateway{}, func(g *v1alpha1.TopologyGateway) { g.Spec.NetworkPolicy.Enabled = true })
	w.eventually("the policy is back", func() error { return w.get("gw-batch-store-metrics", &networkingv1.NetworkPolicy{}) })
	update(w, "gw", &v1alpha1.TopologyGateway{}, func(g *v1alpha1.TopologyGateway) { g.Spec.Endpoints.Batch.Offpeak.Enabled = false })
	w.gone("gw-batch-store-metrics", &networkingv1.NetworkPolicy{})
}
