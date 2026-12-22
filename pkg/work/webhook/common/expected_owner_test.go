package common

import (
	"strings"
	"testing"

	workv1 "open-cluster-management.io/api/work/v1"
)

func TestValidateExpectedOwners(t *testing.T) {
	owner := &workv1.ExpectedOwner{AnnotationKey: "example.com/owner", Value: "cluster-a/addon"}
	role := workv1.ResourceIdentifier{Group: "rbac.authorization.k8s.io", Resource: "clusterroles", Name: "addon-role"}
	// prefix returns a valid DNS subdomain of n characters.
	prefix := func(n int) string {
		p := strings.Repeat("a.", n/2)
		if n%2 == 1 {
			return p + "a"
		}
		return p[:n-1] + "a"
	}
	cases := []struct {
		name    string
		configs []workv1.ManifestConfigOption
		wantErr bool
	}{
		{name: "no expectedOwner", configs: []workv1.ManifestConfigOption{{ResourceIdentifier: workv1.ResourceIdentifier{
			Resource: "configmaps", Namespace: "*", Name: "*"}}}},
		{name: "exact identifier", configs: []workv1.ManifestConfigOption{{ResourceIdentifier: role, ExpectedOwner: owner}}},
		{name: "wildcard name", wantErr: true, configs: []workv1.ManifestConfigOption{{ResourceIdentifier: workv1.ResourceIdentifier{
			Group: "rbac.authorization.k8s.io", Resource: "clusterroles", Name: "addon-*"}, ExpectedOwner: owner}}},
		{name: "wildcard namespace", wantErr: true, configs: []workv1.ManifestConfigOption{{ResourceIdentifier: workv1.ResourceIdentifier{
			Resource: "configmaps", Namespace: "*", Name: "settings"}, ExpectedOwner: owner}}},
		{name: "same resource twice", wantErr: true, configs: []workv1.ManifestConfigOption{
			{ResourceIdentifier: role, ExpectedOwner: owner}, {ResourceIdentifier: role, ExpectedOwner: owner}}},
		{name: "253-character annotationKey prefix", configs: []workv1.ManifestConfigOption{{ResourceIdentifier: role,
			ExpectedOwner: &workv1.ExpectedOwner{AnnotationKey: prefix(253) + "/owner", Value: "cluster-a/addon"}}}},
		{name: "254-character annotationKey prefix", wantErr: true, configs: []workv1.ManifestConfigOption{{ResourceIdentifier: role,
			ExpectedOwner: &workv1.ExpectedOwner{AnnotationKey: prefix(254) + "/owner", Value: "cluster-a/addon"}}}},
		{name: "empty value", wantErr: true, configs: []workv1.ManifestConfigOption{{ResourceIdentifier: role,
			ExpectedOwner: &workv1.ExpectedOwner{AnnotationKey: "example.com/owner"}}}},
		{name: "AdoptIfUnannotated on a resource other than a Namespace", wantErr: true, configs: []workv1.ManifestConfigOption{{
			ResourceIdentifier: role, ExpectedOwner: &workv1.ExpectedOwner{AnnotationKey: "example.com/owner", Value: "cluster-a/addon",
				AdoptionPolicy: workv1.ExpectedOwnerAdoptionPolicyAdoptIfUnannotated}}}},
		{name: "same resource with and without expectedOwner", configs: []workv1.ManifestConfigOption{
			{ResourceIdentifier: role, ExpectedOwner: owner}, {ResourceIdentifier: role}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if err := ValidateExpectedOwners(c.configs); (err != nil) != c.wantErr {
				t.Errorf("err = %v, wantErr %v", err, c.wantErr)
			}
		})
	}
}
