package controller

import (
	"context"
	"errors"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func setCondition(l *[]metav1.Condition, generation int64, kind string, ok bool, reason, message string) {
	s := metav1.ConditionFalse
	if ok {
		s = metav1.ConditionTrue
	}
	apimeta.SetStatusCondition(l, metav1.Condition{Type: kind, Status: s, Reason: reason, Message: cut(message, 8192), ObservedGeneration: generation})
}

// patchStatus writes the difference between two versions of an object, unless somebody else wrote in between.
func patchStatus(ctx context.Context, c client.Client, before, after client.Object) error {
	return c.Status().Patch(ctx, after, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
}

func isConflict(err error) bool { return apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) }

// isTransient recognises failures of the API server or of the way to it, as opposed to a refusal.
func isTransient(err error) bool {
	if err == nil || errors.Is(err, errNotOwned) || errors.Is(err, errTerminating) {
		return false
	}
	var s apierrors.APIStatus
	if !errors.As(err, &s) {
		return !apimeta.IsNoMatchError(err)
	}
	return apierrors.IsServiceUnavailable(err) || apierrors.IsServerTimeout(err) || apierrors.IsTooManyRequests(err) || apierrors.IsTimeout(err)
}

func quantity(s string) resource.Quantity {
	q, _ := resource.ParseQuantity(s)
	return q
}
