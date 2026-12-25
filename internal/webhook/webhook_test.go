package webhook

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/go-logr/logr"

	"github.com/TheUnixRoot/topology-gateway-operator/api/v1alpha1"
)

// mux serves the registered webhooks. Setting them up never talks to the API server.
func mux(t *testing.T) http.Handler {
	t.Helper()
	log.SetLogger(logr.Discard())
	s := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	mgr, err := ctrl.NewManager(&rest.Config{Host: "http://127.0.0.1:1"}, ctrl.Options{Scheme: s, Metrics: metricsserver.Options{BindAddress: "0"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := Setup(mgr); err != nil {
		t.Fatal(err)
	}
	return mgr.GetWebhookServer().WebhookMux()
}

func review(t *testing.T, h http.Handler, path string, old, o client.Object) *admissionv1.AdmissionResponse {
	t.Helper()
	raw := func(o client.Object) runtime.RawExtension {
		b, err := json.Marshal(o)
		if err != nil {
			t.Fatal(err)
		}
		return runtime.RawExtension{Raw: b}
	}
	req := &admissionv1.AdmissionRequest{UID: "1", Operation: admissionv1.Create, Name: o.GetName(), Object: raw(o)}
	if old != nil {
		req.Operation, req.OldObject = admissionv1.Update, raw(old)
	}
	body, err := json.Marshal(admissionv1.AdmissionReview{TypeMeta: metav1.TypeMeta{APIVersion: "admission.k8s.io/v1", Kind: "AdmissionReview"}, Request: req})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var out admissionv1.AdmissionReview
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || out.Response == nil {
		t.Fatalf("%s: status %d, %v: %s", path, w.Code, err, w.Body)
	}
	return out.Response
}

func object[T client.Object](o T) T {
	o.SetName("x")
	o.SetNamespace("ns")
	return o
}

func backend(baseURL string) *v1alpha1.InferenceBackend {
	o := object(&v1alpha1.InferenceBackend{})
	o.Spec = v1alpha1.InferenceBackendSpec{BaseURL: baseURL, Capabilities: []v1alpha1.Capability{"chat"}, Models: v1alpha1.BackendModels{Chat: "m"},
		Auth: v1alpha1.BackendAuth{TokenSecretRef: &v1alpha1.SecretKeyRef{Name: "s", Key: "k"}}}
	return o
}

// Every kind through the whole chain: default first, validate the result.
func TestDefaultThenValidate(t *testing.T) {
	h := mux(t)
	card := object(&v1alpha1.FactualCard{})
	card.Spec = v1alpha1.FactualCardSpec{Scope: v1alpha1.CardScope{Domains: []string{"*"}}, Content: "fact"}
	domain := object(&v1alpha1.Domain{})
	domain.Spec.Description = "billing"
	lora := object(&v1alpha1.LoRAAdapter{})
	lora.Spec = v1alpha1.LoRAAdapterSpec{BackendRef: "b", AdapterName: "a"}
	gw := object(&v1alpha1.TopologyGateway{})
	gw.Spec.Backends = []v1alpha1.GatewayBackendRef{{Name: "b"}}
	for kind, tc := range map[string]struct {
		o       client.Object
		patched string
	}{
		"inferencebackend": {backend("https://api.example.com/v1"), "/spec/tier"},
		"loraadapter":      {lora, "/spec/headerName"},
		"domain":           {domain, "/spec/enabled"},
		"factualcard":      {card, "/spec/enabled"},
		"guardpolicy":      {object(&v1alpha1.GuardPolicy{}), "/spec/failMode"},
		"topologygateway":  {gw, "/spec/replicas"},
	} {
		r := review(t, h, "/mutate-topology-theunixroot-dev-v1alpha1-"+kind, nil, tc.o)
		if !r.Allowed || !strings.Contains(string(r.Patch), `"path":"`+tc.patched+`"`) {
			t.Errorf("%s: allowed=%v patch=%s", kind, r.Allowed, r.Patch)
		}
		hookFill(tc.o)
		if r := review(t, h, "/validate-topology-theunixroot-dev-v1alpha1-"+kind, nil, tc.o); !r.Allowed || len(r.Warnings) > 0 {
			t.Errorf("%s: %+v", kind, r)
		}
	}
}

func hookFill(o client.Object) {
	switch x := o.(type) {
	case *v1alpha1.InferenceBackend:
		backendHook.fill(x)
	case *v1alpha1.LoRAAdapter:
		loraHook.fill(x)
	case *v1alpha1.Domain:
		domainHook.fill(x)
	case *v1alpha1.FactualCard:
		cardHook.fill(x)
	case *v1alpha1.GuardPolicy:
		policyHook.fill(x)
	case *v1alpha1.TopologyGateway:
		gatewayHook.fill(x)
	}
}

func TestValidate(t *testing.T) {
	const path = "/validate-topology-theunixroot-dev-v1alpha1-"
	h := mux(t)
	good, bad := backend("https://api.example.com/v1"), backend("https://user:hunter2@api.example.com/v1")
	hookFill(good)
	hookFill(bad)
	r := review(t, h, path+"inferencebackend", nil, bad)
	if r.Allowed || r.Result.Code != http.StatusUnprocessableEntity || !strings.Contains(r.Result.Message, "spec.baseURL") {
		t.Errorf("bad URL: %+v", r)
	}
	if raw, _ := json.Marshal(r); strings.Contains(string(raw), "hunter2") {
		t.Error("the answer repeats the credentials")
	}
	if r := review(t, h, path+"inferencebackend", good, bad); r.Allowed {
		t.Error("an update to a bad URL passes")
	}
	relabelled := bad.DeepCopy()
	relabelled.Labels = map[string]string{"a": "b"}
	if r := review(t, h, path+"inferencebackend", bad, relabelled); !r.Allowed {
		t.Errorf("metadata of an old invalid object cannot be changed: %+v", r.Result)
	}
	deleting := backend("ftp://x")
	deleting.DeletionTimestamp = &metav1.Time{Time: metav1.Now().Time}
	if r := review(t, h, path+"inferencebackend", good, deleting); !r.Allowed {
		t.Error("finalizers of an object that is being deleted cannot be removed")
	}
	audit := object(&v1alpha1.GuardPolicy{})
	audit.Spec.FailMode = v1alpha1.FailModeAudit
	hookFill(audit)
	if r := review(t, h, path+"guardpolicy", nil, audit); !r.Allowed || len(r.Warnings) != 1 {
		t.Errorf("audit mode: %+v", r)
	}
	on := object(&v1alpha1.TopologyGateway{})
	on.Spec.Backends = []v1alpha1.GatewayBackendRef{{Name: "b"}}
	on.Spec.Endpoints.Batch = v1alpha1.BatchEndpoints{Enabled: true, Offpeak: v1alpha1.OffpeakBatch{Enabled: true}}
	hookFill(on)
	off := on.DeepCopy()
	off.Spec.Endpoints.Batch.Offpeak.Enabled = false
	if r := review(t, h, path+"topologygateway", on, off); !r.Allowed || len(r.Warnings) != 1 || !strings.Contains(r.Warnings[0], "every stored task") {
		t.Errorf("disabling the store: %+v", r)
	}
}

// The generated manifests must point at handlers that exist, for every kind.
func TestManifestsMatchTheServer(t *testing.T) {
	h := mux(t)
	f, err := os.Open("../../config/webhook/manifests.yaml")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	d, paths := yaml.NewYAMLOrJSONDecoder(f, 4096), map[string]bool{}
	for {
		var c admissionregistrationv1.ValidatingWebhookConfiguration // same shape as the mutating one for what is read here
		if err := d.Decode(&c); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		for _, w := range c.Webhooks {
			if w.FailurePolicy == nil || *w.FailurePolicy != admissionregistrationv1.Fail || len(w.Rules) != 1 {
				t.Errorf("%s: %+v", w.Name, w)
			}
			p := *w.ClientConfig.Service.Path
			paths[p] = true
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, p, strings.NewReader("{}")))
			if rec.Code == http.StatusNotFound {
				t.Errorf("nothing serves %s", p)
			}
		}
	}
	if len(paths) != 12 {
		t.Errorf("%d webhooks, want 12", len(paths))
	}
}
