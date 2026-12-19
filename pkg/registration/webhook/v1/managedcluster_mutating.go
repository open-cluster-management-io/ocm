package v1

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	clusterv1 "open-cluster-management.io/api/cluster/v1"
	clusterv1beta2 "open-cluster-management.io/api/cluster/v1beta2"
	ocmfeature "open-cluster-management.io/api/feature"

	"open-cluster-management.io/ocm/pkg/features"
	"open-cluster-management.io/ocm/pkg/registration/helpers"
	"open-cluster-management.io/ocm/pkg/registration/hub/spiffe"
)

var (
	nowFunc                                                              = time.Now
	defaultClusterSetName                                                = "default"
	_                     admission.Defaulter[*clusterv1.ManagedCluster] = &ManagedClusterWebhook{}
)

func (r *ManagedClusterWebhook) Default(ctx context.Context, managedCluster *clusterv1.ManagedCluster) error {
	req, err := admission.RequestFromContext(ctx)
	if err != nil {
		return apierrors.NewBadRequest(err.Error())
	}

	var oldManagedCluster *clusterv1.ManagedCluster
	if len(req.OldObject.Raw) > 0 {
		cluster := &clusterv1.ManagedCluster{}
		if err := json.Unmarshal(req.OldObject.Raw, cluster); err != nil {
			return apierrors.NewBadRequest(err.Error())
		}
		oldManagedCluster = cluster
	}

	// Generate taints
	err = r.processTaints(managedCluster, oldManagedCluster)
	if err != nil {
		return err
	}

	addSPIFFERevocationFinalizer(managedCluster, oldManagedCluster)

	// Set default clusterset label if:
	// 1. the managedCluster is not being deleted
	// 2. the DefaultClusterSet feature is enabled
	// 3. the managedCluster has no ManagedClusterSet label
	// 4. the user is authorized to add ManagedClusters to default ManagedClusterSet
	if managedCluster.DeletionTimestamp.IsZero() &&
		features.HubMutableFeatureGate.Enabled(ocmfeature.DefaultClusterSet) &&
		managedCluster.Labels[clusterv1beta2.ClusterSetLabel] == "" {
		err := r.allowUpdateClusterSet(ctx, req.UserInfo, defaultClusterSetName)
		if err != nil {
			klog.FromContext(ctx).Info("skipping default clusterset label update", "error", err)
		} else {
			r.addDefaultClusterSetLabel(managedCluster)
		}
	}
	return nil
}

// addSPIFFERevocationFinalizer adds the spiffe-revocation finalizer in the write that pins a
// cluster to a trust domain, as the gRPC server does for the clusters its agents create. So a
// cluster an admin pins and deletes a moment later, or while the registration controller is
// down, still leaves a deletion record. The finalizer follows the SPIFFERegistration feature
// gate, and stays when the pin is removed later: an update of a cluster that isn't being deleted
// can't drop it. Only the registration controller removes it, once the cluster is being deleted
// and its record is written, or when the gate is turned off.
func addSPIFFERevocationFinalizer(cluster, old *clusterv1.ManagedCluster) {
	if !features.HubMutableFeatureGate.Enabled(ocmfeature.SPIFFERegistration) || !cluster.DeletionTimestamp.IsZero() {
		return
	}
	_, pinned := cluster.Annotations[clusterv1.SPIFFETrustDomainAnnotationKey]
	wasPinned, hadFinalizer := false, false
	if old != nil {
		_, wasPinned = old.Annotations[clusterv1.SPIFFETrustDomainAnnotationKey]
		hadFinalizer = slices.Contains(old.Finalizers, spiffe.RevocationFinalizer)
	}
	if !hadFinalizer && (!pinned || wasPinned) {
		return
	}
	if !slices.Contains(cluster.Finalizers, spiffe.RevocationFinalizer) {
		cluster.Finalizers = append(cluster.Finalizers, spiffe.RevocationFinalizer)
	}
}

// processTaints set cluster taints
func (r *ManagedClusterWebhook) processTaints(managedCluster, oldManagedCluster *clusterv1.ManagedCluster) error {
	if len(managedCluster.Spec.Taints) == 0 {
		return nil
	}
	now := metav1.NewTime(nowFunc())
	var invalidTaints []string
	for index, taint := range managedCluster.Spec.Taints {
		originalTaint := helpers.FindTaintByKey(oldManagedCluster, taint.Key)
		switch {
		case oldManagedCluster == nil:
			// handle CREATE operation.
			// The request will not be denied if it has taints with timeAdded specified,
			// while the specified values will be ignored.
			managedCluster.Spec.Taints[index].TimeAdded = now
		case originalTaint == nil:
			// handle UPDATE operation.
			// new taint
			// The request will be denied if it has any taint with timeAdded specified.
			if !taint.TimeAdded.IsZero() {
				invalidTaints = append(invalidTaints, taint.Key)
				continue
			}
			managedCluster.Spec.Taints[index].TimeAdded = now
		case originalTaint.Value == taint.Value && originalTaint.Effect == taint.Effect:
			// handle UPDATE operation.
			// no change
			// The request will be denied if it has any taint with different timeAdded specified.
			timeAdded := taint.TimeAdded
			if !originalTaint.TimeAdded.Equal(&timeAdded) {
				invalidTaints = append(invalidTaints, taint.Key)
			}
		default:
			// handle UPDATE operation.
			// taint's value/effect has changed
			// The request will be denied if it has any taint with timeAdded specified.
			if !taint.TimeAdded.IsZero() {
				invalidTaints = append(invalidTaints, taint.Key)
				continue
			}
			managedCluster.Spec.Taints[index].TimeAdded = now
		}
	}

	if len(invalidTaints) == 0 {
		return nil
	}
	return apierrors.NewBadRequest(fmt.Sprintf("It is not allowed to set TimeAdded of Taint %q.", strings.Join(invalidTaints, ",")))
}

// addDefaultClusterSetLabel add label "cluster.open-cluster-management.io/clusterset:default" for
// ManagedCluster if the managedCluster has no ManagedClusterSet label
func (a *ManagedClusterWebhook) addDefaultClusterSetLabel(managedCluster *clusterv1.ManagedCluster) {
	if len(managedCluster.Labels) == 0 {
		managedCluster.Labels = map[string]string{
			clusterv1beta2.ClusterSetLabel: defaultClusterSetName,
		}
		return
	}

	clusterSetName, ok := managedCluster.Labels[clusterv1beta2.ClusterSetLabel]
	// Clusterset label do not exist or "", set default clusterset label
	if !ok || len(clusterSetName) == 0 {
		managedCluster.Labels[clusterv1beta2.ClusterSetLabel] = defaultClusterSetName
	}
}
