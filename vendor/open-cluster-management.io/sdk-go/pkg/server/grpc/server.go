package grpc

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"os"

	grpcprom "github.com/grpc-ecosystem/go-grpc-middleware/providers/prometheus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/util/errors"
	k8smetrics "k8s.io/component-base/metrics"
	"k8s.io/klog/v2"
	"k8s.io/klog/v2/textlogger"
	"sigs.k8s.io/controller-runtime/pkg/certwatcher"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"open-cluster-management.io/sdk-go/pkg/server/grpc/authn"
	"open-cluster-management.io/sdk-go/pkg/server/grpc/authz"
	"open-cluster-management.io/sdk-go/pkg/server/grpc/metrics"
)

type GRPCServer struct {
	options           *GRPCServerOptions
	extraMetrics      []k8smetrics.Registerable
	registerFuncs     []func(*grpc.Server)
	authenticators    []authn.Authenticator
	unaryAuthorizers  []authz.UnaryAuthorizer
	streamAuthorizers []authz.StreamAuthorizer
	// creds, when set, replaces the TLS setup from TLSCertFile, TLSKeyFile and ClientCAFile.
	creds       credentials.TransportCredentials
	extraUnary  []grpc.UnaryServerInterceptor
	extraStream []grpc.StreamServerInterceptor
}

func NewGRPCServer(opt *GRPCServerOptions) *GRPCServer {
	return &GRPCServer{
		options: opt,
	}
}

func (b *GRPCServer) WithRegisterFunc(registerFunc func(*grpc.Server)) *GRPCServer {
	b.registerFuncs = append(b.registerFuncs, registerFunc)
	return b
}

func (b *GRPCServer) WithExtraMetrics(metrics ...k8smetrics.Registerable) *GRPCServer {
	b.extraMetrics = append(b.extraMetrics, metrics...)
	return b
}

func (b *GRPCServer) WithAuthenticator(authenticator authn.Authenticator) *GRPCServer {
	b.authenticators = append(b.authenticators, authenticator)
	return b
}

func (b *GRPCServer) WithUnaryAuthorizer(authorizer authz.UnaryAuthorizer) *GRPCServer {
	b.unaryAuthorizers = append(b.unaryAuthorizers, authorizer)
	return b
}

func (b *GRPCServer) WithStreamAuthorizer(authorizer authz.StreamAuthorizer) *GRPCServer {
	b.streamAuthorizers = append(b.streamAuthorizers, authorizer)
	return b
}

// WithTransportCredentials makes the server use creds instead of building TLS from
// TLSCertFile, TLSKeyFile and ClientCAFile. The TLS version and cipher options don't apply
// then; creds own the TLS config. The SPIFFE listener uses this with credentials from the
// Workload API.
func (b *GRPCServer) WithTransportCredentials(creds credentials.TransportCredentials) *GRPCServer {
	b.creds = creds
	return b
}

// WithInterceptors appends interceptors that run after authentication and authorization.
func (b *GRPCServer) WithInterceptors(unary []grpc.UnaryServerInterceptor, stream []grpc.StreamServerInterceptor) *GRPCServer {
	b.extraUnary = append(b.extraUnary, unary...)
	b.extraStream = append(b.extraStream, stream...)
	return b
}

func (b *GRPCServer) Run(ctx context.Context) error {
	if err := b.options.Validate(); err != nil {
		return err
	}

	var grpcServerOptions []grpc.ServerOption
	grpcServerOptions = append(grpcServerOptions, grpc.MaxRecvMsgSize(b.options.MaxReceiveMessageSize))
	grpcServerOptions = append(grpcServerOptions, grpc.MaxSendMsgSize(b.options.MaxSendMessageSize))
	grpcServerOptions = append(grpcServerOptions, grpc.MaxConcurrentStreams(b.options.MaxConcurrentStreams))
	grpcServerOptions = append(grpcServerOptions, grpc.ConnectionTimeout(b.options.ConnectionTimeout))
	grpcServerOptions = append(grpcServerOptions, grpc.WriteBufferSize(b.options.WriteBufferSize))
	grpcServerOptions = append(grpcServerOptions, grpc.ReadBufferSize(b.options.ReadBufferSize))
	grpcServerOptions = append(grpcServerOptions, grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
		MinTime:             b.options.ClientMinPingInterval,
		PermitWithoutStream: b.options.PermitPingWithoutStream,
	}))
	grpcServerOptions = append(grpcServerOptions, grpc.KeepaliveParams(keepalive.ServerParameters{
		MaxConnectionAge: b.options.MaxConnectionAge,
		Time:             b.options.ServerPingInterval,
		Timeout:          b.options.ServerPingTimeout,
	}))

	creds := b.creds
	if creds == nil {
		var err error
		if creds, err = b.certFileCredentials(ctx); err != nil {
			return err
		}
	}
	grpcServerOptions = append(grpcServerOptions, grpc.Creds(creds))

	// append the stats handler for metrics
	grpcServerOptions = append(grpcServerOptions, grpc.StatsHandler(metrics.NewGRPCMetricsHandler()))

	// init prometheus middleware for grpc server
	promMiddleware := grpcprom.NewServerMetrics(
		// enable grpc handling time histogram to measure latency distributions of RPCs
		grpcprom.WithServerHandlingTimeHistogram(
			grpcprom.WithHistogramBuckets(k8smetrics.ExponentialBuckets(10e-7, 10, 10)),
		),
	)

	grpcServerOptions = append(grpcServerOptions,
		grpc.ChainUnaryInterceptor(append([]grpc.UnaryServerInterceptor{
			metrics.NewGRPCMetricsUnaryInterceptor(promMiddleware),
			newAuthnUnaryInterceptor(b.authenticators...),
			newAuthzUnaryInterceptor(b.unaryAuthorizers...),
		}, b.extraUnary...)...),
		grpc.ChainStreamInterceptor(append([]grpc.StreamServerInterceptor{
			metrics.NewGRPCMetricsStreamInterceptor(promMiddleware),
			newAuthnStreamInterceptor(b.authenticators...),
			newAuthzStreamInterceptor(b.streamAuthorizers),
		}, b.extraStream...)...))

	grpcServer := grpc.NewServer(grpcServerOptions...)
	// register all the general grpc server metrics
	metrics.RegisterGRPCMetrics(promMiddleware, b.extraMetrics...)
	// initialize grpc server metrics with appropriate value.
	promMiddleware.InitializeMetrics(grpcServer)

	for _, r := range b.registerFuncs {
		r(grpcServer)
	}

	// Start gRPC server
	logger := klog.FromContext(ctx)
	addr := ":" + b.options.ServerBindPort
	lis, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("failed to listen: %v", err)
	}
	logger.Info("Starting gRPC server", "addr", lis.Addr().String())

	serveErrCh := make(chan error, 1)
	go func() {
		if err := grpcServer.Serve(lis); err != nil {
			serveErrCh <- fmt.Errorf("failed to serve gRPC server: %w", err)
		} else {
			serveErrCh <- nil
		}
	}()

	select {
	case <-ctx.Done():
		logger.Info("Shutting down gRPC server")
		grpcServer.GracefulStop()
		return nil
	case err := <-serveErrCh:
		// If Serve returns early with error, surface it
		return err
	}
}

// certFileCredentials builds TLS from TLSCertFile and TLSKeyFile, reloaded by a certificate
// watcher, and an optional ClientCAFile.
func (b *GRPCServer) certFileCredentials(ctx context.Context) (credentials.TransportCredentials, error) {
	// Set textlogger with verbosity level 4 for controller-runtime logging
	log.SetLogger(textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(4))))
	// Serve with TLS - use certwatcher for dynamic certificate reloading
	certWatcher, err := certwatcher.New(b.options.TLSCertFile, b.options.TLSKeyFile)
	if err != nil {
		return nil, fmt.Errorf("failed to create certificate watcher: %v", err)
	}

	// Configure watch interval from options (default is 1 minute, configurable via --grpc-cert-watch-interval flag or YAML config)
	certWatcher.WithWatchInterval(b.options.CertWatchInterval)

	// This uses fsnotify for immediate detection + polling fallback
	go runCertWatcher(ctx, certWatcher)

	tlsConfig := &tls.Config{
		// Use GetCertificate callback from certwatcher
		// This allows dynamic certificate reloading on each TLS handshake
		GetCertificate: certWatcher.GetCertificate,
		MinVersion:     b.options.tlsMinVersion,
		MaxVersion:     b.options.tlsMaxVersion,
	}

	// TLS 1.3 cipher suites are not configurable in Go — only set for TLS 1.2 and below.
	if len(b.options.cipherSuiteIDs) > 0 && b.options.tlsMinVersion < tls.VersionTLS13 {
		tlsConfig.CipherSuites = b.options.cipherSuiteIDs
	}

	// Named groups (key exchange groups) restrict the groups offered for the
	// handshake; the Go runtime ignores groups it does not support.
	if len(b.options.curveIDs) > 0 {
		tlsConfig.CurvePreferences = b.options.curveIDs
	}

	if b.options.ClientCAFile != "" {
		certPool := x509.NewCertPool()
		caPEM, err := os.ReadFile(b.options.ClientCAFile)
		if err != nil {
			return nil, fmt.Errorf("failed to read server client CA file: %v", err)
		}
		if ok := certPool.AppendCertsFromPEM(caPEM); !ok {
			return nil, fmt.Errorf("failed to append server client CA to cert pool")
		}
		tlsConfig.ClientCAs = certPool
		tlsConfig.ClientAuth = tls.VerifyClientCertIfGiven
	}

	return credentials.NewTLS(tlsConfig), nil
}

func newAuthnUnaryInterceptor(authenticators ...authn.Authenticator) grpc.UnaryServerInterceptor {
	return func(
		ctx context.Context,
		req interface{},
		info *grpc.UnaryServerInfo,
		handler grpc.UnaryHandler,
	) (interface{}, error) {
		var err error
		for _, authenticator := range authenticators {
			ctx, err = authenticator.Authenticate(ctx)
			if err == nil {
				return handler(ctx, req)
			}
		}

		if err != nil {
			return nil, err
		}

		return handler(ctx, req)
	}
}

func newAuthzUnaryInterceptor(authorizers ...authz.UnaryAuthorizer) grpc.UnaryServerInterceptor {
	return func(
		ctx context.Context,
		req interface{},
		info *grpc.UnaryServerInfo,
		handler grpc.UnaryHandler,
	) (interface{}, error) {
		var errs []error
		for _, authorizer := range authorizers {
			decision, authorizedCtx, err := authorizer.AuthorizeRequest(ctx, req)
			if authorizedCtx == nil {
				authorizedCtx = ctx
			}
			switch decision {
			case authz.DecisionAllow:
				return handler(authorizedCtx, req)
			case authz.DecisionDeny:
				return nil, status.Error(codes.PermissionDenied, fmt.Sprintf("access denied: %v", err))
			case authz.DecisionNoOpinion:
				if err != nil {
					errs = append(errs, err)
				}
				// Continue to next authorizer
			}
		}

		if len(errs) > 0 {
			return nil, errors.NewAggregate(errs)
		}

		return nil, status.Error(codes.Unauthenticated, fmt.Sprintf("no authorizer found for %s", info.FullMethod))
	}
}

// wrappedAuthStream wraps a grpc.ServerStream associated with an incoming RPC, and
// a custom context containing the user and groups derived from the client certificate
// specified in the incoming RPC metadata
type wrappedAuthStream struct {
	grpc.ServerStream
	ctx context.Context
}

// Context returns the context associated with the stream
func (w *wrappedAuthStream) Context() context.Context {
	return w.ctx
}

// newWrappedAuthStream creates a new wrappedAuthStream
func newWrappedAuthStream(ctx context.Context, s grpc.ServerStream) grpc.ServerStream {
	return &wrappedAuthStream{s, ctx}
}

// newAuthnStreamInterceptor creates a stream interceptor that retrieves the user and groups
// based on the specified authentication type. It supports retrieving from either the access
// token or the client certificate depending on the provided authNType.
// The interceptor then adds the retrieved identity information (user and groups) to the
// context and invokes the provided handler.
func newAuthnStreamInterceptor(authenticators ...authn.Authenticator) grpc.StreamServerInterceptor {
	return func(
		srv interface{},
		ss grpc.ServerStream,
		info *grpc.StreamServerInfo,
		handler grpc.StreamHandler,
	) error {
		var err error
		ctx := ss.Context()
		for _, authenticator := range authenticators {
			ctx, err = authenticator.Authenticate(ctx)
			if err == nil {
				return handler(srv, newWrappedAuthStream(ctx, ss))
			}
		}

		if err != nil {
			return err
		}

		return handler(srv, newWrappedAuthStream(ctx, ss))
	}
}

// newAuthzStreamInterceptor is a stream interceptor that authorizes the stream request.
func newAuthzStreamInterceptor(authorizers []authz.StreamAuthorizer) grpc.StreamServerInterceptor {
	return func(
		srv interface{},
		ss grpc.ServerStream,
		info *grpc.StreamServerInfo,
		handler grpc.StreamHandler,
	) error {
		var errs []error

		for _, authorizer := range authorizers {
			decision, authorizedStream, err := authorizer.AuthorizeStream(ss.Context(), ss, info)
			switch decision {
			case authz.DecisionAllow:
				return handler(srv, authorizedStream)
			case authz.DecisionDeny:
				return status.Error(codes.PermissionDenied, fmt.Sprintf("access denied: %v", err))
			case authz.DecisionNoOpinion:
				if err != nil {
					errs = append(errs, err)
				}
				// Continue to next authorizer
			}
		}

		if len(errs) > 0 {
			return status.Error(codes.Internal, errors.NewAggregate(errs).Error())
		}

		return status.Error(codes.Unauthenticated, fmt.Sprintf("no authorizer found for %s", info.FullMethod))
	}
}

// runCertWatcher runs the certificate watcher until ctx ends, and logs why it stopped early.
func runCertWatcher(ctx context.Context, w interface{ Start(context.Context) error }) {
	if err := w.Start(ctx); err != nil {
		klog.FromContext(ctx).Error(err, "Certificate watcher stopped")
	}
}
