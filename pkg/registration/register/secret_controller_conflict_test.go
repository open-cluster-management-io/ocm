package register

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/informers"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"open-cluster-management.io/sdk-go/pkg/basecontroller/events"
	"open-cluster-management.io/sdk-go/pkg/basecontroller/factory"

	testingcommon "open-cluster-management.io/ocm/pkg/common/testing"
	testinghelpers "open-cluster-management.io/ocm/pkg/registration/helpers/testing"
)

func TestSyncRecoversFromConflictWithoutLosingPendingData(t *testing.T) {
	const (
		namespace  = "test"
		secretName = "test"
	)

	latest := testinghelpers.NewHubKubeconfigSecret(
		namespace, secretName, "1", nil,
		map[string][]byte{
			"config.yaml": []byte("old-config"),
			"latest-only": []byte("latest"),
		},
	)
	latest.Labels = map[string]string{"latest": "original"}

	pending := testinghelpers.NewHubKubeconfigSecret(
		namespace, secretName, "1", nil,
		map[string][]byte{
			"config.yaml":  []byte("new-config"),
			"tls.crt":      []byte("new-cert"),
			"tls.key":      []byte("new-key"),
			"pending-only": []byte("pending"),
		},
	)
	pending.Labels = map[string]string{"stale": "true"}

	condition := &metav1.Condition{
		Type:   "Ready",
		Status: metav1.ConditionTrue,
		Reason: "Synced",
	}
	driver := &countingFakeDriver{fakeDriver: newFakeDriver(pending, condition, nil)}
	client := kubefake.NewSimpleClientset(latest)
	addConflictReactor(client, secretName, "1")
	ctrl, updater := newConflictTestController(t, client, driver)

	err := ctrl.Sync(t.Context(), testingcommon.NewFakeSyncContext(t, "test"), "test")
	if !apierrors.IsConflict(err) {
		t.Fatalf("expected the first sync to return a conflict, got %v", err)
	}
	if driver.processCalls != 1 {
		t.Fatalf("expected one driver process call after conflict, got %d", driver.processCalls)
	}
	if updater.calls != 0 {
		t.Fatalf("expected the condition not to be applied before the pending secret is saved, got %d updates", updater.calls)
	}

	// Simulate another writer advancing the secret while our save is pending.
	stored, err := client.CoreV1().Secrets(namespace).Get(t.Context(), secretName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("unexpected error getting latest secret: %v", err)
	}
	stored.ResourceVersion = "2"
	stored.Labels = map[string]string{"latest": "updated"}
	stored.Data["latest-only"] = []byte("latest-updated")
	stored.Data["latest-second"] = []byte("second")
	if _, err := client.CoreV1().Secrets(namespace).Update(t.Context(), stored, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("unexpected error advancing secret: %v", err)
	}

	if err := ctrl.Sync(t.Context(), testingcommon.NewFakeSyncContext(t, "test"), "test"); err != nil {
		t.Fatalf("expected retry to succeed, got %v", err)
	}
	if driver.processCalls != 1 {
		t.Fatalf("expected no additional driver process call on retry, got %d", driver.processCalls)
	}
	if updater.calls != 1 {
		t.Fatalf("expected the cached condition to be applied once after the successful retry, got %d updates", updater.calls)
	}
	if !apiequality.Semantic.DeepEqual(updater.cond, condition) {
		t.Fatalf("applied condition = %#v, want %#v", updater.cond, condition)
	}

	final, err := client.CoreV1().Secrets(namespace).Get(t.Context(), secretName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("unexpected error getting saved secret: %v", err)
	}
	if final.ResourceVersion != "2" {
		t.Errorf("expected latest resource version 2, got %q", final.ResourceVersion)
	}
	if final.Labels["latest"] != "updated" {
		t.Errorf("expected latest metadata to be preserved, got labels %v", final.Labels)
	}
	if _, ok := final.Labels["stale"]; ok {
		t.Errorf("stale pending metadata leaked into saved secret: %v", final.Labels)
	}

	expectedData := map[string][]byte{
		"config.yaml":   []byte("new-config"),
		"tls.crt":       []byte("new-cert"),
		"tls.key":       []byte("new-key"),
		"pending-only":  []byte("pending"),
		"latest-only":   []byte("latest-updated"),
		"latest-second": []byte("second"),
	}
	for key, expected := range expectedData {
		actual, ok := final.Data[key]
		if !ok {
			t.Errorf("expected key %q in saved secret", key)
			continue
		}
		if !bytes.Equal(actual, expected) {
			t.Errorf("unexpected value for %q: expected %q, got %q", key, expected, actual)
		}
	}
}

func TestSyncCreatesAfterConcurrentDelete(t *testing.T) {
	const (
		namespace  = "test"
		secretName = "test"
	)

	existing := testinghelpers.NewHubKubeconfigSecret(
		namespace, secretName, "1", nil,
		map[string][]byte{"config.yaml": []byte("old-config")},
	)
	now := metav1.Now()
	pending := testinghelpers.NewHubKubeconfigSecret(
		namespace, secretName, "1", nil,
		map[string][]byte{
			"config.yaml": []byte("new-config"),
			"tls.crt":     []byte("new-cert"),
			"tls.key":     []byte("new-key"),
		},
	)
	pending.UID = types.UID("stale-uid")
	pending.CreationTimestamp = now
	pending.DeletionTimestamp = &now
	pending.Labels = map[string]string{"app": "klusterlet"}
	pending.Annotations = map[string]string{"note": "preserve"}
	pending.ManagedFields = []metav1.ManagedFieldsEntry{{Manager: "stale-manager"}}

	condition := &metav1.Condition{
		Type:   "Ready",
		Status: metav1.ConditionTrue,
		Reason: "Synced",
	}
	driver := &countingFakeDriver{fakeDriver: newFakeDriver(pending, condition, nil)}
	client := kubefake.NewSimpleClientset(existing)
	addConflictReactor(client, secretName, "1")
	ctrl, updater := newConflictTestController(t, client, driver)

	err := ctrl.Sync(t.Context(), testingcommon.NewFakeSyncContext(t, "test"), "test")
	if !apierrors.IsConflict(err) {
		t.Fatalf("expected the first sync to return a conflict, got %v", err)
	}
	if updater.calls != 0 {
		t.Fatalf("expected the condition not to be applied before the pending secret is recreated, got %d updates", updater.calls)
	}

	if err := client.CoreV1().Secrets(namespace).Delete(t.Context(), secretName, metav1.DeleteOptions{}); err != nil {
		t.Fatalf("unexpected error deleting secret: %v", err)
	}

	if err := ctrl.Sync(t.Context(), testingcommon.NewFakeSyncContext(t, "test"), "test"); err != nil {
		t.Fatalf("expected retry after concurrent deletion to succeed, got %v", err)
	}
	if driver.processCalls != 1 {
		t.Fatalf("expected no additional driver process call on retry, got %d", driver.processCalls)
	}
	if updater.calls != 1 {
		t.Fatalf("expected the cached condition to be applied once after the secret is recreated, got %d updates", updater.calls)
	}
	if !apiequality.Semantic.DeepEqual(updater.cond, condition) {
		t.Fatalf("applied condition = %#v, want %#v", updater.cond, condition)
	}

	var created *corev1.Secret
	for _, action := range client.Actions() {
		if action.GetVerb() != "create" {
			continue
		}
		createAction, ok := action.(clienttesting.CreateAction)
		if !ok {
			continue
		}
		created = createAction.GetObject().(*corev1.Secret)
	}
	if created == nil {
		t.Fatal("expected the retry to create the secret")
	}
	if created.ResourceVersion != "" {
		t.Errorf("expected create to clear the stale resource version, got %q", created.ResourceVersion)
	}
	if created.UID != "" {
		t.Errorf("expected create to clear stale UID, got %q", created.UID)
	}
	if !created.CreationTimestamp.IsZero() {
		t.Errorf("expected create to clear stale CreationTimestamp, got %v", created.CreationTimestamp)
	}
	if created.DeletionTimestamp != nil {
		t.Errorf("expected create to clear stale DeletionTimestamp, got %v", created.DeletionTimestamp)
	}
	if len(created.ManagedFields) != 0 {
		t.Errorf("expected create to clear stale ManagedFields, got %v", created.ManagedFields)
	}
	if created.Labels["app"] != "klusterlet" || created.Annotations["note"] != "preserve" {
		t.Errorf("expected mutable labels/annotations to be preserved, got labels=%v annotations=%v", created.Labels, created.Annotations)
	}
	for key, expected := range map[string][]byte{
		"config.yaml": []byte("new-config"),
		"tls.crt":     []byte("new-cert"),
		"tls.key":     []byte("new-key"),
	} {
		actual, ok := created.Data[key]
		if !ok {
			t.Errorf("expected key %q in created secret", key)
			continue
		}
		if !bytes.Equal(actual, expected) {
			t.Errorf("unexpected value for %q: expected %q, got %q", key, expected, actual)
		}
	}
}

func newConflictTestController(
	t *testing.T,
	client *kubefake.Clientset,
	driver RegisterDriver,
) (factory.Controller, *fakeStatusUpdater) {
	t.Helper()

	informerFactory := informers.NewSharedInformerFactory(client, 10*time.Minute)
	updater := &fakeStatusUpdater{}
	return NewSecretController(
		SecretOption{SecretName: "test", SecretNamespace: "test"},
		driver,
		updater.update,
		client.CoreV1(),
		informerFactory.Core().V1().Secrets().Informer(),
		"test",
	), updater
}

func addConflictReactor(client *kubefake.Clientset, secretName, staleResourceVersion string) {
	client.PrependReactor("update", "secrets", func(action clienttesting.Action) (bool, k8sruntime.Object, error) {
		updateAction, ok := action.(clienttesting.UpdateAction)
		if !ok {
			return false, nil, nil
		}
		secret, ok := updateAction.GetObject().(*corev1.Secret)
		if !ok || secret.ResourceVersion != staleResourceVersion {
			return false, nil, nil
		}
		return true, nil, apierrors.NewConflict(
			corev1.Resource("secrets"),
			secretName,
			fmt.Errorf("stale resource version %s", staleResourceVersion),
		)
	})
}

type countingFakeDriver struct {
	*fakeDriver
	processCalls int
}

func (d *countingFakeDriver) Process(
	ctx context.Context,
	controllerName string,
	secret *corev1.Secret,
	additionalData map[string][]byte,
	recorder events.Recorder,
) (*corev1.Secret, *metav1.Condition, error) {
	d.processCalls++
	return d.fakeDriver.Process(ctx, controllerName, secret, additionalData, recorder)
}
