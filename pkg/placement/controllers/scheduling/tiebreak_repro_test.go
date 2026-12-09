package scheduling

import (
	"context"
	"fmt"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"

	clusterfake "open-cluster-management.io/api/client/cluster/clientset/versioned/fake"
	clusterapiv1 "open-cluster-management.io/api/cluster/v1"
	clusterapiv1beta1 "open-cluster-management.io/api/cluster/v1beta1"
	clusterapiv1beta2 "open-cluster-management.io/api/cluster/v1beta2"

	testinghelpers "open-cluster-management.io/ocm/pkg/placement/helpers/testing"
)

const reproClusterSet = "global"

func reproClusters(names ...string) []*clusterapiv1.ManagedCluster {
	var out []*clusterapiv1.ManagedCluster
	for _, n := range names {
		out = append(out, testinghelpers.NewManagedCluster(n).
			WithLabel(clusterapiv1beta2.ClusterSetLabel, reproClusterSet).Build())
	}
	return out
}

// scheduleOne runs the scheduler for one Placement, given decisions that already
// exist on the hub (sibling Placements), and returns the selected cluster name.
func scheduleOne(t *testing.T, p *clusterapiv1beta1.Placement,
	clusters []*clusterapiv1.ManagedCluster, existing []runtime.Object) string {
	objs := []runtime.Object{
		testinghelpers.NewClusterSet(reproClusterSet).Build(),
		testinghelpers.NewClusterSetBinding(p.Namespace, reproClusterSet),
		p,
	}
	objs = append(objs, existing...)
	client := clusterfake.NewSimpleClientset(objs...)
	s := NewPluginScheduler(testinghelpers.NewFakePluginHandle(t, client, objs...))
	result, status := s.Schedule(context.TODO(), p, clusters)
	if status.IsError() {
		t.Fatalf("schedule %s/%s: %v", p.Namespace, p.Name, status.AsError())
	}
	if len(result.Decisions()) != 1 {
		t.Fatalf("expected 1 decision, got %d", len(result.Decisions()))
	}
	return result.Decisions()[0].Name
}

func decisionFor(p *clusterapiv1beta1.Placement, cluster string) runtime.Object {
	return testinghelpers.NewPlacementDecision(p.Namespace, p.Name+"-decision-1").
		WithLabel(clusterapiv1beta1.PlacementLabel, p.Name).
		WithDecisions(cluster).Build()
}

// Scenario 1: Exact mode, no prioritizers. All scores are 0, so every
// same-spec Placement falls through to the alphabetical tie-break.
func TestReproExactModeAllPickSameCluster(t *testing.T) {
	clusters := reproClusters("cluster-a", "cluster-b", "cluster-c")
	counts := map[string]int{}
	for i := 0; i < 30; i++ {
		p := testinghelpers.NewPlacement("ns1", fmt.Sprintf("p-%d", i)).
			WithNOC(1).WithPrioritizerPolicy(clusterapiv1beta1.PrioritizerPolicyModeExact).Build()
		counts[scheduleOne(t, p, clusters, nil)]++
	}
	t.Logf("Exact mode, 30 Placements, distribution: %v", counts)
}

// Scenario 2: default Additive mode (Balance + Steady). Placements are created
// one after another and each sees its siblings' decisions.
func TestReproAdditiveModeIsCoupled(t *testing.T) {
	clusters := reproClusters("cluster-a", "cluster-b", "cluster-c")
	counts := map[string]int{}
	var existing []runtime.Object
	var order []string
	for i := 0; i < 30; i++ {
		p := testinghelpers.NewPlacement("ns1", fmt.Sprintf("p-%d", i)).WithNOC(1).Build()
		c := scheduleOne(t, p, clusters, existing)
		counts[c]++
		order = append(order, c)
		existing = append(existing, decisionFor(p, c))
	}
	t.Logf("Additive mode, 30 Placements, distribution: %v", counts)
	t.Logf("selection order: %v", order)
}

// Scenario 3: an unrelated Placement in a different namespace changes the
// decision of a Placement in ns1, because Balance counts every decision on the hub.
func TestReproUnrelatedPlacementChangesDecision(t *testing.T) {
	clusters := reproClusters("cluster-a", "cluster-b", "cluster-c")
	p := testinghelpers.NewPlacement("ns1", "my-app").WithNOC(1).Build()

	alone := scheduleOne(t, p, clusters, nil)

	other := testinghelpers.NewPlacement("other-team", "their-app").WithNOC(1).Build()
	withNeighbour := scheduleOne(t, p, clusters, []runtime.Object{decisionFor(other, "cluster-a")})

	t.Logf("ns1/my-app alone -> %s; after other-team/their-app picked cluster-a -> %s", alone, withNeighbour)
}
