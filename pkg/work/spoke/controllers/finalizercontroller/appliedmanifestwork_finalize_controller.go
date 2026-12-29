package finalizercontroller

import (
	"context"
	"fmt"
	"time"

	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"

	workv1client "open-cluster-management.io/api/client/work/clientset/versioned/typed/work/v1"
	workinformer "open-cluster-management.io/api/client/work/informers/externalversions/work/v1"
	worklister "open-cluster-management.io/api/client/work/listers/work/v1"
	workapiv1 "open-cluster-management.io/api/work/v1"
	"open-cluster-management.io/sdk-go/pkg/basecontroller/factory"
	"open-cluster-management.io/sdk-go/pkg/patcher"

	commonhelper "open-cluster-management.io/ocm/pkg/common/helpers"
	"open-cluster-management.io/ocm/pkg/common/queue"
	"open-cluster-management.io/ocm/pkg/work/helper"
	"open-cluster-management.io/ocm/pkg/work/spoke/objectreader"
)

const appliedManifestWorkFinalizer = "AppliedManifestWorkFinalizer"

// AppliedManifestWorkFinalizeController handles cleanup of appliedmanifestwork resources before deletion is allowed.
// It should handle all appliedmanifestworks belonging to this agent identified by the agentID.
type AppliedManifestWorkFinalizeController struct {
	patcher                   patcher.Patcher[*workapiv1.AppliedManifestWork, workapiv1.AppliedManifestWorkSpec, workapiv1.AppliedManifestWorkStatus]
	appliedManifestWorkLister worklister.AppliedManifestWorkLister
	spokeDynamicClient        dynamic.Interface
	objectReader              objectreader.ObjectReader
	rateLimiter               workqueue.TypedRateLimiter[string]
}

func NewAppliedManifestWorkFinalizeController(
	spokeDynamicClient dynamic.Interface,
	appliedManifestWorkClient workv1client.AppliedManifestWorkInterface,
	appliedManifestWorkInformer workinformer.AppliedManifestWorkInformer,
	objectReader objectreader.ObjectReader,
	agentID string,
) factory.Controller {

	controller := &AppliedManifestWorkFinalizeController{
		patcher: patcher.NewPatcher[
			*workapiv1.AppliedManifestWork, workapiv1.AppliedManifestWorkSpec, workapiv1.AppliedManifestWorkStatus](
			appliedManifestWorkClient),
		appliedManifestWorkLister: appliedManifestWorkInformer.Lister(),
		spokeDynamicClient:        spokeDynamicClient,
		objectReader:              objectReader,
		// After 11 retries (approximately 1 mins), the delay reaches the maximum of 60 seconds.
		rateLimiter: workqueue.NewTypedItemExponentialFailureRateLimiter[string](50*time.Millisecond, 60*time.Second),
	}

	return factory.New().
		WithFilteredEventsInformersQueueKeysFunc(queue.QueueKeyByMetaName,
			helper.AppliedManifestworkAgentIDFilter(agentID), appliedManifestWorkInformer.Informer()).
		WithSync(controller.sync).ToController(appliedManifestWorkFinalizer)
}

func (m *AppliedManifestWorkFinalizeController) sync(ctx context.Context, controllerContext factory.SyncContext, appliedManifestWorkName string) error {
	logger := klog.FromContext(ctx).WithValues("appliedManifestWorkName", appliedManifestWorkName)
	logger.V(5).Info("Reconciling AppliedManifestWork")
	ctx = klog.NewContext(ctx, logger)

	appliedManifestWork, err := m.appliedManifestWorkLister.Get(appliedManifestWorkName)
	if errors.IsNotFound(err) {
		// work not found, could have been deleted, do nothing.
		return nil
	}
	if err != nil {
		return err
	}
	return m.syncAppliedManifestWork(ctx, controllerContext, appliedManifestWork)
}

// syncAppliedManifestWork ensures that when an appliedmanifestwork has been deleted, everything it created is also deleted.
// Foreground deletion is implemented, which means all resources created will be deleted and finalized
// before removing finalizer from appliedmanifestwork
func (m *AppliedManifestWorkFinalizeController) syncAppliedManifestWork(ctx context.Context,
	controllerContext factory.SyncContext, originalManifestWork *workapiv1.AppliedManifestWork) error {
	logger := klog.FromContext(ctx)
	appliedManifestWork := originalManifestWork.DeepCopy()

	// no work to do until we're deleted
	if appliedManifestWork.DeletionTimestamp == nil || appliedManifestWork.DeletionTimestamp.IsZero() {
		return nil
	}

	// don't do work if the finalizer is not present
	if !commonhelper.HasFinalizer(appliedManifestWork.Finalizers, workapiv1.AppliedManifestWorkFinalizer) {
		return nil
	}

	owner := helper.NewAppliedManifestWorkOwner(appliedManifestWork)

	// unregister from objectReader
	objectreader.UnRegisterInformerFromAppliedManifestWork(
		ctx, m.objectReader, appliedManifestWork.Spec.ManifestWorkName, appliedManifestWork.Status.AppliedResources)

	// Work is deleting, we remove its related resources on spoke cluster
	// We still need to run delete for every resource even with ownerref on it, since ownerref does not handle cluster
	// scoped resource correctly.
	reason := fmt.Sprintf("manifestwork %s is terminating", appliedManifestWork.Spec.ManifestWorkName)
	resources := appliedManifestWork.Status.AppliedResources
	var deferred []workapiv1.AppliedManifestResourceMeta
	// Delete RBAC last, it may grant the agent access to the other resources.
	if others, rbac := splitRBACResources(resources); len(others) != 0 {
		resources, deferred = others, rbac
	}
	deleteOption, err := helper.HostingOrphanPolicy(appliedManifestWork)
	if err != nil {
		return err
	}
	resourcesPendingFinalization, errs := helper.DeleteAppliedResourcesWithHostingOwner(
		ctx, resources, reason, m.spokeDynamicClient, *owner,
		helper.ExpectedHostingOwner(appliedManifestWork.Labels), deleteOption)
	if len(errs) != 0 {
		return utilerrors.NewAggregate(errs)
	}
	resourcesPendingFinalization = append(resourcesPendingFinalization, deferred...)
	appliedManifestWork.Status.AppliedResources = resourcesPendingFinalization
	updatedAppliedManifestWork, err := m.patcher.PatchStatus(ctx, appliedManifestWork, appliedManifestWork.Status, originalManifestWork.Status)
	if err != nil {
		errs = append(errs, fmt.Errorf(
			"failed to update status of AppliedManifestWork %s: %w", originalManifestWork.Name, err))
	}

	// return quickly when there is update event or err
	if updatedAppliedManifestWork || len(errs) != 0 {
		return utilerrors.NewAggregate(errs)
	}

	// requeue the work until all applied resources are deleted and finalized if the appliedmanifestwork itself is not updated
	if len(resourcesPendingFinalization) != 0 {
		logger.V(4).Info("resources pending deletions", "numOfResources", len(resourcesPendingFinalization))
		controllerContext.Queue().AddAfter(appliedManifestWork.Name, m.rateLimiter.When(appliedManifestWork.Name))
		return nil
	}

	// reset the rate limiter for the appliedmanifestwork
	m.rateLimiter.Forget(appliedManifestWork.Name)

	if err := m.patcher.RemoveFinalizer(ctx, appliedManifestWork, workapiv1.AppliedManifestWorkFinalizer); err != nil {
		return fmt.Errorf("failed to remove finalizer from AppliedManifestWork %s: %w", appliedManifestWork.Name, err)
	}
	return nil
}

func splitRBACResources(resources []workapiv1.AppliedManifestResourceMeta) (others, rbac []workapiv1.AppliedManifestResourceMeta) {
	for _, resource := range resources {
		if resource.Group == rbacv1.GroupName {
			rbac = append(rbac, resource)
		} else {
			others = append(others, resource)
		}
	}
	return others, rbac
}
