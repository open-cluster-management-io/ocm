package templateagent

import (
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"open-cluster-management.io/addon-framework/pkg/agent"
	addonapiv1alpha1 "open-cluster-management.io/api/addon/v1alpha1"
	addonapiv1beta1 "open-cluster-management.io/api/addon/v1beta1"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
)

func spiffeTemplateAddOn(supported bool) *addonapiv1beta1.ManagedClusterAddOn {
	a := &addonapiv1beta1.ManagedClusterAddOn{ObjectMeta: metav1.ObjectMeta{Name: "hello-template", Namespace: "cluster1"},
		Status: addonapiv1beta1.ManagedClusterAddOnStatus{Registrations: []addonapiv1beta1.RegistrationConfig{{
			Type: addonapiv1beta1.KubeClient, KubeClient: &addonapiv1beta1.KubeClientConfig{Driver: agent.SPIFFEDriver}}}}}
	if supported {
		a.Annotations = map[string]string{addonapiv1alpha1.SPIFFESupportedAnnotationKey: "true"}
	}
	return a
}

// A template add-on with a kubeClient registration gets its hub kubeconfig Secret from the volume
// decorator; on a spiffe cluster, for a template that declares support, the add-on framework turns
// it into the SPIFFE form, for every workload kind: the <addon>-spiffe ConfigMap under the same
// volume, the Workload API in every container, init containers too, and the spiffe-role label.
func TestTemplateSPIFFEForm(t *testing.T) {
	template := &addonapiv1alpha1.AddOnTemplate{Spec: addonapiv1alpha1.AddOnTemplateSpec{
		Registration: []addonapiv1alpha1.RegistrationSpec{{Type: addonapiv1alpha1.RegistrationTypeKubeClient}}}}
	pod := func() corev1.PodTemplateSpec {
		p := corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{{Name: "init"}},
			Containers:     []corev1.Container{{Name: "agent"}}}}
		if err := newVolumeDecorator("hello-template", template).decorate("", &p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	objects := []runtime.Object{
		&appsv1.Deployment{Spec: appsv1.DeploymentSpec{Template: pod()}},
		&appsv1.DaemonSet{Spec: appsv1.DaemonSetSpec{Template: pod()}},
		&appsv1.StatefulSet{Spec: appsv1.StatefulSetSpec{Template: pod()}},
	}
	out, err := agent.ApplySPIFFE(objects, "hello-template")
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range out {
		var p corev1.PodTemplateSpec
		switch o := o.(type) {
		case *appsv1.Deployment:
			p = o.Spec.Template
		case *appsv1.DaemonSet:
			p = o.Spec.Template
		case *appsv1.StatefulSet:
			p = o.Spec.Template
		}
		if p.Labels[agent.SPIFFERoleLabel] != "addon" || p.Labels[addonapiv1alpha1.AddonLabelKey] != "hello-template" {
			t.Errorf("%T: labels %v", o, p.Labels)
		}
		var hub, csi bool
		for _, v := range p.Spec.Volumes {
			if v.Secret != nil {
				t.Errorf("%T: still mounts Secret %s", o, v.Secret.SecretName)
			}
			hub = hub || (v.Name == "hub-kubeconfig" && v.ConfigMap != nil && v.ConfigMap.Name == agent.SPIFFEConfigMapName("hello-template"))
			csi = csi || (v.CSI != nil && v.CSI.Driver == "csi.spiffe.io")
		}
		if !hub || !csi {
			t.Errorf("%T: volumes %+v", o, p.Spec.Volumes)
		}
		for _, c := range append(append([]corev1.Container{}, p.Spec.InitContainers...), p.Spec.Containers...) {
			mounted := false
			for _, m := range c.VolumeMounts {
				mounted = mounted || m.Name == agent.SPIFFEWorkloadAPIVolume
			}
			if !mounted {
				t.Errorf("%T: container %s doesn't mount the Workload API", o, c.Name)
			}
		}
	}
}

// HUB_KUBECONFIG is not set in the SPIFFE form: the agent has no hub kubeconfig.
func TestTemplateDefaultValuesSPIFFE(t *testing.T) {
	template := &addonapiv1alpha1.AddOnTemplate{Spec: addonapiv1alpha1.AddOnTemplateSpec{
		Registration: []addonapiv1alpha1.RegistrationSpec{{Type: addonapiv1alpha1.RegistrationTypeKubeClient}}}}
	a := &CRDTemplateAgentAddon{}
	for _, c := range []struct {
		name  string
		addon *addonapiv1beta1.ManagedClusterAddOn
		want  bool
	}{
		{"spiffe, support declared", spiffeTemplateAddOn(true), false},
		{"spiffe, support not declared", spiffeTemplateAddOn(false), true},
		{"another driver", &addonapiv1beta1.ManagedClusterAddOn{}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, values, err := a.getDefaultValues(&clusterv1.ManagedCluster{}, c.addon, template)
			if err != nil {
				t.Fatal(err)
			}
			if _, set := values["HUB_KUBECONFIG"]; set != c.want {
				t.Errorf("HUB_KUBECONFIG set %v, want %v (%v)", set, c.want, values)
			}
		})
	}
}
