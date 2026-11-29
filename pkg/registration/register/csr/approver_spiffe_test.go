package csr

import (
	"testing"

	certificatesv1 "k8s.io/api/certificates/v1"
	"k8s.io/klog/v2/ktesting"

	grpcauthn "open-cluster-management.io/sdk-go/pkg/server/grpc/authn"

	testinghelpers "open-cluster-management.io/ocm/pkg/registration/helpers/testing"
	"open-cluster-management.io/ocm/pkg/registration/hub/user"
)

// The SPIFFE-only group, to which the hub binds the pre-acceptance permission, can't reach a csr
// agent: a cluster named spiffe-agents gets its own group, which isn't the SPIFFE one, and a CSR
// that asks for the SPIFFE group as well isn't approved.
func TestCSRAgentNeverGetsSPIFFEAgentsGroup(t *testing.T) {
	const cluster = "spiffe-agents"
	if got := user.SubjectPrefix + cluster; got == grpcauthn.SPIFFEAgentsGroup {
		t.Fatalf("a cluster named %s gets the SPIFFE-only group %s in its certificate", cluster, got)
	}
	csr := func(orgs ...string) testinghelpers.CSRHolder {
		return testinghelpers.CSRHolder{
			Labels:       map[string]string{"open-cluster-management.io/cluster-name": cluster},
			SignerName:   certificatesv1.KubeAPIServerClientSignerName,
			CN:           user.SubjectPrefix + cluster + ":agent1",
			Orgs:         orgs,
			ReqBlockType: "CERTIFICATE REQUEST",
		}
	}
	logger, _ := ktesting.NewTestContext(t)
	for _, c := range []struct {
		name string
		orgs []string
		want bool
	}{
		{"the cluster's own groups", []string{user.SubjectPrefix + cluster, user.ManagedClustersGroup}, true},
		{"the SPIFFE-only group as well", []string{user.SubjectPrefix + cluster, user.ManagedClustersGroup, grpcauthn.SPIFFEAgentsGroup}, false},
		{"the SPIFFE-only group instead", []string{grpcauthn.SPIFFEAgentsGroup, user.ManagedClustersGroup}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			ok, _, _ := validateCSR(logger, certificatesv1.KubeAPIServerClientSignerName, getCSRInfo(testinghelpers.NewCSR(csr(c.orgs...))))
			if ok != c.want {
				t.Errorf("approved %v, want %v", ok, c.want)
			}
		})
	}
}
