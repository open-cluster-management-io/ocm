package grpc

import (
	"context"
	"fmt"
	"time"

	"github.com/openshift/library-go/pkg/controller/controllercmd"
	"github.com/spf13/pflag"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	kubeinformers "k8s.io/client-go/informers"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	clusterv1 "open-cluster-management.io/api/cluster/v1"
	v1alpha1addonce "open-cluster-management.io/sdk-go/pkg/cloudevents/clients/addon/v1alpha1"
	v1beta1addonce "open-cluster-management.io/sdk-go/pkg/cloudevents/clients/addon/v1beta1"
	clusterce "open-cluster-management.io/sdk-go/pkg/cloudevents/clients/cluster"
	csrce "open-cluster-management.io/sdk-go/pkg/cloudevents/clients/csr"
	eventce "open-cluster-management.io/sdk-go/pkg/cloudevents/clients/event"
	leasece "open-cluster-management.io/sdk-go/pkg/cloudevents/clients/lease"
	sace "open-cluster-management.io/sdk-go/pkg/cloudevents/clients/serviceaccount"
	"open-cluster-management.io/sdk-go/pkg/cloudevents/clients/work/payload"
	pbv1 "open-cluster-management.io/sdk-go/pkg/cloudevents/generic/options/grpc/protobuf/v1"
	cloudeventsgrpc "open-cluster-management.io/sdk-go/pkg/cloudevents/server/grpc"
	grpcauthz "open-cluster-management.io/sdk-go/pkg/cloudevents/server/grpc/authz/kube"
	cemetrics "open-cluster-management.io/sdk-go/pkg/cloudevents/server/grpc/metrics"
	sdkgrpc "open-cluster-management.io/sdk-go/pkg/server/grpc"
	grpcauthn "open-cluster-management.io/sdk-go/pkg/server/grpc/authn"
	spiffeserver "open-cluster-management.io/sdk-go/pkg/server/grpc/spiffe"

	hubspiffe "open-cluster-management.io/ocm/pkg/registration/hub/spiffe"
	"open-cluster-management.io/ocm/pkg/server/services/addon/v1alpha1"
	"open-cluster-management.io/ocm/pkg/server/services/addon/v1beta1"
	"open-cluster-management.io/ocm/pkg/server/services/cluster"
	"open-cluster-management.io/ocm/pkg/server/services/csr"
	"open-cluster-management.io/ocm/pkg/server/services/event"
	"open-cluster-management.io/ocm/pkg/server/services/lease"
	"open-cluster-management.io/ocm/pkg/server/services/tokenrequest"
	"open-cluster-management.io/ocm/pkg/server/services/work"
)

type GRPCServerOptions struct {
	GRPCServerConfig  string
	grpcBrokerOptions *cloudeventsgrpc.BrokerOptions

	// TLS overrides from CLI flags (set by grpc_server.go from common options).
	// These take precedence over the YAML config file loaded by LoadGRPCServerOptions.
	TLSMinVersionOverride   string
	TLSCipherSuitesOverride string
	TLSGroupsOverride       string

	// GRPCEnabled runs the existing grpc listener (token and OCM-signed certificates). It is
	// off when spiffe is the only registration driver.
	GRPCEnabled bool
	// SPIFFE configures the separate listener of the spiffe registration driver.
	SPIFFE SPIFFEListenerOptions

	// registry tracks the SPIFFE listener's connections, for closing them on revocation.
	registry *spiffeserver.Registry
	// waitForCacheSync waits for the caches the SPIFFE gate reads; replaced in tests.
	waitForCacheSync func(stop <-chan struct{}, synced ...cache.InformerSynced) bool
}

func NewGRPCServerOptions() *GRPCServerOptions {
	return &GRPCServerOptions{
		grpcBrokerOptions: cloudeventsgrpc.NewBrokerOptions(),
		GRPCEnabled:       true,
		SPIFFE:            newSPIFFEListenerOptions(),
		registry:          spiffeserver.NewRegistry(),
		waitForCacheSync:  cache.WaitForCacheSync,
	}
}

func (o *GRPCServerOptions) AddFlags(fs *pflag.FlagSet) {
	fs.StringVar(&o.GRPCServerConfig, "server-config", o.GRPCServerConfig, "Location of the server configuration file.")
	fs.BoolVar(&o.GRPCEnabled, "grpc-enabled", o.GRPCEnabled,
		"Run the grpc listener, which authenticates agents with tokens or OCM-signed certificates.")
	o.grpcBrokerOptions.AddFlags(fs)
	o.SPIFFE.AddFlags(fs)
}

func (o *GRPCServerOptions) Run(ctx context.Context, controllerContext *controllercmd.ControllerContext) error {
	serverOptions, err := sdkgrpc.LoadGRPCServerOptions(o.GRPCServerConfig)
	if err != nil {
		return err
	}

	// Override gRPC server TLS settings from CLI flags if provided.
	// These flags are injected by the cluster-manager operator via the deployment manifest.
	if o.TLSMinVersionOverride != "" || o.TLSCipherSuitesOverride != "" || o.TLSGroupsOverride != "" {
		if err := serverOptions.ApplyTLSFlags(o.TLSMinVersionOverride, o.TLSCipherSuitesOverride, o.TLSGroupsOverride); err != nil {
			return fmt.Errorf("failed to apply gRPC TLS overrides: %w", err)
		}
		klog.Infof("gRPC server TLS overridden: minVersion=%s, cipherSuites=%v, groups=%s",
			o.TLSMinVersionOverride, serverOptions.CipherSuites, serverOptions.Groups)
	}

	if !o.GRPCEnabled && !o.SPIFFE.Enabled {
		return fmt.Errorf("no listener enabled: set --grpc-enabled or --spiffe-enabled")
	}
	var spiffeCfg *spiffeListenerConfig
	if o.SPIFFE.Enabled {
		if spiffeCfg, err = o.SPIFFE.complete(); err != nil {
			return err
		}
	}

	clients, err := NewClients(controllerContext)
	if err != nil {
		return err
	}

	// The SPIFFE listener's gate; nil when the listener is off.
	var spiffeGate *clusterGate

	// initialize grpc broker and register services
	grpcEventServer := cloudeventsgrpc.NewGRPCBroker(o.grpcBrokerOptions)
	grpcEventServer.RegisterService(ctx, clusterce.ManagedClusterEventDataType,
		cluster.NewClusterService(clients.ClusterClient, clients.ClusterInformers.Cluster().V1().ManagedClusters(),
			cluster.WithCreatedCheck(func(ctx context.Context, c *clusterv1.ManagedCluster) error {
				// spiffeGate is set below, before any listener serves.
				if spiffeGate == nil {
					return nil
				}
				return spiffeGate.checkCreated(ctx, c)
			})))
	grpcEventServer.RegisterService(ctx, csrce.CSREventDataType,
		csr.NewCSRService(clients.KubeClient, clients.KubeInformers.Certificates().V1().CertificateSigningRequests()))
	grpcEventServer.RegisterService(ctx, v1alpha1addonce.ManagedClusterAddOnEventDataType,
		v1alpha1.NewAddonService(clients.AddOnClient, clients.AddOnInformers.Addon().V1alpha1().ManagedClusterAddOns()))
	grpcEventServer.RegisterService(ctx, v1beta1addonce.ManagedClusterAddOnEventDataType,
		v1beta1.NewAddonService(clients.AddOnClient, clients.AddOnInformers.Addon().V1beta1().ManagedClusterAddOns()))
	grpcEventServer.RegisterService(ctx, eventce.EventEventDataType,
		event.NewEventService(clients.KubeClient))
	grpcEventServer.RegisterService(ctx, leasece.LeaseEventDataType,
		lease.NewLeaseService(clients.KubeClient, clients.KubeInformers.Coordination().V1().Leases()))
	grpcEventServer.RegisterService(ctx, payload.ManifestBundleEventDataType,
		work.NewWorkService(clients.WorkClient, clients.WorkInformers.Work().V1().ManifestWorks()))
	grpcEventServer.RegisterService(ctx, sace.TokenRequestDataType,
		tokenrequest.NewTokenRequestService(
			clients.KubeClient,
			clients.AddOnInformers.Addon().V1beta1().ManagedClusterAddOns().Lister(),
		))

	// The SPIFFE listener closes connections when the hub withdraws access, and gates new
	// requests on the cluster and add-on state.
	var spiffeSynced []cache.InformerSynced
	if o.SPIFFE.Enabled {
		clusterInformer := clients.ClusterInformers.Cluster().V1().ManagedClusters()
		addOnInformer := clients.AddOnInformers.Addon().V1beta1().ManagedClusterAddOns()
		// The informers were just created and aren't started, so they accept handlers; an error
		// here is a bug.
		utilruntime.Must(registerRevocationHandlers(clusterInformer.Informer(), addOnInformer.Informer(), o.registry))
		// The deletion records, in the hub namespace, which the registration controller writes.
		recordNamespace := o.SPIFFE.RecordNamespace
		if recordNamespace == "" {
			recordNamespace = hubspiffe.RecordNamespace()
		}
		recordInformers := kubeinformers.NewSharedInformerFactoryWithOptions(clients.KubeClient, 30*time.Minute,
			kubeinformers.WithNamespace(recordNamespace),
			kubeinformers.WithTweakListOptions(func(lo *metav1.ListOptions) { lo.LabelSelector = hubspiffe.DeletionRecordLabel }))
		records := hubspiffe.NewDeletionRecords(recordNamespace, recordInformers.Core().V1().ConfigMaps().Lister(), clients.KubeClient)
		go recordInformers.Start(ctx.Done())
		spiffeSynced = []cache.InformerSynced{clusterInformer.Informer().HasSynced,
			addOnInformer.Informer().HasSynced, recordInformers.Core().V1().ConfigMaps().Informer().HasSynced}
		spiffeGate = &clusterGate{
			clusters:     clusterInformer.Lister(),
			addOns:       addOnInformer.Lister(),
			records:      records,
			maxClockSkew: o.SPIFFE.MaxClockSkew,
		}
	}

	// start clients
	go clients.Run(ctx)

	// initialize and run the listeners. Both share the broker, so a cluster sees the same
	// resources on either; the authorizer is shared too.
	authorizer := grpcauthz.NewSARAuthorizer(clients.KubeClient)
	if spiffeGate != nil {
		authorizer.WithSPIFFECheck(spiffeGate.checkDataType)
		spiffeGate.next = authorizer
	}
	register := func(s *grpc.Server) {
		pbv1.RegisterCloudEventServiceServer(s, grpcEventServer)
	}
	g, ctx := errgroup.WithContext(ctx)
	if o.GRPCEnabled {
		g.Go(func() error {
			return sdkgrpc.NewGRPCServer(serverOptions).
				WithAuthenticator(grpcauthn.NewTokenAuthenticator(clients.KubeClient)).
				WithAuthenticator(grpcauthn.NewMtlsAuthenticator()).
				WithUnaryAuthorizer(authorizer).
				WithStreamAuthorizer(authorizer).
				WithRegisterFunc(register).
				WithExtraMetrics(cemetrics.CloudEventsGRPCMetrics()...).
				Run(ctx)
		})
	}
	if o.SPIFFE.Enabled {
		g.Go(func() error {
			return o.runSPIFFEListener(ctx, spiffeCfg, serverOptions, spiffeGate, register, spiffeSynced,
				spiffeGate.unprotectedClusters)
		})
	}
	return g.Wait()
}
