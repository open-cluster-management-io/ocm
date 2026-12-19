package agent

import (
	"context"
	"fmt"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/sets"

	addonapiv1alpha1 "open-cluster-management.io/api/addon/v1alpha1"
	addonapiv1beta1 "open-cluster-management.io/api/addon/v1beta1"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
)

const (
	// SPIFFEDriver is the add-on driver with which each add-on agent authenticates to the hub's
	// SPIFFE listener with its own SPIRE-issued SVID.
	SPIFFEDriver = "spiffe"
	// SPIFFERoleLabel tells the platform's SPIRE entries which agent a pod is. Add-on pods carry
	// the role addon. An add-on's entry selects on its namespace, its ServiceAccount, this label
	// and addonapiv1alpha1.AddonLabelKey.
	SPIFFERoleLabel = "open-cluster-management.io/spiffe-role"
	// SPIFFEWorkloadAPIVolume is the volume with the local SPIRE agent's Workload API socket.
	SPIFFEWorkloadAPIVolume = "spiffe-workload-api"
	// SPIFFEWorkloadAPIMountPath is where it is mounted.
	SPIFFEWorkloadAPIMountPath = "/spiffe-workload-api"
)

// SPIFFEConfigMapName is the ConfigMap the registration agent writes in the add-on's install
// namespace with the add-on agent's hub settings and SPIFFE ID. It replaces the
// <addon>-hub-kubeconfig Secret; nothing in it is secret.
func SPIFFEConfigMapName(addonName string) string { return addonName + "-spiffe" }

// UsesSPIFFE reports whether the add-on's kubeClient registration uses the spiffe driver on its
// cluster, as the registration agent reports in status.registrations.
func UsesSPIFFE(addon *addonapiv1beta1.ManagedClusterAddOn) bool {
	for _, reg := range addon.Status.Registrations {
		if reg.Type == addonapiv1beta1.KubeClient && reg.KubeClient != nil && reg.KubeClient.Driver == SPIFFEDriver {
			return true
		}
	}
	return false
}

// DeclaresSPIFFESupport reports whether the add-on has declared that its agent is built for the
// spiffe driver, with the spiffe-supported annotation.
func DeclaresSPIFFESupport(addon *addonapiv1beta1.ManagedClusterAddOn) bool {
	return addon != nil && addon.Annotations[addonapiv1alpha1.SPIFFESupportedAnnotationKey] == "true"
}

// ApplySPIFFE adapts an add-on's manifests to a cluster whose add-ons use the spiffe driver. In
// every Deployment, DaemonSet and StatefulSet, the <addon>-hub-kubeconfig Secret volume, or
// projected source, becomes the <addon>-spiffe ConfigMap (same volume name and mounts, so the
// agent finds its settings where it found the kubeconfig), every container mounts the Workload
// API, and the pod template gets the spiffe-role addon label and the add-on's name label. With
// the name label in the SPIRE entry, two add-ons that share a ServiceAccount by mistake don't
// get each other's SVIDs.
func ApplySPIFFE(objects []runtime.Object, addonName string) ([]runtime.Object, error) {
	out := make([]runtime.Object, 0, len(objects))
	for _, obj := range objects {
		adapted, err := applySPIFFE(obj, addonName)
		if err != nil {
			return nil, err
		}
		out = append(out, adapted)
	}
	return out, nil
}

func applySPIFFE(obj runtime.Object, addonName string) (runtime.Object, error) {
	if u, ok := obj.(*unstructured.Unstructured); ok {
		typed, err := typedFor(u)
		if err != nil || typed == nil {
			return obj, err
		}
		// A typed object is always adapted without an error.
		adapted, _ := applySPIFFE(typed, addonName)
		content, err := toUnstructured(adapted)
		if err != nil {
			return nil, err
		}
		return &unstructured.Unstructured{Object: content}, nil
	}
	switch o := obj.(type) {
	case *appsv1.Deployment:
		o = o.DeepCopy()
		applySPIFFEToPod(&o.Spec.Template, addonName)
		return o, nil
	case *appsv1.DaemonSet:
		o = o.DeepCopy()
		applySPIFFEToPod(&o.Spec.Template, addonName)
		return o, nil
	case *appsv1.StatefulSet:
		o = o.DeepCopy()
		applySPIFFEToPod(&o.Spec.Template, addonName)
		return o, nil
	}
	return obj, nil
}

// toUnstructured converts an adapted object back; replaceable in tests.
var toUnstructured = runtime.DefaultUnstructuredConverter.ToUnstructured

func typedFor(u *unstructured.Unstructured) (runtime.Object, error) {
	var typed runtime.Object
	switch u.GroupVersionKind().GroupKind().String() {
	case "Deployment.apps":
		typed = &appsv1.Deployment{}
	case "DaemonSet.apps":
		typed = &appsv1.DaemonSet{}
	case "StatefulSet.apps":
		typed = &appsv1.StatefulSet{}
	default:
		return nil, nil
	}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, typed); err != nil {
		return nil, fmt.Errorf("failed to convert %s %s: %w", u.GetKind(), u.GetName(), err)
	}
	return typed, nil
}

func applySPIFFEToPod(t *corev1.PodTemplateSpec, addonName string) {
	if t.Labels == nil {
		t.Labels = map[string]string{}
	}
	t.Labels[SPIFFERoleLabel] = "addon"
	t.Labels[addonapiv1alpha1.AddonLabelKey] = addonName

	// The hub kubeconfig Secret, mounted directly or as a source of a projected volume, becomes
	// the add-on's SPIFFE ConfigMap. Its keys are not the Secret's, so items aren't carried over.
	hubSecret := addonName + "-hub-kubeconfig"
	settings := corev1.LocalObjectReference{Name: SPIFFEConfigMapName(addonName)}
	for i := range t.Spec.Volumes {
		v := &t.Spec.Volumes[i]
		if v.Secret != nil && v.Secret.SecretName == hubSecret {
			v.VolumeSource = corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: settings}}
		}
		if v.Projected != nil {
			for j := range v.Projected.Sources {
				src := &v.Projected.Sources[j]
				if src.Secret != nil && src.Secret.Name == hubSecret {
					src.Secret, src.ConfigMap = nil, &corev1.ConfigMapProjection{LocalObjectReference: settings}
				}
			}
		}
	}
	// Reuse a Workload API volume the add-on already has, whatever its name, so a pod that mounts
	// one is not given a second mount at the same path, which Kubernetes refuses.
	workloadAPI := ""
	for _, v := range t.Spec.Volumes {
		if v.CSI != nil && v.CSI.Driver == "csi.spiffe.io" {
			workloadAPI = v.Name
			break
		}
	}
	if workloadAPI == "" {
		workloadAPI = SPIFFEWorkloadAPIVolume
		names := sets.New[string]()
		for _, v := range t.Spec.Volumes {
			names.Insert(v.Name)
		}
		if !names.Has(workloadAPI) {
			readOnly := true
			t.Spec.Volumes = append(t.Spec.Volumes, corev1.Volume{Name: workloadAPI,
				VolumeSource: corev1.VolumeSource{CSI: &corev1.CSIVolumeSource{Driver: "csi.spiffe.io", ReadOnly: &readOnly}}})
		}
	}
	// Every container mounts the Workload API, init containers too: one may connect to the hub.
	containers := make([]*corev1.Container, 0, len(t.Spec.InitContainers)+len(t.Spec.Containers))
	for i := range t.Spec.InitContainers {
		containers = append(containers, &t.Spec.InitContainers[i])
	}
	for i := range t.Spec.Containers {
		containers = append(containers, &t.Spec.Containers[i])
	}
	for _, c := range containers {
		mounted := false
		for _, m := range c.VolumeMounts {
			mounted = mounted || m.Name == workloadAPI || m.MountPath == SPIFFEWorkloadAPIMountPath
		}
		if !mounted {
			c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{
				Name: workloadAPI, MountPath: SPIFFEWorkloadAPIMountPath, ReadOnly: true})
		}
	}
}

// spiffeAgentAddon applies ApplySPIFFE to an add-on's manifests on clusters that use the spiffe
// add-on driver, for add-ons that declared SPIFFE support.
type spiffeAgentAddon struct {
	AgentAddon
}

// WithSPIFFE wraps agentAddon so that its manifests are adapted to clusters whose add-ons use the
// spiffe driver. The add-on manager wraps every add-on with it. An add-on that hasn't declared
// SPIFFE support is left as it is: its agent needs a hub kubeconfig, and the registration agent
// reports it with SPIFFEConfigApplied=False, reason AddOnNotSPIFFEReady.
//
// The driver comes from the registration agent's report in status.registrations, so the first
// render of a newly enabled add-on can still be the Secret form. Its pod waits for a Secret that
// is never created, and the next render, after the report, replaces it.
func WithSPIFFE(agentAddon AgentAddon) AgentAddon {
	if _, ok := agentAddon.(*spiffeAgentAddon); ok {
		return agentAddon
	}
	return &spiffeAgentAddon{AgentAddon: agentAddon}
}

func (a *spiffeAgentAddon) Manifests(ctx context.Context, cluster *clusterv1.ManagedCluster,
	addon *addonapiv1beta1.ManagedClusterAddOn) ([]runtime.Object, error) {
	objects, err := a.AgentAddon.Manifests(ctx, cluster, addon)
	if err != nil {
		return objects, err
	}
	if UsesSPIFFE(addon) && DeclaresSPIFFESupport(addon) {
		return ApplySPIFFE(objects, addon.Name)
	}
	return objects, nil
}

// SubjectCarriedBySVID reports whether the add-on's kubeClient subject is one an add-on agent's
// SVID maps to on the hub: user system:open-cluster-management:cluster:<cluster>:addon:<addon>:agent:<agent>,
// and only the add-on's groups.
func SubjectCarriedBySVID(cluster, addon string, s addonapiv1beta1.KubeClientSubject) bool {
	prefix := fmt.Sprintf("system:open-cluster-management:cluster:%s:addon:%s:agent:", cluster, addon)
	agentName, ok := strings.CutPrefix(s.User, prefix)
	if !ok || agentName == "" || strings.Contains(agentName, ":") {
		return false
	}
	allowed := sets.New(
		fmt.Sprintf("system:open-cluster-management:cluster:%s:addon:%s", cluster, addon),
		"system:open-cluster-management:addon:"+addon,
		"system:authenticated",
	)
	return allowed.HasAll(s.Groups...)
}
