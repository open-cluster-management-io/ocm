package v1

import (
	"encoding/json"
	"slices"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	clusterv1 "open-cluster-management.io/api/cluster/v1"
	ocmfeature "open-cluster-management.io/api/feature"

	"open-cluster-management.io/ocm/pkg/features"
	"open-cluster-management.io/ocm/pkg/registration/hub/spiffe"
)

const (
	grpcServer             = "system:serviceaccount:open-cluster-management-hub:grpc-server-sa"
	registrationController = "system:serviceaccount:open-cluster-management-hub:registration-controller-sa"
)

func spiffeCluster(annotations map[string]string, finalizers ...string) *clusterv1.ManagedCluster {
	return &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster1", Annotations: annotations,
		Finalizers: finalizers}}
}

// Only the gRPC server and users who may accept the cluster set or change the SPIFFE pin.
func TestValidateSPIFFEPin(t *testing.T) {
	pin := map[string]string{clusterv1.SPIFFETrustDomainAnnotationKey: "east.example.org"}
	moved := map[string]string{clusterv1.SPIFFETrustDomainAnnotationKey: "west.example.org"}
	registered := map[string]string{clusterv1.SPIFFERegisteredByAnnotationKey: "spiffe://east.example.org/x"}
	cases := []struct {
		name      string
		old, new  *clusterv1.ManagedCluster
		user      string
		mayAccept bool
		wantErr   bool
	}{
		{"agent creates a pinned cluster on the kube-apiserver", nil, spiffeCluster(pin), "agent", false, true},
		{"admin creates a pinned cluster", nil, spiffeCluster(pin), "admin", true, false},
		{"the gRPC server creates a pinned cluster", nil, spiffeCluster(pin), grpcServer, false, false},
		{"an unpinned cluster needs nothing", nil, spiffeCluster(nil), "agent", false, false},
		{"agent pins its cluster", spiffeCluster(nil), spiffeCluster(pin), "agent", false, true},
		{"agent moves its cluster", spiffeCluster(pin), spiffeCluster(moved), "agent", false, true},
		{"agent removes the pin", spiffeCluster(pin), spiffeCluster(nil), "agent", false, true},
		{"agent sets registered-by", spiffeCluster(nil), spiffeCluster(registered), "agent", false, true},
		{"agent updates without touching the pin", spiffeCluster(pin), spiffeCluster(pin), "agent", false, false},
		{"admin moves the cluster", spiffeCluster(pin), spiffeCluster(moved), "admin", true, false},
		// The revocation finalizer: only the registration controller and admins may remove it.
		{"agent removes the revocation finalizer", spiffeCluster(pin, spiffe.RevocationFinalizer, "other"),
			spiffeCluster(pin, "other"), "agent", false, true},
		{"agent removes all finalizers", spiffeCluster(pin, spiffe.RevocationFinalizer), spiffeCluster(pin), "agent", false, true},
		{"the registration controller removes it", spiffeCluster(pin, spiffe.RevocationFinalizer), spiffeCluster(pin),
			registrationController, false, false},
		{"admin removes it", spiffeCluster(pin, spiffe.RevocationFinalizer), spiffeCluster(pin), "admin", true, false},
		{"agent removes another finalizer", spiffeCluster(pin, spiffe.RevocationFinalizer, "other"),
			spiffeCluster(pin, spiffe.RevocationFinalizer), "agent", false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			kubeClient := kubefake.NewSimpleClientset()
			kubeClient.PrependReactor("create", "subjectaccessreviews",
				func(action clienttesting.Action) (bool, runtime.Object, error) {
					sar := action.(clienttesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview)
					allowed := sar.Spec.ResourceAttributes.Resource == "managedclusters" && c.mayAccept
					return true, &authorizationv1.SubjectAccessReview{
						Status: authorizationv1.SubjectAccessReviewStatus{Allowed: allowed}}, nil
				})
			w := ManagedClusterWebhook{kubeClient: kubeClient, grpcServerUser: grpcServer,
				registrationControllerUser: registrationController}
			req := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
				UserInfo: authenticationv1.UserInfo{Username: c.user}}}
			ctx := admission.NewContextWithRequest(t.Context(), req)
			var err error
			if c.old == nil {
				_, err = w.ValidateCreate(ctx, c.new)
			} else {
				_, err = w.ValidateUpdate(ctx, c.old, c.new)
			}
			if (err != nil) != c.wantErr {
				t.Errorf("err = %v, want error %v", err, c.wantErr)
			}
		})
	}
}

// The write that pins a cluster also adds the revocation finalizer, with the feature gate on.
func TestDefaultSPIFFERevocationFinalizer(t *testing.T) {
	utilruntime.Must(features.HubMutableFeatureGate.Add(ocmfeature.DefaultHubRegistrationFeatureGates))
	pin := map[string]string{clusterv1.SPIFFETrustDomainAnnotationKey: "east.example.org"}
	cases := []struct {
		name     string
		gate     bool
		old, new *clusterv1.ManagedCluster
		want     bool
	}{
		{"admin creates a pinned cluster", true, nil, spiffeCluster(pin), true},
		{"admin pins an existing cluster", true, spiffeCluster(nil), spiffeCluster(pin), true},
		{"already pinned: left as it is", true, spiffeCluster(pin), spiffeCluster(pin), false},
		{"unpinned cluster", true, nil, spiffeCluster(nil), false},
		{"gate off", false, nil, spiffeCluster(pin), false},
		// An update of a live cluster can't drop the finalizer, pinned or not.
		{"update drops it, pin kept: put back", true, spiffeCluster(pin, spiffe.RevocationFinalizer), spiffeCluster(pin), true},
		{"update drops it and the pin: put back", true, spiffeCluster(pin, spiffe.RevocationFinalizer), spiffeCluster(nil), true},
		{"cluster being deleted: not put back", true, spiffeCluster(pin, spiffe.RevocationFinalizer), deleting(spiffeCluster(pin)), false},
		{"gate off: not put back", false, spiffeCluster(pin, spiffe.RevocationFinalizer), spiffeCluster(pin), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if err := features.HubMutableFeatureGate.SetFromMap(map[string]bool{string(ocmfeature.SPIFFERegistration): c.gate}); err != nil {
				t.Fatal(err)
			}
			defer func() {
				_ = features.HubMutableFeatureGate.SetFromMap(map[string]bool{string(ocmfeature.SPIFFERegistration): false})
			}()
			oldRaw := []byte{}
			if c.old != nil {
				oldRaw, _ = json.Marshal(c.old)
			}
			newRaw, _ := json.Marshal(c.new)
			req := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
				OldObject: runtime.RawExtension{Raw: oldRaw}, Object: runtime.RawExtension{Raw: newRaw}}}
			w := ManagedClusterWebhook{kubeClient: kubefake.NewSimpleClientset()}
			cluster := c.new.DeepCopy()
			if err := w.Default(admission.NewContextWithRequest(t.Context(), req), cluster); err != nil {
				t.Fatal(err)
			}
			if got := slices.Contains(cluster.Finalizers, spiffe.RevocationFinalizer); got != c.want {
				t.Errorf("finalizer added %v, want %v (%v)", got, c.want, cluster.Finalizers)
			}
		})
	}
}

func deleting(c *clusterv1.ManagedCluster) *clusterv1.ManagedCluster {
	now := metav1.Now()
	c.DeletionTimestamp = &now
	return c
}
