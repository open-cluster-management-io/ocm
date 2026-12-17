package grpc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	googlegrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"gopkg.in/yaml.v2"
	authenticationv1 "k8s.io/api/authentication/v1"
	certificatesv1 "k8s.io/api/certificates/v1"
	coordv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	certutil "k8s.io/client-go/util/cert"
	"k8s.io/klog/v2"

	addonv1beta1 "open-cluster-management.io/api/addon/v1beta1"
	addoninformers "open-cluster-management.io/api/client/addon/informers/externalversions"
	clusterinformers "open-cluster-management.io/api/client/cluster/informers/externalversions"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
	operatorv1 "open-cluster-management.io/api/operator/v1"
	"open-cluster-management.io/sdk-go/pkg/basecontroller/events"
	"open-cluster-management.io/sdk-go/pkg/basecontroller/factory"
	cloudeventsaddon "open-cluster-management.io/sdk-go/pkg/cloudevents/clients/addon"
	cloudeventsaddonv1beta1 "open-cluster-management.io/sdk-go/pkg/cloudevents/clients/addon/v1beta1"
	cloudeventscluster "open-cluster-management.io/sdk-go/pkg/cloudevents/clients/cluster"
	cloudeventscsr "open-cluster-management.io/sdk-go/pkg/cloudevents/clients/csr"
	cloudeventsevent "open-cluster-management.io/sdk-go/pkg/cloudevents/clients/event"
	cloudeventslease "open-cluster-management.io/sdk-go/pkg/cloudevents/clients/lease"
	cloudeventsoptions "open-cluster-management.io/sdk-go/pkg/cloudevents/clients/options"
	cloudeventsserviceaccount "open-cluster-management.io/sdk-go/pkg/cloudevents/clients/serviceaccount"
	cloudeventsstore "open-cluster-management.io/sdk-go/pkg/cloudevents/clients/store"
	"open-cluster-management.io/sdk-go/pkg/cloudevents/constants"
	"open-cluster-management.io/sdk-go/pkg/cloudevents/generic/options/builder"
	"open-cluster-management.io/sdk-go/pkg/cloudevents/generic/options/cert"
	"open-cluster-management.io/sdk-go/pkg/cloudevents/generic/options/grpc"
	cabundlepbv1 "open-cluster-management.io/sdk-go/pkg/server/grpc/protobuf/v1"

	"open-cluster-management.io/ocm/pkg/registration/register"
	"open-cluster-management.io/ocm/pkg/registration/register/csr"
	"open-cluster-management.io/ocm/pkg/registration/register/token"
)

var (
	// Slightly shorter than register.ControllerResyncInterval (5m) so steady-state
	// 5m resyncs do not alias just under the threshold and skip every other cycle.
	caBundleSyncInterval             = 4*time.Minute + 30*time.Second
	caBundleUnsupportedRetryInterval = time.Hour
	caBundleRPCTimeout               = 10 * time.Second
)

type GRPCDriver struct {
	csrDriver *csr.CSRDriver
	control   *ceCSRControl
	opt       *Option

	mu                     sync.RWMutex
	configTemplate         []byte
	grpcConfig             *grpc.GRPCConfig
	grpcOptions            *grpc.GRPCOptions
	caBundleHash           string
	lastCASyncTime         time.Time
	hubUnsupported         bool
	lastRejectedBundleHash string

	addonClients *register.AddOnClients
	tokenControl token.TokenControl
}

var _ register.RegisterDriver = &GRPCDriver{}
var _ register.AddonDriverFactory = &GRPCDriver{}

func NewGRPCDriver(opt *Option, csrOption *csr.Option, secretOption register.SecretOption) (register.RegisterDriver, error) {
	secretOption.Signer = operatorv1.GRPCAuthSigner
	csrDriver, err := csr.NewCSRDriver(csrOption, secretOption)
	if err != nil {
		return nil, err
	}
	return &GRPCDriver{
		csrDriver: csrDriver,
		opt:       opt,
	}, nil
}

func (d *GRPCDriver) BuildClients(ctx context.Context, secretOption register.SecretOption, bootstrapped bool) (*register.Clients, error) {
	config, _, err := d.loadConfig(ctx, secretOption, bootstrapped)
	if err != nil {
		return nil, err
	}

	clusterWatchStore := cloudeventsstore.NewAgentInformerWatcherStore[*clusterv1.ManagedCluster]()
	clusterClientHolder, err := cloudeventscluster.NewClientHolder(
		ctx,
		cloudeventsoptions.NewGenericClientOptions(
			config,
			cloudeventscluster.NewManagedClusterCodec(),
			secretOption.ClusterName,
		).
			WithClusterName(secretOption.ClusterName).
			WithClientWatcherStore(clusterWatchStore))
	if err != nil {
		return nil, err
	}
	clusterClient := clusterClientHolder.ClusterInterface()
	clusterInformers := clusterinformers.NewSharedInformerFactory(
		clusterClient, 10*time.Minute).Cluster().V1().ManagedClusters()

	csrClientHolder, err := cloudeventscsr.NewAgentClientHolder(ctx,
		cloudeventsoptions.NewGenericClientOptions(
			config,
			cloudeventscsr.NewCSRCodec(),
			secretOption.ClusterName,
		).WithClusterName(secretOption.ClusterName),
	)
	if err != nil {
		return nil, err
	}
	csrControl := &ceCSRControl{csrClientHolder: csrClientHolder}
	if err := d.csrDriver.SetCSRControl(csrControl, secretOption.ClusterName); err != nil {
		return nil, err
	}
	d.control = csrControl

	// Initialize the cluster client and CSR control in the bootstrap phase.
	// Other clients should not be initialized, since they require
	// permissions that are not allowed in the bootstrap phase.
	if bootstrapped {
		return &register.Clients{
			ClusterClient:   clusterClient,
			ClusterInformer: clusterInformers,
		}, nil
	}

	leaseWatchStore := cloudeventsstore.NewSimpleStore[*coordv1.Lease]()
	leaseClient, err := cloudeventslease.NewLeaseClient(
		ctx,
		cloudeventsoptions.NewGenericClientOptions(
			config,
			cloudeventslease.NewLeaseCodec(),
			secretOption.ClusterName,
		).WithClusterName(secretOption.ClusterName).WithClientWatcherStore(leaseWatchStore),
		secretOption.ClusterName,
	)
	if err != nil {
		return nil, err
	}

	eventClient, err := cloudeventsevent.NewClientHolder(
		ctx,
		cloudeventsoptions.NewGenericClientOptions(
			config,
			cloudeventsevent.NewEventCodec(),
			secretOption.ClusterName,
		).WithClusterName(secretOption.ClusterName).WithSubscription(false).WithResyncEnabled(false),
	)
	if err != nil {
		return nil, err
	}

	addonWatchStore := cloudeventsstore.NewAgentInformerWatcherStore[*addonv1beta1.ManagedClusterAddOn]()
	addonClient, err := cloudeventsaddon.ManagedClusterAddOnInterface(
		ctx,
		cloudeventsoptions.NewGenericClientOptions(
			config,
			cloudeventsaddonv1beta1.NewManagedClusterAddOnCodec(),
			secretOption.ClusterName,
		).WithClusterName(secretOption.ClusterName).WithClientWatcherStore(addonWatchStore))
	if err != nil {
		return nil, err
	}
	addonInformer := addoninformers.NewSharedInformerFactoryWithOptions(
		addonClient, 10*time.Minute, addoninformers.WithNamespace(secretOption.ClusterName)).
		Addon().V1beta1().ManagedClusterAddOns()

	clients := &register.Clients{
		ClusterClient:   clusterClient,
		ClusterInformer: clusterInformers,
		AddonClient:     addonClient,
		AddonInformer:   addonInformer,
		LeaseClient:     leaseClient,
		EventsClient:    eventClient,
	}

	// Initialize addon clients for addon mode
	d.addonClients = &register.AddOnClients{
		AddonClient:   addonClient,
		AddonInformer: addonInformer,
	}

	// Initialize gRPC token control for token-based addon authentication
	grpcOptions, ok := config.(*grpc.GRPCOptions)
	if !ok {
		return nil, fmt.Errorf("invalid gRPC config type")
	}
	saClient := cloudeventsserviceaccount.NewServiceAccountClient(secretOption.ClusterName, grpcOptions)
	d.tokenControl = &grpcTokenControl{
		saClient: saClient,
	}

	// Set addonClients and tokenControl on the embedded csrDriver for forked driver instances
	d.csrDriver.SetAddonClients(d.addonClients)
	d.csrDriver.SetTokenControl(d.tokenControl)

	return clients, nil
}

func (d *GRPCDriver) Fork(addonName string, authConfig register.AddonAuthConfig, secretOption register.SecretOption) (register.RegisterDriver, error) {
	// Delegate to csrDriver.Fork which handles both token and CSR authentication
	// Return the driver directly (either TokenDriver or CSRDriver) without wrapping
	return d.csrDriver.Fork(addonName, authConfig, secretOption)
}

func (d *GRPCDriver) Process(
	ctx context.Context, controllerName string, secret *corev1.Secret, additionalSecretData map[string][]byte,
	recorder events.Recorder) (*corev1.Secret, *metav1.Condition, error) {

	d.syncCABundle(ctx)

	configTemplate := d.currentConfigTemplate()
	if len(configTemplate) > 0 {
		if additionalSecretData == nil {
			additionalSecretData = map[string][]byte{}
		}
		additionalSecretData["config.yaml"] = configTemplate
	}

	if secret != nil &&
		secret.ResourceVersion != "" &&
		len(configTemplate) > 0 &&
		len(secret.Data[csr.TLSCertFile]) > 0 &&
		len(secret.Data[csr.TLSKeyFile]) > 0 &&
		!bytes.Equal(secret.Data["config.yaml"], configTemplate) {
		updated := secret.DeepCopy()
		if updated.Data == nil {
			updated.Data = map[string][]byte{}
		}
		updated.Data["config.yaml"] = bytes.Clone(configTemplate)
		recorder.Eventf(ctx, "GRPCConfigCAUpdated", "Updated gRPC CA bundle in hub kubeconfig secret")
		return updated, nil, nil
	}

	return d.csrDriver.Process(ctx, controllerName, secret, additionalSecretData, recorder)
}

func (d *GRPCDriver) currentConfigTemplate() []byte {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return bytes.Clone(d.configTemplate)
}

func (d *GRPCDriver) BuildKubeConfigFromTemplate(kubeConfig *clientcmdapi.Config) *clientcmdapi.Config {
	kubeConfig.AuthInfos = map[string]*clientcmdapi.AuthInfo{register.DefaultKubeConfigAuth: {
		ClientCertificate: "tls.crt",
		ClientKey:         "tls.key",
	}}
	return kubeConfig
}

func (d *GRPCDriver) InformerHandler() (cache.SharedIndexInformer, factory.EventFilterFunc) {
	return d.control.Informer(), nil
}

func (d *GRPCDriver) IsHubKubeConfigValid(ctx context.Context, secretOption register.SecretOption) (bool, error) {
	logger := klog.FromContext(ctx)

	certPath := path.Join(secretOption.HubKubeconfigDir, csr.TLSCertFile)
	certData, err := os.ReadFile(path.Clean(certPath))
	if err != nil {
		logger.V(4).Info("Unable to load TLS cert file", "certPath", certPath)
		return false, nil
	}

	keyPath := path.Join(secretOption.HubKubeconfigDir, csr.TLSKeyFile)
	if _, err := os.Stat(keyPath); os.IsNotExist(err) {
		logger.V(4).Info("TLS key file not found", "keyPath", keyPath)
		return false, nil
	}

	// only set when clustername/agentname are set
	if len(secretOption.ClusterName) > 0 && len(secretOption.AgentName) > 0 {
		// check if the tls certificate is issued for the current cluster/agent
		clusterNameInCert, agentNameInCert, err := csr.GetClusterAgentNamesFromCertificate(certData)
		if err != nil {
			return false, nil
		}
		if secretOption.ClusterName != clusterNameInCert || secretOption.AgentName != agentNameInCert {
			logger.V(4).Info("Certificate in file is issued for different agent",
				"certPath", certPath,
				"issuedFor", fmt.Sprintf("%s:%s", clusterNameInCert, agentNameInCert),
				"expectedFor", fmt.Sprintf("%s:%s", secretOption.ClusterName, secretOption.AgentName))

			return false, nil
		}
	}
	return csr.IsCertificateValid(logger, certData, nil)
}

func (d *GRPCDriver) ManagedClusterDecorator(cluster *clusterv1.ManagedCluster) *clusterv1.ManagedCluster {
	return cluster
}

func (d *GRPCDriver) loadConfig(ctx context.Context, secretOption register.SecretOption, bootstrapped bool) (any, []byte, error) {
	if d.opt == nil {
		return nil, nil, fmt.Errorf("gRPC driver options are not initialized")
	}

	var err error
	var config any
	var configFile string
	if bootstrapped {
		_, config, err = builder.NewConfigLoader(constants.ConfigTypeGRPC, d.opt.BootstrapConfigFile).LoadConfigWithContext(ctx)
		if err != nil {
			return nil, nil, fmt.Errorf(
				"failed to load hub bootstrap registration config from file %q: %w",
				d.opt.BootstrapConfigFile, err)
		}

		configFile = d.opt.BootstrapConfigFile
	} else {
		_, config, err = builder.NewConfigLoader(constants.ConfigTypeGRPC, d.opt.ConfigFile).LoadConfigWithContext(ctx)
		if err != nil {
			return nil, nil, fmt.Errorf(
				"failed to load hub registration config from file %q: %w",
				d.opt.ConfigFile, err)
		}

		configFile = d.opt.ConfigFile
	}

	grpcOptions, ok := config.(*grpc.GRPCOptions)
	if !ok {
		return nil, nil, fmt.Errorf("invalid gRPC config type %T", config)
	}

	grpcConfig, err := grpc.LoadConfig(configFile)
	if err != nil {
		return nil, nil, err
	}

	templateCfg := &grpc.GRPCConfig{
		CertConfig: cert.CertConfig{
			CAData:         cert.Bytes(bytes.Clone(grpcConfig.CAData)),
			ClientKeyFile:  path.Join(secretOption.HubKubeconfigDir, csr.TLSKeyFile),
			ClientCertFile: path.Join(secretOption.HubKubeconfigDir, csr.TLSCertFile),
		},
		URL:                      grpcConfig.URL,
		KeepAliveConfig:          grpcConfig.KeepAliveConfig,
		ServerHealthinessTimeout: grpcConfig.ServerHealthinessTimeout,
	}

	if !bootstrapped && d.opt.BootstrapConfigFile != "" {
		if mergedCA, merged := mergeNewerBootstrapCAs(templateCfg.CAData, d.opt.BootstrapConfigFile); merged {
			templateCfg.CAData = cert.Bytes(mergedCA)
		}
	}

	configData, err := yaml.Marshal(templateCfg)
	if err != nil {
		return nil, nil, err
	}

	d.mu.Lock()
	d.configTemplate = bytes.Clone(configData)
	d.grpcConfig = templateCfg
	d.grpcOptions = grpcOptions
	d.caBundleHash = sha256Hex(templateCfg.CAData)
	d.lastCASyncTime = time.Time{}
	d.hubUnsupported = false
	d.lastRejectedBundleHash = ""
	d.mu.Unlock()

	return config, configData, nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func effectiveCABundleHash(serverHash string, caData []byte) string {
	if serverHash != "" {
		return serverHash
	}
	return sha256Hex(caData)
}

func verifyPeerWithCABundle(p *peer.Peer, caBundlePEM []byte) error {
	if len(caBundlePEM) == 0 {
		return fmt.Errorf("empty CA bundle")
	}

	certs, err := certutil.ParseCertsPEM(caBundlePEM)
	if err != nil {
		return fmt.Errorf("failed to parse CA bundle PEM: %w", err)
	}
	if len(certs) == 0 {
		return fmt.Errorf("CA bundle contains no certificates")
	}

	now := time.Now()
	roots := x509.NewCertPool()
	validCACount := 0
	for _, c := range certs {
		// The bundle is a trust bundle, not a chain. A non-CA certificate (for example
		// the live peer leaf itself) must never become a trusted root.
		if !c.IsCA {
			continue
		}
		roots.AddCert(c)
		if !now.After(c.NotAfter) {
			validCACount++
		}
	}
	if validCACount == 0 {
		return fmt.Errorf("CA bundle contains no unexpired CA certificate")
	}

	if p == nil {
		return fmt.Errorf("missing peer information on gRPC connection")
	}
	tlsInfo, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok || len(tlsInfo.State.PeerCertificates) == 0 {
		return fmt.Errorf("missing peer TLS certificates on gRPC connection")
	}

	intermediates := x509.NewCertPool()
	for _, intermediate := range tlsInfo.State.PeerCertificates[1:] {
		intermediates.AddCert(intermediate)
	}
	if _, err := tlsInfo.State.PeerCertificates[0].Verify(x509.VerifyOptions{
		Roots:         roots,
		Intermediates: intermediates,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}); err != nil {
		return fmt.Errorf("current peer server certificate is not verified by received CA bundle: %w", err)
	}
	return nil
}

func isTLSVerificationError(err error) bool {
	if err == nil {
		return false
	}

	var unknownAuthority x509.UnknownAuthorityError
	if errors.As(err, &unknownAuthority) {
		return true
	}
	var certificateInvalid x509.CertificateInvalidError
	if errors.As(err, &certificateInvalid) {
		return true
	}

	message := err.Error()
	return strings.Contains(message, "x509:") || strings.Contains(message, "tls: failed to verify certificate")
}

func (d *GRPCDriver) tryMergeBootstrapCAs(ctx context.Context) bool {
	if d.opt == nil || d.opt.BootstrapConfigFile == "" {
		return false
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	if d.grpcConfig == nil {
		return false
	}

	mergedCA, merged := mergeNewerBootstrapCAs(d.grpcConfig.CAData, d.opt.BootstrapConfigFile)
	if !merged {
		return false
	}

	next := *d.grpcConfig
	next.CAData = cert.Bytes(mergedCA)
	configData, err := yaml.Marshal(&next)
	if err != nil {
		klog.FromContext(ctx).Error(err, "Failed to marshal gRPC config after bootstrap CA rescue")
		return false
	}

	d.grpcConfig = &next
	d.configTemplate = bytes.Clone(configData)
	d.caBundleHash = sha256Hex(mergedCA)
	return true
}

func (d *GRPCDriver) syncCABundle(ctx context.Context) {
	logger := klog.FromContext(ctx)
	now := time.Now()

	d.mu.Lock()
	grpcOptions := d.grpcOptions
	if grpcOptions == nil || grpcOptions.Dialer == nil {
		d.mu.Unlock()
		return
	}

	interval := caBundleSyncInterval
	if d.hubUnsupported {
		interval = caBundleUnsupportedRetryInterval
	}
	if !d.lastCASyncTime.IsZero() && now.Sub(d.lastCASyncTime) < interval {
		d.mu.Unlock()
		return
	}
	d.lastCASyncTime = now
	currentHash := d.caBundleHash
	var currentCA []byte
	if d.grpcConfig != nil {
		currentCA = bytes.Clone(d.grpcConfig.CAData)
	}
	d.mu.Unlock()

	conn, dialErr := grpcOptions.Dialer.DialNew()
	if dialErr != nil {
		logger.Error(dialErr, "Failed to dial gRPC connection for CA bundle sync")
		return
	}
	defer func() {
		_ = conn.Close()
	}()

	rpcCtx, cancel := context.WithTimeout(ctx, caBundleRPCTimeout)
	defer cancel()

	var connectionPeer peer.Peer
	response, err := cabundlepbv1.NewCABundleServiceClient(conn).GetCABundle(
		rpcCtx,
		&cabundlepbv1.GetCABundleRequest{IfNoneMatch: currentHash},
		googlegrpc.Peer(&connectionPeer),
	)
	if err != nil {
		if status.Code(err) == codes.Unimplemented {
			d.mu.Lock()
			firstProbe := d.grpcOptions == grpcOptions && !d.hubUnsupported
			if d.grpcOptions == grpcOptions {
				d.hubUnsupported = true
			}
			d.mu.Unlock()
			if firstProbe {
				logger.Info("Hub does not support CA bundle service; retrying at the unsupported-service interval")
			}
			return
		}

		if isTLSVerificationError(err) && d.tryMergeBootstrapCAs(ctx) {
			logger.Info("Merged newer bootstrap CA bundle after gRPC TLS verification failure")
			return
		}

		logger.Error(err, "Failed to sync CA bundle from Hub")
		return
	}
	if response == nil {
		logger.Info("Hub returned an empty CA bundle response")
		return
	}

	d.mu.Lock()
	if d.grpcOptions != grpcOptions {
		d.mu.Unlock()
		return
	}
	recovered := d.hubUnsupported
	d.hubUnsupported = false
	d.mu.Unlock()
	if recovered {
		logger.Info("Hub CA bundle service is available again")
	}

	if response.GetUnchanged() {
		d.mu.Lock()
		if d.grpcOptions == grpcOptions {
			d.caBundleHash = effectiveCABundleHash(response.GetHash(), currentCA)
		}
		d.mu.Unlock()
		return
	}

	if bytes.Equal(response.GetCaBundle(), currentCA) {
		d.mu.Lock()
		if d.grpcOptions == grpcOptions {
			d.caBundleHash = effectiveCABundleHash(response.GetHash(), currentCA)
		}
		d.mu.Unlock()
		return
	}

	if err := verifyPeerWithCABundle(&connectionPeer, response.GetCaBundle()); err != nil {
		bundleHash := sha256Hex(response.GetCaBundle())

		d.mu.Lock()
		newRejection := d.grpcOptions == grpcOptions && d.lastRejectedBundleHash != bundleHash
		if d.grpcOptions == grpcOptions {
			d.lastRejectedBundleHash = bundleHash
		}
		d.mu.Unlock()

		if newRejection {
			logger.Error(err, "WARNING: Rejected CA bundle from Hub because the live peer certificate is not signed by it",
				"bundleHash", bundleHash)
		}
		return
	}

	d.mu.Lock()
	if d.grpcOptions != grpcOptions || d.grpcConfig == nil {
		d.mu.Unlock()
		return
	}
	next := *d.grpcConfig
	next.CAData = cert.Bytes(bytes.Clone(response.GetCaBundle()))
	configData, marshalErr := yaml.Marshal(&next)
	if marshalErr == nil {
		d.grpcConfig = &next
		d.configTemplate = bytes.Clone(configData)
		d.caBundleHash = effectiveCABundleHash(response.GetHash(), next.CAData)
		d.lastRejectedBundleHash = ""
	}
	appliedHash := d.caBundleHash
	d.mu.Unlock()

	if marshalErr != nil {
		logger.Error(marshalErr, "Failed to marshal gRPC config after CA bundle sync")
		return
	}
	logger.Info("Updated gRPC CA bundle from Hub", "bundleHash", appliedHash)
}

type ceCSRControl struct {
	csrClientHolder *cloudeventscsr.ClientHolder
}

var _ csr.CSRControl = &ceCSRControl{}

type grpcTokenControl struct {
	saClient *cloudeventsserviceaccount.ServiceAccountClient
}

var _ token.TokenControl = &grpcTokenControl{}

// CreateToken creates a ServiceAccount token using cloud events
func (g *grpcTokenControl) CreateToken(ctx context.Context, serviceAccountName, namespace string, expirationSeconds int64) (string, error) {
	if g.saClient == nil {
		return "", fmt.Errorf("ServiceAccount client is not initialized")
	}

	tokenRequest := &authenticationv1.TokenRequest{
		Spec: authenticationv1.TokenRequestSpec{
			ExpirationSeconds: &expirationSeconds,
		},
	}

	result, err := g.saClient.CreateToken(ctx, serviceAccountName, tokenRequest, metav1.CreateOptions{})
	if err != nil {
		return "", fmt.Errorf("failed to create token for ServiceAccount %s/%s: %w", namespace, serviceAccountName, err)
	}

	return result.Status.Token, nil
}

func (c *ceCSRControl) IsApproved(name string) (bool, error) {
	csr, err := c.csrClientHolder.Clients().Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		return false, err
	}

	for _, condition := range csr.Status.Conditions {
		if condition.Type == certificatesv1.CertificateApproved {
			return true, nil
		}
	}
	return false, nil
}

func (c *ceCSRControl) GetIssuedCertificate(name string) ([]byte, error) {
	csr, err := c.csrClientHolder.Clients().Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	return csr.Status.Certificate, nil
}

func (c *ceCSRControl) Create(ctx context.Context, recorder events.Recorder, objMeta metav1.ObjectMeta, csrData []byte,
	signerName string, expirationSeconds *int32) (string, error) {
	csr := &certificatesv1.CertificateSigningRequest{
		ObjectMeta: objMeta,
		Spec: certificatesv1.CertificateSigningRequestSpec{
			Request: csrData,
			Usages: []certificatesv1.KeyUsage{
				certificatesv1.UsageDigitalSignature,
				certificatesv1.UsageKeyEncipherment,
				certificatesv1.UsageClientAuth,
			},
			SignerName:        signerName,
			ExpirationSeconds: expirationSeconds,
		},
	}

	req, err := c.csrClientHolder.Clients().Create(ctx, csr, metav1.CreateOptions{})
	if err != nil {
		return "", err
	}
	recorder.Eventf(ctx, "CSRCreated", "A csr %q is created", req.Name)
	return req.Name, nil
}

func (c *ceCSRControl) Informer() cache.SharedIndexInformer {
	return c.csrClientHolder.Informer()
}

func mergeNewerBootstrapCAs(currentCAPEM []byte, bootstrapConfigFile string) ([]byte, bool) {
	if bootstrapConfigFile == "" {
		return nil, false
	}

	currentCerts, err := certutil.ParseCertsPEM(currentCAPEM)
	if err != nil {
		return nil, false
	}
	seen := make(map[string]struct{}, len(currentCerts))
	var maxNotBefore time.Time
	for _, c := range currentCerts {
		seen[string(c.Raw)] = struct{}{}
		if c.NotBefore.After(maxNotBefore) {
			maxNotBefore = c.NotBefore
		}
	}

	bootstrapConfig, err := grpc.LoadConfig(bootstrapConfigFile)
	if err != nil {
		return nil, false
	}
	bootstrapCerts, err := certutil.ParseCertsPEM(bootstrapConfig.CAData)
	if err != nil {
		return nil, false
	}

	now := time.Now()
	var candidates []byte
	merged := false
	for _, c := range bootstrapCerts {
		if !c.IsCA || now.After(c.NotAfter) || !c.NotBefore.After(maxNotBefore) {
			continue
		}
		if _, exists := seen[string(c.Raw)]; exists {
			continue
		}
		seen[string(c.Raw)] = struct{}{}
		candidates = append(candidates, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})...)
		merged = true
	}
	if !merged {
		return nil, false
	}

	result := make([]byte, 0, len(candidates)+len(currentCAPEM))
	result = append(result, candidates...)
	result = append(result, currentCAPEM...)
	return result, true
}

// SetCABundleSyncIntervalsForTesting overrides the CA bundle sync intervals used by the
// spoke gRPC driver and returns a function that restores the previous values. It exists so
// integration tests can exercise CA bundle propagation without waiting for the production
// scale intervals.
func SetCABundleSyncIntervalsForTesting(syncInterval, unsupportedRetryInterval, rpcTimeout time.Duration) func() {
	previousSyncInterval := caBundleSyncInterval
	previousUnsupportedRetryInterval := caBundleUnsupportedRetryInterval
	previousRPCTimeout := caBundleRPCTimeout

	caBundleSyncInterval = syncInterval
	caBundleUnsupportedRetryInterval = unsupportedRetryInterval
	caBundleRPCTimeout = rpcTimeout

	return func() {
		caBundleSyncInterval = previousSyncInterval
		caBundleUnsupportedRetryInterval = previousUnsupportedRetryInterval
		caBundleRPCTimeout = previousRPCTimeout
	}
}
