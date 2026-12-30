package statuscontroller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"testing"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	fakedynamic "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/util/workqueue"

	fakeworkclient "open-cluster-management.io/api/client/work/clientset/versioned/fake"
	workinformers "open-cluster-management.io/api/client/work/informers/externalversions"
	ocmfeature "open-cluster-management.io/api/feature"
	workapiv1 "open-cluster-management.io/api/work/v1"
	"open-cluster-management.io/sdk-go/pkg/patcher"

	testingcommon "open-cluster-management.io/ocm/pkg/common/testing"
	"open-cluster-management.io/ocm/pkg/features"
	"open-cluster-management.io/ocm/pkg/work/spoke/conditions"
	"open-cluster-management.io/ocm/pkg/work/spoke/objectreader"
	"open-cluster-management.io/ocm/pkg/work/spoke/spoketesting"
	"open-cluster-management.io/ocm/pkg/work/spoke/statusfeedback"
)

const testOwnerKey = "example.com/owner"

var testObjectGVR = schema.GroupVersionResource{Version: "v1", Resource: "newobjects"}

func setExpectedOwnerGate(t *testing.T, enabled bool) {
	t.Helper()
	utilruntime.Must(features.SpokeMutableFeatureGate.Add(ocmfeature.DefaultSpokeWorkFeatureGates))
	set := func(enabled bool) {
		if err := features.SpokeMutableFeatureGate.Set(fmt.Sprintf("%s=%t", ocmfeature.ManifestWorkExpectedOwner, enabled)); err != nil {
			t.Fatal(err)
		}
	}
	set(enabled)
	t.Cleanup(func() { set(false) })
}

func ownedObject(name, owner string) *unstructured.Unstructured {
	u := testingcommon.NewUnstructuredWithContent("v1", "NewObject", "ns1", name, map[string]any{"data": map[string]any{"key": "value"}})
	if owner != "" {
		u.SetAnnotations(map[string]string{testOwnerKey: owner})
	}
	return u
}

// statusConfig reads a value and sets every given condition to True from the live object.
func statusConfig(name string, owner *workapiv1.ExpectedOwner, conditionTypes ...string) workapiv1.ManifestConfigOption {
	config := workapiv1.ManifestConfigOption{
		ResourceIdentifier: workapiv1.ResourceIdentifier{Resource: "newobjects", Namespace: "ns1", Name: name},
		FeedbackRules: []workapiv1.FeedbackRule{{Type: workapiv1.JSONPathsType,
			JsonPaths: []workapiv1.JsonPath{{Name: "key", Path: ".data.key"}}}},
		ExpectedOwner: owner,
	}
	for _, conditionType := range conditionTypes {
		config.ConditionRules = append(config.ConditionRules, workapiv1.ConditionRule{Type: workapiv1.CelConditionExpressionsType,
			Condition: conditionType, CelExpressions: []string{"object.data.key == 'value'"}})
	}
	return config
}

type statusSync struct {
	*AvailableStatusController
	workClient    *fakeworkclient.Clientset
	dynamicClient *fakedynamic.FakeDynamicClient
	work          *workapiv1.ManifestWork
}

func newStatusSync(t *testing.T, configs []workapiv1.ManifestConfigOption, manifests []workapiv1.ManifestCondition,
	workConditions []metav1.Condition, live ...runtime.Object) *statusSync {
	t.Helper()
	work, _ := spoketesting.NewManifestWork(0)
	work.Generation = 1
	work.Finalizers = []string{workapiv1.ManifestWorkFinalizer}
	work.Spec.ManifestConfigs = configs
	work.Status = workapiv1.ManifestWorkStatus{Conditions: workConditions,
		ResourceStatus: workapiv1.ManifestResourceStatus{Manifests: manifests}}
	workClient := fakeworkclient.NewSimpleClientset(work)
	dynamicClient := fakedynamic.NewSimpleDynamicClient(runtime.NewScheme(), live...)
	conditionReader, err := conditions.NewConditionReader()
	if err != nil {
		t.Fatal(err)
	}
	reader, err := objectreader.NewOptions().NewObjectReader(dynamicClient,
		workinformers.NewSharedInformerFactory(workClient, 0).Work().V1().ManifestWorks())
	if err != nil {
		t.Fatal(err)
	}
	return &statusSync{workClient: workClient, dynamicClient: dynamicClient, work: work,
		AvailableStatusController: &AvailableStatusController{
			statusReader:    statusfeedback.NewStatusReader(),
			conditionReader: conditionReader,
			objectReader:    reader,
			patcher: patcher.NewPatcher[
				*workapiv1.ManifestWork, workapiv1.ManifestWorkSpec, workapiv1.ManifestWorkStatus](
				workClient.WorkV1().ManifestWorks(work.Namespace)),
		}}
}

func (s *statusSync) run(t *testing.T) {
	t.Helper()
	if err := s.syncManifestWork(t.Context(), testingcommon.NewFakeSyncContext(t, s.work.Name), s.work); err != nil {
		t.Fatal(err)
	}
	work, err := s.workClient.WorkV1().ManifestWorks(s.work.Namespace).Get(t.Context(), s.work.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	s.work = work
}

// assertStatus checks the values and the given rule condition of the manifest at the index.
func (s *statusSync) assertStatus(t *testing.T, index int, conditionType string, want bool) {
	t.Helper()
	manifest := s.work.Status.ResourceStatus.Manifests[index]
	if got := len(manifest.StatusFeedbacks.Values) > 0; got != want {
		t.Errorf("feedback values = %+v, want any: %v", manifest.StatusFeedbacks.Values, want)
	}
	if got := meta.IsStatusConditionTrue(manifest.Conditions, conditions.StatusFeedbackSynced); got != want {
		t.Errorf("conditions = %+v, want %s %v", manifest.Conditions, conditions.StatusFeedbackSynced, want)
	}
	if got := meta.FindStatusCondition(manifest.Conditions, conditionType) != nil; got != want {
		t.Errorf("conditions = %+v, want %s present: %v", manifest.Conditions, conditionType, want)
	}
}

func applied(status metav1.ConditionStatus, reason string) metav1.Condition {
	return metav1.Condition{Type: workapiv1.ManifestApplied, Status: status, Reason: reason, ObservedGeneration: 1}
}

// The status of a live object is reported only while it has the expected owner.
func TestExpectedOwnerStatus(t *testing.T) {
	expected := &workapiv1.ExpectedOwner{AnnotationKey: testOwnerKey, Value: "cluster-a/addon"}
	readOnly := statusConfig("n1", expected, workapiv1.ManifestComplete)
	readOnly.UpdateStrategy = &workapiv1.UpdateStrategy{Type: workapiv1.UpdateStrategyTypeReadOnly}
	complete := statusConfig("n1", expected, workapiv1.ManifestComplete)
	invalid := []workapiv1.ManifestConfigOption{statusConfig("n1", nil, workapiv1.ManifestComplete), statusConfig("other-*", expected)}
	cases := []struct {
		name    string
		configs []workapiv1.ManifestConfigOption
		owner   string
		gateOff bool
		want    bool
		// wantConflict is false for what the apply controller doesn't check or rejects for another reason.
		wantConflict bool
	}{
		{name: "expected owner", configs: []workapiv1.ManifestConfigOption{complete}, owner: "cluster-a/addon", want: true},
		{name: "another owner", configs: []workapiv1.ManifestConfigOption{complete}, owner: "cluster-b/addon", wantConflict: true},
		{name: "no owner", configs: []workapiv1.ManifestConfigOption{complete}, wantConflict: true},
		{name: "another owner with the gate off", configs: []workapiv1.ManifestConfigOption{complete}, owner: "cluster-b/addon",
			gateOff: true, want: true},
		{name: "ReadOnly with the expected owner", configs: []workapiv1.ManifestConfigOption{readOnly}, owner: "cluster-a/addon", want: true},
		{name: "ReadOnly with another owner", configs: []workapiv1.ManifestConfigOption{readOnly}, owner: "cluster-b/addon"},
		{name: "invalid config of another resource", configs: invalid, owner: "cluster-a/addon"},
		{name: "another owner and an invalid config", configs: append(invalid[1:], complete), owner: "cluster-b/addon"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			setExpectedOwnerGate(t, !c.gateOff)
			s := newStatusSync(t, c.configs, []workapiv1.ManifestCondition{newManifest("", "v1", "newobjects", "ns1", "n1",
				applied(metav1.ConditionTrue, workapiv1.AppliedManifestComplete))},
				[]metav1.Condition{applied(metav1.ConditionTrue, "AppliedManifestWorkComplete")}, ownedObject("n1", c.owner))
			s.run(t)
			s.assertStatus(t, 0, workapiv1.ManifestComplete, c.want)
			if got := meta.IsStatusConditionTrue(s.work.Status.Conditions, workapiv1.WorkComplete); got != c.want {
				t.Errorf("Work conditions = %+v, want Complete %v", s.work.Status.Conditions, c.want)
			}
			if got := conditions.HasOwnerConflict(s.work.Status.ResourceStatus.Manifests[0]); got != c.wantConflict {
				t.Errorf("manifest conditions = %+v, want the conflict: %v", s.work.Status.ResourceStatus.Manifests[0].Conditions, c.wantConflict)
			}
		})
	}
}

// Results that were read before the owner changed are removed. They come back when the owner is restored and the manifest
// is applied again: the other owner may have changed or replaced the object.
func TestExpectedOwnerStatusFollowsTheOwner(t *testing.T) {
	setExpectedOwnerGate(t, true)
	expected := &workapiv1.ExpectedOwner{AnnotationKey: testOwnerKey, Value: "cluster-a/addon"}
	s := newStatusSync(t, []workapiv1.ManifestConfigOption{statusConfig("n1", expected, workapiv1.ManifestComplete)},
		[]workapiv1.ManifestCondition{newManifest("", "v1", "newobjects", "ns1", "n1",
			applied(metav1.ConditionTrue, workapiv1.AppliedManifestComplete))},
		[]metav1.Condition{applied(metav1.ConditionTrue, "AppliedManifestWorkComplete")}, ownedObject("n1", expected.Value))
	for _, c := range []struct {
		owner string
		want  bool
	}{{expected.Value, true}, {"cluster-b/addon", false}, {expected.Value, false}, {expected.Value, true}} {
		if c.want {
			meta.SetStatusCondition(&s.work.Status.ResourceStatus.Manifests[0].Conditions, applied(metav1.ConditionTrue, workapiv1.AppliedManifestComplete))
		}
		if err := s.dynamicClient.Tracker().Update(testObjectGVR, ownedObject("n1", c.owner), "ns1"); err != nil {
			t.Fatal(err)
		}
		s.run(t)
		s.assertStatus(t, 0, workapiv1.ManifestComplete, c.want)
		if got := meta.IsStatusConditionTrue(s.work.Status.Conditions, workapiv1.WorkComplete); got != c.want {
			t.Errorf("owner %s: Work Complete = %v, want %v", c.owner, got, c.want)
		}
		settled := s.work.DeepCopy()
		s.run(t)
		if !equality.Semantic.DeepEqual(settled.Status, s.work.Status) {
			t.Errorf("owner %s: the status changes without a change of the object", c.owner)
		}
	}
}

// The status of an absent object stays, as without an expectedOwner: a completed Job can be deleted by its TTL.
func TestExpectedOwnerStatusOfAbsentObject(t *testing.T) {
	setExpectedOwnerGate(t, true)
	expected := &workapiv1.ExpectedOwner{AnnotationKey: testOwnerKey, Value: "cluster-a/addon"}
	s := newStatusSync(t, []workapiv1.ManifestConfigOption{statusConfig("n1", expected, workapiv1.ManifestComplete)},
		[]workapiv1.ManifestCondition{newManifest("", "v1", "newobjects", "ns1", "n1",
			applied(metav1.ConditionTrue, workapiv1.AppliedManifestComplete))},
		[]metav1.Condition{applied(metav1.ConditionTrue, "AppliedManifestWorkComplete")}, ownedObject("n1", expected.Value))
	s.run(t)
	if err := s.dynamicClient.Tracker().Delete(testObjectGVR, "ns1", "n1"); err != nil {
		t.Fatal(err)
	}
	s.run(t)
	s.assertStatus(t, 0, workapiv1.ManifestComplete, true)
}

// With an invalid config no owner is known, so an absent object doesn't keep a status either.
func TestExpectedOwnerInvalidStatusOfAbsentObject(t *testing.T) {
	setExpectedOwnerGate(t, true)
	manifest := newManifest("", "v1", "newobjects", "ns1", "n1", applied(metav1.ConditionFalse, workapiv1.AppliedManifestFailed),
		metav1.Condition{Type: workapiv1.ManifestComplete, Status: metav1.ConditionTrue, Reason: workapiv1.ConditionRuleEvaluated, ObservedGeneration: 1})
	manifest.StatusFeedbacks.Values = []workapiv1.FeedbackValue{{Name: "key"}}
	invalid := statusConfig("other-*", &workapiv1.ExpectedOwner{AnnotationKey: testOwnerKey, Value: "cluster-a/addon"})
	s := newStatusSync(t, []workapiv1.ManifestConfigOption{statusConfig("n1", nil, workapiv1.ManifestComplete), invalid},
		[]workapiv1.ManifestCondition{manifest}, []metav1.Condition{applied(metav1.ConditionFalse, "AppliedManifestWorkFailed")})
	s.run(t)
	s.assertStatus(t, 0, workapiv1.ManifestComplete, false)
	if meta.IsStatusConditionTrue(s.work.Status.Conditions, workapiv1.WorkComplete) {
		t.Errorf("Work conditions = %+v, want no Complete", s.work.Status.Conditions)
	}
}

// The rules of a healthy sibling must not report the Work as applied or complete while another manifest failed
// its ownership check.
func TestExpectedOwnerSiblingRules(t *testing.T) {
	expected := &workapiv1.ExpectedOwner{AnnotationKey: testOwnerKey, Value: "cluster-a/addon"}
	failedWork := applied(metav1.ConditionFalse, "AppliedManifestWorkFailed")
	conflict := applied(metav1.ConditionFalse, workapiv1.AppliedManifestHostingResourceConflict)
	healthy := applied(metav1.ConditionTrue, workapiv1.AppliedManifestComplete)
	cases := []struct {
		name     string
		owner    string
		manifest metav1.Condition
		// unverified means that the last sync read the object with another owner.
		unverified bool
		// unconfigured removes the expectedOwner of n1. n2 keeps the gate checks active with its own.
		unconfigured bool
		absent       bool
		getErr       error
		want         bool
	}{
		{name: "another owner", owner: "cluster-b/addon", manifest: conflict},
		{name: "owner restored, not applied yet", owner: expected.Value, manifest: conflict},
		{name: "conflicting object deleted, not applied yet", manifest: conflict, absent: true},
		{name: "conflicting object can't be read", owner: "cluster-b/addon", manifest: conflict, getErr: errors.New("get failed")},
		{name: "owner changed after the apply, then deleted", manifest: healthy, unverified: true, absent: true},
		{name: "owner changed after the apply, then can't be read", owner: "cluster-b/addon", manifest: healthy, unverified: true,
			getErr: errors.New("get failed")},
		{name: "old conflict of a manifest without an expectedOwner", owner: "cluster-b/addon", manifest: conflict, unconfigured: true, want: true},
		{name: "owner restored and applied", owner: expected.Value, manifest: healthy, want: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			setExpectedOwnerGate(t, true)
			firstOwner, siblingOwner := expected, (*workapiv1.ExpectedOwner)(nil)
			if c.unconfigured {
				firstOwner, siblingOwner = nil, expected
			}
			first := newManifest("", "v1", "newobjects", "ns1", "n1", c.manifest)
			if c.unverified {
				conditions.ClearUnverifiedStatus(&first)
			}
			s := newStatusSync(t,
				[]workapiv1.ManifestConfigOption{statusConfig("n1", firstOwner),
					statusConfig("n2", siblingOwner, workapiv1.ManifestApplied, workapiv1.ManifestComplete)},
				[]workapiv1.ManifestCondition{first, newManifest("", "v1", "newobjects", "ns1", "n2", healthy)},
				[]metav1.Condition{failedWork}, ownedObject("n1", c.owner), ownedObject("n2", expected.Value))
			if c.absent {
				if err := s.dynamicClient.Tracker().Delete(testObjectGVR, "ns1", "n1"); err != nil {
					t.Fatal(err)
				}
			}
			s.dynamicClient.PrependReactor("get", "newobjects", func(action clienttesting.Action) (bool, runtime.Object, error) {
				return c.getErr != nil && action.(clienttesting.GetAction).GetName() == "n1", nil, c.getErr
			})
			s.run(t)
			for _, conditionType := range []string{workapiv1.WorkApplied, workapiv1.WorkComplete} {
				if got := meta.IsStatusConditionTrue(s.work.Status.Conditions, conditionType); got != c.want {
					t.Errorf("Work conditions = %+v, want %s %v", s.work.Status.Conditions, conditionType, c.want)
				}
			}
			s.assertStatus(t, 1, workapiv1.ManifestComplete, true)
		})
	}
}

// A Work releases its watches itself, also for a resource that no AppliedManifestWork ever tracked.
func TestUnregisterInformersOfRemovedManifestsAndWorks(t *testing.T) {
	watch := func(name string) workapiv1.ManifestConfigOption {
		config := statusConfig(name, nil)
		config.FeedbackScrapeType = workapiv1.FeedbackWatchType
		return config
	}
	manifests := []workapiv1.ManifestCondition{newManifest("", "v1", "newobjects", "ns1", "n1"), newManifest("", "v1", "newobjects", "ns1", "n2")}
	s := newStatusSync(t, []workapiv1.ManifestConfigOption{watch("n1"), watch("n2")}, manifests,
		[]metav1.Condition{applied(metav1.ConditionTrue, "AppliedManifestWorkComplete")}, ownedObject("n1", ""), ownedObject("n2", ""))
	watches := &watchRecorder{ObjectReader: s.objectReader, watched: map[string]bool{}}
	s.objectReader = watches
	assertWatched := func(want ...string) {
		t.Helper()
		if len(watches.watched) != len(want) {
			t.Errorf("watched = %v, want %v", watches.watched, want)
		}
		for _, name := range want {
			if !watches.watched[name] {
				t.Errorf("watched = %v, want %v", watches.watched, want)
			}
		}
	}
	s.run(t)
	assertWatched("n1", "n2")

	s.work.Status.ResourceStatus.Manifests = s.work.Status.ResourceStatus.Manifests[:1]
	s.run(t)
	assertWatched("n1")

	// The Work is gone, and nothing tracked its resources.
	informer := workinformers.NewSharedInformerFactory(s.workClient, 0).Work().V1().ManifestWorks()
	s.manifestWorkLister = informer.Lister().ManifestWorks(s.work.Namespace)
	if err := s.sync(t.Context(), testingcommon.NewFakeSyncContext(t, s.work.Name), s.work.Name); err != nil {
		t.Fatal(err)
	}
	assertWatched()
}

// watchRecorder records which resources a single work watches.
type watchRecorder struct {
	objectreader.ObjectReader
	watched map[string]bool
}

func (w *watchRecorder) RegisterInformer(_ context.Context, _ string, resourceMeta workapiv1.ManifestResourceMeta,
	_ workqueue.TypedRateLimitingInterface[string]) error {
	w.watched[resourceMeta.Name] = true
	return nil
}

func (w *watchRecorder) UnRegisterUnusedInformers(_ string, watched []workapiv1.ManifestResourceMeta) error {
	keep := map[string]bool{}
	for _, resourceMeta := range watched {
		keep[resourceMeta.Name] = w.watched[resourceMeta.Name]
	}
	maps.DeleteFunc(w.watched, func(name string, _ bool) bool { return !keep[name] })
	return nil
}

// A resource of another owner doesn't make the Work available. The rollout of a ManifestWorkReplicaSet counts a Work
// that is available and has no Progressing condition as done.
func TestExpectedOwnerAvailable(t *testing.T) {
	setExpectedOwnerGate(t, true)
	expected := &workapiv1.ExpectedOwner{AnnotationKey: testOwnerKey, Value: "cluster-a/addon"}
	for owner, want := range map[string]metav1.ConditionStatus{expected.Value: metav1.ConditionTrue, "cluster-b/addon": metav1.ConditionUnknown} {
		s := newStatusSync(t, []workapiv1.ManifestConfigOption{statusConfig("n1", expected, workapiv1.WorkProgressing)},
			[]workapiv1.ManifestCondition{newManifest("", "v1", "newobjects", "ns1", "n1", applied(metav1.ConditionTrue, workapiv1.AppliedManifestComplete))},
			[]metav1.Condition{applied(metav1.ConditionTrue, "AppliedManifestWorkComplete")}, ownedObject("n1", owner))
		s.run(t)
		for _, c := range [][]metav1.Condition{s.work.Status.Conditions, s.work.Status.ResourceStatus.Manifests[0].Conditions} {
			if !meta.IsStatusConditionPresentAndEqual(c, workapiv1.WorkAvailable, want) {
				t.Errorf("owner %s: conditions = %+v, want Available %s", owner, c, want)
			}
		}
	}
}

// The live object has the expected owner, but the last apply failed. A rule must neither hide that nor complete the
// manifest: a completed manifest is not applied again. Without a conflict the feedback stays up to date.
func TestExpectedOwnerRulesWaitForTheApply(t *testing.T) {
	setExpectedOwnerGate(t, true)
	expected := &workapiv1.ExpectedOwner{AnnotationKey: testOwnerKey, Value: "cluster-a/addon"}
	for reason, wantValues := range map[string]int{workapiv1.AppliedManifestHostingResourceConflict: 0, workapiv1.AppliedManifestFailed: 1} {
		s := newStatusSync(t, []workapiv1.ManifestConfigOption{statusConfig("n1", expected, workapiv1.ManifestApplied, workapiv1.ManifestComplete)},
			[]workapiv1.ManifestCondition{newManifest("", "v1", "newobjects", "ns1", "n1", applied(metav1.ConditionFalse, reason))},
			[]metav1.Condition{applied(metav1.ConditionFalse, "AppliedManifestWorkFailed")}, ownedObject("n1", expected.Value))
		for range 2 {
			s.run(t)
			manifest := s.work.Status.ResourceStatus.Manifests[0]
			if c := meta.FindStatusCondition(manifest.Conditions, workapiv1.ManifestApplied); c == nil || c.Reason != reason {
				t.Errorf("Applied = %+v, want reason %s", c, reason)
			}
			if got := len(manifest.StatusFeedbacks.Values); got != wantValues {
				t.Errorf("%s: %d feedback values, want %d", reason, got, wantValues)
			}
			if meta.FindStatusCondition(manifest.Conditions, workapiv1.ManifestComplete) != nil ||
				meta.FindStatusCondition(s.work.Status.Conditions, workapiv1.WorkComplete) != nil ||
				!meta.IsStatusConditionFalse(s.work.Status.Conditions, workapiv1.WorkApplied) {
				t.Errorf("%s: status = %+v, want Applied False and no Complete", reason, s.work.Status)
			}
		}
	}
}

// A rule can set the Applied condition to False after a successful apply. The rules must keep running then.
func TestExpectedOwnerAppliedRuleKeepsRunning(t *testing.T) {
	setExpectedOwnerGate(t, true)
	expected := &workapiv1.ExpectedOwner{AnnotationKey: testOwnerKey, Value: "cluster-a/addon"}
	s := newStatusSync(t, []workapiv1.ManifestConfigOption{statusConfig("n1", expected, workapiv1.ManifestApplied)},
		[]workapiv1.ManifestCondition{newManifest("", "v1", "newobjects", "ns1", "n1", applied(metav1.ConditionFalse, workapiv1.ConditionRuleEvaluated))},
		[]metav1.Condition{applied(metav1.ConditionFalse, "ConditionRulesAggregated")}, ownedObject("n1", expected.Value))
	s.run(t)
	if !meta.IsStatusConditionTrue(s.work.Status.Conditions, workapiv1.WorkApplied) {
		t.Errorf("Work conditions = %+v, want Applied from the rule", s.work.Status.Conditions)
	}
}

// The apply controller rejects a Work whose expectedOwner misses its manifest. No status is read from the live object
// then, also before the rejection and for a complete Work: the object can belong to another owner.
func TestExpectedOwnerMissesItsManifest(t *testing.T) {
	setExpectedOwnerGate(t, true)
	expected := &workapiv1.ExpectedOwner{AnnotationKey: testOwnerKey, Value: "cluster-a/addon"}
	raw, err := ownedObject("n1", expected.Value).MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	misses := statusConfig("n1", expected)
	misses.ResourceIdentifier.Namespace = ""
	complete := metav1.Condition{Type: workapiv1.WorkComplete, Status: metav1.ConditionTrue, Reason: "ConditionRulesAggregated", ObservedGeneration: 1}
	for name, workConditions := range map[string][]metav1.Condition{
		"rejected":         {applied(metav1.ConditionFalse, "AppliedManifestWorkFailed")},
		"not rejected yet": {applied(metav1.ConditionTrue, "AppliedManifestWorkComplete")},
		"complete":         {applied(metav1.ConditionTrue, "AppliedManifestWorkComplete"), complete},
	} {
		t.Run(name, func(t *testing.T) {
			manifest := newManifest("", "v1", "newobjects", "ns1", "n1", applied(metav1.ConditionTrue, workapiv1.AppliedManifestComplete))
			manifest.ResourceMeta.Kind = "NewObject"
			s := newStatusSync(t, []workapiv1.ManifestConfigOption{statusConfig("n1", nil, workapiv1.ManifestComplete), misses},
				[]workapiv1.ManifestCondition{manifest}, workConditions, ownedObject("n1", "cluster-b/addon"))
			s.work.Generation = 2
			s.work.Spec.Workload.Manifests = []workapiv1.Manifest{{RawExtension: runtime.RawExtension{Raw: raw}}}
			s.run(t)
			s.assertStatus(t, 0, workapiv1.ManifestComplete, false)
			if meta.IsStatusConditionTrue(s.work.Status.Conditions, workapiv1.WorkComplete) ||
				!meta.IsStatusConditionPresentAndEqual(s.work.Status.Conditions, workapiv1.WorkAvailable, metav1.ConditionUnknown) {
				t.Errorf("Work conditions = %+v, want Available Unknown and no Complete", s.work.Status.Conditions)
			}
		})
	}
}
