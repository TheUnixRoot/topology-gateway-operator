package controller

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/TheUnixRoot/topology-gateway-operator/api/v1alpha1"
)

var (
	// errTerminating means that an old incarnation of a child is still being deleted.
	errTerminating = errors.New("the previous object is still being deleted")
	// errNotOwned means that the name of a child is taken by an object of somebody else.
	errNotOwned = errors.New("the name is taken by an object that does not belong to this gateway")
)

// apply creates a child or updates the fields that mutate sets, and nothing else. It writes only when something changed, and
// never touches an object that the gateway does not control.
func apply[T client.Object](ctx context.Context, r *TopologyGatewayReconciler, gw *v1alpha1.TopologyGateway, obj T, mutate func(T)) (changed bool, err error) {
	obj.SetNamespace(gw.Namespace)
	kind := reflect.TypeOf(obj).Elem().Name()
	if k := obj.GetObjectKind().GroupVersionKind().Kind; k != "" {
		kind = k
	}
	defer func() {
		if err != nil {
			err = fmt.Errorf("%s %q: %w", kind, obj.GetName(), err)
		}
	}()
	key := client.ObjectKeyFromObject(obj)
	live := obj.DeepCopyObject().(T)
	err = r.Get(ctx, key, live)
	if apierrors.IsNotFound(err) {
		mutate(obj)
		if err = controllerutil.SetControllerReference(gw, obj, r.Scheme()); err != nil {
			return false, err
		}
		if err = r.Create(ctx, obj); err == nil {
			return true, nil
		}
		// Whatever the refusal says (a quota refuses before anybody looks at the name), the name can be taken: the cache is
		// behind, or does not hold the object because it lacks the labels the cache selects by.
		live = reflect.New(reflect.TypeOf(obj).Elem()).Interface().(T)
		live.GetObjectKind().SetGroupVersionKind(obj.GetObjectKind().GroupVersionKind())
		if r.Live.Get(ctx, key, live) != nil {
			return false, err
		}
		err = nil
	}
	if err != nil {
		return false, err
	}
	if !metav1.IsControlledBy(live, gw) {
		return false, errNotOwned
	}
	defer func() { reflect.ValueOf(obj).Elem().Set(reflect.ValueOf(live).Elem()) }() // the caller reads the state of the cluster from obj
	if live.GetDeletionTimestamp() != nil {
		return false, errTerminating
	}
	before := live.DeepCopyObject()
	mutate(live)
	if err = controllerutil.SetControllerReference(gw, live, r.Scheme()); err != nil {
		return false, err
	}
	if !equality.Semantic.DeepEqual(before, live) {
		if err = r.Update(ctx, live); err != nil {
			return false, err
		}
		changed = true
	}
	return changed, nil
}

// owned tells whether a child that was applied or read exists and belongs to the gateway. Only then may its name be used: any
// other error of apply leaves open who has the name, now or later.
func owned(gw *v1alpha1.TopologyGateway, o client.Object) bool {
	return o.GetUID() != "" && metav1.IsControlledBy(o, gw)
}

// remove deletes a child, unless it does not exist or belongs to somebody else.
func remove(ctx context.Context, r *TopologyGatewayReconciler, gw *v1alpha1.TopologyGateway, obj client.Object) error {
	obj.SetNamespace(gw.Namespace)
	if err := r.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !metav1.IsControlledBy(obj, gw) || obj.GetDeletionTimestamp() != nil {
		return nil
	}
	uid := obj.GetUID()
	err := r.Delete(ctx, obj, client.Preconditions{UID: &uid}, client.PropagationPolicy(metav1.DeletePropagationBackground))
	return client.IgnoreNotFound(err)
}

func mergeLabels(o client.Object, want map[string]string) {
	l := o.GetLabels()
	if l == nil {
		l = make(map[string]string, len(want))
	}
	for k, v := range want {
		l[k] = v
	}
	o.SetLabels(l)
}

// setAnnotation sets or, with an empty value, removes one annotation.
func setAnnotation(m map[string]string, key, value string) map[string]string {
	if value == "" {
		delete(m, key)
		return m
	}
	if m == nil {
		m = map[string]string{}
	}
	m[key] = value
	return m
}
