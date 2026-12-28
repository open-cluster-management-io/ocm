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
	invalid := enabled && helper.ValidateExpectedOwners(configs) != nil
	checker := &ownerChecker{enabled: enabled, configs: configs, invalid: invalid, failed: invalid}
	if enabled && !invalid {
		// A conflict stays until the apply controller resolves it, even if the live object is gone or can't be read.
		checker.failed = slices.ContainsFunc(manifestWork.Status.ResourceStatus.Manifests, checker.hasConflict)
	}
	return checker
}

// hasConflict reports whether the apply controller found another owner for the manifest.
func (o *ownerChecker) hasConflict(manifest workapiv1.ManifestCondition) bool {
	applied := meta.FindStatusCondition(manifest.Conditions, workapiv1.ManifestApplied)
	return applied != nil && applied.Reason == workapiv1.AppliedManifestHostingResourceConflict &&
		helper.FindExpectedOwner(manifest.ResourceMeta, o.configs) != nil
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
