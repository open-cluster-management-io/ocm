package apply

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/openshift/library-go/pkg/operator/resource/resourcemerge"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/util/csaupgrade"
	"k8s.io/klog/v2"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"

	workapiv1 "open-cluster-management.io/api/work/v1"
	"open-cluster-management.io/sdk-go/pkg/basecontroller/events"

	"open-cluster-management.io/ocm/pkg/work/helper"
)

// HostingOwnerConflictError reports a live resource that is unannotated or owned by another addon instance.
type HostingOwnerConflictError struct {
	Expected, Observed string
}

func (e *HostingOwnerConflictError) Error() string {
	observed := e.Observed
	if observed == "" {
		observed = "<none>"
	}
	return fmt.Sprintf("expected hosting owner %q, live resource is owned by %s", e.Expected, observed)
}

// HostingOwnerApply creates an absent resource, applies an owned one with forced server-side apply, and
// leaves a foreign one unchanged. Every write is bound to the object it checked.
type HostingOwnerApply struct {
	client   dynamic.Interface
	expected string
}

func NewHostingOwnerApply(client dynamic.Interface, expected string) *HostingOwnerApply {
	return &HostingOwnerApply{client: client, expected: expected}
}

func (h *HostingOwnerApply) Apply(ctx context.Context,
	gvr schema.GroupVersionResource,
	required *unstructured.Unstructured,
	owner metav1.OwnerReference,
	option *workapiv1.ManifestConfigOption,
	_ events.Recorder) (runtime.Object, error) {
	if got := required.GetAnnotations()[helper.HostingAddonAnnotation]; got != h.expected {
		return nil, fmt.Errorf("manifest %s annotation is %q, want the Work's expected owner %q",
			helper.HostingAddonAnnotation, got, h.expected)
	}
	if option == nil || option.UpdateStrategy == nil || option.UpdateStrategy.Type != workapiv1.UpdateStrategyTypeServerSideApply ||
		option.UpdateStrategy.ServerSideApply == nil || !option.UpdateStrategy.ServerSideApply.Force {
		return nil, fmt.Errorf("hosting owner %q requires ServerSideApply with force enabled", h.expected)
	}
	ssa := option.UpdateStrategy.ServerSideApply
	if len(ssa.IgnoreFields) > 0 {
		return nil, fmt.Errorf("hosting owner %q does not support server-side apply ignoreFields", h.expected)
	}
	fieldManager := ssa.FieldManager
	if fieldManager == "" {
		fieldManager = workapiv1.DefaultFieldManager
	}
	obj := required.DeepCopy()
	removeCreationTimeFromMetadata(obj.Object, klog.FromContext(ctx))
	// AppliedManifestWork references are set by the Work deletion policy.
	// A shared SSA manager must never acquire these references from a manifest.
	if refs := obj.GetOwnerReferences(); len(refs) > 0 {
		refs = slices.DeleteFunc(refs, isAppliedManifestWorkReference)
		if len(refs) == 0 {
			refs = nil
		}
		obj.SetOwnerReferences(refs)
	}
	resource := h.client.Resource(gvr).Namespace(required.GetNamespace())

	// A POST records fields under operation Update. Use a manager unique to the
	// addon so only the fields from its own Create move into SSA ownership.
	cluster, addon, _ := strings.Cut(h.expected, "/")
	createManager := "work-agent-hosting-create-" + helper.OwnerKeyHash(cluster, addon)
	live, err := resource.Get(ctx, required.GetName(), metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		// A create request can't overwrite an object that appears at the same name in the meantime;
		// AlreadyExists sends the next reconcile through the ownership check again.
		refs := obj.GetOwnerReferences()
		var modified bool
		resourcemerge.MergeOwnerRefs(&modified, &refs, []metav1.OwnerReference{owner})
		if modified {
			obj.SetOwnerReferences(refs)
		}
		created, err := resource.Create(ctx, obj, metav1.CreateOptions{FieldManager: createManager})
		if err != nil {
			return nil, err
		}
		return created, nil
	case err != nil:
		return nil, err
	}

	checked, err := h.prepareHostingResource(ctx, resource, live, owner, createManager, fieldManager)
	if err != nil {
		if checked != nil {
			return checked, err
		}
		return nil, err
	}
	obj.SetUID(checked.GetUID())
	obj.SetResourceVersion(checked.GetResourceVersion())
	applied, err := resource.Apply(ctx, obj.GetName(), obj, metav1.ApplyOptions{FieldManager: fieldManager, Force: true})
	if err != nil {
		// The checked UID remains eligible for cleanup after a rejected spec.
		return checked, err
	}
	return applied, nil
}

// Establish the deletion policy before applying the spec, which may fail validation.
// Use one optimistic patch for all bookkeeping based on this ownership check.
func (h *HostingOwnerApply) prepareHostingResource(ctx context.Context, resource dynamic.ResourceInterface, live *unstructured.Unstructured,
	owner metav1.OwnerReference, createManager, fieldManager string) (*unstructured.Unstructured, error) {
	observed := live.GetAnnotations()[helper.HostingAddonAnnotation]
	patch := &unstructured.Unstructured{}
	refs := live.GetOwnerReferences()
	workUID := types.UID(strings.TrimSuffix(string(owner.UID), "-"))
	ownedByWork := slices.ContainsFunc(refs, func(ref metav1.OwnerReference) bool { return ref.UID == workUID })
	if observed != h.expected {
		// An earlier attempt can attach our ownerReference before losing the SSA
		// race. Keep that UID for finalization, without mutating a foreign object.
		conflict := &HostingOwnerConflictError{Expected: h.expected, Observed: observed}
		if ownedByWork {
			return live, conflict
		}
		return nil, conflict
	}
	modified := false
	resourcemerge.MergeOwnerRefs(&modified, &refs, []metav1.OwnerReference{owner})
	if modified {
		patch.SetOwnerReferences(refs)
	}

	fields := live.GetManagedFields()
	if slices.ContainsFunc(fields, func(entry metav1.ManagedFieldsEntry) bool {
		return entry.Manager == createManager && entry.Operation == metav1.ManagedFieldsOperationUpdate && entry.Subresource == ""
	}) {
		if err := excludeWorkReferencesFromCreateFields(fields, createManager, live.GetOwnerReferences()); err != nil {
			return live, err
		}
		patch.SetManagedFields(fields)
		if err := csaupgrade.UpgradeManagedFields(patch, sets.New(createManager), fieldManager); err != nil {
			return live, err
		}
	}
	if len(patch.Object) == 0 {
		return live, nil
	}
	patch.SetUID(live.GetUID())
	patch.SetResourceVersion(live.GetResourceVersion())
	data, err := json.Marshal(patch)
	if err != nil {
		return nil, err
	}
	updated, err := resource.Patch(ctx, live.GetName(), types.MergePatchType, data, metav1.PatchOptions{})
	if err != nil {
		if ownedByWork {
			return live, err
		}
		return nil, err
	}
	if observed = updated.GetAnnotations()[helper.HostingAddonAnnotation]; observed != h.expected {
		return updated, &HostingOwnerConflictError{Expected: h.expected, Observed: observed}
	}
	return updated, nil
}

// The POST needs a Work reference for immediate cleanup. Keep Work references
// out of the shared SSA manager when transferring ownership of the manifest fields.
func excludeWorkReferencesFromCreateFields(entries []metav1.ManagedFieldsEntry, createManager string, refs []metav1.OwnerReference) error {
	list := fieldpath.MakePathOrDie("metadata", "ownerReferences")
	workRefs := fieldpath.NewSet()
	for _, ref := range refs {
		if isAppliedManifestWorkReference(ref) {
			workRefs.Insert(fieldpath.MakePathOrDie("metadata", "ownerReferences", fieldpath.KeyByFields("uid", string(ref.UID))))
		}
	}
	for i := range entries {
		entry := &entries[i]
		if entry.Manager != createManager || entry.Operation != metav1.ManagedFieldsOperationUpdate || entry.Subresource != "" {
			continue
		}
		var owned fieldpath.Set
		if err := owned.FromJSON(entry.FieldsV1.GetRawReader()); err != nil {
			return err
		}
		transfer := fieldpath.NewSet()
		owned.RecursiveDifference(workRefs).Iterate(func(path fieldpath.Path) {
			if !path.Equals(list) {
				transfer.Insert(path)
			}
		})
		raw, err := transfer.ToJSON()
		if err != nil {
			return err
		}
		entry.FieldsV1.SetRawBytes(raw)
	}
	return nil
}

func isAppliedManifestWorkReference(ref metav1.OwnerReference) bool {
	return ref.APIVersion == workapiv1.GroupVersion.String() && ref.Kind == "AppliedManifestWork"
}
