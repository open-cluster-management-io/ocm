package spiffe

import (
	"context"
	"fmt"
	"path"

	"k8s.io/klog/v2"

	clusterv1 "open-cluster-management.io/api/cluster/v1"

	hubspiffe "open-cluster-management.io/ocm/pkg/registration/hub/spiffe"
	"open-cluster-management.io/ocm/pkg/registration/register"
)

// HubDriver is the hub side of the spiffe driver. The agents' identities come from SPIRE, so
// there is nothing to approve or sign; the driver only decides automatic acceptance.
type HubDriver struct {
	autoApprovedIdentities []string
	records                hubspiffe.DeletionRecords
}

var _ register.HubDriver = &HubDriver{}

// NewHubDriver returns the spiffe hub driver. autoApprovedIdentities are SPIFFE IDs in which "*"
// matches one whole path segment. While records has a deletion of a cluster's name on record, a
// cluster of that name is never accepted automatically.
func NewHubDriver(autoApprovedIdentities []string, records hubspiffe.DeletionRecords) (*HubDriver, error) {
	if err := ValidateAutoApprovedIdentities(autoApprovedIdentities); err != nil {
		return nil, err
	}
	return &HubDriver{autoApprovedIdentities: autoApprovedIdentities, records: records}, nil
}

// ValidateAutoApprovedIdentities checks that every entry is a usable pattern.
func ValidateAutoApprovedIdentities(ids []string) error {
	for _, id := range ids {
		if _, err := path.Match(id, ""); err != nil {
			return fmt.Errorf("auto-approved SPIFFE ID %q: %w", id, err)
		}
	}
	return nil
}

// CreatePermissions has nothing to do: the hub RBAC of the cluster's agents is created by the
// registration controller, as for every driver.
func (d *HubDriver) CreatePermissions(context.Context, *clusterv1.ManagedCluster) error { return nil }

// Run has nothing to run: there is no CSR to approve.
func (d *HubDriver) Run(context.Context, int) {}

// Cleanup has nothing to clean: the driver creates no resources.
func (d *HubDriver) Cleanup(context.Context, *clusterv1.ManagedCluster) error { return nil }

// Accept decides automatic acceptance (with the ManagedClusterAutoApproval feature gate), as
// the csr and grpc drivers do for their users. A cluster that a spiffe agent registered, which
// the hub records in the spiffe-registered-by annotation, is accepted only if that SPIFFE ID
// matches an auto-approved identity; with none configured, never. Nor while the deletion of a
// cluster with the same name is on record: a cluster that was just deleted comes back accepted
// only if an admin accepts it. Any other cluster isn't this driver's to decide.
func (d *HubDriver) Accept(cluster *clusterv1.ManagedCluster) bool {
	registeredBy, isSPIFFE := cluster.Annotations[clusterv1.SPIFFERegisteredByAnnotationKey]
	if !isSPIFFE {
		return true
	}
	if d.records != nil {
		// Read from the API server, not the cache: a cache not loaded yet after a restart, or
		// behind a record written a moment ago, would show no record.
		records, err := d.records.ForCluster(context.TODO(), cluster.Name, true)
		if err != nil || len(records) > 0 {
			klog.Infof("cluster %s is not accepted automatically: its deletion is on record (%v)", cluster.Name, err)
			return false
		}
	}
	for _, pattern := range d.autoApprovedIdentities {
		if matched, _ := path.Match(pattern, registeredBy); matched {
			return true
		}
	}
	return false
}
