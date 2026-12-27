package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
)

// Limits of the names Kubernetes derives pods, labels and host names from.
const (
	maxLabel   = 63
	maxCronJob = 52
)

// childName derives the name of a child object, which is also valid as a label value and as a host name (DNS-1035): dots become
// dashes, a leading digit gets a "gw-" prefix, and names that do not fit are cut and get a hash of the whole name. Two owners
// can still map to the same name ("a.b" and "a-b"); the reconciler then refuses to touch the objects of the other one.
func childName(owner, suffix string, limit int) string {
	base := strings.ReplaceAll(owner, ".", "-")
	if base != "" && base[0] >= '0' && base[0] <= '9' {
		base = "gw-" + base
	}
	if len(base)+len(suffix) <= limit {
		return base + suffix
	}
	h := sha256.Sum256([]byte(owner + suffix))
	tail := "-" + hex.EncodeToString(h[:4]) + suffix
	return strings.TrimRight(base[:limit-len(tail)], "-") + tail
}

// names of every object that belongs to a gateway.
type names struct {
	Gateway        string // Deployment, Service, PodDisruptionBudget, HorizontalPodAutoscaler, NetworkPolicy, ServiceMonitor
	ServiceAccount string // never equal to the gateway name: "default" is taken in every namespace
	Config         string
	BatchStore     string // Deployment, Service, PersistentVolumeClaim, NetworkPolicy
	BatchMetrics   string // NetworkPolicy
	BatchDrain     string // CronJob
}

func namesFor(gateway string) names {
	return names{
		Gateway:        childName(gateway, "", maxLabel),
		ServiceAccount: childName(gateway, "-gateway", maxLabel),
		Config:         childName(gateway, "-config", maxLabel),
		BatchStore:     childName(gateway, "-batch-store", maxLabel),
		BatchMetrics:   childName(gateway, "-batch-store-metrics", maxLabel),
		BatchDrain:     childName(gateway, "-batch-drain", maxCronJob),
	}
}

func batchStoreURL(n names, namespace string) string {
	return fmt.Sprintf("http://%s.%s.svc:%d", n.BatchStore, namespace, dataPort)
}

// Components of a gateway, used as label values.
const (
	componentGateway    = "gateway"
	componentBatchStore = "batch-store"
	componentBatchDrain = "batch-drain"

	labelComponent = "app.kubernetes.io/component"
	labelManagedBy = "app.kubernetes.io/managed-by"
	managedBy      = "topology-gateway-operator"
)

// selectorLabels never change during the life of a gateway: selectors are immutable.
func selectorLabels(gateway, component string) map[string]string {
	return map[string]string{
		"app.kubernetes.io/name":     "topology-gateway",
		"app.kubernetes.io/instance": childName(gateway, "", maxLabel),
		labelComponent:               component,
	}
}

func childLabels(gateway, component string) map[string]string {
	l := selectorLabels(gateway, component)
	l[labelManagedBy] = managedBy
	return l
}
