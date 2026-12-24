package scheduling

import (
	"fmt"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"

	clusterapiv1beta1 "open-cluster-management.io/api/cluster/v1beta1"

	testinghelpers "open-cluster-management.io/ocm/pkg/placement/helpers/testing"
)

// ---------------------------------------------------------------------------
// AFTER: tests for clusterOrder: {type: Hash, seed}
// ---------------------------------------------------------------------------

func randomPlacement(ns, name string, mode clusterapiv1beta1.PrioritizerPolicyModeType) *testinghelpers.PlacementBuilder {
	return seededPlacement(ns, name, "", mode)
}

func seededPlacement(ns, name, seed string, mode clusterapiv1beta1.PrioritizerPolicyModeType) *testinghelpers.PlacementBuilder {
	annotations := map[string]string{clusterOrderTypeAnnotation: string(clusterOrderHash)}
	if seed != "" {
		annotations[clusterOrderSeedAnnotation] = seed
	}
	b := testinghelpers.NewPlacementWithAnnotations(ns, name, annotations).WithNOC(1)
	if mode != "" {
		b = b.WithPrioritizerPolicy(mode)
	}
	return b
}

// Exact mode + Hash: same-spec Placements spread roughly evenly.
func TestAfterRandomSpreadsEvenly(t *testing.T) {
	clusters := reproClusters("cluster-a", "cluster-b", "cluster-c")
	counts := map[string]int{}
	const n = 300
	for i := 0; i < n; i++ {
		p := randomPlacement("ns1", fmt.Sprintf("p-%d", i), clusterapiv1beta1.PrioritizerPolicyModeExact).Build()
		counts[scheduleOne(t, p, clusters, nil)]++
	}
	t.Logf("Exact + Hash, %d Placements, distribution: %v", n, counts)
	for _, c := range clusters {
		// Expected 100 each; 70..130 is about +/-4 standard deviations.
		if counts[c.Name] < 70 || counts[c.Name] > 130 {
			t.Errorf("cluster %s got %d of %d decisions, expected about %d", c.Name, counts[c.Name], n, n/3)
		}
	}
}

// Same input -> same output, every time (reconciles, restarts, replicas).
func TestAfterRandomIsDeterministic(t *testing.T) {
	clusters := reproClusters("cluster-a", "cluster-b", "cluster-c")
	for i := 0; i < 50; i++ {
		p := randomPlacement("ns1", fmt.Sprintf("p-%d", i), clusterapiv1beta1.PrioritizerPolicyModeExact).Build()
		first := scheduleOne(t, p, clusters, nil)
		for r := 0; r < 5; r++ {
			if got := scheduleOne(t, p, clusters, nil); got != first {
				t.Fatalf("%s: run %d picked %s, first run picked %s", p.Name, r, got, first)
			}
		}
	}
}

// Removing a cluster that was not selected never moves a Placement.
// Removing the selected cluster moves it, and only then.
func TestAfterRandomStableOnClusterRemoval(t *testing.T) {
	all := []string{"cluster-a", "cluster-b", "cluster-c", "cluster-d"}
	moved, unexpected := 0, 0
	for i := 0; i < 200; i++ {
		p := randomPlacement("ns1", fmt.Sprintf("p-%d", i), clusterapiv1beta1.PrioritizerPolicyModeExact).Build()
		before := scheduleOne(t, p, reproClusters(all...), nil)
		var remaining []string
		for _, c := range all {
			if c != "cluster-d" {
				remaining = append(remaining, c)
			}
		}
		after := scheduleOne(t, p, reproClusters(remaining...), nil)
		switch {
		case before == "cluster-d":
			moved++
		case before != after:
			unexpected++
			t.Errorf("%s moved %s -> %s although its cluster was not removed", p.Name, before, after)
		}
	}
	t.Logf("removed cluster-d: %d of 200 Placements moved (only those on cluster-d), %d unexpected moves", moved, unexpected)
}

// Adding a cluster moves a Placement only if the new cluster ranks first for it (about 1/M).
func TestAfterRandomStableOnClusterAdd(t *testing.T) {
	moved := 0
	const n = 300
	for i := 0; i < n; i++ {
		p := randomPlacement("ns1", fmt.Sprintf("p-%d", i), clusterapiv1beta1.PrioritizerPolicyModeExact).Build()
		before := scheduleOne(t, p, reproClusters("cluster-a", "cluster-b", "cluster-c"), nil)
		after := scheduleOne(t, p, reproClusters("cluster-a", "cluster-b", "cluster-c", "cluster-d"), nil)
		if before != after {
			if after != "cluster-d" {
				t.Errorf("%s moved %s -> %s; it may only move to the new cluster", p.Name, before, after)
			}
			moved++
		}
	}
	t.Logf("added cluster-d: %d of %d Placements moved (expected about %d)", moved, n, n/4)
}

// Unrelated Placements in other namespaces no longer influence the decision.
func TestAfterRandomIgnoresUnrelatedPlacements(t *testing.T) {
	clusters := reproClusters("cluster-a", "cluster-b", "cluster-c")
	p := randomPlacement("ns1", "my-app", clusterapiv1beta1.PrioritizerPolicyModeExact).Build()
	alone := scheduleOne(t, p, clusters, nil)
	other := testinghelpers.NewPlacement("other-team", "their-app").WithNOC(1).Build()
	for _, c := range []string{"cluster-a", "cluster-b", "cluster-c"} {
		if got := scheduleOne(t, p, clusters, []runtime.Object{decisionFor(other, c)}); got != alone {
			t.Errorf("neighbour on %s changed my-app from %s to %s", c, alone, got)
		}
	}
	t.Logf("ns1/my-app -> %s regardless of other-team/their-app", alone)
}

// Steady + Hash: the existing decision is kept even when the hash would pick another cluster.
func TestAfterRandomWithSteadyKeepsExistingDecision(t *testing.T) {
	clusters := reproClusters("cluster-a", "cluster-b", "cluster-c")
	p := randomPlacement("ns1", "my-app", clusterapiv1beta1.PrioritizerPolicyModeExact).
		WithPrioritizerConfig("Steady", 1).Build()
	hashPick := scheduleOne(t, p, clusters, nil)
	other := "cluster-a"
	if hashPick == other {
		other = "cluster-b"
	}
	if got := scheduleOne(t, p, clusters, []runtime.Object{decisionFor(p, other)}); got != other {
		t.Errorf("expected Steady to keep %s, got %s", other, got)
	}
	t.Logf("hash pick %s; with existing decision on %s, Steady keeps %s", hashPick, other, other)
}

// Default (no clusterOrder / Alphabetical) keeps today's behavior exactly.
func TestAfterDefaultUnchanged(t *testing.T) {
	clusters := reproClusters("cluster-c", "cluster-b", "cluster-a")
	for i := 0; i < 30; i++ {
		p := testinghelpers.NewPlacement("ns1", fmt.Sprintf("p-%d", i)).
			WithNOC(1).WithPrioritizerPolicy(clusterapiv1beta1.PrioritizerPolicyModeExact).Build()
		if got := scheduleOne(t, p, clusters, nil); got != "cluster-a" {
			t.Fatalf("default tie-break changed: %s picked %s", p.Name, got)
		}
	}
}

// Explicit Alphabetical behaves exactly like the default, and a seed is ignored.
func TestAfterExplicitAlphabeticalIgnoresSeed(t *testing.T) {
	clusters := reproClusters("cluster-c", "cluster-b", "cluster-a")
	p := testinghelpers.NewPlacementWithAnnotations("ns1", "my-app", map[string]string{
		clusterOrderTypeAnnotation: string(clusterOrderAlphabetical),
		clusterOrderSeedAnnotation: "release-2026-12",
	}).WithNOC(1).WithPrioritizerPolicy(clusterapiv1beta1.PrioritizerPolicyModeExact).Build()
	if got := scheduleOne(t, p, clusters, nil); got != "cluster-a" {
		t.Fatalf("Alphabetical picked %s, expected cluster-a", got)
	}
}

// Changing the seed reshuffles the order on purpose (progressive rollout), the
// new order is still deterministic, and the spread stays even.
func TestAfterSeedReshuffles(t *testing.T) {
	clusters := reproClusters("cluster-a", "cluster-b", "cluster-c")
	const n = 300
	changed := 0
	counts := map[string]int{}
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("p-%d", i)
		mode := clusterapiv1beta1.PrioritizerPolicyModeExact
		unseeded := scheduleOne(t, randomPlacement("ns1", name, mode).Build(), clusters, nil)
		seeded := seededPlacement("ns1", name, "release-2026-12", mode).Build()
		got := scheduleOne(t, seeded, clusters, nil)
		if again := scheduleOne(t, seeded, clusters, nil); again != got {
			t.Fatalf("%s: seeded order is not deterministic: %s then %s", name, got, again)
		}
		if got != unseeded {
			changed++
		}
		counts[got]++
	}
	t.Logf("seed release-2026-12: %d of %d Placements changed cluster, distribution %v", changed, n, counts)
	// Independent re-roll: expected about 2/3 change.
	if changed < n/2 || changed > n*5/6 {
		t.Errorf("seed changed %d of %d decisions, expected about %d", changed, n, n*2/3)
	}
	for _, c := range clusters {
		if counts[c.Name] < 70 || counts[c.Name] > 130 {
			t.Errorf("cluster %s got %d of %d seeded decisions, expected about %d", c.Name, counts[c.Name], n, n/3)
		}
	}
}

// A seed must not be confusable with the namespace/name part of the salt.
func TestHashSaltSeparatesSeed(t *testing.T) {
	if string(hashSalt("a/", "b", "c")) == string(hashSalt("", "a/b", "c")) {
		t.Fatal("seed and namespace collide in the salt")
	}
	if string(hashSalt("", "ns", "p")) != "ns/p/" {
		t.Fatalf("empty seed changed the salt: %q", hashSalt("", "ns", "p"))
	}
}
