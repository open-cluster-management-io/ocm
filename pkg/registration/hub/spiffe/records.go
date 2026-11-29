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

	// DeletionRecordLabel marks a deletion record. Its value is the deleted cluster's name.
	DeletionRecordLabel = "open-cluster-management.io/spiffe-deletion-record"

	recordClusterKey   = "cluster"
	recordDeletedAtKey = "deletedAt"

	// DefaultRecordNamespace is the hub namespace when the pod's own namespace can't be read.
	DefaultRecordNamespace = "open-cluster-management-hub"
)

// DeletionRecord says that a cluster was deleted at DeletedAt. While it exists, the hub refuses
// the cluster's SVIDs issued before DeletedAt plus the clock allowance.
type DeletionRecord struct {
	Cluster   string
	DeletedAt time.Time
}

// RefusesSVIDIssuedAt reports whether the record refuses an SVID whose NotBefore is issued. The
// allowance covers a SPIRE clock ahead of the hub's, which dates NotBefore later than it is.
func (r DeletionRecord) RefusesSVIDIssuedAt(issued time.Time, maxClockSkew time.Duration) bool {
	return issued.Before(r.DeletedAt.Add(maxClockSkew))
}

// DeletionRecordName is the record's name: the deleted object's UID, so a cluster deleted twice
// leaves two records.
func DeletionRecordName(c *clusterv1.ManagedCluster) string {
	return "spiffe-deletion-" + string(c.UID)
}

// NewDeletionRecord returns the record of the deletion of c, in namespace. It holds the cluster's
// name and its deletion time, nothing secret.
func NewDeletionRecord(namespace string, c *clusterv1.ManagedCluster) *corev1.ConfigMap {
	deletedAt := time.Now()
	if c.DeletionTimestamp != nil {
		deletedAt = c.DeletionTimestamp.Time
	}
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      DeletionRecordName(c),
			Namespace: namespace,
			Labels:    map[string]string{DeletionRecordLabel: c.Name},
		},
		Data: map[string]string{
			recordClusterKey:   c.Name,
			recordDeletedAtKey: deletedAt.UTC().Format(time.RFC3339),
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
	return DeletionRecord{Cluster: cluster, DeletedAt: at}, true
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
