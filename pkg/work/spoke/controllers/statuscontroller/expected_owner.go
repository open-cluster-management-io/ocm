package statuscontroller

import (
	"slices"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	workapiv1 "open-cluster-management.io/api/work/v1"

	"open-cluster-management.io/ocm/pkg/work/helper"
	"open-cluster-management.io/ocm/pkg/work/spoke/apply"
	"open-cluster-management.io/ocm/pkg/work/spoke/conditions"
)

// ownerChecker decides for one work whether the status of a live object may be reported.
type ownerChecker struct {
	enabled bool
	configs []workapiv1.ManifestConfigOption
	// invalid means that the work has an invalid expectedOwner config, so no owner is known.
	invalid bool
	// failed means that at least one manifest failed its ownership check.
	failed bool
}

func newOwnerChecker(manifestWork *workapiv1.ManifestWork) *ownerChecker {
	configs := manifestWork.Spec.ManifestConfigs
	enabled := helper.ExpectedOwnerEnabled(configs)
	invalid := enabled && (helper.ValidateExpectedOwners(configs) != nil || targetsRejected(manifestWork))
	checker := &ownerChecker{enabled: enabled, configs: configs, invalid: invalid, failed: invalid}
	if enabled && !invalid {
		// A conflict stays until the apply controller resolves it, even if the live object is gone or can't be read.
		checker.failed = slices.ContainsFunc(manifestWork.Status.ResourceStatus.Manifests, checker.hasConflict)
	}
	return checker
}

// targetsRejected reports whether the apply controller rejected the work because an expectedOwner misses its manifest.
// Until this generation was applied, the manifests in the status don't belong to the configs in the spec.
func targetsRejected(manifestWork *workapiv1.ManifestWork) bool {
	applied := meta.FindStatusCondition(manifestWork.Status.Conditions, workapiv1.WorkApplied)
	if applied == nil || applied.ObservedGeneration != manifestWork.Generation {
		return false
	}
	manifests := manifestWork.Status.ResourceStatus.Manifests
	metas := make([]workapiv1.ManifestResourceMeta, 0, len(manifests))
	for _, manifest := range manifests {
		metas = append(metas, manifest.ResourceMeta)
	}
	return helper.ValidateExpectedOwnerTargets(manifestWork.Spec.ManifestConfigs, manifestWork.Spec.Workload.Manifests, metas) != nil
}

// hasConflict reports whether the apply controller found another owner for the manifest and didn't apply it since.
func (o *ownerChecker) hasConflict(manifest workapiv1.ManifestCondition) bool {
	return o.enabled && conditions.HasOwnerConflict(manifest) && helper.FindExpectedOwner(manifest.ResourceMeta, o.configs) != nil
}

// checkUnread handles a manifest whose live object is gone or can't be read. If its last read found another owner, the
// ownership check still counts as failed.
func (o *ownerChecker) checkUnread(manifest workapiv1.ManifestCondition) {
	if o.enabled && conditions.IsStatusUnverified(manifest) && helper.FindExpectedOwner(manifest.ResourceMeta, o.configs) != nil {
		o.failed = true
	}
}

// verify reports whether live has the owner that the manifest expects, if it expects one.
func (o *ownerChecker) verify(manifest workapiv1.ManifestCondition, live *unstructured.Unstructured) bool {
	if !o.enabled {
		return true
	}
	if o.invalid {
		return false
	}
	owner := helper.FindExpectedOwner(manifest.ResourceMeta, o.configs)
	if owner == nil {
		return true
	}
	if apply.CheckExpectedOwner(live, *owner) != nil {
		o.failed = true
		return false
	}
	return true
}
