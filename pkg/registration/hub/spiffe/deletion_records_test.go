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
		{"gate on, pinned, deleted before the finalizer was put back: recorded", managedCluster("c1", true, true, "other"), true,
			nil, true, nil},
		{"gate on, unpinned, deleted without the finalizer: nothing", managedCluster("c1", false, true, "other"), true,
			nil, false, nil},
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
			ctrl := NewDeletionRecordController(clusterClient, informers.Cluster().V1().ManagedClusters(), kube, hubNamespace, c.gateOn,
				24*time.Hour, 5*time.Minute, nil, nil)
			syncCtx := testingcommon.NewFakeSyncContext(t, "c1")
			if err := ctrl.Sync(context.TODO(), syncCtx, "c1"); err != nil {
				t.Fatal(err)
			}
			testingcommon.AssertActions(t, clusterClient.Actions(), c.clusterVerbs...)
			if len(c.clusterVerbs) == 1 {
				got := patchedFinalizers(t, clusterClient.Actions()[0])
				if !slices.Equal(got, c.wantFinalize) && (len(got) != 0 || len(c.wantFinalize) != 0) {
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
	kube := kubefake.NewSimpleClientset(NewDeletionRecord(hubNamespace, c, 24*time.Hour, 5*time.Minute))
	ctrl := NewDeletionRecordController(clusterClient, informers.Cluster().V1().ManagedClusters(), kube, hubNamespace, true,
		24*time.Hour, 5*time.Minute, nil, nil)
	if err := ctrl.Sync(context.TODO(), testingcommon.NewFakeSyncContext(t, "c1"), "c1"); err != nil {
		t.Fatal(err)
	}
	testingcommon.AssertActions(t, clusterClient.Actions(), "patch")
}

func TestDeletionRecordCleaner(t *testing.T) {
	deletedAt := time.Date(2026, 11, 13, 10, 40, 0, 0, time.UTC)
	c := managedCluster("c1", true, true)
	record := NewDeletionRecord(hubNamespace, c, 24*time.Hour, 5*time.Minute)
	record.UID = "record-uid"
	other := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "not-a-record", Namespace: hubNamespace,
		Labels: map[string]string{DeletionRecordLabel: "c1"}}}
	// A record written before keepUntil existed falls back to the current settings.
	legacy := record.DeepCopy()
	delete(legacy.Data, recordKeepUntilKey)
	for _, tc := range []struct {
		name      string
		now       time.Time
		lifetime  time.Duration
		obj       *corev1.ConfigMap
		wantVerbs []string
	}{
		{"not expired: queued for expiry", deletedAt.Add(time.Hour), 24 * time.Hour, record, nil},
		{"expired: deleted", deletedAt.Add(24*time.Hour + 5*time.Minute), 24 * time.Hour, record, []string{"delete"}},
		{"lifetime lowered since the deletion: kept until keepUntil", deletedAt.Add(2 * time.Hour), time.Hour, record, nil},
		{"lifetime lowered, keepUntil passed: deleted", deletedAt.Add(24*time.Hour + 5*time.Minute), time.Hour, record, []string{"delete"}},
		{"lifetime raised since the deletion: kept longer", deletedAt.Add(30 * time.Hour), 48 * time.Hour, record, nil},
		{"record without keepUntil: current settings", deletedAt.Add(2 * time.Hour), time.Hour, legacy, []string{"delete"}},
		{"not a record: left alone", deletedAt.Add(48 * time.Hour), 24 * time.Hour, other, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kube := kubefake.NewSimpleClientset(tc.obj)
			informers := kubeinformers.NewSharedInformerFactoryWithOptions(kube, 0, kubeinformers.WithNamespace(hubNamespace))
			_ = informers.Core().V1().ConfigMaps().Informer().GetStore().Add(tc.obj)
			cleaner := &recordCleaner{lister: informers.Core().V1().ConfigMaps().Lister(), kube: kube,
				namespace: hubNamespace, lifetime: tc.lifetime, skew: 5 * time.Minute, now: func() time.Time { return tc.now }}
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
	// Raising maxClockSkew raises the stored cutoff and keepUntil; lowering it again keeps them.
	t.Run("skew raised then lowered: highest cutoff kept", func(t *testing.T) {
		kube := kubefake.NewSimpleClientset(record)
		informers := kubeinformers.NewSharedInformerFactoryWithOptions(kube, 0, kubeinformers.WithNamespace(hubNamespace))
		store := informers.Core().V1().ConfigMaps().Informer().GetStore()
		_ = store.Add(record)
		key := hubNamespace + "/" + record.Name
		cleaner := &recordCleaner{lister: informers.Core().V1().ConfigMaps().Lister(), kube: kube, namespace: hubNamespace,
			lifetime: 24 * time.Hour, skew: 10 * time.Minute, now: func() time.Time { return deletedAt.Add(time.Hour) }}
		kube.ClearActions()
		if err := cleaner.sync(context.TODO(), testingcommon.NewFakeSyncContext(t, key), key); err != nil {
			t.Fatal(err)
		}
		testingcommon.AssertActions(t, kube.Actions(), "update")
		raised := kube.Actions()[0].(clienttesting.UpdateActionImpl).Object.(*corev1.ConfigMap)
		r, ok := ParseDeletionRecord(raised)
		if !ok || !r.RefuseBefore.Equal(deletedAt.Add(10*time.Minute)) || !r.KeepUntil.Equal(deletedAt.Add(24*time.Hour+10*time.Minute)) {
			t.Fatalf("raised record: %+v %v", r, ok)
		}
		// An SVID dated 8 minutes after the deletion is refused under the raised skew, and stays
		// refused once the skew is lowered back to 5 minutes.
		if !r.RefusesSVIDIssuedAt(deletedAt.Add(8*time.Minute), 5*time.Minute) {
			t.Error("lowering the skew again let in an SVID the record refused")
		}
		// With the skew lowered, the cleaner leaves the raised record alone until it expires.
		_ = store.Update(raised)
		cleaner.skew = 5 * time.Minute
		kube.ClearActions()
		if err := cleaner.sync(context.TODO(), testingcommon.NewFakeSyncContext(t, key), key); err != nil {
			t.Fatal(err)
		}
		testingcommon.AssertActions(t, kube.Actions())
		cleaner.now = func() time.Time { return deletedAt.Add(24*time.Hour + 6*time.Minute) }
		if err := cleaner.sync(context.TODO(), testingcommon.NewFakeSyncContext(t, key), key); err != nil {
			t.Fatal(err)
		}
		testingcommon.AssertActions(t, kube.Actions())
	})

	// Another namespace's key is ignored.
	cleaner := &recordCleaner{namespace: hubNamespace}
	if err := cleaner.sync(context.TODO(), testingcommon.NewFakeSyncContext(t, "x/y"), "other/y"); err != nil {
		t.Fatal(err)
	}
}

func TestParseDeletionRecordAndLookup(t *testing.T) {
	c := managedCluster("c1", true, true)
	record := NewDeletionRecord(hubNamespace, c, 24*time.Hour, 5*time.Minute)
	if r, ok := ParseDeletionRecord(record); !ok || r.Cluster != "c1" || !r.KeepUntil.Equal(r.DeletedAt.Add(24*time.Hour+5*time.Minute)) {
		t.Fatalf("parse: %+v %v", r, ok)
	}
	broken := record.DeepCopy()
	broken.Data[recordDeletedAtKey] = "yesterday"
	mislabeled := record.DeepCopy()
	mislabeled.Labels[DeletionRecordLabel] = "c2"
	badKeep := record.DeepCopy()
	badKeep.Data[recordKeepUntilKey] = "tomorrow"
	for _, cm := range []*corev1.ConfigMap{broken, mislabeled, badKeep, {}} {
		if _, ok := ParseDeletionRecord(cm); ok {
			t.Errorf("parsed a malformed record %+v", cm)
		}
	}

	r, _ := ParseDeletionRecord(record)
	if !r.RefusesSVIDIssuedAt(r.DeletedAt.Add(4*time.Minute), 5*time.Minute) ||
		r.RefusesSVIDIssuedAt(r.DeletedAt.Add(6*time.Minute), 5*time.Minute) {
		t.Error("RefusesSVIDIssuedAt doesn't apply the allowance")
	}
	if !r.RefuseBefore.Equal(r.DeletedAt.Add(5 * time.Minute)) {
		t.Errorf("refuseBefore = %v, want deletedAt + 5m", r.RefuseBefore)
	}
	// Lowering maxClockSkew after the deletion doesn't move the cutoff back: an SVID the record
	// refused stays refused. Raising it moves the cutoff later.
	if !r.RefusesSVIDIssuedAt(r.DeletedAt.Add(2*time.Minute), 0) {
		t.Error("lowering maxClockSkew let in an SVID the record refused")
	}
	if !r.RefusesSVIDIssuedAt(r.DeletedAt.Add(8*time.Minute), 10*time.Minute) {
		t.Error("raising maxClockSkew doesn't move the cutoff later")
	}
	// A record written without refuseBefore uses the current setting.
	legacy := record.DeepCopy()
	delete(legacy.Data, recordRefuseKey)
	lr, ok := ParseDeletionRecord(legacy)
	if !ok || !lr.RefuseBefore.IsZero() || lr.RefusesSVIDIssuedAt(lr.DeletedAt.Add(2*time.Minute), 0) {
		t.Errorf("record without refuseBefore: %+v %v", lr, ok)
	}
	badRefuse := record.DeepCopy()
	badRefuse.Data[recordRefuseKey] = "soon"
	if _, ok := ParseDeletionRecord(badRefuse); ok {
		t.Error("parsed a record with a malformed refuseBefore")
	}

	other := NewDeletionRecord(hubNamespace, managedCluster("c2", true, true), 24*time.Hour, 5*time.Minute)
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

type fakeRecords []DeletionRecord

func (f fakeRecords) ForCluster(_ context.Context, cluster string, _ bool) ([]DeletionRecord, error) {
	var out []DeletionRecord
	for _, r := range f {
		if r.Cluster == cluster {
			out = append(out, r)
		}
	}
	return out, nil
}

// A cluster created with an SVID that a deletion record refuses is deleted, by its UID, if the
// gRPC server's own rollback failed; one created with a later SVID is kept.
func TestDeletionRecorderDeletesRefusedCreate(t *testing.T) {
	deletedAt := time.Date(2026, 11, 13, 10, 40, 0, 0, time.UTC)
	records := fakeRecords{{Cluster: "c1", DeletedAt: deletedAt, RefuseBefore: deletedAt.Add(5 * time.Minute)}}
	for _, c := range []struct {
		name       string
		issued     string
		wantDelete bool
	}{
		{"SVID issued before the deletion: deleted", deletedAt.Add(-time.Minute).Format(time.RFC3339), true},
		{"SVID issued within the clock allowance: deleted", deletedAt.Add(3 * time.Minute).Format(time.RFC3339), true},
		{"SVID issued after the cutoff: kept", deletedAt.Add(10 * time.Minute).Format(time.RFC3339), false},
		{"no registered-at: kept", "", false},
		{"unreadable registered-at: kept", "yesterday", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			cluster := managedCluster("c1", true, false, RevocationFinalizer)
			cluster.UID = "new-uid"
			if c.issued != "" {
				cluster.Annotations[RegisteredAtAnnotation] = c.issued
			}
			clusterClient := clusterfake.NewSimpleClientset(cluster)
			informers := clusterinformers.NewSharedInformerFactory(clusterClient, 0)
			_ = informers.Cluster().V1().ManagedClusters().Informer().GetStore().Add(cluster)
			ctrl := NewDeletionRecordController(clusterClient, informers.Cluster().V1().ManagedClusters(),
				kubefake.NewSimpleClientset(), hubNamespace, true, 24*time.Hour, 5*time.Minute, records, nil)
			clusterClient.ClearActions()
			if err := ctrl.Sync(context.TODO(), testingcommon.NewFakeSyncContext(t, "c1"), "c1"); err != nil {
				t.Fatal(err)
			}
			if !c.wantDelete {
				testingcommon.AssertActions(t, clusterClient.Actions())
				return
			}
			testingcommon.AssertActions(t, clusterClient.Actions(), "delete")
			del := clusterClient.Actions()[0].(clienttesting.DeleteActionImpl)
			if p := del.DeleteOptions.Preconditions; p == nil || p.UID == nil || *p.UID != "new-uid" {
				t.Errorf("delete without the cluster's UID as precondition: %+v", del.DeleteOptions)
			}
		})
	}
}

// Raising maxClockSkew doesn't remove a cluster that registered with an SVID valid at the time:
// c1 deleted at 10:40 with a 5m skew (cutoff 10:45), a new c1 registered at 10:48 and accepted,
// then the skew raised to 10m, which moves the cutoff to 10:50.
func TestDeletionRecorderKeepsClusterAfterSkewRaised(t *testing.T) {
	deletedAt := time.Date(2026, 11, 13, 10, 40, 0, 0, time.UTC)
	written := NewDeletionRecord(hubNamespace, &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{
		Name: "c1", UID: "old-uid", DeletionTimestamp: &metav1.Time{Time: deletedAt}}}, 24*time.Hour, 5*time.Minute)
	record, ok := ParseDeletionRecord(written)
	if !ok {
		t.Fatal("unparsable record")
	}
	// The cleaner raises refuseBefore with the skew; the written cutoff stays.
	record.RefuseBefore = deletedAt.Add(10 * time.Minute)
	if !record.CutoffAtWrite().Equal(deletedAt.Add(5 * time.Minute)) {
		t.Fatalf("cutoff at write %v", record.CutoffAtWrite())
	}

	cluster := managedCluster("c1", true, false, RevocationFinalizer)
	cluster.UID = "new-uid"
	cluster.Annotations[RegisteredAtAnnotation] = deletedAt.Add(8 * time.Minute).Format(time.RFC3339Nano)
	clusterClient := clusterfake.NewSimpleClientset(cluster)
	informers := clusterinformers.NewSharedInformerFactory(clusterClient, 0)
	_ = informers.Cluster().V1().ManagedClusters().Informer().GetStore().Add(cluster)
	ctrl := NewDeletionRecordController(clusterClient, informers.Cluster().V1().ManagedClusters(),
		kubefake.NewSimpleClientset(), hubNamespace, true, 24*time.Hour, 10*time.Minute, fakeRecords{record}, nil)
	clusterClient.ClearActions()
	if err := ctrl.Sync(context.TODO(), testingcommon.NewFakeSyncContext(t, "c1"), "c1"); err != nil {
		t.Fatal(err)
	}
	testingcommon.AssertActions(t, clusterClient.Actions())
}

// A record expires from its stored cutoff plus the lifetime: raising the lifetime and lowering
// the skew later doesn't let it go while an SVID it refuses can still be valid.
func TestDeletionRecordExpiresFromStoredCutoff(t *testing.T) {
	d := time.Date(2026, 11, 13, 10, 40, 0, 0, time.UTC)
	r := DeletionRecord{Cluster: "c1", DeletedAt: d, RefuseBefore: d.Add(10 * time.Minute),
		KeepUntil: d.Add(24*time.Hour + 10*time.Minute)}
	if got, want := r.Expires(48*time.Hour, 0), d.Add(48*time.Hour+10*time.Minute); !got.Equal(want) {
		t.Errorf("expires %v, want %v", got, want)
	}
}

// A sub-second skew survives the round trip, so the cleaner doesn't rewrite the record on every
// pass.
func TestDeletionRecordSubSecondSkew(t *testing.T) {
	c := managedCluster("c1", true, true)
	record := NewDeletionRecord(hubNamespace, c, 24*time.Hour, 500*time.Millisecond)
	r, ok := ParseDeletionRecord(record)
	if !ok || !r.RefuseBefore.Equal(c.DeletionTimestamp.Add(500*time.Millisecond)) {
		t.Fatalf("parsed %+v %v", r, ok)
	}
	kube := kubefake.NewSimpleClientset(record)
	informers := kubeinformers.NewSharedInformerFactoryWithOptions(kube, 0, kubeinformers.WithNamespace(hubNamespace))
	_ = informers.Core().V1().ConfigMaps().Informer().GetStore().Add(record)
	cleaner := &recordCleaner{lister: informers.Core().V1().ConfigMaps().Lister(), kube: kube, namespace: hubNamespace,
		lifetime: 24 * time.Hour, skew: 500 * time.Millisecond, now: func() time.Time { return c.DeletionTimestamp.Add(time.Hour) }}
	key := hubNamespace + "/" + record.Name
	kube.ClearActions()
	if err := cleaner.sync(context.TODO(), testingcommon.NewFakeSyncContext(t, key), key); err != nil {
		t.Fatal(err)
	}
	testingcommon.AssertActions(t, kube.Actions())
}

// A record isn't deleted while the deleted object is still there, however long its cleanup
// takes. Once the object is gone, the record is kept for maxSVIDLifetime plus maxClockSkew from
// then.
func TestDeletionRecordKeptThroughCleanup(t *testing.T) {
	c := managedCluster("c1", true, true, "cleanup")
	c.UID = "uid-c1"
	deletedAt := c.DeletionTimestamp.Time
	record := NewDeletionRecord(hubNamespace, c, 24*time.Hour, 5*time.Minute)
	record.UID = "record-uid"
	key := hubNamespace + "/" + record.Name

	// 30h after the deletion the cluster still exists: kept.
	clusterClient := clusterfake.NewSimpleClientset(c)
	clusterInformers := clusterinformers.NewSharedInformerFactory(clusterClient, 0)
	_ = clusterInformers.Cluster().V1().ManagedClusters().Informer().GetStore().Add(c)
	kube := kubefake.NewSimpleClientset(record)
	informers := kubeinformers.NewSharedInformerFactoryWithOptions(kube, 0, kubeinformers.WithNamespace(hubNamespace))
	_ = informers.Core().V1().ConfigMaps().Informer().GetStore().Add(record)
	cleaner := &recordCleaner{lister: informers.Core().V1().ConfigMaps().Lister(),
		clusters: clusterInformers.Cluster().V1().ManagedClusters().Lister(), kube: kube, namespace: hubNamespace,
		lifetime: 24 * time.Hour, skew: 5 * time.Minute, now: func() time.Time { return deletedAt.Add(30 * time.Hour) }}
	kube.ClearActions()
	if err := cleaner.sync(context.TODO(), testingcommon.NewFakeSyncContext(t, key), key); err != nil {
		t.Fatal(err)
	}
	testingcommon.AssertActions(t, kube.Actions())

	// The cluster is gone at 30h: the recorder keeps the record until 30h + 24h05m.
	gone := deletedAt.Add(30 * time.Hour)
	emptyInformers := clusterinformers.NewSharedInformerFactory(clusterfake.NewSimpleClientset(), 0)
	recorder := &deletionRecorder{lister: emptyInformers.Cluster().V1().ManagedClusters().Lister(), kube: kube,
		namespace: hubNamespace, gateOn: true, lifetime: 24 * time.Hour, skew: 5 * time.Minute,
		clock: func() time.Time { return gone }}
	kube.ClearActions()
	if err := recorder.sync(context.TODO(), testingcommon.NewFakeSyncContext(t, "c1"), "c1"); err != nil {
		t.Fatal(err)
	}
	testingcommon.AssertActions(t, kube.Actions(), "list", "update")
	extended, _ := ParseDeletionRecord(kube.Actions()[1].(clienttesting.UpdateActionImpl).Object.(*corev1.ConfigMap))
	if !extended.KeepUntil.Equal(gone.Add(24*time.Hour + 5*time.Minute)) {
		t.Errorf("keepUntil %v, want %v", extended.KeepUntil, gone.Add(24*time.Hour+5*time.Minute))
	}
	// Extended once: the update's own event doesn't extend it again.
	recorder.clock = func() time.Time { return gone.Add(time.Minute) }
	kube.ClearActions()
	if err := recorder.sync(context.TODO(), testingcommon.NewFakeSyncContext(t, "c1"), "c1"); err != nil {
		t.Fatal(err)
	}
	testingcommon.AssertActions(t, kube.Actions(), "list")
}

// A record's events queue the cluster it is about, so a record that reaches the cache late is
// still checked against a cluster created with a refused SVID.
func TestQueueKeyOfRecord(t *testing.T) {
	record := NewDeletionRecord(hubNamespace, managedCluster("c1", true, true), 24*time.Hour, 5*time.Minute)
	if got := queueKeyOfRecord(record); len(got) != 1 || got[0] != "c1" {
		t.Errorf("keys %v, want [c1]", got)
	}
	if got := queueKeyOfRecord(&corev1.ConfigMap{}); len(got) != 0 {
		t.Errorf("keys %v for a ConfigMap that isn't a record", got)
	}
}
