// Package spiffe holds the hub controllers of the spiffe registration driver.
package spiffe

import (
	"context"
	"fmt"
	"slices"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	corev1informers "k8s.io/client-go/informers/core/v1"
	"k8s.io/client-go/kubernetes"
	corelisterv1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	clusterclient "open-cluster-management.io/api/client/cluster/clientset/versioned"
	clusterv1client "open-cluster-management.io/api/client/cluster/clientset/versioned/typed/cluster/v1"
	clusterinformerv1 "open-cluster-management.io/api/client/cluster/informers/externalversions/cluster/v1"
	clusterlisterv1 "open-cluster-management.io/api/client/cluster/listers/cluster/v1"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
	"open-cluster-management.io/sdk-go/pkg/basecontroller/factory"
	"open-cluster-management.io/sdk-go/pkg/patcher"

	"open-cluster-management.io/ocm/pkg/common/queue"
)

// deletionRecorder keeps the spiffe-revocation finalizer and the deletion records. It follows
// the SPIFFERegistration feature gate, not the list of registration drivers, so removing the
// spiffe driver and adding it again opens no gap:
//   - with the gate on, it puts the finalizer on every cluster pinned to a trust domain (the gRPC
//     server and the ManagedCluster webhook add it with the pin; this covers clusters pinned
//     while the gate was off). The finalizer stays when the pin is removed later. When a cluster
//     with the finalizer is deleted, it writes a deletion record and removes the finalizer at
//     once: nothing waits for SVIDs to expire. A pinned cluster deleted before its finalizer was
//     put back is recorded too, if the hub's other finalizers still keep it visible;
//   - with the gate off, it removes the finalizer from every cluster, so none is left that can't
//     be deleted. A cluster deleted then leaves no record;
//   - with the gate on, it also deletes a cluster that an agent created with an SVID a deletion
//     record refuses, which the gRPC server deletes at once but may have failed to, for
//     example while the API server was unavailable. The UID precondition deletes only that
//     object.
//
// It holds only the finalizer: the other controllers clean up the cluster as usual.
type deletionRecorder struct {
	patcher   patcher.Patcher[*clusterv1.ManagedCluster, clusterv1.ManagedClusterSpec, clusterv1.ManagedClusterStatus]
	lister    clusterlisterv1.ManagedClusterLister
	clusters  clusterv1client.ManagedClusterInterface
	kube      kubernetes.Interface
	namespace string
	gateOn    bool
	// lifetime and skew are written into each record as its keepUntil.
	lifetime time.Duration
	skew     time.Duration
	// records finds the deletion records that refuse a cluster's creating SVID; nil skips that.
	records DeletionRecords
	// clock is the time; nil means time.Now.
	clock func() time.Time
}

// NewDeletionRecordController returns the controller that keeps the finalizer and writes the
// records in namespace. gateOn is whether the SPIFFERegistration feature gate is on.
// maxSVIDLifetime and maxClockSkew set how long each record is kept at least.
func NewDeletionRecordController(
	clusterClient clusterclient.Interface,
	clusterInformer clusterinformerv1.ManagedClusterInformer,
	kubeClient kubernetes.Interface,
	namespace string,
	gateOn bool,
	maxSVIDLifetime, maxClockSkew time.Duration,
	records DeletionRecords,
	recordInformer corev1informers.ConfigMapInformer,
) factory.Controller {
	r := &deletionRecorder{
		patcher: patcher.NewPatcher[
			*clusterv1.ManagedCluster, clusterv1.ManagedClusterSpec, clusterv1.ManagedClusterStatus](
			clusterClient.ClusterV1().ManagedClusters()),
		lister:    clusterInformer.Lister(),
		clusters:  clusterClient.ClusterV1().ManagedClusters(),
		kube:      kubeClient,
		namespace: namespace,
		gateOn:    gateOn,
		lifetime:  maxSVIDLifetime,
		skew:      maxClockSkew,
		records:   records,
	}
	f := factory.New().
		WithInformersQueueKeysFunc(queue.QueueKeyByMetaName, clusterInformer.Informer())
	if recordInformer != nil {
		// A record that reaches the cache after its cluster's last event still gets that cluster
		// checked against it: the cluster's name is the record's label.
		f = f.WithInformersQueueKeysFunc(queueKeyOfRecord, recordInformer.Informer())
	}
	return f.WithSync(r.sync).ToController("SPIFFEDeletionRecordController")
}

func (r *deletionRecorder) sync(ctx context.Context, _ factory.SyncContext, name string) error {
	c, err := r.lister.Get(name)
	if apierrors.IsNotFound(err) {
		if r.gateOn {
			return r.extendRecords(ctx, name)
		}
		return nil
	}
	if err != nil {
		return err
	}
	has := slices.Contains(c.Finalizers, RevocationFinalizer)
	if !r.gateOn {
		if has {
			return r.patcher.RemoveFinalizer(ctx, c, RevocationFinalizer)
		}
		return nil
	}
	_, pinned := c.Annotations[clusterv1.SPIFFETrustDomainAnnotationKey]
	if c.DeletionTimestamp.IsZero() {
		if refused, err := r.createdByRefusedSVID(ctx, c); err != nil || refused {
			return err
		}
		if pinned && !has {
			_, err := r.patcher.AddFinalizer(ctx, c, RevocationFinalizer)
			return err
		}
		return nil
	}
	if !has {
		// A pinned cluster deleted before the finalizer was put back, just after the gate was
		// turned on: record it all the same while the hub's other finalizers keep it visible.
		if pinned {
			return r.record(ctx, c)
		}
		return nil
	}
	// The record is written before the finalizer goes, so a failed write is retried and the
	// deletion never goes unrecorded.
	if err := r.record(ctx, c); err != nil {
		return err
	}
	return r.patcher.RemoveFinalizer(ctx, c, RevocationFinalizer)
}

// createdByRefusedSVID deletes c if a deletion record refused the SVID that created it when the
// record was written, and reports whether it did. The record's current cutoff is not used: it
// rises with maxClockSkew, and a cluster registered with an SVID valid at the time must stay.
func (r *deletionRecorder) createdByRefusedSVID(ctx context.Context, c *clusterv1.ManagedCluster) (bool, error) {
	at, ok := c.Annotations[RegisteredAtAnnotation]
	if !ok || r.records == nil {
		return false, nil
	}
	issued, err := time.Parse(time.RFC3339, at)
	if err != nil {
		return false, nil
	}
	records, err := r.records.ForCluster(ctx, c.Name, false)
	if err != nil {
		return false, err
	}
	for _, record := range records {
		if !issued.Before(record.CutoffAtWrite()) {
			continue
		}
		uid := c.UID
		err := r.clusters.Delete(ctx, c.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}})
		if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
			return true, fmt.Errorf("deleting cluster %s, created with a refused SVID: %w", c.Name, err)
		}
		klog.FromContext(ctx).Info("deleted a cluster created by a refused agent", "cluster", c.Name,
			"svidIssued", at, "deletedAt", record.DeletedAt.UTC().Format(time.RFC3339))
		return true, nil
	}
	return false, nil
}

// extendRecords keeps the records of a cluster that is now gone for maxSVIDLifetime plus
// maxClockSkew from now. Its cleanup may have taken longer than that since the deletion started,
// and while a record exists its agent can't bring the cluster back accepted automatically: this
// leaves the admin that long, after the cluster is gone, to remove its SPIRE entries.
func (r *deletionRecorder) extendRecords(ctx context.Context, cluster string) error {
	cms := r.kube.CoreV1().ConfigMaps(r.namespace)
	list, err := cms.List(ctx, metav1.ListOptions{LabelSelector: DeletionRecordLabel + "=" + cluster})
	if err != nil {
		return err
	}
	keepUntil := r.now().Add(r.lifetime + r.skew)
	for i := range list.Items {
		cm := &list.Items[i]
		record, ok := ParseDeletionRecord(cm)
		if _, done := cm.Data[recordGoneAtKey]; !ok || done {
			continue
		}
		updated := cm.DeepCopy()
		updated.Data[recordGoneAtKey] = r.now().UTC().Format(time.RFC3339Nano)
		if keepUntil.After(record.KeepUntil) {
			updated.Data[recordKeepUntilKey] = keepUntil.UTC().Format(time.RFC3339Nano)
		}
		if _, err := cms.Update(ctx, updated, metav1.UpdateOptions{}); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

func (r *deletionRecorder) now() time.Time {
	if r.clock != nil {
		return r.clock()
	}
	return time.Now()
}

// record writes the deletion record of c. A record already written for the same object is kept.
func (r *deletionRecorder) record(ctx context.Context, c *clusterv1.ManagedCluster) error {
	record := NewDeletionRecord(r.namespace, c, r.lifetime, r.skew)
	_, err := r.kube.CoreV1().ConfigMaps(r.namespace).Create(ctx, record, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("writing the deletion record of cluster %s: %w", c.Name, err)
	}
	klog.FromContext(ctx).Info("recorded the deletion of a SPIFFE cluster", "cluster", c.Name, "record", record.Name)
	return nil
}

// recordCleaner deletes each deletion record once every SVID it refuses has expired: an SVID
// it refuses was issued before its cutoff (refuseBefore, or deletedAt + the current
// maxClockSkew if later) and lives no longer than maxSVIDLifetime, which the hub enforces in
// the TLS handshake. A record is never deleted before its keepUntil, set from the settings in
// force at the deletion, so lowering maxSVIDLifetime doesn't release the records of SVIDs
// issued under the longer bound.
//
// While a record is kept, the cleaner also raises its refuseBefore when maxClockSkew has been
// raised, and its keepUntil with it, and never lowers them. So lowering maxClockSkew again
// doesn't let in an SVID the record refused under the higher value. It runs only while the
// spiffe driver is listed, because those two settings come from it.
type recordCleaner struct {
	lister corelisterv1.ConfigMapLister
	// clusters shows whether the deleted object still exists; nil skips that check.
	clusters  clusterlisterv1.ManagedClusterLister
	kube      kubernetes.Interface
	namespace string
	lifetime  time.Duration
	skew      time.Duration
	now       func() time.Time
}

// NewDeletionRecordCleanupController returns the controller that deletes expired records.
// configMapInformer must cover the records in namespace.
func NewDeletionRecordCleanupController(
	kubeClient kubernetes.Interface,
	configMapInformer corev1informers.ConfigMapInformer,
	clusterLister clusterlisterv1.ManagedClusterLister,
	namespace string,
	maxSVIDLifetime, maxClockSkew time.Duration,
) factory.Controller {
	c := &recordCleaner{
		lister:    configMapInformer.Lister(),
		clusters:  clusterLister,
		kube:      kubeClient,
		namespace: namespace,
		lifetime:  maxSVIDLifetime,
		skew:      maxClockSkew,
		now:       time.Now,
	}
	return factory.New().
		WithInformersQueueKeysFunc(queue.QueueKeyByMetaNamespaceName, configMapInformer.Informer()).
		WithSync(c.sync).
		ToController("SPIFFEDeletionRecordCleanupController")
}

func (c *recordCleaner) sync(ctx context.Context, syncCtx factory.SyncContext, key string) error {
	ns, name, err := cache.SplitMetaNamespaceKey(key)
	if err != nil || ns != c.namespace {
		return err
	}
	cm, err := c.lister.ConfigMaps(ns).Get(name)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	record, ok := ParseDeletionRecord(cm)
	if !ok {
		return nil
	}
	expires := record.Expires(c.lifetime, c.skew)
	if wait := expires.Sub(c.now()); wait > 0 {
		if cutoff := record.Cutoff(c.skew); cutoff.After(record.RefuseBefore) {
			// Keep the highest cutoff for the record's lifetime. The update requeues the key.
			keepUntil := cutoff.Add(c.lifetime)
			if expires.After(keepUntil) {
				keepUntil = expires
			}
			updated := cm.DeepCopy()
			updated.Data[recordRefuseKey] = cutoff.UTC().Format(time.RFC3339Nano)
			updated.Data[recordKeepUntilKey] = keepUntil.UTC().Format(time.RFC3339Nano)
			_, err := c.kube.CoreV1().ConfigMaps(ns).Update(ctx, updated, metav1.UpdateOptions{})
			if apierrors.IsNotFound(err) {
				return nil
			}
			if err != nil {
				return err
			}
			// Don't rely on the update's event to come back for the expiry.
			syncCtx.Queue().AddAfter(key, keepUntil.Sub(c.now()))
			return nil
		}
		syncCtx.Queue().AddAfter(key, wait)
		return nil
	}
	if c.clusters != nil {
		// The deleted object is still there, its cleanup not done: keep the record. The
		// recorder extends it when the object goes, which brings the record back here.
		if live, err := c.clusters.Get(record.Cluster); err == nil && string(live.UID) == recordedUID(cm) {
			syncCtx.Queue().AddAfter(key, time.Minute)
			return nil
		}
	}
	err = c.kube.CoreV1().ConfigMaps(ns).Delete(ctx, name, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &cm.UID}})
	if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
		return nil
	}
	return err
}

// queueKeyOfRecord queues the cluster a deletion record is about.
func queueKeyOfRecord(obj runtime.Object) []string {
	if m, err := meta.Accessor(obj); err == nil {
		if name := m.GetLabels()[DeletionRecordLabel]; name != "" {
			return []string{name}
		}
	}
	return nil
}
