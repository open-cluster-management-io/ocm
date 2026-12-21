package cluster

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	cloudevents "github.com/cloudevents/sdk-go/v2"
	"github.com/spiffe/go-spiffe/v2/spiffeid"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clienttesting "k8s.io/client-go/testing"

	clusterfake "open-cluster-management.io/api/client/cluster/clientset/versioned/fake"
	clusterinformers "open-cluster-management.io/api/client/cluster/informers/externalversions"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
	clusterce "open-cluster-management.io/sdk-go/pkg/cloudevents/clients/cluster"
	"open-cluster-management.io/sdk-go/pkg/cloudevents/generic/types"
	grpcauthn "open-cluster-management.io/sdk-go/pkg/server/grpc/authn"

	testingcommon "open-cluster-management.io/ocm/pkg/common/testing"
	spiffeguard "open-cluster-management.io/ocm/pkg/registration/hub/spiffe"
)

func TestHandleStatusUpdatePinsTrustDomain(t *testing.T) {
	const key = clusterv1.SPIFFETrustDomainAnnotationKey
	spiffeCtx := func(td string) context.Context {
		return context.WithValue(context.Background(), grpcauthn.ContextOCMIdentityKey,
			grpcauthn.OCMIdentity{TrustDomain: td, ClusterName: "cluster2", Role: grpcauthn.RoleRegistration})
	}
	cluster := func(annotations map[string]string) *clusterv1.ManagedCluster {
		return &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster2", Annotations: annotations}}
	}
	event := func(action types.EventAction, c *clusterv1.ManagedCluster) *cloudevents.Event {
		evt := types.NewEventBuilder("test", types.CloudEventsType{
			CloudEventsDataType: clusterce.ManagedClusterEventDataType,
			SubResource:         types.SubResourceSpec,
			Action:              action,
		}).WithClusterName("cluster2").NewEvent()
		if err := evt.SetData(cloudevents.ApplicationJSON, c); err != nil {
			t.Fatal(err)
		}
		return &evt
	}
	written := func(t *testing.T, action clienttesting.Action) map[string]string {
		t.Helper()
		return action.(clienttesting.CreateAction).GetObject().(*clusterv1.ManagedCluster).Annotations
	}

	cases := []struct {
		name     string
		ctx      context.Context
		existing []runtime.Object
		evt      *cloudevents.Event
		verbs    []string
		want     string // "" means the annotation must be absent
	}{
		{
			name:  "SPIFFE agent creates its cluster: pinned to the SVID's trust domain",
			ctx:   spiffeCtx("east.example.org"),
			evt:   event(types.CreateRequestAction, cluster(nil)),
			verbs: []string{"create"},
			want:  "east.example.org",
		},
		{
			name:  "SPIFFE agent asks for another trust domain: the SVID's wins",
			ctx:   spiffeCtx("west.example.org"),
			evt:   event(types.CreateRequestAction, cluster(map[string]string{key: "east.example.org", "other": "kept"})),
			verbs: []string{"create"},
			want:  "west.example.org",
		},
		{
			name:  "non-SPIFFE agent may not pin",
			ctx:   context.Background(),
			evt:   event(types.CreateRequestAction, cluster(map[string]string{key: "east.example.org"})),
			verbs: []string{"create"},
		},
		{
			name:     "update keeps the pin",
			ctx:      spiffeCtx("west.example.org"),
			existing: []runtime.Object{cluster(map[string]string{key: "east.example.org"})},
			evt:      event(types.UpdateRequestAction, cluster(map[string]string{key: "west.example.org"})),
			verbs:    []string{"get", "update"},
			want:     "east.example.org",
		},
		{
			name:     "update restores a pin the agent removed",
			ctx:      spiffeCtx("east.example.org"),
			existing: []runtime.Object{cluster(map[string]string{key: "east.example.org"})},
			evt:      event(types.UpdateRequestAction, cluster(nil)),
			verbs:    []string{"get", "update"},
			want:     "east.example.org",
		},
		{
			name:     "update may not add a pin",
			ctx:      spiffeCtx("east.example.org"),
			existing: []runtime.Object{cluster(nil)},
			evt:      event(types.UpdateRequestAction, cluster(map[string]string{key: "east.example.org"})),
			verbs:    []string{"get", "update"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			client := clusterfake.NewSimpleClientset(c.existing...)
			informers := clusterinformers.NewSharedInformerFactory(client, 0)
			svc := NewClusterService(client, informers.Cluster().V1().ManagedClusters())
			if err := svc.HandleStatusUpdate(c.ctx, c.evt); err != nil {
				t.Fatal(err)
			}
			actions := client.Actions()
			testingcommon.AssertActions(t, actions, c.verbs...)
			got, ok := written(t, actions[len(actions)-1])[key]
			if c.want == "" {
				if ok {
					t.Errorf("annotation %s = %q, want absent", key, got)
				}
				return
			}
			if got != c.want {
				t.Errorf("annotation %s = %q, want %q", key, got, c.want)
			}
			// A pinned cluster is created with the revocation finalizer, so its deletion is recorded.
			if a, ok := actions[len(actions)-1].(clienttesting.CreateAction); ok && a.GetVerb() == "create" {
				fs := a.GetObject().(*clusterv1.ManagedCluster).Finalizers
				if len(fs) != 1 || fs[0] != spiffeguard.RevocationFinalizer {
					t.Errorf("finalizers %v, want only %s", fs, spiffeguard.RevocationFinalizer)
				}
			}
		})
	}
}

// The hub records which SPIFFE ID registered a cluster; agents can't set or change it.
func TestHandleStatusUpdateRecordsRegisteredBy(t *testing.T) {
	const key = clusterv1.SPIFFERegisteredByAnnotationKey
	const agent = "spiffe://east.example.org/ocm/cluster/cluster2/agent/registration"
	ctx := context.WithValue(context.Background(), grpcauthn.ContextOCMIdentityKey,
		grpcauthn.OCMIdentity{TrustDomain: "east.example.org", ClusterName: "cluster2", Role: grpcauthn.RoleRegistration})
	ctx = context.WithValue(ctx, grpcauthn.ContextSPIFFEIDKey, spiffeid.RequireFromString(agent))
	newEvent := func(action types.EventAction, annotations map[string]string) *cloudevents.Event {
		evt := types.NewEventBuilder("test", types.CloudEventsType{CloudEventsDataType: clusterce.ManagedClusterEventDataType,
			SubResource: types.SubResourceSpec, Action: action}).WithClusterName("cluster2").NewEvent()
		if err := evt.SetData(cloudevents.ApplicationJSON, &clusterv1.ManagedCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "cluster2", Annotations: annotations}}); err != nil {
			t.Fatal(err)
		}
		return &evt
	}

	// Create: the SVID's ID wins over what the request says.
	client := clusterfake.NewSimpleClientset()
	svc := NewClusterService(client, clusterinformers.NewSharedInformerFactory(client, 0).Cluster().V1().ManagedClusters())
	if err := svc.HandleStatusUpdate(ctx, newEvent(types.CreateRequestAction, map[string]string{key: "spiffe://evil/x"})); err != nil {
		t.Fatal(err)
	}
	created, _ := client.ClusterV1().ManagedClusters().Get(context.TODO(), "cluster2", metav1.GetOptions{})
	if created.Annotations[key] != agent {
		t.Errorf("registered by %q, want %q", created.Annotations[key], agent)
	}

	// Update: the recorded ID stays, whatever the agent sends.
	if err := svc.HandleStatusUpdate(ctx, newEvent(types.UpdateRequestAction, map[string]string{key: "spiffe://evil/x"})); err != nil {
		t.Fatal(err)
	}
	updated, _ := client.ClusterV1().ManagedClusters().Get(context.TODO(), "cluster2", metav1.GetOptions{})
	if updated.Annotations[key] != agent {
		t.Errorf("after update: registered by %q, want %q", updated.Annotations[key], agent)
	}
}

// The cluster service owns the revocation finalizer: a grpc-listener create drops it, and an
// agent's update can neither remove it nor add it.
func TestHandleStatusUpdateOwnsRevocationFinalizer(t *testing.T) {
	spiffeCtx := context.WithValue(context.Background(), grpcauthn.ContextOCMIdentityKey,
		grpcauthn.OCMIdentity{TrustDomain: "east.example.org", ClusterName: "cluster2", Role: grpcauthn.RoleRegistration})
	withFinalizers := func(fs ...string) *clusterv1.ManagedCluster {
		return &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster2", Finalizers: fs}}
	}
	event := func(action types.EventAction, c *clusterv1.ManagedCluster) *cloudevents.Event {
		evt := types.NewEventBuilder("test", types.CloudEventsType{
			CloudEventsDataType: clusterce.ManagedClusterEventDataType,
			SubResource:         types.SubResourceSpec,
			Action:              action,
		}).WithClusterName("cluster2").NewEvent()
		if err := evt.SetData(cloudevents.ApplicationJSON, c); err != nil {
			t.Fatal(err)
		}
		return &evt
	}
	cases := []struct {
		name     string
		ctx      context.Context
		existing []runtime.Object
		evt      *cloudevents.Event
		want     []string
	}{
		{"grpc listener create may not add it", context.Background(), nil,
			event(types.CreateRequestAction, withFinalizers(spiffeguard.RevocationFinalizer, "other")), []string{"other"}},
		{"update can't remove it", spiffeCtx, []runtime.Object{withFinalizers(spiffeguard.RevocationFinalizer)},
			event(types.UpdateRequestAction, withFinalizers("other")), []string{"other", spiffeguard.RevocationFinalizer}},
		{"update can't add it", spiffeCtx, []runtime.Object{withFinalizers()},
			event(types.UpdateRequestAction, withFinalizers(spiffeguard.RevocationFinalizer)), nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			client := clusterfake.NewSimpleClientset(c.existing...)
			informers := clusterinformers.NewSharedInformerFactory(client, 0)
			svc := NewClusterService(client, informers.Cluster().V1().ManagedClusters())
			if err := svc.HandleStatusUpdate(c.ctx, c.evt); err != nil {
				t.Fatal(err)
			}
			actions := client.Actions()
			got := actions[len(actions)-1].(clienttesting.CreateAction).GetObject().(*clusterv1.ManagedCluster).Finalizers
			if len(got) != len(c.want) || (len(got) > 0 && !slices.Equal(got, c.want)) {
				t.Errorf("finalizers %v, want %v", got, c.want)
			}
		})
	}
}

// A cluster the created check refuses is deleted again, by UID, and the refusal is returned.
func TestHandleStatusUpdateRollsBackRefusedCreate(t *testing.T) {
	ctx := context.WithValue(context.Background(), grpcauthn.ContextOCMIdentityKey,
		grpcauthn.OCMIdentity{TrustDomain: "east.example.org", ClusterName: "cluster2", Role: grpcauthn.RoleRegistration})
	newEvent := func() *cloudevents.Event {
		evt := types.NewEventBuilder("test", types.CloudEventsType{CloudEventsDataType: clusterce.ManagedClusterEventDataType,
			SubResource: types.SubResourceSpec, Action: types.CreateRequestAction}).WithClusterName("cluster2").NewEvent()
		if err := evt.SetData(cloudevents.ApplicationJSON, &clusterv1.ManagedCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "cluster2"}}); err != nil {
			t.Fatal(err)
		}
		return &evt
	}
	refusal := errors.New("refused by a deletion record")

	for _, c := range []struct {
		name      string
		check     CreatedCheck
		deleteErr error
		wantErr   error
		wantVerbs []string
	}{
		{"accepted: kept", func(context.Context, *clusterv1.ManagedCluster) error { return nil }, nil, nil,
			[]string{"create"}},
		{"refused: deleted", func(context.Context, *clusterv1.ManagedCluster) error { return refusal }, nil, refusal,
			[]string{"create", "delete"}},
		{"refused, already gone: the refusal", func(context.Context, *clusterv1.ManagedCluster) error { return refusal },
			apierrors.NewNotFound(clusterv1.Resource("managedclusters"), "cluster2"), refusal, []string{"create", "delete"}},
		{"refused, delete fails: both errors", func(context.Context, *clusterv1.ManagedCluster) error { return refusal },
			errors.New("etcd down"), refusal, []string{"create", "delete"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			client := clusterfake.NewSimpleClientset()
			client.PrependReactor("create", "managedclusters", func(a clienttesting.Action) (bool, runtime.Object, error) {
				obj := a.(clienttesting.CreateAction).GetObject().(*clusterv1.ManagedCluster).DeepCopy()
				obj.UID = "uid-1"
				return true, obj, nil
			})
			if c.deleteErr != nil {
				client.PrependReactor("delete", "managedclusters", func(clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, c.deleteErr
				})
			}
			svc := NewClusterService(client, clusterinformers.NewSharedInformerFactory(client, 0).Cluster().V1().ManagedClusters(),
				WithCreatedCheck(c.check))
			err := svc.HandleStatusUpdate(ctx, newEvent())
			if !errors.Is(err, c.wantErr) {
				t.Fatalf("error %v, want %v", err, c.wantErr)
			}
			if c.deleteErr != nil && !apierrors.IsNotFound(c.deleteErr) && !strings.Contains(err.Error(), "etcd down") {
				t.Errorf("error %v doesn't report the failed delete", err)
			}
			testingcommon.AssertActions(t, client.Actions(), c.wantVerbs...)
			if len(c.wantVerbs) == 2 {
				del := client.Actions()[1].(clienttesting.DeleteActionImpl)
				if p := del.DeleteOptions.Preconditions; p == nil || p.UID == nil || *p.UID != "uid-1" {
					t.Errorf("delete without the created object's UID as precondition: %+v", del.DeleteOptions)
				}
			}
		})
	}
}

// The hub records when the creating SVID was issued, so the registration controller can delete a
// refused cluster that the rollback missed. Agents can't set or change it.
func TestHandleStatusUpdateRecordsRegisteredAt(t *testing.T) {
	const key = spiffeguard.RegisteredAtAnnotation
	issued := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	ctx := context.WithValue(context.Background(), grpcauthn.ContextOCMIdentityKey,
		grpcauthn.OCMIdentity{TrustDomain: "east.example.org", ClusterName: "cluster2", Role: grpcauthn.RoleRegistration})
	ctx = context.WithValue(ctx, grpcauthn.ContextSVIDIssuedKey, issued)
	cluster := func(annotations map[string]string) *clusterv1.ManagedCluster {
		return &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster2", Annotations: annotations}}
	}
	event := func(action types.EventAction, c *clusterv1.ManagedCluster) *cloudevents.Event {
		evt := types.NewEventBuilder("test", types.CloudEventsType{
			CloudEventsDataType: clusterce.ManagedClusterEventDataType,
			SubResource:         types.SubResourceSpec,
			Action:              action,
		}).WithClusterName("cluster2").NewEvent()
		if err := evt.SetData(cloudevents.ApplicationJSON, c); err != nil {
			t.Fatal(err)
		}
		return &evt
	}
	run := func(existing []runtime.Object, evt *cloudevents.Event) map[string]string {
		t.Helper()
		client := clusterfake.NewSimpleClientset(existing...)
		svc := NewClusterService(client, clusterinformers.NewSharedInformerFactory(client, 0).Cluster().V1().ManagedClusters())
		if err := svc.HandleStatusUpdate(ctx, evt); err != nil {
			t.Fatal(err)
		}
		actions := client.Actions()
		return actions[len(actions)-1].(clienttesting.CreateAction).GetObject().(*clusterv1.ManagedCluster).Annotations
	}
	if got := run(nil, event(types.CreateRequestAction, cluster(map[string]string{key: "2000-01-01T00:00:00Z"})))[key]; got != "2026-12-12T10:00:00Z" {
		t.Errorf("created with %s=%q, want the SVID's NotBefore", key, got)
	}
	stored := []runtime.Object{cluster(map[string]string{key: "2026-12-12T10:00:00Z"})}
	if got := run(stored, event(types.UpdateRequestAction, cluster(map[string]string{key: "2000-01-01T00:00:00Z"})))[key]; got != "2026-12-12T10:00:00Z" {
		t.Errorf("an update changed %s to %q", key, got)
	}
}
