package helper

import (
	"fmt"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"

	workapiv1 "open-cluster-management.io/api/work/v1"
)

func TestFindExpectedOwner(t *testing.T) {
	owner := &workapiv1.ExpectedOwner{AnnotationKey: "example.com/owner", Value: "cluster-a/addon",
		AdoptionPolicy: workapiv1.ExpectedOwnerAdoptionPolicyNone}
	undefaulted := &workapiv1.ExpectedOwner{AnnotationKey: owner.AnnotationKey, Value: owner.Value}
	other := &workapiv1.ExpectedOwner{AnnotationKey: "example.com/owner", Value: "cluster-b/addon"}
	adopt := &workapiv1.ExpectedOwner{AnnotationKey: "example.com/owner", Value: "cluster-a/addon",
		AdoptionPolicy: workapiv1.ExpectedOwnerAdoptionPolicyAdoptIfUnannotated}
	meta := workapiv1.ManifestResourceMeta{Group: "rbac.authorization.k8s.io", Resource: "clusterroles", Name: "addon-role"}
	exact := workapiv1.ResourceIdentifier{Group: "rbac.authorization.k8s.io", Resource: "clusterroles", Name: "addon-role"}
	wildcard := workapiv1.ResourceIdentifier{Group: "rbac.authorization.k8s.io", Resource: "clusterroles", Name: "addon-*"}
	ssa := &workapiv1.UpdateStrategy{Type: workapiv1.UpdateStrategyTypeServerSideApply}

	cases := []struct {
		name    string
		configs []workapiv1.ManifestConfigOption
		want    *workapiv1.ExpectedOwner
		wantErr bool
	}{
		{name: "no configs"},
		{
			name:    "matching config without expectedOwner",
			configs: []workapiv1.ManifestConfigOption{{ResourceIdentifier: exact, UpdateStrategy: ssa}},
		},
		{
			name:    "exact config",
			configs: []workapiv1.ManifestConfigOption{{ResourceIdentifier: exact, ExpectedOwner: owner}},
			want:    owner,
		},
		{
			name: "exact config after a wildcard config without expectedOwner",
			configs: []workapiv1.ManifestConfigOption{
				{ResourceIdentifier: wildcard, UpdateStrategy: ssa},
				{ResourceIdentifier: exact, ExpectedOwner: owner},
			},
			want: owner,
		},
		{
			name: "config for another resource is ignored",
			configs: []workapiv1.ManifestConfigOption{{ResourceIdentifier: workapiv1.ResourceIdentifier{
				Group: "rbac.authorization.k8s.io", Resource: "clusterroles", Name: "other"}, ExpectedOwner: other}},
		},
		{
			name:    "wildcard name with expectedOwner",
			configs: []workapiv1.ManifestConfigOption{{ResourceIdentifier: wildcard, ExpectedOwner: owner}},
			wantErr: true,
		},
		{
			name: "two configs with the same expectedOwner",
			configs: []workapiv1.ManifestConfigOption{
				{ResourceIdentifier: exact, ExpectedOwner: owner},
				{ResourceIdentifier: exact, ExpectedOwner: owner.DeepCopy()},
			},
			wantErr: true,
		},
		{
			name: "two configs with different expectedOwners",
			configs: []workapiv1.ManifestConfigOption{
				{ResourceIdentifier: exact, ExpectedOwner: owner},
				{ResourceIdentifier: exact, ExpectedOwner: other},
			},
			wantErr: true,
		},
		{
			name:    "adoptionPolicy that was not defaulted is None",
			configs: []workapiv1.ManifestConfigOption{{ResourceIdentifier: exact, ExpectedOwner: undefaulted}},
			want:    owner,
		},
		{
			name: "same expectedOwner with and without the defaulted adoptionPolicy",
			configs: []workapiv1.ManifestConfigOption{
				{ResourceIdentifier: exact, ExpectedOwner: undefaulted},
				{ResourceIdentifier: exact, ExpectedOwner: owner},
			},
			wantErr: true,
		},
		{
			name: "empty value",
			configs: []workapiv1.ManifestConfigOption{{ResourceIdentifier: exact,
				ExpectedOwner: &workapiv1.ExpectedOwner{AnnotationKey: "example.com/owner"}}},
			wantErr: true,
		},
		{
			name: "identifier with resource *",
			configs: []workapiv1.ManifestConfigOption{{ResourceIdentifier: workapiv1.ResourceIdentifier{
				Group: "rbac.authorization.k8s.io", Resource: "*", Name: "addon-role"}, ExpectedOwner: owner}},
			wantErr: true,
		},
		{
			name: "identifier without a name",
			configs: []workapiv1.ManifestConfigOption{{ResourceIdentifier: workapiv1.ResourceIdentifier{
				Group: "rbac.authorization.k8s.io", Resource: "clusterroles"}, ExpectedOwner: owner}},
			wantErr: true,
		},
		{
			name: "invalid config for another resource: AdoptIfUnannotated with a namespace field",
			configs: []workapiv1.ManifestConfigOption{
				{ResourceIdentifier: exact, ExpectedOwner: owner},
				{ResourceIdentifier: workapiv1.ResourceIdentifier{Resource: "namespaces", Namespace: "addon-ns", Name: "addon-ns"},
					ExpectedOwner: adopt},
			},
			wantErr: true,
		},
		{
			name: "invalid config for another resource: AdoptIfUnannotated in another group",
			configs: []workapiv1.ManifestConfigOption{{ResourceIdentifier: workapiv1.ResourceIdentifier{
				Group: "example.com", Resource: "namespaces", Name: "addon-ns"}, ExpectedOwner: adopt}},
			wantErr: true,
		},
		{
			name: "invalid config for another resource: empty value",
			configs: []workapiv1.ManifestConfigOption{{ResourceIdentifier: workapiv1.ResourceIdentifier{
				Group: "rbac.authorization.k8s.io", Resource: "clusterroles", Name: "other"},
				ExpectedOwner: &workapiv1.ExpectedOwner{AnnotationKey: "example.com/owner"}}},
			wantErr: true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if err := ValidateExpectedOwners(c.configs); (err != nil) != c.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, c.wantErr)
			}
			if c.wantErr {
				return
			}
			got := FindExpectedOwner(meta, c.configs)
			if (got == nil) != (c.want == nil) || (got != nil && *got != *c.want) {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}

func TestValidateExpectedOwner(t *testing.T) {
	const adopt = workapiv1.ExpectedOwnerAdoptionPolicyAdoptIfUnannotated
	role := workapiv1.ResourceIdentifier{Group: "rbac.authorization.k8s.io", Resource: "clusterroles", Name: "addon-role"}
	namespace := workapiv1.ResourceIdentifier{Resource: "namespaces", Name: "addon-ns"}
	owner := func(key, value string, policy workapiv1.ExpectedOwnerAdoptionPolicy) workapiv1.ExpectedOwner {
		return workapiv1.ExpectedOwner{AnnotationKey: key, Value: value, AdoptionPolicy: policy}
	}
	valid := owner("example.com/owner", "a", "")

	cases := []struct {
		name    string
		id      workapiv1.ResourceIdentifier
		owner   workapiv1.ExpectedOwner
		wantErr string
	}{
		{name: "no adoptionPolicy", id: role, owner: valid},
		{name: "None", id: role, owner: owner("example.com/owner", "a", workapiv1.ExpectedOwnerAdoptionPolicyNone)},
		{name: "AdoptIfUnannotated on a Namespace", id: namespace, owner: owner("example.com/owner", "a", adopt)},
		{name: "key without a prefix", id: role, owner: owner("owner", "a", "")},
		{name: "63-character key name", id: role, owner: owner(strings.Repeat("a", 63), "a", "")},
		{name: "64-character key name", id: role, owner: owner(strings.Repeat("a", 64), "a", ""), wantErr: "annotationKey"},
		{name: "empty key", id: role, owner: owner("", "a", ""), wantErr: "annotationKey"},
		{name: "key with an empty prefix", id: role, owner: owner("/owner", "a", ""), wantErr: "annotationKey"},
		{name: "key with an uppercase prefix", id: role, owner: owner("Example.com/owner", "a", ""), wantErr: "annotationKey"},
		{name: "key with a space", id: role, owner: owner("bad key", "a", ""), wantErr: "annotationKey"},
		{name: "empty value", id: role, owner: owner("example.com/owner", "", ""), wantErr: "value"},
		{name: "unknown adoptionPolicy", id: namespace, owner: owner("example.com/owner", "a", "Always"), wantErr: "adoptionPolicy"},
		{name: "AdoptIfUnannotated on another resource", id: role, owner: owner("example.com/owner", "a", adopt),
			wantErr: "adoptionPolicy"},
		{name: "AdoptIfUnannotated on namespaces of another group", wantErr: "adoptionPolicy",
			id:    workapiv1.ResourceIdentifier{Group: "example.com", Resource: "namespaces", Name: "addon-ns"},
			owner: owner("example.com/owner", "a", adopt)},
		{name: "AdoptIfUnannotated with a namespace field", wantErr: "adoptionPolicy",
			id:    workapiv1.ResourceIdentifier{Resource: "namespaces", Namespace: "addon-ns", Name: "addon-ns"},
			owner: owner("example.com/owner", "a", adopt)},
		{name: "no resource", id: workapiv1.ResourceIdentifier{Name: "a"}, owner: valid, wantErr: "resourceIdentifier"},
		{name: "resource *", id: workapiv1.ResourceIdentifier{Resource: "*", Name: "a"}, owner: valid, wantErr: "resourceIdentifier"},
		{name: "no name", id: workapiv1.ResourceIdentifier{Resource: "configmaps"}, owner: valid, wantErr: "resourceIdentifier"},
		{name: "wildcard group", id: workapiv1.ResourceIdentifier{Group: "*", Resource: "clusterroles", Name: "a"},
			owner: valid, wantErr: "wildcards"},
		{name: "partial wildcard resource", id: workapiv1.ResourceIdentifier{
			Group: "rbac.authorization.k8s.io", Resource: "clusterrole*", Name: "a"}, owner: valid, wantErr: "wildcards"},
		{name: "wildcard name", id: workapiv1.ResourceIdentifier{Resource: "configmaps", Name: "a*"}, owner: valid, wantErr: "wildcards"},
		{name: "wildcard namespace", id: workapiv1.ResourceIdentifier{Resource: "configmaps", Namespace: "*", Name: "a"},
			owner: valid, wantErr: "wildcards"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := ValidateExpectedOwner(c.id, c.owner)
			if c.wantErr == "" && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)) {
				t.Fatalf("err = %v, want it to contain %q", err, c.wantErr)
			}
		})
	}
}

func TestValidateExpectedOwners(t *testing.T) {
	owner := &workapiv1.ExpectedOwner{AnnotationKey: "example.com/owner", Value: "cluster-a/addon"}
	role := workapiv1.ResourceIdentifier{Group: "rbac.authorization.k8s.io", Resource: "clusterroles", Name: "addon-role"}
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
		configs []workapiv1.ManifestConfigOption
		wantErr bool
	}{
		{name: "no expectedOwner", configs: []workapiv1.ManifestConfigOption{{ResourceIdentifier: workapiv1.ResourceIdentifier{
			Resource: "configmaps", Namespace: "*", Name: "*"}}}},
		{name: "exact identifier", configs: []workapiv1.ManifestConfigOption{{ResourceIdentifier: role, ExpectedOwner: owner}}},
		{name: "wildcard name", wantErr: true, configs: []workapiv1.ManifestConfigOption{{ResourceIdentifier: workapiv1.ResourceIdentifier{
			Group: "rbac.authorization.k8s.io", Resource: "clusterroles", Name: "addon-*"}, ExpectedOwner: owner}}},
		{name: "wildcard namespace", wantErr: true, configs: []workapiv1.ManifestConfigOption{{ResourceIdentifier: workapiv1.ResourceIdentifier{
			Resource: "configmaps", Namespace: "*", Name: "settings"}, ExpectedOwner: owner}}},
		{name: "same resource twice", wantErr: true, configs: []workapiv1.ManifestConfigOption{
			{ResourceIdentifier: role, ExpectedOwner: owner}, {ResourceIdentifier: role, ExpectedOwner: owner}}},
		{name: "253-character annotationKey prefix", configs: []workapiv1.ManifestConfigOption{{ResourceIdentifier: role,
			ExpectedOwner: &workapiv1.ExpectedOwner{AnnotationKey: prefix(253) + "/owner", Value: "cluster-a/addon"}}}},
		{name: "254-character annotationKey prefix", wantErr: true, configs: []workapiv1.ManifestConfigOption{{ResourceIdentifier: role,
			ExpectedOwner: &workapiv1.ExpectedOwner{AnnotationKey: prefix(254) + "/owner", Value: "cluster-a/addon"}}}},
		{name: "empty value", wantErr: true, configs: []workapiv1.ManifestConfigOption{{ResourceIdentifier: role,
			ExpectedOwner: &workapiv1.ExpectedOwner{AnnotationKey: "example.com/owner"}}}},
		{name: "AdoptIfUnannotated on a resource other than a Namespace", wantErr: true, configs: []workapiv1.ManifestConfigOption{{
			ResourceIdentifier: role, ExpectedOwner: &workapiv1.ExpectedOwner{AnnotationKey: "example.com/owner", Value: "cluster-a/addon",
				AdoptionPolicy: workapiv1.ExpectedOwnerAdoptionPolicyAdoptIfUnannotated}}}},
		{name: "same resource with and without expectedOwner", configs: []workapiv1.ManifestConfigOption{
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

func TestTruncate(t *testing.T) {
	cases := []struct{ in, want string }{
		{in: "short", want: "short"},
		{in: "0123456789", want: "0123456789"},
		{in: "0123456789a", want: "0123456..."},
		// Ten characters, but 30 bytes.
		{in: strings.Repeat("世", 10), want: strings.Repeat("世", 10)},
		{in: strings.Repeat("世", 11), want: strings.Repeat("世", 7) + "..."},
	}
	for _, c := range cases {
		if got := Truncate(c.in, 10); got != c.want {
			t.Errorf("Truncate(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestExpectedOwnerHash(t *testing.T) {
	a := ExpectedOwnerHash(workapiv1.ExpectedOwner{AnnotationKey: "k", Value: "cluster-a/addon"}, "manager")
	if a != ExpectedOwnerHash(workapiv1.ExpectedOwner{AnnotationKey: "k", Value: "cluster-a/addon",
		AdoptionPolicy: workapiv1.ExpectedOwnerAdoptionPolicyAdoptIfUnannotated}, "manager") {
		t.Error("the adoption policy must not change the hash")
	}
	if a == ExpectedOwnerHash(workapiv1.ExpectedOwner{AnnotationKey: "k", Value: "cluster-b/addon"}, "manager") {
		t.Error("different owners must have different hashes")
	}
	if a == ExpectedOwnerHash(workapiv1.ExpectedOwner{AnnotationKey: "k", Value: "cluster-a/addon"}, "other") {
		t.Error("different field managers must have different hashes")
	}
	if len(a) != 32 {
		t.Errorf("len = %d, want 32", len(a))
	}
}

func TestValidateExpectedOwnerTargets(t *testing.T) {
	owner := &workapiv1.ExpectedOwner{AnnotationKey: "example.com/owner", Value: "a"}
	config := func(resource, namespace, name string) workapiv1.ManifestConfigOption {
		return workapiv1.ManifestConfigOption{ExpectedOwner: owner,
			ResourceIdentifier: workapiv1.ResourceIdentifier{Resource: resource, Namespace: namespace, Name: name}}
	}
	metaOf := func(group, resource, kind, namespace, name string) workapiv1.ManifestResourceMeta {
		return workapiv1.ManifestResourceMeta{Group: group, Version: "v1", Kind: kind, Resource: resource, Namespace: namespace, Name: name}
	}
	manifest := func(apiVersion, kind, namespace, name, owner string) workapiv1.Manifest {
		return workapiv1.Manifest{RawExtension: runtime.RawExtension{Raw: []byte(fmt.Sprintf(
			`{"apiVersion":%q,"kind":%q,"metadata":{"namespace":%q,"name":%q,"annotations":{"example.com/owner":%q}}}`,
			apiVersion, kind, namespace, name, owner))}}
	}
	owned := manifest("v1", "ConfigMap", "ns1", "n1", "a")
	first := metaOf("", "configmaps", "ConfigMap", "ns1", "n1")
	matching := config("configmaps", "ns1", "n1")
	cases := []struct {
		name      string
		config    workapiv1.ManifestConfigOption
		manifests []workapiv1.Manifest
		metas     []workapiv1.ManifestResourceMeta
		wantErr   bool
	}{
		{name: "matches", config: matching, manifests: []workapiv1.Manifest{owned}, metas: []workapiv1.ManifestResourceMeta{first}},
		{name: "namespace is missing", config: config("configmaps", "", "n1"),
			manifests: []workapiv1.Manifest{owned}, metas: []workapiv1.ManifestResourceMeta{first}, wantErr: true},
		{name: "namespace is wrong, second manifest", config: config("configmaps", "ns2", "n1"),
			manifests: []workapiv1.Manifest{manifest("v1", "Secret", "ns1", "n1", "a"), owned},
			metas:     []workapiv1.ManifestResourceMeta{metaOf("", "secrets", "Secret", "ns1", "n1"), first}, wantErr: true},
		{name: "group is missing", config: config("deployments", "ns1", "n1"),
			manifests: []workapiv1.Manifest{manifest("apps/v1", "Deployment", "ns1", "n1", "a")},
			metas:     []workapiv1.ManifestResourceMeta{metaOf("apps", "deployments", "Deployment", "ns1", "n1")}, wantErr: true},
		{name: "namespace of a cluster-scoped resource", config: config("clusterroles", "ns1", "n1"),
			manifests: []workapiv1.Manifest{manifest("v1", "ClusterRole", "ns1", "n1", "a")},
			metas:     []workapiv1.ManifestResourceMeta{metaOf("", "clusterroles", "ClusterRole", "", "n1")}, wantErr: true},
		{name: "namespace is missing, and a kind doesn't exist yet", config: config("configmaps", "", "n1"),
			manifests: []workapiv1.Manifest{manifest("v1", "Custom", "ns1", "n1", "a"), owned},
			metas:     []workapiv1.ManifestResourceMeta{metaOf("", "", "Custom", "ns1", "n1"), first}, wantErr: true},
		{name: "config of another Work, and an annotated manifest that needs no check", config: config("configmaps", "ns1", "elsewhere"),
			manifests: []workapiv1.Manifest{owned}, metas: []workapiv1.ManifestResourceMeta{first}},
		{name: "manifest with another owner value", config: config("configmaps", "", "n1"),
			manifests: []workapiv1.Manifest{manifest("v1", "ConfigMap", "ns1", "n1", "b")}, metas: []workapiv1.ManifestResourceMeta{first}},
		{name: "meta of a manifest that the spec no longer has", config: config("configmaps", "ns2", "n1"),
			manifests: []workapiv1.Manifest{manifest("v1", "ConfigMap", "ns2", "n1", "a")}, metas: []workapiv1.ManifestResourceMeta{first}},
		{name: "undecodable manifest", config: config("configmaps", "", "n1"),
			manifests: []workapiv1.Manifest{{RawExtension: runtime.RawExtension{Raw: []byte("{")}}}, metas: []workapiv1.ManifestResourceMeta{first}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			spec := workapiv1.ManifestWorkSpec{ManifestConfigs: []workapiv1.ManifestConfigOption{c.config},
				Workload: workapiv1.ManifestsTemplate{Manifests: c.manifests}}
			if err := ValidateExpectedOwnerTargets(spec, c.metas); (err != nil) != c.wantErr {
				t.Errorf("err = %v, want an error: %v", err, c.wantErr)
			}
		})
	}
}
