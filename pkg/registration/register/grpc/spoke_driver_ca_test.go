package grpc

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	googlegrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"gopkg.in/yaml.v2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"
	certutil "k8s.io/client-go/util/cert"
	"k8s.io/klog/v2"
	"k8s.io/klog/v2/textlogger"

	operatorv1 "open-cluster-management.io/api/operator/v1"
	"open-cluster-management.io/sdk-go/pkg/basecontroller/events"
	"open-cluster-management.io/sdk-go/pkg/cloudevents/generic/options/cert"
	sdkgrpc "open-cluster-management.io/sdk-go/pkg/cloudevents/generic/options/grpc"
	serversdkgrpc "open-cluster-management.io/sdk-go/pkg/server/grpc"
	serverauthn "open-cluster-management.io/sdk-go/pkg/server/grpc/authn"
	serverauthz "open-cluster-management.io/sdk-go/pkg/server/grpc/authz"
	cabundlepbv1 "open-cluster-management.io/sdk-go/pkg/server/grpc/protobuf/v1"

	"open-cluster-management.io/ocm/pkg/registration/register"
	"open-cluster-management.io/ocm/pkg/registration/register/csr"
)

type caMaterial struct {
	name      string
	cert      *x509.Certificate
	key       *ecdsa.PrivateKey
	pem       []byte
	notBefore time.Time
	notAfter  time.Time
}

func newTestCA(t *testing.T, name string, notBefore, notAfter time.Time) caMaterial {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber:          newTestSerial(t),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create CA certificate: %v", err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse CA certificate: %v", err)
	}
	return caMaterial{
		name:      name,
		cert:      parsed,
		key:       key,
		pem:       pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		notBefore: notBefore,
		notAfter:  notAfter,
	}
}

func newTestLeafCertificate(
	t *testing.T,
	ca caMaterial,
	commonName string,
	dnsNames []string,
	ips []net.IP,
	usages []x509.ExtKeyUsage,
	notBefore, notAfter time.Time,
) ([]byte, []byte, tls.Certificate) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate leaf key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber: newTestSerial(t),
		Subject:      pkix.Name{CommonName: commonName},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  usages,
		DNSNames:     dnsNames,
		IPAddresses:  ips,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatalf("create leaf certificate: %v", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("marshal leaf key: %v", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	tlsCert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatalf("build TLS key pair: %v", err)
	}
	return certPEM, keyPEM, tlsCert
}

func newTestSerial(t *testing.T) *big.Int {
	t.Helper()
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	if err != nil {
		t.Fatalf("generate serial: %v", err)
	}
	return serial
}

func writeTestCABundleConfig(t *testing.T, caBundle []byte) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "config.yaml")
	config := &sdkgrpc.GRPCConfig{
		CertConfig: cert.CertConfig{CAData: cert.Bytes(caBundle)},
		URL:        "https://127.0.0.1:1",
	}
	data, err := yaml.Marshal(config)
	if err != nil {
		t.Fatalf("marshal test config: %v", err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatalf("write test config: %v", err)
	}
	return path
}

func newSelfSignedServerCertificate(
	t *testing.T,
	commonName string,
	notBefore, notAfter time.Time,
) ([]byte, *x509.Certificate) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate leaf key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber:          newTestSerial(t),
		Subject:               pkix.Name{CommonName: commonName},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:              []string{commonName},
		BasicConstraintsValid: true,
		IsCA:                  false,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create self-signed certificate: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse self-signed certificate: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), cert
}

func TestVerifyPeerWithCABundleDoesNotTrustNonCALeaf(t *testing.T) {
	now := time.Now()
	unrelatedCA := newTestCA(t, "unrelated-ca", now.Add(-time.Hour), now.Add(24*time.Hour))
	leafPEM, leaf := newSelfSignedServerCertificate(t, "localhost", now.Add(-time.Hour), now.Add(time.Hour))
	connectionPeer := &peer.Peer{
		AuthInfo: credentials.TLSInfo{
			State: tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf}},
		},
	}

	bundle := bytes.Join([][]byte{leafPEM, unrelatedCA.pem}, nil)
	if err := verifyPeerWithCABundle(connectionPeer, bundle); err == nil {
		t.Fatal("peer verification succeeded using a non-CA peer leaf as a root")
	}

	if err := verifyPeerWithCABundle(connectionPeer, leafPEM); err == nil ||
		!strings.Contains(err.Error(), "no unexpired CA certificate") {
		t.Fatalf("bundle with no CA certificates error = %v, want no unexpired CA error", err)
	}
}

func TestMergeNewerBootstrapCAs(t *testing.T) {
	now := time.Now()
	current := newTestCA(t, "current-ca", now.Add(-2*time.Hour), now.Add(24*time.Hour))
	newer := newTestCA(t, "newer-ca", now.Add(-time.Hour), now.Add(24*time.Hour))
	older := newTestCA(t, "older-ca", now.Add(-3*time.Hour), now.Add(24*time.Hour))
	expiredNewer := newTestCA(t, "expired-newer-ca", now.Add(-30*time.Minute), now.Add(-time.Minute))

	bootstrapBundle := bytes.Join([][]byte{expiredNewer.pem, newer.pem, older.pem, current.pem}, nil)
	bootstrapFile := writeTestCABundleConfig(t, bootstrapBundle)
	bootstrapBefore, err := os.ReadFile(bootstrapFile)
	if err != nil {
		t.Fatalf("read bootstrap config: %v", err)
	}

	merged, ok := mergeNewerBootstrapCAs(current.pem, bootstrapFile)
	if !ok {
		t.Fatal("expected newer bootstrap CA to be merged")
	}

	certs, err := certutil.ParseCertsPEM(merged)
	if err != nil {
		t.Fatalf("parse merged CA bundle: %v", err)
	}
	gotNames := make([]string, 0, len(certs))
	for _, c := range certs {
		gotNames = append(gotNames, c.Subject.CommonName)
	}
	if want := []string{"newer-ca", "current-ca"}; !reflect.DeepEqual(gotNames, want) {
		t.Fatalf("merged CA names = %v, want %v", gotNames, want)
	}

	bootstrapAfter, err := os.ReadFile(bootstrapFile)
	if err != nil {
		t.Fatalf("re-read bootstrap config: %v", err)
	}
	if !bytes.Equal(bootstrapBefore, bootstrapAfter) {
		t.Fatal("merge mutated bootstrap config file")
	}
}

type lockedBuffer struct {
	mu sync.Mutex
	bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.String()
}
func writeTestRuntimeConfig(
	t *testing.T,
	dir, serverURL string,
	caBundle, clientCert, clientKey []byte,
	keepAlive sdkgrpc.KeepAliveConfig,
	serverHealthinessTimeout *time.Duration,
) (string, register.SecretOption) {
	t.Helper()

	certPath := filepath.Join(dir, "tls.crt")
	keyPath := filepath.Join(dir, "tls.key")
	if err := os.WriteFile(certPath, clientCert, 0600); err != nil {
		t.Fatalf("write client certificate: %v", err)
	}
	if err := os.WriteFile(keyPath, clientKey, 0600); err != nil {
		t.Fatalf("write client key: %v", err)
	}

	config := &sdkgrpc.GRPCConfig{
		CertConfig: cert.CertConfig{
			CAData:         cert.Bytes(caBundle),
			ClientCertFile: certPath,
			ClientKeyFile:  keyPath,
		},
		URL:                      serverURL,
		KeepAliveConfig:          keepAlive,
		ServerHealthinessTimeout: serverHealthinessTimeout,
	}
	data, err := yaml.Marshal(config)
	if err != nil {
		t.Fatalf("marshal runtime config: %v", err)
	}
	configPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(configPath, data, 0600); err != nil {
		t.Fatalf("write runtime config: %v", err)
	}

	return configPath, register.SecretOption{
		ClusterName:      "cluster1",
		AgentName:        "agent1",
		HubKubeconfigDir: dir,
	}
}

func TestLoadConfigPreservesSettingsAndMergesBootstrapCA(t *testing.T) {
	now := time.Now()
	currentCA := newTestCA(t, "current-ca", now.Add(-2*time.Hour), now.Add(24*time.Hour))
	newerCA := newTestCA(t, "newer-ca", now.Add(-time.Hour), now.Add(24*time.Hour))
	clientCert, clientKey, _ := newTestLeafCertificate(
		t, currentCA, "spoke-agent", nil, nil, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		now.Add(-time.Hour), now.Add(time.Hour),
	)

	dir := t.TempDir()
	keepAliveTime := 42 * time.Second
	keepAliveTimeout := 33 * time.Second
	healthinessTimeout := 37 * time.Second
	configFile, secretOption := writeTestRuntimeConfig(
		t,
		dir,
		"https://127.0.0.1:9443",
		currentCA.pem,
		clientCert,
		clientKey,
		sdkgrpc.KeepAliveConfig{
			Enable:              true,
			Time:                &keepAliveTime,
			Timeout:             &keepAliveTimeout,
			PermitWithoutStream: true,
		},
		&healthinessTimeout,
	)
	bootstrapFile := writeTestCABundleConfig(t, bytes.Join([][]byte{newerCA.pem, currentCA.pem}, nil))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	driver := &GRPCDriver{opt: &Option{ConfigFile: configFile, BootstrapConfigFile: bootstrapFile}}
	config, configData, err := driver.loadConfig(ctx, secretOption, false)
	if err != nil {
		t.Fatalf("loadConfig() error = %v", err)
	}
	if _, ok := config.(*sdkgrpc.GRPCOptions); !ok {
		t.Fatalf("loadConfig() config type = %T, want *GRPCOptions", config)
	}
	if driver.grpcOptions == nil {
		t.Fatal("loadConfig() did not initialize grpcOptions")
	}
	if driver.grpcConfig == nil {
		t.Fatal("loadConfig() did not initialize grpcConfig")
	}
	if driver.caBundleHash == "" {
		t.Fatal("loadConfig() did not initialize caBundleHash")
	}

	templateConfig := &sdkgrpc.GRPCConfig{}
	if err := yaml.Unmarshal(configData, templateConfig); err != nil {
		t.Fatalf("unmarshal config template: %v", err)
	}
	if templateConfig.URL != "https://127.0.0.1:9443" {
		t.Fatalf("template URL = %q, want https://127.0.0.1:9443", templateConfig.URL)
	}
	if templateConfig.KeepAliveConfig.Time == nil || *templateConfig.KeepAliveConfig.Time != keepAliveTime {
		t.Fatalf("template keepalive time = %v, want %v", templateConfig.KeepAliveConfig.Time, keepAliveTime)
	}
	if templateConfig.KeepAliveConfig.Timeout == nil || *templateConfig.KeepAliveConfig.Timeout != keepAliveTimeout {
		t.Fatalf("template keepalive timeout = %v, want %v", templateConfig.KeepAliveConfig.Timeout, keepAliveTimeout)
	}
	if !templateConfig.KeepAliveConfig.Enable || !templateConfig.KeepAliveConfig.PermitWithoutStream {
		t.Fatal("template keepalive enable/permitWithoutStream were not preserved")
	}
	if templateConfig.ServerHealthinessTimeout == nil || *templateConfig.ServerHealthinessTimeout != healthinessTimeout {
		t.Fatalf("template serverHealthinessTimeout = %v, want %v", templateConfig.ServerHealthinessTimeout, healthinessTimeout)
	}

	certs, err := certutil.ParseCertsPEM(templateConfig.CAData)
	if err != nil {
		t.Fatalf("parse template CA bundle: %v", err)
	}
	gotNames := make([]string, 0, len(certs))
	for _, c := range certs {
		gotNames = append(gotNames, c.Subject.CommonName)
	}
	if want := []string{"newer-ca", "current-ca"}; !reflect.DeepEqual(gotNames, want) {
		t.Fatalf("template CA names = %v, want %v", gotNames, want)
	}
}

func TestLoadConfigContextCancellationStopsRotator(t *testing.T) {
	baseline := runtime.NumGoroutine()
	now := time.Now()
	ca := newTestCA(t, "cancellation-ca", now.Add(-time.Hour), now.Add(time.Hour))
	clientCert, clientKey, _ := newTestLeafCertificate(
		t, ca, "spoke-agent", nil, nil, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		now.Add(-time.Hour), now.Add(time.Hour),
	)
	dir := t.TempDir()
	configFile, secretOption := writeTestRuntimeConfig(
		t, dir, "https://127.0.0.1:9443", ca.pem, clientCert, clientKey, sdkgrpc.KeepAliveConfig{}, nil,
	)

	ctx, cancel := context.WithCancel(t.Context())
	driver := &GRPCDriver{opt: &Option{ConfigFile: configFile}}
	if _, _, err := driver.loadConfig(ctx, secretOption, false); err != nil {
		cancel()
		t.Fatalf("loadConfig() error = %v", err)
	}
	cancel()

	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > baseline {
		if time.Now().After(deadline) {
			t.Fatalf("certificate rotator did not stop after context cancellation: goroutines = %d, baseline = %d", runtime.NumGoroutine(), baseline)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
func withCABundleTestIntervals(t *testing.T, syncInterval, unsupportedInterval, rpcTimeout time.Duration) {
	t.Helper()

	oldSync := caBundleSyncInterval
	oldUnsupported := caBundleUnsupportedRetryInterval
	oldRPCTimeout := caBundleRPCTimeout
	caBundleSyncInterval = syncInterval
	caBundleUnsupportedRetryInterval = unsupportedInterval
	caBundleRPCTimeout = rpcTimeout
	t.Cleanup(func() {
		caBundleSyncInterval = oldSync
		caBundleUnsupportedRetryInterval = oldUnsupported
		caBundleRPCTimeout = oldRPCTimeout
	})
}

func contextWithTestLogger(t *testing.T) (context.Context, *lockedBuffer) {
	t.Helper()

	buf := &lockedBuffer{}
	logger := textlogger.NewLogger(textlogger.NewConfig(textlogger.Output(buf)))
	return klog.NewContext(t.Context(), logger), buf
}

type testCABundleServer struct {
	cabundlepbv1.UnimplementedCABundleServiceServer

	mu                sync.Mutex
	bundle            []byte
	customHash        string
	unimplemented     bool
	unauthenticated   bool
	ignoreIfNoneMatch bool
	ifNoneMatches     []string
	calls             atomic.Int32
}

func (s *testCABundleServer) GetCABundle(
	_ context.Context,
	req *cabundlepbv1.GetCABundleRequest,
) (*cabundlepbv1.GetCABundleResponse, error) {
	s.calls.Add(1)
	s.mu.Lock()
	bundle := bytes.Clone(s.bundle)
	customHash := s.customHash
	unimplemented := s.unimplemented
	unauthenticated := s.unauthenticated
	ignoreIfNoneMatch := s.ignoreIfNoneMatch
	s.ifNoneMatches = append(s.ifNoneMatches, req.GetIfNoneMatch())
	s.mu.Unlock()

	if unimplemented {
		return nil, status.Error(codes.Unimplemented, "CABundleService is not implemented")
	}
	if unauthenticated {
		return nil, status.Error(codes.Unauthenticated, "client certificate rejected")
	}
	if len(bundle) == 0 {
		return nil, status.Error(codes.Unavailable, "CA bundle is unavailable")
	}

	hash := sha256Hex(bundle)
	if customHash != "" {
		hash = customHash
	}
	if !ignoreIfNoneMatch && req.GetIfNoneMatch() != "" && req.GetIfNoneMatch() == hash {
		return &cabundlepbv1.GetCABundleResponse{Unchanged: true, Hash: hash}, nil
	}
	return &cabundlepbv1.GetCABundleResponse{CaBundle: bundle, Hash: hash}, nil
}

func (s *testCABundleServer) setBundle(bundle []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bundle = bytes.Clone(bundle)
}

func (s *testCABundleServer) setIgnoreIfNoneMatch(ignore bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ignoreIfNoneMatch = ignore
}

func (s *testCABundleServer) setUnimplemented(unimplemented bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unimplemented = unimplemented
}

func (s *testCABundleServer) callCount() int {
	return int(s.calls.Load())
}

func (s *testCABundleServer) ifNoneMatchValues() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.ifNoneMatches...)
}

type testGRPCServer struct {
	addr     string
	port     int
	cancel   context.CancelFunc
	runErr   chan error
	stopOnce sync.Once
}

func startTestGRPCServer(
	t *testing.T,
	servingCert, servingKey, clientCAPEM []byte,
	service cabundlepbv1.CABundleServiceServer,
) *testGRPCServer {
	t.Helper()

	dir := t.TempDir()
	certPath := filepath.Join(dir, "server.crt")
	keyPath := filepath.Join(dir, "server.key")
	caPath := filepath.Join(dir, "client-ca.crt")
	if err := os.WriteFile(certPath, servingCert, 0600); err != nil {
		t.Fatalf("write server certificate: %v", err)
	}
	if err := os.WriteFile(keyPath, servingKey, 0600); err != nil {
		t.Fatalf("write server key: %v", err)
	}
	if err := os.WriteFile(caPath, clientCAPEM, 0600); err != nil {
		t.Fatalf("write server client CA: %v", err)
	}

	port := reserveTestPort(t)
	options := serversdkgrpc.NewGRPCServerOptions()
	options.TLSCertFile = certPath
	options.TLSKeyFile = keyPath
	options.ClientCAFile = caPath
	options.ServerBindPort = strconv.Itoa(port)
	options.CertWatchInterval = 31 * time.Second

	server := serversdkgrpc.NewGRPCServer(options).
		WithAuthenticator(serverauthn.NewMtlsAuthenticator()).
		WithUnaryAuthorizer(serverauthz.NewCABundleAuthorizer())
	if service != nil {
		server = server.WithRegisterFunc(func(s *googlegrpc.Server) {
			cabundlepbv1.RegisterCABundleServiceServer(s, service)
		})
	}

	ctx, cancel := context.WithCancel(t.Context())
	runErr := make(chan error, 1)
	go func() {
		runErr <- server.Run(ctx)
	}()

	testServer := &testGRPCServer{
		addr:   fmt.Sprintf("127.0.0.1:%d", port),
		port:   port,
		cancel: cancel,
		runErr: runErr,
	}
	t.Cleanup(func() {
		testServer.stop(t)
	})
	waitForTestListener(t, testServer)
	return testServer
}

func (s *testGRPCServer) stop(t *testing.T) {
	t.Helper()

	s.stopOnce.Do(func() {
		s.cancel()
		select {
		case err := <-s.runErr:
			if err != nil {
				t.Errorf("GRPCServer.Run() error = %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("GRPCServer.Run() did not stop after context cancellation")
		}
	})
}

func reserveTestPort(t *testing.T) int {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve test port: %v", err)
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port
}

func waitForTestListener(t *testing.T, server *testGRPCServer) {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)
	for {
		select {
		case err := <-server.runErr:
			t.Fatalf("GRPCServer.Run() exited before listening: %v", err)
		default:
		}

		conn, err := net.DialTimeout("tcp", server.addr, 100*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("gRPC server did not listen on %s: %v", server.addr, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func newLoadedSyncTestDriver(
	t *testing.T,
	ctx context.Context,
	serverURL string,
	trustedCA, clientCertCA caMaterial,
) (*GRPCDriver, string, register.SecretOption) {
	t.Helper()

	now := time.Now()
	clientCert, clientKey, _ := newTestLeafCertificate(
		t, clientCertCA, "spoke-agent", nil, nil, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		now.Add(-time.Hour), now.Add(time.Hour),
	)
	configFile, secretOption := writeTestRuntimeConfig(
		t, t.TempDir(), serverURL, trustedCA.pem, clientCert, clientKey, sdkgrpc.KeepAliveConfig{}, nil,
	)
	driver := &GRPCDriver{opt: &Option{ConfigFile: configFile}}
	if _, _, err := driver.loadConfig(ctx, secretOption, false); err != nil {
		t.Fatalf("loadConfig() error = %v", err)
	}
	return driver, configFile, secretOption
}

func currentTestConfigTemplate(t *testing.T, driver *GRPCDriver) []byte {
	t.Helper()

	driver.mu.RLock()
	defer driver.mu.RUnlock()
	return bytes.Clone(driver.configTemplate)
}

func TestSyncCABundleInitialUnchangedAndRateLimit(t *testing.T) {
	withCABundleTestIntervals(t, time.Hour, time.Hour, 2*time.Second)
	now := time.Now()
	oldCA := newTestCA(t, "old-ca", now.Add(-2*time.Hour), now.Add(24*time.Hour))
	newCA := newTestCA(t, "new-ca", now.Add(-time.Hour), now.Add(24*time.Hour))
	servingCert, servingKey, _ := newTestLeafCertificate(
		t, oldCA, "localhost", []string{"localhost"}, []net.IP{net.ParseIP("127.0.0.1")},
		[]x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, now.Add(-time.Hour), now.Add(time.Hour),
	)
	newBundle := bytes.Join([][]byte{newCA.pem, oldCA.pem}, nil)
	service := &testCABundleServer{bundle: newBundle}
	server := startTestGRPCServer(t, servingCert, servingKey, oldCA.pem, service)

	ctx, logs := contextWithTestLogger(t)
	driver, _, _ := newLoadedSyncTestDriver(t, ctx, server.addr, oldCA, oldCA)

	driver.syncCABundle(ctx)
	if got := service.callCount(); got != 1 {
		t.Fatalf("initial sync calls = %d, want 1; logs:\n%s", got, logs.String())
	}
	templateData := currentTestConfigTemplate(t, driver)
	templateConfig := &sdkgrpc.GRPCConfig{}
	if err := yaml.Unmarshal(templateData, templateConfig); err != nil {
		t.Fatalf("unmarshal config template: %v", err)
	}
	certs, err := certutil.ParseCertsPEM(templateConfig.CAData)
	if err != nil {
		t.Fatalf("parse template CA bundle: %v", err)
	}
	gotNames := make([]string, 0, len(certs))
	for _, c := range certs {
		gotNames = append(gotNames, c.Subject.CommonName)
	}
	if want := []string{"new-ca", "old-ca"}; !reflect.DeepEqual(gotNames, want) {
		t.Fatalf("synced CA names = %v, want %v", gotNames, want)
	}

	driver.syncCABundle(ctx)
	if got := service.callCount(); got != 1 {
		t.Fatalf("rate-limited sync calls = %d, want 1", got)
	}

	driver.mu.Lock()
	driver.lastCASyncTime = time.Now().Add(-2 * time.Hour)
	driver.mu.Unlock()
	beforeUnchanged := currentTestConfigTemplate(t, driver)
	driver.syncCABundle(ctx)
	if got := service.callCount(); got != 2 {
		t.Fatalf("if-none-match sync calls = %d, want 2; logs:\n%s", got, logs.String())
	}
	afterUnchanged := currentTestConfigTemplate(t, driver)
	if !bytes.Equal(beforeUnchanged, afterUnchanged) {
		t.Fatal("unchanged CA response rewrote config template")
	}
	if got := service.ifNoneMatchValues(); len(got) != 2 || got[0] != sha256Hex(oldCA.pem) || got[1] != sha256Hex(newBundle) {
		t.Fatalf("if_none_match values = %v, want [%q, %q]", got, sha256Hex(oldCA.pem), sha256Hex(newBundle))
	}
	driver.mu.RLock()
	hubUnsupported := driver.hubUnsupported
	driver.mu.RUnlock()
	if hubUnsupported {
		t.Fatal("successful sync left hubUnsupported set")
	}

	service.setIgnoreIfNoneMatch(true)
	driver.mu.Lock()
	driver.lastCASyncTime = time.Now().Add(-2 * time.Hour)
	driver.mu.Unlock()
	beforeIdentical := currentTestConfigTemplate(t, driver)
	driver.syncCABundle(ctx)
	if got := service.callCount(); got != 3 {
		t.Fatalf("identical-byte sync calls = %d, want 3", got)
	}
	if got := currentTestConfigTemplate(t, driver); !bytes.Equal(got, beforeIdentical) {
		t.Fatal("identical CA response rewrote config template")
	}
}

func TestSyncCABundleClosesEphemeralConnectionDuringOutageWithoutAffectingDialer(t *testing.T) {
	withCABundleTestIntervals(t, time.Nanosecond, time.Hour, time.Second)
	now := time.Now()
	ca := newTestCA(t, "outage-ca", now.Add(-2*time.Hour), now.Add(24*time.Hour))
	servingCert, servingKey, _ := newTestLeafCertificate(
		t, ca, "localhost", []string{"localhost"}, []net.IP{net.ParseIP("127.0.0.1")},
		[]x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, now.Add(-time.Hour), now.Add(time.Hour),
	)
	service := &testCABundleServer{bundle: ca.pem}
	server := startTestGRPCServer(t, servingCert, servingKey, ca.pem, service)

	ctx, logs := contextWithTestLogger(t)
	driver, _, secretOption := newLoadedSyncTestDriver(t, ctx, server.addr, ca, ca)

	sharedConn, err := driver.grpcOptions.Dialer.Dial()
	if err != nil {
		t.Fatalf("Dial() shared connection error = %v", err)
	}
	defer driver.grpcOptions.Dialer.Close()
	if _, err := cabundlepbv1.NewCABundleServiceClient(sharedConn).GetCABundle(ctx, &cabundlepbv1.GetCABundleRequest{}); err != nil {
		t.Fatalf("shared connection initial RPC error = %v", err)
	}

	driver.syncCABundle(ctx)
	if sharedConn.GetState() == connectivity.Shutdown {
		t.Fatal("initial CA sync closed the shared dialer connection")
	}

	// Take the server down to simulate a sustained outage. Each sync uses a short-lived
	// uncached ClientConn and closes it before returning, so neither ClientConns leak nor
	// is the shared dialer connection closed.
	server.stop(t)
	for attempt := 0; attempt < 3; attempt++ {
		driver.mu.Lock()
		driver.lastCASyncTime = time.Time{}
		driver.mu.Unlock()
		driver.syncCABundle(ctx)
		if sharedConn.GetState() == connectivity.Shutdown {
			t.Fatalf("outage sync attempt %d shut down the shared dialer connection", attempt+1)
		}
	}
	if got := strings.Count(logs.String(), "Failed to sync CA bundle from Hub"); got < 3 {
		t.Fatalf("expected at least three failed outage syncs, got %d; logs:\n%s", got, logs.String())
	}

	if _, _, err := driver.loadConfig(ctx, secretOption, false); err != nil {
		t.Fatalf("loadConfig() error = %v", err)
	}
}

func TestSyncCABundleRejectsTLSTerminatingProxyBundleAndDeduplicatesWarning(t *testing.T) {
	withCABundleTestIntervals(t, time.Hour, time.Hour, 2*time.Second)
	now := time.Now()
	proxyCA := newTestCA(t, "proxy-ca", now.Add(-2*time.Hour), now.Add(24*time.Hour))
	internalCA := newTestCA(t, "internal-ca", now.Add(-2*time.Hour), now.Add(24*time.Hour))
	servingCert, servingKey, _ := newTestLeafCertificate(
		t, proxyCA, "localhost", []string{"localhost"}, []net.IP{net.ParseIP("127.0.0.1")},
		[]x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, now.Add(-time.Hour), now.Add(time.Hour),
	)
	service := &testCABundleServer{bundle: internalCA.pem}
	server := startTestGRPCServer(t, servingCert, servingKey, internalCA.pem, service)

	ctx, logs := contextWithTestLogger(t)
	driver, _, _ := newLoadedSyncTestDriver(t, ctx, server.addr, proxyCA, internalCA)
	before := currentTestConfigTemplate(t, driver)

	driver.syncCABundle(ctx)
	driver.mu.Lock()
	driver.lastCASyncTime = time.Now().Add(-2 * time.Hour)
	driver.mu.Unlock()
	driver.syncCABundle(ctx)

	if got := service.callCount(); got != 2 {
		t.Fatalf("sync calls = %d, want 2; logs:\n%s", got, logs.String())
	}
	if got, want := currentTestConfigTemplate(t, driver), before; !bytes.Equal(got, want) {
		t.Fatal("rejected proxy CA bundle replaced the config template")
	}
	if count := strings.Count(logs.String(), "Rejected CA bundle"); count != 1 {
		t.Fatalf("rejected bundle warnings = %d, want 1; logs:\n%s", count, logs.String())
	}
	driver.mu.RLock()
	rejectedHash := driver.lastRejectedBundleHash
	driver.mu.RUnlock()
	if rejectedHash != sha256Hex(internalCA.pem) {
		t.Fatalf("lastRejectedBundleHash = %q, want %q", rejectedHash, sha256Hex(internalCA.pem))
	}
}

func TestSyncCABundleUnimplementedDegradesAndRecovers(t *testing.T) {
	withCABundleTestIntervals(t, time.Nanosecond, time.Hour, 2*time.Second)
	now := time.Now()
	ca := newTestCA(t, "internal-ca", now.Add(-2*time.Hour), now.Add(24*time.Hour))
	servingCert, servingKey, _ := newTestLeafCertificate(
		t, ca, "localhost", []string{"localhost"}, []net.IP{net.ParseIP("127.0.0.1")},
		[]x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, now.Add(-time.Hour), now.Add(time.Hour),
	)
	service := &testCABundleServer{bundle: ca.pem, unimplemented: true}
	server := startTestGRPCServer(t, servingCert, servingKey, ca.pem, service)

	ctx, logs := contextWithTestLogger(t)
	driver, _, _ := newLoadedSyncTestDriver(t, ctx, server.addr, ca, ca)
	driver.syncCABundle(ctx)
	driver.mu.Lock()
	if !driver.hubUnsupported {
		driver.mu.Unlock()
		t.Fatal("Unimplemented response did not set hubUnsupported")
	}
	driver.mu.Unlock()

	driver.syncCABundle(ctx)
	if got := service.callCount(); got != 1 {
		t.Fatalf("unsupported-service rate-limit probes = %d, want 1", got)
	}

	driver.mu.Lock()
	driver.lastCASyncTime = time.Now().Add(-2 * time.Hour)
	driver.mu.Unlock()

	driver.syncCABundle(ctx)
	if got := service.callCount(); got != 2 {
		t.Fatalf("degraded probes = %d, want 2", got)
	}
	if count := strings.Count(logs.String(), "does not support CA bundle service"); count != 1 {
		t.Fatalf("one-time Unimplemented info count = %d, want 1; logs:\n%s", count, logs.String())
	}

	service.setUnimplemented(false)
	driver.mu.Lock()
	driver.lastCASyncTime = time.Now().Add(-2 * time.Hour)
	driver.mu.Unlock()
	driver.syncCABundle(ctx)
	driver.mu.RLock()
	hubUnsupported := driver.hubUnsupported
	driver.mu.RUnlock()
	if hubUnsupported {
		t.Fatal("successful post-upgrade probe did not clear hubUnsupported")
	}
	if got := service.callCount(); got != 3 {
		t.Fatalf("post-upgrade probes = %d, want 3", got)
	}
}

func TestSyncCABundleRuntimeRescuesNewerBootstrapCA(t *testing.T) {
	withCABundleTestIntervals(t, time.Hour, time.Hour, 2*time.Second)
	oldRefresh := cert.CertCallbackRefreshDuration
	cert.CertCallbackRefreshDuration = 50 * time.Millisecond
	t.Cleanup(func() { cert.CertCallbackRefreshDuration = oldRefresh })

	now := time.Now()
	ca1 := newTestCA(t, "ca1", now.Add(-3*time.Hour), now.Add(24*time.Hour))
	ca2 := newTestCA(t, "ca2", now.Add(-2*time.Hour), now.Add(24*time.Hour))
	servingCert, servingKey, _ := newTestLeafCertificate(
		t, ca2, "localhost", []string{"localhost"}, []net.IP{net.ParseIP("127.0.0.1")},
		[]x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, now.Add(-time.Hour), now.Add(time.Hour),
	)
	service := &testCABundleServer{bundle: ca2.pem}
	server := startTestGRPCServer(t, servingCert, servingKey, ca1.pem, service)

	ctx, logs := contextWithTestLogger(t)
	driver, configFile, _ := newLoadedSyncTestDriver(t, ctx, server.addr, ca1, ca1)
	bootstrapFile := writeTestCABundleConfig(t, ca2.pem)
	driver.opt.BootstrapConfigFile = bootstrapFile

	driver.syncCABundle(ctx)
	templateConfig := &sdkgrpc.GRPCConfig{}
	if err := yaml.Unmarshal(currentTestConfigTemplate(t, driver), templateConfig); err != nil {
		t.Fatalf("unmarshal config template after rescue: %v", err)
	}
	certs, err := certutil.ParseCertsPEM(templateConfig.CAData)
	if err != nil {
		t.Fatalf("parse rescued CA bundle: %v", err)
	}
	gotNames := certNames(certs)
	if want := []string{"ca2", "ca1"}; !reflect.DeepEqual(gotNames, want) {
		t.Fatalf("runtime rescued CA names = %v, want %v; logs:\n%s", gotNames, want, logs.String())
	}
	if got := service.callCount(); got != 0 {
		t.Fatalf("service was reached before TLS rescue, calls = %d", got)
	}

	if err := os.WriteFile(configFile, currentTestConfigTemplate(t, driver), 0600); err != nil {
		t.Fatalf("write rescued runtime config: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for service.callCount() == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("runtime rescue did not reconnect after CA update; logs:\n%s", logs.String())
		}
		driver.mu.Lock()
		driver.lastCASyncTime = time.Time{}
		driver.mu.Unlock()
		driver.syncCABundle(ctx)
		time.Sleep(20 * time.Millisecond)
	}

	if err := yaml.Unmarshal(currentTestConfigTemplate(t, driver), templateConfig); err != nil {
		t.Fatalf("unmarshal final config template: %v", err)
	}
	certs, err = certutil.ParseCertsPEM(templateConfig.CAData)
	if err != nil {
		t.Fatalf("parse final CA bundle: %v", err)
	}
	if len(certs) != 1 || certs[0].Subject.CommonName != "ca2" {
		t.Fatalf("final CA bundle names = %v, want [ca2]", certNames(certs))
	}
	driver.mu.RLock()
	hash := driver.caBundleHash
	driver.mu.RUnlock()
	if hash != sha256Hex(ca2.pem) {
		t.Fatalf("final caBundleHash = %q, want %q", hash, sha256Hex(ca2.pem))
	}
}

func certNames(certs []*x509.Certificate) []string {
	names := make([]string, 0, len(certs))
	for _, c := range certs {
		names = append(names, c.Subject.CommonName)
	}
	return names
}

func TestIsTLSVerificationError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{name: "unknown authority value", err: x509.UnknownAuthorityError{}, want: true},
		{name: "certificate invalid value", err: x509.CertificateInvalidError{}, want: true},
		{name: "wrapped unknown authority", err: fmt.Errorf("handshake: %w", x509.UnknownAuthorityError{}), want: true},
		{name: "serialized grpc x509", err: status.Error(codes.Unavailable, "transport: authentication handshake failed: x509: certificate signed by unknown authority"), want: true},
		{name: "serialized tls failure", err: status.Error(codes.Unavailable, "transport: authentication handshake failed: tls: failed to verify certificate"), want: true},
		{name: "unrelated", err: errors.New("connection refused"), want: false},
		{name: "nil", err: nil, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isTLSVerificationError(tc.err); got != tc.want {
				t.Fatalf("isTLSVerificationError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

type testCSRControl struct {
	mu             sync.Mutex
	informer       cache.SharedIndexInformer
	createCalls    int
	approvedChecks int
}

func newTestCSRControl() *testCSRControl {
	return &testCSRControl{
		informer: cache.NewSharedIndexInformer(&cache.ListWatch{}, &corev1.Secret{}, 0, cache.Indexers{}),
	}
}

func (c *testCSRControl) Create(
	_ context.Context,
	_ events.Recorder,
	_ metav1.ObjectMeta,
	_ []byte,
	_ string,
	_ *int32,
) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.createCalls++
	return fmt.Sprintf("csr-%d", c.createCalls), nil
}

func (c *testCSRControl) IsApproved(_ string) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.approvedChecks++
	return false, nil
}

func (c *testCSRControl) GetIssuedCertificate(_ string) ([]byte, error) {
	return nil, nil
}

func (c *testCSRControl) Informer() cache.SharedIndexInformer {
	return c.informer
}

func (c *testCSRControl) counts() (int, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.createCalls, c.approvedChecks
}

type testRecorder struct {
	mu     sync.Mutex
	events []string
}

func (r *testRecorder) Event(_ context.Context, reason, _ string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, reason)
}

func (r *testRecorder) Eventf(ctx context.Context, reason, _ string, _ ...interface{}) {
	r.Event(ctx, reason, "")
}

func (r *testRecorder) Warning(ctx context.Context, reason, message string) {
	r.Event(ctx, reason, message)
}

func (r *testRecorder) Warningf(ctx context.Context, reason, _ string, _ ...interface{}) {
	r.Event(ctx, reason, "")
}

func (r *testRecorder) ForComponent(_ string) events.Recorder {
	return r
}

func (r *testRecorder) WithComponentSuffix(_ string) events.Recorder {
	return r
}

func (r *testRecorder) ComponentName() string {
	return "test"
}

func (r *testRecorder) Shutdown() {}

func (r *testRecorder) hasEvent(reason string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, event := range r.events {
		if event == reason {
			return true
		}
	}
	return false
}

func newProcessTestDriver(t *testing.T, configTemplate []byte) (*GRPCDriver, *testCSRControl) {
	t.Helper()

	secretOption := register.SecretOption{
		ClusterName: "cluster1",
		AgentName:   "agent1",
		Signer:      operatorv1.GRPCAuthSigner,
	}
	csrDriver, err := csr.NewCSRDriver(csr.NewCSROption(), secretOption)
	if err != nil {
		t.Fatalf("create CSR driver: %v", err)
	}
	control := newTestCSRControl()
	if err := csrDriver.SetCSRControl(control, secretOption.ClusterName); err != nil {
		t.Fatalf("set CSR control: %v", err)
	}

	driver := &GRPCDriver{
		csrDriver:      csrDriver,
		opt:            &Option{},
		configTemplate: bytes.Clone(configTemplate),
		grpcConfig: &sdkgrpc.GRPCConfig{
			CertConfig: cert.CertConfig{CAData: cert.Bytes([]byte("test-ca"))},
			URL:        "https://127.0.0.1:1",
		},
		caBundleHash: sha256Hex([]byte("test-ca")),
	}
	return driver, control
}

func TestProcessCAOnlyFastPathSkipsCSR(t *testing.T) {
	driver, control := newProcessTestDriver(t, []byte("new-config"))
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "hub-kubeconfig", Namespace: "cluster1", ResourceVersion: "1"},
		Data: map[string][]byte{
			csr.TLSCertFile: []byte("client-cert"),
			csr.TLSKeyFile:  []byte("client-key"),
			"config.yaml":   []byte("old-config"),
		},
	}
	recorder := &testRecorder{}

	updated, condition, err := driver.Process(
		t.Context(), "RegisterController@cluster:cluster1", secret, map[string][]byte{}, recorder)
	if err != nil {
		t.Fatalf("Process() error = %v", err)
	}
	if condition != nil {
		t.Fatalf("Process() condition = %#v, want nil", condition)
	}
	if updated == nil {
		t.Fatal("Process() returned nil secret")
	}
	if updated == secret {
		t.Fatal("Process() fast path did not deep-copy the secret")
	}
	if got := string(updated.Data["config.yaml"]); got != "new-config" {
		t.Fatalf("updated config.yaml = %q, want new-config", got)
	}
	if got := string(secret.Data["config.yaml"]); got != "old-config" {
		t.Fatalf("original secret was mutated: config.yaml = %q", got)
	}
	if string(updated.Data[csr.TLSCertFile]) != "client-cert" || string(updated.Data[csr.TLSKeyFile]) != "client-key" {
		t.Fatal("fast path changed the client certificate or key")
	}
	creates, _ := control.counts()
	if creates != 0 {
		t.Fatalf("fast path created %d CSRs, want 0", creates)
	}
	if !recorder.hasEvent("GRPCConfigCAUpdated") {
		t.Fatal("fast path did not emit GRPCConfigCAUpdated")
	}
}

func TestProcessBootstrapCreatesCSRAndFastPathPreservesPendingState(t *testing.T) {
	driver, control := newProcessTestDriver(t, []byte("new-config"))
	recorder := &testRecorder{}

	bootstrapSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "hub-kubeconfig", Namespace: "cluster1"},
		Data:       map[string][]byte{},
	}
	if _, _, err := driver.Process(
		t.Context(), "BootstrapController@cluster:cluster1", bootstrapSecret, map[string][]byte{}, recorder); err != nil {
		t.Fatalf("bootstrap Process() error = %v", err)
	}
	creates, approved := control.counts()
	if creates != 1 || approved != 0 {
		t.Fatalf("bootstrap CSR counts = creates %d, approvals %d; want 1, 0", creates, approved)
	}

	pendingSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "hub-kubeconfig", Namespace: "cluster1", ResourceVersion: "2"},
		Data: map[string][]byte{
			csr.TLSCertFile: []byte("existing-cert"),
			csr.TLSKeyFile:  []byte("existing-key"),
			"config.yaml":   []byte("old-config"),
		},
	}
	if _, _, err := driver.Process(
		t.Context(), "RegisterController@cluster:cluster1", pendingSecret, map[string][]byte{}, recorder); err != nil {
		t.Fatalf("CA-only Process() error = %v", err)
	}
	creates, approved = control.counts()
	if creates != 1 || approved != 0 {
		t.Fatalf("fast path CSR counts = creates %d, approvals %d; want 1, 0", creates, approved)
	}

	pendingSecret.Data["config.yaml"] = []byte("new-config")
	if _, _, err := driver.Process(
		t.Context(), "RegisterController@cluster:cluster1", pendingSecret, map[string][]byte{}, recorder); err != nil {
		t.Fatalf("pending CSR Process() error = %v", err)
	}
	creates, approved = control.counts()
	if creates != 1 || approved != 1 {
		t.Fatalf("pending CSR preservation counts = creates %d, approvals %d; want 1, 1", creates, approved)
	}
}

func TestSyncCABundleHonorsServerHash(t *testing.T) {
	withCABundleTestIntervals(t, time.Hour, time.Hour, 2*time.Second)
	now := time.Now()
	oldCA := newTestCA(t, "old-ca", now.Add(-2*time.Hour), now.Add(24*time.Hour))
	newCA := newTestCA(t, "new-ca", now.Add(-time.Hour), now.Add(24*time.Hour))
	servingCert, servingKey, _ := newTestLeafCertificate(
		t, oldCA, "localhost", []string{"localhost"}, []net.IP{net.ParseIP("127.0.0.1")},
		[]x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, now.Add(-time.Hour), now.Add(time.Hour),
	)
	service := &testCABundleServer{
		bundle:     bytes.Join([][]byte{newCA.pem, oldCA.pem}, nil),
		customHash: "etag-v1",
	}
	server := startTestGRPCServer(t, servingCert, servingKey, oldCA.pem, service)

	ctx, logs := contextWithTestLogger(t)
	driver, _, _ := newLoadedSyncTestDriver(t, ctx, server.addr, oldCA, oldCA)

	driver.syncCABundle(ctx)
	driver.mu.RLock()
	hashAfterUpdate := driver.caBundleHash
	driver.mu.RUnlock()
	if hashAfterUpdate != "etag-v1" {
		t.Fatalf("caBundleHash after update = %q, want etag-v1; logs:\n%s", hashAfterUpdate, logs.String())
	}

	driver.mu.Lock()
	driver.lastCASyncTime = time.Now().Add(-2 * time.Hour)
	driver.mu.Unlock()
	driver.syncCABundle(ctx)
	if got := service.ifNoneMatchValues(); len(got) != 2 || got[1] != "etag-v1" {
		t.Fatalf("if_none_match values = %v, want second request to send etag-v1", got)
	}

	service.mu.Lock()
	service.customHash = "etag-v2"
	service.mu.Unlock()
	driver.mu.Lock()
	driver.lastCASyncTime = time.Now().Add(-2 * time.Hour)
	driver.mu.Unlock()
	driver.syncCABundle(ctx)
	driver.mu.RLock()
	hashAfterIdentical := driver.caBundleHash
	driver.mu.RUnlock()
	if hashAfterIdentical != "etag-v2" {
		t.Fatalf("caBundleHash after identical-bytes response = %q, want etag-v2", hashAfterIdentical)
	}
}

func TestSyncCABundleRecoversAfterUnauthenticatedWithoutDisruptingSharedConn(t *testing.T) {
	withCABundleTestIntervals(t, time.Nanosecond, time.Hour, 2*time.Second)
	now := time.Now()
	ca := newTestCA(t, "auth-ca", now.Add(-2*time.Hour), now.Add(24*time.Hour))
	newCA := newTestCA(t, "auth-ca-new", now.Add(-time.Hour), now.Add(24*time.Hour))
	servingCert, servingKey, _ := newTestLeafCertificate(
		t, ca, "localhost", []string{"localhost"}, []net.IP{net.ParseIP("127.0.0.1")},
		[]x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, now.Add(-time.Hour), now.Add(time.Hour),
	)
	service := &testCABundleServer{bundle: ca.pem}
	server := startTestGRPCServer(t, servingCert, servingKey, ca.pem, service)

	ctx, logs := contextWithTestLogger(t)
	driver, _, _ := newLoadedSyncTestDriver(t, ctx, server.addr, ca, ca)

	sharedConn, err := driver.grpcOptions.Dialer.Dial()
	if err != nil {
		t.Fatalf("Dial() shared connection error = %v", err)
	}
	defer driver.grpcOptions.Dialer.Close()
	if _, err := cabundlepbv1.NewCABundleServiceClient(sharedConn).GetCABundle(ctx, &cabundlepbv1.GetCABundleRequest{}); err != nil {
		t.Fatalf("shared connection initial RPC error = %v", err)
	}

	driver.syncCABundle(ctx)
	if got := service.callCount(); got != 2 {
		t.Fatalf("calls after initial sync = %d, want 2; logs:\n%s", got, logs.String())
	}

	service.mu.Lock()
	service.unauthenticated = true
	service.mu.Unlock()
	driver.mu.Lock()
	driver.lastCASyncTime = time.Time{}
	driver.mu.Unlock()

	driver.syncCABundle(ctx)
	if sharedConn.GetState() == connectivity.Shutdown {
		t.Fatal("Unauthenticated CA sync error shut down the shared dialer connection")
	}

	service.mu.Lock()
	service.unauthenticated = false
	service.bundle = bytes.Join([][]byte{newCA.pem, ca.pem}, nil)
	service.mu.Unlock()
	driver.mu.Lock()
	driver.lastCASyncTime = time.Time{}
	driver.mu.Unlock()
	driver.syncCABundle(ctx)

	templateConfig := &sdkgrpc.GRPCConfig{}
	if err := yaml.Unmarshal(currentTestConfigTemplate(t, driver), templateConfig); err != nil {
		t.Fatalf("unmarshal config template after recovery: %v", err)
	}
	certs, err := certutil.ParseCertsPEM(templateConfig.CAData)
	if err != nil {
		t.Fatalf("parse recovered CA bundle: %v", err)
	}
	if want := []string{"auth-ca-new", "auth-ca"}; !reflect.DeepEqual(certNames(certs), want) {
		t.Fatalf("recovered CA names = %v, want %v; logs:\n%s", certNames(certs), want, logs.String())
	}
	if sharedConn.GetState() == connectivity.Shutdown {
		t.Fatal("recovered CA sync shut down the shared dialer connection")
	}
}

func TestSyncCABundleObservesRotatedServingCertWithoutDisruptingSharedConn(t *testing.T) {
	withCABundleTestIntervals(t, time.Nanosecond, time.Hour, 2*time.Second)
	oldRefresh := cert.CertCallbackRefreshDuration
	cert.CertCallbackRefreshDuration = 50 * time.Millisecond
	t.Cleanup(func() { cert.CertCallbackRefreshDuration = oldRefresh })

	now := time.Now()
	ca1 := newTestCA(t, "ca1", now.Add(-3*time.Hour), now.Add(24*time.Hour))
	ca2 := newTestCA(t, "ca2", now.Add(-2*time.Hour), now.Add(24*time.Hour))

	// X.509 UTCTime has 1-second granularity; use a 2-second window so the initial
	// handshake always succeeds before we wait for the certificate to expire.
	shortLivedNotAfter := time.Now().Truncate(time.Second).Add(2 * time.Second)
	_, _, expiredServingCert := newTestLeafCertificate(
		t, ca1, "localhost", []string{"localhost"}, []net.IP{net.ParseIP("127.0.0.1")},
		[]x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, now.Add(-time.Hour), shortLivedNotAfter,
	)
	_, _, freshCA1ServingCert := newTestLeafCertificate(
		t, ca1, "localhost", []string{"localhost"}, []net.IP{net.ParseIP("127.0.0.1")},
		[]x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, now.Add(-time.Hour), now.Add(time.Hour),
	)
	_, _, freshCA2ServingCert := newTestLeafCertificate(
		t, ca2, "localhost", []string{"localhost"}, []net.IP{net.ParseIP("127.0.0.1")},
		[]x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, now.Add(-time.Hour), now.Add(time.Hour),
	)

	var activeServingCert atomic.Pointer[tls.Certificate]
	activeServingCert.Store(&expiredServingCert)

	clientCAs := x509.NewCertPool()
	if !clientCAs.AppendCertsFromPEM(ca1.pem) || !clientCAs.AppendCertsFromPEM(ca2.pem) {
		t.Fatal("failed to append test CAs")
	}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer lis.Close()

	service := &testCABundleServer{bundle: ca1.pem}
	grpcServer := googlegrpc.NewServer(googlegrpc.Creds(credentials.NewTLS(&tls.Config{
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return activeServingCert.Load(), nil
		},
		ClientCAs:  clientCAs,
		ClientAuth: tls.RequireAndVerifyClientCert,
		MinVersion: tls.VersionTLS13,
	})))
	cabundlepbv1.RegisterCABundleServiceServer(grpcServer, service)
	go func() {
		_ = grpcServer.Serve(lis)
	}()
	defer grpcServer.Stop()

	ctx, logs := contextWithTestLogger(t)
	driver, configFile, _ := newLoadedSyncTestDriver(t, ctx, lis.Addr().String(), ca1, ca1)

	// Simulate long-lived business streams sharing Dialer.conn pinned on the soon-to-expire cert.
	sharedConn, err := driver.grpcOptions.Dialer.Dial()
	if err != nil {
		t.Fatalf("Dial() shared connection error = %v", err)
	}
	defer driver.grpcOptions.Dialer.Close()
	if _, err := cabundlepbv1.NewCABundleServiceClient(sharedConn).GetCABundle(ctx, &cabundlepbv1.GetCABundleRequest{}); err != nil {
		t.Fatalf("shared connection initial RPC error = %v", err)
	}

	// Initial CA sync while expiredServingCert is still valid.
	driver.syncCABundle(ctx)

	// Rotate server to a valid CA1-signed serving cert and wait for the initial cert to expire.
	activeServingCert.Store(&freshCA1ServingCert)
	service.setBundle(bytes.Join([][]byte{ca2.pem, ca1.pem}, nil))
	if wait := time.Until(shortLivedNotAfter) + 100*time.Millisecond; wait > 0 {
		time.Sleep(wait)
	}

	// Confirm the shared connection is still Ready and still carries the expired peer cert.
	var stalePeer peer.Peer
	if _, err := cabundlepbv1.NewCABundleServiceClient(sharedConn).GetCABundle(
		ctx, &cabundlepbv1.GetCABundleRequest{}, googlegrpc.Peer(&stalePeer),
	); err != nil {
		t.Fatalf("shared connection RPC after serving cert expiry error = %v", err)
	}
	if err := verifyPeerWithCABundle(&stalePeer, bytes.Join([][]byte{ca2.pem, ca1.pem}, nil)); err == nil {
		t.Fatal("expected shared connection's old peer certificate to be expired")
	}

	// Phase 1 sync must use a fresh connection, observe freshCA1ServingCert, adopt [ca2, ca1],
	// and leave the shared business connection untouched.
	driver.mu.Lock()
	driver.lastCASyncTime = time.Time{}
	driver.mu.Unlock()
	driver.syncCABundle(ctx)

	templateConfig := &sdkgrpc.GRPCConfig{}
	if err := yaml.Unmarshal(currentTestConfigTemplate(t, driver), templateConfig); err != nil {
		t.Fatalf("unmarshal Phase 1 config template: %v", err)
	}
	certs, err := certutil.ParseCertsPEM(templateConfig.CAData)
	if err != nil {
		t.Fatalf("parse Phase 1 CA bundle: %v", err)
	}
	if want := []string{"ca2", "ca1"}; !reflect.DeepEqual(certNames(certs), want) {
		t.Fatalf("Phase 1 synced CA names = %v, want %v; logs:\n%s", certNames(certs), want, logs.String())
	}
	if sharedConn.GetState() == connectivity.Shutdown {
		t.Fatal("Phase 1 CA sync shut down the shared dialer connection")
	}

	// Persist [ca2, ca1] to disk so DynamicTLSConfig trusts ca2, then switch serving cert to ca2
	// and prune ca1 from the Hub CA bundle (Phase 3).
	if err := os.WriteFile(configFile, currentTestConfigTemplate(t, driver), 0600); err != nil {
		t.Fatalf("write Phase 1 runtime config: %v", err)
	}
	activeServingCert.Store(&freshCA2ServingCert)
	service.setBundle(ca2.pem)

	deadline := time.Now().Add(5 * time.Second)
	for {
		driver.mu.Lock()
		driver.lastCASyncTime = time.Time{}
		driver.mu.Unlock()
		driver.syncCABundle(ctx)

		if err := yaml.Unmarshal(currentTestConfigTemplate(t, driver), templateConfig); err != nil {
			t.Fatalf("unmarshal Phase 3 config template: %v", err)
		}
		certs, err = certutil.ParseCertsPEM(templateConfig.CAData)
		if err != nil {
			t.Fatalf("parse Phase 3 CA bundle: %v", err)
		}
		if reflect.DeepEqual(certNames(certs), []string{"ca2"}) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Phase 3 CA bundle did not prune to [ca2], got %v; logs:\n%s", certNames(certs), logs.String())
		}
		time.Sleep(25 * time.Millisecond)
	}

	if sharedConn.GetState() == connectivity.Shutdown {
		t.Fatal("Phase 3 CA sync shut down the shared dialer connection")
	}
	if strings.Contains(logs.String(), "Rejected CA bundle") {
		t.Fatalf("unexpected rejected CA bundle warning during valid rotation; logs:\n%s", logs.String())
	}
}

func TestProcessSkipsCAOnlyFastPathWhenConfigTemplateEmpty(t *testing.T) {
	driver, _ := newProcessTestDriver(t, nil)
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "hub-kubeconfig", Namespace: "cluster1", ResourceVersion: "1"},
		Data: map[string][]byte{
			csr.TLSCertFile: []byte("client-cert"),
			csr.TLSKeyFile:  []byte("client-key"),
			"config.yaml":   []byte("existing-config"),
		},
	}
	recorder := &testRecorder{}

	additionalData := map[string][]byte{}
	updated, _, _ := driver.Process(
		t.Context(), "RegisterController@cluster:cluster1", secret, additionalData, recorder)
	if recorder.hasEvent("GRPCConfigCAUpdated") {
		t.Fatal("empty configTemplate unexpectedly triggered CA-only fast path")
	}
	if _, exists := additionalData["config.yaml"]; exists {
		t.Fatal("empty configTemplate unexpectedly populated additionalSecretData[config.yaml]")
	}
	if updated != nil && len(updated.Data["config.yaml"]) == 0 {
		t.Fatal("empty configTemplate wiped secret.Data[config.yaml]")
	}
	if got := string(secret.Data["config.yaml"]); got != "existing-config" {
		t.Fatalf("secret config.yaml mutated to %q, want existing-config", got)
	}
}
