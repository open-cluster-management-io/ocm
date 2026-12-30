package manifestcontroller

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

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

	fakeworkclient "open-cluster-management.io/api/client/work/clientset/versioned/fake"
	workinformers "open-cluster-management.io/api/client/work/informers/externalversions"
	ocmfeature "open-cluster-management.io/api/feature"
	workapiv1 "open-cluster-management.io/api/work/v1"

	testingcommon "open-cluster-management.io/ocm/pkg/common/testing"
	"open-cluster-management.io/ocm/pkg/features"
	"open-cluster-management.io/ocm/pkg/work/helper"
	"open-cluster-management.io/ocm/pkg/work/spoke/apply"
	"open-cluster-management.io/ocm/pkg/work/spoke/auth/basic"
	"open-cluster-management.io/ocm/pkg/work/spoke/conditions"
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
			client := fakedynamic.NewSimpleDynamicClient(runtime.NewScheme(), foreign)

			results, applied := reconcileExpectedOwner(t, client, spoketesting.NewFakeRestMapper(), work, c.tracked...)
			if results[0].Error == nil {
				t.Fatal("want an error for a wildcard expectedOwner config")
			}
			testingcommon.AssertNoActions(t, client.Actions())
			if !equality.Semantic.DeepEqual(applied.Status.AppliedResources, c.tracked) {
				t.Errorf("applied resources = %+v, want %+v", applied.Status.AppliedResources, c.tracked)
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
		{name: "a returned object alone is not tracked", applied: appliedWorkWith(""),
			results: []applyResult{{resourceMeta: resultMeta, expectedOwner: testExpectedOwner, Result: live}}},
		{name: "a failed sibling doesn't lose the acquired UID", applied: appliedWorkWith("new"), wantErr: true,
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
			if results[0].Error == nil {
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
				if result.Error == nil {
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
		restMapper:                mapper,
		appliers:                  apply.NewAppliers(client, nil, nil),
		validator:                 basic.NewSARValidator(nil, fakekube.NewSimpleClientset()),
		appliedManifestWorkClient: fakeworkclient.NewSimpleClientset(applied.DeepCopy()).WorkV1().AppliedManifestWorks(),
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
		// adoptions counts the adoption patches that reach the API server, including a failed one.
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
				if isAdoption(action) {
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
				t.Errorf("adoptions = %d, want %d", adoptions, c.adoptions)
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
	// The applier acquired replaced and created in this pass, failing can't be deleted, deleted can.
	tracked := []workapiv1.AppliedManifestResourceMeta{
		resource("replaced", "new", testExpectedOwner), resource("failing", "f", nil), resource("deleted", "d", nil),
		resource("created", "c", testExpectedOwner)}
	ordinary := applyResult{Result: object("ordinary", "o"),
		resourceMeta: workapiv1.ManifestResourceMeta{Version: "v1", Resource: "newobjects", Namespace: "ns1", Name: "ordinary"}}

	cases := []struct {
		name          string
		expectedOwner *workapiv1.ExpectedOwner
		want          []workapiv1.AppliedManifestResourceMeta
	}{
		{name: "with expectedOwner", expectedOwner: testExpectedOwner, want: []workapiv1.AppliedManifestResourceMeta{
			resource("replaced", "new", testExpectedOwner), resource("created", "c", testExpectedOwner), resource("ordinary", "o", nil),
			resource("failing", "f", nil), resource("deleted", "d", nil)}},
		{name: "without expectedOwner the status is unchanged", want: tracked},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			setExpectedOwnerGate(t, true)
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

			results = append(results, ordinary)
			work.Spec.ManifestConfigs = []workapiv1.ManifestConfigOption{newManifestConfigOption("", "newobjects", "ns1", "replaced", nil)}
			work.Spec.ManifestConfigs[0].ExpectedOwner = c.expectedOwner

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

var testNamespaceGVR = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}

func testWorkGVR(resource string) schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: workapiv1.GroupVersion.Group, Version: workapiv1.GroupVersion.Version, Resource: resource}
}

// ownerSync syncs one Work with the real controller. Each sync starts from what the API servers store, like a
// restarted agent, and AppliedManifestWork status patches need the current resourceVersion.
type ownerSync struct {
	*testController
	work *workapiv1.ManifestWork
	// patchErrs are returned for the next patches of a type on the managed cluster, one per patch.
	patchErrs map[types.PatchType][]error
	// adoptions counts the adoption patches that the API server stored.
	adoptions int
}

func newOwnerSync(t *testing.T, work *workapiv1.ManifestWork, tracked []workapiv1.AppliedManifestResourceMeta, live ...runtime.Object) *ownerSync {
	t.Helper()
	setExpectedOwnerGate(t, true)
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "Namespace"}, meta.RESTScopeRoot)
	mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "NewObject"}, meta.RESTScopeNamespace)
	work.Finalizers = []string{workapiv1.ManifestWorkFinalizer}
	s := &ownerSync{
		testController: newController(t, work, nil, mapper).withKubeObject().withUnstructuredObject(live...),
		work:           work,
		patchErrs:      map[types.PatchType][]error{},
	}
	applied := &workapiv1.AppliedManifestWork{
		ObjectMeta: metav1.ObjectMeta{Name: "-" + work.Name, UID: "amw-uid", ResourceVersion: "1"},
		Spec:       workapiv1.AppliedManifestWorkSpec{ManifestWorkName: work.Name},
		Status:     workapiv1.AppliedManifestWorkStatus{AppliedResources: tracked},
	}
	if err := s.workClient.Tracker().Add(applied); err != nil {
		t.Fatal(err)
	}
	s.workClient.PrependReactor("patch", "appliedmanifestworks", func(action clienttesting.Action) (bool, runtime.Object, error) {
		patch := &workapiv1.AppliedManifestWork{}
		if err := json.Unmarshal(action.(clienttesting.PatchAction).GetPatch(), patch); err != nil {
			t.Fatal(err)
		}
		current := s.applied(t)
		if patch.ResourceVersion != current.ResourceVersion {
			return true, nil, apierrors.NewConflict(action.GetResource().GroupResource(), current.Name, errors.New("modified"))
		}
		current.ResourceVersion += "1"
		current.Status.AppliedResources = patch.Status.AppliedResources
		return true, current, s.workClient.Tracker().Update(action.GetResource(), current, "")
	})
	s.dynamicClient.PrependReactor("patch", "*", func(action clienttesting.Action) (bool, runtime.Object, error) {
		patch := action.(clienttesting.PatchAction)
		if errs := s.patchErrs[patch.GetPatchType()]; len(errs) > 0 {
			s.patchErrs[patch.GetPatchType()] = errs[1:]
			return true, nil, errs[0]
		}
		if patch.GetPatchType() == types.MergePatchType {
			if isAdoption(action) {
				s.adoptions++
			}
			return false, nil, nil
		}
		// The fake client can't run apply patches; answer them with the live object.
		live, err := s.dynamicClient.Tracker().Get(patch.GetResource(), patch.GetNamespace(), patch.GetName())
		return true, live, err
	})
	return s
}

// isAdoption reports whether a patch sets the owner annotation of an existing object.
func isAdoption(action clienttesting.Action) bool {
	patch := action.(clienttesting.PatchAction)
	return patch.GetPatchType() == types.MergePatchType && strings.Contains(string(patch.GetPatch()), `"annotations"`)
}

// sync runs one sync. staleApplied is what the informer has for the AppliedManifestWork, the stored one if nil.
func (s *ownerSync) sync(t *testing.T, staleApplied *workapiv1.AppliedManifestWork) error {
	t.Helper()
	if staleApplied == nil {
		staleApplied = s.applied(t)
	}
	informers := workinformers.NewSharedInformerFactory(s.workClient, 0).Work().V1()
	if err := informers.ManifestWorks().Informer().GetStore().Add(s.published(t)); err != nil {
		t.Fatal(err)
	}
	if err := informers.AppliedManifestWorks().Informer().GetStore().Add(staleApplied); err != nil {
		t.Fatal(err)
	}
	s.workClient.ClearActions()
	s.dynamicClient.ClearActions()
	controller := s.toController()
	controller.reconcilers = append(controller.reconcilers, &appliedManifestWorkReconciler{
		spokeDynamicClient: s.dynamicClient,
		rateLimiter:        workqueue.NewTypedItemExponentialFailureRateLimiter[string](0, time.Second),
	})
	controller.manifestWorkLister = informers.ManifestWorks().Lister().ManifestWorks(s.work.Namespace)
	controller.appliedManifestWorkLister = informers.AppliedManifestWorks().Lister()
	return controller.sync(t.Context(), testingcommon.NewFakeSyncContext(t, s.work.Name), s.work.Name)
}

func (s *ownerSync) applied(t *testing.T) *workapiv1.AppliedManifestWork {
	t.Helper()
	obj, err := s.workClient.Tracker().Get(testWorkGVR("appliedmanifestworks"), "", "-"+s.work.Name)
	if err != nil {
		t.Fatal(err)
	}
	return obj.(*workapiv1.AppliedManifestWork).DeepCopy()
}

func (s *ownerSync) published(t *testing.T) *workapiv1.ManifestWork {
	t.Helper()
	obj, err := s.workClient.Tracker().Get(testWorkGVR("manifestworks"), s.work.Namespace, s.work.Name)
	if err != nil {
		t.Fatal(err)
	}
	return obj.(*workapiv1.ManifestWork).DeepCopy()
}

func (s *ownerSync) update(t *testing.T, change func(work *workapiv1.ManifestWork)) {
	t.Helper()
	work := s.published(t)
	change(work)
	if err := s.workClient.Tracker().Update(testWorkGVR("manifestworks"), work, work.Namespace); err != nil {
		t.Fatal(err)
	}
}

func (s *ownerSync) setLive(t *testing.T, live *unstructured.Unstructured) {
	t.Helper()
	gvr := testNamespaceGVR
	if live.GetNamespace() != "" {
		gvr.Resource = "newobjects"
	}
	if err := s.dynamicClient.Tracker().Update(gvr, live, live.GetNamespace()); err != nil {
		t.Fatal(err)
	}
}

// failPatch fails the nth status patch of a work resource, counted from now.
func (s *ownerSync) failPatch(resource string, nth int) {
	count := 0
	s.workClient.PrependReactor("patch", resource, func(clienttesting.Action) (bool, runtime.Object, error) {
		count++
		return count == nth, nil, errors.New("patch failed")
	})
}

func (s *ownerSync) assertTracked(t *testing.T, want ...workapiv1.AppliedManifestResourceMeta) {
	t.Helper()
	if got := s.applied(t).Status.AppliedResources; !equality.Semantic.DeepEqual(got, want) {
		t.Errorf("applied resources = %+v, want %+v", got, want)
	}
}

func (s *ownerSync) assertPublished(t *testing.T, status metav1.ConditionStatus, manifestReasons ...string) {
	t.Helper()
	work := s.published(t)
	if !meta.IsStatusConditionPresentAndEqual(work.Status.Conditions, workapiv1.WorkApplied, status) {
		t.Errorf("Work conditions = %+v, want Applied %s", work.Status.Conditions, status)
	}
	var reasons []string
	for _, manifest := range work.Status.ResourceStatus.Manifests {
		if applied := meta.FindStatusCondition(manifest.Conditions, workapiv1.ManifestApplied); applied != nil {
			reasons = append(reasons, applied.Reason)
		}
	}
	if !slices.Equal(reasons, manifestReasons) {
		t.Errorf("Applied reasons = %v, want %v", reasons, manifestReasons)
	}
}

func (s *ownerSync) assertNotPublished(t *testing.T) {
	t.Helper()
	for _, action := range s.workClient.Actions() {
		if action.GetVerb() == "patch" && action.GetResource().Resource == "manifestworks" {
			t.Errorf("the ManifestWork status was published: %+v", action)
		}
	}
}

func testNamespace(uid, owner string, refs ...metav1.OwnerReference) *unstructured.Unstructured {
	u := testingcommon.NewUnstructured("v1", "Namespace", "", "addon-ns")
	u.SetUID(types.UID(uid))
	if owner != "" {
		u.SetAnnotations(map[string]string{testExpectedOwnerKey: owner})
	}
	u.SetOwnerReferences(refs)
	return u
}

func testWorkReference() metav1.OwnerReference {
	return metav1.OwnerReference{APIVersion: workapiv1.GroupVersion.String(), Kind: "AppliedManifestWork", Name: "-work-0", UID: "amw-uid"}
}

func adoptingOwner() *workapiv1.ExpectedOwner {
	owner := testExpectedOwner.DeepCopy()
	owner.AdoptionPolicy = workapiv1.ExpectedOwnerAdoptionPolicyAdoptIfUnannotated
	return owner
}

func adoptingWork() *workapiv1.ManifestWork {
	config := newManifestConfigOption("", "namespaces", "", "addon-ns", forcedServerSideApply())
	config.ExpectedOwner = adoptingOwner()
	work, _ := spoketesting.NewManifestWork(0, testNamespace("", testExpectedOwner.Value))
	work.Spec.ManifestConfigs = []workapiv1.ManifestConfigOption{config}
	return work
}

func trackedNamespace(uid string, owner *workapiv1.ExpectedOwner) workapiv1.AppliedManifestResourceMeta {
	return workapiv1.AppliedManifestResourceMeta{
		ResourceIdentifier: workapiv1.ResourceIdentifier{Resource: "namespaces", Name: "addon-ns"},
		Version:            "v1", UID: uid, ExpectedOwner: owner,
	}
}

func modified() error {
	return apierrors.NewConflict(testNamespaceGVR.GroupResource(), "addon-ns", errors.New("modified"))
}

// The Work tracks UID A, and the Namespace was replaced by B. B is adopted and then loses its annotation before the
// spec is applied. B must stay tracked, or the next sync adopts it again.
func TestExpectedOwnerTracksReplacementAcrossRetries(t *testing.T) {
	s := newOwnerSync(t, adoptingWork(), []workapiv1.AppliedManifestResourceMeta{trackedNamespace("a", adoptingOwner())},
		testNamespace("b", ""))
	removed := false
	s.dynamicClient.PrependReactor("patch", "namespaces", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if removed || action.(clienttesting.PatchAction).GetPatchType() != types.ApplyPatchType {
			return false, nil, nil
		}
		removed = true
		s.setLive(t, testNamespace("b", ""))
		return true, nil, modified()
	})
	for range 2 {
		if err := s.sync(t, nil); err == nil {
			t.Error("want the ownership conflict")
		}
		s.assertPublished(t, metav1.ConditionFalse, workapiv1.AppliedManifestHostingResourceConflict)
		s.assertTracked(t, trackedNamespace("b", adoptingOwner()))
	}
	if s.adoptions != 1 {
		t.Errorf("adoptions = %d, want 1", s.adoptions)
	}
}

// Without a verified acquisition, the record stays as it was: its UID and its owner.
func TestExpectedOwnerKeepsRecordWithoutAcquisition(t *testing.T) {
	previousOwner := &workapiv1.ExpectedOwner{AnnotationKey: testExpectedOwnerKey, Value: "cluster-b/addon",
		AdoptionPolicy: workapiv1.ExpectedOwnerAdoptionPolicyNone}
	readOnly := &workapiv1.UpdateStrategy{Type: workapiv1.UpdateStrategyTypeReadOnly}
	previous := []workapiv1.AppliedManifestResourceMeta{trackedNamespace("a", previousOwner)}
	cases := []struct {
		name     string
		tracked  []workapiv1.AppliedManifestResourceMeta
		live     *unstructured.Unstructured
		strategy *workapiv1.UpdateStrategy
		patchErr error
		reason   string
	}{
		{name: "copied Work reference on a foreign object", live: testNamespace("b", "cluster-b/addon", testWorkReference()),
			reason: workapiv1.AppliedManifestHostingResourceConflict},
		{name: "copied Work reference on a foreign replacement", tracked: previous,
			live: testNamespace("b", "cluster-b/addon", testWorkReference()), reason: workapiv1.AppliedManifestHostingResourceConflict},
		{name: "rejected adoption", live: testNamespace("b", "", testWorkReference()), patchErr: apierrors.NewTooManyRequests("busy", 0),
			reason: workapiv1.AppliedManifestFailed},
		{name: "rejected adoption of a replacement", tracked: previous, live: testNamespace("b", "", testWorkReference()),
			patchErr: apierrors.NewTooManyRequests("busy", 0), reason: workapiv1.AppliedManifestFailed},
		{name: "changed expected owner", tracked: previous, live: testNamespace("a", "cluster-b/addon", testWorkReference()),
			reason: workapiv1.AppliedManifestHostingResourceConflict},
		{name: "ReadOnly with a changed expected owner", tracked: previous, live: testNamespace("a", "cluster-b/addon"),
			strategy: readOnly, reason: workapiv1.AppliedManifestComplete},
		{name: "ReadOnly with the expected owner, not tracked", live: testNamespace("a", testExpectedOwner.Value),
			strategy: readOnly, reason: workapiv1.AppliedManifestComplete},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			work := adoptingWork()
			if c.strategy != nil {
				work.Spec.ManifestConfigs[0].UpdateStrategy = c.strategy
			}
			s := newOwnerSync(t, work, c.tracked, c.live)
			if c.patchErr != nil {
				s.patchErrs[types.MergePatchType] = []error{c.patchErr}
			}
			_ = s.sync(t, nil) // The error repeats the published condition.
			status := metav1.ConditionFalse
			if c.reason == workapiv1.AppliedManifestComplete {
				status = metav1.ConditionTrue
			}
			s.assertPublished(t, status, c.reason)
			s.assertTracked(t, c.tracked...)
		})
	}
}

// A failed adoption doesn't use up the one adoption per UID when the API server rejected it.
func TestExpectedOwnerAdoptsAfterRejection(t *testing.T) {
	for name, errs := range map[string][]error{
		"every retry conflicts": {modified(), modified(), modified(), modified()},
		"too many requests":     {apierrors.NewTooManyRequests("busy", 0)},
		"webhook unreachable":   {apierrors.NewInternalError(errors.New("failed calling webhook"))},
	} {
		t.Run(name, func(t *testing.T) {
			s := newOwnerSync(t, adoptingWork(), nil, testNamespace("a", "", testWorkReference()))
			s.patchErrs[types.MergePatchType] = errs
			if err := s.sync(t, nil); err == nil {
				t.Fatal("want the adoption error")
			}
			s.assertTracked(t)
			if err := s.sync(t, nil); err != nil {
				t.Fatal(err)
			}
			s.assertPublished(t, metav1.ConditionTrue, workapiv1.AppliedManifestComplete)
			s.assertTracked(t, trackedNamespace("a", adoptingOwner()))
		})
	}
}

// The API server may have stored an adoption with an unknown outcome, so it is not repeated.
func TestExpectedOwnerUnknownAdoptionIsNotRepeated(t *testing.T) {
	s := newOwnerSync(t, adoptingWork(), nil, testNamespace("a", ""))
	s.patchErrs[types.MergePatchType] = []error{apierrors.NewTimeoutError("timeout", 0)}
	for range 2 {
		if err := s.sync(t, nil); err == nil {
			t.Error("want an error")
		}
		s.assertTracked(t, trackedNamespace("a", adoptingOwner()))
	}
	s.assertPublished(t, metav1.ConditionFalse, workapiv1.AppliedManifestHostingResourceConflict)
	if s.adoptions != 0 {
		t.Errorf("adoptions = %d, want none", s.adoptions)
	}
}

// While the gate is off, a ReadOnly manifest is tracked without an owner. That doesn't prevent a later adoption,
// but the UID of a Namespace that the Work applied does.
func TestExpectedOwnerGateTurnedOn(t *testing.T) {
	cases := []struct {
		name          string
		refs          []metav1.OwnerReference
		wantStatus    metav1.ConditionStatus
		wantReason    string
		wantOwner     *workapiv1.ExpectedOwner
		wantAdoptions int
	}{
		{name: "after a ReadOnly probe", wantStatus: metav1.ConditionTrue, wantReason: workapiv1.AppliedManifestComplete,
			wantOwner: adoptingOwner(), wantAdoptions: 1},
		{name: "after the Work applied it", refs: []metav1.OwnerReference{testWorkReference()}, wantStatus: metav1.ConditionFalse,
			wantReason: workapiv1.AppliedManifestHostingResourceConflict},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			work := adoptingWork()
			work.Spec.ManifestConfigs[0].UpdateStrategy = &workapiv1.UpdateStrategy{Type: workapiv1.UpdateStrategyTypeReadOnly}
			s := newOwnerSync(t, work, nil, testNamespace("a", "", c.refs...))
			setExpectedOwnerGate(t, false)
			if err := s.sync(t, nil); err != nil {
				t.Fatal(err)
			}
			s.assertTracked(t, trackedNamespace("a", nil))

			setExpectedOwnerGate(t, true)
			s.update(t, func(work *workapiv1.ManifestWork) {
				work.Spec.ManifestConfigs[0].UpdateStrategy = forcedServerSideApply()
			})
			_ = s.sync(t, nil) // The error repeats the published condition.
			s.assertPublished(t, c.wantStatus, c.wantReason)
			s.assertTracked(t, trackedNamespace("a", c.wantOwner))
			if s.adoptions != c.wantAdoptions {
				t.Errorf("adoptions = %d, want %d", s.adoptions, c.wantAdoptions)
			}
		})
	}
}

// Tracking is saved before the adoption and before success is published, so no failed save leads to a second
// adoption or to a published success without a record.
func TestExpectedOwnerFailedSaves(t *testing.T) {
	cases := []struct {
		name string
		// resource and nth select the failed status patch of the first sync.
		resource string
		nth      int
		// wantAdoptions is the number after the first sync.
		wantAdoptions int
	}{
		{name: "save before the adoption", resource: "appliedmanifestworks", nth: 1},
		{name: "save after the adoption", resource: "appliedmanifestworks", nth: 2, wantAdoptions: 1},
		{name: "ManifestWork status", resource: "manifestworks", nth: 1, wantAdoptions: 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := newOwnerSync(t, adoptingWork(), nil, testNamespace("a", ""))
			s.failPatch(c.resource, c.nth)
			if err := s.sync(t, nil); err == nil {
				t.Fatal("want the patch error, so the sync is retried")
			}
			if c.resource == "appliedmanifestworks" {
				s.assertNotPublished(t)
			}
			if s.adoptions != c.wantAdoptions {
				t.Fatalf("adoptions = %d, want %d", s.adoptions, c.wantAdoptions)
			}
			if err := s.sync(t, nil); err != nil {
				t.Fatal(err)
			}
			s.assertPublished(t, metav1.ConditionTrue, workapiv1.AppliedManifestComplete)
			s.assertTracked(t, trackedNamespace("a", adoptingOwner()))

			s.setLive(t, testNamespace("a", "", testWorkReference()))
			before := s.adoptions
			if err := s.sync(t, nil); err == nil {
				t.Error("want the ownership conflict")
			}
			s.assertPublished(t, metav1.ConditionFalse, workapiv1.AppliedManifestHostingResourceConflict)
			if s.adoptions != before {
				t.Error("the Namespace was adopted again")
			}
		})
	}
}

// The annotation is removed after a failed save. The next sync must not adopt the same UID again.
func TestExpectedOwnerAdoptsOnceAfterFailedSave(t *testing.T) {
	for _, resource := range []string{"appliedmanifestworks", "manifestworks"} {
		t.Run(resource, func(t *testing.T) {
			s := newOwnerSync(t, adoptingWork(), nil, testNamespace("a", ""))
			// Every status patch after the adoption fails in the first sync.
			failing := true
			s.workClient.PrependReactor("patch", resource, func(clienttesting.Action) (bool, runtime.Object, error) {
				return failing && s.adoptions > 0, nil, errors.New("patch failed")
			})
			if err := s.sync(t, nil); err == nil {
				t.Fatal("want the patch error")
			}
			failing = false
			s.setLive(t, testNamespace("a", "", testWorkReference()))
			if err := s.sync(t, nil); err == nil {
				t.Error("want the ownership conflict")
			}
			s.assertPublished(t, metav1.ConditionFalse, workapiv1.AppliedManifestHostingResourceConflict)
			if s.adoptions != 1 {
				t.Errorf("adoptions = %d, want 1", s.adoptions)
			}
		})
	}
}

// After a restart, the informer can still have the AppliedManifestWork from before the adoption.
func TestExpectedOwnerStaleInformer(t *testing.T) {
	s := newOwnerSync(t, adoptingWork(), nil, testNamespace("a", ""))
	stale := s.applied(t)
	if err := s.sync(t, nil); err != nil {
		t.Fatal(err)
	}
	s.setLive(t, testNamespace("a", "", testWorkReference()))
	if err := s.sync(t, stale); err == nil {
		t.Error("want the write conflict of the stale copy")
	}
	// A retry in the same sync would use the same stale copy. The earlier adoption is not undone.
	testingcommon.AssertActions(t, s.workClient.Actions(), "get")
	s.assertNotPublished(t)
	s.assertTracked(t, trackedNamespace("a", adoptingOwner()))
	if s.adoptions != 1 {
		t.Errorf("adoptions = %d, want 1", s.adoptions)
	}
}

// Whatever is applied for a terminating AppliedManifestWork is garbage collected with it.
func TestExpectedOwnerTerminatingAppliedManifestWork(t *testing.T) {
	t.Run("in the informer", func(t *testing.T) {
		config := newManifestConfigOption("", "newobjects", "ns1", "n1", forcedServerSideApply())
		config.ExpectedOwner = testExpectedOwner
		work, _ := spoketesting.NewManifestWork(0, newObjectWithOwner(testExpectedOwner.Value))
		work.Spec.ManifestConfigs = []workapiv1.ManifestConfigOption{config}
		s := newOwnerSync(t, work, nil)
		terminating := s.applied(t)
		terminating.DeletionTimestamp = new(metav1.Now())
		if err := s.sync(t, terminating); err != nil {
			t.Fatal(err)
		}
		testingcommon.AssertNoActions(t, s.dynamicClient.Actions())
		testingcommon.AssertNoActions(t, s.workClient.Actions())

		// The next sync finds an active one.
		if err := s.sync(t, nil); err != nil {
			t.Fatal(err)
		}
		s.assertPublished(t, metav1.ConditionTrue, workapiv1.AppliedManifestComplete)
	})
	t.Run("not yet in the informer", func(t *testing.T) {
		s := newOwnerSync(t, adoptingWork(), nil, testNamespace("a", ""))
		active, terminating := s.applied(t), s.applied(t)
		terminating.DeletionTimestamp = new(metav1.Now())
		if err := s.workClient.Tracker().Update(testWorkGVR("appliedmanifestworks"), terminating, ""); err != nil {
			t.Fatal(err)
		}
		if err := s.sync(t, active); err == nil {
			t.Error("want an error, so the sync is retried")
		}
		s.assertNotPublished(t)
		if s.adoptions != 0 {
			t.Error("the Namespace was adopted for a terminating AppliedManifestWork")
		}
	})
}

// completedManifest is the status of a manifest whose live object completed, with a value read from it.
func completedManifest(ordinal int32, name string) workapiv1.ManifestCondition {
	return workapiv1.ManifestCondition{
		ResourceMeta: workapiv1.ManifestResourceMeta{Ordinal: ordinal, Version: "v1", Kind: "NewObject", Resource: "newobjects",
			Namespace: "ns1", Name: name},
		StatusFeedbacks: workapiv1.StatusFeedbackResult{Values: []workapiv1.FeedbackValue{{Name: "key1"}}},
		Conditions: []metav1.Condition{
			{Type: workapiv1.ManifestApplied, Status: metav1.ConditionTrue, Reason: workapiv1.AppliedManifestComplete},
			{Type: workapiv1.ManifestComplete, Status: metav1.ConditionTrue, Reason: workapiv1.ConditionRuleEvaluated},
		},
	}
}

// A completed manifest is not applied again, but its owner is still checked. The second manifest is incomplete, so the
// Work itself is not complete.
func TestExpectedOwnerCompletedManifest(t *testing.T) {
	object := func(name, owner string) *unstructured.Unstructured {
		u := newObjectWithOwner(owner)
		u.SetName(name)
		u.SetUID(types.UID(name + "-uid"))
		return u
	}
	unannotated := object("n1", "")
	unannotated.SetAnnotations(nil)
	cases := []struct {
		name         string
		live         *unstructured.Unstructured
		gateOff      bool
		wantConflict bool
	}{
		{name: "owned", live: object("n1", testExpectedOwner.Value)},
		{name: "absent"},
		{name: "another owner", live: object("n1", "cluster-b/addon"), wantConflict: true},
		{name: "no owner", live: unannotated, wantConflict: true},
		{name: "another owner with the gate off", live: object("n1", "cluster-b/addon"), gateOff: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			config := newManifestConfigOption("", "newobjects", "ns1", "n1", forcedServerSideApply())
			config.ExpectedOwner = testExpectedOwner
			work, _ := spoketesting.NewManifestWork(0, object("n1", testExpectedOwner.Value), object("n2", ""))
			work.Spec.ManifestConfigs = []workapiv1.ManifestConfigOption{config,
				newManifestConfigOption("", "newobjects", "ns1", "n2", &workapiv1.UpdateStrategy{Type: workapiv1.UpdateStrategyTypeCreateOnly})}
			work.Status.ResourceStatus.Manifests = []workapiv1.ManifestCondition{completedManifest(0, "n1")}
			work.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "ConditionRulesAggregated"}}
			// It has the Work reference already, so CreateOnly doesn't write it.
			incomplete := object("n2", "")
			incomplete.SetOwnerReferences([]metav1.OwnerReference{testWorkReference()})
			live := []runtime.Object{incomplete}
			if c.live != nil {
				live = append(live, c.live)
			}
			s := newOwnerSync(t, work, nil, live...)
			setExpectedOwnerGate(t, !c.gateOff)
			_ = s.sync(t, nil) // The error repeats the published condition.

			for _, action := range s.dynamicClient.Actions() {
				if action.GetVerb() != "get" {
					t.Errorf("unexpected write: %+v", action)
				}
			}
			manifest := s.published(t).Status.ResourceStatus.Manifests[0]
			if ready := meta.FindStatusCondition(s.published(t).Status.Conditions, "Ready"); (ready == nil) != c.wantConflict {
				t.Errorf("Work condition from rules = %+v, want it removed: %v", ready, c.wantConflict)
			}
			if c.wantConflict {
				s.assertPublished(t, metav1.ConditionFalse, workapiv1.AppliedManifestHostingResourceConflict, workapiv1.AppliedManifestComplete)
				if len(manifest.StatusFeedbacks.Values) != 0 || meta.FindStatusCondition(manifest.Conditions, workapiv1.ManifestComplete) != nil {
					t.Errorf("status from an object of another owner was kept: %+v", manifest)
				}
				return
			}
			s.assertPublished(t, metav1.ConditionTrue, workapiv1.AppliedManifestComplete, workapiv1.AppliedManifestComplete)
			if len(manifest.StatusFeedbacks.Values) != 1 || !meta.IsStatusConditionTrue(manifest.Conditions, workapiv1.ManifestComplete) {
				t.Errorf("the status of a completed manifest was cleared: %+v", manifest)
			}
		})
	}
}

// An invalid config fails the whole Work: nothing is applied, and nothing is deleted, including a resource that the
// new spec no longer has.
func TestExpectedOwnerInvalidWorkKeepsDroppedResource(t *testing.T) {
	id := func(name string) workapiv1.ResourceIdentifier {
		return workapiv1.ResourceIdentifier{Resource: "newobjects", Namespace: "ns1", Name: name}
	}
	object := func(name string) *unstructured.Unstructured {
		u := newObjectWithOwner(testExpectedOwner.Value)
		u.SetName(name)
		return u
	}
	other := testExpectedOwner.DeepCopy()
	other.Value = "cluster-b/addon"
	for name, configs := range map[string][]workapiv1.ManifestConfigOption{
		"wildcard": {{ResourceIdentifier: id("b*"), ExpectedOwner: testExpectedOwner}},
		"two owners": {{ResourceIdentifier: id("b"), ExpectedOwner: testExpectedOwner},
			{ResourceIdentifier: id("b"), ExpectedOwner: other}},
		"same owner twice": {{ResourceIdentifier: id("b"), ExpectedOwner: testExpectedOwner},
			{ResourceIdentifier: id("b"), ExpectedOwner: testExpectedOwner}},
	} {
		t.Run(name, func(t *testing.T) {
			work, _ := spoketesting.NewManifestWork(0, object("b"), object("sibling"))
			work.Spec.ManifestConfigs = configs
			dropped := object("a")
			dropped.SetUID("a-uid")
			dropped.SetOwnerReferences([]metav1.OwnerReference{testWorkReference()})
			tracked := workapiv1.AppliedManifestResourceMeta{ResourceIdentifier: id("a"), Version: "v1", UID: "a-uid"}
			s := newOwnerSync(t, work, []workapiv1.AppliedManifestResourceMeta{tracked}, dropped)
			if err := s.sync(t, nil); err == nil {
				t.Error("want the validation error")
			}
			testingcommon.AssertNoActions(t, s.dynamicClient.Actions())
			s.assertPublished(t, metav1.ConditionFalse, workapiv1.AppliedManifestFailed, workapiv1.AppliedManifestFailed)
			s.assertTracked(t, tracked)
		})
	}
}

// A live conflict of one manifest doesn't stop the others.
func TestExpectedOwnerConflictAppliesSiblings(t *testing.T) {
	config := newManifestConfigOption("", "newobjects", "ns1", "n1", forcedServerSideApply())
	config.ExpectedOwner = testExpectedOwner
	sibling := testingcommon.NewUnstructured("v1", "NewObject", "ns1", "sibling")
	work, _ := spoketesting.NewManifestWork(0, newObjectWithOwner(testExpectedOwner.Value), sibling)
	work.Spec.ManifestConfigs = []workapiv1.ManifestConfigOption{config}
	s := newOwnerSync(t, work, nil, newObjectWithOwner("cluster-b/addon"))
	if err := s.sync(t, nil); err == nil {
		t.Error("want the ownership conflict")
	}
	s.assertPublished(t, metav1.ConditionFalse, workapiv1.AppliedManifestHostingResourceConflict, workapiv1.AppliedManifestComplete)
	gvr := schema.GroupVersionResource{Version: "v1", Resource: "newobjects"}
	if _, err := s.dynamicClient.Tracker().Get(gvr, "ns1", "sibling"); err != nil {
		t.Errorf("the sibling was not applied: %v", err)
	}
}

func TestAppliedConditionMessageLimit(t *testing.T) {
	for name, err := range map[string]error{
		"any error": errors.New(strings.Repeat("世", 40000)),
		"owner conflict": &apply.ExpectedOwnerConflictError{AnnotationKey: testExpectedOwnerKey, Expected: "cluster-a/addon",
			Observed: strings.Repeat("\x01", 35000)},
	} {
		t.Run(name, func(t *testing.T) {
			message := buildAppliedStatusCondition(applyResult{Error: err}, 1).Message
			if n := utf8.RuneCountInString(message); n > 32768 || !utf8.ValidString(message) {
				t.Errorf("message has %d characters, valid UTF-8: %v", n, utf8.ValidString(message))
			}
		})
	}
}

// Admission removes the annotation from the adoption. The Work reference must not be stored either: with it, deleting
// the Work would garbage collect a Namespace that the Work never acquired.
func TestExpectedOwnerStrippedAdoptionLeavesNoReference(t *testing.T) {
	s := newOwnerSync(t, adoptingWork(), nil, testNamespace("a", ""))
	s.dynamicClient.PrependReactor("patch", "namespaces", func(action clienttesting.Action) (bool, runtime.Object, error) {
		patch := &metav1.PartialObjectMetadata{}
		if err := json.Unmarshal(action.(clienttesting.PatchAction).GetPatch(), patch); err != nil {
			t.Fatal(err)
		}
		stored := testNamespace("a", "", patch.OwnerReferences...)
		s.setLive(t, stored)
		return true, stored, nil
	})
	if err := s.sync(t, nil); err == nil {
		t.Error("want the ownership conflict")
	}
	s.assertPublished(t, metav1.ConditionFalse, workapiv1.AppliedManifestHostingResourceConflict)
	s.assertTracked(t)
	live, err := s.dynamicClient.Tracker().Get(testNamespaceGVR, "", "addon-ns")
	if err != nil {
		t.Fatal(err)
	}
	if refs := live.(*unstructured.Unstructured).GetOwnerReferences(); len(refs) != 0 {
		t.Errorf("owner references = %+v, want none", refs)
	}
}

// A sibling that was applied next to a failing manifest is recorded, so it is deleted when the next generation drops it.
func TestExpectedOwnerRecordsSiblingOfFailedManifest(t *testing.T) {
	work := adoptingWork()
	sibling := testingcommon.NewUnstructured("v1", "NewObject", "ns1", "sibling")
	siblingWork, _ := spoketesting.NewManifestWork(0, sibling, testingcommon.NewUnstructured("example.com/v1", "Unknown", "ns1", "unknown"))
	work.Spec.Workload.Manifests = append(work.Spec.Workload.Manifests, siblingWork.Spec.Workload.Manifests...)
	s := newOwnerSync(t, work, nil, testNamespace("a", ""))
	// The fake client stores a created object without a UID.
	s.dynamicClient.PrependReactor("create", "newobjects", func(action clienttesting.Action) (bool, runtime.Object, error) {
		action.(clienttesting.CreateAction).GetObject().(*unstructured.Unstructured).SetUID("sibling-uid")
		return false, nil, nil
	})
	siblingRecord := workapiv1.AppliedManifestResourceMeta{Version: "v1", UID: "sibling-uid",
		ResourceIdentifier: workapiv1.ResourceIdentifier{Resource: "newobjects", Namespace: "ns1", Name: "sibling"}}
	for range 2 {
		if err := s.sync(t, nil); err == nil {
			t.Error("want the error of the unknown kind")
		}
		s.assertTracked(t, trackedNamespace("a", adoptingOwner()), siblingRecord)
	}

	s.update(t, func(work *workapiv1.ManifestWork) { work.Spec.Workload.Manifests = work.Spec.Workload.Manifests[:1] })
	_ = s.sync(t, nil) // Requeues until the deletion is confirmed.
	gvr := schema.GroupVersionResource{Version: "v1", Resource: "newobjects"}
	if _, err := s.dynamicClient.Tracker().Get(gvr, "ns1", "sibling"); !apierrors.IsNotFound(err) {
		t.Errorf("the dropped sibling was not deleted: %v", err)
	}
}

// A Work that is complete is not applied. When the status controller takes the completion back because the owner changed,
// the Work is applied again right away, so the conflict becomes visible.
func TestExpectedOwnerRequeuesAfterLostCompletion(t *testing.T) {
	complete := []metav1.Condition{{Type: workapiv1.WorkComplete, Status: metav1.ConditionTrue}}
	cases := []struct {
		name     string
		work     *workapiv1.ManifestWork
		old      []metav1.Condition
		current  []metav1.Condition
		gateOff  bool
		wantSync bool
	}{
		{name: "completion lost", work: adoptingWork(), old: complete, wantSync: true},
		{name: "still complete", work: adoptingWork(), old: complete, current: complete},
		{name: "completed", work: adoptingWork(), current: complete},
		{name: "not complete yet", work: adoptingWork()},
		{name: "completion lost with the gate off", work: adoptingWork(), old: complete, gateOff: true},
		{name: "completion lost without an expectedOwner", work: &workapiv1.ManifestWork{ObjectMeta: metav1.ObjectMeta{Name: "work"}}, old: complete},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			setExpectedOwnerGate(t, !c.gateOff)
			c.work.Finalizers = []string{workapiv1.ManifestWorkFinalizer}
			oldWork, newWork := c.work.DeepCopy(), c.work.DeepCopy()
			oldWork.Status.Conditions, newWork.Status.Conditions = c.old, c.current
			queue := testingcommon.NewFakeSyncContext(t, c.work.Name).Queue()
			onUpdateFunc(queue)(oldWork, newWork)
			if got := queue.Len() == 1; got != c.wantSync {
				t.Errorf("queued = %v, want %v", got, c.wantSync)
			}
		})
	}
}

// The CRD rejects an expectedOwner without a UID, and with it the records of all other resources.
func TestExpectedOwnerRecordNeedsUID(t *testing.T) {
	applied := &workapiv1.AppliedManifestWork{}
	record := newExpectedOwnerRecord(nil, applied, workapiv1.ManifestResourceMeta{Version: "v1", Resource: "namespaces", Name: "addon-ns"},
		adoptingOwner())
	record.Acquire("")
	if len(applied.Status.AppliedResources) != 0 {
		t.Errorf("applied resources = %+v, want none", applied.Status.AppliedResources)
	}
}

// checkedWork declares NewObjects that expect the test owner.
func checkedWork(names ...string) *workapiv1.ManifestWork {
	objects := make([]*unstructured.Unstructured, 0, len(names))
	configs := make([]workapiv1.ManifestConfigOption, 0, len(names))
	for _, name := range names {
		objects = append(objects, checkedObject(name, "", testExpectedOwner.Value))
		config := newManifestConfigOption("", "newobjects", "ns1", name, forcedServerSideApply())
		config.ExpectedOwner = testExpectedOwner
		configs = append(configs, config)
	}
	work, _ := spoketesting.NewManifestWork(0, objects...)
	work.Spec.ManifestConfigs = configs
	return work
}

func checkedObject(name, uid, owner string, refs ...metav1.OwnerReference) *unstructured.Unstructured {
	u := newObjectWithOwner(owner)
	u.SetName(name)
	u.SetUID(types.UID(uid))
	u.SetOwnerReferences(refs)
	return u
}

func trackedObject(name, uid string, owner *workapiv1.ExpectedOwner) workapiv1.AppliedManifestResourceMeta {
	if owner != nil {
		owner = owner.DeepCopy()
		owner.AdoptionPolicy = workapiv1.ExpectedOwnerAdoptionPolicyNone
	}
	return workapiv1.AppliedManifestResourceMeta{Version: "v1", UID: uid, ExpectedOwner: owner,
		ResourceIdentifier: workapiv1.ResourceIdentifier{Resource: "newobjects", Namespace: "ns1", Name: name}}
}

// loseCreateResponse stores the next created NewObject, but the agent gets an error.
func (s *ownerSync) loseCreateResponse(t *testing.T, uid string) {
	lost := false
	s.dynamicClient.PrependReactor("create", "newobjects", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if lost {
			return false, nil, nil
		}
		lost = true
		created := action.(clienttesting.CreateAction).GetObject().(*unstructured.Unstructured).DeepCopy()
		created.SetUID(types.UID(uid))
		if err := s.dynamicClient.Tracker().Create(action.GetResource(), created, created.GetNamespace()); err != nil {
			t.Fatal(err)
		}
		return true, nil, errors.New("connection reset by peer")
	})
}

// With a mistake in the resourceIdentifier the manifest would overwrite the resource of another owner.
func TestExpectedOwnerMissesItsManifest(t *testing.T) {
	work := checkedWork("n1")
	work.Spec.ManifestConfigs[0].ResourceIdentifier.Namespace = ""
	dropped := trackedObject("dropped", "dropped-uid", nil)
	s := newOwnerSync(t, work, []workapiv1.AppliedManifestResourceMeta{dropped}, checkedObject("n1", "a", "cluster-b/addon"))
	if err := s.sync(t, nil); err == nil {
		t.Error("want the validation error")
	}
	testingcommon.AssertNoActions(t, s.dynamicClient.Actions())
	s.assertPublished(t, metav1.ConditionFalse, workapiv1.AppliedManifestFailed)
	s.assertTracked(t, dropped)
}

// A resource that was created is tracked although the response was lost, so it is deleted when the next generation
// drops it before a retry.
func TestExpectedOwnerTracksLostCreate(t *testing.T) {
	s := newOwnerSync(t, checkedWork("n1", "n2"), nil, checkedObject("n2", "b", testExpectedOwner.Value))
	s.loseCreateResponse(t, "a")
	if err := s.sync(t, nil); err == nil {
		t.Error("want the create error")
	}
	s.assertTracked(t, trackedObject("n1", "a", testExpectedOwner), trackedObject("n2", "b", testExpectedOwner))

	next := checkedWork("n2")
	s.update(t, func(work *workapiv1.ManifestWork) { work.Spec = next.Spec })
	_ = s.sync(t, nil) // The deletion is confirmed by a later sync.
	if _, err := s.dynamicClient.Tracker().Get(schema.GroupVersionResource{Version: "v1", Resource: "newobjects"}, "ns1", "n1"); err == nil {
		t.Error("the created resource was not deleted")
	}
}

// The save after a create failed, and now every write to the resource fails, starting with the one in prepare.
func TestExpectedOwnerTracksCreateAfterFailedSave(t *testing.T) {
	created := checkedObject("n1", "a", testExpectedOwner.Value, testWorkReference())
	created.SetManagedFields([]metav1.ManagedFieldsEntry{{
		Manager:   "work-agent-create-" + helper.ExpectedOwnerHash(*testExpectedOwner, workapiv1.DefaultFieldManager),
		Operation: metav1.ManagedFieldsOperationUpdate, APIVersion: "v1", FieldsType: "FieldsV1",
		FieldsV1: metav1.NewFieldsV1(`{"f:spec":{"f:key1":{}}}`)}})
	s := newOwnerSync(t, checkedWork("n1"), nil, created)
	s.dynamicClient.PrependReactor("patch", "newobjects", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("denied by a webhook")
	})
	if err := s.sync(t, nil); err == nil {
		t.Error("want the write error")
	}
	testingcommon.AssertActions(t, s.dynamicClient.Actions(), "get", "patch")
	s.assertTracked(t, trackedObject("n1", "a", testExpectedOwner))
}

// A completed manifest is not applied again, so this check is the last chance to track its resource.
func TestExpectedOwnerTracksCompletedManifest(t *testing.T) {
	cases := []struct {
		name    string
		tracked []workapiv1.AppliedManifestResourceMeta
		refs    []metav1.OwnerReference
		want    []workapiv1.AppliedManifestResourceMeta
	}{
		{name: "completed before it was tracked", refs: []metav1.OwnerReference{testWorkReference()},
			want: []workapiv1.AppliedManifestResourceMeta{trackedObject("n1", "a", testExpectedOwner)}},
		{name: "tracked before it had an expectedOwner", tracked: []workapiv1.AppliedManifestResourceMeta{trackedObject("n1", "a", nil)},
			want: []workapiv1.AppliedManifestResourceMeta{trackedObject("n1", "a", testExpectedOwner)}},
		{name: "never applied by this Work"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			work := checkedWork("n1")
			work.Status.ResourceStatus.Manifests = []workapiv1.ManifestCondition{completedManifest(0, "n1")}
			s := newOwnerSync(t, work, c.tracked, checkedObject("n1", "a", testExpectedOwner.Value, c.refs...))
			if err := s.sync(t, nil); err != nil {
				t.Fatal(err)
			}
			s.assertPublished(t, metav1.ConditionTrue, workapiv1.AppliedManifestComplete)
			s.assertTracked(t, c.want...)
		})
	}
}

// When no adoption was sent or stored, a failed write of its record must not block the adoption for good.
func TestExpectedOwnerAdoptsAfterFailedRecord(t *testing.T) {
	t.Run("response of the save is lost", func(t *testing.T) {
		s := newOwnerSync(t, adoptingWork(), nil, testNamespace("a", ""))
		lost := false
		s.workClient.PrependReactor("patch", "appliedmanifestworks", func(action clienttesting.Action) (bool, runtime.Object, error) {
			if lost {
				return false, nil, nil
			}
			lost = true
			stored := s.applied(t)
			stored.ResourceVersion += "1"
			stored.Status.AppliedResources = []workapiv1.AppliedManifestResourceMeta{trackedNamespace("a", adoptingOwner())}
			if err := s.workClient.Tracker().Update(action.GetResource(), stored, ""); err != nil {
				t.Fatal(err)
			}
			return true, nil, errors.New("connection reset by peer")
		})
		if err := s.sync(t, nil); err == nil {
			t.Fatal("want the save error")
		}
		s.assertTracked(t)
		if err := s.sync(t, nil); err != nil {
			t.Fatal(err)
		}
		if s.adoptions != 1 {
			t.Errorf("adoptions = %d, want 1", s.adoptions)
		}
	})
	t.Run("undo fails once", func(t *testing.T) {
		s := newOwnerSync(t, adoptingWork(), nil, testNamespace("a", ""))
		s.patchErrs[types.MergePatchType] = []error{apierrors.NewTooManyRequests("busy", 0)}
		s.failPatch("appliedmanifestworks", 2)
		if err := s.sync(t, nil); err == nil {
			t.Fatal("want the adoption error")
		}
		s.assertTracked(t)
		if err := s.sync(t, nil); err != nil {
			t.Fatal(err)
		}
		if s.adoptions != 1 {
			t.Errorf("adoptions = %d, want 1", s.adoptions)
		}
	})
}

// The status controller can see a changed owner before the next apply. The Work is applied right away then, but not
// for what only the apply changed.
func TestExpectedOwnerRequeuesAfterOwnerChange(t *testing.T) {
	manifest := func(reason string, unverified bool) workapiv1.ManifestCondition {
		m := completedManifest(0, "n1")
		meta.SetStatusCondition(&m.Conditions, metav1.Condition{Type: workapiv1.ManifestApplied, Status: metav1.ConditionFalse, Reason: reason})
		if unverified {
			meta.SetStatusCondition(&m.Conditions, conditions.UnverifiedAvailable())
		}
		return m
	}
	applied, conflict := workapiv1.AppliedManifestComplete, workapiv1.AppliedManifestHostingResourceConflict
	clearedByApply := manifest(conflict, false)
	conditions.ClearUnverifiedStatus(&clearedByApply)
	cases := []struct {
		name         string
		old, current workapiv1.ManifestCondition
		wantSync     bool
	}{
		{name: "taken over", old: manifest(applied, false), current: manifest(applied, true), wantSync: true},
		{name: "still taken over", old: manifest(applied, true), current: manifest(applied, true)},
		{name: "conflict reported by the apply", old: manifest(applied, true), current: manifest(conflict, true)},
		{name: "conflict found by the apply", old: manifest(applied, false), current: clearedByApply},
		{name: "conflict that a stale watch doesn't show", old: clearedByApply, current: manifest(conflict, false)},
		{name: "owner restored or object deleted", old: manifest(conflict, true), current: manifest(conflict, false), wantSync: true},
		{name: "owner restored after another error", old: manifest(workapiv1.AppliedManifestFailed, true),
			current: manifest(workapiv1.AppliedManifestFailed, false), wantSync: true},
		{name: "applied after the owner was restored", old: manifest(conflict, false), current: manifest(applied, false)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			setExpectedOwnerGate(t, true)
			oldWork := checkedWork("n1")
			oldWork.Finalizers = []string{workapiv1.ManifestWorkFinalizer}
			newWork := oldWork.DeepCopy()
			oldWork.Status.ResourceStatus.Manifests = []workapiv1.ManifestCondition{c.old}
			newWork.Status.ResourceStatus.Manifests = []workapiv1.ManifestCondition{c.current}
			queue := testingcommon.NewFakeSyncContext(t, oldWork.Name).Queue()
			onUpdateFunc(queue)(oldWork, newWork)
			if got := queue.Len() == 1; got != c.wantSync {
				t.Errorf("queued = %v, want %v", got, c.wantSync)
			}
		})
	}
}
