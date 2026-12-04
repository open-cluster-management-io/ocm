// Package spiffe holds the hub controllers of the spiffe registration driver.
package spiffe

import (
	"context"
	"fmt"
	"slices"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corev1informers "k8s.io/client-go/informers/core/v1"
	"k8s.io/client-go/kubernetes"
	corelisterv1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	clusterclient "open-cluster-management.io/api/client/cluster/clientset/versioned"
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
//     once: nothing waits for SVIDs to expire;
//   - with the gate off, it removes the finalizer from every cluster, so none is left that can't
//     be deleted. A cluster deleted then leaves no record.
//
// It holds only the finalizer: the other controllers clean up the cluster as usual.
type deletionRecorder struct {
	patcher   patcher.Patcher[*clusterv1.ManagedCluster, clusterv1.ManagedClusterSpec, clusterv1.ManagedClusterStatus]
	lister    clusterlisterv1.ManagedClusterLister
	kube      kubernetes.Interface
	namespace string
	gateOn    bool
}

// NewDeletionRecordController returns the controller that keeps the finalizer and writes the
// records in namespace. gateOn is whether the SPIFFERegistration feature gate is on.
func NewDeletionRecordController(
	clusterClient clusterclient.Interface,
	clusterInformer clusterinformerv1.ManagedClusterInformer,
	kubeClient kubernetes.Interface,
	namespace string,
	gateOn bool,
) factory.Controller {
	r := &deletionRecorder{
		patcher: patcher.NewPatcher[
			*clusterv1.ManagedCluster, clusterv1.ManagedClusterSpec, clusterv1.ManagedClusterStatus](
			clusterClient.ClusterV1().ManagedClusters()),
		lister:    clusterInformer.Lister(),
		kube:      kubeClient,
		namespace: namespace,
		gateOn:    gateOn,
	}
	return factory.New().
		WithInformersQueueKeysFunc(queue.QueueKeyByMetaName, clusterInformer.Informer()).
		WithSync(r.sync).
		ToController("SPIFFEDeletionRecordController")
}

func (r *deletionRecorder) sync(ctx context.Context, _ factory.SyncContext, name string) error {
	c, err := r.lister.Get(name)
	if apierrors.IsNotFound(err) {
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
	if c.DeletionTimestamp.IsZero() {
		if _, pinned := c.Annotations[clusterv1.SPIFFETrustDomainAnnotationKey]; pinned && !has {
			_, err := r.patcher.AddFinalizer(ctx, c, RevocationFinalizer)
			return err
		}
		return nil
	}
	if !has {
		return nil
	}
	// The record is written before the finalizer goes, so a failed write is retried and the
	// deletion never goes unrecorded.
	record := NewDeletionRecord(r.namespace, c)
	if _, err := r.kube.CoreV1().ConfigMaps(r.namespace).Create(ctx, record, metav1.CreateOptions{}); err != nil &&
		!apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("writing the deletion record of cluster %s: %w", c.Name, err)
	}
	klog.FromContext(ctx).Info("recorded the deletion of a SPIFFE cluster", "cluster", c.Name, "record", record.Name)
	return r.patcher.RemoveFinalizer(ctx, c, RevocationFinalizer)
}

// recordCleaner deletes each deletion record once every SVID it refuses has expired: an SVID
// it refuses was issued before deletedAt + maxClockSkew and lives no longer than
// maxSVIDLifetime, which the hub enforces in the TLS handshake. It runs only while the spiffe
// driver is listed, because those two settings come from it.
type recordCleaner struct {
	lister    corelisterv1.ConfigMapLister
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
	namespace string,
	maxSVIDLifetime, maxClockSkew time.Duration,
) factory.Controller {
	c := &recordCleaner{
		lister:    configMapInformer.Lister(),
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
	expires := record.DeletedAt.Add(c.lifetime + c.skew)
	if wait := expires.Sub(c.now()); wait > 0 {
		syncCtx.Queue().AddAfter(key, wait)
		return nil
	}
	err = c.kube.CoreV1().ConfigMaps(ns).Delete(ctx, name, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &cm.UID}})
	if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
		return nil
	}
	return err
}
