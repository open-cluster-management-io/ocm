// Package ekstoken generates EKS bearer tokens the same way `aws eks get-token` does,
// so the awsirsa hub kubeconfig does not depend on the AWS CLI being present in the pod.
package ekstoken

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientauthv1 "k8s.io/client-go/pkg/apis/clientauthentication/v1"
	clientauthv1beta1 "k8s.io/client-go/pkg/apis/clientauthentication/v1beta1"
)

const (
	// TokenPrefix is the prefix EKS (aws-iam-authenticator) expects on STS-based bearer tokens.
	TokenPrefix = "k8s-aws-v1."
	// ClusterIDHeader binds the presigned request to one cluster, so a token minted for one
	// cluster is rejected by another.
	ClusterIDHeader = "x-k8s-aws-id"
	// RoleSessionName matches the AWS CLI, so CloudTrail entries look the same as before.
	RoleSessionName = "EKSGetTokenAuth"

	// presignExpirySeconds matches the AWS CLI. EKS itself accepts a token for 15 minutes
	// after signing, regardless of this value.
	presignExpirySeconds = "60"
	// tokenLifetime matches the AWS CLI: one minute shy of the 15 minutes EKS accepts,
	// so client-go refreshes before the server starts rejecting the token.
	tokenLifetime = 14 * time.Minute
)

// Token is an EKS bearer token and the time client-go should refresh it.
type Token struct {
	Token      string
	Expiration time.Time
}

// Generate returns an EKS bearer token for clusterName. If roleARN is not empty, the
// credentials in cfg are first used to assume that role.
func Generate(ctx context.Context, cfg aws.Config, clusterName, roleARN string, now func() time.Time) (*Token, error) {
	if clusterName == "" {
		return nil, fmt.Errorf("cluster name is required")
	}
	if now == nil {
		now = time.Now
	}

	if roleARN != "" {
		provider := stscreds.NewAssumeRoleProvider(sts.NewFromConfig(cfg), roleARN, func(o *stscreds.AssumeRoleOptions) {
			o.RoleSessionName = RoleSessionName
		})
		cfg = cfg.Copy()
		cfg.Credentials = aws.NewCredentialsCache(provider)
		// Resolve here so an AssumeRole failure is reported as such, not as a presign error.
		if _, err := cfg.Credentials.Retrieve(ctx); err != nil {
			return nil, fmt.Errorf("failed to assume role %q: %w", roleARN, err)
		}
	}

	signedAt := now()
	presignClient := sts.NewPresignClient(sts.NewFromConfig(cfg))
	presigned, err := presignClient.PresignGetCallerIdentity(ctx, &sts.GetCallerIdentityInput{},
		sts.WithPresignClientFromClientOptions(func(o *sts.Options) {
			o.APIOptions = append(o.APIOptions,
				smithyhttp.SetHeaderValue(ClusterIDHeader, clusterName),
				addPresignExpiry,
			)
		}),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to presign sts:GetCallerIdentity for cluster %q: %w", clusterName, err)
	}

	return &Token{
		Token:      TokenPrefix + base64.RawURLEncoding.EncodeToString([]byte(presigned.URL)),
		Expiration: signedAt.Add(tokenLifetime),
	}, nil
}

// addPresignExpiry sets X-Amz-Expires on the query string, where the v4 presigner reads it.
func addPresignExpiry(stack *middleware.Stack) error {
	return stack.Build.Add(middleware.BuildMiddlewareFunc("eksTokenPresignExpiry",
		func(ctx context.Context, in middleware.BuildInput, next middleware.BuildHandler) (
			middleware.BuildOutput, middleware.Metadata, error) {
			req, ok := in.Request.(*smithyhttp.Request)
			if !ok {
				return middleware.BuildOutput{}, middleware.Metadata{}, fmt.Errorf("unexpected request type %T", in.Request)
			}
			query := req.URL.Query()
			query.Set("X-Amz-Expires", presignExpirySeconds)
			req.URL.RawQuery = query.Encode()
			return next.HandleBuild(ctx, in)
		}), middleware.After)
}

// execInfo is the part of KUBERNETES_EXEC_INFO this helper needs.
type execInfo struct {
	APIVersion string `json:"apiVersion"`
}

// ExecCredential renders t as an ExecCredential in the API version client-go asked for in
// KUBERNETES_EXEC_INFO (execInfoEnv), defaulting to v1beta1 like the AWS CLI.
func ExecCredential(t *Token, execInfoEnv string) ([]byte, error) {
	apiVersion := clientauthv1beta1.SchemeGroupVersion.String()
	if execInfoEnv != "" {
		info := execInfo{}
		if err := json.Unmarshal([]byte(execInfoEnv), &info); err != nil {
			return nil, fmt.Errorf("failed to parse KUBERNETES_EXEC_INFO: %w", err)
		}
		if info.APIVersion != "" {
			apiVersion = info.APIVersion
		}
	}

	expiration := metav1.NewTime(t.Expiration.UTC())
	switch apiVersion {
	case clientauthv1.SchemeGroupVersion.String():
		return json.Marshal(&clientauthv1.ExecCredential{
			TypeMeta: metav1.TypeMeta{APIVersion: apiVersion, Kind: "ExecCredential"},
			Status:   &clientauthv1.ExecCredentialStatus{Token: t.Token, ExpirationTimestamp: &expiration},
		})
	case clientauthv1beta1.SchemeGroupVersion.String():
		return json.Marshal(&clientauthv1beta1.ExecCredential{
			TypeMeta: metav1.TypeMeta{APIVersion: apiVersion, Kind: "ExecCredential"},
			Status:   &clientauthv1beta1.ExecCredentialStatus{Token: t.Token, ExpirationTimestamp: &expiration},
		})
	default:
		return nil, fmt.Errorf("unsupported ExecCredential apiVersion %q in KUBERNETES_EXEC_INFO", apiVersion)
	}
}
