package controller

import (
	"context"
	"errors"
	"fmt"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/TheUnixRoot/topology-gateway-operator/api/v1alpha1"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
)

// sealedSecrets fails the reads of Secrets only.
type sealedSecrets struct {
	client.Reader
	err error
}

func (r sealedSecrets) Get(ctx context.Context, key client.ObjectKey, o client.Object, opts ...client.GetOption) error {
	if _, ok := o.(*corev1.Secret); ok {
		return r.err
	}
	return r.Reader.Get(ctx, key, o, opts...)
}

// A Secret that the API server refuses or cannot decrypt keeps the last good configuration too, for as long as it takes.
func TestBudgetsApplyWhileSecretsCannotBeRead(t *testing.T) {
	for name, broken := range map[string]error{
		"Forbidden":     apierrors.NewForbidden(corev1.Resource("secrets"), "main-token", errors.New("no")),
		"InternalError": apierrors.NewInternalError(errors.New("KMS")),
	} {
		t.Run(name, func(t *testing.T) {
			w, p := newWorld(t), newPrometheus(t)
			p.spends("backend", 20)
			w.create(testTeam("backend"))
			w.quickstart(p.enforced(func(b *v1alpha1.GatewayBudgets) { b.EvaluationIntervalSeconds = 3600 }))
			w.decision("gw", "backend", config.BudgetNormal, config.ActionNone)
			w.converged("gw")

			gateways, budgets := w.restarted()
			gateways.Live = sealedSecrets{mgr.GetAPIReader(), broken}
			p.spends("backend", 105)
			if _, err := budgets.Reconcile(w.ctx, w.request("gw")); err != nil {
				t.Fatal(err)
			}
			w.eventually("the pods get the decision", func() error { // the operator of the suite can read, and has the old one
				if _, err := gateways.Reconcile(w.ctx, w.request("gw")); err != nil && !errors.Is(err, broken) {
					t.Errorf("error = %v", err)
				}
				cm := &corev1.ConfigMap{}
				w.mustGet("gw-config", cm)
				c, err := config.Parse([]byte(cm.Data[configKey]))
				if err != nil {
					t.Fatal(err)
				}
				if b := c.Team("backend").Budget; b == nil || b.State != config.BudgetHard || b.Action != config.ActionBlock {
					return fmt.Errorf("%+v", b)
				}
				return nil
			})
		})
	}
}
