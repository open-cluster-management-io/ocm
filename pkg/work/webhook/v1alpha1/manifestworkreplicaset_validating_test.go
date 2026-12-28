package v1alpha1

import (
	"fmt"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	ocmfeature "open-cluster-management.io/api/feature"
	workv1 "open-cluster-management.io/api/work/v1"
	workv1alpha1 "open-cluster-management.io/api/work/v1alpha1"

	"open-cluster-management.io/ocm/pkg/features"
	helpertest "open-cluster-management.io/ocm/pkg/work/hub/test"
)

var manifestWorkReplicaSetSchema = metav1.GroupVersionResource{
	Group:    "work.open-cluster-management.io",
	Version:  "v1alpha1",
	Resource: "manifestworkreplicasets",
}

func TestWebHookValidateRequest(t *testing.T) {
	setupFeatureGate(t)

	request := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Resource:  manifestWorkReplicaSetSchema,
			Operation: admissionv1.Connect,
		},
	}
	ctx := admission.NewContextWithRequest(t.Context(), request)
	webHook := ManifestWorkReplicaSetWebhook{}
	placementRef := workv1alpha1.LocalPlacementReference{Name: "place"}
	mwrSet := &workv1alpha1.ManifestWorkReplicaSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "name",
			Namespace: "ns",
		},
		Spec: workv1alpha1.ManifestWorkReplicaSetSpec{
			PlacementRefs: []workv1alpha1.LocalPlacementReference{placementRef},
		},
	}

	err := webHook.validateRequest(mwrSet, nil, ctx)
	if err == nil {
		t.Fatal("Expecting error for empty ManifestWorkTemplate")
	}
	if !apierrors.IsBadRequest(err) {
		t.Fatal("Expecting bad request error type")
	}

	mwrSet = helpertest.CreateTestManifestWorkReplicaSet("mwrSet-test", "default", "place-test")
	err = webHook.validateRequest(mwrSet, nil, ctx)
	if err != nil {
		t.Fatal(err)
	}
}

func TestWebHookCreateRequest(t *testing.T) {
	setupFeatureGate(t)

	webHook := ManifestWorkReplicaSetWebhook{}
	mwrSet := &workv1alpha1.ManifestWorkReplicaSet{}
	_, err := webHook.ValidateCreate(t.Context(), mwrSet)
	if err == nil {
		t.Fatal("Expecting error for empty mwrSet")
	}
	if !apierrors.IsBadRequest(err) {
		t.Fatal("Expecting bad request error type")
	}
	request := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Resource:  manifestWorkReplicaSetSchema,
			Operation: admissionv1.Create,
		},
	}
	ctx := admission.NewContextWithRequest(t.Context(), request)
	mwrSet = helpertest.CreateTestManifestWorkReplicaSet("mwrSet-test", "default", "place-test")
	_, err = webHook.ValidateCreate(ctx, mwrSet)
	if err != nil {
		t.Fatal(err)
	}
}

func TestWebHookUpdateRequest(t *testing.T) {
	setupFeatureGate(t)

	webHook := ManifestWorkReplicaSetWebhook{}
	mwrSet := helpertest.CreateTestManifestWorkReplicaSet("mwrSet-test", "default", "place-test")
	_, err := webHook.ValidateUpdate(t.Context(), nil, mwrSet)
	if err == nil {
		t.Fatal("Expecting error for nil oldPlaceMW")
	}
	if !apierrors.IsBadRequest(err) {
		t.Fatal("Expecting bad request error type")
	}

	_, err = webHook.ValidateUpdate(t.Context(), mwrSet, nil)
	if err == nil {
		t.Fatal("Expecting error for nil newPlaceMW")
	}

	request := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Resource:  manifestWorkReplicaSetSchema,
			Operation: admissionv1.Update,
		},
	}
	ctx := admission.NewContextWithRequest(t.Context(), request)
	_, err = webHook.ValidateUpdate(ctx, mwrSet, mwrSet)
	if err != nil {
		t.Fatal(err)
	}
}

func setupFeatureGate(t *testing.T) {
	defaultFG := features.HubMutableFeatureGate
	if err := defaultFG.Add(ocmfeature.DefaultHubWorkFeatureGates); err != nil {
		t.Fatal(err)
	}
	if err := defaultFG.Set(fmt.Sprintf("%s=true", ocmfeature.ManifestWorkReplicaSet)); err != nil {
		t.Fatal(err)
	}
}

func TestWebHookValidateExpectedOwner(t *testing.T) {
	setupFeatureGate(t)

	ctx := admission.NewContextWithRequest(t.Context(), admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Resource: manifestWorkReplicaSetSchema, Operation: admissionv1.Create,
	}})
	mwrSet := helpertest.CreateTestManifestWorkReplicaSet("mwrSet-test", "default", "place-test")
	mwrSet.Spec.ManifestWorkTemplate.ManifestConfigs = []workv1.ManifestConfigOption{{
		ResourceIdentifier: workv1.ResourceIdentifier{Resource: "configmaps", Namespace: "*", Name: "settings"},
		ExpectedOwner:      &workv1.ExpectedOwner{AnnotationKey: "example.com/owner", Value: "cluster-a/addon"},
	}}
	metadataUpdate := mwrSet.DeepCopy()
	metadataUpdate.Finalizers = []string{"example.com/finalizer"}
	specUpdate := mwrSet.DeepCopy()
	specUpdate.Spec.ManifestWorkTemplate.ManifestConfigs[0].ExpectedOwner.Value = "cluster-b/addon"

	cases := []struct {
		name    string
		oldSet  *workv1alpha1.ManifestWorkReplicaSet
		wantErr bool
	}{
		{name: "create", wantErr: true},
		{name: "spec update", oldSet: specUpdate, wantErr: true},
		{name: "finalizer removed from a set that an older webhook accepted", oldSet: metadataUpdate},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := (&ManifestWorkReplicaSetWebhook{}).validateRequest(mwrSet, c.oldSet, ctx)
			if c.wantErr && !apierrors.IsBadRequest(err) {
				t.Fatalf("want a BadRequest for an expectedOwner with a wildcard namespace, got %v", err)
			}
			if !c.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}
