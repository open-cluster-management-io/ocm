package registration_test

import (
	"bytes"
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net"
	"os"
	"path"
	"reflect"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/openshift/library-go/pkg/controller/controllercmd"
	"google.golang.org/grpc"
	"gopkg.in/yaml.v2"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/rand"
	certutil "k8s.io/client-go/util/cert"

	clusterv1 "open-cluster-management.io/api/cluster/v1"
	operatorv1 "open-cluster-management.io/api/operator/v1"
	addonce "open-cluster-management.io/sdk-go/pkg/cloudevents/clients/addon/v1beta1"
	clusterce "open-cluster-management.io/sdk-go/pkg/cloudevents/clients/cluster"
	csrce "open-cluster-management.io/sdk-go/pkg/cloudevents/clients/csr"
	eventce "open-cluster-management.io/sdk-go/pkg/cloudevents/clients/event"
	leasece "open-cluster-management.io/sdk-go/pkg/cloudevents/clients/lease"
	certevents "open-cluster-management.io/sdk-go/pkg/cloudevents/generic/options/cert"
	grpcopts "open-cluster-management.io/sdk-go/pkg/cloudevents/generic/options/grpc"
	pbv1 "open-cluster-management.io/sdk-go/pkg/cloudevents/generic/options/grpc/protobuf/v1"
	cloudeventsgrpc "open-cluster-management.io/sdk-go/pkg/cloudevents/server/grpc"
	cemetrics "open-cluster-management.io/sdk-go/pkg/cloudevents/server/grpc/metrics"
	sdkgrpc "open-cluster-management.io/sdk-go/pkg/server/grpc"
	grpcauthn "open-cluster-management.io/sdk-go/pkg/server/grpc/authn"
	serverauthz "open-cluster-management.io/sdk-go/pkg/server/grpc/authz"
	cloudeventsutil "open-cluster-management.io/sdk-go/test/integration/cloudevents/util"

	commonoptions "open-cluster-management.io/ocm/pkg/common/options"
	"open-cluster-management.io/ocm/pkg/registration/hub"
	"open-cluster-management.io/ocm/pkg/registration/register/factory"
	regsgrpc "open-cluster-management.io/ocm/pkg/registration/register/grpc"
	"open-cluster-management.io/ocm/pkg/registration/spoke"
	v1beta1 "open-cluster-management.io/ocm/pkg/server/services/addon/v1beta1"
	"open-cluster-management.io/ocm/pkg/server/services/cluster"
	"open-cluster-management.io/ocm/pkg/server/services/csr"
	"open-cluster-management.io/ocm/pkg/server/services/event"
	"open-cluster-management.io/ocm/pkg/server/services/lease"
	"open-cluster-management.io/ocm/test/integration/util"
)

const (
	grpcCARotationEventuallyTimeout  = 120 * time.Second
	grpcCARotationEventuallyInterval = 1 * time.Second
	grpcCARotationLeaseDuration      = int32(5)
	grpcCARotationSigningDuration    = 24 * time.Hour
)

// caMaterial holds a self-signed CA and a server leaf certificate signed by it. The same leaf is
// reused as the gRPC serving certificate in the tests.
type caMaterial struct {
	cert           *x509.Certificate
	key            *rsa.PrivateKey
	certPEM        []byte
	keyPEM         []byte
	servingCertPEM []byte
	servingKeyPEM  []byte
}

func newTestCAMaterial() caMaterial {
	GinkgoHelper()
	pair, err := cloudeventsutil.NewServerCertPairs()
	Expect(err).NotTo(HaveOccurred())
	privateKey, ok := pair.ServerTLSCert.PrivateKey.(*rsa.PrivateKey)
	Expect(ok).To(BeTrue())

	return caMaterial{
		cert:           pair.CA,
		key:            pair.CAKey,
		certPEM:        pemEncode("CERTIFICATE", pair.CA.Raw),
		keyPEM:         pemEncode("RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(pair.CAKey)),
		servingCertPEM: pemEncode("CERTIFICATE", pair.ServerTLSCert.Certificate[0]),
		servingKeyPEM:  pemEncode("RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(privateKey)),
	}
}

func pemEncode(blockType string, der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: blockType, Bytes: der})
}

func mustWriteFile(filePath string, data []byte) {
	GinkgoHelper()
	Expect(os.MkdirAll(path.Dir(filePath), 0755)).To(Succeed())
	Expect(os.WriteFile(filePath, data, 0600)).To(Succeed())
}

func writeBundle(filePath string, certPEMs ...[]byte) {
	GinkgoHelper()
	mustWriteFile(filePath, bytes.Join(certPEMs, nil))
}

func writeBootstrapGRPCConfig(filePath, url string, caPEM, clientCertPEM, clientKeyPEM []byte) {
	GinkgoHelper()
	config := &grpcopts.GRPCConfig{
		CertConfig: certevents.CertConfig{
			CAData:         certevents.Bytes(caPEM),
			ClientCertData: certevents.Bytes(clientCertPEM),
			ClientKeyData:  certevents.Bytes(clientKeyPEM),
		},
		URL: url,
	}
	data, err := yaml.Marshal(config)
	Expect(err).NotTo(HaveOccurred())
	mustWriteFile(filePath, data)
}

func freeTCPPort() string {
	GinkgoHelper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	Expect(err).NotTo(HaveOccurred())
	defer func() {
		Expect(listener.Close()).To(Succeed())
	}()
	_, port, err := net.SplitHostPort(listener.Addr().String())
	Expect(err).NotTo(HaveOccurred())
	return port
}

func newGRPCServerOptions(port, servingCertPath, servingKeyPath, clientTrustBundlePath string) *sdkgrpc.GRPCServerOptions {
	options := sdkgrpc.NewGRPCServerOptions()
	options.ServerBindPort = port
	options.TLSCertFile = servingCertPath
	options.TLSKeyFile = servingKeyPath
	options.ClientCAFile = clientTrustBundlePath
	options.ServerCABundleFile = clientTrustBundlePath
	return options
}

// runGRPCEventServer starts the registration cloud events gRPC server. When withCABundleService is
// false the server mimics an older Hub that does not expose the CABundleService.
func runGRPCEventServer(ctx context.Context, options *sdkgrpc.GRPCServerOptions, withCABundleService bool) error {
	hook, err := util.NewGRPCServerRegistrationHook(hubCfg)
	if err != nil {
		return err
	}

	broker := cloudeventsgrpc.NewGRPCBroker(cloudeventsgrpc.NewBrokerOptions())
	broker.RegisterService(ctx, clusterce.ManagedClusterEventDataType,
		cluster.NewClusterService(hook.ClusterClient, hook.ClusterInformers.Cluster().V1().ManagedClusters()))
	broker.RegisterService(ctx, csrce.CSREventDataType,
		csr.NewCSRService(hook.KubeClient, hook.KubeInformers.Certificates().V1().CertificateSigningRequests()))
	broker.RegisterService(ctx, addonce.ManagedClusterAddOnEventDataType,
		v1beta1.NewAddonService(hook.AddOnClient, hook.AddOnInformers.Addon().V1beta1().ManagedClusterAddOns()))
	broker.RegisterService(ctx, eventce.EventEventDataType,
		event.NewEventService(hook.KubeClient))
	broker.RegisterService(ctx, leasece.LeaseEventDataType,
		lease.NewLeaseService(hook.KubeClient, hook.KubeInformers.Coordination().V1().Leases()))

	go hook.Run(ctx)

	authorizer := util.NewMockAuthorizer()
	builder := sdkgrpc.NewGRPCServer(options).WithAuthenticator(grpcauthn.NewMtlsAuthenticator())
	if withCABundleService {
		builder = builder.WithUnaryAuthorizer(serverauthz.NewCABundleAuthorizer())
	}
	builder = builder.
		WithUnaryAuthorizer(authorizer).
		WithStreamAuthorizer(authorizer).
		WithRegisterFunc(func(s *grpc.Server) {
			pbv1.RegisterCloudEventServiceServer(s, broker)
		}).
		WithExtraMetrics(cemetrics.CloudEventsGRPCMetrics()...)
	if withCABundleService {
		builder = builder.WithCABundleService()
	}
	return builder.Run(ctx)
}

func waitForGRPCServer(port string) {
	GinkgoHelper()
	Eventually(func() error {
		conn, err := net.DialTimeout("tcp", "127.0.0.1:"+port, time.Second)
		if err != nil {
			return err
		}
		return conn.Close()
	}, 30*time.Second, 200*time.Millisecond).Should(Succeed())
}

type grpcTestAgent struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func (a *grpcTestAgent) stop() {
	if a == nil {
		return
	}
	a.cancel()
	select {
	case <-a.done:
	case <-time.After(30 * time.Second):
	}
}

func startGRPCSpokeAgent(name, bootstrapGRPCConfigFile, hubKubeconfigDir, hubKubeconfigSecret, clusterName string) *grpcTestAgent {
	driverOption := factory.NewOptions()
	driverOption.RegistrationAuth = operatorv1.GRPCAuthType
	driverOption.GRPCOption = &regsgrpc.Option{
		BootstrapConfigFile: bootstrapGRPCConfigFile,
		ConfigFile:          path.Join(hubKubeconfigDir, "config.yaml"),
	}
	agentOptions := &spoke.SpokeAgentOptions{
		BootstrapKubeconfig:      bootstrapKubeConfigFile,
		HubKubeconfigSecret:      hubKubeconfigSecret,
		ClusterHealthCheckPeriod: 1 * time.Minute,
		RegisterDriverOption:     driverOption,
	}
	commOptions := commonoptions.NewAgentOptions()
	commOptions.HubKubeconfigDir = hubKubeconfigDir
	commOptions.SpokeClusterName = clusterName
	ctx, cancel := context.WithCancel(context.Background())
	agentConfig := spoke.NewSpokeAgentConfig(commOptions, agentOptions, cancel)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer GinkgoRecover()
		if err := agentConfig.RunSpokeAgent(ctx, &controllercmd.ControllerContext{
			KubeConfig:    spokeCfg,
			EventRecorder: util.NewIntegrationTestEventRecorder(name),
		}); err != nil {
			fmt.Printf("Failed to run agent %s: %v\n", name, err)
		}
	}()
	return &grpcTestAgent{cancel: cancel, done: done}
}

func readSecretCAData(secretName string) ([]byte, error) {
	secret, err := kubeClient.CoreV1().Secrets(testNamespace).Get(context.TODO(), secretName, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	raw, ok := secret.Data["config.yaml"]
	if !ok {
		return nil, fmt.Errorf("config.yaml is not present in secret %s/%s", testNamespace, secretName)
	}
	config := &grpcopts.GRPCConfig{}
	if err := yaml.Unmarshal(raw, config); err != nil {
		return nil, err
	}
	if len(config.CAData) == 0 {
		return nil, fmt.Errorf("caData is empty in secret %s/%s", testNamespace, secretName)
	}
	return []byte(config.CAData), nil
}

func certSetFromPEM(data []byte) (map[string]struct{}, error) {
	certs, err := certutil.ParseCertsPEM(data)
	if err != nil {
		return nil, err
	}
	set := make(map[string]struct{}, len(certs))
	for _, c := range certs {
		set[string(c.Raw)] = struct{}{}
	}
	return set, nil
}

func expectedCertSet(certs ...*x509.Certificate) map[string]struct{} {
	set := make(map[string]struct{}, len(certs))
	for _, c := range certs {
		set[string(c.Raw)] = struct{}{}
	}
	return set
}

func expectSecretCAData(secretName string, expected ...*x509.Certificate) {
	GinkgoHelper()
	want := expectedCertSet(expected...)
	Eventually(func() error {
		data, err := readSecretCAData(secretName)
		if err != nil {
			return err
		}
		got, err := certSetFromPEM(data)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(got, want) {
			return fmt.Errorf("unexpected CA bundle in %s: got %d certs, want %d", secretName, len(got), len(want))
		}
		return nil
	}, grpcCARotationEventuallyTimeout, grpcCARotationEventuallyInterval).Should(Succeed())
}

func consistentlySecretCAData(secretName string, duration time.Duration, expected ...*x509.Certificate) {
	GinkgoHelper()
	want := expectedCertSet(expected...)
	Consistently(func() error {
		data, err := readSecretCAData(secretName)
		if err != nil {
			return err
		}
		got, err := certSetFromPEM(data)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(got, want) {
			return fmt.Errorf("unexpected CA bundle in %s: got %d certs, want %d", secretName, len(got), len(want))
		}
		return nil
	}, duration, grpcCARotationEventuallyInterval).Should(Succeed())
}

func readSecretTLSCerts(secretName string) ([]*x509.Certificate, error) {
	secret, err := kubeClient.CoreV1().Secrets(testNamespace).Get(context.TODO(), secretName, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	data := secret.Data["tls.crt"]
	if len(data) == 0 {
		return nil, fmt.Errorf("tls.crt is not present in secret %s/%s", testNamespace, secretName)
	}
	return certutil.ParseCertsPEM(data)
}

func expectSecretCertSignedBy(secretName string, ca *x509.Certificate) {
	GinkgoHelper()
	Eventually(func() error {
		certs, err := readSecretTLSCerts(secretName)
		if err != nil {
			return err
		}
		if len(certs) == 0 {
			return fmt.Errorf("no client certificate found in %s", secretName)
		}
		return certs[0].CheckSignatureFrom(ca)
	}, grpcCARotationEventuallyTimeout, grpcCARotationEventuallyInterval).Should(Succeed())
}

func expectSecretCertStillSignedBy(secretName string, ca *x509.Certificate) {
	GinkgoHelper()
	certs, err := readSecretTLSCerts(secretName)
	Expect(err).NotTo(HaveOccurred())
	Expect(certs).NotTo(BeEmpty())
	Expect(certs[0].CheckSignatureFrom(ca)).To(Succeed())
}

func spokeCSRCount(clusterName string) (int, error) {
	list, err := kubeClient.CertificatesV1().CertificateSigningRequests().List(context.TODO(), metav1.ListOptions{
		LabelSelector: fmt.Sprintf("%s=%s", clusterv1.ClusterNameLabelKey, clusterName),
	})
	if err != nil {
		return 0, err
	}
	return len(list.Items), nil
}

func eventuallySpokeCSRCount(clusterName string, want int) {
	GinkgoHelper()
	Eventually(func() error {
		got, err := spokeCSRCount(clusterName)
		if err != nil {
			return err
		}
		if got != want {
			return fmt.Errorf("expected %d CSRs for %s, got %d", want, clusterName, got)
		}
		return nil
	}, 30*time.Second, time.Second).Should(Succeed())
}

func managedClusterLeaseRenewTime(clusterName string) (time.Time, error) {
	lease, err := util.GetManagedClusterLease(kubeClient, clusterName)
	if err != nil {
		return time.Time{}, err
	}
	if lease.Spec.RenewTime == nil {
		return time.Time{}, fmt.Errorf("lease renew time is not set for cluster %s", clusterName)
	}
	return lease.Spec.RenewTime.Time, nil
}

func expectLeaseAdvanced(clusterName string, after time.Time) {
	GinkgoHelper()
	Eventually(func() error {
		renewTime, err := managedClusterLeaseRenewTime(clusterName)
		if err != nil {
			return err
		}
		if !renewTime.After(after) {
			return fmt.Errorf("lease renew time %v has not advanced past %v", renewTime, after)
		}
		return nil
	}, grpcCARotationEventuallyTimeout, time.Second).Should(Succeed())
}

func expectManagedClusterAvailable(clusterName string) {
	GinkgoHelper()
	Eventually(func() error {
		managedCluster, err := util.GetManagedCluster(clusterClient, clusterName)
		if err != nil {
			return err
		}
		available := meta.FindStatusCondition(managedCluster.Status.Conditions, clusterv1.ManagedClusterConditionAvailable)
		if available == nil {
			return fmt.Errorf("available condition is not set on cluster %s", clusterName)
		}
		if available.Status != metav1.ConditionTrue {
			return fmt.Errorf("cluster %s is not available: %s (%s)", clusterName, available.Status, available.Message)
		}
		return nil
	}, 60*time.Second, time.Second).Should(Succeed())
}

// approveInitialSpokeCSR signs the bootstrap CSR with caCertPath/caKeyPath using the supplied
// validity window and approves it. The small remaining fraction of the initial certificate's
// lifetime is what naturally triggers the phase-2 renewal once the signer is switched to CA2.
func approveInitialSpokeCSR(clusterName, caCertPath, caKeyPath string, notBefore, notAfter time.Time) {
	GinkgoHelper()
	signer := util.NewTestAuthn(caCertPath, caKeyPath)
	Eventually(func() error {
		pending, err := util.FindUnapprovedSpokeCSR(kubeClient, clusterName)
		if err != nil {
			return err
		}
		return signer.ApproveCSR(kubeClient, pending, notBefore, notAfter)
	}, 60*time.Second, time.Second).Should(Succeed())
}

// approveInitialSpokeCSRWithSigner approves the bootstrap CSR so that the Hub's gRPC signer signs
// it. This is used by tests that do not depend on the initial certificate's lifetime.
func approveInitialSpokeCSRWithSigner(clusterName string) {
	GinkgoHelper()
	Eventually(func() error {
		pending, err := util.FindUnapprovedSpokeCSR(kubeClient, clusterName)
		if err != nil {
			return err
		}
		return util.ApproveCSR(kubeClient, pending)
	}, 60*time.Second, time.Second).Should(Succeed())
}

func acceptSpokeCluster(clusterName string) {
	GinkgoHelper()
	Eventually(func() error {
		return util.AcceptManagedClusterWithLeaseDuration(clusterClient, clusterName, grpcCARotationLeaseDuration)
	}, 60*time.Second, time.Second).Should(Succeed())
}

func newTestHubOptions(signerCertPath, signerKeyPath string) *hub.HubManagerOptions {
	GinkgoHelper()
	options := hub.NewHubManagerOptions()
	options.EnabledRegistrationDrivers = []string{operatorv1.GRPCAuthType}
	options.GRPCCAFile = signerCertPath
	options.GRPCCAKeyFile = signerKeyPath
	options.GRPCSigningDuration = grpcCARotationSigningDuration
	return options
}

// standardRotationEnv wires a real envtest apiserver, a CABundleService capable gRPC server, the
// registration-hub controller and a spoke agent together using a dedicated CA1 signing/serving/trust
// setup and a spare CA2 that the tests rotate to.
type standardRotationEnv struct {
	tempDir string

	ca1 caMaterial
	ca2 caMaterial

	ca1CertPath string
	ca1KeyPath  string

	signerCertPath        string
	signerKeyPath         string
	clientTrustBundlePath string
	servingCertPath       string
	servingKeyPath        string

	bootstrapGRPCConfigFile string
	bootstrapClientCert     []byte
	bootstrapClientKey      []byte

	hubKubeconfigDir    string
	hubKubeconfigSecret string
	clusterName         string

	options     *sdkgrpc.GRPCServerOptions
	stopServer  context.CancelFunc
	stopAgent   *grpcTestAgent
	agentStarts int
}

func newStandardRotationEnv(withCABundleService bool) *standardRotationEnv {
	GinkgoHelper()

	stopHub()

	tempDir, err := os.MkdirTemp("", "grpc-ca-rotation-")
	Expect(err).NotTo(HaveOccurred())

	e := &standardRotationEnv{
		tempDir:               tempDir,
		ca1CertPath:           path.Join(tempDir, "ca1.crt"),
		ca1KeyPath:            path.Join(tempDir, "ca1.key"),
		signerCertPath:        path.Join(tempDir, "signer.crt"),
		signerKeyPath:         path.Join(tempDir, "signer.key"),
		clientTrustBundlePath: path.Join(tempDir, "ca-bundle.crt"),
		servingCertPath:       path.Join(tempDir, "serving.crt"),
		servingKeyPath:        path.Join(tempDir, "serving.key"),
		hubKubeconfigDir:      path.Join(tempDir, "hub-kubeconfig"),
		hubKubeconfigSecret:   fmt.Sprintf("grpc-ca-rotation-%s", rand.String(5)),
		clusterName:           fmt.Sprintf("grpc-ca-rotation-%s", rand.String(5)),
	}
	e.bootstrapGRPCConfigFile = path.Join(tempDir, "grpc-bootstrap.yaml")
	DeferCleanup(e.cleanup)

	e.ca1 = newTestCAMaterial()
	// x509 encodes NotBefore with second precision, so two CAs generated back-to-back can
	// share a NotBefore. The offline rescue merge only treats a strictly newer bootstrap CA
	// as a rotation, so guarantee a >1s separation between CA1 and CA2 here.
	time.Sleep(1100 * time.Millisecond)
	e.ca2 = newTestCAMaterial()

	mustWriteFile(e.ca1CertPath, e.ca1.certPEM)
	mustWriteFile(e.ca1KeyPath, e.ca1.keyPEM)
	mustWriteFile(e.signerCertPath, e.ca1.certPEM)
	mustWriteFile(e.signerKeyPath, e.ca1.keyPEM)
	writeBundle(e.clientTrustBundlePath, e.ca1.certPEM)
	mustWriteFile(e.servingCertPath, e.ca1.servingCertPEM)
	mustWriteFile(e.servingKeyPath, e.ca1.servingKeyPEM)

	port := freeTCPPort()
	clientPair, err := cloudeventsutil.SignClientCert(e.ca1.cert, e.ca1.key, 24*time.Hour)
	Expect(err).NotTo(HaveOccurred())
	e.bootstrapClientCert = clientPair.ClientCert
	e.bootstrapClientKey = clientPair.ClientKey
	writeBootstrapGRPCConfig(e.bootstrapGRPCConfigFile, "127.0.0.1:"+port, e.ca1.certPEM, e.bootstrapClientCert, e.bootstrapClientKey)

	serverCtx, cancelServer := context.WithCancel(context.Background())
	e.stopServer = cancelServer
	e.options = newGRPCServerOptions(port, e.servingCertPath, e.servingKeyPath, e.clientTrustBundlePath)
	go func() {
		defer GinkgoRecover()
		Expect(runGRPCEventServer(serverCtx, e.options, withCABundleService)).To(Succeed())
	}()
	waitForGRPCServer(port)

	startHub(newTestHubOptions(e.signerCertPath, e.signerKeyPath))
	e.startAgent()

	return e
}

func (e *standardRotationEnv) startAgent() {
	GinkgoHelper()
	e.agentStarts++
	e.stopAgent = startGRPCSpokeAgent(
		fmt.Sprintf("grpc-ca-rotation-%s", rand.String(5)),
		e.bootstrapGRPCConfigFile,
		e.hubKubeconfigDir,
		e.hubKubeconfigSecret,
		e.clusterName,
	)
}

func (e *standardRotationEnv) stopCurrentAgent() {
	GinkgoHelper()
	if e.stopAgent != nil {
		e.stopAgent.stop()
		e.stopAgent = nil
	}
}

func (e *standardRotationEnv) cleanup() {
	if e == nil {
		return
	}
	e.stopCurrentAgent()
	if e.stopServer != nil {
		e.stopServer()
		e.stopServer = nil
	}
	stopHub()
	if e.tempDir != "" {
		Expect(os.RemoveAll(e.tempDir)).To(Succeed())
		e.tempDir = ""
	}
}

func consistentlyManagedClusterAvailable(clusterName string, duration time.Duration) {
	GinkgoHelper()
	Consistently(func() error {
		managedCluster, err := util.GetManagedCluster(clusterClient, clusterName)
		if err != nil {
			return err
		}
		available := meta.FindStatusCondition(managedCluster.Status.Conditions, clusterv1.ManagedClusterConditionAvailable)
		if available == nil {
			return fmt.Errorf("available condition is not set on cluster %s", clusterName)
		}
		if available.Status != metav1.ConditionTrue {
			return fmt.Errorf("cluster %s is not available: %s (%s)", clusterName, available.Status, available.Message)
		}
		return nil
	}, duration, time.Second).Should(Succeed())
}
func fastCertCallbackRefresh() {
	GinkgoHelper()
	original := certevents.CertCallbackRefreshDuration
	certevents.CertCallbackRefreshDuration = 2 * time.Second
	DeferCleanup(func() {
		certevents.CertCallbackRefreshDuration = original
	})
}

var _ = Describe("Registration using GRPC CA rotation across three phases", Ordered, Label("grpc-test"), func() {
	var env *standardRotationEnv

	BeforeEach(func() {
		restore := regsgrpc.SetCABundleSyncIntervalsForTesting(2*time.Second, 2*time.Second, 10*time.Second)
		DeferCleanup(restore)
		fastCertCallbackRefresh()

		env = newStandardRotationEnv(true)

		acceptSpokeCluster(env.clusterName)
		now := time.Now()
		approveInitialSpokeCSR(env.clusterName, env.ca1CertPath, env.ca1KeyPath,
			now.Add(-185*time.Second), now.Add(95*time.Second))

		assertManagedClusterJoined(env.clusterName, env.hubKubeconfigSecret)
		expectManagedClusterAvailable(env.clusterName)
	})

	AfterAll(func() {
		startHub(hubOption)
	})

	It("propagates a full three-phase CA rotation across an offline spoke restart", func() {
		csrBaseline, err := spokeCSRCount(env.clusterName)
		Expect(err).NotTo(HaveOccurred())
		bootstrapBefore, err := os.ReadFile(env.bootstrapGRPCConfigFile)
		Expect(err).NotTo(HaveOccurred())

		By("Phase 1: publishing [CA2, CA1] while the gRPC server keeps serving CA1, then restarting the offline spoke")
		env.stopCurrentAgent()
		writeBundle(env.clientTrustBundlePath, env.ca2.certPEM, env.ca1.certPEM)
		env.startAgent()

		expectSecretCAData(env.hubKubeconfigSecret, env.ca2.cert, env.ca1.cert)
		eventuallySpokeCSRCount(env.clusterName, csrBaseline)
		expectSecretCertStillSignedBy(env.hubKubeconfigSecret, env.ca1.cert)

		bootstrapAfter, err := os.ReadFile(env.bootstrapGRPCConfigFile)
		Expect(err).NotTo(HaveOccurred())
		Expect(bootstrapAfter).To(Equal(bootstrapBefore))

		By("Phase 2: switching the serving leaf and the signer to CA2 without restarting the server or the agent")
		startsAfterPhase1 := env.agentStarts
		renewBefore, err := managedClusterLeaseRenewTime(env.clusterName)
		Expect(err).NotTo(HaveOccurred())

		mustWriteFile(env.servingCertPath, env.ca2.servingCertPEM)
		mustWriteFile(env.servingKeyPath, env.ca2.servingKeyPEM)
		mustWriteFile(env.signerCertPath, env.ca2.certPEM)
		mustWriteFile(env.signerKeyPath, env.ca2.keyPEM)

		expectSecretCertSignedBy(env.hubKubeconfigSecret, env.ca2.cert)
		eventuallySpokeCSRCount(env.clusterName, csrBaseline+1)
		Expect(env.agentStarts).To(Equal(startsAfterPhase1))

		expectManagedClusterAvailable(env.clusterName)
		consistentlyManagedClusterAvailable(env.clusterName, 6*time.Second)
		renewAfter, err := managedClusterLeaseRenewTime(env.clusterName)
		Expect(err).NotTo(HaveOccurred())
		Expect(renewAfter.After(renewBefore)).To(BeTrue())

		By("Phase 3: pruning the CA bundle to [CA2] and pruning the spoke config while staying healthy")
		renewBeforePrune, err := managedClusterLeaseRenewTime(env.clusterName)
		Expect(err).NotTo(HaveOccurred())

		writeBundle(env.clientTrustBundlePath, env.ca2.certPEM)
		expectSecretCAData(env.hubKubeconfigSecret, env.ca2.cert)
		Expect(env.agentStarts).To(Equal(startsAfterPhase1))
		expectManagedClusterAvailable(env.clusterName)
		expectLeaseAdvanced(env.clusterName, renewBeforePrune)
	})
})

var _ = Describe("Registration using GRPC behind a TLS terminating proxy", Ordered, Label("grpc-test"), func() {
	var (
		tempDir    string
		stopServer context.CancelFunc
		stopAgent  *grpcTestAgent

		proxyCA    caMaterial
		internalCA caMaterial

		signerCertPath        string
		signerKeyPath         string
		clientTrustBundlePath string
		servingCertPath       string
		servingKeyPath        string

		bootstrapGRPCConfigFile string

		hubKubeconfigDir    string
		hubKubeconfigSecret string
		clusterName         string
	)

	BeforeEach(func() {
		restore := regsgrpc.SetCABundleSyncIntervalsForTesting(2*time.Second, 2*time.Second, 10*time.Second)
		DeferCleanup(restore)
		fastCertCallbackRefresh()

		stopHub()

		var err error
		tempDir, err = os.MkdirTemp("", "grpc-proxy-rotation-")
		Expect(err).NotTo(HaveOccurred())

		proxyCA = newTestCAMaterial()
		internalCA = newTestCAMaterial()

		signerCertPath = path.Join(tempDir, "signer.crt")
		signerKeyPath = path.Join(tempDir, "signer.key")
		clientTrustBundlePath = path.Join(tempDir, "ca-bundle.crt")
		servingCertPath = path.Join(tempDir, "serving.crt")
		servingKeyPath = path.Join(tempDir, "serving.key")
		bootstrapGRPCConfigFile = path.Join(tempDir, "grpc-bootstrap.yaml")

		mustWriteFile(signerCertPath, internalCA.certPEM)
		mustWriteFile(signerKeyPath, internalCA.keyPEM)
		writeBundle(clientTrustBundlePath, internalCA.certPEM)
		mustWriteFile(servingCertPath, proxyCA.servingCertPEM)
		mustWriteFile(servingKeyPath, proxyCA.servingKeyPEM)

		port := freeTCPPort()
		clientPair, err := cloudeventsutil.SignClientCert(internalCA.cert, internalCA.key, 24*time.Hour)
		Expect(err).NotTo(HaveOccurred())
		// The spoke only trusts the proxy CA that signed the serving certificate.
		writeBootstrapGRPCConfig(bootstrapGRPCConfigFile, "127.0.0.1:"+port, proxyCA.certPEM, clientPair.ClientCert, clientPair.ClientKey)

		serverCtx, cancelServer := context.WithCancel(context.Background())
		stopServer = cancelServer
		options := newGRPCServerOptions(port, servingCertPath, servingKeyPath, clientTrustBundlePath)
		go func() {
			defer GinkgoRecover()
			Expect(runGRPCEventServer(serverCtx, options, true)).To(Succeed())
		}()
		waitForGRPCServer(port)

		startHub(newTestHubOptions(signerCertPath, signerKeyPath))

		hubKubeconfigSecret = fmt.Sprintf("grpc-proxy-rotation-%s", rand.String(5))
		hubKubeconfigDir = path.Join(tempDir, "hub-kubeconfig")
		clusterName = fmt.Sprintf("grpc-proxy-rotation-%s", rand.String(5))
		stopAgent = startGRPCSpokeAgent(fmt.Sprintf("grpc-proxy-rotation-%s", rand.String(5)),
			bootstrapGRPCConfigFile, hubKubeconfigDir, hubKubeconfigSecret, clusterName)

		acceptSpokeCluster(clusterName)
		approveInitialSpokeCSRWithSigner(clusterName)
		assertManagedClusterJoined(clusterName, hubKubeconfigSecret)
		expectManagedClusterAvailable(clusterName)
	})

	AfterEach(func() {
		if stopAgent != nil {
			stopAgent.stop()
			stopAgent = nil
		}
		if stopServer != nil {
			stopServer()
			stopServer = nil
		}
		stopHub()
		if tempDir != "" {
			Expect(os.RemoveAll(tempDir)).To(Succeed())
			tempDir = ""
		}
	})

	AfterAll(func() {
		startHub(hubOption)
	})

	It("rejects a CA bundle that does not match the proxy-signed serving certificate", func() {
		expectSecretCertSignedBy(hubKubeconfigSecret, internalCA.cert)

		By("verifying the spoke never overwrites the proxy CA trust with the internal CA")
		consistentlySecretCAData(hubKubeconfigSecret, 15*time.Second, proxyCA.cert)

		expectManagedClusterAvailable(clusterName)
		renewTime, err := managedClusterLeaseRenewTime(clusterName)
		Expect(err).NotTo(HaveOccurred())
		expectLeaseAdvanced(clusterName, renewTime)
	})
})

var _ = Describe("Registration using a legacy GRPC server without CA bundle service", Ordered, Label("grpc-test"), func() {
	var env *standardRotationEnv

	BeforeEach(func() {
		restore := regsgrpc.SetCABundleSyncIntervalsForTesting(2*time.Second, 2*time.Second, 10*time.Second)
		DeferCleanup(restore)
		fastCertCallbackRefresh()

		env = newStandardRotationEnv(false)

		acceptSpokeCluster(env.clusterName)
		approveInitialSpokeCSRWithSigner(env.clusterName)
		assertManagedClusterJoined(env.clusterName, env.hubKubeconfigSecret)
		expectManagedClusterAvailable(env.clusterName)
	})

	AfterAll(func() {
		startHub(hubOption)
	})

	It("bootstraps, joins and heartbeats even though GetCABundle is unimplemented", func() {
		consistentlySecretCAData(env.hubKubeconfigSecret, 12*time.Second, env.ca1.cert)

		renewTime, err := managedClusterLeaseRenewTime(env.clusterName)
		Expect(err).NotTo(HaveOccurred())
		expectLeaseAdvanced(env.clusterName, renewTime)
		expectManagedClusterAvailable(env.clusterName)
	})
})

var _ = Describe("Registration rescues a long-offline GRPC spoke via bootstrap CA", Ordered, Label("grpc-test"), func() {
	var env *standardRotationEnv

	BeforeEach(func() {
		restore := regsgrpc.SetCABundleSyncIntervalsForTesting(2*time.Second, 2*time.Second, 10*time.Second)
		DeferCleanup(restore)
		fastCertCallbackRefresh()

		env = newStandardRotationEnv(true)

		acceptSpokeCluster(env.clusterName)
		approveInitialSpokeCSRWithSigner(env.clusterName)
		assertManagedClusterJoined(env.clusterName, env.hubKubeconfigSecret)
		expectManagedClusterAvailable(env.clusterName)
	})

	AfterAll(func() {
		startHub(hubOption)
	})

	It("merges a newer bootstrap CA and reuses the existing CA1 client certificate", func() {
		csrBaseline, err := spokeCSRCount(env.clusterName)
		Expect(err).NotTo(HaveOccurred())
		expectSecretCertStillSignedBy(env.hubKubeconfigSecret, env.ca1.cert)

		By("stopping the spoke while the hub rotates CA1 to CA2")
		env.stopCurrentAgent()

		writeBundle(env.clientTrustBundlePath, env.ca2.certPEM, env.ca1.certPEM)
		mustWriteFile(env.servingCertPath, env.ca2.servingCertPEM)
		mustWriteFile(env.servingKeyPath, env.ca2.servingKeyPEM)
		mustWriteFile(env.signerCertPath, env.ca2.certPEM)
		mustWriteFile(env.signerKeyPath, env.ca2.keyPEM)

		// Update only the bootstrap gRPC config CA to CA2, keeping the existing client certificate,
		// key and token untouched and without deleting hub-kubeconfig-secret.
		writeBootstrapGRPCConfig(env.bootstrapGRPCConfigFile, "127.0.0.1:"+env.options.ServerBindPort,
			env.ca2.certPEM, env.bootstrapClientCert, env.bootstrapClientKey)

		env.startAgent()

		expectManagedClusterAvailable(env.clusterName)

		By("verifying CA2 was merged, the old CA1 client certificate was reused and the config converged")
		expectSecretCAData(env.hubKubeconfigSecret, env.ca2.cert, env.ca1.cert)
		expectSecretCertStillSignedBy(env.hubKubeconfigSecret, env.ca1.cert)
		eventuallySpokeCSRCount(env.clusterName, csrBaseline)
		expectManagedClusterAvailable(env.clusterName)
	})
})
