package manifestworkreplicasetcontroller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"

	clusterlister "open-cluster-management.io/api/client/cluster/listers/cluster/v1beta1"
	workclientset "open-cluster-management.io/api/client/work/clientset/versioned"
	worklisterv1 "open-cluster-management.io/api/client/work/listers/work/v1"
	clusterv1beta1 "open-cluster-management.io/api/cluster/v1beta1"
	workv1 "open-cluster-management.io/api/work/v1"
	workapiv1alpha1 "open-cluster-management.io/api/work/v1alpha1"
	clustersdkv1alpha1 "open-cluster-management.io/sdk-go/pkg/apis/cluster/v1alpha1"
	workapplier "open-cluster-management.io/sdk-go/pkg/apis/work/v1/applier"

	"open-cluster-management.io/ocm/pkg/common/helpers"
	"open-cluster-management.io/ocm/pkg/work/helper"
)

// deployReconciler is to manage ManifestWork based on the placement.
type deployReconciler struct {
	workClient          workclientset.Interface
	workApplier         *workapplier.WorkApplier
	manifestWorkLister  worklisterv1.ManifestWorkLister
	placeDecisionLister clusterlister.PlacementDecisionLister
	placementLister     clusterlister.PlacementLister
}

func (d *deployReconciler) reconcile(
	ctx context.Context, mwrSet *workapiv1alpha1.ManifestWorkReplicaSet) (*workapiv1alpha1.ManifestWorkReplicaSet, reconcileState, error) {
	// Manifestwork create/update/delete logic.
	var errs []error
	var plcsSummary []workapiv1alpha1.PlacementSummary
	var missingPlacements []string
	minRequeue := maxRequeueTime
	count, total, succeededCount := 0, 0, 0

	// Clean up ManifestWorks from placements no longer in the spec
	currentPlacementNames := sets.New[string]()
	for _, placementRef := range mwrSet.Spec.PlacementRefs {
		currentPlacementNames.Insert(placementRef.Name)
	}

	// Get all ManifestWorks belonging to this ManifestWorkReplicaSet
	allManifestWorks, works, err := getManifestWorkInReplicaSet(mwrSet, d.manifestWorkLister)
	if err != nil {
		return mwrSet, reconcileContinue, fmt.Errorf("failed to list manifestworks: %w", err)
	}

	// Delete duplicated works, see getManifestWorkInReplicaSet
	for _, mw := range allManifestWorks.duplicates {
		klog.FromContext(ctx).Info("Deleting duplicate manifestwork",
			"manifestWorkReplicaSet", klog.KObj(mwrSet), "manifestWork", klog.KObj(mw))
		err := d.workApplier.Delete(ctx, mw.Namespace, mw.Name)
		if err != nil && !errors.IsNotFound(err) {
			errs = append(errs, fmt.Errorf("failed to delete duplicate manifestwork %s/%s: %w", mw.Namespace, mw.Name, err))
		}
	}

	// Delete ManifestWorks that belong to placements no longer in the spec. All works are checked:
	// workByCluster holds one work per cluster, which can be the one of another placement.
	for _, mw := range works {
		placementName, ok := mw.Labels[workapiv1alpha1.ManifestWorkReplicaSetPlacementNameLabelKey]
		if !ok || !currentPlacementNames.Has(placementName) {
			err := d.workApplier.Delete(ctx, mw.Namespace, mw.Name)
			if err != nil && !errors.IsNotFound(err) {
				errs = append(errs, fmt.Errorf("failed to delete manifestwork %s/%s for removed placement: %w", mw.Namespace, mw.Name, err))
			}
		}
	}

	// Identify retained works first so reference order cannot let another placement
	// create duplicate work on the same cluster.
	placements := make([]*clusterv1beta1.Placement, len(mwrSet.Spec.PlacementRefs))
	placementErrors := make([]error, len(mwrSet.Spec.PlacementRefs))
	retainedClusters := sets.New[string]()
	for i, placementRef := range mwrSet.Spec.PlacementRefs {
		placements[i], placementErrors[i] = d.placementLister.Placements(mwrSet.Namespace).Get(placementRef.Name)
		if !errors.IsNotFound(placementErrors[i]) {
			continue
		}
		missingPlacements = append(missingPlacements, placementRef.Name)
		for _, mw := range allManifestWorks.workByPlacement[placementRef.Name] {
			retainedClusters.Insert(mw.Namespace)
		}
	}

	// Getting the placements and the created ManifestWorks related to each placement
	for i, placementRef := range mwrSet.Spec.PlacementRefs {
		var existingRolloutClsStatus []clustersdkv1alpha1.ClusterRolloutStatus
		existingClusterNames := sets.New[string]()
		succeededClusterNames := sets.New[string]()
		placement, err := placements[i], placementErrors[i]

		if errors.IsNotFound(err) {
			continue
		}

		if err != nil {
			return mwrSet, reconcileContinue, fmt.Errorf("failed get placement %w", err)
		}

		manifestWorks := allManifestWorks.workByPlacement[placement.Name]
		workNamesByCluster := make(map[string]string, len(manifestWorks))
		for _, mw := range manifestWorks {
			if _, exists := workNamesByCluster[mw.Namespace]; !exists || mw.DeletionTimestamp.IsZero() {
				workNamesByCluster[mw.Namespace] = mw.Name
			}
			// Check if ManifestWorkTemplate changes, ManifestWork will need to be updated.
			newMW := &workv1.ManifestWork{}
			mw.ObjectMeta.DeepCopyInto(&newMW.ObjectMeta)
			mwrSet.Spec.ManifestWorkTemplate.DeepCopyInto(&newMW.Spec)

			// TODO: Create NeedToApply function by workApplier to check the manifestWork->spec hash value from the cache.
			if !workapplier.ManifestWorkEqual(newMW, mw) {
				continue
			}

			existingClusterNames.Insert(mw.Namespace)
			rolloutClusterStatus, err := d.clusterRolloutStatusFunc(mw.Namespace, *mw)

			if err != nil {
				errs = append(errs, err)
				continue
			}
			existingRolloutClsStatus = append(existingRolloutClsStatus, rolloutClusterStatus)

			// Only count clusters that are done progressing (Succeeded status)
			if rolloutClusterStatus.Status == clustersdkv1alpha1.Succeeded {
				succeededClusterNames.Insert(mw.Namespace)
			}
		}

		placeTracker := helper.GetPlacementTracker(d.placeDecisionLister, placement, existingClusterNames)
		rolloutHandler, err := clustersdkv1alpha1.NewRolloutHandler(placeTracker, d.clusterRolloutStatusFunc)
		if err != nil {
			apimeta.SetStatusCondition(&mwrSet.Status.Conditions, getPlacementDecisionVerified(mwrSet.Generation, workapiv1alpha1.ReasonNotAsExpected, ""))

			return mwrSet, reconcileContinue, utilerrors.NewAggregate(errs)
		}

		err = placeTracker.Refresh()
		if err != nil {
			errs = append(errs, err)
			continue
		}

		// Preserve retained-only works without letting overlaps consume rollout slots.
		if retainedClusters.Len() > 0 {
			selectedClusters := placeTracker.ExistingClusterGroupsBesides().GetClusters()
			for clusterName := range selectedClusters.Intersection(retainedClusters) {
				if _, ok := workNamesByCluster[clusterName]; ok {
					continue
				}
				existingRolloutClsStatus = append(existingRolloutClsStatus, clustersdkv1alpha1.ClusterRolloutStatus{
					ClusterName: clusterName,
					Status:      clustersdkv1alpha1.Skip,
				})
			}
		}

		_, rolloutResult, err := rolloutHandler.GetRolloutCluster(placementRef.RolloutStrategy, existingRolloutClsStatus)

		if err != nil {
			errs = append(errs, err)
			apimeta.SetStatusCondition(&mwrSet.Status.Conditions, getPlacementDecisionVerified(mwrSet.Generation, workapiv1alpha1.ReasonNotAsExpected, ""))

			continue
		}

		if rolloutResult.RecheckAfter != nil && *rolloutResult.RecheckAfter < minRequeue {
			minRequeue = *rolloutResult.RecheckAfter
		}

		// Create or update ManifestWorks
		for _, rolloutStatus := range rolloutResult.ClustersToRollout {
			if rolloutStatus.Status == clustersdkv1alpha1.ToApply {
				workName := workNamesByCluster[rolloutStatus.ClusterName]
				if workName == "" {
					// The lister may not have the work created by a previous sync yet, and a create
					// with generateName would add a duplicate, so check the API server first.
					workName, err = d.workNameInCluster(ctx, mwrSet, rolloutStatus.ClusterName, placementRef.Name)
					if err != nil {
						errs = append(errs, err)
						continue
					}
				}
				mw := buildManifestWork(mwrSet, workName, rolloutStatus.ClusterName, placementRef.Name)
				_, err = d.workApplier.Apply(ctx, mw)
				if err != nil {
					errs = append(errs, err)
					continue
				}
				existingClusterNames.Insert(rolloutStatus.ClusterName)
			}
		}

		for _, cls := range rolloutResult.ClustersRemoved {
			// Delete manifestWork for removed clusters
			clusterWorks := allManifestWorks.workByPlacement[placementRef.Name]
			for _, mw := range clusterWorks {
				if mw.Namespace != cls.ClusterName {
					continue
				}
				err := d.workApplier.Delete(ctx, mw.Namespace, mw.Name)
				if err != nil && !errors.IsNotFound(err) {
					errs = append(errs, err)
				} else {
					existingClusterNames.Delete(cls.ClusterName)
				}
			}
		}

		total += int(placement.Status.NumberOfSelectedClusters)
		plcSummary := workapiv1alpha1.PlacementSummary{
			Name: placementRef.Name,
			AvailableDecisionGroups: getAvailableDecisionGroupProgressMessage(len(placement.Status.DecisionGroups),
				len(existingClusterNames), placement.Status.NumberOfSelectedClusters),
		}
		mwrSetSummary := workapiv1alpha1.ManifestWorkReplicaSetSummary{
			Total: len(existingClusterNames),
		}
		plcSummary.Summary = mwrSetSummary
		plcsSummary = append(plcsSummary, plcSummary)

		count += len(existingClusterNames)
		succeededCount += len(succeededClusterNames)
	}
	// Set the placements summary
	mwrSet.Status.PlacementsSummary = plcsSummary

	// Set the Summary
	if mwrSet.Status.Summary == (workapiv1alpha1.ManifestWorkReplicaSetSummary{}) {
		mwrSet.Status.Summary = workapiv1alpha1.ManifestWorkReplicaSetSummary{}
	}

	mwrSet.Status.Summary.Total = count
	if count == 0 {
		mwrSet.Status.Summary.Applied = 0
		mwrSet.Status.Summary.Available = 0
		mwrSet.Status.Summary.Degraded = 0
		mwrSet.Status.Summary.Progressing = 0
	}
	missingMessage := ""
	if len(missingPlacements) > 0 {
		missingMessage = fmt.Sprintf("placements not found in namespace %s: %s", mwrSet.Namespace, strings.Join(missingPlacements, ", "))
		// Bound the missing names as well as apply errors to keep condition messages within API limits.
		suffix := fmt.Sprintf("... (truncated; %d placements missing)", len(missingPlacements))
		missingMessage = truncateConditionMessage(missingMessage, suffix)
	}
	switch {
	case missingMessage != "":
		message := missingMessage
		if len(errs) > 0 {
			message += "; " + aggregatedErrorMessage(errs)
			suffix := fmt.Sprintf("... (truncated; %d placements missing; %d errors total)", len(missingPlacements), len(errs))
			message = truncateConditionMessage(message, suffix)
		}
		apimeta.SetStatusCondition(&mwrSet.Status.Conditions,
			getPlacementDecisionVerified(mwrSet.Generation, workapiv1alpha1.ReasonPlacementDecisionNotFound, message))
	case len(errs) > 0:
		// Check errors first: an apply or rollout failure on some clusters must be reported even
		// when others succeeded (count > 0), and when every apply failed (count == 0) it must not
		// be reported as a misleading PlacementDecisionEmpty.
		apimeta.SetStatusCondition(&mwrSet.Status.Conditions,
			getPlacementDecisionVerified(mwrSet.Generation, workapiv1alpha1.ReasonNotAsExpected, aggregatedErrorMessage(errs)))
	case count > 0:
		apimeta.SetStatusCondition(&mwrSet.Status.Conditions, getPlacementDecisionVerified(mwrSet.Generation, workapiv1alpha1.ReasonAsExpected, ""))
	default:
		apimeta.SetStatusCondition(&mwrSet.Status.Conditions, getPlacementDecisionVerified(mwrSet.Generation, workapiv1alpha1.ReasonPlacementDecisionEmpty, ""))
	}

	if missingMessage != "" {
		apimeta.SetStatusCondition(&mwrSet.Status.Conditions, getPlacementRollOut(mwrSet.Generation, workapiv1alpha1.ReasonProgressing, missingMessage))
	} else if total == succeededCount {
		apimeta.SetStatusCondition(&mwrSet.Status.Conditions, getPlacementRollOut(mwrSet.Generation, workapiv1alpha1.ReasonComplete, ""))
	} else {
		apimeta.SetStatusCondition(&mwrSet.Status.Conditions, getPlacementRollOut(mwrSet.Generation, workapiv1alpha1.ReasonProgressing, ""))
	}

	if len(errs) > 0 {
		return mwrSet, reconcileContinue, utilerrors.NewAggregate(errs)
	}

	if minRequeue < maxRequeueTime {
		return mwrSet, reconcileContinue, helpers.NewRequeueError("Rollout requeue", minRequeue)
	}

	return mwrSet, reconcileContinue, nil
}

// workNameInCluster lists the works of mwrSet and placementName in the cluster namespace from the
// API server, and returns the name of the oldest one not being deleted, or "" if there is none.
func (d *deployReconciler) workNameInCluster(ctx context.Context, mwrSet *workapiv1alpha1.ManifestWorkReplicaSet,
	clusterName, placementName string) (string, error) {
	selector := labels.SelectorFromSet(labels.Set{
		helper.ManifestWorkReplicaSetOwnerKeyHashLabelKey:           ownerKeyHash(mwrSet.Namespace, mwrSet.Name),
		workapiv1alpha1.ManifestWorkReplicaSetPlacementNameLabelKey: placementName,
	})
	works, err := d.workClient.WorkV1().ManifestWorks(clusterName).List(ctx, metav1.ListOptions{LabelSelector: selector.String()})
	if err != nil {
		return "", fmt.Errorf("failed to list manifestworks in %s: %w", clusterName, err)
	}
	var current []*workv1.ManifestWork
	for i := range works.Items {
		if works.Items[i].DeletionTimestamp.IsZero() {
			current = append(current, &works.Items[i])
		}
	}
	if len(current) == 0 {
		return "", nil
	}
	return slices.MinFunc(current, compareWorksByAge).Name, nil
}

func (d *deployReconciler) clusterRolloutStatusFunc(clusterName string, manifestWork workv1.ManifestWork) (clustersdkv1alpha1.ClusterRolloutStatus, error) {
	// Initialize default status as ToApply, LastTransitionTime is not needed for ToApply status.
	clsRolloutStatus := clustersdkv1alpha1.ClusterRolloutStatus{
		ClusterName: clusterName,
		Status:      clustersdkv1alpha1.ToApply,
	}

	// Get all relevant conditions
	progressingCond := apimeta.FindStatusCondition(manifestWork.Status.Conditions, workv1.WorkProgressing)
	degradedCond := apimeta.FindStatusCondition(manifestWork.Status.Conditions, workv1.WorkDegraded)
	appliedCond := apimeta.FindStatusCondition(manifestWork.Status.Conditions, workv1.WorkApplied)
	availableCond := apimeta.FindStatusCondition(manifestWork.Status.Conditions, workv1.WorkAvailable)

	// A work that observed the current spec and could not apply it has failed, it is not
	// still pending. Reporting ToApply here hides it from maxFailures and makes the rollout
	// wait for progressDeadline instead.
	if appliedCond != nil && appliedCond.ObservedGeneration == manifestWork.Generation &&
		appliedCond.Status == metav1.ConditionFalse {
		clsRolloutStatus.Status = clustersdkv1alpha1.Failed
		clsRolloutStatus.LastTransitionTime = &appliedCond.LastTransitionTime

		return clsRolloutStatus, nil
	}

	// Check if the work should be in ToApply status
	if shouldReturnToApply(manifestWork.Generation, appliedCond, progressingCond, degradedCond) {
		return clsRolloutStatus, nil
	}

	// The agent has observed the latest spec, so resolve the rollout status:
	// - Degraded=True                      → Failed
	// - Progressing=True or Unknown        → Progressing
	// - Progressing False or absent,
	//   and Available=True                 → Succeeded
	// - anything else                      → Progressing (conservative fallback)
	//
	// Progressing is optional. An agent that has finished reconciling a ManifestWork reports
	// Applied and Available only, so its absence means the work has settled rather than that
	// it is still pending.
	//
	// Succeeded requires Available: a work whose resources are applied but not yet available
	// is not done, and advancing on Applied alone moves the rollout to the next cluster too
	// early.
	//
	// LastTransitionTime is used by rollout strategies to calculate:
	// - Timeout for Progressing and Failed statuses
	// - Minimum success time (soak time) for Succeeded status
	// The fallback Progressing status uses the latest of Applied, Progressing, Available and
	// Degraded, so the condition that changed status most recently starts the progress
	// deadline. Using the Progressing timestamp alone would time out a cluster at once when
	// Available turns False long after Progressing settled.
	//
	// Soak time starts when the last condition that Succeeded depends on reached its
	// current state, so a period when the work was unavailable or degraded does not count.
	//
	// Known limitation: the agent sets conditions with meta.SetStatusCondition, which keeps
	// LastTransitionTime while the status stays the same across generations. After a spec
	// update where no condition changes status, every timestamp here still belongs to the
	// earlier generation. The progress deadline and soak time are then measured from that
	// earlier time: the cluster can briefly time out before Available observes the new
	// generation, and soak time for the update may already have passed. The work status
	// has no per-generation timestamp to use instead.
	latestTime := latestTransitionTime(appliedCond, progressingCond, availableCond, degradedCond)

	switch {
	case degradedCond != nil && degradedCond.Status == metav1.ConditionTrue:
		clsRolloutStatus.Status = clustersdkv1alpha1.Failed
		clsRolloutStatus.LastTransitionTime = &degradedCond.LastTransitionTime

	// Progressing=Unknown is not settled either: condition rules aggregate to Unknown when a
	// resource's state cannot be read, even while Available is True.
	case progressingCond != nil && progressingCond.Status != metav1.ConditionFalse:
		clsRolloutStatus.Status = clustersdkv1alpha1.Progressing
		clsRolloutStatus.LastTransitionTime = &progressingCond.LastTransitionTime

	case isConditionReady(availableCond, manifestWork.Generation, true):
		clsRolloutStatus.Status = clustersdkv1alpha1.Succeeded
		clsRolloutStatus.LastTransitionTime = latestTime

	default:
		// Either the agent reported an unknown state, or the work applied but its resources
		// are not available yet. Both mean the rollout should not advance past this cluster.
		clsRolloutStatus.Status = clustersdkv1alpha1.Progressing
		clsRolloutStatus.LastTransitionTime = latestTime
	}

	return clsRolloutStatus, nil
}

// shouldReturnToApply determines if the ManifestWork should be in ToApply status
// based on the state of its conditions.
//
// Returns true if:
// - The Applied condition is not ready (missing, hasn't observed latest spec, or not True)
// - The Progressing condition is not ready (missing or hasn't observed latest spec)
// - The Degraded condition exists but hasn't observed the latest spec
//
// IMPORTANT: Applied condition is checked FIRST to ensure the work has been properly applied
// by the spoke agent before checking other agent-side conditions (Progressing/Degraded).
// This prevents using stale timestamps from previous generations when conditions update
// their ObservedGeneration without changing Status.
func shouldReturnToApply(generation int64, appliedCond, progressingCond, degradedCond *metav1.Condition) bool {
	// Check Applied condition first - work must be applied by spoke agent
	if !isConditionReady(appliedCond, generation, true) {
		return true
	}

	// Check Progressing condition if it exists - it must have observed the latest spec.
	// Progressing is optional: an agent that has finished reconciling a ManifestWork reports
	// only Applied and Available, so its absence means the rollout is complete rather than
	// incomplete. Requiring it here would keep such works in ToApply forever.
	if progressingCond != nil && progressingCond.ObservedGeneration != generation {
		return true
	}

	// Check Degraded condition if it exists - it must have observed the latest spec
	// Degraded is optional, but if it exists, we wait for it to catch up to avoid
	// using stale status information
	if degradedCond != nil && degradedCond.ObservedGeneration != generation {
		return true
	}

	return false
}

// latestTransitionTime returns the most recent LastTransitionTime among the given
// conditions, skipping nil ones. It returns nil if every condition is nil.
func latestTransitionTime(conds ...*metav1.Condition) *metav1.Time {
	var latest *metav1.Time
	for _, cond := range conds {
		if cond != nil && (latest == nil || latest.Before(&cond.LastTransitionTime)) {
			latest = &cond.LastTransitionTime
		}
	}
	return latest
}

// isConditionReady checks if a condition is ready for rollout status evaluation.
// A condition is ready if:
// - It exists (not nil)
// - It has observed the latest generation
// - If requireTrue is set, it must also have Status=True
func isConditionReady(cond *metav1.Condition, generation int64, requireTrue bool) bool {
	if cond == nil {
		return false
	}

	if cond.ObservedGeneration != generation {
		return false
	}

	if requireTrue && cond.Status != metav1.ConditionTrue {
		return false
	}

	return true
}

// getManifestworkApplied return only True status if there all clusters have manifests applied as expected
func getManifestworkApplied(generation int64, reason string, message string) metav1.Condition {
	if reason == workapiv1alpha1.ReasonAsExpected {
		return getCondition(workapiv1alpha1.ManifestWorkReplicaSetConditionManifestworkApplied, reason, message, metav1.ConditionTrue, generation)
	}

	return getCondition(workapiv1alpha1.ManifestWorkReplicaSetConditionManifestworkApplied, reason, message, metav1.ConditionFalse, generation)

}

// getPlacementDecisionVerified return only True status if there are clusters selected
func getPlacementDecisionVerified(generation int64, reason string, message string) metav1.Condition {
	if reason == workapiv1alpha1.ReasonAsExpected {
		return getCondition(workapiv1alpha1.ManifestWorkReplicaSetConditionPlacementVerified, reason, message, metav1.ConditionTrue, generation)
	}

	return getCondition(workapiv1alpha1.ManifestWorkReplicaSetConditionPlacementVerified, reason, message, metav1.ConditionFalse, generation)
}

// getPlacementRollOut return only True status if all the clusters selected by the placement have succeeded
func getPlacementRollOut(generation int64, reason string, message string) metav1.Condition {
	if reason == workapiv1alpha1.ReasonComplete {
		return getCondition(workapiv1alpha1.ManifestWorkReplicaSetConditionPlacementRolledOut, reason, message, metav1.ConditionTrue, generation)
	}

	return getCondition(workapiv1alpha1.ManifestWorkReplicaSetConditionPlacementRolledOut, reason, message, metav1.ConditionFalse, generation)
}

// maxAggregatedErrorMessageLen caps how much of the aggregated apply/rollout error text is
// copied into a status condition message, so one reconcile touching many clusters can't blow
// up the ManifestWorkReplicaSet's status with an unbounded amount of text.
const maxAggregatedErrorMessageLen = 2048

// aggregatedErrorMessage joins errs the same way utilerrors.NewAggregate does, but truncates
// the result so a failure affecting many clusters at once still produces a readable condition
// message instead of one arbitrarily long string.
func aggregatedErrorMessage(errs []error) string {
	if len(errs) == 0 {
		return ""
	}
	msg := utilerrors.NewAggregate(errs).Error()
	suffix := fmt.Sprintf("... (truncated; %d errors total)", len(errs))
	return truncateConditionMessage(msg, suffix)
}

// truncateConditionMessage avoids splitting UTF-8 characters that JSON encoding would replace.
func truncateConditionMessage(message, suffix string) string {
	if len(message) <= maxAggregatedErrorMessageLen {
		return message
	}
	cut := maxAggregatedErrorMessageLen - len(suffix)
	for cut > 0 && !utf8.RuneStart(message[cut]) {
		cut--
	}
	return message[:cut] + suffix
}

func getCondition(conditionType string, reason string, message string, status metav1.ConditionStatus, generation int64) metav1.Condition {
	return metav1.Condition{
		Type:               conditionType,
		Reason:             reason,
		Message:            message,
		Status:             status,
		ObservedGeneration: generation,
		LastTransitionTime: metav1.Now(),
	}
}

func buildManifestWork(
	mwrSet *workapiv1alpha1.ManifestWorkReplicaSet,
	name string,
	clusterNS string,
	placementRefName string,
) *workv1.ManifestWork {
	// Merge mwrSet.Labels with the required labels
	mergedLabels := make(map[string]string)
	for k, v := range mwrSet.Labels {
		mergedLabels[k] = v
	}

	mergedLabels[helper.ManifestWorkReplicaSetOwnerKeyHashLabelKey] = ownerKeyHash(mwrSet.Namespace, mwrSet.Name)
	mergedLabels[workapiv1alpha1.ManifestWorkReplicaSetPlacementNameLabelKey] = placementRefName

	// Deprecated: still set the old label when the value fits the 63-char limit,
	// for backward compatibility with older controllers that select by this label.
	oldValue := manifestWorkReplicaSetKey(mwrSet)
	if len(oldValue) <= helper.LabelValueMaxLength {
		mergedLabels[workapiv1alpha1.ManifestWorkReplicaSetControllerNameLabelKey] = oldValue
	} else {
		// Strip the deprecated label even if it was copied from user-supplied
		// MWRS labels, to prevent a short-name MWRS from claiming ownership
		// of these ManifestWorks through the deprecated-label fallback.
		delete(mergedLabels, workapiv1alpha1.ManifestWorkReplicaSetControllerNameLabelKey)
	}

	annotations := map[string]string{
		helper.ManifestWorkReplicaSetOwnerAnnotationKey: manifestWorkReplicaSetOwnerValue(mwrSet),
	}

	mw := &workv1.ManifestWork{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:   clusterNS,
			Labels:      mergedLabels,
			Annotations: annotations,
		},
		Spec: mwrSet.Spec.ManifestWorkTemplate,
	}

	if name != "" {
		mw.Name = name
		return mw
	}
	mw.GenerateName = mwrSet.Name
	return mw
}

func getAvailableDecisionGroupProgressMessage(groupNum int, existingClsCount int, totalCls int32) string {
	return fmt.Sprintf("%d (%d / %d clusters applied)", groupNum, existingClsCount, totalCls)
}
