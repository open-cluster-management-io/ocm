package manifestcontroller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"

	workv1client "open-cluster-management.io/api/client/work/clientset/versioned/typed/work/v1"
	workapiv1 "open-cluster-management.io/api/work/v1"

	"open-cluster-management.io/ocm/pkg/work/helper"
	"open-cluster-management.io/ocm/pkg/work/spoke/apply"
	"open-cluster-management.io/ocm/pkg/work/spoke/conditions"
)

// errTrackingNotSaved means that the AppliedManifestWork status on the cluster is behind this sync, so the
// ManifestWork status must not be published yet.
var errTrackingNotSaved = errors.New("failed to save the applied resources")

// validateExpectedOwners rejects a Work whose expectedOwner configs can't be applied safely to its manifests.
func validateExpectedOwners(spec workapiv1.ManifestWorkSpec, metas []workapiv1.ManifestResourceMeta) error {
	if err := helper.ValidateExpectedOwners(spec.ManifestConfigs); err != nil {
		return err
	}
	return helper.ValidateExpectedOwnerTargets(spec, metas)
}

// ownerChanged reports whether the status controller found a change that needs an apply: a resource was taken over, the
// object of another owner was restored, deleted or can't be read anymore, or a completion was taken back. It must not
// use a condition that the apply writes too: with a stale watch both controllers would then trigger each other forever.
func ownerChanged(oldWork, newWork *workapiv1.ManifestWork) bool {
	if meta.IsStatusConditionTrue(oldWork.Status.Conditions, workapiv1.WorkComplete) &&
		!meta.IsStatusConditionTrue(newWork.Status.Conditions, workapiv1.WorkComplete) {
		return true
	}
	return slices.ContainsFunc(newWork.Status.ResourceStatus.Manifests, func(manifest workapiv1.ManifestCondition) bool {
		old := helper.FindManifestCondition(manifest.ResourceMeta, oldWork.Status.ResourceStatus.Manifests)
		return old != nil && conditions.IsAvailableUnverified(*old) != conditions.IsAvailableUnverified(manifest)
	})
}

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
	// UndoAdoption must not remove the record of an earlier adoption, so the copy of this sync has to be current.
	current, err := r.client.Get(ctx, r.appliedWork.Name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("%w: %v", errTrackingNotSaved, err)
	}
	if current.UID != r.appliedWork.UID || current.ResourceVersion != r.appliedWork.ResourceVersion {
		return fmt.Errorf("%w: AppliedManifestWork %s was changed since it was read", errTrackingNotSaved, current.Name)
	}
	r.previous = slices.Clone(r.appliedWork.Status.AppliedResources)
	r.Acquire(uid)
	if err := r.save(ctx); err != nil {
		// The save can be stored although it failed.
		return errors.Join(err, r.UndoAdoption(ctx))
	}
	return nil
}

// UndoAdoption retries, because a record that stays would report the Namespace as a conflict on every later sync.
func (r *expectedOwnerRecord) UndoAdoption(ctx context.Context) error {
	adopted := r.appliedWork.Status.AppliedResources
	r.appliedWork.Status.AppliedResources = r.previous
	undoErr := errTrackingNotSaved
	if err := wait.ExponentialBackoffWithContext(ctx, retry.DefaultBackoff, func(ctx context.Context) (bool, error) {
		current, err := r.client.Get(ctx, r.appliedWork.Name, metav1.GetOptions{})
		if err != nil {
			undoErr = fmt.Errorf("%w: %v", errTrackingNotSaved, err)
			return false, nil
		}
		if current.UID != r.appliedWork.UID || !equality.Semantic.DeepEqual(current.Status.AppliedResources, adopted) {
			return true, nil // The adoption is not stored.
		}
		r.appliedWork.ResourceVersion = current.ResourceVersion
		undoErr = r.save(ctx)
		return undoErr == nil, nil
	}); err != nil {
		return undoErr
	}
	return nil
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
