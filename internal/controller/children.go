package controller

import (
	"maps"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/TheUnixRoot/topology-gateway-operator/api/v1alpha1"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/validation"
)

const (
	dataPort  = 8080
	adminPort = 9090

	configKey  = "gateway.yaml"
	configDir  = "/etc/topology"
	configPath = configDir + "/" + configKey
	secretsDir = configDir + "/secrets"

	runAs = int64(65532)

	annotationConfigHash = "topology.theunixroot.dev/config-hash"
	annotationSecretHash = "topology.theunixroot.dev/secret-hash"
)

var serviceMonitorGVK = schema.GroupVersionKind{Group: "monitoring.coreos.com", Version: "v1", Kind: "ServiceMonitor"}

func ptr[T any](v T) *T { return &v }

func meta(name string) metav1.ObjectMeta { return metav1.ObjectMeta{Name: name} }

// image joins repository and tag, or digest. The operator-wide default replaces an image the gateway did not choose.
func image(gw *v1alpha1.TopologyGateway, operatorDefault string) string {
	i := gw.Spec.Image
	if operatorDefault != "" && i.Repository == validation.DefaultImageRepository && i.Tag == validation.DefaultImageTag {
		return operatorDefault
	}
	if strings.HasPrefix(i.Tag, "sha256:") {
		return i.Repository + "@" + i.Tag
	}
	return i.Repository + ":" + i.Tag
}

// resources fills the requests the user did not set: the scheduler and the autoscaler need them.
func resources(in corev1.ResourceRequirements) corev1.ResourceRequirements {
	out := *in.DeepCopy()
	for name, v := range map[corev1.ResourceName]string{corev1.ResourceCPU: "100m", corev1.ResourceMemory: "128Mi"} {
		if _, ok := out.Requests[name]; ok {
			continue
		}
		q, limited := out.Limits[name]
		if !limited {
			q = resource.MustParse(v)
		}
		if out.Requests == nil {
			out.Requests = corev1.ResourceList{}
		}
		out.Requests[name] = q
	}
	return out
}

// configVolume projects the configuration (when named) and the secrets in one volume: a second mount inside a read-only one
// would fail. Secrets are optional, so that a missing one never blocks the pods.
func configVolume(configMap string, files []secretFile) corev1.Volume {
	p := &corev1.ProjectedVolumeSource{DefaultMode: ptr(int32(0o440))}
	if configMap != "" {
		p.Sources = append(p.Sources, corev1.VolumeProjection{ConfigMap: &corev1.ConfigMapProjection{
			LocalObjectReference: corev1.LocalObjectReference{Name: configMap},
			Items:                []corev1.KeyToPath{{Key: configKey, Path: configKey}}}})
	}
	for _, f := range files {
		p.Sources = append(p.Sources, corev1.VolumeProjection{Secret: &corev1.SecretProjection{
			LocalObjectReference: corev1.LocalObjectReference{Name: f.Ref.Name},
			Items:                []corev1.KeyToPath{{Key: f.Ref.Key, Path: "secrets/" + f.File}},
			Optional:             ptr(true)}})
	}
	return corev1.Volume{Name: "config", VolumeSource: corev1.VolumeSource{Projected: p}}
}

func probe(path, port string, period, failures int32) *corev1.Probe {
	return &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: path, Port: intstr.FromString(port), Scheme: corev1.URISchemeHTTP}},
		PeriodSeconds: period, TimeoutSeconds: 3, SuccessThreshold: 1, FailureThreshold: failures}
}

// podSpec returns a hardened pod with one container. Every field the API server would default is set, so that comparing it with
// the live object is exact.
func podSpec(serviceAccount string, c corev1.Container, volumes ...corev1.Volume) corev1.PodSpec {
	c.TerminationMessagePath, c.TerminationMessagePolicy = corev1.TerminationMessagePathDefault, corev1.TerminationMessageReadFile
	c.SecurityContext = &corev1.SecurityContext{AllowPrivilegeEscalation: ptr(false), ReadOnlyRootFilesystem: ptr(true),
		Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}}
	c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: "tmp", MountPath: "/tmp"})
	return corev1.PodSpec{
		ServiceAccountName:            serviceAccount,
		DeprecatedServiceAccount:      serviceAccount,
		AutomountServiceAccountToken:  ptr(false),
		EnableServiceLinks:            ptr(false),
		RestartPolicy:                 corev1.RestartPolicyAlways,
		DNSPolicy:                     corev1.DNSClusterFirst,
		SchedulerName:                 corev1.DefaultSchedulerName,
		TerminationGracePeriodSeconds: ptr(int64(60)),
		SecurityContext: &corev1.PodSecurityContext{RunAsNonRoot: ptr(true), RunAsUser: ptr(runAs), RunAsGroup: ptr(runAs), FSGroup: ptr(runAs),
			SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
		Containers: []corev1.Container{c},
		Volumes:    append(volumes, corev1.Volume{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}),
	}
}

func configMount() corev1.VolumeMount {
	return corev1.VolumeMount{Name: "config", MountPath: configDir, ReadOnly: true}
}

func mutateServiceAccount(gw *v1alpha1.TopologyGateway) func(*corev1.ServiceAccount) {
	return func(o *corev1.ServiceAccount) {
		mergeLabels(o, childLabels(gw.Name, componentGateway))
		o.AutomountServiceAccountToken = ptr(false)
	}
}

func mutateConfigMap(gw *v1alpha1.TopologyGateway, raw []byte, hash string) func(*corev1.ConfigMap) {
	return func(o *corev1.ConfigMap) {
		mergeLabels(o, childLabels(gw.Name, componentGateway))
		o.Annotations = setAnnotation(o.Annotations, annotationConfigHash, hash)
		o.Data, o.BinaryData = map[string]string{configKey: string(raw)}, nil
	}
}

// mutateTemplate sets our part of a pod template and keeps foreign annotations, such as the one of kubectl rollout restart.
func mutateTemplate(t *corev1.PodTemplateSpec, labels map[string]string, secretHash string, spec corev1.PodSpec) {
	if t.Labels == nil {
		t.Labels = map[string]string{}
	}
	maps.Copy(t.Labels, labels)
	t.Annotations = setAnnotation(t.Annotations, annotationSecretHash, secretHash)
	t.Spec = spec
}

// gatewayPod is what the two Deployments of a gateway share.
type gatewayPod struct {
	image      string
	secretHash string
	files      []secretFile
}

// mutateDeployment never owns the replicas while autoscaling is enabled, except to leave zero when the autoscaler does not exist
// yet: an autoscaler ignores a Deployment scaled to zero.
func mutateDeployment(gw *v1alpha1.TopologyGateway, n names, p gatewayPod, autoscalerExists bool) func(*appsv1.Deployment) {
	return func(o *appsv1.Deployment) {
		s, sel, labels := &gw.Spec, selectorLabels(gw.Name, componentGateway), childLabels(gw.Name, componentGateway)
		mergeLabels(o, labels)
		if o.CreationTimestamp.IsZero() {
			o.Spec.Selector = &metav1.LabelSelector{MatchLabels: sel}
		}
		switch r := o.Spec.Replicas; {
		case !s.Autoscaling.Enabled:
			o.Spec.Replicas = ptr(*s.Replicas)
		case r == nil || (*r == 0 && !autoscalerExists):
			o.Spec.Replicas = ptr(s.Autoscaling.MinReplicas)
		}
		o.Spec.Strategy = appsv1.DeploymentStrategy{Type: appsv1.RollingUpdateDeploymentStrategyType,
			RollingUpdate: &appsv1.RollingUpdateDeployment{MaxUnavailable: ptr(intstr.FromInt32(0)), MaxSurge: ptr(intstr.FromInt32(1))}}
		startup := probe("/healthz", "admin", 2, 30)
		spec := podSpec(n.ServiceAccount, corev1.Container{
			Name: "gateway", Image: p.image, ImagePullPolicy: s.Image.PullPolicy, Resources: resources(s.Resources),
			Args: []string{"serve", "--config=" + configPath, "--secrets-dir=" + secretsDir, "--listen=:8080", "--admin-listen=:9090"},
			Ports: []corev1.ContainerPort{{Name: "http", ContainerPort: dataPort, Protocol: corev1.ProtocolTCP},
				{Name: "admin", ContainerPort: adminPort, Protocol: corev1.ProtocolTCP}},
			StartupProbe: startup, LivenessProbe: probe("/healthz", "admin", 10, 3), ReadinessProbe: probe("/readyz", "admin", 5, 2),
			VolumeMounts: []corev1.VolumeMount{configMount()},
		}, configVolume(n.Config, p.files))
		spec.TopologySpreadConstraints = []corev1.TopologySpreadConstraint{{MaxSkew: 1, TopologyKey: corev1.LabelHostname,
			WhenUnsatisfiable: corev1.ScheduleAnyway, LabelSelector: &metav1.LabelSelector{MatchLabels: sel}}}
		mutateTemplate(&o.Spec.Template, labels, p.secretHash, spec)
		annotateScrape(gw, &o.Spec.Template)
	}
}

// annotateScrape tells a Prometheus that finds its targets by annotations where the metrics of a pod are.
func annotateScrape(gw *v1alpha1.TopologyGateway, t *corev1.PodTemplateSpec) {
	scrape, port, path := "", "", ""
	if *gw.Spec.Metrics.Enabled {
		scrape, port, path = "true", "9090", "/metrics"
	}
	t.Annotations = setAnnotation(t.Annotations, "prometheus.io/scrape", scrape)
	t.Annotations = setAnnotation(t.Annotations, "prometheus.io/port", port)
	t.Annotations = setAnnotation(t.Annotations, "prometheus.io/path", path)
}

// servicePort is a named port of a Service and of the pods behind it.
type servicePort struct {
	name string
	port int32
}

func mutateService(typ corev1.ServiceType, labels, selector map[string]string, ports ...servicePort) func(*corev1.Service) {
	return func(o *corev1.Service) {
		mergeLabels(o, labels)
		nodePorts := map[string]int32{}
		if typ != corev1.ServiceTypeClusterIP { // keep what the cluster allocated
			for _, p := range o.Spec.Ports {
				nodePorts[p.Name] = p.NodePort
			}
		}
		o.Spec.Type, o.Spec.Selector, o.Spec.Ports = typ, selector, nil
		for _, p := range ports {
			o.Spec.Ports = append(o.Spec.Ports, corev1.ServicePort{Name: p.name, Port: p.port, Protocol: corev1.ProtocolTCP,
				TargetPort: intstr.FromString(p.name), NodePort: nodePorts[p.name]})
		}
	}
}

func mutatePDB(gw *v1alpha1.TopologyGateway) func(*policyv1.PodDisruptionBudget) {
	return func(o *policyv1.PodDisruptionBudget) {
		mergeLabels(o, childLabels(gw.Name, componentGateway))
		o.Spec.MinAvailable, o.Spec.MaxUnavailable = ptr(intstr.FromInt32(*gw.Spec.PDB.MinAvailable)), nil
		o.Spec.Selector = &metav1.LabelSelector{MatchLabels: selectorLabels(gw.Name, componentGateway)}
	}
}

func mutateHPA(gw *v1alpha1.TopologyGateway, n names) func(*autoscalingv2.HorizontalPodAutoscaler) {
	return func(o *autoscalingv2.HorizontalPodAutoscaler) {
		a := &gw.Spec.Autoscaling
		mergeLabels(o, childLabels(gw.Name, componentGateway))
		o.Spec.ScaleTargetRef = autoscalingv2.CrossVersionObjectReference{APIVersion: "apps/v1", Kind: "Deployment", Name: n.Gateway}
		o.Spec.MinReplicas, o.Spec.MaxReplicas = ptr(a.MinReplicas), a.MaxReplicas
		o.Spec.Metrics = []autoscalingv2.MetricSpec{{Type: autoscalingv2.ResourceMetricSourceType, Resource: &autoscalingv2.ResourceMetricSource{
			Name:   corev1.ResourceCPU,
			Target: autoscalingv2.MetricTarget{Type: autoscalingv2.UtilizationMetricType, AverageUtilization: ptr(a.TargetCPUUtilizationPercentage)}}}}
	}
}

func policyPorts(protocol corev1.Protocol, ports ...int32) (l []networkingv1.NetworkPolicyPort) {
	for _, p := range ports {
		l = append(l, networkingv1.NetworkPolicyPort{Protocol: ptr(protocol), Port: ptr(intstr.FromInt32(p))})
	}
	return l
}

// mutateNetworkPolicy opens the ports of one component. Without external egress its pods only reach other pods and DNS.
func mutateNetworkPolicy(gw *v1alpha1.TopologyGateway, component string, from []networkingv1.NetworkPolicyPeer, ports ...int32) func(*networkingv1.NetworkPolicy) {
	return func(o *networkingv1.NetworkPolicy) {
		mergeLabels(o, childLabels(gw.Name, component))
		egress := []networkingv1.NetworkPolicyEgressRule{{}}
		if !*gw.Spec.NetworkPolicy.AllowExternalEgress {
			egress = []networkingv1.NetworkPolicyEgressRule{
				{To: []networkingv1.NetworkPolicyPeer{{NamespaceSelector: &metav1.LabelSelector{}}}},
				{Ports: append(policyPorts(corev1.ProtocolUDP, 53), policyPorts(corev1.ProtocolTCP, 53)...)},
			}
		}
		o.Spec = networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: selectorLabels(gw.Name, component)},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			Ingress:     []networkingv1.NetworkPolicyIngressRule{{From: from, Ports: policyPorts(corev1.ProtocolTCP, ports...)}},
			Egress:      egress,
		}
	}
}

func newServiceMonitor(name string) *unstructured.Unstructured {
	o := &unstructured.Unstructured{}
	o.SetGroupVersionKind(serviceMonitorGVK)
	o.SetName(name)
	return o
}

// mutateServiceMonitor selects the Service of the gateway, and the one of its batch store, which counts what the stored tasks cost.
// Each of them only has the port of one endpoint, and the labels that Prometheus adds (job, pod) keep their series apart.
func mutateServiceMonitor(gw *v1alpha1.TopologyGateway) func(*unstructured.Unstructured) {
	return func(o *unstructured.Unstructured) {
		mergeLabels(o, childLabels(gw.Name, componentGateway))
		sel := map[string]any{}
		for k, v := range selectorLabels(gw.Name, componentGateway) {
			sel[k] = v
		}
		endpoints := []any{map[string]any{"port": "admin", "path": "/metrics"}}
		if batchStoreEnabled(gw) {
			delete(sel, labelComponent)
			endpoints = append(endpoints, map[string]any{"port": "metrics", "path": "/metrics"})
		}
		o.Object["spec"] = map[string]any{"selector": map[string]any{"matchLabels": sel}, "endpoints": endpoints}
	}
}

// mutatePVC sizes the volume of the batch store. A volume never shrinks, and only grows once it is bound: the API server
// refuses anything else.
func mutatePVC(gw *v1alpha1.TopologyGateway) func(*corev1.PersistentVolumeClaim) {
	return func(o *corev1.PersistentVolumeClaim) {
		off := &gw.Spec.Endpoints.Batch.Offpeak
		mergeLabels(o, childLabels(gw.Name, componentBatchStore))
		want := resource.MustParse(off.StorageSize) // validated
		if o.CreationTimestamp.IsZero() {
			o.Spec.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}
			if off.StorageClassName != "" {
				o.Spec.StorageClassName = ptr(off.StorageClassName)
			}
		} else if have := o.Spec.Resources.Requests[corev1.ResourceStorage]; o.Status.Phase != corev1.ClaimBound || want.Cmp(have) <= 0 {
			return
		}
		o.Spec.Resources.Requests = corev1.ResourceList{corev1.ResourceStorage: want}
	}
}

func mutateBatchStore(gw *v1alpha1.TopologyGateway, n names, p gatewayPod) func(*appsv1.Deployment) {
	return func(o *appsv1.Deployment) {
		sel, labels := selectorLabels(gw.Name, componentBatchStore), childLabels(gw.Name, componentBatchStore)
		mergeLabels(o, labels)
		if o.CreationTimestamp.IsZero() {
			o.Spec.Selector = &metav1.LabelSelector{MatchLabels: sel}
		}
		o.Spec.Replicas = ptr(int32(1)) // SQLite on a ReadWriteOnce volume: never two writers
		o.Spec.Strategy = appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType}
		mutateTemplate(&o.Spec.Template, labels, p.secretHash, podSpec(n.ServiceAccount, corev1.Container{
			Name: "batch-store", Image: p.image, ImagePullPolicy: gw.Spec.Image.PullPolicy, Resources: resources(corev1.ResourceRequirements{}),
			// Its metrics are on adminPort, the default of --metrics-listen.
			Args: []string{"batch-store", "--config=" + configPath, "--secrets-dir=" + secretsDir, "--db=/data/tasks.db", "--listen=:8080"},
			Ports: []corev1.ContainerPort{{Name: "http", ContainerPort: dataPort, Protocol: corev1.ProtocolTCP},
				{Name: "metrics", ContainerPort: adminPort, Protocol: corev1.ProtocolTCP}},
			StartupProbe: probe("/healthz", "http", 2, 30), LivenessProbe: probe("/healthz", "http", 10, 3), ReadinessProbe: probe("/readyz", "http", 5, 2),
			VolumeMounts: []corev1.VolumeMount{configMount(), {Name: "data", MountPath: "/data"}},
		}, configVolume(n.Config, p.files), corev1.Volume{Name: "data", VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: n.BatchStore}}}))
		annotateScrape(gw, &o.Spec.Template)
	}
}

// mutateBatchDrain leaves spec.suspend alone, so that an administrator can pause the drain.
func mutateBatchDrain(gw *v1alpha1.TopologyGateway, n names, p gatewayPod) func(*batchv1.CronJob) {
	return func(o *batchv1.CronJob) {
		labels := childLabels(gw.Name, componentBatchDrain)
		mergeLabels(o, labels)
		c := corev1.Container{Name: "batch-drain", Image: p.image, ImagePullPolicy: gw.Spec.Image.PullPolicy,
			Resources: resources(corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("32Mi")}}),
			Args:      []string{"batch-drain", "--url=http://" + n.BatchStore + ":8080"}}
		var volumes []corev1.Volume
		for _, f := range p.files { // the only credential the drain needs
			if f.File == config.GatewayKeysFile {
				c.Args = append(c.Args, "--key-file="+secretsDir+"/"+f.File)
				c.VolumeMounts = append(c.VolumeMounts, configMount())
				volumes = append(volumes, configVolume("", []secretFile{f}))
			}
		}
		c.Args = append(c.Args, "--wait=false")
		o.Spec.Schedule, o.Spec.TimeZone = gw.Spec.Endpoints.Batch.Offpeak.Schedule, ptr("Etc/UTC")
		o.Spec.ConcurrencyPolicy, o.Spec.StartingDeadlineSeconds = batchv1.ForbidConcurrent, ptr(int64(600))
		o.Spec.SuccessfulJobsHistoryLimit, o.Spec.FailedJobsHistoryLimit = ptr(int32(1)), ptr(int32(3))
		j := &o.Spec.JobTemplate.Spec
		j.BackoffLimit, j.ActiveDeadlineSeconds, j.TTLSecondsAfterFinished = ptr(int32(3)), ptr(int64(600)), ptr(int32(86400))
		spec := podSpec(n.ServiceAccount, c, volumes...)
		spec.RestartPolicy = corev1.RestartPolicyNever
		mutateTemplate(&j.Template, labels, "", spec)
	}
}
