package grpc

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"

	addonv1beta1 "open-cluster-management.io/api/addon/v1beta1"
	addonlisterv1beta1 "open-cluster-management.io/api/client/addon/listers/addon/v1beta1"
	clusterlisterv1 "open-cluster-management.io/api/client/cluster/listers/cluster/v1"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
	addonce "open-cluster-management.io/sdk-go/pkg/cloudevents/clients/addon/v1beta1"
	"open-cluster-management.io/sdk-go/pkg/cloudevents/clients/cluster"
	"open-cluster-management.io/sdk-go/pkg/cloudevents/clients/event"
	"open-cluster-management.io/sdk-go/pkg/cloudevents/clients/lease"
	"open-cluster-management.io/sdk-go/pkg/cloudevents/clients/work/payload"
	"open-cluster-management.io/sdk-go/pkg/cloudevents/generic/types"
	grpcauthn "open-cluster-management.io/sdk-go/pkg/server/grpc/authn"
	"open-cluster-management.io/sdk-go/pkg/server/grpc/authz"

	hubspiffe "open-cluster-management.io/ocm/pkg/registration/hub/spiffe"
)

type countingAuthorizer struct{ calls int }

func (a *countingAuthorizer) AuthorizeRequest(ctx context.Context, _ any) (authz.Decision, context.Context, error) {
	a.calls++
	return authz.DecisionAllow, ctx, nil
}

func (a *countingAuthorizer) AuthorizeStream(_ context.Context, ss grpc.ServerStream, _ *grpc.StreamServerInfo) (authz.Decision, grpc.ServerStream, error) {
	a.calls++
	return authz.DecisionAllow, ss, nil
}

type ctxStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s *ctxStream) Context() context.Context { return s.ctx }

func addOnLister(t *testing.T, addOns ...*addonv1beta1.ManagedClusterAddOn) addonlisterv1beta1.ManagedClusterAddOnLister {
	t.Helper()
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	for _, a := range addOns {
		require.NoError(t, indexer.Add(a))
	}
	return addonlisterv1beta1.NewManagedClusterAddOnLister(indexer)
}

func clusterLister(t *testing.T, clusters ...*clusterv1.ManagedCluster) clusterlisterv1.ManagedClusterLister {
	t.Helper()
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	for _, c := range clusters {
		require.NoError(t, indexer.Add(c))
	}
	return clusterlisterv1.NewManagedClusterLister(indexer)
}

func pinnedCluster(name, td string) *clusterv1.ManagedCluster {
	c := &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: clusterv1.ManagedClusterSpec{HubAcceptsClient: true}}
	if td != "" {
		c.Annotations = map[string]string{clusterv1.SPIFFETrustDomainAnnotationKey: td}
	}
	return c
}

func TestClusterGate(t *testing.T) {
	agent := func(cluster, td string) context.Context {
		return context.WithValue(context.Background(), grpcauthn.ContextOCMIdentityKey,
			grpcauthn.OCMIdentity{ClusterName: cluster, TrustDomain: td, Role: grpcauthn.RoleWork})
	}
	addonNamed := func(cluster, td, name string) context.Context {
		return context.WithValue(context.Background(), grpcauthn.ContextOCMIdentityKey,
			grpcauthn.OCMIdentity{ClusterName: cluster, TrustDomain: td, AddOnName: name, AgentName: "a"})
	}
	addon := func(cluster, td string) context.Context { return addonNamed(cluster, td, "my-addon") }
	now := metav1.Now()
	deleting := pinnedCluster("deleting", "ocm-hub.example.org")
	deleting.DeletionTimestamp = &now
	addOns := addOnLister(t,
		&addonv1beta1.ManagedClusterAddOn{ObjectMeta: metav1.ObjectMeta{Namespace: "cluster2", Name: "my-addon"}},
		&addonv1beta1.ManagedClusterAddOn{ObjectMeta: metav1.ObjectMeta{Namespace: "cluster2", Name: "going-addon",
			DeletionTimestamp: &now, Finalizers: []string{"x"}}},
	)
	denied := pinnedCluster("denied", "ocm-hub.example.org")
	denied.Spec.HubAcceptsClient = false
	registration := func(cluster, td string, role grpcauthn.AgentRole) context.Context {
		return context.WithValue(context.Background(), grpcauthn.ContextOCMIdentityKey,
			grpcauthn.OCMIdentity{ClusterName: cluster, TrustDomain: td, Role: role})
	}
	lister := clusterLister(t,
		denied,
		pinnedCluster("cluster1", "ocm-hub.example.org"),
		pinnedCluster("cluster2", "east.example.org"),
		pinnedCluster("cluster3", "west.example.org"),
		pinnedCluster("legacy", ""),
		deleting,
	)
	several := []string{"ocm-hub.example.org", "east.example.org", "west.example.org"}

	cases := []struct {
		name    string
		ctx     context.Context
		tds     []string
		wantErr string
	}{
		{"cluster2 from east", agent("cluster2", "east.example.org"), several, ""},
		{"cluster2's add-on from east", addon("cluster2", "east.example.org"), several, ""},
		{"cluster2 from west", agent("cluster2", "west.example.org"), several,
			`cluster "cluster2" is pinned to trust domain "east.example.org", not "west.example.org"`},
		{"cluster2's add-on from west", addon("cluster2", "west.example.org"), several, "is pinned to trust domain"},
		{"cluster3 from west", agent("cluster3", "west.example.org"), several, ""},
		{"no cluster yet: registration agent may create", registration("cluster4", "west.example.org", grpcauthn.RoleRegistration), several, ""},
		{"no cluster yet: Singleton klusterlet agent may create", registration("cluster4", "west.example.org", grpcauthn.RoleKlusterlet), several, ""},
		{"no cluster yet: work agent may not create", agent("cluster4", "west.example.org"), several,
			"only its registration agent may create it"},
		{"no cluster yet: add-on agent may not create", addon("cluster4", "west.example.org"), several,
			"only its registration agent may create it"},
		{"unpinned, one trust domain", agent("legacy", "ocm-hub.example.org"), []string{"ocm-hub.example.org"},
			"is not pinned to a trust domain"},
		{"unpinned, several trust domains", agent("legacy", "ocm-hub.example.org"), several, "is not pinned to a trust domain"},
		{"no SPIFFE identity", context.Background(), several, "no SPIFFE identity"},
		{"cluster being deleted: work agent may clean up", agent("deleting", "ocm-hub.example.org"), several, ""},
		{"cluster being deleted: singleton agent may clean up",
			registration("deleting", "ocm-hub.example.org", grpcauthn.RoleKlusterlet), several, ""},
		{"cluster being deleted: registration agent",
			registration("deleting", "ocm-hub.example.org", grpcauthn.RoleRegistration), several,
			"cluster deleting is being deleted"},
		{"cluster being deleted: add-on agent", addon("deleting", "ocm-hub.example.org"), several,
			"cluster deleting is being deleted"},
		{"cluster being deleted: work agent from another trust domain", agent("deleting", "east.example.org"), several,
			"is pinned to trust domain"},
		{"add-on not enabled", addonNamed("cluster2", "east.example.org", "other-addon"), several,
			"add-on other-addon is not enabled on cluster cluster2"},
		{"denied cluster: work agent", agent("denied", "ocm-hub.example.org"), several, "cluster denied is not accepted by the hub"},
		{"denied cluster: add-on agent", addon("denied", "ocm-hub.example.org"), several, "is not accepted by the hub"},
		{"denied cluster: registration agent keeps its pre-acceptance access",
			registration("denied", "ocm-hub.example.org", grpcauthn.RoleRegistration), several, ""},
		{"denied cluster: singleton agent too",
			registration("denied", "ocm-hub.example.org", grpcauthn.RoleKlusterlet), several, ""},
		{"add-on being deleted", addonNamed("cluster2", "east.example.org", "going-addon"), several,
			"add-on going-addon on cluster cluster2 is being deleted"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			next := &countingAuthorizer{}
			a := &clusterGate{next: next, clusters: lister, addOns: addOns}

			decision, _, err := a.AuthorizeRequest(c.ctx, nil)
			streamDecision, _, streamErr := a.AuthorizeStream(c.ctx, &ctxStream{ctx: c.ctx}, &grpc.StreamServerInfo{})
			if c.wantErr != "" {
				require.Equal(t, authz.DecisionDeny, decision)
				require.ErrorContains(t, err, c.wantErr)
				require.Equal(t, authz.DecisionDeny, streamDecision)
				require.ErrorContains(t, streamErr, c.wantErr)
				require.Zero(t, next.calls)
				return
			}
			require.NoError(t, err)
			require.NoError(t, streamErr)
			require.Equal(t, authz.DecisionAllow, decision)
			require.Equal(t, authz.DecisionAllow, streamDecision)
			require.Equal(t, 2, next.calls)
		})
	}
}

// TestClusterGateDataType checks the SAR authorizer's SPIFFE check, whatever the role: a denied
// cluster may only watch and update its ManagedCluster, lease and events, so a singleton agent gets
// no work either; a cluster being deleted may only use ManifestWorks, to clean up.
func TestClusterGateDataType(t *testing.T) {
	denied := pinnedCluster("denied", "ocm-hub.example.org")
	denied.Spec.HubAcceptsClient = false
	now := metav1.Now()
	deleting := pinnedCluster("deleting", "ocm-hub.example.org")
	deleting.DeletionTimestamp = &now
	deniedDeleting := pinnedCluster("denied-deleting", "ocm-hub.example.org")
	deniedDeleting.Spec.HubAcceptsClient = false
	deniedDeleting.DeletionTimestamp = &now
	a := &clusterGate{clusters: clusterLister(t, denied, deleting, deniedDeleting,
		pinnedCluster("cluster1", "ocm-hub.example.org"))}
	of := func(dt types.CloudEventsDataType) types.CloudEventsType {
		return types.CloudEventsType{CloudEventsDataType: dt, SubResource: types.SubResourceSpec,
			Action: types.WatchRequestAction}
	}
	cases := []struct {
		name    string
		role    grpcauthn.AgentRole
		cluster string
		t       types.CloudEventsType
		wantErr string
	}{
		{"denied: singleton agent watches work", grpcauthn.RoleKlusterlet, "denied",
			of(payload.ManifestBundleEventDataType), "cluster denied is not accepted by the hub"},
		{"denied: singleton agent updates work status", grpcauthn.RoleKlusterlet, "denied",
			types.CloudEventsType{CloudEventsDataType: payload.ManifestBundleEventDataType,
				SubResource: types.SubResourceStatus, Action: types.UpdateRequestAction},
			"is not accepted by the hub"},
		{"denied: singleton agent watches add-ons", grpcauthn.RoleKlusterlet, "denied",
			of(addonce.ManagedClusterAddOnEventDataType), "is not accepted by the hub"},
		{"denied: registration agent watches add-ons", grpcauthn.RoleRegistration, "denied",
			of(addonce.ManagedClusterAddOnEventDataType), "is not accepted by the hub"},
		{"denied: singleton agent watches its ManagedCluster", grpcauthn.RoleKlusterlet, "denied",
			of(cluster.ManagedClusterEventDataType), ""},
		{"denied: lease", grpcauthn.RoleKlusterlet, "denied", of(lease.LeaseEventDataType), ""},
		{"denied: events", grpcauthn.RoleRegistration, "denied", of(event.EventEventDataType), ""},
		{"accepted: singleton agent watches work", grpcauthn.RoleKlusterlet, "cluster1",
			of(payload.ManifestBundleEventDataType), ""},
		{"not created yet", grpcauthn.RoleKlusterlet, "cluster9", of(payload.ManifestBundleEventDataType), ""},
		{"deleting: work agent watches work", grpcauthn.RoleWork, "deleting",
			of(payload.ManifestBundleEventDataType), ""},
		{"deleting: singleton agent releases a work finalizer", grpcauthn.RoleKlusterlet, "deleting",
			types.CloudEventsType{CloudEventsDataType: payload.ManifestBundleEventDataType,
				SubResource: types.SubResourceStatus, Action: types.UpdateRequestAction}, ""},
		{"deleting: singleton agent updates its ManagedCluster", grpcauthn.RoleKlusterlet, "deleting",
			of(cluster.ManagedClusterEventDataType), "cluster deleting is being deleted: only ManifestWork cleanup is allowed"},
		{"deleting: lease", grpcauthn.RoleKlusterlet, "deleting", of(lease.LeaseEventDataType),
			"only ManifestWork cleanup is allowed"},
		{"deleting: add-ons", grpcauthn.RoleKlusterlet, "deleting", of(addonce.ManagedClusterAddOnEventDataType),
			"only ManifestWork cleanup is allowed"},
		{"denied and deleting: work agent cleans up", grpcauthn.RoleWork, "denied-deleting",
			of(payload.ManifestBundleEventDataType), ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			id := grpcauthn.OCMIdentity{ClusterName: c.cluster, TrustDomain: "ocm-hub.example.org", Role: c.role}
			err := a.checkDataType(id, c.cluster, c.t)
			if c.wantErr != "" {
				require.ErrorContains(t, err, c.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

// failingClusters and failingAddOns are listers whose reads fail with something other than
// NotFound, for example while the cache isn't synced.
type failingClusters struct {
	clusterlisterv1.ManagedClusterLister
}

func (failingClusters) Get(string) (*clusterv1.ManagedCluster, error) {
	return nil, errors.New("lister broken")
}

type failingAddOns struct {
	addonlisterv1beta1.ManagedClusterAddOnLister
}

func (failingAddOns) ManagedClusterAddOns(string) addonlisterv1beta1.ManagedClusterAddOnNamespaceLister {
	return failingAddOnsNS{}
}

type failingAddOnsNS struct {
	addonlisterv1beta1.ManagedClusterAddOnNamespaceLister
}

func (failingAddOnsNS) Get(string) (*addonv1beta1.ManagedClusterAddOn, error) {
	return nil, errors.New("lister broken")
}

// A lister error refuses the request rather than letting it through.
func TestClusterGateListerErrors(t *testing.T) {
	work := grpcauthn.OCMIdentity{ClusterName: "cluster1", Role: grpcauthn.RoleWork, TrustDomain: "ocm-hub.example.org"}
	gate := &clusterGate{clusters: failingClusters{}}
	ctx := context.WithValue(context.Background(), grpcauthn.ContextOCMIdentityKey, work)
	if err := gate.check(ctx); err == nil || !strings.Contains(err.Error(), "lister broken") {
		t.Errorf("check: %v", err)
	}
	if err := gate.checkDataType(work, "cluster1", types.CloudEventsType{}); err == nil {
		t.Error("checkDataType let a request through with a broken lister")
	}

	addOn := grpcauthn.OCMIdentity{ClusterName: "cluster1", AddOnName: "my-addon", AgentName: "agent"}
	gate = &clusterGate{addOns: failingAddOns{}}
	if err := gate.checkAddOn(addOn); err == nil || !strings.Contains(err.Error(), "lister broken") {
		t.Errorf("checkAddOn: %v", err)
	}
}

// fakeRecords holds deletion records by cluster, and notes whether a lookup was fresh.
type fakeRecords struct {
	byCluster map[string][]hubspiffe.DeletionRecord
	fresh     []bool
	err       error
}

func (f *fakeRecords) ForCluster(_ context.Context, cluster string, fresh bool) ([]hubspiffe.DeletionRecord, error) {
	f.fresh = append(f.fresh, fresh)
	return f.byCluster[cluster], f.err
}

// An SVID issued before a recorded deletion is refused, within the clock allowance; one issued
// after it may create the cluster again. A create reads the records fresh.
func TestClusterGateDeletionRecords(t *testing.T) {
	t1040 := time.Date(2026, 11, 13, 10, 40, 0, 0, time.UTC)
	records := &fakeRecords{byCluster: map[string][]hubspiffe.DeletionRecord{
		"c1":       {{Cluster: "c1", DeletedAt: t1040}},
		"cluster1": {{Cluster: "cluster1", DeletedAt: t1040}},
	}}
	now := metav1.Now()
	deleting := pinnedCluster("deleting", "ocm-hub.example.org")
	deleting.DeletionTimestamp = &now
	records.byCluster["deleting"] = []hubspiffe.DeletionRecord{{Cluster: "deleting", DeletedAt: t1040.Add(time.Hour)}}
	gate := &clusterGate{
		next:         &countingAuthorizer{},
		clusters:     clusterLister(t, pinnedCluster("cluster1", "ocm-hub.example.org"), deleting),
		addOns:       addOnLister(t),
		records:      records,
		maxClockSkew: 5 * time.Minute,
	}
	ctx := func(cluster string, role grpcauthn.AgentRole, issued time.Time) context.Context {
		c := context.WithValue(context.Background(), grpcauthn.ContextOCMIdentityKey,
			grpcauthn.OCMIdentity{ClusterName: cluster, TrustDomain: "ocm-hub.example.org", Role: role})
		return context.WithValue(c, grpcauthn.ContextSVIDIssuedKey, issued)
	}
	cases := []struct {
		name      string
		ctx       context.Context
		wantErr   string
		wantFresh bool
	}{
		{"gone cluster, SVID from before the deletion", ctx("c1", grpcauthn.RoleRegistration, t1040.Add(-15*time.Minute)),
			"cluster c1 was deleted at", true},
		{"gone cluster, SVID within the allowance", ctx("c1", grpcauthn.RoleRegistration, t1040.Add(4*time.Minute)),
			"cluster c1 was deleted at", true},
		{"gone cluster, SVID from after the deletion", ctx("c1", grpcauthn.RoleRegistration, t1040.Add(15*time.Minute)), "", true},
		{"cluster created again, old SVID", ctx("cluster1", grpcauthn.RoleWork, t1040.Add(-time.Minute)),
			"cluster cluster1 was deleted at", false},
		{"cluster created again, new SVID", ctx("cluster1", grpcauthn.RoleWork, t1040.Add(time.Hour)), "", false},
		{"deleted object still there: the work agent cleans up", ctx("deleting", grpcauthn.RoleWork, t1040), "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			records.fresh = nil
			_, _, err := gate.AuthorizeRequest(c.ctx, nil)
			if c.wantErr != "" {
				require.ErrorContains(t, err, c.wantErr)
			} else {
				require.NoError(t, err)
			}
			if c.name != "deleted object still there: the work agent cleans up" {
				require.Equal(t, []bool{c.wantFresh}, records.fresh)
			} else {
				require.Empty(t, records.fresh, "records were read for a cluster being deleted")
			}
		})
	}

	// No issue time, or a failing lookup, refuses.
	noIssue := context.WithValue(context.Background(), grpcauthn.ContextOCMIdentityKey,
		grpcauthn.OCMIdentity{ClusterName: "c1", TrustDomain: "ocm-hub.example.org", Role: grpcauthn.RoleRegistration})
	_, _, err := gate.AuthorizeRequest(noIssue, nil)
	require.ErrorContains(t, err, "no SVID issue time")
	records.err = errors.New("records broken")
	_, _, err = gate.AuthorizeRequest(ctx("c9", grpcauthn.RoleRegistration, t1040), nil)
	require.ErrorContains(t, err, "records broken")
}

// After a create, the records are read again from the API server: a deletion recorded between
// the gate's check and the create refuses an SVID issued before it.
func TestClusterGateCheckCreated(t *testing.T) {
	t1040 := time.Date(2026, 11, 13, 10, 40, 0, 0, time.UTC)
	records := &fakeRecords{byCluster: map[string][]hubspiffe.DeletionRecord{
		"c1": {{Cluster: "c1", DeletedAt: t1040}},
	}}
	gate := &clusterGate{records: records, maxClockSkew: 5 * time.Minute}
	ctx := func(issued time.Time) context.Context {
		c := context.WithValue(context.Background(), grpcauthn.ContextOCMIdentityKey,
			grpcauthn.OCMIdentity{ClusterName: "c1", TrustDomain: "ocm-hub.example.org", Role: grpcauthn.RoleRegistration})
		return context.WithValue(c, grpcauthn.ContextSVIDIssuedKey, issued)
	}
	created := pinnedCluster("c1", "ocm-hub.example.org")

	require.ErrorContains(t, gate.checkCreated(ctx(t1040.Add(-time.Minute)), created), "cluster c1 was deleted at")
	require.Equal(t, []bool{true}, records.fresh)
	require.NoError(t, gate.checkCreated(ctx(t1040.Add(time.Hour)), created))
	// The grpc listener's requests carry no SVID: nothing to check.
	records.fresh = nil
	require.NoError(t, gate.checkCreated(context.Background(), created))
	require.Empty(t, records.fresh)
}

// Pinned clusters without the revocation finalizer, not being deleted, are reported.
func TestClusterGateUnprotectedClusters(t *testing.T) {
	protected := pinnedCluster("protected", "ocm-hub.example.org")
	protected.Finalizers = []string{hubspiffe.RevocationFinalizer}
	deleting := pinnedCluster("deleting", "ocm-hub.example.org")
	now := metav1.Now()
	deleting.DeletionTimestamp = &now
	unpinned := pinnedCluster("unpinned", "x")
	unpinned.Annotations = nil
	gate := &clusterGate{clusters: clusterLister(t, protected, deleting, unpinned,
		pinnedCluster("b-bare", "ocm-hub.example.org"), pinnedCluster("a-bare", "east.example.org"))}
	names, err := gate.unprotectedClusters()
	require.NoError(t, err)
	require.Equal(t, []string{"a-bare", "b-bare"}, names)
}

func TestWaitForRevocationFinalizers(t *testing.T) {
	// Returns once nothing is missing; a failing lookup is retried.
	calls := 0
	require.NoError(t, waitForRevocationFinalizers(context.Background(), time.Millisecond, func() ([]string, error) {
		calls++
		switch calls {
		case 1:
			return nil, errors.New("cache broken")
		case 2:
			return []string{"cluster1"}, nil
		}
		return nil, nil
	}))
	require.Equal(t, 3, calls)

	// Stops with ctx.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	require.Error(t, waitForRevocationFinalizers(ctx, time.Millisecond, func() ([]string, error) {
		return []string{"cluster1"}, nil
	}))
}
