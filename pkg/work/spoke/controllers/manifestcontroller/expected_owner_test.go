package manifestcontroller

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	fakedynamic "k8s.io/client-go/dynamic/fake"
	fakekube "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/util/workqueue"

	ocmfeature "open-cluster-management.io/api/feature"
	workapiv1 "open-cluster-management.io/api/work/v1"

	testingcommon "open-cluster-management.io/ocm/pkg/common/testing"
	"open-cluster-management.io/ocm/pkg/features"
	"open-cluster-management.io/ocm/pkg/work/spoke/apply"
	"open-cluster-management.io/ocm/pkg/work/spoke/auth/basic"
	"open-cluster-management.io/ocm/pkg/work/spoke/spoketesting"
)

const testExpectedOwnerKey = "example.com/owner"

var testExpectedOwner = &workapiv1.ExpectedOwner{AnnotationKey: testExpectedOwnerKey, Value: "cluster-a/addon"}

func setExpectedOwnerGate(t *testing.T, enabled bool) {
	t.Helper()
	if err := features.SpokeMutableFeatureGate.Set(fmt.Sprintf("%s=%t", ocmfeature.ManifestWorkExpectedOwner, enabled)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := features.SpokeMutableFeatureGate.Set(fmt.Sprintf("%s=false", ocmfeature.ManifestWorkExpectedOwner)); err != nil {
			t.Fatal(err)
		}
	})
}

func newObjectWithOwner(owner string) *unstructured.Unstructured {
	u := testingcommon.NewUnstructuredWithContent("v1", "NewObject", "ns1", "n1",
		map[string]interface{}{"spec": map[string]interface{}{"key1": "val1"}})
	u.SetAnnotations(map[string]string{testExpectedOwnerKey: owner})
	return u
}

// With the gate enabled, a live object owned by another owner is not written and the manifest reports
// HostingResourceConflict. With the gate disabled, the same Work applies as before.
func TestExpectedOwnerApplyConflict(t *testing.T) {
	cases := []struct {
		name           string
		gate           bool
		dynamicActions []string
		reason         string
	}{
		{name: "gate enabled", gate: true, dynamicActions: []string{"get"},
			reason: workapiv1.AppliedManifestHostingResourceConflict},
		{name: "gate disabled", gate: false, dynamicActions: []string{"patch", "patch"},
			reason: workapiv1.AppliedManifestComplete},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			setExpectedOwnerGate(t, c.gate)
			config := newManifestConfigOption("", "newobjects", "ns1", "n1", &workapiv1.UpdateStrategy{
				Type:            workapiv1.UpdateStrategyTypeServerSideApply,
				ServerSideApply: &workapiv1.ServerSideApplyConfig{Force: true},
			})
			config.ExpectedOwner = testExpectedOwner
			testCase := newTestCase(c.name).
				withWorkManifest(newObjectWithOwner(testExpectedOwner.Value)).
				withSpokeDynamicObject(newObjectWithOwner("cluster-b/addon")).
				withManifestConfig(config)

			work, workKey := testCase.newManifestWork()
			controller := newController(t, work, nil, spoketesting.NewFakeRestMapper()).
				withKubeObject().
				withUnstructuredObject(testCase.spokeDynamicObject...)
			// The fake client can't run apply patches; answer them with the live object.
			controller.dynamicClient.PrependReactor("patch", "newobjects",
				func(action clienttesting.Action) (bool, runtime.Object, error) {
					return true, newObjectWithOwner("cluster-b/addon"), nil
				})

			syncContext := testingcommon.NewFakeSyncContext(t, workKey)
			_ = controller.toController().sync(t.Context(), syncContext, work.Name)

			testingcommon.AssertActions(t, controller.dynamicClient.Actions(), c.dynamicActions...)
			updated, err := controller.workClient.WorkV1().ManifestWorks(work.Namespace).Get(t.Context(), work.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if len(updated.Status.ResourceStatus.Manifests) != 1 {
				t.Fatalf("manifest conditions = %v", updated.Status.ResourceStatus.Manifests)
			}
			cond := meta.FindStatusCondition(updated.Status.ResourceStatus.Manifests[0].Conditions, workapiv1.ManifestApplied)
			if cond == nil || cond.Reason != c.reason {
				t.Errorf("Applied condition = %v, want reason %q", cond, c.reason)
			}
		})
	}
}

// An expectedOwner config the agent rejects must not fall back to tracking the live object by name: it can
// belong to another owner. What the Work tracked before stays, with its expected owner.
func TestExpectedOwnerInvalidConfig(t *testing.T) {
	tracked := workapiv1.AppliedManifestResourceMeta{
		ResourceIdentifier: workapiv1.ResourceIdentifier{Resource: "newobjects", Namespace: "ns1", Name: "n1"},
		Version:            "v1", UID: "tracked", ExpectedOwner: testExpectedOwner,
	}
	cases := []struct {
		name    string
		tracked []workapiv1.AppliedManifestResourceMeta
	}{
		{name: "not tracked"},
		{name: "tracked", tracked: []workapiv1.AppliedManifestResourceMeta{tracked}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			setExpectedOwnerGate(t, true)
			foreign := newObjectWithOwner("cluster-b/addon")
			foreign.SetUID("foreign")
			config := newManifestConfigOption("", "newobjects", "ns1", "*", nil)
			config.ExpectedOwner = testExpectedOwner
			work, _ := spoketesting.NewManifestWork(0, newObjectWithOwner(testExpectedOwner.Value))
			work.Finalizers = []string{workapiv1.ManifestWorkFinalizer}
			work.Spec.ManifestConfigs = []workapiv1.ManifestConfigOption{config}
			controller := newController(t, work, nil, spoketesting.NewFakeRestMapper()).
				withKubeObject().
				withUnstructuredObject(foreign)

			manifests := &manifestworkReconciler{restMapper: spoketesting.NewFakeRestMapper()}
			result := manifests.applyOneManifest(t.Context(), manifests.parseAndSortManifests(work.Spec.Workload.Manifests)[0],
				work.Spec, work.Status, nil, metav1.OwnerReference{}, workMeta{}, false, false, nil)
			if result.Error == nil {
				t.Fatal("want an error for a wildcard expectedOwner config")
			}

			work.Status.Conditions = []metav1.Condition{{Type: workapiv1.WorkApplied, Status: metav1.ConditionTrue}}
			applied := &workapiv1.AppliedManifestWork{ObjectMeta: metav1.ObjectMeta{Name: "applied", UID: "amw-uid"}}
			applied.Status.AppliedResources = c.tracked
			reconciler := &appliedManifestWorkReconciler{
				spokeDynamicClient: controller.dynamicClient,
				rateLimiter:        workqueue.NewTypedItemExponentialFailureRateLimiter[string](0, time.Second),
			}
			_, applied, _, err := reconciler.reconcile(t.Context(), testingcommon.NewFakeSyncContext(t, "work"),
				work, applied, []applyResult{result})
			if err != nil {
				t.Fatal(err)
			}
			testingcommon.AssertNoActions(t, controller.dynamicClient.Actions())
			if !equality.Semantic.DeepEqual(applied.Status.AppliedResources, c.tracked) {
				t.Errorf("applied resources = %+v, want %+v", applied.Status.AppliedResources, c.tracked)
			}
		})
	}
}

func TestExpectedOwnerUID(t *testing.T) {
	conflict := &apply.ExpectedOwnerConflictError{AnnotationKey: testExpectedOwnerKey, Expected: "cluster-a/addon"}
	withUID := func(uid string) runtime.Object {
		u := newObjectWithOwner("cluster-a/addon")
		u.SetUID(types.UID(uid))
		return u
	}
	cases := []struct {
		name    string
		result  applyResult
		tracked types.UID
		want    types.UID
	}{
		{name: "applied", result: applyResult{Result: withUID("live")}, want: "live"},
		{name: "applied after the object was replaced", result: applyResult{Result: withUID("live")}, tracked: "old", want: "live"},
		{name: "conflict keeps the tracked UID", result: applyResult{Error: conflict, Result: withUID("other")}, tracked: "old", want: "old"},
		{name: "conflict on an object owned by the Work, not tracked yet", result: applyResult{Error: conflict, Result: withUID("live")},
			want: "live"},
		{name: "conflict on a foreign object, not tracked", result: applyResult{Error: conflict}},
		{name: "failure before any read keeps the tracked UID", result: applyResult{Error: fmt.Errorf("boom")}, tracked: "old", want: "old"},
		{name: "rejected spec keeps the checked UID", result: applyResult{Error: fmt.Errorf("invalid"), Result: withUID("live")},
			want: "live"},
		{name: "ReadOnly result without a UID", result: applyResult{Result: newObjectWithOwner("cluster-a/addon")}, tracked: "old",
			want: "old"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := expectedOwnerUID(c.result, c.tracked); got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

func TestAppliedManifestWorkTracksExpectedOwner(t *testing.T) {
	appliedWorkWith := func(uid string) *workapiv1.AppliedManifestWork {
		applied := &workapiv1.AppliedManifestWork{ObjectMeta: metav1.ObjectMeta{Name: "applied", UID: "amw-uid"}}
		if uid != "" {
			applied.Status.AppliedResources = []workapiv1.AppliedManifestResourceMeta{{
				ResourceIdentifier: workapiv1.ResourceIdentifier{Resource: "newobjects", Namespace: "ns1", Name: "n1"},
				Version:            "v1", UID: uid, ExpectedOwner: testExpectedOwner,
			}}
		}
		return applied
	}
	resultMeta := workapiv1.ManifestResourceMeta{Version: "v1", Resource: "newobjects", Namespace: "ns1", Name: "n1"}
	conflict := &apply.ExpectedOwnerConflictError{AnnotationKey: testExpectedOwnerKey, Expected: "cluster-a/addon"}
	live := newObjectWithOwner("cluster-a/addon")
	live.SetUID("new")
	// A resource with our owner reference but another owner annotation must not be deleted.
	foreign := newObjectWithOwner("cluster-b/addon")
	foreign.SetUID("tracked")
	foreign.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: workapiv1.GroupVersion.String(),
		Kind: "AppliedManifestWork", Name: "applied", UID: "amw-uid"}})

	cases := []struct {
		name    string
		applied *workapiv1.AppliedManifestWork
		results []applyResult
		wantUID string
		wantErr bool
	}{
		{name: "conflict on a tracked resource keeps it tracked and doesn't delete it", applied: appliedWorkWith("tracked"),
			results: []applyResult{{resourceMeta: resultMeta, expectedOwner: testExpectedOwner, Error: conflict}}, wantUID: "tracked"},
		{name: "conflict on an untracked resource doesn't look it up", applied: appliedWorkWith(""),
			results: []applyResult{{resourceMeta: resultMeta, expectedOwner: testExpectedOwner, Error: conflict}}},
		{name: "applied resource is tracked with its expected owner", applied: appliedWorkWith(""),
			results: []applyResult{{resourceMeta: resultMeta, expectedOwner: testExpectedOwner, Result: live}}, wantUID: "new"},
		{name: "a failed sibling doesn't lose the acquired UID", applied: appliedWorkWith(""), wantErr: true,
			results: []applyResult{
				{resourceMeta: resultMeta, expectedOwner: testExpectedOwner, Result: live},
				{resourceMeta: workapiv1.ManifestResourceMeta{Ordinal: 1}, Error: fmt.Errorf("invalid manifest")},
			}, wantUID: "new"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			client := fakedynamic.NewSimpleDynamicClient(runtime.NewScheme(), foreign.DeepCopy())
			reconciler := &appliedManifestWorkReconciler{
				spokeDynamicClient: client,
				rateLimiter:        workqueue.NewTypedItemExponentialFailureRateLimiter[string](0, time.Second),
			}
			work := &workapiv1.ManifestWork{ObjectMeta: metav1.ObjectMeta{Name: "work"}}
			work.Status.Conditions = []metav1.Condition{{Type: workapiv1.WorkApplied, Status: metav1.ConditionTrue}}

			_, applied, _, err := reconciler.reconcile(t.Context(), testingcommon.NewFakeSyncContext(t, "work"),
				work, c.applied.DeepCopy(), c.results)
			if (err != nil) != c.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, c.wantErr)
			}
			testingcommon.AssertNoActions(t, client.Actions())
			resources := applied.Status.AppliedResources
			if c.wantUID == "" {
				if len(resources) != 0 {
					t.Fatalf("applied resources = %v, want none", resources)
				}
				return
			}
			if len(resources) != 1 || resources[0].UID != c.wantUID || resources[0].ExpectedOwner == nil ||
				*resources[0].ExpectedOwner != *testExpectedOwner {
				t.Errorf("applied resources = %+v, want UID %q with the expected owner", resources, c.wantUID)
			}
		})
	}
}

// The agent rejects what the CRDs reject, since a Work from a CloudEvents source may skip CRD validation.
// Such a manifest is neither written nor recorded.
func TestExpectedOwnerRejectedByCRD(t *testing.T) {
	cases := []struct {
		name  string
		owner workapiv1.ExpectedOwner
		// live is the owner annotation of the live object, none if empty.
		live string
	}{
		{name: "empty value on an unannotated object", owner: workapiv1.ExpectedOwner{AnnotationKey: testExpectedOwnerKey}},
		{name: "AdoptIfUnannotated on a resource other than a Namespace", live: "cluster-a/addon", owner: workapiv1.ExpectedOwner{
			AnnotationKey: testExpectedOwnerKey, Value: "cluster-a/addon",
			AdoptionPolicy: workapiv1.ExpectedOwnerAdoptionPolicyAdoptIfUnannotated}},
		{name: "invalid annotationKey", live: "cluster-a/addon", owner: workapiv1.ExpectedOwner{
			AnnotationKey: "bad key", Value: "cluster-a/addon"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			setExpectedOwnerGate(t, true)
			live, required := newObjectWithOwner(""), newObjectWithOwner("")
			live.SetAnnotations(nil)
			live.SetUID("live")
			if c.live != "" {
				live.SetAnnotations(map[string]string{c.owner.AnnotationKey: c.live})
			}
			required.SetAnnotations(map[string]string{c.owner.AnnotationKey: c.owner.Value})
			config := newManifestConfigOption("", "newobjects", "ns1", "n1", forcedServerSideApply())
			config.ExpectedOwner = &c.owner
			work, _ := spoketesting.NewManifestWork(0, required)
			work.Spec.ManifestConfigs = []workapiv1.ManifestConfigOption{config}

			client := fakedynamic.NewSimpleDynamicClient(runtime.NewScheme(), live)
			results, applied := reconcileExpectedOwner(t, client, spoketesting.NewFakeRestMapper(), work)

			testingcommon.AssertNoActions(t, client.Actions())
			if results[0].Error == nil || !results[0].expectedOwnerInvalid {
				t.Errorf("result = %+v, want an invalid expectedOwner", results[0])
			}
			if len(applied.Status.AppliedResources) != 0 {
				t.Errorf("applied resources = %+v, want none", applied.Status.AppliedResources)
			}
		})
	}
}

// One invalid expectedOwner config rejects every manifest of the Work, also when its resourceIdentifier
// matches none of them. Nothing is written, and what the Work tracked before stays.
func TestExpectedOwnerInvalidConfigRejectsWork(t *testing.T) {
	tracked := []workapiv1.AppliedManifestResourceMeta{
		{ResourceIdentifier: workapiv1.ResourceIdentifier{Resource: "namespaces", Name: "addon-ns"},
			Version: "v1", UID: "namespace-uid", ExpectedOwner: testExpectedOwner},
		{ResourceIdentifier: workapiv1.ResourceIdentifier{Resource: "newobjects", Namespace: "ns1", Name: "n1"},
			Version: "v1", UID: "sibling-uid"},
	}
	for name, tracked := range map[string][]workapiv1.AppliedManifestResourceMeta{"not tracked": nil, "tracked": tracked} {
		t.Run(name, func(t *testing.T) {
			setExpectedOwnerGate(t, true)
			mapper := meta.NewDefaultRESTMapper(nil)
			mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "Namespace"}, meta.RESTScopeRoot)
			mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "NewObject"}, meta.RESTScopeNamespace)

			// The live objects have the Work's owner reference, so stale-resource cleanup would delete them.
			workRef := metav1.OwnerReference{APIVersion: workapiv1.GroupVersion.String(), Kind: "AppliedManifestWork",
				Name: "applied", UID: "amw-uid"}
			namespace := testingcommon.NewUnstructured("v1", "Namespace", "", "addon-ns")
			namespace.SetAnnotations(map[string]string{testExpectedOwnerKey: "cluster-b/addon"})
			namespace.SetUID("namespace-uid")
			namespace.SetOwnerReferences([]metav1.OwnerReference{workRef})
			sibling := testingcommon.NewUnstructured("v1", "NewObject", "ns1", "n1")
			sibling.SetUID("sibling-uid")
			sibling.SetOwnerReferences([]metav1.OwnerReference{workRef})
			client := fakedynamic.NewSimpleDynamicClient(runtime.NewScheme(), namespace, sibling)

			requiredNamespace := testingcommon.NewUnstructured("v1", "Namespace", "", "addon-ns")
			requiredNamespace.SetAnnotations(map[string]string{testExpectedOwnerKey: testExpectedOwner.Value})
			// The namespace field is invalid for a Namespace, and it keeps the config from matching the manifest.
			config := newManifestConfigOption("", "namespaces", "addon-ns", "addon-ns", forcedServerSideApply())
			config.ExpectedOwner = testExpectedOwner.DeepCopy()
			config.ExpectedOwner.AdoptionPolicy = workapiv1.ExpectedOwnerAdoptionPolicyAdoptIfUnannotated
			work, _ := spoketesting.NewManifestWork(0, requiredNamespace, testingcommon.NewUnstructured("v1", "NewObject", "ns1", "n1"))
			work.Spec.ManifestConfigs = []workapiv1.ManifestConfigOption{config}

			results, applied := reconcileExpectedOwner(t, client, mapper, work, tracked...)

			testingcommon.AssertNoActions(t, client.Actions())
			for _, result := range results {
				if result.Error == nil || !result.expectedOwnerInvalid {
					t.Errorf("result = %+v, want an invalid expectedOwner", result)
				}
			}
			if !equality.Semantic.DeepEqual(applied.Status.AppliedResources, tracked) {
				t.Errorf("applied resources = %+v, want %+v", applied.Status.AppliedResources, tracked)
			}
		})
	}
}

func forcedServerSideApply() *workapiv1.UpdateStrategy {
	return &workapiv1.UpdateStrategy{
		Type:            workapiv1.UpdateStrategyTypeServerSideApply,
		ServerSideApply: &workapiv1.ServerSideApplyConfig{Force: true},
	}
}

// reconcileExpectedOwner runs both reconcilers once on a Work that already tracks the given resources.
func reconcileExpectedOwner(t *testing.T, client *fakedynamic.FakeDynamicClient, mapper meta.RESTMapper,
	work *workapiv1.ManifestWork, tracked ...workapiv1.AppliedManifestResourceMeta) ([]applyResult, *workapiv1.AppliedManifestWork) {
	t.Helper()
	syncContext := testingcommon.NewFakeSyncContext(t, work.Name)
	applied := &workapiv1.AppliedManifestWork{ObjectMeta: metav1.ObjectMeta{Name: "applied", UID: "amw-uid"}}
	applied.Status.AppliedResources = tracked
	manifests := &manifestworkReconciler{
		restMapper: mapper,
		appliers:   apply.NewAppliers(client, nil, nil),
		validator:  basic.NewSARValidator(nil, fakekube.NewSimpleClientset()),
	}
	// The error repeats the errors in results.
	work, applied, results, _ := manifests.reconcile(t.Context(), syncContext, work, applied, nil)
	reconciler := &appliedManifestWorkReconciler{
		spokeDynamicClient: client,
		rateLimiter:        workqueue.NewTypedItemExponentialFailureRateLimiter[string](0, time.Second),
	}
	_, applied, _, err := reconciler.reconcile(t.Context(), syncContext, work, applied, results)
	if err != nil {
		t.Fatal(err)
	}
	return results, applied
}

// A write conflict makes the reconciler apply the manifest again in the same pass. The retry must keep
// the promise that a Namespace is adopted at most once per UID.
func TestExpectedOwnerAdoptOncePerPass(t *testing.T) {
	namespaceGVR := schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
	workRef := metav1.OwnerReference{APIVersion: workapiv1.GroupVersion.String(), Kind: "AppliedManifestWork",
		Name: "applied", UID: "amw-uid"}
	namespace := func(uid, owner string, refs ...metav1.OwnerReference) *unstructured.Unstructured {
		u := testingcommon.NewUnstructured("v1", "Namespace", "", "addon-ns")
		u.SetUID(types.UID(uid))
		if owner != "" {
			u.SetAnnotations(map[string]string{testExpectedOwnerKey: owner})
		}
		u.SetOwnerReferences(refs)
		return u
	}
	conflict := apierrors.NewConflict(namespaceGVR.GroupResource(), "addon-ns", fmt.Errorf("modified"))

	cases := []struct {
		name string
		live *unstructured.Unstructured
		// failedPatch is the patch type that gets one write conflict.
		failedPatch types.PatchType
		// replacement is the live object that the retry finds, unchanged if nil.
		replacement *unstructured.Unstructured
		// adoptions counts the merge patches that reach the API server, including a failed one.
		adoptions    int
		wantUID      string
		wantConflict bool
	}{
		{name: "annotation removed after the adoption", live: namespace("uid-1", ""), failedPatch: types.ApplyPatchType,
			replacement: namespace("uid-1", "", workRef), adoptions: 1, wantUID: "uid-1", wantConflict: true},
		{name: "annotation and owner reference removed after the adoption", live: namespace("uid-1", ""),
			failedPatch: types.ApplyPatchType, replacement: namespace("uid-1", ""), adoptions: 1, wantUID: "uid-1", wantConflict: true},
		{name: "Namespace recreated with a new UID after the adoption", live: namespace("uid-1", ""),
			failedPatch: types.ApplyPatchType, replacement: namespace("uid-2", ""), adoptions: 2, wantUID: "uid-2"},
		{name: "adoption failed with a conflict", live: namespace("uid-1", ""), failedPatch: types.MergePatchType,
			adoptions: 2, wantUID: "uid-1"},
		// The failed attempt returns this object, because it already has the Work's owner reference.
		{name: "adoption of an object with the Work's owner reference failed with a conflict",
			live: namespace("uid-1", "", workRef), failedPatch: types.MergePatchType, adoptions: 2, wantUID: "uid-1"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			setExpectedOwnerGate(t, true)
			client := fakedynamic.NewSimpleDynamicClient(runtime.NewScheme(), c.live)
			failed, adoptions := false, 0
			client.PrependReactor("patch", "namespaces", func(action clienttesting.Action) (bool, runtime.Object, error) {
				patchType := action.(clienttesting.PatchAction).GetPatchType()
				if patchType == types.MergePatchType {
					adoptions++
				}
				if !failed && patchType == c.failedPatch {
					failed = true
					if c.replacement != nil {
						if err := client.Tracker().Update(namespaceGVR, c.replacement, ""); err != nil {
							t.Fatal(err)
						}
					}
					return true, nil, conflict
				}
				if patchType == types.ApplyPatchType {
					// The fake client can't run apply patches; answer them with the live object.
					live, err := client.Tracker().Get(namespaceGVR, "", "addon-ns")
					return true, live, err
				}
				return false, nil, nil
			})

			mapper := meta.NewDefaultRESTMapper(nil)
			mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "Namespace"}, meta.RESTScopeRoot)
			config := newManifestConfigOption("", "namespaces", "", "addon-ns", forcedServerSideApply())
			config.ExpectedOwner = testExpectedOwner.DeepCopy()
			config.ExpectedOwner.AdoptionPolicy = workapiv1.ExpectedOwnerAdoptionPolicyAdoptIfUnannotated
			work, _ := spoketesting.NewManifestWork(0, namespace("", testExpectedOwner.Value))
			work.Spec.ManifestConfigs = []workapiv1.ManifestConfigOption{config}

			results, applied := reconcileExpectedOwner(t, client, mapper, work)

			if !failed {
				t.Fatal("no write conflict, so nothing was retried")
			}
			if adoptions != c.adoptions {
				t.Errorf("merge patches = %d, want %d", adoptions, c.adoptions)
			}
			var ownerConflict *apply.ExpectedOwnerConflictError
			if got := errors.As(results[0].Error, &ownerConflict); got != c.wantConflict || (!got && results[0].Error != nil) {
				t.Errorf("error = %v, want owner conflict %v", results[0].Error, c.wantConflict)
			}
			if resources := applied.Status.AppliedResources; len(resources) != 1 || resources[0].UID != c.wantUID {
				t.Errorf("applied resources = %+v, want UID %q", resources, c.wantUID)
			}
		})
	}
}

// A failed deletion of a stale resource must not lose a UID acquired in the same pass, nor a stale resource.
func TestExpectedOwnerFailedStaleDeletionKeepsAcquiredUID(t *testing.T) {
	object := func(name, uid string) *unstructured.Unstructured {
		u := newObjectWithOwner(testExpectedOwner.Value)
		u.SetName(name)
		u.SetUID(types.UID(uid))
		u.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: workapiv1.GroupVersion.String(),
			Kind: "AppliedManifestWork", Name: "applied", UID: "amw-uid"}})
		return u
	}
	resource := func(name, uid string, owner *workapiv1.ExpectedOwner) workapiv1.AppliedManifestResourceMeta {
		return workapiv1.AppliedManifestResourceMeta{
			ResourceIdentifier: workapiv1.ResourceIdentifier{Resource: "newobjects", Namespace: "ns1", Name: name},
			Version:            "v1", UID: uid, ExpectedOwner: owner,
		}
	}
	// replaced has a new UID in this pass, failing can't be deleted, deleted can.
	tracked := []workapiv1.AppliedManifestResourceMeta{
		resource("replaced", "old", testExpectedOwner), resource("failing", "f", nil), resource("deleted", "d", nil)}

	cases := []struct {
		name          string
		expectedOwner *workapiv1.ExpectedOwner
		want          []workapiv1.AppliedManifestResourceMeta
	}{
		{name: "with expectedOwner", expectedOwner: testExpectedOwner, want: []workapiv1.AppliedManifestResourceMeta{
			resource("replaced", "new", testExpectedOwner), resource("created", "c", testExpectedOwner),
			resource("failing", "f", nil), resource("deleted", "d", nil)}},
		{name: "without expectedOwner the status is unchanged", want: tracked},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			client := fakedynamic.NewSimpleDynamicClient(runtime.NewScheme(), object("failing", "f"), object("deleted", "d"))
			client.PrependReactor("delete", "newobjects", func(action clienttesting.Action) (bool, runtime.Object, error) {
				if action.(clienttesting.DeleteAction).GetName() == "failing" {
					return true, nil, fmt.Errorf("delete failed")
				}
				return false, nil, nil
			})
			reconciler := &appliedManifestWorkReconciler{
				spokeDynamicClient: client,
				rateLimiter:        workqueue.NewTypedItemExponentialFailureRateLimiter[string](0, time.Second),
			}
			work := &workapiv1.ManifestWork{ObjectMeta: metav1.ObjectMeta{Name: "work"}}
			work.Status.Conditions = []metav1.Condition{{Type: workapiv1.WorkApplied, Status: metav1.ConditionTrue}}
			applied := &workapiv1.AppliedManifestWork{ObjectMeta: metav1.ObjectMeta{Name: "applied", UID: "amw-uid"}}
			applied.Status.AppliedResources = slices.Clone(tracked)
			var results []applyResult
			for _, live := range []*unstructured.Unstructured{object("replaced", "new"), object("created", "c")} {
				results = append(results, applyResult{Result: live, expectedOwner: c.expectedOwner,
					resourceMeta: workapiv1.ManifestResourceMeta{Version: "v1", Resource: "newobjects", Namespace: "ns1", Name: live.GetName()}})
			}

			_, applied, _, err := reconciler.reconcile(t.Context(), testingcommon.NewFakeSyncContext(t, "work"), work, applied, results)
			if err == nil {
				t.Fatal("want the deletion error")
			}
			if !equality.Semantic.DeepEqual(applied.Status.AppliedResources, c.want) {
				t.Errorf("applied resources = %+v, want %+v", applied.Status.AppliedResources, c.want)
			}
		})
	}
}
