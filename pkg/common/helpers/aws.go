package helpers

import (
	"crypto/md5" // #nosec G501
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws/arn"
)

// DefaultAwsPartition is the AWS commercial partition. It is used as a fallback when a
// cluster ARN carries no parsable partition.
const DefaultAwsPartition = "aws"

// GetAwsAccountIdAndClusterName parses the aws accountId and cluster-name from an EKS clusterArn
// e.g. if clusterArn is arn:aws:eks:us-west-2:123456789012:cluster/hub-cluster1
// accountId is 123456789012 and clusterName is hub-cluster1.
// An error is returned when clusterArn is not an EKS cluster ARN, so callers never act on
// empty identifiers derived from malformed input.
func GetAwsAccountIdAndClusterName(clusterArn string) (string, string, error) {
	parsedArn, err := arn.Parse(clusterArn)
	if err != nil {
		return "", "", fmt.Errorf("invalid EKS cluster ARN %q: %w", clusterArn, err)
	}
	if parsedArn.Partition == "" {
		return "", "", fmt.Errorf("invalid EKS cluster ARN %q: partition is empty", clusterArn)
	}
	if parsedArn.Service != "eks" {
		return "", "", fmt.Errorf("invalid EKS cluster ARN %q: service is %q, expected \"eks\"", clusterArn, parsedArn.Service)
	}
	if parsedArn.Region == "" {
		return "", "", fmt.Errorf("invalid EKS cluster ARN %q: region is empty", clusterArn)
	}
	if parsedArn.AccountID == "" {
		return "", "", fmt.Errorf("invalid EKS cluster ARN %q: account id is empty", clusterArn)
	}
	resourceType, clusterName, found := strings.Cut(parsedArn.Resource, "/")
	if !found || resourceType != "cluster" || clusterName == "" || strings.Contains(clusterName, "/") {
		return "", "", fmt.Errorf("invalid EKS cluster ARN %q: resource must be cluster/<name>", clusterArn)
	}
	return parsedArn.AccountID, clusterName, nil
}

// GetAwsRegion Parses aws region from clusterArn
// e.g. if clusterArn is arn:aws:eks:us-west-2:123456789012:cluster/hub-cluster1
// awsRegion is us-west-2.
// When clusterArn does not parse, an empty string is returned instead of panicking so a
// malformed ARN cannot crash the controller.
func GetAwsRegion(clusterArn string) string {
	parsedArn, err := arn.Parse(clusterArn)
	if err != nil {
		return ""
	}
	return parsedArn.Region
}

// GetAwsPartition parses the aws partition from clusterArn.
// e.g. if clusterArn is arn:aws-us-gov:eks:us-gov-west-1:123456789012:cluster/hub-cluster1
// the partition is aws-us-gov.
// Every ARN the operator derives from a cluster ARN has to stay in that same partition,
// otherwise IAM and EKS calls fail outside the commercial partition. When clusterArn does
// not parse, fall back to the commercial partition so existing deployments are unaffected.
func GetAwsPartition(clusterArn string) string {
	parsedArn, err := arn.Parse(clusterArn)
	if err != nil || parsedArn.Partition == "" {
		return DefaultAwsPartition
	}
	return parsedArn.Partition
}

// BuildIamRoleArn builds an IAM role ARN in the given partition.
// IAM is a global service, so the region section of the ARN is always empty.
func BuildIamRoleArn(partition string, awsAccountId string, roleName string) string {
	return arn.ARN{
		Partition: partition,
		Service:   "iam",
		AccountID: awsAccountId,
		Resource:  "role/" + roleName,
	}.String()
}

func Md5HashSuffix(hubClusterAccountId string, hubClusterName string, managedClusterAccountId string, managedClusterName string) string {
	hash := md5.Sum([]byte(strings.Join([]string{hubClusterAccountId, hubClusterName, managedClusterAccountId, managedClusterName}, "#"))) // #nosec G401
	return hex.EncodeToString(hash[:])
}
