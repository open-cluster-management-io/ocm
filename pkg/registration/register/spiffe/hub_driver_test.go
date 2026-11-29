package spiffe

import (
	"context"
	"errors"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	clusterv1 "open-cluster-management.io/api/cluster/v1"

	hubspiffe "open-cluster-management.io/ocm/pkg/registration/hub/spiffe"
	"open-cluster-management.io/ocm/pkg/registration/register"
)

func registeredBy(id string) *clusterv1.ManagedCluster {
	c := &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster1"}}
	if id != "" {
		c.Annotations = map[string]string{clusterv1.SPIFFERegisteredByAnnotationKey: id,
			clusterv1.SPIFFETrustDomainAnnotationKey: "ocm-hub.example.org"}
	}
	return c
}

func TestHubDriverAccept(t *testing.T) {
	const agent = "spiffe://ocm-hub.example.org/ocm/cluster/cluster1/agent/registration"
	cases := []struct {
		name     string
		patterns []string
		cluster  *clusterv1.ManagedCluster
		want     bool
	}{
		{"a cluster no spiffe agent registered is another driver's", nil, registeredBy(""), true},
		{"no auto-approved identity: never", nil, registeredBy(agent), false},
		{"an exact match", []string{agent}, registeredBy(agent), true},
		{"a segment wildcard", []string{"spiffe://ocm-hub.example.org/ocm/cluster/*/agent/registration"}, registeredBy(agent), true},
		{"another trust domain", []string{"spiffe://east.example.org/ocm/cluster/*/agent/registration"}, registeredBy(agent), false},
		{"* doesn't cross segments", []string{"spiffe://ocm-hub.example.org/*/registration"}, registeredBy(agent), false},
		{"the singleton agent isn't the registration agent", []string{"spiffe://ocm-hub.example.org/ocm/cluster/*/agent/registration"},
			registeredBy("spiffe://ocm-hub.example.org/ocm/cluster/cluster1/agent/klusterlet"), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d, err := NewHubDriver(c.patterns, nil)
			if err != nil {
				t.Fatal(err)
			}
			if got := d.Accept(c.cluster); got != c.want {
				t.Errorf("Accept = %v, want %v", got, c.want)
			}
		})
	}
}

func TestHubDriverNoOps(t *testing.T) {
	d, err := NewHubDriver(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.CreatePermissions(context.TODO(), registeredBy("")); err != nil {
		t.Error(err)
	}
	if err := d.Cleanup(context.TODO(), registeredBy("")); err != nil {
		t.Error(err)
	}
	d.Run(context.TODO(), 1) // returns at once: nothing to run
}

func TestNewHubDriverInvalidPattern(t *testing.T) {
	if _, err := NewHubDriver([]string{"spiffe://ocm-hub.example.org/ocm/[cluster"}, nil); err == nil {
		t.Error("no error for an invalid pattern")
	}
}

type records struct {
	byCluster map[string][]hubspiffe.DeletionRecord
	err       error
	// cacheOnly simulates a record cache that isn't loaded yet: it shows records only to fresh reads.
	cacheOnly bool
}

func (r records) ForCluster(_ context.Context, cluster string, fresh bool) ([]hubspiffe.DeletionRecord, error) {
	if r.cacheOnly && !fresh {
		return nil, nil
	}
	return r.byCluster[cluster], r.err
}

// A cluster whose deletion is on record is never accepted automatically, nor when the records
// can't be read; a cluster of another driver is still not this driver's to decide.
func TestHubDriverRefusesWhileDeletionOnRecord(t *testing.T) {
	const agent = "spiffe://ocm-hub.example.org/ocm/cluster/cluster1/agent/registration"
	onRecord := records{byCluster: map[string][]hubspiffe.DeletionRecord{"cluster1": {{Cluster: "cluster1"}}}}
	d, err := NewHubDriver([]string{agent}, onRecord)
	if err != nil {
		t.Fatal(err)
	}
	if d.Accept(registeredBy(agent)) {
		t.Error("accepted a cluster whose deletion is on record")
	}
	if !d.Accept(&clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster1"}}) {
		t.Error("refused a cluster of another driver")
	}
	d, _ = NewHubDriver([]string{agent}, records{err: errors.New("broken")})
	if d.Accept(registeredBy(agent)) {
		t.Error("accepted while the records can't be read")
	}
	d, _ = NewHubDriver([]string{agent}, records{})
	if !d.Accept(registeredBy(agent)) {
		t.Error("refused a cluster with no record")
	}
	// The decision reads the records from the API server: a record cache that isn't loaded yet
	// can't let the cluster be accepted.
	d, _ = NewHubDriver([]string{agent}, records{byCluster: onRecord.byCluster, cacheOnly: true})
	if d.Accept(registeredBy(agent)) {
		t.Error("accepted a cluster whose record the cache didn't show yet")
	}
}

// acceptAll stands in for the csr driver, whose Accept is always true.
type acceptAll struct{ AbsentDriverGuard }

func (acceptAll) Accept(*clusterv1.ManagedCluster) bool { return true }

// Removing the spiffe driver doesn't let the drivers left accept a pending cluster a spiffe agent
// registered, and adding it back finds the cluster still pending. Other clusters are unaffected.
func TestRemovingSPIFFEDriverKeepsPendingClusters(t *testing.T) {
	spiffeDriver, err := NewHubDriver(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	spiffeCluster := registeredBy("spiffe://ocm-hub.example.org/ocm/cluster/cluster1/agent/registration")
	csrCluster := registeredBy("")
	for _, c := range []struct {
		name    string
		drivers []register.HubDriver
	}{
		{"csr and spiffe", []register.HubDriver{acceptAll{}, spiffeDriver}},
		{"spiffe removed", []register.HubDriver{acceptAll{}, AbsentDriverGuard{}}},
		{"spiffe added back", []register.HubDriver{acceptAll{}, spiffeDriver}},
	} {
		hub := register.NewAggregatedHubDriver(c.drivers...)
		if hub.Accept(spiffeCluster) {
			t.Errorf("%s: the spiffe-registered cluster was accepted automatically", c.name)
		}
		if !hub.Accept(csrCluster) {
			t.Errorf("%s: the csr cluster was not accepted", c.name)
		}
	}
}
