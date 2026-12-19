package grpc

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"time"

	"google.golang.org/grpc"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"

	addonlisterv1beta1 "open-cluster-management.io/api/client/addon/listers/addon/v1beta1"
	clusterlisterv1 "open-cluster-management.io/api/client/cluster/listers/cluster/v1"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
	"open-cluster-management.io/sdk-go/pkg/cloudevents/clients/cluster"
	"open-cluster-management.io/sdk-go/pkg/cloudevents/clients/event"
	"open-cluster-management.io/sdk-go/pkg/cloudevents/clients/lease"
	"open-cluster-management.io/sdk-go/pkg/cloudevents/clients/work/payload"
	"open-cluster-management.io/sdk-go/pkg/cloudevents/generic/types"
	grpcauthn "open-cluster-management.io/sdk-go/pkg/server/grpc/authn"
	"open-cluster-management.io/sdk-go/pkg/server/grpc/authz"

	hubspiffe "open-cluster-management.io/ocm/pkg/registration/hub/spiffe"
)

// authorizer is what the SPIFFE listener needs from the SAR authorizer.
type authorizer interface {
	authz.UnaryAuthorizer
	authz.StreamAuthorizer
}

// clusterGate runs before the SubjectAccessReview on the SPIFFE listener and refuses:
//   - an agent whose SVID is in a different trust domain than the one its cluster is pinned to.
//     Without it, a federated trust domain could issue an SVID for another trust domain's
//     cluster and act as that cluster: the OCM user comes from the SVID's path, not its trust
//     domain;
//   - the registration agent and the add-on agents of a cluster that is being deleted. A closed
//     connection is reopened at once, and the SVIDs issued before the deletion stay valid until
//     they expire. The work agent (and the singleton agent) is let in: the hub deletes the
//     cluster's ManifestWorks and keeps the work RoleBinding until they are gone, and only the
//     work agent can remove what they applied and release their finalizers;
//   - an add-on agent whose ManagedClusterAddOn is gone or being deleted;
//   - the work agent and the add-on agents of a cluster that isn't accepted (hubAcceptsClient
//     false). The hub keeps the cluster's work RoleBinding when it is denied, so RBAC alone
//     would let them reconnect. The registration agent (and the singleton agent, which is also
//     the registration agent) is let in, to learn when the cluster is accepted again;
//   - an agent of a cluster that isn't pinned: a cluster created by an admin, or before the
//     switch from another driver, gets no SPIFFE agent until an admin pins it;
//   - an SVID issued before a deletion of its cluster that is on record. Closing connections
//     doesn't cancel a valid SVID; without this, an agent whose cluster was just deleted could
//     create it again. For a cluster that doesn't exist, which is when an agent may create it,
//     the records are read from the API server, so a record written a moment ago counts.
//
// The gate runs before the request is parsed, so it can only decide by the SVID. checkDataType
// runs inside the SAR authorizer, once the data type is known, whatever the role: for a cluster
// being deleted it allows only ManifestWork requests, and for a denied cluster it refuses work and
// add-on requests. That is what keeps the singleton agent, whose one SVID is also the
// registration agent's, to the same rules as the separate agents.
type clusterGate struct {
	next     authorizer
	clusters clusterlisterv1.ManagedClusterLister
	addOns   addonlisterv1beta1.ManagedClusterAddOnLister
	records  hubspiffe.DeletionRecords
	// maxClockSkew is the allowance on a SPIRE clock ahead of the hub's, for the records.
	maxClockSkew time.Duration
}

var _ authorizer = &clusterGate{}

func (a *clusterGate) AuthorizeRequest(ctx context.Context, req any) (authz.Decision, context.Context, error) {
	if err := a.check(ctx); err != nil {
		return authz.DecisionDeny, ctx, err
	}
	return a.next.AuthorizeRequest(ctx, req)
}

func (a *clusterGate) AuthorizeStream(ctx context.Context, ss grpc.ServerStream, info *grpc.StreamServerInfo) (authz.Decision, grpc.ServerStream, error) {
	if err := a.check(ss.Context()); err != nil {
		return authz.DecisionDeny, nil, err
	}
	return a.next.AuthorizeStream(ctx, ss, info)
}

// check applies the gate to the cluster and add-on in the SVID. The next authorizer makes sure
// the request is about the cluster in the SVID, so the SVID's cluster is the one to check.
func (a *clusterGate) check(ctx context.Context) error {
	id, ok := grpcauthn.OCMIdentityFromContext(ctx)
	if !ok {
		return fmt.Errorf("no SPIFFE identity in the request")
	}
	cluster, err := a.clusters.Get(id.ClusterName)
	if apierrors.IsNotFound(err) {
		// Only the registration agent, or the klusterlet agent in Singleton mode, may create its
		// cluster, which the cluster service pins, and only if its SVID is not from before a
		// recorded deletion. The work and add-on agents share the RBAC group that may create
		// clusters, so they are refused here until the cluster exists.
		if id.IsAddOn() || (id.Role != grpcauthn.RoleRegistration && id.Role != grpcauthn.RoleKlusterlet) {
			return fmt.Errorf("cluster %s does not exist yet: only its registration agent may create it", id.ClusterName)
		}
		return a.checkRecords(ctx, id, true)
	}
	if err != nil {
		return err
	}
	deleting := cluster.DeletionTimestamp != nil
	// While the deleted object exists, its work agent cleans up (below); the records are about
	// the clusters that are gone, and the ones created again under the same name.
	if !deleting {
		if err := a.checkRecords(ctx, id, false); err != nil {
			return err
		}
	}
	if deleting && (id.IsAddOn() || id.Role == grpcauthn.RoleRegistration) {
		return fmt.Errorf("cluster %s is being deleted", id.ClusterName)
	}
	// A cluster being deleted is cleaned up by its work agent even if it was denied, as with the
	// other drivers: the hub keeps the work RoleBinding of a denied cluster too.
	if !deleting && !cluster.Spec.HubAcceptsClient && (id.IsAddOn() || id.Role == grpcauthn.RoleWork) {
		return fmt.Errorf("cluster %s is not accepted by the hub", id.ClusterName)
	}
	if err := a.checkAddOn(id); err != nil {
		return err
	}
	pinned, ok := cluster.Annotations[clusterv1.SPIFFETrustDomainAnnotationKey]
	if !ok {
		// A cluster created before the switch from another driver, or by an admin: SPIRE can
		// speak for it only after an admin has said so for that cluster.
		return fmt.Errorf("cluster %q is not pinned to a trust domain: an admin must set the %s annotation, "+
			"for example with clusteradm accept --spiffe-trust-domain", id.ClusterName, clusterv1.SPIFFETrustDomainAnnotationKey)
	}
	if pinned != id.TrustDomain {
		return fmt.Errorf("cluster %q is pinned to trust domain %q, not %q", id.ClusterName, pinned, id.TrustDomain)
	}
	return nil
}

// unprotectedClusters returns the pinned clusters, not being deleted, that don't have the
// revocation finalizer yet. Right after the SPIFFERegistration gate is turned on, the
// registration controller is still putting it back; such a cluster could be deleted without a
// record, and an SVID issued before could then create it again.
func (a *clusterGate) unprotectedClusters() ([]string, error) {
	clusters, err := a.clusters.List(labels.Everything())
	if err != nil {
		return nil, err
	}
	var names []string
	for _, c := range clusters {
		_, pinned := c.Annotations[clusterv1.SPIFFETrustDomainAnnotationKey]
		if pinned && c.DeletionTimestamp == nil && !slices.Contains(c.Finalizers, hubspiffe.RevocationFinalizer) {
			names = append(names, c.Name)
		}
	}
	sort.Strings(names)
	return names, nil
}

// waitForRevocationFinalizers polls unprotected until it reports no cluster, or ctx ends.
func waitForRevocationFinalizers(ctx context.Context, interval time.Duration, unprotected func() ([]string, error)) error {
	logger := klog.FromContext(ctx)
	var lastLogged time.Time
	return wait.PollUntilContextCancel(ctx, interval, true, func(context.Context) (bool, error) {
		names, err := unprotected()
		if err != nil {
			logger.Error(err, "listing the clusters waiting for the SPIFFE revocation finalizer")
			return false, nil
		}
		if len(names) > 0 && time.Since(lastLogged) > 30*time.Second {
			logger.Info("the SPIFFE listener waits for the revocation finalizer on pinned clusters", "clusters", names)
			lastLogged = time.Now()
		}
		return len(names) == 0, nil
	})
}

// checkCreated runs after an agent's request created its cluster. The gate read the records
// before the create; a deletion recorded since, of an earlier object with that name, must still
// refuse an SVID issued before it, so they are read again from the API server. The cluster
// service deletes the cluster if this refuses. Requests on the grpc listener carry no SVID.
func (a *clusterGate) checkCreated(ctx context.Context, _ *clusterv1.ManagedCluster) error {
	id, ok := grpcauthn.OCMIdentityFromContext(ctx)
	if !ok {
		return nil
	}
	return a.checkRecords(ctx, id, true)
}

// checkRecords refuses an SVID issued before a recorded deletion of its cluster. fresh reads the
// records from the API server.
func (a *clusterGate) checkRecords(ctx context.Context, id grpcauthn.OCMIdentity, fresh bool) error {
	if a.records == nil {
		return nil
	}
	issued, ok := grpcauthn.SVIDIssuedFromContext(ctx)
	if !ok {
		return fmt.Errorf("no SVID issue time in the request")
	}
	records, err := a.records.ForCluster(ctx, id.ClusterName, fresh)
	if err != nil {
		return err
	}
	for _, r := range records {
		if r.RefusesSVIDIssuedAt(issued, a.maxClockSkew) {
			return fmt.Errorf("cluster %s was deleted at %s; an SVID issued at %s, before that, is refused",
				id.ClusterName, r.DeletedAt.UTC().Format(time.RFC3339), issued.UTC().Format(time.RFC3339))
		}
	}
	return nil
}

// deniedClusterDataTypes are what an agent of a cluster that isn't accepted may still send or
// watch: its own ManagedCluster, to learn when it is accepted again, and the lease and events the
// registration agent keeps sending. Everything else, work and add-ons above all, is refused.
var deniedClusterDataTypes = map[types.CloudEventsDataType]bool{
	cluster.ManagedClusterEventDataType: true,
	lease.LeaseEventDataType:            true,
	event.EventEventDataType:            true,
}

// checkDataType is the SAR authorizer's SPIFFE check, for every agent role. For a cluster being
// deleted it allows only ManifestWork requests, so the work agent can clean up what the cluster's
// ManifestWorks applied and the deletion can finish. For a denied cluster it refuses the requests
// that are not in deniedClusterDataTypes. The SAR authorizer has already made sure the request is
// about the cluster in the SVID.
func (a *clusterGate) checkDataType(id grpcauthn.OCMIdentity, clusterName string, t types.CloudEventsType) error {
	mc, err := a.clusters.Get(clusterName)
	if apierrors.IsNotFound(err) {
		// Not created yet: RBAC allows nothing but creating it.
		return nil
	}
	if err != nil {
		return err
	}
	if mc.DeletionTimestamp != nil {
		if t.CloudEventsDataType == payload.ManifestBundleEventDataType {
			return nil
		}
		return fmt.Errorf("cluster %s is being deleted: only ManifestWork cleanup is allowed, %s from %s is refused",
			clusterName, t.CloudEventsDataType, id.User)
	}
	if deniedClusterDataTypes[t.CloudEventsDataType] {
		return nil
	}
	if !mc.Spec.HubAcceptsClient {
		return fmt.Errorf("cluster %s is not accepted by the hub: %s from %s is refused",
			clusterName, t.CloudEventsDataType, id.User)
	}
	return nil
}

func (a *clusterGate) checkAddOn(id grpcauthn.OCMIdentity) error {
	if !id.IsAddOn() {
		return nil
	}
	addon, err := a.addOns.ManagedClusterAddOns(id.ClusterName).Get(id.AddOnName)
	if apierrors.IsNotFound(err) {
		return fmt.Errorf("add-on %s is not enabled on cluster %s", id.AddOnName, id.ClusterName)
	}
	if err != nil {
		return err
	}
	if addon.DeletionTimestamp != nil {
		return fmt.Errorf("add-on %s on cluster %s is being deleted", id.AddOnName, id.ClusterName)
	}
	return nil
}
