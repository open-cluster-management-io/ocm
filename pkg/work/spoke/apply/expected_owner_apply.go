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

// ExpectedOwnerConflictError reports a live resource whose owner annotation is missing or names another owner.
type ExpectedOwnerConflictError struct {
	AnnotationKey, Expected, Observed string
}

func (e *ExpectedOwnerConflictError) Error() string {
	observed := fmt.Sprintf("%q", e.Observed)
	if e.Observed == "" {
		observed = "<none>"
	}
	return fmt.Sprintf("expected owner %q in annotation %q, live resource is owned by %s",
		e.Expected, e.AnnotationKey, observed)
}

// ExpectedOwnerApply applies a manifest that declares an expectedOwner. It creates an absent resource,
// applies an owned one with forced server-side apply, and leaves a resource of another owner unchanged.
// Every write to an existing object is bound to the UID and resourceVersion of the object it checked.
type ExpectedOwnerApply struct {
	client   dynamic.Interface
	expected workapiv1.ExpectedOwner
	// trackedUID is the UID this Work already tracks for the resource, if any. An unannotated
	// Namespace is adopted only when its UID is not tracked, so a Namespace is adopted at most once.
	trackedUID types.UID
}

func NewExpectedOwnerApply(client dynamic.Interface, expected workapiv1.ExpectedOwner, trackedUID types.UID) *ExpectedOwnerApply {
	return &ExpectedOwnerApply{client: client, expected: expected, trackedUID: trackedUID}
}

func (a *ExpectedOwnerApply) Apply(ctx context.Context,
	gvr schema.GroupVersionResource,
	required *unstructured.Unstructured,
	owner metav1.OwnerReference,
	option *workapiv1.ManifestConfigOption,
	_ events.Recorder) (runtime.Object, error) {
	key, value := a.expected.AnnotationKey, a.expected.Value
	if got := required.GetAnnotations()[key]; got != value {
		return nil, fmt.Errorf("manifest annotation %q is %q, want the expected owner %q", key, got, value)
	}
	if option == nil || option.UpdateStrategy == nil || option.UpdateStrategy.Type != workapiv1.UpdateStrategyTypeServerSideApply ||
		option.UpdateStrategy.ServerSideApply == nil || !option.UpdateStrategy.ServerSideApply.Force {
		return nil, fmt.Errorf("expectedOwner requires the ServerSideApply update strategy with force enabled")
	}
	ssa := option.UpdateStrategy.ServerSideApply
	if len(ssa.IgnoreFields) > 0 {
		return nil, fmt.Errorf("expectedOwner does not support server-side apply ignoreFields")
	}
	fieldManager := ssa.FieldManager
	if fieldManager == "" {
		fieldManager = workapiv1.DefaultFieldManager
	}
	obj := required.DeepCopy()
	removeCreationTimeFromMetadata(obj.Object, klog.FromContext(ctx))
	// AppliedManifestWork references are set from the Work deletion policy only.
	// A shared SSA manager must never take ownership of them from a manifest.
	if refs := obj.GetOwnerReferences(); len(refs) > 0 {
		refs = slices.DeleteFunc(refs, isAppliedManifestWorkReference)
		if len(refs) == 0 {
			refs = nil
		}
		obj.SetOwnerReferences(refs)
	}
	resource := a.client.Resource(gvr).Namespace(required.GetNamespace())

	// A create records its fields under operation Update. Use a manager unique to the owner,
	// so only the fields from its own create move into SSA ownership afterwards.
	createManager := "work-agent-create-" + helper.ExpectedOwnerHash(a.expected)
	live, err := resource.Get(ctx, required.GetName(), metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		// A create can't overwrite an object that appears at the same name in the meantime.
		// AlreadyExists sends the next attempt through the ownership check again.
		refs := obj.GetOwnerReferences()
		modified := false
		resourcemerge.MergeOwnerRefs(&modified, &refs, []metav1.OwnerReference{owner})
		if modified {
			obj.SetOwnerReferences(refs)
		}
		created, err := resource.Create(ctx, obj, metav1.CreateOptions{FieldManager: createManager})
		if err != nil {
			// Return a nil interface, not a nil *Unstructured: callers check the result against nil.
			return nil, err
		}
		return created, nil
	case err != nil:
		return nil, err
	}

	checked, err := a.prepare(ctx, gvr, resource, live, owner, createManager, fieldManager)
	if err != nil {
		if checked == nil {
			return nil, err
		}
		return checked, err
	}
	obj.SetUID(checked.GetUID())
	obj.SetResourceVersion(checked.GetResourceVersion())
	applied, err := resource.Apply(ctx, obj.GetName(), obj, metav1.ApplyOptions{FieldManager: fieldManager, Force: true})
	if err != nil {
		// Return the checked object so its UID stays tracked for cleanup after a rejected spec.
		return checked, err
	}
	return applied, nil
}

// prepare checks the live owner and, in one patch bound to the live UID and resourceVersion, adopts an
// eligible Namespace, sets the Work owner reference, and moves the create manager's fields to the SSA
// manager. The owner reference is set before the spec is applied, so a spec the API server rejects
// does not prevent cleanup.
func (a *ExpectedOwnerApply) prepare(ctx context.Context, gvr schema.GroupVersionResource, resource dynamic.ResourceInterface,
	live *unstructured.Unstructured, owner metav1.OwnerReference, createManager, fieldManager string) (*unstructured.Unstructured, error) {
	key, value := a.expected.AnnotationKey, a.expected.Value
	observed, annotated := live.GetAnnotations()[key]
	refs := live.GetOwnerReferences()
	// owner carries a "-" suffix when the deletion policy orphans the resource.
	workUID := types.UID(strings.TrimSuffix(string(owner.UID), "-"))
	ownedByWork := slices.ContainsFunc(refs, func(ref metav1.OwnerReference) bool { return ref.UID == workUID })

	patch := &unstructured.Unstructured{}
	if observed != value {
		if annotated || !a.canAdopt(gvr, live) {
			conflict := &ExpectedOwnerConflictError{AnnotationKey: key, Expected: value, Observed: observed}
			// An earlier attempt can set our owner reference and then lose a race. Return the live
			// object so its UID stays tracked for cleanup, without changing a resource we don't own.
			if ownedByWork {
				return live, conflict
			}
			return nil, conflict
		}
		patch.SetAnnotations(map[string]string{key: value})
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
	if observed = updated.GetAnnotations()[key]; observed != value {
		return updated, &ExpectedOwnerConflictError{AnnotationKey: key, Expected: value, Observed: observed}
	}
	return updated, nil
}

// canAdopt reports whether an unannotated live resource may be adopted: only a core Namespace, only with
// the AdoptIfUnannotated policy, and only when this Work doesn't already track the Namespace's UID.
func (a *ExpectedOwnerApply) canAdopt(gvr schema.GroupVersionResource, live *unstructured.Unstructured) bool {
	return a.expected.AdoptionPolicy == workapiv1.ExpectedOwnerAdoptionPolicyAdoptIfUnannotated &&
		gvr.Group == "" && gvr.Resource == "namespaces" &&
		live.GetUID() != a.trackedUID
}

// The create needs a Work owner reference for immediate cleanup. Keep Work references out of the
// shared SSA manager when the create manager's fields are transferred to it.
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
