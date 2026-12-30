package statuscontroller

import (
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
		// A manifest that isn't applied counts as failed even if the live object is gone or can't be read.
		checker.failed = slices.ContainsFunc(manifestWork.Status.ResourceStatus.Manifests, checker.notApplied)
	}
	return checker
}

// targetsRejected reports whether an expectedOwner misses its manifest. The apply controller rejects the work then.
func targetsRejected(manifestWork *workapiv1.ManifestWork) bool {
	manifests := manifestWork.Status.ResourceStatus.Manifests
	metas := make([]workapiv1.ManifestResourceMeta, 0, len(manifests))
	for _, manifest := range manifests {
		metas = append(metas, manifest.ResourceMeta)
	}
	return helper.ValidateExpectedOwnerTargets(manifestWork.Spec, metas) != nil
}

// notApplied reports whether the manifest expects an owner and still has to be applied. Its live object may have been
// changed by another owner, so it must not complete the manifest: a completed manifest is not applied again.
func (o *ownerChecker) notApplied(manifest workapiv1.ManifestCondition) bool {
	return o.enabled && !conditions.IsManifestApplied(manifest) && helper.FindExpectedOwner(manifest.ResourceMeta, o.configs) != nil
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

// setConflict reports an owner that verify rejected as the apply controller does. The manifest then waits for the next
// apply even if the owner is restored before that. A ReadOnly manifest is never applied, so it doesn't wait.
func (o *ownerChecker) setConflict(manifest *workapiv1.ManifestCondition, live *unstructured.Unstructured,
	option *workapiv1.ManifestConfigOption, generation int64) {
	owner := helper.FindExpectedOwner(manifest.ResourceMeta, o.configs)
	if o.invalid || owner == nil || conditions.HasOwnerConflict(*manifest) ||
		(option != nil && option.UpdateStrategy != nil && option.UpdateStrategy.Type == workapiv1.UpdateStrategyTypeReadOnly) {
		return
	}
	meta.SetStatusCondition(&manifest.Conditions, metav1.Condition{
		Type:               workapiv1.ManifestApplied,
		Status:             metav1.ConditionFalse,
		Reason:             workapiv1.AppliedManifestHostingResourceConflict,
		Message:            fmt.Sprintf("The owner changed: %v", apply.CheckExpectedOwner(live, *owner)),
		ObservedGeneration: generation,
	})
}
