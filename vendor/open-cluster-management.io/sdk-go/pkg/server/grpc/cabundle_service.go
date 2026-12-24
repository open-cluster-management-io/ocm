package grpc

import (
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pbv1 "open-cluster-management.io/sdk-go/pkg/server/grpc/protobuf/v1"
)

type cabundleService struct {
	pbv1.UnimplementedCABundleServiceServer
	watcher *CABundleWatcher
}

func (s *cabundleService) GetCABundle(
	_ context.Context,
	req *pbv1.GetCABundleRequest,
) (*pbv1.GetCABundleResponse, error) {
	caBundle, hash := s.watcher.CABundle()
	if len(caBundle) == 0 || hash == "" {
		return nil, status.Error(codes.Unavailable, "CA bundle is unavailable")
	}

	if req.GetIfNoneMatch() != "" && req.GetIfNoneMatch() == hash {
		return &pbv1.GetCABundleResponse{
			Unchanged: true,
			Hash:      hash,
		}, nil
	}

	return &pbv1.GetCABundleResponse{
		CaBundle: caBundle,
		Hash:     hash,
	}, nil
}
