package apply

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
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
	// Quoting can make a value longer, so the quoted value is cut. An annotation can be longer than a condition message.
	quote := func(value string) string { return helper.Truncate(strconv.Quote(value), 1024) }
	observed := "<none>"
	if e.Observed != "" {
		observed = quote(e.Observed)
	}
	return fmt.Sprintf("expected owner %s in annotation %s, live resource is owned by %s",
		quote(e.Expected), quote(e.AnnotationKey), observed)
}

// CheckExpectedOwner returns an ExpectedOwnerConflictError if the live object doesn't have the expected owner annotation.
func CheckExpectedOwner(live metav1.Object, expected workapiv1.ExpectedOwner) error {
	if observed := live.GetAnnotations()[expected.AnnotationKey]; observed != expected.Value {
		return &ExpectedOwnerConflictError{AnnotationKey: expected.AnnotationKey, Expected: expected.Value, Observed: observed}
	}
	return nil
}

// ExpectedOwnerRecord is what the Work tracks for one resource: a UID, and the owner it was verified for.
type ExpectedOwnerRecord interface {
	// Tracked returns the tracked UID, empty if there is none, and whether an owner was verified for it.
	Tracked() (uid types.UID, verified bool)
	// Acquire tracks a resource after its owner was verified.
	Acquire(uid types.UID)
	// SaveAdoption tracks a resource and persists that before the resource is adopted.
	SaveAdoption(ctx context.Context, uid types.UID) error
	// UndoAdoption persists what was tracked before SaveAdoption.
	UndoAdoption(ctx context.Context) error
}

// ExpectedOwnerApply applies a manifest that declares an expectedOwner. It creates an absent resource,
// applies an owned one with forced server-side apply, and leaves a resource of another owner unchanged.
// Every write to an existing object is bound to the UID and resourceVersion of the object it checked.
type ExpectedOwnerApply struct {
	client   dynamic.Interface
	expected workapiv1.ExpectedOwner
	record   ExpectedOwnerRecord
}

func NewExpectedOwnerApply(client dynamic.Interface, expected workapiv1.ExpectedOwner, record ExpectedOwnerRecord) *ExpectedOwnerApply {
	return &ExpectedOwnerApply{client: client, expected: expected, record: record}
}

// CheckLive checks the owner of the live object without writing to it, and tracks an object that this Work applied.
// An absent object has no owner to conflict with.
func (a *ExpectedOwnerApply) CheckLive(ctx context.Context, gvr schema.GroupVersionResource, namespace, name string,
	owner metav1.OwnerReference) error {
	live, err := a.client.Resource(gvr).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	a.acquireApplied(live, owner)
	return CheckExpectedOwner(live, a.expected)
}

// acquireApplied tracks a live object that an earlier attempt of this Work applied but could not record, for example
// because the response of the create was lost. The owner annotation alone doesn't show who applied it.
func (a *ExpectedOwnerApply) acquireApplied(live *unstructured.Unstructured, owner metav1.OwnerReference) {
	uid, _ := a.record.Tracked()
	if CheckExpectedOwner(live, a.expected) == nil && (uid == live.GetUID() || hasWorkReference(live, owner)) {
		a.record.Acquire(live.GetUID())
	}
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

	// A create records its fields under operation Update. Use a manager unique to the owner and the SSA manager, so
	// they only move to the SSA manager they were created for. Works with other SSA managers can share the resource.
	createManager := "work-agent-create-" + helper.ExpectedOwnerHash(a.expected, fieldManager)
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
			if !isRejected(err) {
				// The create can be stored although it failed. Look once, because this manifest may not be retried.
				if live, getErr := resource.Get(ctx, obj.GetName(), metav1.GetOptions{}); getErr == nil {
					a.acquireApplied(live, owner)
				}
			}
			// Return a nil interface, not a nil *Unstructured: callers check the result against nil.
			return nil, err
		}
		if err := CheckExpectedOwner(created, a.expected); err != nil {
			return nil, err
		}
		a.record.Acquire(created.GetUID())
		if err := checkWorkReference(created, owner); err != nil {
			return nil, err
		}
		return created, nil
	case err != nil:
		return nil, err
	}

	// Before prepare, because that can fail on every attempt.
	a.acquireApplied(live, owner)
	prepared, err := a.prepare(ctx, gvr, resource, live, owner, createManager, fieldManager)
	if err != nil {
		return nil, err
	}
	// Tracked before the spec is applied, so the resource can be cleaned up if the API server rejects the spec.
	a.record.Acquire(prepared.GetUID())
	obj.SetUID(prepared.GetUID())
	obj.SetResourceVersion(prepared.GetResourceVersion())
	applied, err := resource.Apply(ctx, obj.GetName(), obj, metav1.ApplyOptions{FieldManager: fieldManager, Force: true})
	if err != nil {
		return nil, err
	}
	if err := a.verify(applied, owner); err != nil {
		return nil, err
	}
	return applied, nil
}

// prepare checks the live owner and adopts an eligible Namespace. Then, in one patch bound to the UID and
// resourceVersion of the owned object, it sets the Work owner reference and moves the create manager's fields
// to the SSA manager. The owner reference is set before the spec is applied, so a spec the API server rejects
// does not prevent cleanup.
func (a *ExpectedOwnerApply) prepare(ctx context.Context, gvr schema.GroupVersionResource, resource dynamic.ResourceInterface,
	live *unstructured.Unstructured, owner metav1.OwnerReference, createManager, fieldManager string) (*unstructured.Unstructured, error) {
	if conflict := CheckExpectedOwner(live, a.expected); conflict != nil {
		if !a.canAdopt(gvr, live, owner) {
			return nil, conflict
		}
		var err error
		if live, err = a.adopt(ctx, resource, live); err != nil {
			return nil, err
		}
	}

	patch := &unstructured.Unstructured{}
	modified := false
	refs := live.GetOwnerReferences()
	resourcemerge.MergeOwnerRefs(&modified, &refs, []metav1.OwnerReference{owner})
	if modified {
		patch.SetOwnerReferences(refs)
	}

	fields := live.GetManagedFields()
	if slices.ContainsFunc(fields, func(entry metav1.ManagedFieldsEntry) bool {
		return entry.Manager == createManager && entry.Operation == metav1.ManagedFieldsOperationUpdate && entry.Subresource == ""
	}) {
		if err := excludeWorkReferencesFromCreateFields(fields, createManager, live.GetOwnerReferences()); err != nil {
			return nil, err
		}
		patch.SetManagedFields(fields)
		if err := csaupgrade.UpgradeManagedFields(patch, sets.New(createManager), fieldManager); err != nil {
			return nil, err
		}
	}
	if len(patch.Object) == 0 {
		return live, nil
	}
	updated, err := patchLive(ctx, resource, live, patch)
	if err != nil {
		return nil, err
	}
	return updated, a.verify(updated, owner)
}

// patchLive sends a merge patch that the API server rejects if live was changed or replaced.
func patchLive(ctx context.Context, resource dynamic.ResourceInterface, live, patch *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	patch.SetUID(live.GetUID())
	patch.SetResourceVersion(live.GetResourceVersion())
	data, err := json.Marshal(patch)
	if err != nil {
		return nil, err
	}
	return resource.Patch(ctx, live.GetName(), types.MergePatchType, data, metav1.PatchOptions{})
}

// adopt sets only the owner annotation. The Work owner reference must wait until the annotation is verified:
// if admission removed the annotation, deleting the Work would garbage collect a Namespace it never acquired.
//
// The adoption is saved first, so it is not repeated if a later save fails or the agent restarts. It is undone
// only if the patch was definitely not stored. The accepted cost: if the agent stops between the save and the
// patch, the undo keeps failing, or the outcome stays unknown, the Namespace can be reported as a conflict until
// its owner annotation is set, because the agent can't tell that apart from an adopted Namespace whose annotation
// was removed.
func (a *ExpectedOwnerApply) adopt(ctx context.Context, resource dynamic.ResourceInterface,
	live *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	if err := a.record.SaveAdoption(ctx, live.GetUID()); err != nil {
		return nil, err
	}
	patch := &unstructured.Unstructured{}
	patch.SetAnnotations(map[string]string{a.expected.AnnotationKey: a.expected.Value})
	adopted, err := patchLive(ctx, resource, live, patch)
	if err == nil {
		err = CheckExpectedOwner(adopted, a.expected)
	} else if !isRejected(err) && (!isServerFailure(err) || !isUnchanged(ctx, resource, live)) {
		return nil, err
	}
	if err != nil {
		if undoErr := a.record.UndoAdoption(ctx); undoErr != nil {
			return nil, fmt.Errorf("%w, after the adoption failed: %v", undoErr, err)
		}
		return nil, err
	}
	return adopted, nil
}

// isRejected reports whether the API server definitely did not store a write.
func isRejected(err error) bool {
	var status apierrors.APIStatus
	if !errors.As(err, &status) {
		return false
	}
	code := status.Status().Code
	return code >= http.StatusBadRequest && code < http.StatusInternalServerError && code != http.StatusRequestTimeout
}

// isServerFailure reports whether the API server itself ended a write with an error, for example because it can't
// reach an admission webhook. The write is then stored or not, but no longer in flight. That is not known after a
// timeout, a network error, an answer of a proxy or an error without a reason, such as an etcd timeout.
func isServerFailure(err error) bool {
	reason := apierrors.ReasonForError(err)
	return (reason == metav1.StatusReasonInternalError || reason == metav1.StatusReasonServiceUnavailable) &&
		!apierrors.IsUnexpectedServerError(err)
}

// isUnchanged reads the object again and reports whether nothing was written since live was read.
func isUnchanged(ctx context.Context, resource dynamic.ResourceInterface, live *unstructured.Unstructured) bool {
	current, err := resource.Get(ctx, live.GetName(), metav1.GetOptions{})
	return err == nil && current.GetUID() == live.GetUID() && current.GetResourceVersion() == live.GetResourceVersion()
}

// canAdopt reports whether a live resource without the expected owner may be adopted: only an unannotated core
// Namespace, only with the AdoptIfUnannotated policy, and only once per UID.
func (a *ExpectedOwnerApply) canAdopt(gvr schema.GroupVersionResource, live *unstructured.Unstructured, owner metav1.OwnerReference) bool {
	if _, annotated := live.GetAnnotations()[a.expected.AnnotationKey]; annotated ||
		a.expected.AdoptionPolicy != workapiv1.ExpectedOwnerAdoptionPolicyAdoptIfUnannotated ||
		gvr.Group != "" || gvr.Resource != "namespaces" {
		return false
	}
	uid, verified := a.record.Tracked()
	if uid != live.GetUID() {
		return true
	}
	// A ReadOnly manifest is tracked without an owner while the feature gate is off. Such a UID counts as
	// applied by this Work only if the Work also set its owner reference.
	return !verified && !hasWorkReference(live, owner)
}

// verify checks the result of a write. Mutating admission can change the owner annotation or the owner references.
func (a *ExpectedOwnerApply) verify(written *unstructured.Unstructured, owner metav1.OwnerReference) error {
	if err := CheckExpectedOwner(written, a.expected); err != nil {
		return err
	}
	return checkWorkReference(written, owner)
}

// checkWorkReference checks that the owner reference of this Work follows its deletion policy. The UID of
// owner has a "-" suffix when the policy orphans the resource.
func checkWorkReference(written *unstructured.Unstructured, owner metav1.OwnerReference) error {
	want := !strings.HasSuffix(string(owner.UID), "-")
	if got := hasWorkReference(written, owner); got != want {
		return fmt.Errorf("the owner reference to AppliedManifestWork %q was changed during the write: present is %t, want %t",
			owner.Name, got, want)
	}
	return nil
}

func hasWorkReference(live *unstructured.Unstructured, owner metav1.OwnerReference) bool {
	workUID := types.UID(strings.TrimSuffix(string(owner.UID), "-"))
	return slices.ContainsFunc(live.GetOwnerReferences(), func(ref metav1.OwnerReference) bool { return ref.UID == workUID })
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
