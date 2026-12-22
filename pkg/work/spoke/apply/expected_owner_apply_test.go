package apply

import (
	"encoding/json"
	"errors"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	fakedynamic "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"

	addonv1alpha1 "open-cluster-management.io/api/addon/v1alpha1"
	workapiv1 "open-cluster-management.io/api/work/v1"

	testingcommon "open-cluster-management.io/ocm/pkg/common/testing"
	"open-cluster-management.io/ocm/pkg/work/helper"
)

const (
	testOwnerKey   = addonv1alpha1.HostingAddonAnnotationKey
	testOwnerValue = "cluster-a/addon"
)

var (
	clusterRoleGVR = schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"}
	namespaceGVR   = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
	testWorkOwner  = metav1.OwnerReference{APIVersion: workapiv1.GroupVersion.String(), Kind: "AppliedManifestWork",
		Name: "amw", UID: "amw-uid"}
	testSSAOption = &workapiv1.ManifestConfigOption{UpdateStrategy: &workapiv1.UpdateStrategy{
		Type:            workapiv1.UpdateStrategyTypeServerSideApply,
		ServerSideApply: &workapiv1.ServerSideApplyConfig{Force: true, FieldManager: "work-agent-addon"},
	}}
)

func expectedOwnerObject(gvr schema.GroupVersionResource, owner *string, uid string) *unstructured.Unstructured {
	var u *unstructured.Unstructured
	if gvr == namespaceGVR {
		u = testingcommon.NewUnstructured("v1", "Namespace", "", "addon-ns")
	} else {
		u = testingcommon.NewUnstructured("rbac.authorization.k8s.io/v1", "ClusterRole", "", "addon-role")
	}
	if owner != nil {
		u.SetAnnotations(map[string]string{testOwnerKey: *owner})
	}
	u.SetUID(types.UID(uid))
	u.SetResourceVersion("7")
	return u
}

func TestExpectedOwnerApply(t *testing.T) {
	expected := testOwnerValue
	other := "cluster-b/addon"
	empty := ""
	desiredWithWorkRef := expectedOwnerObject(clusterRoleGVR, &expected, "")
	otherWork := testWorkOwner
	otherWork.UID, otherWork.Name = "other-uid", "other"
	desiredWithWorkRef.SetOwnerReferences([]metav1.OwnerReference{otherWork})
	orphanOwner := testWorkOwner
	orphanOwner.UID = "amw-uid-"
	adopt := workapiv1.ExpectedOwnerAdoptionPolicyAdoptIfUnannotated

	cases := []struct {
		name       string
		gvr        schema.GroupVersionResource
		policy     workapiv1.ExpectedOwnerAdoptionPolicy
		trackedUID types.UID
		existing   *unstructured.Unstructured
		required   *unstructured.Unstructured
		owner      metav1.OwnerReference
		verbs      []string
		conflict   bool
		wantErr    bool
		check      func(t *testing.T, actions []clienttesting.Action)
	}{
		{
			name: "absent: created with only the current Work reference and the owner annotation",
			gvr:  clusterRoleGVR, required: desiredWithWorkRef, owner: testWorkOwner, verbs: []string{"get", "create"},
			check: func(t *testing.T, actions []clienttesting.Action) {
				create := actions[1].(clienttesting.CreateActionImpl)
				obj := create.Object.(*unstructured.Unstructured)
				if obj.GetAnnotations()[testOwnerKey] != expected {
					t.Errorf("created without the owner annotation: %v", obj.GetAnnotations())
				}
				if refs := obj.GetOwnerReferences(); len(refs) != 1 || refs[0].UID != "amw-uid" {
					t.Errorf("owner references = %v", refs)
				}
				want := "work-agent-create-" + helper.ExpectedOwnerHash(workapiv1.ExpectedOwner{
					AnnotationKey: testOwnerKey, Value: expected})
				if create.CreateOptions.FieldManager != want {
					t.Errorf("field manager = %q, want %q", create.CreateOptions.FieldManager, want)
				}
			},
		},
		{
			name: "absent with orphan policy: created without an owner reference",
			gvr:  clusterRoleGVR, required: expectedOwnerObject(clusterRoleGVR, &expected, ""), owner: orphanOwner,
			verbs: []string{"get", "create"},
			check: func(t *testing.T, actions []clienttesting.Action) {
				obj := actions[1].(clienttesting.CreateActionImpl).Object.(*unstructured.Unstructured)
				if refs := obj.GetOwnerReferences(); len(refs) != 0 {
					t.Errorf("orphaned resource got owner references %v", refs)
				}
			},
		},
		{
			name: "owned: forced apply bound to the UID and resourceVersion just read",
			gvr:  clusterRoleGVR, existing: expectedOwnerObject(clusterRoleGVR, &expected, "live-uid"),
			required: expectedOwnerObject(clusterRoleGVR, &expected, ""), owner: testWorkOwner,
			verbs: []string{"get", "patch", "patch"},
			check: func(t *testing.T, actions []clienttesting.Action) {
				apply := actions[2].(clienttesting.PatchActionImpl)
				if apply.PatchType != types.ApplyPatchType {
					t.Fatalf("patch type = %s", apply.PatchType)
				}
				if apply.PatchOptions.Force == nil || !*apply.PatchOptions.Force ||
					apply.PatchOptions.FieldManager != "work-agent-addon" {
					t.Errorf("apply options = %+v", apply.PatchOptions)
				}
				md := patchMetadata(t, apply.Patch)
				if md["uid"] != "live-uid" || md["resourceVersion"] != "8" {
					t.Errorf("apply not bound to the read object: uid=%v resourceVersion=%v", md["uid"], md["resourceVersion"])
				}
			},
		},
		{
			name: "unannotated live resource: conflict, no write",
			gvr:  clusterRoleGVR, existing: expectedOwnerObject(clusterRoleGVR, nil, "live-uid"),
			required: expectedOwnerObject(clusterRoleGVR, &expected, ""), owner: testWorkOwner,
			verbs: []string{"get"}, conflict: true,
		},
		{
			name: "owned by another owner: conflict, no write",
			gvr:  clusterRoleGVR, existing: expectedOwnerObject(clusterRoleGVR, &other, "live-uid"),
			required: expectedOwnerObject(clusterRoleGVR, &expected, ""), owner: testWorkOwner,
			verbs: []string{"get"}, conflict: true,
		},
		{
			name: "manifest without the expected owner annotation: rejected before any API call",
			gvr:  clusterRoleGVR, required: expectedOwnerObject(clusterRoleGVR, &other, ""), owner: testWorkOwner,
			wantErr: true,
		},
		{
			name: "unannotated untracked Namespace with AdoptIfUnannotated: adopted in a patch bound to the read",
			gvr:  namespaceGVR, policy: adopt, existing: expectedOwnerObject(namespaceGVR, nil, "live-uid"),
			required: expectedOwnerObject(namespaceGVR, &expected, ""), owner: testWorkOwner,
			verbs: []string{"get", "patch", "patch"},
			check: func(t *testing.T, actions []clienttesting.Action) {
				merge := actions[1].(clienttesting.PatchActionImpl)
				if merge.PatchType != types.MergePatchType {
					t.Fatalf("patch type = %s", merge.PatchType)
				}
				md := patchMetadata(t, merge.Patch)
				if md["uid"] != "live-uid" || md["resourceVersion"] != "7" {
					t.Errorf("adoption not bound to the read object: uid=%v resourceVersion=%v", md["uid"], md["resourceVersion"])
				}
				annotations, _ := md["annotations"].(map[string]any)
				if annotations[testOwnerKey] != expected {
					t.Errorf("adoption patch annotations = %v", annotations)
				}
			},
		},
		{
			name: "unannotated Namespace whose UID the Work already tracks: conflict, no write",
			gvr:  namespaceGVR, policy: adopt, trackedUID: "live-uid",
			existing: expectedOwnerObject(namespaceGVR, nil, "live-uid"),
			required: expectedOwnerObject(namespaceGVR, &expected, ""), owner: testWorkOwner,
			verbs: []string{"get"}, conflict: true,
		},
		{
			name: "unannotated Namespace replaced after it was tracked: adopted",
			gvr:  namespaceGVR, policy: adopt, trackedUID: "old-uid",
			existing: expectedOwnerObject(namespaceGVR, nil, "live-uid"),
			required: expectedOwnerObject(namespaceGVR, &expected, ""), owner: testWorkOwner,
			verbs: []string{"get", "patch", "patch"},
		},
		{
			name: "Namespace with an empty owner annotation: conflict, no write",
			gvr:  namespaceGVR, policy: adopt, existing: expectedOwnerObject(namespaceGVR, &empty, "live-uid"),
			required: expectedOwnerObject(namespaceGVR, &expected, ""), owner: testWorkOwner,
			verbs: []string{"get"}, conflict: true,
		},
		{
			name: "Namespace owned by another owner with AdoptIfUnannotated: conflict, no write",
			gvr:  namespaceGVR, policy: adopt, existing: expectedOwnerObject(namespaceGVR, &other, "live-uid"),
			required: expectedOwnerObject(namespaceGVR, &expected, ""), owner: testWorkOwner,
			verbs: []string{"get"}, conflict: true,
		},
		{
			name: "unannotated Namespace without AdoptIfUnannotated: conflict, no write",
			gvr:  namespaceGVR, existing: expectedOwnerObject(namespaceGVR, nil, "live-uid"),
			required: expectedOwnerObject(namespaceGVR, &expected, ""), owner: testWorkOwner,
			verbs: []string{"get"}, conflict: true,
		},
		{
			name: "unannotated resource other than a Namespace with AdoptIfUnannotated: conflict, no write",
			gvr:  clusterRoleGVR, policy: adopt, existing: expectedOwnerObject(clusterRoleGVR, nil, "live-uid"),
			required: expectedOwnerObject(clusterRoleGVR, &expected, ""), owner: testWorkOwner,
			verbs: []string{"get"}, conflict: true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var objects []runtime.Object
			if c.existing != nil {
				objects = append(objects, c.existing)
			}
			client := fakedynamic.NewSimpleDynamicClient(runtime.NewScheme(), objects...)
			// The fake client can't run apply patches; answer every patch with the live object,
			// annotated, owned by the Work and at a new resourceVersion after the merge patch.
			client.PrependReactor("patch", c.gvr.Resource, func(action clienttesting.Action) (bool, runtime.Object, error) {
				u := c.existing.DeepCopy()
				if action.(clienttesting.PatchAction).GetPatchType() == types.MergePatchType {
					u.SetResourceVersion("8")
					u.SetAnnotations(map[string]string{testOwnerKey: expected})
					u.SetOwnerReferences([]metav1.OwnerReference{testWorkOwner})
				}
				return true, u, nil
			})

			owner := workapiv1.ExpectedOwner{AnnotationKey: testOwnerKey, Value: expected, AdoptionPolicy: c.policy}
			_, err := NewExpectedOwnerApply(client, owner, c.trackedUID).Apply(
				t.Context(), c.gvr, c.required, c.owner, testSSAOption, testingcommon.NewFakeSyncContext(t, "test").Recorder())

			var conflict *ExpectedOwnerConflictError
			switch {
			case c.conflict && !errors.As(err, &conflict):
				t.Fatalf("want ExpectedOwnerConflictError, got %v", err)
			case c.wantErr && err == nil:
				t.Fatal("want an error")
			case !c.conflict && !c.wantErr && err != nil:
				t.Fatalf("unexpected error: %v", err)
			}
			testingcommon.AssertActions(t, client.Actions(), c.verbs...)
			if c.check != nil {
				c.check(t, client.Actions())
			}
		})
	}
}

func patchMetadata(t *testing.T, patch []byte) map[string]any {
	t.Helper()
	body := map[string]any{}
	if err := json.Unmarshal(patch, &body); err != nil {
		t.Fatal(err)
	}
	md, ok := body["metadata"].(map[string]any)
	if !ok {
		t.Fatalf("patch has no metadata: %s", patch)
	}
	return md
}

// A conflict on an object that already carries this Work's owner reference returns the object, so its UID
// stays tracked for cleanup. A conflict on any other object returns nothing.
func TestExpectedOwnerConflictReturnsOnlyObjectsOwnedByTheWork(t *testing.T) {
	expected := testOwnerValue
	for _, ownedByWork := range []bool{true, false} {
		for _, annotation := range []*string{nil, new("cluster-b/addon")} {
			live := expectedOwnerObject(clusterRoleGVR, annotation, "original")
			if ownedByWork {
				live.SetOwnerReferences([]metav1.OwnerReference{testWorkOwner})
			}
			client := fakedynamic.NewSimpleDynamicClient(runtime.NewScheme(), live)
			owner := workapiv1.ExpectedOwner{AnnotationKey: testOwnerKey, Value: expected}
			result, err := NewExpectedOwnerApply(client, owner, "").Apply(t.Context(), clusterRoleGVR,
				expectedOwnerObject(clusterRoleGVR, &expected, ""), testWorkOwner, testSSAOption, nil)
			var conflict *ExpectedOwnerConflictError
			if !errors.As(err, &conflict) {
				t.Fatalf("want ExpectedOwnerConflictError, got %v", err)
			}
			switch {
			case ownedByWork && (result == nil || result.(*unstructured.Unstructured).GetUID() != "original"):
				t.Errorf("owned by the Work: result = %v", result)
			case !ownedByWork && result != nil:
				t.Errorf("not owned by the Work: result = %v, want nil", result)
			}
			testingcommon.AssertActions(t, client.Actions(), "get")
		}
	}
}

func TestExpectedOwnerRejectsUnsupportedStrategies(t *testing.T) {
	expected := testOwnerValue
	for _, strategy := range []*workapiv1.UpdateStrategy{
		nil,
		{Type: workapiv1.UpdateStrategyTypeUpdate},
		{Type: workapiv1.UpdateStrategyTypeCreateOnly},
		{Type: workapiv1.UpdateStrategyTypeServerSideApply, ServerSideApply: &workapiv1.ServerSideApplyConfig{}},
		{Type: workapiv1.UpdateStrategyTypeServerSideApply,
			ServerSideApply: &workapiv1.ServerSideApplyConfig{Force: true, IgnoreFields: []workapiv1.IgnoreField{{}}}},
	} {
		client := fakedynamic.NewSimpleDynamicClient(runtime.NewScheme())
		owner := workapiv1.ExpectedOwner{AnnotationKey: testOwnerKey, Value: expected}
		_, err := NewExpectedOwnerApply(client, owner, "").Apply(t.Context(), clusterRoleGVR,
			expectedOwnerObject(clusterRoleGVR, &expected, ""), testWorkOwner,
			&workapiv1.ManifestConfigOption{UpdateStrategy: strategy}, nil)
		if err == nil {
			t.Fatalf("accepted strategy %+v", strategy)
		}
		testingcommon.AssertNoActions(t, client.Actions())
	}
}
