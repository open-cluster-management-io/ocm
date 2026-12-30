package statuscontroller_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	jsonpatch "github.com/evanphx/json-patch"
	fakeapiextensions "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/watch"
	fakedynamic "k8s.io/client-go/dynamic/fake"
	fakekube "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	fakeworkclient "open-cluster-management.io/api/client/work/clientset/versioned/fake"
	workinformers "open-cluster-management.io/api/client/work/informers/externalversions"
	ocmfeature "open-cluster-management.io/api/feature"
	workapiv1 "open-cluster-management.io/api/work/v1"

	"open-cluster-management.io/ocm/pkg/features"
	"open-cluster-management.io/ocm/pkg/work/spoke/conditions"
	"open-cluster-management.io/ocm/pkg/work/spoke/controllers/manifestcontroller"
	"open-cluster-management.io/ocm/pkg/work/spoke/controllers/statuscontroller"
	"open-cluster-management.io/ocm/pkg/work/spoke/objectreader"
)

const (
	ownerKey = "example.com/owner"
	ourOwner = "cluster-a/addon"
	// quietPeriod is long enough for a loop between the controllers to show, and for a few retries.
	quietPeriod = time.Second
)

var configMapGVR = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}

type allowAll struct{}

func (allowAll) Validate(context.Context, *workapiv1.ManifestWorkExecutor, schema.GroupVersionResource, string, string, bool,
	*unstructured.Unstructured) error {
	return nil
}

func ownedConfigMap(owner, uid string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "data": map[string]any{"key": "value"}}}
	u.SetNamespace("ns1")
	u.SetName("n1")
	u.SetUID(types.UID(uid))
	u.SetAnnotations(map[string]string{ownerKey: owner})
	return u
}

// agent runs the apply and the status controller against the same fake API servers. Status patches need the current
// resourceVersion, so the controllers can't overwrite each other's results.
type agent struct {
	workClient    *fakeworkclient.Clientset
	dynamicClient *fakedynamic.FakeDynamicClient
	hubWrites     atomic.Int64
	// readErr fails the live reads of the apply controller.
	readErr atomic.Bool
	// listed is set when the watch cache of the object is filled.
	listed atomic.Bool
}

func startAgent(t *testing.T, liveOwner string, brokenWatch bool) *agent {
	t.Helper()
	utilruntime.Must(features.SpokeMutableFeatureGate.Add(ocmfeature.DefaultSpokeWorkFeatureGates))
	setGate := func(enabled bool) {
		utilruntime.Must(features.SpokeMutableFeatureGate.Set(fmt.Sprintf("%s=%t", ocmfeature.ManifestWorkExpectedOwner, enabled)))
	}
	setGate(true)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{}, 2)
	t.Cleanup(func() {
		cancel()
		<-done
		<-done
		setGate(false)
	})

	raw, err := ownedConfigMap(ourOwner, "").MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	work := &workapiv1.ManifestWork{ObjectMeta: metav1.ObjectMeta{Name: "work", Namespace: "cluster", Generation: 1, ResourceVersion: "1",
		Finalizers: []string{workapiv1.ManifestWorkFinalizer}}}
	work.Spec.Workload.Manifests = []workapiv1.Manifest{{RawExtension: runtime.RawExtension{Raw: raw}}}
	work.Spec.ManifestConfigs = []workapiv1.ManifestConfigOption{{
		ResourceIdentifier: workapiv1.ResourceIdentifier{Resource: "configmaps", Namespace: "ns1", Name: "n1"},
		FeedbackScrapeType: workapiv1.FeedbackWatchType,
		FeedbackRules: []workapiv1.FeedbackRule{{Type: workapiv1.JSONPathsType,
			JsonPaths: []workapiv1.JsonPath{{Name: "key", Path: ".data.key"}}}},
		UpdateStrategy: &workapiv1.UpdateStrategy{Type: workapiv1.UpdateStrategyTypeServerSideApply,
			ServerSideApply: &workapiv1.ServerSideApplyConfig{Force: true}},
		ExpectedOwner: &workapiv1.ExpectedOwner{AnnotationKey: ownerKey, Value: ourOwner},
	}}
	a := &agent{
		workClient: fakeworkclient.NewSimpleClientset(work),
		dynamicClient: fakedynamic.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
			map[schema.GroupVersionResource]string{configMapGVR: "ConfigMapList"}, ownedConfigMap(liveOwner, "a")),
	}
	a.workClient.PrependReactor("create", "appliedmanifestworks", func(action clienttesting.Action) (bool, runtime.Object, error) {
		applied := action.(clienttesting.CreateAction).GetObject().(*workapiv1.AppliedManifestWork)
		applied.UID, applied.ResourceVersion = "amw-uid", "1"
		return false, nil, nil
	})
	a.workClient.PrependReactor("patch", "appliedmanifestworks", func(action clienttesting.Action) (bool, runtime.Object, error) {
		return patchCurrent(a.workClient.Tracker(), action, &workapiv1.AppliedManifestWork{})
	})
	a.workClient.PrependReactor("patch", "manifestworks", func(action clienttesting.Action) (bool, runtime.Object, error) {
		a.hubWrites.Add(1)
		return patchCurrent(a.workClient.Tracker(), action, &workapiv1.ManifestWork{})
	})
	a.dynamicClient.PrependReactor("get", "configmaps", func(clienttesting.Action) (bool, runtime.Object, error) {
		return a.readErr.Load(), nil, apierrors.NewInternalError(errors.New("read failed"))
	})
	a.dynamicClient.PrependReactor("patch", "configmaps", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if action.(clienttesting.PatchAction).GetPatchType() == types.ApplyPatchType {
			// The fake client can't run apply patches; answer them with the live object.
			live, err := a.dynamicClient.Tracker().Get(configMapGVR, "ns1", "n1")
			return true, live, err
		}
		return false, nil, nil
	})
	a.dynamicClient.PrependReactor("list", "configmaps", func(clienttesting.Action) (bool, runtime.Object, error) {
		a.listed.Store(true)
		return false, nil, nil
	})
	if brokenWatch {
		a.dynamicClient.PrependWatchReactor("configmaps", func(clienttesting.Action) (bool, watch.Interface, error) {
			return true, watch.NewFake(), nil
		})
	}

	informers := workinformers.NewSharedInformerFactory(a.workClient, 0)
	works, appliedWorks := informers.Work().V1().ManifestWorks(), informers.Work().V1().AppliedManifestWorks()
	reader, err := objectreader.NewOptions().NewObjectReader(a.dynamicClient, works)
	if err != nil {
		t.Fatal(err)
	}
	conditionReader, err := conditions.NewConditionReader()
	if err != nil {
		t.Fatal(err)
	}
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}, meta.RESTScopeNamespace)
	workClient := a.workClient.WorkV1().ManifestWorks("cluster")
	applyController := manifestcontroller.NewManifestWorkController(a.dynamicClient, fakekube.NewSimpleClientset(),
		fakeapiextensions.NewSimpleClientset(), workClient, works, works.Lister().ManifestWorks("cluster"),
		a.workClient.WorkV1().AppliedManifestWorks(), appliedWorks, reader, "hub", "agent", "cluster", mapper, allowAll{})
	statusController := statuscontroller.NewAvailableStatusController(workClient, works, works.Lister().ManifestWorks("cluster"),
		conditionReader, reader, 1024, 100*time.Millisecond)
	informers.Start(ctx.Done())
	informers.WaitForCacheSync(ctx.Done())
	go func() { applyController.Run(ctx, 1); done <- struct{}{} }()
	go func() { statusController.Run(ctx, 1); done <- struct{}{} }()
	return a
}

// patchCurrent applies a merge patch, and rejects it if it was made for another resourceVersion.
func patchCurrent(tracker clienttesting.ObjectTracker, action clienttesting.Action, patched metav1.Object) (bool, runtime.Object, error) {
	patch := action.(clienttesting.PatchAction)
	current, err := tracker.Get(action.GetResource(), action.GetNamespace(), patch.GetName())
	if err != nil {
		return true, nil, err
	}
	sent := &metav1.PartialObjectMetadata{}
	if err := json.Unmarshal(patch.GetPatch(), sent); err != nil {
		return true, nil, err
	}
	version := current.(metav1.Object).GetResourceVersion()
	if sent.ResourceVersion != "" && sent.ResourceVersion != version {
		return true, nil, apierrors.NewConflict(action.GetResource().GroupResource(), patch.GetName(), errors.New("modified"))
	}
	data, err := json.Marshal(current)
	if err != nil {
		return true, nil, err
	}
	if data, err = jsonpatch.MergePatch(data, patch.GetPatch()); err != nil {
		return true, nil, err
	}
	if err := json.Unmarshal(data, patched); err != nil {
		return true, nil, err
	}
	next, err := strconv.Atoi(version)
	if err != nil {
		return true, nil, err
	}
	patched.SetResourceVersion(strconv.Itoa(next + 1))
	object := patched.(runtime.Object)
	return true, object, tracker.Update(action.GetResource(), object, action.GetNamespace())
}

func (a *agent) work(t *testing.T) *workapiv1.ManifestWork {
	t.Helper()
	work, err := a.workClient.WorkV1().ManifestWorks("cluster").Get(context.Background(), "work", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return work
}

// change updates the Work like the hub, with a merge patch, so it doesn't race with the status patches.
func (a *agent) change(t *testing.T, patch string) {
	t.Helper()
	if _, err := a.workClient.WorkV1().ManifestWorks("cluster").Patch(context.Background(), "work", types.MergePatchType,
		[]byte(patch), metav1.PatchOptions{}); err != nil {
		t.Fatal(err)
	}
}

func (a *agent) setLive(t *testing.T, live *unstructured.Unstructured) {
	t.Helper()
	if err := a.dynamicClient.Tracker().Update(configMapGVR, live, "ns1"); err != nil {
		t.Fatal(err)
	}
}

func (a *agent) eventually(t *testing.T, what string, check func(work *workapiv1.ManifestWork) bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !check(a.work(t)) {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not reached, the status is %+v", what, a.work(t).Status)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func conflictReported(work *workapiv1.ManifestWork) bool {
	manifests := work.Status.ResourceStatus.Manifests
	return len(manifests) == 1 && conditions.HasOwnerConflict(manifests[0])
}

func hasFeedback(work *workapiv1.ManifestWork) bool {
	manifests := work.Status.ResourceStatus.Manifests
	return len(manifests) == 1 && len(manifests[0].StatusFeedbacks.Values) == 1
}

// The apply controller reads the live object and the status controller a watch cache. When these differ, the
// controllers must not trigger each other forever.
func TestExpectedOwnerControllersSettle(t *testing.T) {
	const otherOwner = "cluster-b/addon"
	cases := []struct {
		name, before, after string
		brokenWatch         bool
	}{
		{name: "taken over", before: ourOwner, after: otherOwner},
		{name: "taken over, watch without events", before: ourOwner, after: otherOwner, brokenWatch: true},
		{name: "restored", before: otherOwner, after: ourOwner},
		{name: "restored, watch without events", before: otherOwner, after: ourOwner, brokenWatch: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := startAgent(t, c.before, c.brokenWatch)
			a.eventually(t, "status before the change", func(work *workapiv1.ManifestWork) bool {
				return a.listed.Load() && (hasFeedback(work) || conflictReported(work))
			})
			time.Sleep(quietPeriod / 4) // The listed object is in the cache.
			a.setLive(t, ownedConfigMap(c.after, "a"))
			// A changed label starts an apply, like the resync.
			a.change(t, `{"metadata":{"labels":{"key":"value"}}}`)
			time.Sleep(quietPeriod)
			before := a.hubWrites.Load()
			time.Sleep(quietPeriod)
			if writes := a.hubWrites.Load() - before; writes > 2 {
				t.Errorf("%d hub writes in %s without a change", writes, quietPeriod)
			}
			if c.after == otherOwner {
				a.eventually(t, "conflict", func(work *workapiv1.ManifestWork) bool { return conflictReported(work) && !hasFeedback(work) })
			} else if !c.brokenWatch {
				a.eventually(t, "applied again", func(work *workapiv1.ManifestWork) bool { return !conflictReported(work) && hasFeedback(work) })
			}
		})
	}
}

// Every status that the agent publishes on the way from a conflict to the next successful apply must be true: the Work
// never completes while its last apply failed.
func TestExpectedOwnerControllersCompleteOnlyAfterApply(t *testing.T) {
	const rule = `"conditionRules":[{"type":"CEL","condition":"Complete","celExpressions":["object.data.key == 'value'"]}]`
	const id, noNamespace = `"resourceIdentifier":{"resource":"configmaps","namespace":"ns1","name":"n1"}`, `"resourceIdentifier":{"resource":"configmaps","name":"n1"}`
	const ssa = `"updateStrategy":{"type":"ServerSideApply","serverSideApply":{"force":true}}`
	const owner = `"expectedOwner":{"annotationKey":"example.com/owner","value":"cluster-a/addon"}`
	spec := func(generation int, configs string) string {
		return fmt.Sprintf(`{"metadata":{"generation":%d},"spec":{"manifestConfigs":[%s]}}`, generation, configs)
	}
	appliedGeneration := func(work *workapiv1.ManifestWork) int64 {
		if c := meta.FindStatusCondition(work.Status.Conditions, workapiv1.WorkApplied); c != nil {
			return c.ObservedGeneration
		}
		return 0
	}
	a := startAgent(t, ourOwner, false)
	watcher, err := a.workClient.WorkV1().ManifestWorks("cluster").Watch(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	checked := make(chan struct{})
	go func() {
		defer close(checked)
		for event := range watcher.ResultChan() {
			work := event.Object.(*workapiv1.ManifestWork)
			if meta.IsStatusConditionTrue(work.Status.Conditions, workapiv1.WorkComplete) &&
				(!meta.IsStatusConditionTrue(work.Status.Conditions, workapiv1.WorkApplied) || appliedGeneration(work) != work.Generation) {
				t.Errorf("published Complete without an apply of generation %d: %+v", work.Generation, work.Status.Conditions)
			}
		}
	}()
	defer func() { watcher.Stop(); <-checked }()

	a.eventually(t, "applied", hasFeedback)
	a.setLive(t, ownedConfigMap("cluster-b/addon", "a"))
	a.eventually(t, "taken over", conflictReported)

	a.change(t, spec(2, `{`+id+`,`+rule+`,`+ssa+`},{`+noNamespace+`,`+owner+`}`))
	a.eventually(t, "wrong namespace rejected", func(work *workapiv1.ManifestWork) bool {
		return appliedGeneration(work) == 2 && meta.IsStatusConditionFalse(work.Status.Conditions, workapiv1.WorkApplied)
	})
	time.Sleep(quietPeriod / 2)

	a.readErr.Store(true)
	a.change(t, spec(3, `{`+id+`,`+rule+`,`+ssa+`,`+owner+`}`))
	a.eventually(t, "read failed", func(work *workapiv1.ManifestWork) bool { return appliedGeneration(work) == 3 })
	a.setLive(t, ownedConfigMap(ourOwner, "a"))
	time.Sleep(quietPeriod / 2)
	a.readErr.Store(false)
	a.eventually(t, "completed", func(work *workapiv1.ManifestWork) bool {
		return meta.IsStatusConditionTrue(work.Status.Conditions, workapiv1.WorkComplete)
	})
}
