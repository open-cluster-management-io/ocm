package helper

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	workv1client "open-cluster-management.io/api/client/work/clientset/versioned/typed/work/v1"
	workapiv1 "open-cluster-management.io/api/work/v1"
)

const (
	// HostingOwnerLabel carries the expected owner in this prototype in lieu of a Work API field.
	HostingOwnerLabel             = "proto.work.open-cluster-management.io/hosting-owner"
	HostingResourceConflict       = "HostingResourceConflict"
	HostingOwnerChanged           = "HostingOwnerChanged"
	hostingOrphanPolicyAnnotation = "proto.work.open-cluster-management.io/hosting-orphan-policy"
	HostingAddonAnnotation        = "addon.open-cluster-management.io/hosting-addon"
)

// ExpectedHostingOwner decodes the prototype label. Kubernetes names cannot contain underscores.
func ExpectedHostingOwner(labels map[string]string) string {
	return strings.Replace(labels[HostingOwnerLabel], "_", "/", 1)
}

// RecordHostingClaim pins the first owner and records the current orphan policy so
// finalization can honor a ReadOnly Work even after the hub Work disappears.
func RecordHostingClaim(ctx context.Context, client workv1client.AppliedManifestWorkInterface,
	applied *workapiv1.AppliedManifestWork, work *workapiv1.ManifestWork) (*workapiv1.AppliedManifestWork, error) {
	recordedOwner := applied.Labels[HostingOwnerLabel]
	owner := recordedOwner
	if owner == "" {
		owner = work.Labels[HostingOwnerLabel]
	}
	if owner == "" {
		return applied, nil
	}
	var policy string
	if opt := work.Spec.DeleteOption; opt != nil {
		switch opt.PropagationPolicy {
		case workapiv1.DeletePropagationPolicyTypeOrphan, workapiv1.DeletePropagationPolicyTypeSelectivelyOrphan:
			orphanPolicy := workapiv1.DeleteOption{PropagationPolicy: opt.PropagationPolicy, SelectivelyOrphan: opt.SelectivelyOrphan}
			data, err := json.Marshal(orphanPolicy)
			if err != nil {
				return nil, err
			}
			policy = string(data)
		}
	}
	if owner == recordedOwner && policy == applied.Annotations[hostingOrphanPolicyAnnotation] {
		return applied, nil
	}
	updated := applied.DeepCopy()
	if updated.Labels == nil {
		updated.Labels = map[string]string{}
	}
	updated.Labels[HostingOwnerLabel] = owner
	if policy == "" {
		delete(updated.Annotations, hostingOrphanPolicyAnnotation)
	} else {
		if updated.Annotations == nil {
			updated.Annotations = map[string]string{}
		}
		updated.Annotations[hostingOrphanPolicyAnnotation] = policy
	}
	return client.Update(ctx, updated, metav1.UpdateOptions{})
}

func HostingOrphanPolicy(applied *workapiv1.AppliedManifestWork) (*workapiv1.DeleteOption, error) {
	policy := applied.Annotations[hostingOrphanPolicyAnnotation]
	if applied.Labels[HostingOwnerLabel] == "" || policy == "" {
		return nil, nil
	}
	var option workapiv1.DeleteOption
	if err := json.Unmarshal([]byte(policy), &option); err != nil {
		return nil, fmt.Errorf("restore annotation %q on AppliedManifestWork %s to its intended orphan policy: %w", hostingOrphanPolicyAnnotation, applied.Name, err)
	}
	switch option.PropagationPolicy {
	case workapiv1.DeletePropagationPolicyTypeOrphan, workapiv1.DeletePropagationPolicyTypeSelectivelyOrphan:
		return &option, nil
	default:
		return nil, fmt.Errorf("unrecognized orphan policy %q on AppliedManifestWork %s: set annotation %q to an Orphan or SelectivelyOrphan delete option, or remove it for Foreground", option.PropagationPolicy, applied.Name, hostingOrphanPolicyAnnotation)
	}
}
