package manifestcontroller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	workv1client "open-cluster-management.io/api/client/work/clientset/versioned/typed/work/v1"
	workapiv1 "open-cluster-management.io/api/work/v1"

	"open-cluster-management.io/ocm/pkg/work/helper"
	"open-cluster-management.io/ocm/pkg/work/spoke/apply"
)

// errTrackingNotSaved means that the AppliedManifestWork status on the cluster is behind this sync, so the
// ManifestWork status must not be published yet.
var errTrackingNotSaved = errors.New("failed to save the applied resources")

// expectedOwnerRecord tracks one resource with an expectedOwner in the status of the AppliedManifestWork that
// the sync reconciles. An owner is recorded only here, together with the UID it was verified for.
type expectedOwnerRecord struct {
	client      workv1client.AppliedManifestWorkInterface
	appliedWork *workapiv1.AppliedManifestWork
	// acquired is the entry for the resource without its UID.
	acquired workapiv1.AppliedManifestResourceMeta
	// previous is the status before SaveAdoption.
	previous []workapiv1.AppliedManifestResourceMeta
}

var _ apply.ExpectedOwnerRecord = &expectedOwnerRecord{}

func newExpectedOwnerRecord(client workv1client.AppliedManifestWorkInterface, appliedWork *workapiv1.AppliedManifestWork,
	resourceMeta workapiv1.ManifestResourceMeta, owner *workapiv1.ExpectedOwner) *expectedOwnerRecord {
	return &expectedOwnerRecord{client: client, appliedWork: appliedWork, acquired: workapiv1.AppliedManifestResourceMeta{
		ResourceIdentifier: helper.IdentifierOf(resourceMeta), Version: resourceMeta.Version, ExpectedOwner: owner,
	}}
}

func indexOfResource(resources []workapiv1.AppliedManifestResourceMeta, id workapiv1.ResourceIdentifier) int {
	return slices.IndexFunc(resources, func(resource workapiv1.AppliedManifestResourceMeta) bool {
		return resource.ResourceIdentifier == id
	})
}

func (r *expectedOwnerRecord) Tracked() (types.UID, bool) {
	i := indexOfResource(r.appliedWork.Status.AppliedResources, r.acquired.ResourceIdentifier)
	if i < 0 {
		return "", false
	}
	resource := r.appliedWork.Status.AppliedResources[i]
	return types.UID(resource.UID), resource.ExpectedOwner != nil
}

func (r *expectedOwnerRecord) Acquire(uid types.UID) {
	if uid == "" {
		// The CRD rejects an expectedOwner without a UID, and with it the status of every resource.
		return
	}
	resource := r.acquired
	resource.UID = string(uid)
	if i := indexOfResource(r.appliedWork.Status.AppliedResources, resource.ResourceIdentifier); i >= 0 {
		r.appliedWork.Status.AppliedResources[i] = resource
		return
	}
	r.appliedWork.Status.AppliedResources = append(r.appliedWork.Status.AppliedResources, resource)
}

func (r *expectedOwnerRecord) SaveAdoption(ctx context.Context, uid types.UID) error {
	r.previous = slices.Clone(r.appliedWork.Status.AppliedResources)
	r.Acquire(uid)
	err := r.save(ctx)
	if err != nil {
		r.appliedWork.Status.AppliedResources = r.previous
	}
	return err
}

func (r *expectedOwnerRecord) UndoAdoption(ctx context.Context) error {
	r.appliedWork.Status.AppliedResources = r.previous
	return r.save(ctx)
}

// save writes the applied resources, bound to the resourceVersion they were read at, so an adoption is never
// decided on a stale informer copy. The later status patch of the sync continues from the new resourceVersion.
func (r *expectedOwnerRecord) save(ctx context.Context) error {
	data, err := json.Marshal(map[string]any{
		"metadata": map[string]any{"uid": r.appliedWork.UID, "resourceVersion": r.appliedWork.ResourceVersion},
		"status":   map[string]any{"appliedResources": r.appliedWork.Status.AppliedResources},
	})
	if err != nil {
		return err
	}
	saved, err := r.client.Patch(ctx, r.appliedWork.Name, types.MergePatchType, data, metav1.PatchOptions{}, "status")
	if err != nil {
		// Hide the type of a write conflict: a retry in this sync would use the same stale resourceVersion.
		return fmt.Errorf("%w: %v", errTrackingNotSaved, err)
	}
	r.appliedWork.ResourceVersion = saved.ResourceVersion
	if !saved.DeletionTimestamp.IsZero() {
		return fmt.Errorf("%w: AppliedManifestWork %s is terminating", errTrackingNotSaved, saved.Name)
	}
	return nil
}
