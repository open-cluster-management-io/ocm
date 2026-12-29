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

	workapiv1 "open-cluster-management.io/api/work/v1"

	testingcommon "open-cluster-management.io/ocm/pkg/common/testing"
	"open-cluster-management.io/ocm/pkg/work/helper"
)

func TestExpectedHostingOwner(t *testing.T) {
	if got := helper.ExpectedHostingOwner(map[string]string{helper.HostingOwnerLabel: "cluster-a_proto192"}); got != "cluster-a/proto192" {
		t.Errorf("got %q", got)
	}
	if got := helper.ExpectedHostingOwner(map[string]string{"other": "x"}); got != "" {
		t.Errorf("unlabelled Work must not enforce, got %q", got)
	}
}

func TestHostingOwnerApply(t *testing.T) {
	const expected = "cluster-a/proto192"
	gvr := schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"}
	clusterRole := func(owner string, uid string) *unstructured.Unstructured {
		u := testingcommon.NewUnstructured("rbac.authorization.k8s.io/v1", "ClusterRole", "", "proto192")
		if owner != "" {
			u.SetAnnotations(map[string]string{helper.HostingAddonAnnotation: owner})
		}
		u.SetUID(types.UID(uid))
		u.SetResourceVersion("7")
		return u
	}
	workOwner := metav1.OwnerReference{APIVersion: "work.open-cluster-management.io/v1", Kind: "AppliedManifestWork",
		Name: "amw", UID: "amw-uid"}
	desiredWithWorkRef := clusterRole(expected, "")
	otherWork := workOwner
	otherWork.UID, otherWork.Name = "other-uid", "other"
	desiredWithWorkRef.SetOwnerReferences([]metav1.OwnerReference{otherWork})
	orphanOwner := workOwner
	orphanOwner.UID = "amw-uid-"
	ssa := &workapiv1.ManifestConfigOption{UpdateStrategy: &workapiv1.UpdateStrategy{
		Type:            workapiv1.UpdateStrategyTypeServerSideApply,
		ServerSideApply: &workapiv1.ServerSideApplyConfig{Force: true, FieldManager: "work-agent-cluster-a-proto192"},
	}}

	cases := []struct {
		name     string
		existing *unstructured.Unstructured
		required *unstructured.Unstructured
		owner    metav1.OwnerReference
		verbs    []string
		conflict bool
		wantErr  bool
		check    func(t *testing.T, actions []clienttesting.Action)
	}{
		{
			name: "absent: created with only the current Work reference and owner annotation", required: desiredWithWorkRef,
			owner: workOwner, verbs: []string{"get", "create"},
			check: func(t *testing.T, actions []clienttesting.Action) {
				create := actions[1].(clienttesting.CreateActionImpl)
				obj := create.Object.(*unstructured.Unstructured)
				if obj.GetAnnotations()[helper.HostingAddonAnnotation] != expected {
					t.Errorf("created without owner annotation: %v", obj.GetAnnotations())
				}
				if refs := obj.GetOwnerReferences(); len(refs) != 1 || refs[0].UID != "amw-uid" {
					t.Errorf("owner references = %v", refs)
				}
				if create.CreateOptions.FieldManager != "work-agent-hosting-create-"+helper.OwnerKeyHash("cluster-a", "proto192") {
					t.Errorf("field manager = %q", create.CreateOptions.FieldManager)
				}
			},
		},
		{
			name: "absent with orphan policy: created without owner reference", required: clusterRole(expected, ""),
			owner: orphanOwner, verbs: []string{"get", "create"},
			check: func(t *testing.T, actions []clienttesting.Action) {
				obj := actions[1].(clienttesting.CreateActionImpl).Object.(*unstructured.Unstructured)
				if refs := obj.GetOwnerReferences(); len(refs) != 0 {
					t.Errorf("orphaned resource got owner references %v", refs)
				}
			},
		},
		{
			name: "owned: forced apply bound to the read UID and resourceVersion", existing: clusterRole(expected, "live-uid"),
			required: clusterRole(expected, ""), owner: workOwner, verbs: []string{"get", "patch", "patch"},
			check: func(t *testing.T, actions []clienttesting.Action) {
				apply := actions[2].(clienttesting.PatchActionImpl)
				if apply.PatchType != types.ApplyPatchType {
					t.Fatalf("patch type = %s", apply.PatchType)
				}
				if apply.PatchOptions.Force == nil || !*apply.PatchOptions.Force ||
					apply.PatchOptions.FieldManager != "work-agent-cluster-a-proto192" {
					t.Errorf("apply options = %+v", apply.PatchOptions)
				}
				body := map[string]any{}
				if err := json.Unmarshal(apply.Patch, &body); err != nil {
					t.Fatal(err)
				}
				md := body["metadata"].(map[string]any)
				if md["uid"] != "live-uid" || md["resourceVersion"] != "8" {
					t.Errorf("apply not bound to the read object: uid=%v resourceVersion=%v", md["uid"], md["resourceVersion"])
				}
			},
		},
		{
			name: "unannotated live resource: conflict, no write", existing: clusterRole("", "live-uid"),
			required: clusterRole(expected, ""), owner: workOwner, verbs: []string{"get"}, conflict: true,
		},
		{
			name: "owned by another instance: conflict, no write", existing: clusterRole("cluster-b/proto192", "live-uid"),
			required: clusterRole(expected, ""), owner: workOwner, verbs: []string{"get"}, conflict: true,
		},
		{
			name: "manifest without the expected owner: rejected before any API call", required: clusterRole("cluster-b/proto192", ""),
			owner: workOwner, verbs: nil, wantErr: true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var objects []runtime.Object
			if c.existing != nil {
				objects = append(objects, c.existing)
			}
			client := fakedynamic.NewSimpleDynamicClient(runtime.NewScheme(), objects...)
			// The fake client can't run apply patches; answer them with the live object.
			client.PrependReactor("patch", "clusterroles", func(action clienttesting.Action) (bool, runtime.Object, error) {
				u := c.existing.DeepCopy()
				if action.(clienttesting.PatchAction).GetPatchType() == types.MergePatchType {
					u.SetResourceVersion("8")
					u.SetOwnerReferences([]metav1.OwnerReference{workOwner})
				}
				return true, u, nil
			})

			_, err := NewHostingOwnerApply(client, expected).Apply(
				t.Context(), gvr, c.required, c.owner, ssa, testingcommon.NewFakeSyncContext(t, "test").Recorder())

			var conflict *HostingOwnerConflictError
			switch {
			case c.conflict && !errors.As(err, &conflict):
				t.Fatalf("want HostingOwnerConflictError, got %v", err)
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

func TestForeignHostingOwnerRetainsOnlyPreviouslyAcquiredUID(t *testing.T) {
	const expected = "cluster-a/addon"
	owner := metav1.OwnerReference{Name: "work", Kind: "AppliedManifestWork", UID: "work-uid", APIVersion: workapiv1.GroupVersion.String()}
	for _, annotation := range []string{"", "cluster-b/addon"} {
		live := testingcommon.NewUnstructured("rbac.authorization.k8s.io/v1", "ClusterRole", "", "claim", owner)
		live.SetAnnotations(map[string]string{helper.HostingAddonAnnotation: annotation})
		live.SetUID("original")
		required := live.DeepCopy()
		required.SetAnnotations(map[string]string{helper.HostingAddonAnnotation: expected})
		client := fakedynamic.NewSimpleDynamicClient(runtime.NewScheme(), live)
		result, err := NewHostingOwnerApply(client, expected).Apply(t.Context(),
			schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"}, required, owner,
			&workapiv1.ManifestConfigOption{UpdateStrategy: &workapiv1.UpdateStrategy{Type: workapiv1.UpdateStrategyTypeServerSideApply,
				ServerSideApply: &workapiv1.ServerSideApplyConfig{Force: true}}}, nil)
		var conflict *HostingOwnerConflictError
		if !errors.As(err, &conflict) || result == nil || result.(*unstructured.Unstructured).GetUID() != live.GetUID() {
			t.Fatalf("result = %v, err = %v", result, err)
		}
		testingcommon.AssertActions(t, client.Actions(), "get")
	}
}

func TestHostingOwnerRejectsUnsupportedStrategies(t *testing.T) {
	const owner = "cluster-a/addon"
	resource := testingcommon.NewUnstructured("v1", "ConfigMap", "ns", "settings")
	resource.SetAnnotations(map[string]string{helper.HostingAddonAnnotation: owner})
	for _, strategy := range []*workapiv1.UpdateStrategy{
		nil, {Type: workapiv1.UpdateStrategyTypeCreateOnly},
		{Type: workapiv1.UpdateStrategyTypeServerSideApply, ServerSideApply: &workapiv1.ServerSideApplyConfig{}},
		{Type: workapiv1.UpdateStrategyTypeServerSideApply,
			ServerSideApply: &workapiv1.ServerSideApplyConfig{Force: true, IgnoreFields: []workapiv1.IgnoreField{{}}}},
	} {
		client := fakedynamic.NewSimpleDynamicClient(runtime.NewScheme())
		_, err := NewHostingOwnerApply(client, owner).Apply(t.Context(), schema.GroupVersionResource{Version: "v1", Resource: "configmaps"},
			resource, metav1.OwnerReference{}, &workapiv1.ManifestConfigOption{UpdateStrategy: strategy}, nil)
		if err == nil {
			t.Fatalf("accepted strategy %+v", strategy)
		}
		testingcommon.AssertNoActions(t, client.Actions())
	}
}
