package apply

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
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

// fakeRecord is an ExpectedOwnerRecord that remembers what the applier did with it.
type fakeRecord struct {
	uid      types.UID
	verified bool
	saveErr  error
	calls    []string
}

func (r *fakeRecord) Tracked() (types.UID, bool) { return r.uid, r.verified }

func (r *fakeRecord) Acquire(uid types.UID) { r.calls = append(r.calls, "acquire "+string(uid)) }

func (r *fakeRecord) SaveAdoption(_ context.Context, uid types.UID) error {
	r.calls = append(r.calls, "save "+string(uid))
	return r.saveErr
}

func (r *fakeRecord) UndoAdoption(context.Context) error {
	r.calls = append(r.calls, "undo")
	return nil
}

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
		name     string
		gvr      schema.GroupVersionResource
		policy   workapiv1.ExpectedOwnerAdoptionPolicy
		record   fakeRecord
		existing *unstructured.Unstructured
		required *unstructured.Unstructured
		owner    metav1.OwnerReference
		verbs    []string
		conflict bool
		wantErr  bool
		check    func(t *testing.T, actions []clienttesting.Action)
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
					AnnotationKey: testOwnerKey, Value: expected}, "work-agent-addon")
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
			verbs: []string{"get", "patch", "patch", "patch"},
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
				if refs, found := md["ownerReferences"]; found {
					t.Errorf("adoption patch ownerReferences = %v, want none before the owner is verified", refs)
				}
				md = patchMetadata(t, actions[2].(clienttesting.PatchActionImpl).Patch)
				if md["uid"] != "live-uid" || md["resourceVersion"] != "8" {
					t.Errorf("preparation not bound to the adopted object: uid=%v resourceVersion=%v", md["uid"], md["resourceVersion"])
				}
				refs, _ := md["ownerReferences"].([]any)
				if len(refs) != 1 {
					t.Fatalf("preparation patch ownerReferences = %v, want only the Work", refs)
				}
				if ref, _ := refs[0].(map[string]any); ref["uid"] != string(testWorkOwner.UID) {
					t.Errorf("preparation patch ownerReferences = %v, want the Work UID %s", refs, testWorkOwner.UID)
				}
			},
		},
		{
			name: "unannotated Namespace whose UID the Work already tracks: conflict, no write",
			gvr:  namespaceGVR, policy: adopt, record: fakeRecord{uid: "live-uid", verified: true},
			existing: expectedOwnerObject(namespaceGVR, nil, "live-uid"),
			required: expectedOwnerObject(namespaceGVR, &expected, ""), owner: testWorkOwner,
			verbs: []string{"get"}, conflict: true,
		},
		{
			name: "unannotated Namespace replaced after it was tracked: adopted",
			gvr:  namespaceGVR, policy: adopt, record: fakeRecord{uid: "old-uid", verified: true},
			existing: expectedOwnerObject(namespaceGVR, nil, "live-uid"),
			required: expectedOwnerObject(namespaceGVR, &expected, ""), owner: testWorkOwner,
			verbs: []string{"get", "patch", "patch", "patch"},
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
			// annotated and at a new resourceVersion, and owned by the Work after the adoption.
			client.PrependReactor("patch", c.gvr.Resource, func(action clienttesting.Action) (bool, runtime.Object, error) {
				u := c.existing.DeepCopy()
				u.SetResourceVersion("8")
				u.SetAnnotations(map[string]string{testOwnerKey: expected})
				if !isAdoption(t, action) {
					u.SetOwnerReferences([]metav1.OwnerReference{testWorkOwner})
				}
				return true, u, nil
			})

			owner := workapiv1.ExpectedOwner{AnnotationKey: testOwnerKey, Value: expected, AdoptionPolicy: c.policy}
			_, err := NewExpectedOwnerApply(client, owner, &c.record).Apply(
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

// isAdoption reports whether a patch sets the owner annotation of an existing object.
func isAdoption(t *testing.T, action clienttesting.Action) bool {
	t.Helper()
	patch := action.(clienttesting.PatchAction)
	return patch.GetPatchType() == types.MergePatchType && patchMetadata(t, patch.GetPatch())["annotations"] != nil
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

// An owner reference of this Work doesn't prove that it acquired the object: anyone can copy it. A conflict
// returns no object and records nothing, with or without the reference.
func TestExpectedOwnerConflictRecordsNothing(t *testing.T) {
	expected := testOwnerValue
	for _, ownedByWork := range []bool{true, false} {
		for _, annotation := range []*string{nil, new("cluster-b/addon")} {
			live := expectedOwnerObject(clusterRoleGVR, annotation, "original")
			if ownedByWork {
				live.SetOwnerReferences([]metav1.OwnerReference{testWorkOwner})
			}
			client := fakedynamic.NewSimpleDynamicClient(runtime.NewScheme(), live)
			owner := workapiv1.ExpectedOwner{AnnotationKey: testOwnerKey, Value: expected}
			record := &fakeRecord{}
			result, err := NewExpectedOwnerApply(client, owner, record).Apply(t.Context(), clusterRoleGVR,
				expectedOwnerObject(clusterRoleGVR, &expected, ""), testWorkOwner, testSSAOption, nil)
			var conflict *ExpectedOwnerConflictError
			if !errors.As(err, &conflict) {
				t.Fatalf("want ExpectedOwnerConflictError, got %v", err)
			}
			if result != nil || len(record.calls) != 0 {
				t.Errorf("owned by the Work %v: result = %v, record calls = %v, want none", ownedByWork, result, record.calls)
			}
			testingcommon.AssertActions(t, client.Actions(), "get")
		}
	}
}

// Mutating admission can change the result of each write. The applier reports that, stops before the next
// write, and records only what it verified.
func TestExpectedOwnerVerifiesEachWrite(t *testing.T) {
	expected := testOwnerValue
	const create, adopt, prepare, ssa = "create", "adopt", "prepare", "apply"
	changeOwner := func(u *unstructured.Unstructured) {
		u.SetAnnotations(map[string]string{testOwnerKey: "cluster-b/addon"})
	}
	removeRefs := func(u *unstructured.Unstructured) { u.SetOwnerReferences(nil) }
	addRef := func(u *unstructured.Unstructured) { u.SetOwnerReferences([]metav1.OwnerReference{testWorkOwner}) }
	orphan := testWorkOwner
	orphan.UID += "-"

	cases := []struct {
		name         string
		gvr          schema.GroupVersionResource
		live         *unstructured.Unstructured
		owner        metav1.OwnerReference
		stage        string
		mutate       func(*unstructured.Unstructured)
		wantConflict bool
		wantVerbs    []string
		wantCalls    []string
	}{
		{name: "owner changed by Create", gvr: clusterRoleGVR, owner: testWorkOwner, stage: create, mutate: changeOwner,
			wantConflict: true, wantVerbs: []string{"get", "create"}},
		{name: "reference removed by Create", gvr: clusterRoleGVR, owner: testWorkOwner, stage: create, mutate: removeRefs,
			wantVerbs: []string{"get", "create"}, wantCalls: []string{"acquire live-uid"}},
		{name: "reference added by Create with the orphan policy", gvr: clusterRoleGVR, owner: orphan, stage: create, mutate: addRef,
			wantVerbs: []string{"get", "create"}, wantCalls: []string{"acquire live-uid"}},
		{name: "owner changed by the preparation", gvr: clusterRoleGVR, live: expectedOwnerObject(clusterRoleGVR, &expected, "live-uid"),
			owner: testWorkOwner, stage: prepare, mutate: changeOwner, wantConflict: true, wantVerbs: []string{"get", "patch"}},
		{name: "reference removed by the preparation", gvr: clusterRoleGVR, live: expectedOwnerObject(clusterRoleGVR, &expected, "live-uid"),
			owner: testWorkOwner, stage: prepare, mutate: removeRefs, wantVerbs: []string{"get", "patch"}},
		{name: "owner removed by the adoption", gvr: namespaceGVR, live: expectedOwnerObject(namespaceGVR, nil, "live-uid"),
			owner: testWorkOwner, stage: adopt, mutate: func(u *unstructured.Unstructured) { u.SetAnnotations(nil) },
			wantConflict: true, wantVerbs: []string{"get", "patch"}, wantCalls: []string{"save live-uid", "undo"}},
		{name: "reference removed after the adoption", gvr: namespaceGVR, live: expectedOwnerObject(namespaceGVR, nil, "live-uid"),
			owner: testWorkOwner, stage: prepare, mutate: removeRefs, wantVerbs: []string{"get", "patch", "patch"},
			wantCalls: []string{"save live-uid"}},
		{name: "owner changed by the apply", gvr: clusterRoleGVR, live: expectedOwnerObject(clusterRoleGVR, &expected, "live-uid"),
			owner: testWorkOwner, stage: ssa, mutate: changeOwner, wantConflict: true, wantVerbs: []string{"get", "patch", "patch"},
			wantCalls: []string{"acquire live-uid"}},
		{name: "reference removed by the apply", gvr: clusterRoleGVR, live: expectedOwnerObject(clusterRoleGVR, &expected, "live-uid"),
			owner: testWorkOwner, stage: ssa, mutate: removeRefs, wantVerbs: []string{"get", "patch", "patch"},
			wantCalls: []string{"acquire live-uid"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var objects []runtime.Object
			if c.live != nil {
				objects = append(objects, c.live)
			}
			client := fakedynamic.NewSimpleDynamicClient(runtime.NewScheme(), objects...)
			client.PrependReactor("create", "*", func(action clienttesting.Action) (bool, runtime.Object, error) {
				created := action.(clienttesting.CreateAction).GetObject().(*unstructured.Unstructured).DeepCopy()
				created.SetUID("live-uid")
				c.mutate(created)
				return true, created, nil
			})
			client.PrependReactor("patch", "*", func(action clienttesting.Action) (bool, runtime.Object, error) {
				stage, patched := ssa, expectedOwnerObject(c.gvr, &expected, "live-uid")
				switch {
				case isAdoption(t, action):
					stage = adopt
				case action.(clienttesting.PatchAction).GetPatchType() == types.MergePatchType:
					stage = prepare
				}
				if stage != adopt {
					patched.SetOwnerReferences([]metav1.OwnerReference{testWorkOwner})
				}
				if stage == c.stage {
					c.mutate(patched)
				}
				return true, patched, nil
			})
			expectedOwner := workapiv1.ExpectedOwner{AnnotationKey: testOwnerKey, Value: expected}
			if c.gvr == namespaceGVR {
				expectedOwner.AdoptionPolicy = workapiv1.ExpectedOwnerAdoptionPolicyAdoptIfUnannotated
			}
			record := &fakeRecord{}
			_, err := NewExpectedOwnerApply(client, expectedOwner, record).Apply(
				t.Context(), c.gvr, expectedOwnerObject(c.gvr, &expected, ""), c.owner, testSSAOption, nil)

			var conflict *ExpectedOwnerConflictError
			if err == nil || errors.As(err, &conflict) != c.wantConflict {
				t.Errorf("err = %v, want an owner conflict: %v", err, c.wantConflict)
			}
			testingcommon.AssertActions(t, client.Actions(), c.wantVerbs...)
			if !slices.Equal(record.calls, c.wantCalls) {
				t.Errorf("record calls = %v, want %v", record.calls, c.wantCalls)
			}
		})
	}
}

// The adoption is saved before the patch. It is undone only if the API server definitely didn't store the patch.
func TestExpectedOwnerAdoptionRecord(t *testing.T) {
	expected := testOwnerValue
	resource := namespaceGVR.GroupResource()
	webhookErr := apierrors.NewInternalError(errors.New("failed calling webhook"))
	cases := []struct {
		name     string
		record   fakeRecord
		ownedBy  []metav1.OwnerReference
		patchErr error
		// reread changes the object that is read again after patchErr, and rereadErr fails that read.
		reread    func(live *unstructured.Unstructured)
		rereadErr error
		wantCalls []string
		wantVerbs []string
	}{
		{name: "adopted", wantVerbs: []string{"get", "patch", "patch", "patch"}, wantCalls: []string{"save live-uid", "acquire live-uid"}},
		{name: "not saved", record: fakeRecord{saveErr: errors.New("save failed")}, wantVerbs: []string{"get"},
			wantCalls: []string{"save live-uid"}},
		{name: "write conflict", patchErr: apierrors.NewConflict(resource, "addon-ns", errors.New("modified")),
			wantVerbs: []string{"get", "patch"}, wantCalls: []string{"save live-uid", "undo"}},
		{name: "too many requests", patchErr: apierrors.NewTooManyRequests("busy", 0),
			wantVerbs: []string{"get", "patch"}, wantCalls: []string{"save live-uid", "undo"}},
		{name: "forbidden", patchErr: apierrors.NewForbidden(resource, "addon-ns", errors.New("denied")),
			wantVerbs: []string{"get", "patch"}, wantCalls: []string{"save live-uid", "undo"}},
		{name: "invalid", patchErr: apierrors.NewInvalid(schema.GroupKind{Kind: "Namespace"}, "addon-ns", nil),
			wantVerbs: []string{"get", "patch"}, wantCalls: []string{"save live-uid", "undo"}},
		{name: "webhook unreachable", patchErr: webhookErr,
			wantVerbs: []string{"get", "patch", "get"}, wantCalls: []string{"save live-uid", "undo"}},
		{name: "service unavailable", patchErr: apierrors.NewServiceUnavailable("starting"),
			wantVerbs: []string{"get", "patch", "get"}, wantCalls: []string{"save live-uid", "undo"}},
		{name: "server error, object changed", patchErr: webhookErr,
			reread:    func(live *unstructured.Unstructured) { live.SetResourceVersion("8") },
			wantVerbs: []string{"get", "patch", "get"}, wantCalls: []string{"save live-uid"}},
		{name: "server error, object replaced", patchErr: webhookErr,
			reread:    func(live *unstructured.Unstructured) { live.SetUID("other-uid") },
			wantVerbs: []string{"get", "patch", "get"}, wantCalls: []string{"save live-uid"}},
		{name: "server error, object can't be read", patchErr: webhookErr, rereadErr: errors.New("connection reset"),
			wantVerbs: []string{"get", "patch", "get"}, wantCalls: []string{"save live-uid"}},
		// The write can still be in flight after these, so an unchanged object proves nothing.
		{name: "gateway timeout", patchErr: apierrors.NewTimeoutError("timeout", 0),
			wantVerbs: []string{"get", "patch"}, wantCalls: []string{"save live-uid"}},
		{name: "server timeout", patchErr: apierrors.NewServerTimeout(resource, "patch", 0),
			wantVerbs: []string{"get", "patch"}, wantCalls: []string{"save live-uid"}},
		{name: "storage error without a reason", patchErr: &apierrors.StatusError{ErrStatus: metav1.Status{
			Status: metav1.StatusFailure, Code: http.StatusInternalServerError, Message: "etcdserver: request timed out"}},
			wantVerbs: []string{"get", "patch"}, wantCalls: []string{"save live-uid"}},
		{name: "server error of a proxy", patchErr: apierrors.NewGenericServerResponse(http.StatusInternalServerError, "patch", resource,
			"addon-ns", "bad backend", 0, true), wantVerbs: []string{"get", "patch"}, wantCalls: []string{"save live-uid"}},
		{name: "network error", patchErr: errors.New("connection reset"),
			wantVerbs: []string{"get", "patch"}, wantCalls: []string{"save live-uid"}},
		{name: "tracked without an owner by a ReadOnly manifest", record: fakeRecord{uid: "live-uid"},
			wantVerbs: []string{"get", "patch", "patch", "patch"}, wantCalls: []string{"save live-uid", "acquire live-uid"}},
		{name: "tracked without an owner after the Work applied it", record: fakeRecord{uid: "live-uid"},
			ownedBy: []metav1.OwnerReference{testWorkOwner}, wantVerbs: []string{"get"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			live := expectedOwnerObject(namespaceGVR, nil, "live-uid")
			live.SetOwnerReferences(c.ownedBy)
			client := fakedynamic.NewSimpleDynamicClient(runtime.NewScheme(), live)
			client.PrependReactor("patch", "namespaces", func(action clienttesting.Action) (bool, runtime.Object, error) {
				if c.patchErr != nil {
					return true, nil, c.patchErr
				}
				patched := expectedOwnerObject(namespaceGVR, &expected, "live-uid")
				if !isAdoption(t, action) {
					patched.SetOwnerReferences([]metav1.OwnerReference{testWorkOwner})
				}
				return true, patched, nil
			})
			reads := 0
			client.PrependReactor("get", "namespaces", func(clienttesting.Action) (bool, runtime.Object, error) {
				reads++
				if reads == 1 {
					return false, nil, nil
				}
				current := live.DeepCopy()
				if c.reread != nil {
					c.reread(current)
				}
				return true, current, c.rereadErr
			})
			owner := workapiv1.ExpectedOwner{AnnotationKey: testOwnerKey, Value: expected,
				AdoptionPolicy: workapiv1.ExpectedOwnerAdoptionPolicyAdoptIfUnannotated}
			_, err := NewExpectedOwnerApply(client, owner, &c.record).Apply(t.Context(), namespaceGVR,
				expectedOwnerObject(namespaceGVR, &expected, ""), testWorkOwner, testSSAOption, nil)
			if wantErr := len(c.wantVerbs) < 4; (err != nil) != wantErr {
				t.Errorf("err = %v, wantErr %v", err, wantErr)
			}
			testingcommon.AssertActions(t, client.Actions(), c.wantVerbs...)
			if !slices.Equal(c.record.calls, c.wantCalls) {
				t.Errorf("record calls = %v, want %v", c.record.calls, c.wantCalls)
			}
		})
	}
}

// The preparation adds or removes only the reference of this Work.
func TestExpectedOwnerPreservesOtherReferences(t *testing.T) {
	expected := testOwnerValue
	other := testWorkOwner
	other.Name, other.UID = "other", "other-uid"
	orphan := testWorkOwner
	orphan.UID += "-"
	for _, c := range []struct {
		name  string
		live  []metav1.OwnerReference
		owner metav1.OwnerReference
		want  []any
	}{
		{name: "added", live: []metav1.OwnerReference{other}, owner: testWorkOwner, want: []any{"other-uid", "amw-uid"}},
		{name: "removed", live: []metav1.OwnerReference{other, testWorkOwner}, owner: orphan, want: []any{"other-uid"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			live := expectedOwnerObject(clusterRoleGVR, &expected, "live-uid")
			live.SetOwnerReferences(c.live)
			client := fakedynamic.NewSimpleDynamicClient(runtime.NewScheme(), live)
			_, _ = NewExpectedOwnerApply(client, workapiv1.ExpectedOwner{AnnotationKey: testOwnerKey, Value: expected}, &fakeRecord{}).Apply(
				t.Context(), clusterRoleGVR, expectedOwnerObject(clusterRoleGVR, &expected, ""), c.owner, testSSAOption, nil)
			refs, _ := patchMetadata(t, client.Actions()[1].(clienttesting.PatchAction).GetPatch())["ownerReferences"].([]any)
			var got []any
			for _, ref := range refs {
				got = append(got, ref.(map[string]any)["uid"])
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("owner references = %v, want %v", got, c.want)
			}
		})
	}
}

// The full values are compared, but the message is short: quoting can make a value ten times longer.
func TestExpectedOwnerConflictMessage(t *testing.T) {
	prefix := strings.Repeat("\x01", 35000)
	expected := workapiv1.ExpectedOwner{AnnotationKey: testOwnerKey, Value: prefix + "a"}
	live := expectedOwnerObject(clusterRoleGVR, new(prefix+"b"), "live-uid")
	err := CheckExpectedOwner(live, expected)
	if err == nil {
		t.Fatal("values that differ only after the part in the message must conflict")
	}
	if len(err.Error()) > 4096 || !utf8.ValidString(err.Error()) {
		t.Errorf("message has %d bytes", len(err.Error()))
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
		_, err := NewExpectedOwnerApply(client, owner, &fakeRecord{}).Apply(t.Context(), clusterRoleGVR,
			expectedOwnerObject(clusterRoleGVR, &expected, ""), testWorkOwner,
			&workapiv1.ManifestConfigOption{UpdateStrategy: strategy}, nil)
		if err == nil {
			t.Fatalf("accepted strategy %+v", strategy)
		}
		testingcommon.AssertNoActions(t, client.Actions())
	}
}
