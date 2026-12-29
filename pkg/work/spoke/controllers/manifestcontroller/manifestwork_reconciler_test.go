package manifestcontroller

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	fakedynamic "k8s.io/client-go/dynamic/fake"
	fakekube "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/component-base/metrics/legacyregistry"

	fakeworkclient "open-cluster-management.io/api/client/work/clientset/versioned/fake"
	workinformers "open-cluster-management.io/api/client/work/informers/externalversions"
	ocmfeature "open-cluster-management.io/api/feature"
	workapiv1 "open-cluster-management.io/api/work/v1"
	"open-cluster-management.io/sdk-go/pkg/patcher"

	testingcommon "open-cluster-management.io/ocm/pkg/common/testing"
	features "open-cluster-management.io/ocm/pkg/features"
	"open-cluster-management.io/ocm/pkg/work/helper"
	"open-cluster-management.io/ocm/pkg/work/spoke/apply"
	"open-cluster-management.io/ocm/pkg/work/spoke/auth/basic"
	workmetrics "open-cluster-management.io/ocm/pkg/work/spoke/controllers/manifestcontroller/metrics"
	"open-cluster-management.io/ocm/pkg/work/spoke/spoketesting"
	"open-cluster-management.io/ocm/test/integration/util"
)

const defaultOwner = "testowner"

func resourceApplyMetricValue(t *testing.T, outcome string) float64 {
	t.Helper()

	// Reference the exported metric so this test also verifies that the
	// manifest controller uses the metric registered by this package.
	_ = workmetrics.ResourceApplyTotal

	metricFamilies, err := legacyregistry.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("failed to gather metrics: %v", err)
	}

	for _, mf := range metricFamilies {
		if mf.GetName() != "work_manifestwork_resource_apply_total" {
			continue
		}

		for _, metric := range mf.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "outcome" && label.GetValue() == outcome {
					return metric.GetCounter().GetValue()
				}
			}
		}
	}

	return 0
}

func manifestWorkApplyMetricValue(t *testing.T, outcome string) float64 {
	t.Helper()

	metricFamilies, err := legacyregistry.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("failed to gather metrics: %v", err)
	}

	for _, mf := range metricFamilies {
		if mf.GetName() != "work_manifestwork_apply_total" {
			continue
		}

		for _, metric := range mf.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "outcome" && label.GetValue() == outcome {
					return metric.GetCounter().GetValue()
				}
			}
		}
	}

	return 0
}

func setApplyMetricsGate(t *testing.T, enabled bool) {
	t.Helper()

	if err := features.SpokeMutableFeatureGate.Set(
		fmt.Sprintf("%s=%t", ocmfeature.ManifestWorkApplyMetrics, enabled),
	); err != nil {
		t.Fatal(err)
	}
}

type testController struct {
	controller    *ManifestWorkController
	dynamicClient *fakedynamic.FakeDynamicClient
	workClient    *fakeworkclient.Clientset
	kubeClient    *fakekube.Clientset
	mwReconciler  *manifestworkReconciler
}
type failingExecutorValidator struct{}

func (*failingExecutorValidator) Validate(
	ctx context.Context,
	executor *workapiv1.ManifestWorkExecutor,
	gvr schema.GroupVersionResource,
	namespace, name string,
	ownedByTheWork bool,
	obj *unstructured.Unstructured,
) error {
	return fmt.Errorf("validation failed")
}

func TestResourceApplyMetricOnValidationFailure(t *testing.T) {
	defer setApplyMetricsGate(t, false)
	setApplyMetricsGate(t, true)

	tc := newTestCase("metrics-validation-failure").
		withWorkManifest(testingcommon.NewUnstructured("v1", "Secret", "ns1", "test"))

	work, workKey := tc.newManifestWork()
	controller := newController(t, work, nil, spoketesting.NewFakeRestMapper()).
		withKubeObject().
		withUnstructuredObject()

	controller.mwReconciler.validator = &failingExecutorValidator{}

	before := resourceApplyMetricValue(t, outcomeFailed)

	syncContext := testingcommon.NewFakeSyncContext(t, workKey)
	if err := controller.toController().sync(t.Context(), syncContext, work.Name); err == nil {
		t.Fatal("expected validation error, got nil")
	}

	after := resourceApplyMetricValue(t, outcomeFailed)
	if after != before+1 {
		t.Errorf("expected failed resource apply metric to increase by 1: before=%v after=%v", before, after)
	}
}
func newController(t *testing.T, work *workapiv1.ManifestWork, appliedWork *workapiv1.AppliedManifestWork, mapper meta.RESTMapper) *testController {
	fakeWorkClient := fakeworkclient.NewSimpleClientset(work)
	workInformerFactory := workinformers.NewSharedInformerFactoryWithOptions(fakeWorkClient, 5*time.Minute, workinformers.WithNamespace("cluster1"))
	spokeKubeClient := fakekube.NewSimpleClientset()
	controller := &ManifestWorkController{
		manifestWorkPatcher: patcher.NewPatcher[
			*workapiv1.ManifestWork, workapiv1.ManifestWorkSpec, workapiv1.ManifestWorkStatus](
			fakeWorkClient.WorkV1().ManifestWorks("cluster1")),
		manifestWorkLister: workInformerFactory.Work().V1().ManifestWorks().Lister().ManifestWorks("cluster1"),
		appliedManifestWorkPatcher: patcher.NewPatcher[
			*workapiv1.AppliedManifestWork, workapiv1.AppliedManifestWorkSpec, workapiv1.AppliedManifestWorkStatus](
			fakeWorkClient.WorkV1().AppliedManifestWorks()),
		appliedManifestWorkClient: fakeWorkClient.WorkV1().AppliedManifestWorks(),
		appliedManifestWorkLister: workInformerFactory.Work().V1().AppliedManifestWorks().Lister(),
		reconcilers:               []workReconcile{},
	}

	if err := workInformerFactory.Work().V1().ManifestWorks().Informer().GetStore().Add(work); err != nil {
		t.Fatal(err)
	}
	if appliedWork != nil {
		if err := workInformerFactory.Work().V1().AppliedManifestWorks().Informer().GetStore().Add(appliedWork); err != nil {
			t.Fatal(err)
		}
	}

	return &testController{
		controller: controller,
		workClient: fakeWorkClient,
		mwReconciler: &manifestworkReconciler{
			restMapper: mapper,
			validator:  basic.NewSARValidator(nil, spokeKubeClient),
		},
	}
}

func (t *testController) toController() *ManifestWorkController {
	t.mwReconciler.appliers = apply.NewAppliers(t.dynamicClient, t.kubeClient, nil)
	t.controller.reconcilers = []workReconcile{
		t.mwReconciler,
	}
	return t.controller
}

func (t *testController) withKubeObject(objects ...runtime.Object) *testController {
	kubeClient := fakekube.NewClientset(objects...)
	t.kubeClient = kubeClient
	return t
}

func (t *testController) withUnstructuredObject(objects ...runtime.Object) *testController {
	scheme := runtime.NewScheme()
	dynamicClient := fakedynamic.NewSimpleDynamicClient(scheme, objects...)
	t.dynamicClient = dynamicClient
	return t
}

func assertManifestCondition(
	t *testing.T, conds []workapiv1.ManifestCondition, index int32, expected metav1.Condition) {
	cond := findManifestConditionByIndex(index, conds)
	if cond == nil {
		t.Errorf("expected to find the condition with index %d", index)
		return
	}

	if err := util.CheckExpectedConditions(cond.Conditions, expected); err != nil {
		t.Error(err)
	}
}

type testCase struct {
	name                       string
	workManifest               []*unstructured.Unstructured
	workManifestConfig         []workapiv1.ManifestConfigOption
	deleteOption               *workapiv1.DeleteOption
	spokeObject                []runtime.Object
	spokeDynamicObject         []runtime.Object
	expectedWorkAction         []string
	expectedKubeAction         []string
	expectedAppliedWorkAction  []string
	expectedDynamicAction      []string
	expectedManifestConditions []metav1.Condition
	expectedWorkConditions     []metav1.Condition
	existingWorkConditions     []metav1.Condition
}

func expectedCondition(conditionType string, status metav1.ConditionStatus) metav1.Condition {
	return metav1.Condition{
		Type:   conditionType,
		Status: status,
	}
}

func newTestCase(name string) *testCase {
	return &testCase{
		name:                       name,
		workManifest:               []*unstructured.Unstructured{},
		workManifestConfig:         []workapiv1.ManifestConfigOption{},
		spokeObject:                []runtime.Object{},
		spokeDynamicObject:         []runtime.Object{},
		expectedWorkAction:         []string{},
		expectedAppliedWorkAction:  []string{},
		expectedKubeAction:         []string{},
		expectedDynamicAction:      []string{},
		expectedManifestConditions: []metav1.Condition{},
		expectedWorkConditions:     []metav1.Condition{},
		existingWorkConditions:     []metav1.Condition{},
	}
}

func (t *testCase) withWorkManifest(objects ...*unstructured.Unstructured) *testCase {
	t.workManifest = objects
	return t
}

func (t *testCase) withManifestConfig(configs ...workapiv1.ManifestConfigOption) *testCase {
	t.workManifestConfig = configs
	return t
}

func (t *testCase) withSpokeObject(objects ...runtime.Object) *testCase {
	t.spokeObject = objects
	return t
}

func (t *testCase) withSpokeDynamicObject(objects ...runtime.Object) *testCase {
	t.spokeDynamicObject = objects
	return t
}

func (t *testCase) withExpectedWorkAction(actions ...string) *testCase {
	t.expectedWorkAction = actions
	return t
}

func (t *testCase) withAppliedWorkAction(action ...string) *testCase {
	t.expectedAppliedWorkAction = action
	return t
}

func (t *testCase) withExpectedKubeAction(actions ...string) *testCase {
	t.expectedKubeAction = actions
	return t
}

func (t *testCase) withExpectedDynamicAction(actions ...string) *testCase {
	t.expectedDynamicAction = actions
	return t
}

func (t *testCase) withExpectedManifestCondition(conds ...metav1.Condition) *testCase {
	t.expectedManifestConditions = conds
	return t
}

func (t *testCase) withExpectedWorkCondition(conds ...metav1.Condition) *testCase {
	t.expectedWorkConditions = conds
	return t
}

func (t *testCase) withExistingWorkCondition(conds ...metav1.Condition) *testCase {
	t.existingWorkConditions = conds
	return t
}

func (t *testCase) validate(
	ts *testing.T,
	dynamicClient *fakedynamic.FakeDynamicClient,
	workClient *fakeworkclient.Clientset,
	kubeClient *fakekube.Clientset) {
	var actualWorkActions, actualAppliedWorkActions []clienttesting.Action
	for _, workAction := range workClient.Actions() {
		if workAction.GetResource().Resource == "manifestworks" {
			actualWorkActions = append(actualWorkActions, workAction)
		}
		if workAction.GetResource().Resource == "appliedmanifestworks" {
			actualAppliedWorkActions = append(actualAppliedWorkActions, workAction)
		}
	}
	testingcommon.AssertActions(ts, actualWorkActions, t.expectedWorkAction...)
	testingcommon.AssertActions(ts, actualAppliedWorkActions, t.expectedAppliedWorkAction...)

	spokeDynamicActions := dynamicClient.Actions()
	testingcommon.AssertActions(ts, spokeDynamicActions, t.expectedDynamicAction...)
	spokeKubeActions := kubeClient.Actions()
	testingcommon.AssertActions(ts, spokeKubeActions, t.expectedKubeAction...)

	if len(t.expectedWorkAction) == 0 {
		// No work actions to inspect
		return
	}

	actualWork := &workapiv1.ManifestWork{}
	switch actual := actualWorkActions[len(actualWorkActions)-1].(type) {
	case clienttesting.PatchActionImpl:
		p := actual.Patch
		if err := json.Unmarshal(p, actualWork); err != nil {
			ts.Fatal(err)
		}
	case clienttesting.DeleteActionImpl:
		if len(t.expectedManifestConditions) > 0 || len(t.expectedWorkConditions) > 0 {
			ts.Fatal("Unable to validate conditions on a delete action")
		}
	default:
		ts.Fatalf("Unexpected work action: %+v", actual)
	}

	for index, cond := range t.expectedManifestConditions {
		assertManifestCondition(ts, actualWork.Status.ResourceStatus.Manifests, int32(index), cond) //nolint:gosec
	}
	if errs := util.CheckExpectedConditions(actualWork.Status.Conditions, t.expectedWorkConditions...); errs != nil {
		for _, err := range errs.Errors() {
			ts.Error(err)
		}
		ts.FailNow()
	}
}

func (t *testCase) newManifestWork() (*workapiv1.ManifestWork, string) {
	work, workKey := spoketesting.NewManifestWork(0, t.workManifest...)
	work.Status.Conditions = t.existingWorkConditions
	work.Spec.ManifestConfigs = t.workManifestConfig
	work.Spec.DeleteOption = t.deleteOption
	work.Finalizers = []string{workapiv1.ManifestWorkFinalizer}

	return work, workKey
}

func newCondition(name, status, reason, message string, generation int64, lastTransition *metav1.Time) metav1.Condition {
	ret := metav1.Condition{
		Type:               name,
		Status:             metav1.ConditionStatus(status),
		ObservedGeneration: generation,
		Reason:             reason,
		Message:            message,
	}
	if lastTransition != nil {
		ret.LastTransitionTime = *lastTransition
	}
	return ret
}

func newManifestCondition(ordinal int32, resource string, conds ...metav1.Condition) workapiv1.ManifestCondition {
	return workapiv1.ManifestCondition{
		ResourceMeta: workapiv1.ManifestResourceMeta{Ordinal: ordinal, Resource: resource},
		Conditions:   conds,
	}
}

func findManifestConditionByIndex(index int32, conds []workapiv1.ManifestCondition) *workapiv1.ManifestCondition {
	// Finds the cond conds that ordinal is the same as index
	if conds == nil {
		return nil
	}
	for i, cond := range conds {
		if index == cond.ResourceMeta.Ordinal {
			return &conds[i]
		}
	}

	return nil
}

func TestResourceApplyMetricFeatureGate(t *testing.T) {
	defer setApplyMetricsGate(t, false)

	t.Run("gate disabled does not increment metric", func(t *testing.T) {
		setApplyMetricsGate(t, false)

		tc := newTestCase("metrics-gate-off").
			withWorkManifest(testingcommon.NewUnstructured("v1", "Secret", "ns1", "test"))

		work, workKey := tc.newManifestWork()
		controller := newController(t, work, nil, spoketesting.NewFakeRestMapper()).
			withKubeObject(tc.spokeObject...).
			withUnstructuredObject()

		before := resourceApplyMetricValue(t, "applied")

		syncContext := testingcommon.NewFakeSyncContext(t, workKey)
		if err := controller.toController().sync(t.Context(), syncContext, work.Name); err != nil {
			t.Fatalf("sync failed: %v", err)
		}

		after := resourceApplyMetricValue(t, "applied")
		if after != before {
			t.Errorf("metric changed with feature gate disabled: before=%v after=%v", before, after)
		}
	})

	t.Run("gate enabled increments metric", func(t *testing.T) {
		setApplyMetricsGate(t, true)

		tc := newTestCase("metrics-gate-on").
			withWorkManifest(testingcommon.NewUnstructured("v1", "Secret", "ns1", "test"))

		work, workKey := tc.newManifestWork()
		controller := newController(t, work, nil, spoketesting.NewFakeRestMapper()).
			withKubeObject(tc.spokeObject...).
			withUnstructuredObject()

		before := resourceApplyMetricValue(t, "applied")

		syncContext := testingcommon.NewFakeSyncContext(t, workKey)
		if err := controller.toController().sync(t.Context(), syncContext, work.Name); err != nil {
			t.Fatalf("sync failed: %v", err)
		}

		after := resourceApplyMetricValue(t, "applied")
		if after != before+1 {
			t.Errorf("expected applied metric to increase by 1: before=%v after=%v", before, after)
		}
	})
}

func TestManifestWorkApplyMetric(t *testing.T) {
	defer setApplyMetricsGate(t, false)
	setApplyMetricsGate(t, true)

	tc := newTestCase("manifestwork-metrics").
		withWorkManifest(testingcommon.NewUnstructured("v1", "Secret", "ns1", "test"))

	work, workKey := tc.newManifestWork()
	controller := newController(t, work, nil, spoketesting.NewFakeRestMapper()).
		withKubeObject(tc.spokeObject...).
		withUnstructuredObject()

	before := manifestWorkApplyMetricValue(t, "applied")

	syncContext := testingcommon.NewFakeSyncContext(t, workKey)
	if err := controller.toController().sync(t.Context(), syncContext, work.Name); err != nil {
		t.Fatalf("sync failed: %v", err)
	}

	after := manifestWorkApplyMetricValue(t, "applied")
	if after != before+1 {
		t.Errorf("expected ManifestWork applied metric to increase by 1: before=%v after=%v", before, after)
	}
	persistedWork, err := controller.workClient.WorkV1().
		ManifestWorks(work.Namespace).
		Get(t.Context(), work.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("failed to get persisted ManifestWork: %v", err)
	}

	secondController := newController(t, persistedWork, nil, spoketesting.NewFakeRestMapper()).
		withKubeObject(tc.spokeObject...).
		withUnstructuredObject()

	secondSyncContext := testingcommon.NewFakeSyncContext(t, workKey)
	if err := secondController.toController().sync(t.Context(), secondSyncContext, persistedWork.Name); err != nil {
		t.Fatalf("second sync failed: %v", err)
	}

	afterSecondSync := manifestWorkApplyMetricValue(t, "applied")
	if afterSecondSync != after {
		t.Errorf("expected ManifestWork applied metric not to increment again: after first sync=%v after second sync=%v",
			after, afterSecondSync)
	}
}

// TestSync test cases when running sync
func TestSync(t *testing.T) {
	cases := []*testCase{
		newTestCase("create single resource").
			withWorkManifest(testingcommon.NewUnstructured("v1", "Secret", "ns1", "test")).
			withExpectedWorkAction("patch").
			withAppliedWorkAction("create").
			withExpectedKubeAction("get", "create").
			withExpectedManifestCondition(expectedCondition(workapiv1.ManifestApplied, metav1.ConditionTrue)).
			withExpectedWorkCondition(expectedCondition(workapiv1.WorkApplied, metav1.ConditionTrue)),
		newTestCase("create single deployment resource").
			withWorkManifest(testingcommon.NewUnstructured("apps/v1", "Deployment", "ns1", "test")).
			withExpectedWorkAction("patch").
			withAppliedWorkAction("create").
			withExpectedDynamicAction("get", "create").
			withExpectedManifestCondition(expectedCondition(workapiv1.ManifestApplied, metav1.ConditionTrue)).
			withExpectedWorkCondition(expectedCondition(workapiv1.WorkApplied, metav1.ConditionTrue)),
		newTestCase("update single resource").
			withWorkManifest(testingcommon.NewUnstructured("v1", "Secret", "ns1", "test")).
			withSpokeObject(spoketesting.NewSecret("test", "ns1", "value2")).
			withExpectedWorkAction("patch").
			withAppliedWorkAction("create").
			withExpectedKubeAction("get", "delete", "create").
			withExpectedManifestCondition(expectedCondition(workapiv1.ManifestApplied, metav1.ConditionTrue)).
			withExpectedWorkCondition(expectedCondition(workapiv1.WorkApplied, metav1.ConditionTrue)),
		newTestCase("create single unstructured resource").
			withWorkManifest(testingcommon.NewUnstructured("v1", "NewObject", "ns1", "test")).
			withExpectedWorkAction("patch").
			withAppliedWorkAction("create").
			withExpectedDynamicAction("get", "create").
			withExpectedManifestCondition(expectedCondition(workapiv1.ManifestApplied, metav1.ConditionTrue)).
			withExpectedWorkCondition(expectedCondition(workapiv1.WorkApplied, metav1.ConditionTrue)),
		newTestCase("update single unstructured resource").
			withWorkManifest(testingcommon.NewUnstructuredWithContent(
				"v1", "NewObject", "ns1", "n1",
				map[string]interface{}{"spec": map[string]interface{}{"key1": "val1"}})).
			withSpokeDynamicObject(testingcommon.NewUnstructuredWithContent(
				"v1", "NewObject", "ns1", "n1",
				map[string]interface{}{"spec": map[string]interface{}{"key1": "val2"}})).
			withExpectedWorkAction("patch").
			withAppliedWorkAction("create").
			withExpectedDynamicAction("get", "update").
			withExpectedManifestCondition(expectedCondition(workapiv1.ManifestApplied, metav1.ConditionTrue)).
			withExpectedWorkCondition(expectedCondition(workapiv1.WorkApplied, metav1.ConditionTrue)),
		newTestCase("multiple create&update resource").
			withWorkManifest(testingcommon.NewUnstructured(
				"v1", "Secret", "ns1", "test"),
				testingcommon.NewUnstructured("v1", "Secret", "ns2", "test")).
			withSpokeObject(spoketesting.NewSecret("test", "ns1", "value2")).
			withExpectedWorkAction("patch").
			withAppliedWorkAction("create").
			withExpectedKubeAction("get", "delete", "create", "get", "create").
			withExpectedManifestCondition(
				expectedCondition(workapiv1.ManifestApplied, metav1.ConditionTrue),
				expectedCondition(workapiv1.ManifestApplied, metav1.ConditionTrue)).
			withExpectedWorkCondition(expectedCondition(workapiv1.WorkApplied, metav1.ConditionTrue)),
		newTestCase("ignore completed manifestwork").
			withWorkManifest(testingcommon.NewUnstructured("v1", "Secret", "ns1", "test")).
			withSpokeObject(spoketesting.NewSecret("test", "ns1", "value2")).
			withExistingWorkCondition(metav1.Condition{Type: workapiv1.WorkComplete, Status: metav1.ConditionTrue}),
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			work, workKey := c.newManifestWork()
			controller := newController(t, work, nil, spoketesting.NewFakeRestMapper()).
				withKubeObject(c.spokeObject...).
				withUnstructuredObject(c.spokeDynamicObject...)
			syncContext := testingcommon.NewFakeSyncContext(t, workKey)
			err := controller.toController().sync(t.Context(), syncContext, work.Name)
			if err != nil {
				t.Errorf("Should be success with no err: %v", err)
			}

			c.validate(t, controller.dynamicClient, controller.workClient, controller.kubeClient)

			// Verify ObservedGeneration is set in ManifestApplied conditions
			if len(c.expectedWorkAction) > 0 {
				var actualWorkActions []clienttesting.Action
				for _, workAction := range controller.workClient.Actions() {
					if workAction.GetResource().Resource == "manifestworks" {
						actualWorkActions = append(actualWorkActions, workAction)
					}
				}
				if len(actualWorkActions) > 0 {
					if patchAction, ok := actualWorkActions[len(actualWorkActions)-1].(clienttesting.PatchActionImpl); ok {
						patchedWork := &workapiv1.ManifestWork{}
						if err := json.Unmarshal(patchAction.Patch, patchedWork); err == nil {
							// Get the expected generation from the original work object, not the patch payload
							expectedGeneration := work.Generation
							for _, manifest := range patchedWork.Status.ResourceStatus.Manifests {
								appliedCond := meta.FindStatusCondition(manifest.Conditions, workapiv1.ManifestApplied)
								if appliedCond != nil && appliedCond.ObservedGeneration != expectedGeneration {
									t.Errorf("Expected ObservedGeneration %d in ManifestApplied condition, got %d",
										expectedGeneration, appliedCond.ObservedGeneration)
								}
							}
						}
					}
				}
			}
		})
	}
}

// Test applying resource failed
func TestFailedToApplyResource(t *testing.T) {
	t.Run("generic apply failure", func(t *testing.T) {
		tc := newTestCase("multiple create&update resource").
			withWorkManifest(testingcommon.NewUnstructured(
				"v1", "Secret", "ns1", "test"),
				testingcommon.NewUnstructured("v1", "Secret", "ns2", "test")).
			withSpokeObject(spoketesting.NewSecret("test", "ns1", "value2")).
			withExpectedWorkAction("patch").
			withAppliedWorkAction("create").
			withExpectedKubeAction("get", "delete", "create", "get", "create").
			withExpectedManifestCondition(
				expectedCondition(workapiv1.ManifestApplied, metav1.ConditionTrue),
				expectedCondition(workapiv1.ManifestApplied, metav1.ConditionFalse)).
			withExpectedWorkCondition(expectedCondition(workapiv1.WorkApplied, metav1.ConditionFalse))

		work, workKey := tc.newManifestWork()
		controller := newController(t, work, nil, spoketesting.NewFakeRestMapper()).withKubeObject(tc.spokeObject...).withUnstructuredObject()

		// Add a reactor on fake client to throw error when creating secret on namespace ns2
		controller.kubeClient.PrependReactor("create", "secrets", func(action clienttesting.Action) (handled bool, ret runtime.Object, err error) {
			if action.GetVerb() != "create" {
				return false, nil, nil
			}

			createAction := action.(clienttesting.CreateActionImpl)
			createObject := createAction.Object.(*corev1.Secret)
			if createObject.Namespace == "ns1" {
				return false, createObject, nil
			}

			return true, &corev1.Secret{}, fmt.Errorf("fake error")
		})
		syncContext := testingcommon.NewFakeSyncContext(t, workKey)
		err := controller.toController().sync(t.Context(), syncContext, work.Name)
		if err == nil {
			t.Errorf("Should return an err")
		}

		tc.validate(t, controller.dynamicClient, controller.workClient, controller.kubeClient)
	})

	t.Run("SSA ignoreField error produces AppliedManifestSSAIgnoreFieldError", func(t *testing.T) {
		manifest := testingcommon.NewUnstructuredWithContent(
			"v1", "NewObject", "ns1", "n1",
			map[string]interface{}{"spec": map[string]interface{}{"key1": "val1"}})

		existingObject := testingcommon.NewUnstructuredWithContent(
			"v1", "NewObject", "ns1", "n1",
			map[string]interface{}{"spec": map[string]interface{}{"key1": "val2"}})

		ssaConfig := workapiv1.ManifestConfigOption{
			ResourceIdentifier: workapiv1.ResourceIdentifier{
				Group:     "",
				Resource:  "newobjects",
				Namespace: "ns1",
				Name:      "n1",
			},
			UpdateStrategy: &workapiv1.UpdateStrategy{
				Type: workapiv1.UpdateStrategyTypeServerSideApply,
				ServerSideApply: &workapiv1.ServerSideApplyConfig{
					FieldManager: "test-agent",
					IgnoreFields: []workapiv1.IgnoreField{
						{
							Condition:         workapiv1.IgnoreFieldsConditionOnSpokePresent,
							JQPathExpressions: []string{".spec.containers[] | invalid syntax here"},
						},
					},
				},
			},
		}

		tc := newTestCase("SSA with invalid JQ ignoreField").
			withWorkManifest(manifest).
			withSpokeDynamicObject(existingObject).
			withManifestConfig(ssaConfig).
			withExpectedWorkAction("patch").
			withAppliedWorkAction("create").
			withExpectedManifestCondition(metav1.Condition{
				Type:   workapiv1.ManifestApplied,
				Status: metav1.ConditionFalse,
				Reason: workapiv1.AppliedManifestSSAIgnoreFieldError,
			}).
			withExpectedWorkCondition(expectedCondition(workapiv1.WorkApplied, metav1.ConditionFalse))

		work, workKey := tc.newManifestWork()
		controller := newController(t, work, nil, spoketesting.NewFakeRestMapper()).
			withKubeObject(tc.spokeObject...).
			withUnstructuredObject(tc.spokeDynamicObject...)

		syncContext := testingcommon.NewFakeSyncContext(t, workKey)
		err := controller.toController().sync(t.Context(), syncContext, work.Name)
		if err == nil {
			t.Errorf("Expected an error from sync due to invalid JQ expression")
		}

		tc.validate(t, controller.dynamicClient, controller.workClient, controller.kubeClient)

		// Additionally verify the patched ManifestWork status has the correct reason and message
		for _, action := range controller.workClient.Actions() {
			if action.GetResource().Resource == "manifestworks" {
				if patchAction, ok := action.(clienttesting.PatchActionImpl); ok {
					patchedWork := &workapiv1.ManifestWork{}
					if err := json.Unmarshal(patchAction.Patch, patchedWork); err != nil {
						t.Fatal(err)
					}
					for _, manifest := range patchedWork.Status.ResourceStatus.Manifests {
						for _, cond := range manifest.Conditions {
							if cond.Type == workapiv1.ManifestApplied {
								if cond.Reason != workapiv1.AppliedManifestSSAIgnoreFieldError {
									t.Errorf("expected manifest condition reason %s, got %s",
										workapiv1.AppliedManifestSSAIgnoreFieldError, cond.Reason)
								}
								if cond.Status != metav1.ConditionFalse {
									t.Errorf("expected manifest condition status False, got %s", cond.Status)
								}
								if !strings.Contains(cond.Message, "Failed to process ignoreFields") {
									t.Errorf("expected message to contain 'Failed to process ignoreFields', got %q", cond.Message)
								}
							}
						}
					}
				}
			}
		}
	})
}

// TestSyncDeletesResourceDroppedAfterWorkStatusPatchConflict checks that a resource created in a sync whose
// manifestwork status patch conflicts is still deleted when the next generation of the manifestwork drops it.
func TestSyncDeletesResourceDroppedAfterWorkStatusPatchConflict(t *testing.T) {
	work, workKey := newTestCase("delete resource dropped after a status patch conflict").
		withWorkManifest(
			testingcommon.NewUnstructured("v1", "NewObject", "ns1", "keep"),
			testingcommon.NewUnstructured("v1", "NewObject", "ns1", "drop")).
		newManifestWork()
	work.Generation = 1
	controller := newController(t, work, nil, spoketesting.NewFakeRestMapper()).
		withKubeObject().
		withUnstructuredObject()
	syncController := controller.toController()
	syncController.reconcilers = append(syncController.reconcilers, &appliedManifestWorkReconciler{
		spokeDynamicClient: controller.dynamicClient,
		rateLimiter:        workqueue.NewTypedItemExponentialFailureRateLimiter[string](0, time.Second),
	})

	// Only the first manifestwork status patch conflicts.
	conflicted := false
	controller.workClient.PrependReactor("patch", "manifestworks",
		func(action clienttesting.Action) (handled bool, ret runtime.Object, err error) {
			if action.GetSubresource() != "status" || conflicted {
				return false, nil, nil
			}
			conflicted = true
			return true, nil, errors.NewConflict(action.GetResource().GroupResource(), work.Name,
				fmt.Errorf("the object has been modified"))
		})

	syncContext := testingcommon.NewFakeSyncContext(t, workKey)
	if err := syncController.sync(t.Context(), syncContext, work.Name); err == nil {
		t.Fatal("expected the status patch conflict, got nil")
	}

	// Sync the next generation, which drops "drop", with the appliedmanifestwork that the first sync left.
	appliedWorks, err := controller.workClient.WorkV1().AppliedManifestWorks().List(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(appliedWorks.Items) != 1 {
		t.Fatalf("expected 1 appliedmanifestwork, got %d", len(appliedWorks.Items))
	}
	newWork := work.DeepCopy()
	newWork.Generation = 2
	newWork.Spec.Workload.Manifests = newWork.Spec.Workload.Manifests[:1]
	informerFactory := workinformers.NewSharedInformerFactory(controller.workClient, 5*time.Minute)
	if err := informerFactory.Work().V1().ManifestWorks().Informer().GetStore().Add(newWork); err != nil {
		t.Fatal(err)
	}
	if err := informerFactory.Work().V1().AppliedManifestWorks().Informer().GetStore().Add(&appliedWorks.Items[0]); err != nil {
		t.Fatal(err)
	}
	syncController.manifestWorkLister = informerFactory.Work().V1().ManifestWorks().Lister().ManifestWorks("cluster1")
	syncController.appliedManifestWorkLister = informerFactory.Work().V1().AppliedManifestWorks().Lister()

	if err := syncController.sync(t.Context(), syncContext, work.Name); err != nil {
		t.Fatal(err)
	}

	gvr := schema.GroupVersionResource{Version: "v1", Resource: "newobjects"}
	if _, err := controller.dynamicClient.Resource(gvr).Namespace("ns1").Get(
		t.Context(), "drop", metav1.GetOptions{}); !errors.IsNotFound(err) {
		t.Errorf("expected ns1/drop to be deleted, got error %v", err)
	}
	if _, err := controller.dynamicClient.Resource(gvr).Namespace("ns1").Get(
		t.Context(), "keep", metav1.GetOptions{}); err != nil {
		t.Errorf("expected ns1/keep to stay, got error %v", err)
	}
}

func TestUpdateStrategy(t *testing.T) {
	cases := []*testCase{
		newTestCase("update single resource with nil updateStrategy").
			withWorkManifest(testingcommon.NewUnstructuredWithContent(
				"v1", "NewObject", "ns1", "n1",
				map[string]interface{}{"spec": map[string]interface{}{"key1": "val1"}})).
			withSpokeDynamicObject(testingcommon.NewUnstructuredWithContent(
				"v1", "NewObject", "ns1", "n1",
				map[string]interface{}{"spec": map[string]interface{}{"key1": "val2"}})).
			withManifestConfig(newManifestConfigOption(
				"", "newobjects", "ns1", "n1", nil)).
			withExpectedWorkAction("patch").
			withAppliedWorkAction("create").
			withExpectedDynamicAction("get", "update").
			withExpectedManifestCondition(expectedCondition(workapiv1.ManifestApplied, metav1.ConditionTrue)).
			withExpectedWorkCondition(expectedCondition(workapiv1.WorkApplied, metav1.ConditionTrue)),
		newTestCase("update single resource with update updateStrategy").
			withWorkManifest(testingcommon.NewUnstructuredWithContent(
				"v1", "NewObject", "ns1", "n1",
				map[string]interface{}{"spec": map[string]interface{}{"key1": "val1"}})).
			withSpokeDynamicObject(testingcommon.NewUnstructuredWithContent(
				"v1", "NewObject", "ns1", "n1",
				map[string]interface{}{"spec": map[string]interface{}{"key1": "val2"}})).
			withManifestConfig(newManifestConfigOption(
				"", "newobjects", "ns1", "n1",
				&workapiv1.UpdateStrategy{Type: workapiv1.UpdateStrategyTypeUpdate})).
			withExpectedWorkAction("patch").
			withAppliedWorkAction("create").
			withExpectedDynamicAction("get", "update").
			withExpectedManifestCondition(expectedCondition(workapiv1.ManifestApplied, metav1.ConditionTrue)).
			withExpectedWorkCondition(expectedCondition(workapiv1.WorkApplied, metav1.ConditionTrue)),
		newTestCase("create single resource with updateStrategy not found").
			withWorkManifest(testingcommon.NewUnstructuredWithContent(
				"v1", "NewObject", "ns1", "n1",
				map[string]interface{}{"spec": map[string]interface{}{"key1": "val1"}})).
			withSpokeDynamicObject(testingcommon.NewUnstructuredWithContent(
				"v1", "NewObject", "ns1", "n1",
				map[string]interface{}{"spec": map[string]interface{}{"key1": "val2"}})).
			withManifestConfig(newManifestConfigOption(
				"", "newobjects", "ns1", "n2",
				&workapiv1.UpdateStrategy{Type: workapiv1.UpdateStrategyTypeServerSideApply})).
			withExpectedWorkAction("patch").
			withAppliedWorkAction("create").
			withExpectedDynamicAction("get", "update").
			withExpectedManifestCondition(expectedCondition(workapiv1.ManifestApplied, metav1.ConditionTrue)).
			withExpectedWorkCondition(expectedCondition(workapiv1.WorkApplied, metav1.ConditionTrue)),
		newTestCase("create single resource with server side apply updateStrategy").
			withWorkManifest(testingcommon.NewUnstructuredWithContent(
				"v1", "NewObject", "ns1", "n1",
				map[string]interface{}{"spec": map[string]interface{}{"key1": "val1"}})).
			withManifestConfig(newManifestConfigOption(
				"", "newobjects", "ns1", "n1",
				&workapiv1.UpdateStrategy{Type: workapiv1.UpdateStrategyTypeServerSideApply})).
			withExpectedWorkAction("patch").
			withAppliedWorkAction("create").
			withExpectedDynamicAction("patch", "patch").
			withExpectedManifestCondition(expectedCondition(workapiv1.ManifestApplied, metav1.ConditionTrue)).
			withExpectedWorkCondition(expectedCondition(workapiv1.WorkApplied, metav1.ConditionTrue)),
		newTestCase("update single resource with server side apply updateStrategy").
			withWorkManifest(testingcommon.NewUnstructuredWithContent(
				"v1", "NewObject", "ns1", "n1",
				map[string]interface{}{"spec": map[string]interface{}{"key1": "val1"}})).
			withSpokeDynamicObject(testingcommon.NewUnstructuredWithContent(
				"v1", "NewObject", "ns1", "n1",
				map[string]interface{}{"spec": map[string]interface{}{"key1": "val2"}})).
			withManifestConfig(newManifestConfigOption(
				"", "newobjects", "ns1", "n1",
				&workapiv1.UpdateStrategy{Type: workapiv1.UpdateStrategyTypeServerSideApply})).
			withExpectedWorkAction("patch").
			withAppliedWorkAction("create").
			withExpectedDynamicAction("patch", "patch").
			withExpectedManifestCondition(expectedCondition(workapiv1.ManifestApplied, metav1.ConditionTrue)).
			withExpectedWorkCondition(expectedCondition(workapiv1.WorkApplied, metav1.ConditionTrue)),
		newTestCase("update single resource with create only updateStrategy").
			withWorkManifest(testingcommon.NewUnstructuredWithContent(
				"v1", "NewObject", "ns1", "n1",
				map[string]interface{}{"spec": map[string]interface{}{"key1": "val1"}})).
			withSpokeDynamicObject(testingcommon.NewUnstructuredWithContent(
				"v1", "NewObject", "ns1", "n1",
				map[string]interface{}{"spec": map[string]interface{}{"key1": "val2"}})).
			withManifestConfig(newManifestConfigOption(
				"", "newobjects", "ns*", "*",
				&workapiv1.UpdateStrategy{Type: workapiv1.UpdateStrategyTypeCreateOnly})).
			withExpectedWorkAction("patch").
			withAppliedWorkAction("create").
			withExpectedDynamicAction("get", "patch").
			withExpectedManifestCondition(expectedCondition(workapiv1.ManifestApplied, metav1.ConditionTrue)).
			withExpectedWorkCondition(expectedCondition(workapiv1.WorkApplied, metav1.ConditionTrue)),
		newTestCase("update multi resources with create only updateStrategy").
			withWorkManifest(testingcommon.NewUnstructuredWithContent(
				"v1", "NewObject", "ns1", "n1",
				map[string]interface{}{"spec": map[string]interface{}{"key1": "val1"}}),
				testingcommon.NewUnstructuredWithContent(
					"v1", "NewObject", "ns2", "n2",
					map[string]interface{}{"spec": map[string]interface{}{"key2": "val2"}})).
			withSpokeDynamicObject(testingcommon.NewUnstructuredWithContent(
				"v1", "NewObject", "ns1", "n1",
				map[string]interface{}{"spec": map[string]interface{}{"key2": "val2"}}),
				testingcommon.NewUnstructuredWithContent(
					"v1", "NewObject", "ns2", "n2",
					map[string]interface{}{"spec": map[string]interface{}{"key1": "val1"}})).
			withManifestConfig(newManifestConfigOption(
				"", "newobjects", "ns*", "*",
				&workapiv1.UpdateStrategy{Type: workapiv1.UpdateStrategyTypeCreateOnly})).
			withExpectedWorkAction("patch").
			withAppliedWorkAction("create").
			withExpectedDynamicAction("get", "patch", "get", "patch").
			withExpectedManifestCondition(expectedCondition(workapiv1.ManifestApplied, metav1.ConditionTrue)).
			withExpectedWorkCondition(expectedCondition(workapiv1.WorkApplied, metav1.ConditionTrue)),
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			work, workKey := c.newManifestWork()
			controller := newController(t, work, nil, spoketesting.NewFakeRestMapper()).
				withKubeObject(c.spokeObject...).
				withUnstructuredObject(c.spokeDynamicObject...)

			// The default reactor doesn't support apply, so we need our own (trivial) reactor
			controller.dynamicClient.PrependReactor("patch", "newobjects",
				func(action clienttesting.Action) (handled bool, ret runtime.Object, err error) {
					// clusterroleaggregator drops returned objects so no point in constructing them
					return true, testingcommon.NewUnstructuredWithContent(
						"v1", "NewObject", "ns1", "n1",
						map[string]interface{}{"spec": map[string]interface{}{"key1": "val1"}}), nil
				})
			syncContext := testingcommon.NewFakeSyncContext(t, workKey)
			err := controller.toController().sync(t.Context(), syncContext, work.Name)
			if err != nil {
				t.Errorf("Should be success with no err: %v", err)
			}

			c.validate(t, controller.dynamicClient, controller.workClient, controller.kubeClient)
		})
	}
}

func TestServerSideApplyConflict(t *testing.T) {
	testCase := newTestCase("update single resource with server side apply updateStrategy").
		withWorkManifest(testingcommon.NewUnstructuredWithContent(
			"v1", "NewObject", "ns1", "n1",
			map[string]interface{}{"spec": map[string]interface{}{"key1": "val1"}})).
		withSpokeDynamicObject(testingcommon.NewUnstructuredWithContent(
			"v1", "NewObject", "ns1", "n1",
			map[string]interface{}{"spec": map[string]interface{}{"key1": "val2"}})).
		withManifestConfig(newManifestConfigOption(
			"", "newobjects", "ns1", "n1",
			&workapiv1.UpdateStrategy{Type: workapiv1.UpdateStrategyTypeServerSideApply})).
		withExpectedWorkAction("patch").
		withAppliedWorkAction("create").
		withExpectedDynamicAction("patch").
		withExpectedManifestCondition(expectedCondition(workapiv1.ManifestApplied, metav1.ConditionFalse)).
		withExpectedWorkCondition(expectedCondition(workapiv1.WorkApplied, metav1.ConditionFalse))

	work, workKey := testCase.newManifestWork()
	controller := newController(t, work, nil, spoketesting.NewFakeRestMapper()).
		withKubeObject(testCase.spokeObject...).
		withUnstructuredObject(testCase.spokeDynamicObject...)

	// The default reactor doesn't support apply, so we need our own (trivial) reactor
	controller.dynamicClient.PrependReactor("patch", "newobjects", func(action clienttesting.Action) (handled bool, ret runtime.Object, err error) {
		return true, nil, errors.NewConflict(schema.GroupResource{Resource: "newobjects"}, "n1", fmt.Errorf("conflict error"))
	})
	syncContext := testingcommon.NewFakeSyncContext(t, workKey)
	err := controller.toController().sync(t.Context(), syncContext, work.Name)
	if err != nil {
		t.Errorf("Should be success with no err: %v", err)
	}

	testCase.validate(t, controller.dynamicClient, controller.workClient, controller.kubeClient)
}

func newManifestConfigOption(
	group, resource, namespace, name string, strategy *workapiv1.UpdateStrategy, rules ...workapiv1.ConditionRule,
) workapiv1.ManifestConfigOption {
	return workapiv1.ManifestConfigOption{
		ResourceIdentifier: workapiv1.ResourceIdentifier{
			Resource:  resource,
			Group:     group,
			Namespace: namespace,
			Name:      name,
		},
		UpdateStrategy: strategy,
		ConditionRules: rules,
	}
}

func TestAllInCondition(t *testing.T) {
	cases := []struct {
		name               string
		conditionType      string
		manifestConditions []workapiv1.ManifestCondition
		expected           []bool
	}{
		{
			name:          "condition does not exist",
			conditionType: "one",
			manifestConditions: []workapiv1.ManifestCondition{
				newManifestCondition(0, "resource0", newCondition("two", string(metav1.ConditionTrue), "my-reason", "my-message", 0, nil)),
				newManifestCondition(1, "resource1", newCondition("two", string(metav1.ConditionFalse), "my-reason", "my-message", 0, nil)),
			},
			expected: []bool{false, false},
		},
		{
			name:          "all manifests are in the condition",
			conditionType: "one",
			manifestConditions: []workapiv1.ManifestCondition{
				newManifestCondition(0, "resource0", newCondition("one", string(metav1.ConditionTrue), "my-reason", "my-message", 0, nil)),
				newManifestCondition(1, "resource1", newCondition("one", string(metav1.ConditionTrue), "my-reason", "my-message", 0, nil)),
				newManifestCondition(2, "resource0", newCondition("two", string(metav1.ConditionTrue), "my-reason", "my-message", 0, nil)),
				newManifestCondition(3, "resource1", newCondition("two", string(metav1.ConditionFalse), "my-reason", "my-message", 0, nil)),
			},
			expected: []bool{true, true},
		},
		{
			name:          "one of manifests is not in the condition",
			conditionType: "two",
			manifestConditions: []workapiv1.ManifestCondition{
				newManifestCondition(0, "resource0", newCondition("one", string(metav1.ConditionTrue), "my-reason", "my-message", 0, nil)),
				newManifestCondition(1, "resource1", newCondition("one", string(metav1.ConditionTrue), "my-reason", "my-message", 0, nil)),
				newManifestCondition(2, "resource0", newCondition("two", string(metav1.ConditionTrue), "my-reason", "my-message", 0, nil)),
				newManifestCondition(3, "resource1", newCondition("two", string(metav1.ConditionFalse), "my-reason", "my-message", 0, nil)),
			},
			expected: []bool{false, true},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			inCondition, exists := allInCondition(c.conditionType, c.manifestConditions)
			if c.expected[0] != inCondition {
				t.Errorf("expected %t, but %t", c.expected[0], inCondition)
			}

			if c.expected[1] != exists {
				t.Errorf("expected %t, but %t", c.expected[1], exists)
			}
		})
	}
}

func TestBuildResourceMeta(t *testing.T) {
	var secret *corev1.Secret
	var u *unstructured.Unstructured

	cases := []struct {
		name       string
		object     runtime.Object
		restMapper meta.RESTMapper
		expected   workapiv1.ManifestResourceMeta
	}{
		{
			name:     "build meta for non-unstructured object",
			object:   spoketesting.NewSecret("test", "ns1", "value2"),
			expected: workapiv1.ManifestResourceMeta{Version: "v1", Kind: "Secret", Namespace: "ns1", Name: "test"},
		},
		{
			name:       "build meta for non-unstructured object with rest mapper",
			object:     spoketesting.NewSecret("test", "ns1", "value2"),
			restMapper: spoketesting.NewFakeRestMapper(),
			expected:   workapiv1.ManifestResourceMeta{Version: "v1", Kind: "Secret", Resource: "secrets", Namespace: "ns1", Name: "test"},
		},
		{
			name:     "build meta for non-unstructured nil",
			object:   secret,
			expected: workapiv1.ManifestResourceMeta{},
		},
		{
			name:     "build meta for unstructured object",
			object:   testingcommon.NewUnstructured("v1", "Kind1", "ns1", "n1"),
			expected: workapiv1.ManifestResourceMeta{Version: "v1", Kind: "Kind1", Namespace: "ns1", Name: "n1"},
		},
		{
			name:       "build meta for unstructured object with rest mapper",
			object:     testingcommon.NewUnstructured("v1", "NewObject", "ns1", "n1"),
			restMapper: spoketesting.NewFakeRestMapper(),
			expected:   workapiv1.ManifestResourceMeta{Version: "v1", Kind: "NewObject", Resource: "newobjects", Namespace: "ns1", Name: "n1"},
		},
		{
			name:     "build meta for unstructured nil",
			object:   u,
			expected: workapiv1.ManifestResourceMeta{},
		},
		{
			name:     "build meta with nil",
			object:   nil,
			expected: workapiv1.ManifestResourceMeta{},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			actual, _, err := helper.BuildResourceMeta(0, c.object, c.restMapper)
			if err != nil {
				t.Errorf("Should be success with no err: %v", err)
			}

			actual.Ordinal = c.expected.Ordinal
			if !equality.Semantic.DeepEqual(actual, c.expected) {
				t.Errorf("%s", cmp.Diff(actual, c.expected))
			}
		})
	}
}

func TestBuildManifestResourceMeta(t *testing.T) {
	cases := []struct {
		name           string
		applyResult    runtime.Object
		manifestObject runtime.Object
		restMapper     meta.RESTMapper
		expected       workapiv1.ManifestResourceMeta
	}{
		{
			name:           "fall back to manifest",
			manifestObject: spoketesting.NewSecret("test2", "ns2", "value2"),
			restMapper:     spoketesting.NewFakeRestMapper(),
			expected:       workapiv1.ManifestResourceMeta{Version: "v1", Kind: "Secret", Resource: "secrets", Namespace: "ns2", Name: "test2"},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			actual, _, err := helper.BuildResourceMeta(0, c.manifestObject, c.restMapper)
			if err != nil {
				t.Errorf("Should be success with no err: %v", err)
			}

			actual.Ordinal = c.expected.Ordinal
			if !equality.Semantic.DeepEqual(actual, c.expected) {
				t.Errorf("%s", cmp.Diff(actual, c.expected))
			}
		})
	}
}

func TestManageOwner(t *testing.T) {
	testGVR := schema.GroupVersionResource{Version: "v1", Resource: "secrets"}

	namespace := "testns"

	name := "test"

	cases := []struct {
		name         string
		deleteOption *workapiv1.DeleteOption
		owner        metav1.OwnerReference
		expectOwner  metav1.OwnerReference
	}{
		{
			name:        "foreground by default",
			owner:       metav1.OwnerReference{UID: defaultOwner},
			expectOwner: metav1.OwnerReference{UID: defaultOwner},
		},
		{
			name:         "orphan the resource",
			owner:        metav1.OwnerReference{UID: defaultOwner},
			deleteOption: &workapiv1.DeleteOption{PropagationPolicy: workapiv1.DeletePropagationPolicyTypeOrphan},
			expectOwner:  metav1.OwnerReference{UID: "testowner-"},
		},
		{
			name:         "add owner if no orphan rule with selectively orphan",
			owner:        metav1.OwnerReference{UID: defaultOwner},
			deleteOption: &workapiv1.DeleteOption{PropagationPolicy: workapiv1.DeletePropagationPolicyTypeSelectivelyOrphan},
			expectOwner:  metav1.OwnerReference{UID: defaultOwner},
		},
		{
			name:  "orphan the resource with selectively orphan",
			owner: metav1.OwnerReference{UID: defaultOwner},
			deleteOption: &workapiv1.DeleteOption{
				PropagationPolicy: workapiv1.DeletePropagationPolicyTypeSelectivelyOrphan,
				SelectivelyOrphan: &workapiv1.SelectivelyOrphan{
					OrphaningRules: []workapiv1.OrphaningRule{
						{
							Group:     "",
							Resource:  "secrets",
							Namespace: namespace,
							Name:      name,
						},
					},
				},
			},
			expectOwner: metav1.OwnerReference{UID: "testowner-"},
		},
		{
			name:  "add owner if resourcec is not matched in orphan rule with selectively orphan",
			owner: metav1.OwnerReference{UID: defaultOwner},
			deleteOption: &workapiv1.DeleteOption{
				PropagationPolicy: workapiv1.DeletePropagationPolicyTypeSelectivelyOrphan,
				SelectivelyOrphan: &workapiv1.SelectivelyOrphan{
					OrphaningRules: []workapiv1.OrphaningRule{
						{
							Group:     "",
							Resource:  "secrets",
							Namespace: "testns1",
							Name:      name,
						},
					},
				},
			},
			expectOwner: metav1.OwnerReference{UID: defaultOwner},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			owner := manageOwnerRef(helper.OwnedByTheWork(testGVR, namespace, name, c.deleteOption), c.owner)

			if !equality.Semantic.DeepEqual(owner, c.expectOwner) {
				t.Errorf("Expect owner is %v, but got %v", c.expectOwner, owner)
			}
		})
	}
}

func TestOnAddFunc(t *testing.T) {
	cases := []struct {
		name         string
		obj          interface{}
		expectQueued bool
	}{
		{
			name: "object with finalizer should be queued",
			obj: &workapiv1.ManifestWork{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-work",
					Finalizers: []string{workapiv1.ManifestWorkFinalizer},
				},
			},
			expectQueued: true,
		},
		{
			name: "object without finalizer should not be queued",
			obj: &workapiv1.ManifestWork{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-work",
					Finalizers: []string{},
				},
			},
			expectQueued: false,
		},
		{
			name: "object with other finalizers should not be queued",
			obj: &workapiv1.ManifestWork{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-work",
					Finalizers: []string{"other.finalizer"},
				},
			},
			expectQueued: false,
		},
		{
			name: "object with multiple finalizers including manifest work finalizer should be queued",
			obj: &workapiv1.ManifestWork{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-work",
					Finalizers: []string{"other.finalizer", workapiv1.ManifestWorkFinalizer},
				},
			},
			expectQueued: true,
		},
		{
			name:         "invalid object should not queue anything",
			obj:          "invalid-object",
			expectQueued: false,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			queue := workqueue.NewTypedRateLimitingQueue[string](workqueue.DefaultTypedControllerRateLimiter[string]())
			addFunc := onAddFunc(queue)

			addFunc(c.obj)

			queueLen := queue.Len()

			if c.expectQueued && queueLen == 0 {
				t.Errorf("Expected object to be queued but queue is empty")
			}
			if !c.expectQueued && queueLen > 0 {
				t.Errorf("Expected object not to be queued but queue has %d items", queueLen)
			}

			if queueLen > 0 {
				item, _ := queue.Get()
				queue.Done(item)
				if c.expectQueued {
					expectedName := c.obj.(*workapiv1.ManifestWork).Name
					if item != expectedName {
						t.Errorf("Expected queued item to be %s but got %s", expectedName, item)
					}
				}
			}
		})
	}
}

func TestOnUpdateFunc(t *testing.T) {
	cases := []struct {
		name         string
		oldObj       interface{}
		newObj       interface{}
		expectQueued bool
	}{
		{
			name: "object with finalizer and spec change should be queued",
			oldObj: &workapiv1.ManifestWork{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-work",
					Generation: 1,
					Finalizers: []string{workapiv1.ManifestWorkFinalizer},
				},
				Spec: workapiv1.ManifestWorkSpec{
					DeleteOption: &workapiv1.DeleteOption{
						PropagationPolicy: workapiv1.DeletePropagationPolicyTypeForeground,
					},
				},
			},
			newObj: &workapiv1.ManifestWork{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-work",
					Generation: 2,
					Finalizers: []string{workapiv1.ManifestWorkFinalizer},
				},
				Spec: workapiv1.ManifestWorkSpec{
					DeleteOption: &workapiv1.DeleteOption{
						PropagationPolicy: workapiv1.DeletePropagationPolicyTypeOrphan,
					},
				},
			},
			expectQueued: true,
		},
		{
			name: "object with finalizer added should be queued",
			oldObj: &workapiv1.ManifestWork{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-work",
					Generation: 1,
					Finalizers: []string{},
				},
			},
			newObj: &workapiv1.ManifestWork{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-work",
					Generation: 1,
					Finalizers: []string{workapiv1.ManifestWorkFinalizer},
				},
			},
			expectQueued: true,
		},
		{
			name: "object with finalizer but no generation change should not be queued",
			oldObj: &workapiv1.ManifestWork{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-work",
					Generation: 1,
					Finalizers: []string{workapiv1.ManifestWorkFinalizer},
				},
			},
			newObj: &workapiv1.ManifestWork{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-work",
					Generation: 1,
					Finalizers: []string{workapiv1.ManifestWorkFinalizer},
				},
			},
			expectQueued: false,
		},
		{
			name: "object without finalizer should not be queued",
			oldObj: &workapiv1.ManifestWork{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-work",
					Generation: 1,
					Finalizers: []string{},
				},
			},
			newObj: &workapiv1.ManifestWork{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-work",
					Generation: 2,
					Finalizers: []string{},
				},
			},
			expectQueued: false,
		},
		{
			name: "object where finalizer was removed should not be queued",
			oldObj: &workapiv1.ManifestWork{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-work",
					Generation: 1,
					Finalizers: []string{workapiv1.ManifestWorkFinalizer},
				},
			},
			newObj: &workapiv1.ManifestWork{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-work",
					Generation: 2,
					Finalizers: []string{},
				},
			},
			expectQueued: false,
		},
		{
			name: "invalid new object should not queue anything",
			oldObj: &workapiv1.ManifestWork{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-work",
					Generation: 1,
					Finalizers: []string{workapiv1.ManifestWorkFinalizer},
				},
			},
			newObj:       "invalid-object",
			expectQueued: false,
		},
		{
			name:   "invalid old object should not queue anything",
			oldObj: "invalid-object",
			newObj: &workapiv1.ManifestWork{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-work",
					Generation: 2,
					Finalizers: []string{workapiv1.ManifestWorkFinalizer},
				},
			},
			expectQueued: false,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			queue := workqueue.NewTypedRateLimitingQueue[string](workqueue.DefaultTypedControllerRateLimiter[string]())
			updateFunc := onUpdateFunc(queue)

			updateFunc(c.oldObj, c.newObj)

			queueLen := queue.Len()

			if c.expectQueued && queueLen == 0 {
				t.Errorf("Expected object to be queued but queue is empty")
			}
			if !c.expectQueued && queueLen > 0 {
				t.Errorf("Expected object not to be queued but queue has %d items", queueLen)
			}

			if queueLen > 0 {
				item, _ := queue.Get()
				queue.Done(item)
				if c.expectQueued {
					expectedName := c.newObj.(*workapiv1.ManifestWork).Name
					if item != expectedName {
						t.Errorf("Expected queued item to be %s but got %s", expectedName, item)
					}
				}
			}
		})
	}
}

func TestKindOrder(t *testing.T) {
	cases := []struct {
		name     string
		obj      *unstructured.Unstructured
		expected int
	}{
		{
			name:     "nil object",
			obj:      nil,
			expected: 1001,
		},
		{
			name:     "Namespace",
			obj:      testingcommon.NewUnstructured("v1", "Namespace", "", "test"),
			expected: 0,
		},
		{
			name:     "ServiceAccount",
			obj:      testingcommon.NewUnstructured("v1", "ServiceAccount", "ns1", "test"),
			expected: 2,
		},
		{
			name:     "Deployment",
			obj:      testingcommon.NewUnstructured("apps/v1", "Deployment", "ns1", "test"),
			expected: 5,
		},
		{
			name:     "unknown kind",
			obj:      testingcommon.NewUnstructured("v1", "SomeCustomResource", "ns1", "test"),
			expected: 1000,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			actual := kindOrder(c.obj)
			if actual != c.expected {
				t.Errorf("expected %d, got %d", c.expected, actual)
			}
		})
	}
}

func TestParseAndSortManifests(t *testing.T) {
	toRawManifest := func(obj *unstructured.Unstructured) workapiv1.Manifest {
		raw, _ := obj.MarshalJSON()
		return workapiv1.Manifest{RawExtension: runtime.RawExtension{Raw: raw}}
	}

	cases := []struct {
		name              string
		manifests         []workapiv1.Manifest
		expectedSpecOrder []int
		expectedKinds     []string
	}{
		{
			name: "single manifest unchanged",
			manifests: []workapiv1.Manifest{
				toRawManifest(testingcommon.NewUnstructured("v1", "Secret", "ns1", "s1")),
			},
			expectedSpecOrder: []int{0},
			expectedKinds:     []string{"Secret"},
		},
		{
			name: "same kind preserves spec order",
			manifests: []workapiv1.Manifest{
				toRawManifest(testingcommon.NewUnstructured("v1", "Secret", "ns1", "s1")),
				toRawManifest(testingcommon.NewUnstructured("v1", "Secret", "ns2", "s2")),
			},
			expectedSpecOrder: []int{0, 1},
			expectedKinds:     []string{"Secret", "Secret"},
		},
		{
			name: "deployment sorted after service account",
			manifests: []workapiv1.Manifest{
				toRawManifest(testingcommon.NewUnstructured("apps/v1", "Deployment", "ns1", "deploy")),
				toRawManifest(testingcommon.NewUnstructured("v1", "ServiceAccount", "ns1", "sa")),
			},
			expectedSpecOrder: []int{1, 0},
			expectedKinds:     []string{"ServiceAccount", "Deployment"},
		},
		{
			name: "full dependency chain sorted correctly",
			manifests: []workapiv1.Manifest{
				toRawManifest(testingcommon.NewUnstructured("apps/v1", "Deployment", "ns1", "deploy")),
				toRawManifest(testingcommon.NewUnstructured("v1", "ConfigMap", "ns1", "cm")),
				toRawManifest(testingcommon.NewUnstructured("v1", "Namespace", "", "ns1")),
				toRawManifest(testingcommon.NewUnstructured("v1", "ServiceAccount", "ns1", "sa")),
				toRawManifest(testingcommon.NewUnstructured("v1", "Secret", "ns1", "secret")),
			},
			expectedSpecOrder: []int{2, 3, 1, 4, 0},
			expectedKinds:     []string{"Namespace", "ServiceAccount", "ConfigMap", "Secret", "Deployment"},
		},
		{
			name: "unknown kinds sorted after known kinds",
			manifests: []workapiv1.Manifest{
				toRawManifest(testingcommon.NewUnstructured("v1", "CustomThing", "ns1", "ct")),
				toRawManifest(testingcommon.NewUnstructured("v1", "Secret", "ns1", "s1")),
			},
			expectedSpecOrder: []int{1, 0},
			expectedKinds:     []string{"Secret", "CustomThing"},
		},
		{
			name: "stable sort preserves relative order for equal priority",
			manifests: []workapiv1.Manifest{
				toRawManifest(testingcommon.NewUnstructured("v1", "Secret", "ns1", "s1")),
				toRawManifest(testingcommon.NewUnstructured("apps/v1", "Deployment", "ns1", "d1")),
				toRawManifest(testingcommon.NewUnstructured("v1", "Secret", "ns2", "s2")),
				toRawManifest(testingcommon.NewUnstructured("apps/v1", "Deployment", "ns2", "d2")),
			},
			expectedSpecOrder: []int{0, 2, 1, 3},
			expectedKinds:     []string{"Secret", "Secret", "Deployment", "Deployment"},
		},
		{
			name:              "empty manifests",
			manifests:         []workapiv1.Manifest{},
			expectedSpecOrder: []int{},
			expectedKinds:     []string{},
		},
		{
			name: "invalid manifest JSON",
			manifests: []workapiv1.Manifest{
				{RawExtension: runtime.RawExtension{Raw: []byte("not-json")}},
				toRawManifest(testingcommon.NewUnstructured("v1", "Secret", "ns1", "s1")),
			},
			expectedSpecOrder: []int{1, 0},
			expectedKinds:     []string{"Secret", ""},
		},
	}

	reconciler := &manifestworkReconciler{restMapper: spoketesting.NewFakeRestMapper()}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ordered := reconciler.parseAndSortManifests(c.manifests)
			if len(ordered) != len(c.expectedSpecOrder) {
				t.Fatalf("expected %d items, got %d", len(c.expectedSpecOrder), len(ordered))
			}

			for i, om := range ordered {
				if om.specIndex != c.expectedSpecOrder[i] {
					t.Errorf("index %d: expected specIndex %d, got %d", i, c.expectedSpecOrder[i], om.specIndex)
				}

				kind := ""
				if om.obj != nil {
					kind = om.obj.GetKind()
				}
				if kind != c.expectedKinds[i] {
					t.Errorf("index %d: expected kind %q, got %q", i, c.expectedKinds[i], kind)
				}
			}
		})
	}
}

func TestApplyManifestsInDependencyOrder(t *testing.T) {
	// Verify that when a ManifestWork contains a Deployment (spec index 0) and a
	// Secret (spec index 1), the Secret is sorted ahead of the Deployment, but
	// results are stored at the original spec indices.
	tc := newTestCase("dependency order: sa before deployment").
		withWorkManifest(
			testingcommon.NewUnstructured("apps/v1", "Deployment", "ns1", "deploy"),
			testingcommon.NewUnstructured("v1", "Secret", "ns1", "secret"),
		).
		withExpectedWorkAction("patch").
		withAppliedWorkAction("create").
		withExpectedKubeAction("get", "create").
		withExpectedDynamicAction("get", "create").
		withExpectedManifestCondition(
			expectedCondition(workapiv1.ManifestApplied, metav1.ConditionTrue),
			expectedCondition(workapiv1.ManifestApplied, metav1.ConditionTrue),
		).
		withExpectedWorkCondition(expectedCondition(workapiv1.WorkApplied, metav1.ConditionTrue))

	work, workKey := tc.newManifestWork()
	controller := newController(t, work, nil, spoketesting.NewFakeRestMapper()).
		withKubeObject().
		withUnstructuredObject()

	syncContext := testingcommon.NewFakeSyncContext(t, workKey)
	err := controller.toController().sync(t.Context(), syncContext, work.Name)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	tc.validate(t, controller.dynamicClient, controller.workClient, controller.kubeClient)

	// Verify the ordinals in manifest conditions match original spec indices
	for _, action := range controller.workClient.Actions() {
		if action.GetResource().Resource != "manifestworks" {
			continue
		}
		patchAction, ok := action.(clienttesting.PatchActionImpl)
		if !ok {
			continue
		}
		patchedWork := &workapiv1.ManifestWork{}
		if err := json.Unmarshal(patchAction.Patch, patchedWork); err != nil {
			t.Fatal(err)
		}
		for _, mc := range patchedWork.Status.ResourceStatus.Manifests {
			switch mc.ResourceMeta.Kind {
			case "Deployment":
				if mc.ResourceMeta.Ordinal != 0 {
					t.Errorf("Deployment should have ordinal 0 (spec index), got %d", mc.ResourceMeta.Ordinal)
				}
			case "Secret":
				if mc.ResourceMeta.Ordinal != 1 {
					t.Errorf("Secret should have ordinal 1 (spec index), got %d", mc.ResourceMeta.Ordinal)
				}
			}
		}
	}

}

func TestHostingOwnerLabelChangeAndRecovery(t *testing.T) {
	work, _ := spoketesting.NewManifestWork(0)
	work.Finalizers = []string{workapiv1.ManifestWorkFinalizer}
	applied := spoketesting.NewAppliedManifestWork("", 0, "amw")
	applied.Labels = map[string]string{helper.HostingOwnerLabel: "cluster_addon"}
	work.Labels = map[string]string{helper.HostingOwnerLabel: "other_addon"}
	for _, reason := range []string{helper.HostingOwnerChanged, "AppliedManifestWorkComplete"} {
		c := newController(t, work, applied, spoketesting.NewFakeRestMapper()).withUnstructuredObject()
		queue := testingcommon.NewFakeSyncContext(t, work.Name)
		t.Cleanup(queue.Queue().ShutDown)
		if err := c.toController().sync(t.Context(), queue, work.Name); err != nil {
			t.Fatal(err)
		}
		updated, err := c.workClient.WorkV1().ManifestWorks(work.Namespace).Get(t.Context(), work.Name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		cond := meta.FindStatusCondition(updated.Status.Conditions, workapiv1.WorkApplied)
		if cond == nil || cond.Reason != reason {
			t.Fatalf("got %v, want %s", cond, reason)
		}
		work = updated
		work.Labels = applied.Labels
	}
}

func TestDeletingHostingClaimRequeuesActiveWork(t *testing.T) {
	work, _ := spoketesting.NewManifestWork(0)
	work.Finalizers = []string{workapiv1.ManifestWorkFinalizer}
	work.Labels = map[string]string{helper.HostingOwnerLabel: "cluster_addon"}
	applied := spoketesting.NewAppliedManifestWork("", 0, "amw")
	applied.Labels = work.Labels
	now := metav1.Now()
	applied.DeletionTimestamp = &now
	c := newController(t, work, applied, spoketesting.NewFakeRestMapper()).withUnstructuredObject()
	syncCtx := testingcommon.NewFakeSyncContext(t, work.Name)
	t.Cleanup(syncCtx.Queue().ShutDown)
	originalInterval := ResyncInterval
	ResyncInterval = 0
	defer func() { ResyncInterval = originalInterval }()
	if err := c.toController().sync(t.Context(), syncCtx, work.Name); err != nil {
		t.Fatal(err)
	}
	if syncCtx.Queue().Len() != 1 {
		t.Fatal("active Work needs to recreate the AppliedManifestWork after deletion")
	}
	testingcommon.AssertNoActions(t, c.dynamicClient.Actions())
}

func TestClaimRecordsRecreatedUIDOnHubStatusConflict(t *testing.T) {
	obj := testingcommon.NewUnstructured("v1", "Secret", "ns1", "claim")
	obj.SetAnnotations(map[string]string{helper.HostingAddonAnnotation: "cluster/addon"})
	work, _ := spoketesting.NewManifestWork(0, obj)
	work.Labels = map[string]string{helper.HostingOwnerLabel: "cluster_addon"}
	work.Finalizers = []string{workapiv1.ManifestWorkFinalizer}
	id := workapiv1.ResourceIdentifier{Resource: "secrets", Namespace: "ns1", Name: "claim"}
	work.Spec.ManifestConfigs = []workapiv1.ManifestConfigOption{{ResourceIdentifier: id, UpdateStrategy: &workapiv1.UpdateStrategy{
		Type: workapiv1.UpdateStrategyTypeServerSideApply, ServerSideApply: &workapiv1.ServerSideApplyConfig{Force: true},
	}}}
	applied := spoketesting.NewAppliedManifestWork("", 0, "amw")
	applied.Labels = work.Labels
	applied.Status.AppliedResources = []workapiv1.AppliedManifestResourceMeta{{ResourceIdentifier: id, Version: "v1", UID: "old"}}
	tc := newController(t, work, applied, spoketesting.NewFakeRestMapper()).withUnstructuredObject().withKubeObject()
	if err := tc.workClient.Tracker().Add(applied.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	tc.dynamicClient.PrependReactor("create", "secrets", func(a clienttesting.Action) (bool, runtime.Object, error) {
		created := a.(clienttesting.CreateAction).GetObject().(*unstructured.Unstructured).DeepCopy()
		created.SetUID("recreated")
		return true, created, nil
	})
	hubConflict := errors.NewConflict(workapiv1.Resource("manifestworks"), work.Name, fmt.Errorf("hub status changed"))
	tc.workClient.PrependReactor("patch", "manifestworks", func(_ clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, hubConflict
	})
	c := tc.toController()
	c.reconcilers = append(c.reconcilers, &appliedManifestWorkReconciler{
		spokeDynamicClient: tc.dynamicClient, rateLimiter: workqueue.DefaultTypedControllerRateLimiter[string](),
	})
	queue := testingcommon.NewFakeSyncContext(t, work.Name)
	t.Cleanup(queue.Queue().ShutDown)
	if err := c.sync(t.Context(), queue, work.Name); !stderrors.Is(err, hubConflict) {
		t.Fatalf("expected hub conflict, got %v", err)
	}
	updated, err := tc.workClient.WorkV1().AppliedManifestWorks().Get(t.Context(), applied.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := updated.Status.AppliedResources; len(got) != 1 || got[0].UID != "recreated" {
		t.Fatalf("expected the recreated UID to be recorded, got %+v", got)
	}
}
