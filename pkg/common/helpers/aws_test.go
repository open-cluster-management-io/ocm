package helpers

import (
	"testing"
)

func TestGetAwsAccountIdAndClusterName(t *testing.T) {
	cases := []struct {
		name              string
		clusterArn        string
		expectedAccountId string
		expectedCluster   string
		expectErr         bool
	}{
		{
			name:              "valid arn",
			clusterArn:        "arn:aws:eks:us-west-2:123456789012:cluster/hub-cluster",
			expectedAccountId: "123456789012",
			expectedCluster:   "hub-cluster",
		},
		{
			name:              "valid govcloud arn",
			clusterArn:        "arn:aws-us-gov:eks:us-gov-west-1:123456789012:cluster/hub-cluster",
			expectedAccountId: "123456789012",
			expectedCluster:   "hub-cluster",
		},
		{
			name:       "empty arn",
			clusterArn: "",
			expectErr:  true,
		},
		{
			name:       "malformed arn",
			clusterArn: "not-an-arn",
			expectErr:  true,
		},
		{
			name:       "non-eks service",
			clusterArn: "arn:aws:iam::123456789012:cluster/hub-cluster",
			expectErr:  true,
		},
		{
			name:       "empty partition",
			clusterArn: "arn::eks:us-west-2:123456789012:cluster/hub-cluster",
			expectErr:  true,
		},
		{
			name:       "empty region",
			clusterArn: "arn:aws:eks::123456789012:cluster/hub-cluster",
			expectErr:  true,
		},
		{
			name:       "empty partition and region",
			clusterArn: "arn::eks::123456789012:cluster/hub-cluster",
			expectErr:  true,
		},
		{
			name:       "cluster name with slash",
			clusterArn: "arn:aws:eks:us-west-2:123456789012:cluster/a/b",
			expectErr:  true,
		},
		{
			name:       "empty account id",
			clusterArn: "arn:aws:eks:us-west-2::cluster/hub-cluster",
			expectErr:  true,
		},
		{
			name:       "resource without cluster name",
			clusterArn: "arn:aws:eks:us-west-2:123456789012:cluster",
			expectErr:  true,
		},
		{
			name:       "resource with empty cluster name",
			clusterArn: "arn:aws:eks:us-west-2:123456789012:cluster/",
			expectErr:  true,
		},
		{
			name:       "non-cluster resource",
			clusterArn: "arn:aws:eks:us-west-2:123456789012:nodegroup/hub-cluster/ng/abc",
			expectErr:  true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			awsAccountId, clusterName, err := GetAwsAccountIdAndClusterName(c.clusterArn)
			if c.expectErr {
				if err == nil {
					t.Fatalf("expected an error, got accountId %q and clusterName %q", awsAccountId, clusterName)
				}
				if awsAccountId != "" || clusterName != "" {
					t.Errorf("expected empty values on error, got accountId %q and clusterName %q", awsAccountId, clusterName)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if awsAccountId != c.expectedAccountId {
				t.Errorf("expected accountId %q, but got %q", c.expectedAccountId, awsAccountId)
			}
			if clusterName != c.expectedCluster {
				t.Errorf("expected clusterName %q, but got %q", c.expectedCluster, clusterName)
			}
		})
	}
}

func TestGetAwsRegion(t *testing.T) {
	cases := []struct {
		name       string
		clusterArn string
		expected   string
	}{
		{
			name:       "valid arn",
			clusterArn: "arn:aws:eks:us-west-2:123456789012:cluster/hub-cluster",
			expected:   "us-west-2",
		},
		{
			name:       "valid govcloud arn",
			clusterArn: "arn:aws-us-gov:eks:us-gov-west-1:123456789012:cluster/hub-cluster",
			expected:   "us-gov-west-1",
		},
		{
			name:       "empty arn returns empty string instead of panicking",
			clusterArn: "",
			expected:   "",
		},
		{
			name:       "malformed arn returns empty string instead of panicking",
			clusterArn: "not-an-arn",
			expected:   "",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if region := GetAwsRegion(c.clusterArn); region != c.expected {
				t.Errorf("expected region %q, but got %q", c.expected, region)
			}
		})
	}
}

func TestGetAwsPartition(t *testing.T) {
	cases := []struct {
		name       string
		clusterArn string
		expected   string
	}{
		{
			name:       "commercial partition",
			clusterArn: "arn:aws:eks:us-west-2:123456789012:cluster/hub-cluster",
			expected:   "aws",
		},
		{
			name:       "govcloud partition",
			clusterArn: "arn:aws-us-gov:eks:us-gov-west-1:123456789012:cluster/hub-cluster",
			expected:   "aws-us-gov",
		},
		{
			name:       "iso partition",
			clusterArn: "arn:aws-iso:eks:us-iso-east-1:123456789012:cluster/hub-cluster",
			expected:   "aws-iso",
		},
		{
			name:       "iso-b partition",
			clusterArn: "arn:aws-iso-b:eks:us-isob-east-1:123456789012:cluster/hub-cluster",
			expected:   "aws-iso-b",
		},
		{
			name:       "china partition",
			clusterArn: "arn:aws-cn:eks:cn-north-1:123456789012:cluster/hub-cluster",
			expected:   "aws-cn",
		},
		{
			name:       "empty arn falls back to the commercial partition",
			clusterArn: "",
			expected:   "aws",
		},
		{
			name:       "malformed arn falls back to the commercial partition",
			clusterArn: "not-an-arn",
			expected:   "aws",
		},
		{
			name:       "arn with an empty partition falls back to the commercial partition",
			clusterArn: "arn::eks:us-west-2:123456789012:cluster/hub-cluster",
			expected:   "aws",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if partition := GetAwsPartition(c.clusterArn); partition != c.expected {
				t.Errorf("expected partition %q, but got %q", c.expected, partition)
			}
		})
	}
}

func TestBuildIamRoleArn(t *testing.T) {
	cases := []struct {
		name      string
		partition string
		accountId string
		roleName  string
		expected  string
	}{
		{
			name:      "commercial partition",
			partition: "aws",
			accountId: "123456789012",
			roleName:  "ocm-hub-role-suffix",
			expected:  "arn:aws:iam::123456789012:role/ocm-hub-role-suffix",
		},
		{
			name:      "govcloud partition",
			partition: "aws-us-gov",
			accountId: "123456789012",
			roleName:  "ocm-hub-role-suffix",
			expected:  "arn:aws-us-gov:iam::123456789012:role/ocm-hub-role-suffix",
		},
		{
			name:      "iso partition",
			partition: "aws-iso",
			accountId: "123456789012",
			roleName:  "hub-cluster_managed-cluster-identity-creator",
			expected:  "arn:aws-iso:iam::123456789012:role/hub-cluster_managed-cluster-identity-creator",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if roleArn := BuildIamRoleArn(c.partition, c.accountId, c.roleName); roleArn != c.expected {
				t.Errorf("expected role arn %q, but got %q", c.expected, roleArn)
			}
		})
	}
}
