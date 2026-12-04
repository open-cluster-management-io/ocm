package spiffe

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubeinformers "k8s.io/client-go/informers"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	clusterfake "open-cluster-management.io/api/client/cluster/clientset/versioned/fake"
	clusterinformers "open-cluster-management.io/api/client/cluster/informers/externalversions"
	clusterv1 "open-cluster-management.io/api/cluster/v1"

	testingcommon "open-cluster-management.io/ocm/pkg/common/testing"
)

const hubNamespace = "open-cluster-management-hub"

func managedCluster(name string, pinned, deleting bool, finalizers ...string) *clusterv1.ManagedCluster {
	c := &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{Name: name, UID: "uid-" + "c1", Finalizers: finalizers}}
	if pinned {
		c.Annotations = map[string]string{clusterv1.SPIFFETrustDomainAnnotationKey: "ocm-hub.example.org"}
	}
	if deleting {
		t := metav1.NewTime(time.Date(2026, 11, 13, 10, 40, 0, 0, time.UTC))
		c.DeletionTimestamp = &t
	}
	return c
}

// patchedFinalizers returns the finalizers of the cluster in a merge patch.
func patchedFinalizers(t *testing.T, a clienttesting.Action) []string {
	t.Helper()
	c := &clusterv1.ManagedCluster{}
	if err := json.Unmarshal(a.(clienttesting.PatchActionImpl).Patch, c); err != nil {
		t.Fatal(err)
	}
	return c.Finalizers
}

func TestDeletionRecorder(t *testing.T) {
	cases := []struct {
		name         string
		cluster      *clusterv1.ManagedCluster
		gateOn       bool
		clusterVerbs []string
		wantRecord   bool
		wantFinalize []string // the finalizers in the patch, if one is sent
	}{
		{"gate on, pinned cluster without the finalizer: added", managedCluster("c1", true, false), true,
			[]string{"patch"}, false, []string{RevocationFinalizer}},
		{"gate on, pinned cluster with the finalizer: nothing", managedCluster("c1", true, false, RevocationFinalizer), true,
			nil, false, nil},
		{"gate on, unpinned cluster: nothing", managedCluster("c1", false, false), true, nil, false, nil},
		{"gate on, pin removed: the finalizer stays", managedCluster("c1", false, false, RevocationFinalizer), true,
			nil, false, nil},
		{"gate on, deleted with the finalizer: recorded, then released", managedCluster("c1", true, true, RevocationFinalizer, "other"),
			true, []string{"patch"}, true, []string{"other"}},
		{"gate on, deleted without the finalizer: nothing", managedCluster("c1", true, true, "other"), true, nil, false, nil},
		{"gate off: the finalizer is removed", managedCluster("c1", true, false, RevocationFinalizer), false,
			[]string{"patch"}, false, []string{}},
		{"gate off, deleted: released without a record", managedCluster("c1", true, true, RevocationFinalizer), false,
			[]string{"patch"}, false, []string{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			clusterClient := clusterfake.NewSimpleClientset(c.cluster)
			informers := clusterinformers.NewSharedInformerFactory(clusterClient, 0)
			if err := informers.Cluster().V1().ManagedClusters().Informer().GetStore().Add(c.cluster); err != nil {
				t.Fatal(err)
			}
			kube := kubefake.NewSimpleClientset()
			ctrl := NewDeletionRecordController(clusterClient, informers.Cluster().V1().ManagedClusters(), kube, hubNamespace, c.gateOn)
			syncCtx := testingcommon.NewFakeSyncContext(t, "c1")
			if err := ctrl.Sync(context.TODO(), syncCtx, "c1"); err != nil {
				t.Fatal(err)
			}
			testingcommon.AssertActions(t, clusterClient.Actions(), c.clusterVerbs...)
			if len(c.clusterVerbs) == 1 {
				got := patchedFinalizers(t, clusterClient.Actions()[0])
				if !slices.Equal(got, c.wantFinalize) && !(len(got) == 0 && len(c.wantFinalize) == 0) {
					t.Errorf("finalizers %v, want %v", got, c.wantFinalize)
				}
			}
			cms, _ := kube.CoreV1().ConfigMaps(hubNamespace).List(context.TODO(), metav1.ListOptions{})
			if got := len(cms.Items) == 1; got != c.wantRecord {
				t.Fatalf("record written %v, want %v", got, c.wantRecord)
			}
			if c.wantRecord {
				r, ok := ParseDeletionRecord(&cms.Items[0])
				if !ok || r.Cluster != "c1" || !r.DeletedAt.Equal(c.cluster.DeletionTimestamp.Time) {
					t.Errorf("record %+v, %v", r, ok)
				}
				if cms.Items[0].Name != DeletionRecordName(c.cluster) {
					t.Errorf("record name %s", cms.Items[0].Name)
				}
			}
		})
	}
}

// A record written by an earlier, interrupted sync is not an error.
func TestDeletionRecorderRecordExists(t *testing.T) {
	c := managedCluster("c1", true, true, RevocationFinalizer)
	clusterClient := clusterfake.NewSimpleClientset(c)
	informers := clusterinformers.NewSharedInformerFactory(clusterClient, 0)
	_ = informers.Cluster().V1().ManagedClusters().Informer().GetStore().Add(c)
	kube := kubefake.NewSimpleClientset(NewDeletionRecord(hubNamespace, c))
	ctrl := NewDeletionRecordController(clusterClient, informers.Cluster().V1().ManagedClusters(), kube, hubNamespace, true)
	if err := ctrl.Sync(context.TODO(), testingcommon.NewFakeSyncContext(t, "c1"), "c1"); err != nil {
		t.Fatal(err)
	}
	testingcommon.AssertActions(t, clusterClient.Actions(), "patch")
}

func TestDeletionRecordCleaner(t *testing.T) {
	deletedAt := time.Date(2026, 11, 13, 10, 40, 0, 0, time.UTC)
	c := managedCluster("c1", true, true)
	record := NewDeletionRecord(hubNamespace, c)
	record.UID = "record-uid"
	other := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "not-a-record", Namespace: hubNamespace,
		Labels: map[string]string{DeletionRecordLabel: "c1"}}}
	for _, tc := range []struct {
		name      string
		now       time.Time
		obj       *corev1.ConfigMap
		wantVerbs []string
		wantAfter time.Duration
	}{
		{"not expired: queued for expiry", deletedAt.Add(time.Hour), record, nil, 23*time.Hour + 5*time.Minute},
		{"expired: deleted", deletedAt.Add(24*time.Hour + 5*time.Minute), record, []string{"delete"}, 0},
		{"not a record: left alone", deletedAt.Add(48 * time.Hour), other, nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kube := kubefake.NewSimpleClientset(tc.obj)
			informers := kubeinformers.NewSharedInformerFactoryWithOptions(kube, 0, kubeinformers.WithNamespace(hubNamespace))
			_ = informers.Core().V1().ConfigMaps().Informer().GetStore().Add(tc.obj)
			cleaner := &recordCleaner{lister: informers.Core().V1().ConfigMaps().Lister(), kube: kube,
				namespace: hubNamespace, lifetime: 24 * time.Hour, skew: 5 * time.Minute, now: func() time.Time { return tc.now }}
			key := hubNamespace + "/" + tc.obj.Name
			syncCtx := testingcommon.NewFakeSyncContext(t, key)
			kube.ClearActions()
			if err := cleaner.sync(context.TODO(), syncCtx, key); err != nil {
				t.Fatal(err)
			}
			testingcommon.AssertActions(t, kube.Actions(), tc.wantVerbs...)
			if len(tc.wantVerbs) == 1 {
				del := kube.Actions()[0].(clienttesting.DeleteActionImpl)
				if p := del.DeleteOptions.Preconditions; p == nil || p.UID == nil || *p.UID != "record-uid" {
					t.Errorf("delete without the record's UID as precondition: %+v", del.DeleteOptions)
				}
			}
		})
	}
	// Another namespace's key is ignored.
	cleaner := &recordCleaner{namespace: hubNamespace}
	if err := cleaner.sync(context.TODO(), testingcommon.NewFakeSyncContext(t, "x/y"), "other/y"); err != nil {
		t.Fatal(err)
	}
}

func TestParseDeletionRecordAndLookup(t *testing.T) {
	c := managedCluster("c1", true, true)
	record := NewDeletionRecord(hubNamespace, c)
	if r, ok := ParseDeletionRecord(record); !ok || r.Cluster != "c1" {
		t.Fatalf("parse: %+v %v", r, ok)
	}
	broken := record.DeepCopy()
	broken.Data[recordDeletedAtKey] = "yesterday"
	mislabeled := record.DeepCopy()
	mislabeled.Labels[DeletionRecordLabel] = "c2"
	for _, cm := range []*corev1.ConfigMap{broken, mislabeled, {}} {
		if _, ok := ParseDeletionRecord(cm); ok {
			t.Errorf("parsed a malformed record %+v", cm)
		}
	}

	r, _ := ParseDeletionRecord(record)
	if !r.RefusesSVIDIssuedAt(r.DeletedAt.Add(4*time.Minute), 5*time.Minute) ||
		r.RefusesSVIDIssuedAt(r.DeletedAt.Add(6*time.Minute), 5*time.Minute) {
		t.Error("RefusesSVIDIssuedAt doesn't apply the allowance")
	}

	other := NewDeletionRecord(hubNamespace, managedCluster("c2", true, true))
	other.Name = "spiffe-deletion-other"
	stale := broken.DeepCopy()
	stale.Name = "spiffe-deletion-broken"
	kube := kubefake.NewSimpleClientset(record, other, runtime.Object(stale))
	informers := kubeinformers.NewSharedInformerFactoryWithOptions(kube, 0, kubeinformers.WithNamespace(hubNamespace))
	for _, o := range []*corev1.ConfigMap{record, other} {
		_ = informers.Core().V1().ConfigMaps().Informer().GetStore().Add(o)
	}
	lookup := NewDeletionRecords(hubNamespace, informers.Core().V1().ConfigMaps().Lister(), kube)
	for _, fresh := range []bool{false, true} {
		got, err := lookup.ForCluster(context.TODO(), "c1", fresh)
		if err != nil || len(got) != 1 || got[0].Cluster != "c1" {
			t.Errorf("fresh=%v: %+v, %v", fresh, got, err)
		}
	}
}
