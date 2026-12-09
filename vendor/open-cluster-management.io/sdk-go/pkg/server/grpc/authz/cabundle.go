package authz

import (
	"context"
	"fmt"

	"open-cluster-management.io/sdk-go/pkg/server/grpc/authn"
	pbv1 "open-cluster-management.io/sdk-go/pkg/server/grpc/protobuf/v1"
)

// CABundleAuthorizer allows authenticated clients to read the public CA bundle.
type CABundleAuthorizer struct{}

var _ UnaryAuthorizer = (*CABundleAuthorizer)(nil)

func NewCABundleAuthorizer() *CABundleAuthorizer {
	return &CABundleAuthorizer{}
}

func (a *CABundleAuthorizer) AuthorizeRequest(
	ctx context.Context,
	req any,
) (Decision, context.Context, error) {
	pReq, ok := req.(*pbv1.GetCABundleRequest)
	if !ok {
		return DecisionNoOpinion, ctx, nil
	}
	if pReq == nil {
		return DecisionDeny, ctx, fmt.Errorf("missing CA bundle request")
	}

	if user, ok := ctx.Value(authn.ContextUserKey).(string); ok && user != "" {
		return DecisionAllow, ctx, nil
	}
	if groups, ok := ctx.Value(authn.ContextGroupsKey).([]string); ok && len(groups) > 0 {
		return DecisionAllow, ctx, nil
	}

	return DecisionDeny, ctx, fmt.Errorf("unauthenticated request for CA bundle")
}
