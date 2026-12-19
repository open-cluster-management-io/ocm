package spiffe

import (
	"context"
	"os"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/kubernetes"
	corelisterv1 "k8s.io/client-go/listers/core/v1"

	clusterv1 "open-cluster-management.io/api/cluster/v1"
)

const (
	// RevocationFinalizer is on every ManagedCluster pinned to a trust domain. When such a cluster
	// is deleted, the registration controller writes a deletion record and then removes it, so a
	// cluster deleted while the controller is down still leaves a record.
	RevocationFinalizer = "open-cluster-management.io/spiffe-revocation"

	// RegisteredAtAnnotation is the NotBefore of the SVID that created a cluster through the gRPC
	// server. The hub sets it with the pin. A cluster whose deletion record refuses that time was
	// created by an agent the hub refused; the registration controller deletes it if the gRPC
	// server could not.
	RegisteredAtAnnotation = "open-cluster-management.io/spiffe-registered-at"

	// DeletionRecordLabel marks a deletion record. Its value is the deleted cluster's name.
	DeletionRecordLabel = "open-cluster-management.io/spiffe-deletion-record"

	recordClusterKey   = "cluster"
	recordDeletedAtKey = "deletedAt"
	recordKeepUntilKey = "keepUntil"
	recordRefuseKey    = "refuseBefore"
	// recordWrittenCutoffKey is refuseBefore as written; unlike refuseBefore it is never raised.
	recordWrittenCutoffKey = "writtenCutoff"
	// recordGoneAtKey is when the deleted object was seen gone and the record extended from then.
	recordGoneAtKey = "clusterGoneAt"

	// DefaultRecordNamespace is the hub namespace when the pod's own namespace can't be read.
	DefaultRecordNamespace = "open-cluster-management-hub"
)

// DeletionRecord says that a cluster was deleted at DeletedAt. While it exists, the hub refuses
// the cluster's SVIDs issued before its cutoff (see RefusesSVIDIssuedAt).
type DeletionRecord struct {
	Cluster   string
	DeletedAt time.Time
	// RefuseBefore is DeletedAt plus the maxClockSkew in force at the deletion. Lowering
	// maxClockSkew later doesn't move the cutoff back. Zero for a record written without it.
	RefuseBefore time.Time
	// KeepUntil is the earliest time the record may be deleted, computed from the
	// maxSVIDLifetime and maxClockSkew in force at the deletion. Lowering them later doesn't
	// shorten it. Zero for a record written without it.
	KeepUntil time.Time
	// WrittenCutoff is RefuseBefore as the record was written. RefuseBefore is raised with
	// maxClockSkew; this never changes. Zero for a record written without it.
	WrittenCutoff time.Time
}

// CutoffAtWrite returns the cutoff the record had when it was written. A cluster the hub let in
// passed the current cutoff of every record it saw, so the only record that can refuse it later
// is one written about the time of the create, with this cutoff. Raising maxClockSkew afterwards
// must not remove a cluster that registered with an SVID valid then.
func (r DeletionRecord) CutoffAtWrite() time.Time {
	if !r.WrittenCutoff.IsZero() {
		return r.WrittenCutoff
	}
	if !r.RefuseBefore.IsZero() {
		return r.RefuseBefore
	}
	return r.DeletedAt
}

// Expires returns when every SVID the record refuses has expired: the later of KeepUntil and
// DeletedAt plus the current lifetime and skew. An SVID the record refuses was issued before
// its cutoff and lives no longer than the lifetime in force when it was issued; KeepUntil
// covers RefuseBefore plus the lifetime at the deletion.
func (r DeletionRecord) Expires(maxSVIDLifetime, maxClockSkew time.Duration) time.Time {
	// From the cutoff, which never moves back, not from the current skew alone.
	expires := r.Cutoff(maxClockSkew).Add(maxSVIDLifetime)
	if r.KeepUntil.After(expires) {
		return r.KeepUntil
	}
	return expires
}

// RefusesSVIDIssuedAt reports whether the record refuses an SVID whose NotBefore is issued. The
// cutoff is the later of RefuseBefore and DeletedAt plus the current maxClockSkew, so it never
// moves back while the record exists. The allowance covers a SPIRE clock ahead of the hub's,
// which dates NotBefore later than it is.
func (r DeletionRecord) RefusesSVIDIssuedAt(issued time.Time, maxClockSkew time.Duration) bool {
	return issued.Before(r.Cutoff(maxClockSkew))
}

// Cutoff returns the time before which the record refuses SVIDs: the later of RefuseBefore and
// DeletedAt plus the current maxClockSkew.
func (r DeletionRecord) Cutoff(maxClockSkew time.Duration) time.Time {
	cutoff := r.DeletedAt.Add(maxClockSkew)
	if r.RefuseBefore.After(cutoff) {
		return r.RefuseBefore
	}
	return cutoff
}

// DeletionRecordName is the record's name: the deleted object's UID, so a cluster deleted twice
// leaves two records.
func DeletionRecordName(c *clusterv1.ManagedCluster) string {
	return deletionRecordPrefix + string(c.UID)
}

const deletionRecordPrefix = "spiffe-deletion-"

// recordedUID returns the UID of the deleted object a record is named after.
func recordedUID(cm *corev1.ConfigMap) string {
	return strings.TrimPrefix(cm.Name, deletionRecordPrefix)
}

// NewDeletionRecord returns the record of the deletion of c, in namespace. It holds the cluster's
// name, its deletion time, the cutoff for its SVIDs and the time until which the record is
// kept, given the maxSVIDLifetime and maxClockSkew in force now; nothing secret.
func NewDeletionRecord(namespace string, c *clusterv1.ManagedCluster, maxSVIDLifetime, maxClockSkew time.Duration) *corev1.ConfigMap {
	deletedAt := time.Now()
	if c.DeletionTimestamp != nil {
		deletedAt = c.DeletionTimestamp.Time
	}
	refuseBefore := deletedAt.Add(maxClockSkew)
	keepUntil := refuseBefore.Add(maxSVIDLifetime)
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      DeletionRecordName(c),
			Namespace: namespace,
			Labels:    map[string]string{DeletionRecordLabel: c.Name},
		},
		Data: map[string]string{
			recordClusterKey:   c.Name,
			recordDeletedAtKey: deletedAt.UTC().Format(time.RFC3339Nano),
			recordRefuseKey:    refuseBefore.UTC().Format(time.RFC3339Nano),
			recordKeepUntilKey: keepUntil.UTC().Format(time.RFC3339Nano),
			// Kept as written: raising maxClockSkew raises refuseBefore, not this.
			recordWrittenCutoffKey: refuseBefore.UTC().Format(time.RFC3339Nano),
		},
	}
}

// ParseDeletionRecord reads a record. A ConfigMap that isn't a well-formed record gives false.
func ParseDeletionRecord(cm *corev1.ConfigMap) (DeletionRecord, bool) {
	cluster := cm.Data[recordClusterKey]
	if cluster == "" || cm.Labels[DeletionRecordLabel] != cluster {
		return DeletionRecord{}, false
	}
	at, err := time.Parse(time.RFC3339, cm.Data[recordDeletedAtKey])
	if err != nil {
		return DeletionRecord{}, false
	}
	r := DeletionRecord{Cluster: cluster, DeletedAt: at}
	if v, ok := cm.Data[recordKeepUntilKey]; ok {
		keep, err := time.Parse(time.RFC3339, v)
		if err != nil {
			return DeletionRecord{}, false
		}
		r.KeepUntil = keep
	}
	if v, ok := cm.Data[recordRefuseKey]; ok {
		refuse, err := time.Parse(time.RFC3339, v)
		if err != nil {
			return DeletionRecord{}, false
		}
		r.RefuseBefore = refuse
	}
	if v, ok := cm.Data[recordWrittenCutoffKey]; ok {
		written, err := time.Parse(time.RFC3339, v)
		if err != nil {
			return DeletionRecord{}, false
		}
		r.WrittenCutoff = written
	}
	return r, true
}

// DeletionRecords looks up the deletion records of a cluster.
type DeletionRecords interface {
	// ForCluster returns the cluster's records. fresh reads them from the API server instead of
	// the cache, so a record written a moment ago counts.
	ForCluster(ctx context.Context, cluster string, fresh bool) ([]DeletionRecord, error)
}

type deletionRecords struct {
	namespace string
	lister    corelisterv1.ConfigMapLister
	client    kubernetes.Interface
}

// NewDeletionRecords returns a lookup over the records in namespace. lister must cover the
// records of that namespace; client is used for fresh reads.
func NewDeletionRecords(namespace string, lister corelisterv1.ConfigMapLister, client kubernetes.Interface) DeletionRecords {
	return &deletionRecords{namespace: namespace, lister: lister, client: client}
}

func (d *deletionRecords) ForCluster(ctx context.Context, cluster string, fresh bool) ([]DeletionRecord, error) {
	selector := labels.SelectorFromSet(labels.Set{DeletionRecordLabel: cluster})
	var cms []*corev1.ConfigMap
	if fresh {
		list, err := d.client.CoreV1().ConfigMaps(d.namespace).List(ctx, metav1.ListOptions{LabelSelector: selector.String()})
		if err != nil {
			return nil, err
		}
		for i := range list.Items {
			cms = append(cms, &list.Items[i])
		}
	} else {
		var err error
		if cms, err = d.lister.ConfigMaps(d.namespace).List(selector); err != nil {
			return nil, err
		}
	}
	var out []DeletionRecord
	for _, cm := range cms {
		if r, ok := ParseDeletionRecord(cm); ok {
			out = append(out, r)
		}
	}
	return out, nil
}

// RecordNamespace returns the namespace of the pod it runs in, where the deletion records are
// kept, or DefaultRecordNamespace.
func RecordNamespace() string {
	if b, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace"); err == nil {
		if ns := strings.TrimSpace(string(b)); ns != "" {
			return ns
		}
	}
	return DefaultRecordNamespace
}
